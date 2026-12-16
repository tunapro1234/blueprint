package book

import (
	"blueprint/internal/cache"
	"blueprint/internal/codexrpc"
	bptmux "blueprint/internal/tmux"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// RuntimeState is the single observation used by status, bar and delivery.
// The bool reports a recognized harness, not certainty about its activity.
func RuntimeState(ctx context.Context, client *bptmux.Client, agent Agent) (cache.State, bool) {
	state := cache.State{LastHumanAge: -1, Busy: true}
	a := &cache.Activity{State: "unknown", Source: "none", ObservedAt: time.Now().UTC(), DeliveryBlocked: true}
	state.Activity = a
	process, err := client.PaneProcess(ctx, agent.Name)
	if err != nil {
		a.Reason = "pane process unavailable"
		return state, false
	}
	pane, err := client.CaptureAnsi(ctx, agent.Name)
	return observedRuntimeState(ctx, agent, state, process, pane, err)
}

// ObservedRuntimeState classifies a pane the caller has already read, so a
// renderer that also needs the process and screen pays for them once.
func ObservedRuntimeState(ctx context.Context, agent Agent, process bptmux.PaneProcess, pane string, paneErr error) (cache.State, bool) {
	state := cache.State{LastHumanAge: -1, Busy: true}
	state.Activity = &cache.Activity{State: "unknown", Source: "none", ObservedAt: time.Now().UTC(), DeliveryBlocked: true}
	return observedRuntimeState(ctx, agent, state, process, pane, paneErr)
}

func observedRuntimeState(ctx context.Context, agent Agent, state cache.State, process bptmux.PaneProcess, pane string, err error) (cache.State, bool) {
	a := state.Activity
	if err != nil {
		a.Reason = "pane unreadable"
		return state, bptmux.IsAgentCommand(process.Command)
	}
	screen := bptmux.Busy(pane)
	a.ScreenBusy = &screen
	if agent.Local == nil && !bptmux.IsAgentPane(process.Command, pane) {
		switch process.Command {
		case "sh", "bash", "zsh", "fish", "dash":
			a.State, a.Source = "dead", "pane-process"
		default:
			a.Reason = "unrecognized pane process"
		}
		return state, false
	}
	if process.Command == "agy" || (agent.Local != nil && agent.Local.Harness == "agy") {
		state = agyRuntime(agent, process, pane, a)
	} else if agent.Local != nil {
		state = localRuntime(agent.Local, process.PID, a)
		if agent.Local.Harness == "codex" && a.ThreadID == "" && a.Reason == errWaitingForLocalCodexWriter {
			state = codexLocalDisplayFallback(ctx, process.PID, agent, state)
		}
	} else if bptmux.IsCodexCommand(process.Command) && (process.Command != "node" || bptmux.CodexPane(pane)) {
		state = codexRuntime(ctx, process.PID, agent, a)
	} else if process.Command == "claude" {
		id, bindErr := bptmux.ClaudeProcessSession(process.PID, FirstPath(agent.Folder))
		if bindErr != nil {
			state.Runtime, a.Reason = "claude", bindErr.Error()
		} else {
			started, _ := processStartedAt(process.PID)
			state = claudeRuntimeBoundIn(agent, a, id, started, bptmux.ClaudeProjectsRootFor(process.PID))
		}
	} else {
		state.Runtime = process.Command
		a.Reason = "harness has no structured activity probe"
	}
	applyClaudePreTurn(state, a, agent.Name, FirstPath(agent.Folder), pane)
	// Positive screen evidence must not disappear behind missing/stale metrics.
	// An empty composer is never affirmative idle evidence.
	if screen {
		if state.Runtime == "codex-remote" && a.State == "unknown" {
			// A disconnected client can retain an old Working frame. It cannot
			// repair an explicitly unknown shared-server observation.
		} else if a.State == "idle" {
			a.State, a.Reason = "unknown", a.Source+" idle conflicts with working pane"
		} else {
			a.State, a.Source = "working", "pane"
		}
	}
	if state.Runtime == "claude" {
		// Scoped to claude: the rescue reasons from claude's screen-vs-transcript
		// asymmetry. Codex carries the same "turn evidence stale" reason from its
		// app-server truth source and must keep failing closed, so it is not
		// rescued here.
		rescueStaleOpenTurn(a, screen)
		if !screen {
			applyClaudeLoginHold(a, process.PID, a.ObservedAt)
		}
	}
	if summary, ok := bptmux.ClaudePermissionPrompt(pane); ok {
		a.State, a.Source, a.Reason = "blocked", "pane", bptmux.BlockedByPermission+" ("+summary+")"
	} else if bptmux.OpenRemoteControlMenu(pane) {
		a.State, a.Source, a.Reason = "blocked", "pane", bptmux.BlockedByRemoteMenu
	} else if title, ok := bptmux.ClaudeChoiceScreen(pane); ok {
		a.State, a.Source, a.Reason = "blocked", "pane", bptmux.BlockedByClaudeChoice+" ("+title+")"
	} else if bptmux.Dialog(pane) && state.Runtime != "agy" {
		a.State, a.Source, a.Reason = "blocked", "pane", "dialog or navigation/search input"
	}
	a.DeliveryBlocked = a.State != "idle" || bptmux.Typing(pane)
	state.Activity, state.Busy, state.RuntimeError = a, a.DeliveryBlocked, a.Reason
	return state, true
}

func codexRuntime(ctx context.Context, pid int, agent Agent, a *cache.Activity) cache.State {
	info := bptmux.CodexProcessInfo(pid)
	if needsCodexWriterBinding(info, agent) {
		// Fresh embedded CLI launches have no resume UUID in argv. Use the
		// kernel-held writer lock, as for local bp run sessions, not cwd/mtime.
		observed := *a
		state := localRuntime(&cache.LocalBinding{PID: pid, Home: info.Home, Harness: "codex"}, pid, &observed)
		if observed.ThreadID != "" {
			*a = observed
			a.Binding = "pane-writer-lock"
			return state
		}
	}
	return readCodexRuntime(ctx, info, agent, a)
}

func needsCodexWriterBinding(info bptmux.CodexProcess, agent Agent) bool {
	return info.Remote == "" && (info.Observed || agent.Launch == nil || agent.Launch.Remote == "")
}

func readCodexRuntime(ctx context.Context, info bptmux.CodexProcess, agent Agent, a *cache.Activity) cache.State {
	a.LastTurnError = false
	state := cache.State{LastHumanAge: -1, Runtime: "codex"}
	id, binding := "", "pane-argv"
	// No cwd/mtime selection, inherited daemon environment, or conflicting pins.
	for _, candidate := range []struct{ id, source string }{{agent.IdentityThreadID, "agentbook-pin"}, {launchThread(agent, true), "launch-thread"}} {
		if candidate.id == "" {
			continue
		}
		if id != "" && id != candidate.id {
			a.Reason = "conflicting thread bindings"
			return state
		}
		id, binding = candidate.id, candidate.source
	}
	if agent.Launch != nil && info.Remote == "" && !info.Observed {
		info.Remote = agent.Launch.Remote
	}
	explicitRemote := info.Remote != ""
	if explicitRemote {
		state.Runtime = "codex-remote"
	}
	retiredArgv := ""
	if id == "" {
		id = info.ThreadID
	} else if info.ThreadID != "" && info.ThreadID != id {
		// A remote client can switch conversations without changing its launch
		// argv. Only an explicit operator pin can supersede that hint, and only
		// after the server confirms the old thread is no longer loaded below.
		if !explicitRemote || agent.IdentityThreadID == "" {
			a.Reason = "conflicting thread bindings"
			return state
		}
		retiredArgv = info.ThreadID
	}
	if !threadUUID.MatchString(id) {
		a.Reason = "no valid explicit thread binding"
		a.RecoveryHint = codexBindingRecoveryHint(agent)
		return state
	}
	a.ThreadID, a.Binding = id, binding
	path, ok := cache.CodexPath(info.Home, FirstPath(agent.Folder), id)
	if ok {
		state = cache.ReadCodexPath(path)
		state.Runtime = "codex"
		a.TranscriptPath = path
		if state.TurnKnown && !state.TurnAt.IsZero() {
			a.LastEventAt = &state.TurnAt
			if time.Since(state.TurnAt) >= -time.Minute && (!state.Busy || time.Since(state.TurnAt) <= 15*time.Minute) {
				busy := state.Busy
				a.TurnBusy = &busy
				a.State, a.Source = "idle", "transcript"
				if busy {
					a.State = "working"
				}
			} else {
				a.Reason = "turn evidence stale"
			}
		} else {
			a.Reason = "no decisive turn event"
		}
		if !completeTranscriptTail(path) {
			a.State, a.Reason = "unknown", "incomplete transcript tail"
			a.TurnBusy = nil
		}
	} else {
		a.Reason = "bound transcript unavailable or cwd mismatch"
	}
	if !explicitRemote {
		info.Remote = "unix://"
	}
	socket := bptmux.CodexSocket(info.Home, info.Remote)
	if _, err := os.Stat(socket); err != nil && !explicitRemote {
		return state
	}
	if explicitRemote {
		state.Runtime = "codex-remote"
		a.State = "unknown"
		a.TurnBusy = nil
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rpc, err := codexrpc.DialUnix(probe, socket)
	if err != nil {
		if explicitRemote {
			a.Reason = "app-server unavailable"
		}
		return state
	}
	defer rpc.Close()
	if retiredArgv != "" {
		old, err := rpc.ThreadRead(probe, retiredArgv)
		if err != nil || old.ID != retiredArgv || old.Status.Type != "notLoaded" {
			a.Reason, a.Binding, a.ThreadID, a.TranscriptPath = "conflicting thread bindings: launch thread still loaded or unverified", "", "", ""
			return cache.State{LastHumanAge: -1, Runtime: "codex-remote"}
		}
	}
	thread, err := rpc.ThreadRead(probe, id)
	if err != nil || thread.ID != id || thread.CWD != FirstPath(agent.Folder) {
		if explicitRemote {
			a.Reason = "remote thread could not be verified"
		}
		return state
	}
	if thread.Status.Type == "notLoaded" && !explicitRemote {
		return state
	}
	// Remote threads can change cwd after creation (e.g. iOS onboarding).
	// The server's verified current cwd and exact rollout path supersede the
	// session_meta birth cwd; never choose a different file by its mtime.
	if remoteTranscript(info.Home, id, thread.Path) {
		state = cache.ReadCodexPath(thread.Path)
		a.TranscriptPath = thread.Path
		if !state.TurnAt.IsZero() {
			a.LastEventAt = &state.TurnAt
		}
	}
	a.Source, a.Reason = "app-server", ""
	switch thread.Status.Type {
	case "idle":
		a.State = "idle"
	case "active":
		a.State = "working"
		if len(thread.Status.ActiveFlags) > 0 {
			a.State, a.Reason = "unknown", "app-server active flags: "+strings.Join(thread.Status.ActiveFlags, ",")
		}
	case "systemError":
		// If quota is still exhausted, the delivered turn fails fast, stays in
		// thread history, and the next turn sees it; holding delivery never heals.
		a.State, a.Reason, a.LastTurnError = "idle", "", true
	default:
		a.State, a.Reason = "unknown", "app-server state: "+thread.Status.Type
	}
	if a.State != "unknown" {
		busy := a.State == "working"
		a.TurnBusy = &busy
	} else {
		a.TurnBusy = nil
	}
	state.Runtime, state.ThreadID = "codex-remote", id
	if thread.Model != "" {
		state.Model = thread.Model
	}
	if thread.ReasoningEffort != "" {
		state.Effort = thread.ReasoningEffort
	}
	return state
}

func remoteTranscript(home, id, path string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	rel, err := filepath.Rel(filepath.Join(home, "sessions"), path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && cache.CodexID(path) == id
}

func launchThread(agent Agent, codex bool) string {
	if agent.Launch != nil && agent.Launch.Codex == codex && !agent.Launch.Hermes && !agent.Launch.OpenCode && !agent.Launch.Agy {
		return agent.Launch.ResumeID
	}
	return ""
}

// RuntimeFor separates stale registrations from live conversation conflicts.
// A conflict blocks delivery, but does not erase the known thread's display data.
func RuntimeFor(ctx context.Context, client *bptmux.Client, fleet Fleet, name string) cache.State {
	return runtimeFor(ctx, client, fleet, name, nil, false)
}

// RuntimeForWithSessions reuses a caller's session snapshot instead of issuing
// another list-sessions request for each agent in a batch render.
func RuntimeForWithSessions(ctx context.Context, client *bptmux.Client, fleet Fleet, name string, sessions []string) cache.State {
	return runtimeFor(ctx, client, fleet, name, sessions, true)
}

// RuntimeForObserved is RuntimeForWithSessions for a pane the caller has
// already read; only binding-conflict checks touch tmux again.
func RuntimeForObserved(ctx context.Context, client *bptmux.Client, fleet Fleet, name string, sessions []string, process bptmux.PaneProcess, pane string, paneErr error) cache.State {
	return runtimeForWith(ctx, client, fleet, name, sessions, true, func(agent Agent) cache.State {
		state, _ := ObservedRuntimeState(ctx, agent, process, pane, paneErr)
		return state
	})
}

func runtimeFor(ctx context.Context, client *bptmux.Client, fleet Fleet, name string, sessions []string, sessionsProvided bool) cache.State {
	return runtimeForWith(ctx, client, fleet, name, sessions, sessionsProvided, func(agent Agent) cache.State {
		state, _ := RuntimeState(ctx, client, agent)
		return state
	})
}

func runtimeForWith(ctx context.Context, client *bptmux.Client, fleet Fleet, name string, sessions []string, sessionsProvided bool, observe func(Agent) cache.State) cache.State {
	agent, exists := fleet.Agents[name]
	if !exists {
		return cache.State{LastHumanAge: -1, Activity: &cache.Activity{State: "unknown", Source: "agentbook", Reason: "agent not registered", ObservedAt: time.Now().UTC(), DeliveryBlocked: true}}
	}
	agent.Name = name
	state := observe(agent)
	if a := state.Activity; a != nil && a.ThreadID != "" {
		var sessionsErr error
		if !sessionsProvided {
			sessions, sessionsErr = client.Sessions(ctx)
		}
		present := map[string]bool{}
		for _, session := range sessions {
			present[session] = true
		}
		for other, entry := range fleet.Agents {
			if other == name {
				continue
			}
			codex := strings.HasPrefix(state.Runtime, "codex")
			claim := (codex && entry.IdentityThreadID == a.ThreadID) || launchThread(entry, codex) == a.ThreadID
			if state.Runtime == "agy" {
				claim = entry.Launch != nil && entry.Launch.Agy && entry.Launch.ResumeID == a.ThreadID
			}
			if entry.Local != nil && entry.Local.Harness == state.Runtime {
				if observed, err := cache.ReadLocalObservation(entry.Local, entry.Local.PID); err == nil && observed.SessionID == a.ThreadID {
					claim = true
				}
			}
			if !claim {
				continue
			}
			if sessionsErr == nil && !present[other] {
				a.HistoricalBindings = append(a.HistoricalBindings, other)
				continue
			}
			entry.Name = other
			live, _ := RuntimeState(ctx, client, entry)
			if live.Activity != nil && live.Activity.ThreadID != "" && live.Activity.ThreadID != a.ThreadID {
				a.HistoricalBindings = append(a.HistoricalBindings, other)
				continue
			}
			a.BindingConflicts = append(a.BindingConflicts, other)
		}
		sort.Strings(a.HistoricalBindings)
		sort.Strings(a.BindingConflicts)
		if len(a.BindingConflicts) > 0 {
			a.State, a.Source, a.Binding = "unknown", "agentbook", ""
			a.Reason = fmt.Sprintf("thread also claimed by live agents: %s; inspect bp doctor --agent %s", strings.Join(a.BindingConflicts, ", "), name)
			a.DeliveryBlocked, state.Busy = true, true
			state.RuntimeError = a.Reason
		}
	}
	return state
}

// RuntimeBlockProbe preserves unknown as unknown in queue reasons. Force can
// override known working, never an unknown runtime or a modal user input.
func RuntimeBlockProbe(paths []string) func(string, bool) string {
	return func(name string, force bool) string {
		fleet, err := LoadFleet(Paths(paths))
		if err != nil {
			return "runtime unknown: agentbook unavailable"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		state := RuntimeFor(ctx, bptmux.New(), fleet, name)
		return runtimeBlockReason(name, fleet, state, force)
	}
}

// AnnounceWarmProbe reports whether an announcement may be pasted into an agent
// now: its session is open and its cache is estimated warm. It is the test bp
// announce applies when it chooses between the queue and the offline spool,
// asked again when a spread announcement's slot comes. Anything it cannot
// establish reads as not warm, which sends the announcement to the spool.
func AnnounceWarmProbe(paths []string) func(string) bool {
	return func(name string) bool {
		fleet, err := LoadFleet(Paths(paths))
		if err != nil {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		client := bptmux.New()
		if !client.HasSession(ctx, name) {
			return false
		}
		hint, _ := RuntimeFor(ctx, client, fleet, name).CacheHint()
		return hint == "warm~"
	}
}

func runtimeBlockReason(name string, fleet Fleet, state cache.State, force bool) string {
	a := state.Activity
	if a == nil {
		return "runtime unknown: no observation"
	}
	if a.Reason == "" && a.ThreadID != "" && (a.State == "idle" || (force && a.State == "working" && state.Runtime != "hermes" && state.Runtime != "agy")) {
		return ""
	}
	if a.Reason == reasonLoginExpired && a.ThreadID != "" {
		// A forced message is the operator's way past a hold bp may have
		// misjudged; it goes in as it did before the hold existed.
		if force {
			return ""
		}
		return reasonLoginExpired
	}
	reason := "runtime " + a.State
	switch {
	case a.Reason != "":
		reason += ": " + a.Reason
	case a.State == "working":
		// A plain running turn says since when, so a sender can tell a long
		// turn from a stuck one (bp qstat shows the same reason).
		reason += turnInProgress(a)
	}
	if a.RecoveryHint != "" {
		reason += "; " + a.RecoveryHint
	}
	if a.ThreadID == "" && len(fleet.Sources[name]) > 0 {
		reason += "; agentbooks: " + strings.Join(fleet.Sources[name], ", ") + "; inspect bp status --json (force cannot repair binding)"
	}
	return reason
}

func codexBindingRecoveryHint(agent Agent) string {
	name := agent.Name
	if name == "" {
		name = "AGENT_NAME"
	}
	directory := FirstPath(agent.Folder)
	if directory == "" {
		directory = "DIRECTORY"
	}
	name, directory = shellQuoteRecoveryArg(name), shellQuoteRecoveryArg(directory)
	return fmt.Sprintf("no thread binding yet; close it first with bp close %s, then either reopen with bp open %s %s --codex (omit --no-prompt) or bind a known thread with bp open %s %s --codex --thread THREAD_ID --rebind", name, name, directory, name, directory)
}

func shellQuoteRecoveryArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

// reasonTurnStale marks an observation whose only defect is a turn left
// structurally open past turnOpenCeiling with no fresh transcript activity. It is
// a sentinel, not just a message: observedRuntimeState keys the stale-open rescue
// (rescueStaleOpenTurn) on it, so the two sites must agree on the value. The
// codex path uses the same user-facing string (see codexRuntime), which is why
// the rescue call is scoped to state.Runtime == "claude": codex keeps failing
// closed from its app-server truth source and is never rescued from the screen.
const reasonTurnStale = "turn evidence stale"

// rescueStaleOpenTurn resolves a claude observation that failed ONLY because its
// turn is stale-open (reasonTurnStale) to idle when the live pane is not busy.
//
// This makes the runtime observation agree with the TurnOpen gate, which already
// treats a turn open past turnOpenCeiling as NOT busy (turnopen.go) precisely so
// that "doubt does not last forever": a turn whose close was never recorded (an
// interrupt, a Remote Control drop, an account change mid-turn) must not block an
// agent's queue indefinitely. msgq consults the runtime block before TurnOpen, so
// without this the stale-open block would defeat TurnOpen's own ceiling.
//
// Safety holds because screen is the authority here, not the stale file: a turn
// that is genuinely in progress still draws a spinner and was already promoted to
// "working" by the caller (screen == true), so it is never rescued. Only a
// stale-open turn over a quiet pane — the agent waiting at an empty composer —
// becomes idle. Dialog and typing-draft checks still run after this and can put
// the verdict back to blocked.
func rescueStaleOpenTurn(a *cache.Activity, screenBusy bool) bool {
	if a == nil || screenBusy || a.State != "unknown" || a.Reason != reasonTurnStale {
		return false
	}
	a.State, a.Source, a.Reason = "idle", "pane-after-stale-turn", ""
	return true
}

func claudeRuntime(agent Agent, a *cache.Activity) cache.State {
	return claudeRuntimeBound(agent, a, "")
}

func claudeRuntimeBound(agent Agent, a *cache.Activity, liveID string) cache.State {
	return claudeRuntimeBoundSince(agent, a, liveID, time.Time{})
}

// processStartSlack covers the resolution of a process start time read from
// /proc (boot time in whole seconds, start in clock ticks).
const processStartSlack = 2 * time.Second

// claudeRuntimeBoundSince is claudeRuntimeBound for a Claude process started
// at started (zero when unknown).
func claudeRuntimeBoundSince(agent Agent, a *cache.Activity, liveID string, started time.Time) cache.State {
	return claudeRuntimeBoundIn(agent, a, liveID, started, bptmux.ClaudeProjectsRoot())
}

// claudeRuntimeBoundIn reads the session under projects, the projects root of
// the agent's own Claude process (bptmux.ClaudeProjectsRootFor): bp's own for
// an agent running as bp's user, that user's for an agent launched as another.
func claudeRuntimeBoundIn(agent Agent, a *cache.Activity, liveID string, started time.Time, projects string) cache.State {
	state := cache.State{LastHumanAge: -1, Runtime: "claude"}
	id, binding := launchThread(agent, false), "claude-session-name"
	if liveID != "" {
		id, binding = liveID, "claude-process-session"
	}
	var path string
	var err error
	if liveID != "" {
		path, err = bptmux.ClaudeSessionPathForID(projects, FirstPath(agent.Folder), liveID)
	} else {
		path, err = bptmux.ResolveSessionPath(projects, FirstPath(agent.Folder), agent.Name, id)
	}
	if err != nil && liveID != "" && errors.Is(err, os.ErrNotExist) {
		// The process names its own session, but Claude Code writes the
		// transcript only with the first message. Bind to where it will
		// appear; applyClaudePreTurn decides from the screen whether the pane
		// is a fresh, deliverable one (9 Nov 2026: cfv-site held 4 messages
		// for 74 minutes because the file the first message creates was
		// missing).
		a.ThreadID, a.Binding = liveID, binding
		a.TranscriptPath = filepath.Join(bptmux.ClaudeProjectDirIn(projects, FirstPath(agent.Folder)), liveID+".jsonl")
		a.Reason = reasonNoTranscriptYet
		return state
	}
	if err != nil {
		a.Reason = err.Error()
		return state
	}
	state = cache.ReadClaudePath(path)
	state.Runtime = "claude"
	a.ThreadID, a.TranscriptPath, a.Binding = strings.TrimSuffix(filepath.Base(path), ".jsonl"), path, binding
	scan, err := readTurnScan(path)
	phase, stamp := settleUnsent(scan.verdict, scan.stamp, a.ObservedAt), scan.stamp
	if !stamp.IsZero() {
		a.LastEventAt = &stamp
	}
	if err != nil || phase == turnNone || phase == turnUncertainVerdict || stamp.IsZero() {
		a.Reason = "no readable decisive turn event"
		return state
	}
	age := a.ObservedAt.Sub(stamp)
	if age < -time.Minute || (phase == turnOpenVerdict && age > turnOpenCeiling) {
		a.Reason = reasonTurnStale
		return state
	}
	// A turn whose last record is older than the Claude process itself was
	// left open by a process that is gone: closed mid-turn and resumed in the
	// same pane (omega-data and omega-verification, 2026-12-01). It cannot be
	// running here, so it is as stale as one past the ceiling; the screen
	// still decides, through rescueStaleOpenTurn. Without this the queue
	// waited out the whole ceiling at an idle pane.
	if phase == turnOpenVerdict && !started.IsZero() && stamp.Before(started.Add(-processStartSlack)) {
		a.Reason = reasonTurnStale
		return state
	}
	busy := phase == turnOpenVerdict
	a.TurnBusy = &busy
	a.State, a.Source = "idle", "transcript"
	if busy {
		a.State = "working"
		if !scan.turnStart.IsZero() {
			since := scan.turnStart
			a.TurnOpenSince, a.TurnOpenSinceLowerBound = &since, !scan.turnStartExact
		}
	}
	return state
}

func completeTranscriptTail(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	s, err := f.Stat()
	if err != nil || s.Size() == 0 {
		return false
	}
	last := make([]byte, 1)
	_, err = f.ReadAt(last, s.Size()-1)
	return err == nil && last[0] == '\n'
}

// DeliveryBindingProbe scopes paste recovery to the observed runtime/thread/pane.
// This is input ownership telemetry, never sender authority.
func DeliveryBindingProbe(paths []string) func(string) string {
	return func(name string) string {
		fleet, err := LoadFleet(Paths(paths))
		if err != nil {
			return ""
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		client := bptmux.New()
		state := RuntimeFor(ctx, client, fleet, name)
		a := state.Activity
		// A login hold says nothing about who owns the pane, so it does not
		// withhold the binding a forced message needs (runtimeBlockReason).
		loginHeld := a != nil && a.State == "blocked" && a.Reason == reasonLoginExpired
		if a == nil || a.ThreadID == "" || a.Binding == "" || (a.Reason != "" && !loginHeld) || (a.State != "idle" && a.State != "working" && !loginHeld) {
			return ""
		}
		process, err := client.PaneProcess(ctx, name)
		if err != nil {
			return ""
		}
		return state.Runtime + ":" + a.ThreadID + ":" + strconv.Itoa(process.PID)
	}
}

// ClaudeProjectsRootOf is where an agent's Claude sessions live by its launch
// record, open or closed: its launch user's home for an agent launched with
// --user, bp's own projects root otherwise. A running agent's binding reads
// its live process instead (bptmux.ClaudeProjectsRootFor).
func ClaudeProjectsRootOf(agent Agent) string {
	if agent.Launch != nil {
		return agent.Launch.ProjectsRoot()
	}
	return bptmux.ClaudeProjectsRoot()
}
