package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// paneSanity is the watchdog for the failure that has now happened twice: bp
// stops recognising a live agent because the NAME it keys on changed under it.
//
//	2026-08-22  a Hermes pane reports "python", bp reads it as dead.
//	2026-08-25  the sandbox comes off Codex, the pane reports "node" instead of
//	            "bwrap", bp reads probot-out-codex and probot-egitim-cx as dead
//	            and closes inbound delivery to both.
//
// Both times a human noticed. The point of this sweep is that the next one is
// noticed by bp, and it works by asking a question that does NOT go through the
// pane command or the TUI screen — the two things that drift:
//
//	CLASS A  the agentbook says this agent is open, bp's own agent test says the
//	         pane is not an agent, and yet an agent BINARY is running inside it
//	         (/proc, by executable path). That contradiction is the drift itself.
//	CLASS B  the pane is a live Claude agent, but bp cannot resolve a session
//	         file for it, so every context/model/turn reading for that agent is
//	         silently blank. This caught server-main, whose agentbook folder
//	         carries an annotation ("/srv (home: /srv/server-main)").
//
// Neither class fails the sweep it shares a beat with, and each agent is
// reported at most once per paneSanityCooldown: a watchdog that repeats itself
// is one the fleet learns to skip.
const paneSanityCooldown = 24 * time.Hour

// agentBinaries are the executables an agent pane is KNOWN to run. The match is
// on the executable PATH, not on the pane command, which is exactly the point:
// the unsandboxed Codex pane calls itself "node" while its argv[0] still reads
// .../@openai/codex/.../bin/codex.
//
// It is a convenience, not the rule. The list itself drifted on 2026-08-26 —
// opencode arrived, this watchdog did not know the name, and class A missed the
// very case it was built for one day earlier. So the alarm no longer DEPENDS on
// it: a non-shell pane is reported whatever runs inside it, and a known binary
// only makes the message more specific. A watchdog that needs updating for each
// new TUI is the thing it was supposed to replace.
var agentBinaries = []string{"claude", "codex", "hermes", "opencode", "agy"}

// paneObservation is one session as a sweep saw it. Keeping the decision away
// from tmux and /proc is what makes the rules testable.
type paneObservation struct {
	Session string
	// Open is the agentbook's word: an agent nobody claims is open proves
	// nothing when bp declines to talk to it.
	Open bool
	// IsAgent is bp's own verdict — the one that gates inbound delivery.
	IsAgent bool
	// Binary is the agent executable found in the pane's process tree, empty
	// when there is none — a hint for the reader, never the trigger.
	Binary string
	// Command is what tmux reports for the pane, and Shell says whether that is
	// an interactive shell. A shell is the one thing an open agent's pane may
	// legitimately be while bp declines to talk to it: the agent exited and left
	// its shell behind, which `bp open` already handles by relaunching in place.
	Command string
	Shell   bool
	// ClaudePane distinguishes class B's subject: only a Claude session has a
	// transcript to resolve. Codex keeps rollouts elsewhere and Hermes keeps
	// none, so their blank state is not evidence of anything.
	ClaudePane bool
	// SessionFound is whether bp resolved a session file for this agent.
	SessionFound bool
	// Folder is reported with class B so the reader can see the string bp
	// actually looked up.
	Folder string
	// TurnBusy is the runtime's word that a turn is open (the transcript, not
	// the screen), so an alarm about a waiting queue can say the agent is
	// working even when the screen does not read as busy.
	TurnBusy bool
}

// paneSanityFindings returns one human-readable line per contradiction, in
// session order so a sweep's output is stable.
func paneSanityFindings(observations []paneObservation) map[string]string {
	findings := make(map[string]string)
	sorted := append([]paneObservation(nil), observations...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Session < sorted[j].Session })
	for _, o := range sorted {
		if !o.Open {
			continue
		}
		if !o.IsAgent {
			// A shell proves nothing: that is a dead agent's leftover pane, and
			// bp already knows how to relaunch into it.
			if o.Shell {
				continue
			}
			running := "\"" + o.Command + "\" is running"
			if o.Binary != "" {
				running = o.Binary + " is running (pane command: \"" + o.Command + "\")"
			}
			findings[o.Session] = fmt.Sprintf(
				"bp: pane %s is NOT RECOGNIZED AS AN AGENT but contains %s — inbound delivery to this agent is disabled. bp's TUI signature may have drifted or a new TUI may have appeared; inspect internal/tmux IsAgentPane and view the screen with bp peek %s.",
				o.Session, running, o.Session)
			continue
		}
		if o.ClaudePane && !o.SessionFound {
			findings[o.Session] = fmt.Sprintf(
				"bp: %s is a live Claude pane, but bp cannot find its session file (folder=%q) — this agent's context/model/turn readings appear EMPTY and it may look silent. Check the agentbook folder field and its ~/.claude/projects counterpart.",
				o.Session, o.Folder)
		}
	}
	return findings
}

// dueFindings drops the findings already reported inside paneSanityCooldown, and
// stamps the ones it lets through. It is the cooldown the pane-recognition
// watchdog uses; dueFindingsWithin lets a sibling watchdog pick its own.
func dueFindings(findings map[string]string, reported map[string]string, now time.Time) []string {
	return dueFindingsWithin(findings, reported, now, paneSanityCooldown)
}

// dueFindingsWithin is dueFindings with the cooldown named, so each watchdog on
// the shared beat can repeat itself on its own schedule while keeping the same
// "stamp when let through, forget once recovered" bookkeeping.
func dueFindingsWithin(findings map[string]string, reported map[string]string, now time.Time, cooldown time.Duration) []string {
	var due []string
	for session, message := range findings {
		if stamp, ok := reported[session]; ok {
			if when, err := time.Parse(time.RFC3339, stamp); err == nil && now.Sub(when) < cooldown {
				continue
			}
		}
		reported[session] = now.UTC().Format(time.RFC3339)
		due = append(due, message)
	}
	sort.Strings(due)
	// A session that has recovered must be able to alarm again later, so its
	// stamp is dropped once it stops being a finding.
	for session := range reported {
		if _, still := findings[session]; !still {
			delete(reported, session)
		}
	}
	return due
}

// paneAgentBinary walks the pane's process tree and returns the first agent
// executable it finds. Reading /proc rather than asking tmux is deliberate:
// this watchdog exists because the tmux-visible name lies.
func paneAgentBinary(pid int) string {
	if pid <= 0 {
		return ""
	}
	children := procChildren()
	seen := make(map[int]bool)
	queue := []int{pid}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if seen[current] {
			continue
		}
		seen[current] = true
		if name := agentBinaryIn(procCmdline(current)); name != "" {
			return name
		}
		queue = append(queue, children[current]...)
	}
	return ""
}

// agentBinaryIn looks at the executable only — argv[0] — so a shell command
// that merely MENTIONS an agent ("grep claude", "bp msg codex-agent") is not
// mistaken for one running.
func agentBinaryIn(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	base := strings.ToLower(filepath.Base(strings.TrimSpace(argv[0])))
	for _, name := range agentBinaries {
		if base == name {
			return name
		}
	}
	// A packaged agent may be launched through its runtime, in which case argv[0]
	// is the runtime and the script path carries the name. Only the SECOND
	// argument is consulted, and only as a path, which is what the unsandboxed
	// Codex pane looks like.
	if len(argv) > 1 && strings.HasPrefix(argv[1], "/") {
		lower := strings.ToLower(argv[1])
		for _, name := range agentBinaries {
			if strings.Contains(lower, "/"+name+"/") || filepath.Base(lower) == name {
				return name
			}
		}
	}
	return ""
}

func procChildren() map[int][]int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	children := make(map[int][]int, len(entries))
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		if parent := procParent(pid); parent > 0 {
			children[parent] = append(children[parent], pid)
		}
	}
	return children
}

func procParent(pid int) int {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0
	}
	// The comm field is parenthesised and may itself contain spaces, so the
	// fields after it are counted from the LAST ')'.
	close := strings.LastIndexByte(string(data), ')')
	if close < 0 {
		return 0
	}
	fields := strings.Fields(string(data)[close+1:])
	if len(fields) < 2 {
		return 0
	}
	parent, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0
	}
	return parent
}

func procCmdline(pid int) []string {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return nil
	}
	var argv []string
	for _, field := range strings.Split(string(data), "\x00") {
		if field != "" {
			argv = append(argv, field)
		}
	}
	return argv
}

// sessionFileFindingSessions is the set of sessions whose paneSanityFindings
// entry is the SESSION-FILE class: a live Claude pane for which bp resolved no
// transcript. It mirrors the condition in paneSanityFindings exactly, so the two
// cannot drift, and exists because only this class is debounced — its input is a
// file read that can blip, unlike the recognition class, which reads the screen
// the same sweep already captured.
func sessionFileFindingSessions(observations []paneObservation) map[string]bool {
	out := make(map[string]bool)
	for _, o := range observations {
		if !o.Open || !o.IsAgent {
			continue
		}
		if o.ClaudePane && !o.SessionFound {
			out[o.Session] = true
		}
	}
	return out
}

// debounceSessionFileFindings holds back the session-file class of finding until
// it has been seen on two consecutive sweeps. A live Claude pane's transcript can
// be momentarily unreadable — a compacting or concurrently-written 96 MB+ file,
// or fd pressure under late-night fleet load — and resolve on the very next
// sweep, so one bad sample is a transient, not a contradiction worth an alarm. A
// genuine misconfiguration (a wrong folder field, a truly missing file) stays
// unreadable every sweep and still alarms, one beat later. pending carries the
// sessions seen once and not yet confirmed, and is updated in place; a cleared
// finding is forgotten so its next occurrence debounces afresh. Every other
// finding class passes through untouched, so a drifted-TUI alarm is never
// delayed.
func debounceSessionFileFindings(findings map[string]string, sessionFile map[string]bool, pending map[string]string, now time.Time) map[string]string {
	out := make(map[string]string, len(findings))
	for session, message := range findings {
		if sessionFile[session] {
			if _, confirmed := pending[session]; !confirmed {
				pending[session] = now.UTC().Format(time.RFC3339)
				continue
			}
		}
		out[session] = message
	}
	for session := range pending {
		if !sessionFile[session] {
			delete(pending, session)
		}
	}
	return out
}

// paneSanityScan turns one sweep's observations into alarms. Like the other two
// watchdogs on this beat it swallows nothing but its own noise: findings go to
// the log (one line each) and to the coordinator as one message per sweep
// (alarmFindings), and the state it keeps is the cooldown plus the one-sweep
// debounce for the session-file class.
func (s *Service) paneSanityScan(observations []paneObservation, state *busySanityState, now time.Time) {
	if state.PaneSanityReported == nil {
		state.PaneSanityReported = make(map[string]string)
	}
	if state.PaneSanityPending == nil {
		state.PaneSanityPending = make(map[string]string)
	}
	findings := debounceSessionFileFindings(paneSanityFindings(observations),
		sessionFileFindingSessions(observations), state.PaneSanityPending, now)
	s.alarmFindings("pane-sanity", dueFindings(findings, state.PaneSanityReported, now))
}
