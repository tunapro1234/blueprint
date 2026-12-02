package daemon

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"blueprint/internal/book"
	bptmux "blueprint/internal/tmux"
)

// --- merge-sanity: did the agent receive ONE message, or two glued together? --
//
// The pane lock (internal/tmux/panelock.go) closes the hole that produced the
// measured merge: two bp processes pasting into one composer, one Enter submitting
// both. This loop is the part that does not trust that fix to be the last word.
// The delivery path has now drifted twice in ways nobody noticed for days, and both
// times the evidence was sitting in the recipient's own transcript — a record that
// held two senders, or an envelope with its opening bracket cut off. Reading that
// evidence costs one bounded file read per agent per hour.
//
// It reports SHAPES, not suspicions, and only the two that were actually measured:
//
//  1. A truncated envelope: the record's first line begins with the TAIL of a bp
//     envelope ("t-business] BUSINESS → OUTREACH — DUR ..."), so a paste landed on
//     top of something that ate its opening bracket (probot-outreach, 2026-08-17
//     12:53).
//  2. Two envelopes at line starts in ONE record: bp stamps exactly one "[sender] "
//     per delivery, so a second one means two deliveries were submitted together.
//
// What is deliberately NOT a shape: a digest followed by an envelope. bp itself
// composes that as one message — `bp msg` prepends the pending-announcement digest
// to the envelope (cmd/bp: formatDigest + "\n\n[" + sender + "] " + message) — and
// the 590-character record that first looked like a merge on 2026-08-17 was byte
// for byte that composition (236 + 2 + 354). Alarming on it would cry wolf on every
// piggybacked digest, and a watchdog that cries wolf is a watchdog nobody reads.
const (
	// mergeSeenMax bounds the memory of what has already been reported. Two hundred
	// keys is far more than a healthy fleet produces in a lifetime and keeps the
	// state file small enough to read during an incident.
	mergeSeenMax = 200
	// mergeMaxPerSweep bounds one sweep's notices. A delivery path that breaks
	// systematically would otherwise turn one hour's sweep into a flood in
	// server-main's own queue — which is itself a delivery channel.
	mergeMaxPerSweep = 5
	// mergeOverlap is how far each sweep reads BEHIND the watermark, so a record
	// whose write races the sweep cannot slip between two of them. Records land
	// within seconds of their timestamps; five minutes is a wide margin, and the
	// seen set already deduplicates whatever the overlap re-reads.
	mergeOverlap = 5 * time.Minute
)

// truncatedEnvelope matches a first line that STARTS with the tail of an envelope:
// the name and "] " are there, the "[" is not. The match is anchored, so a normal
// envelope ("[probot-business] ...") can never hit it.
//
// The shape of the name is what keeps this from firing on prose. It must look like
// an agent name — lower case, starting with a letter, at least three characters —
// so a numbered line ("I added item 3]") is not mistaken for damage. The
// measured case, "t-business] BUSINESS → OUTREACH ...", is a business agent's name
// with its first two characters eaten.
var truncatedEnvelope = regexp.MustCompile(`^[a-z][a-z0-9._-]{2,23}\] `)

// envelopeLine matches what could be a bp envelope at the beginning of a line:
// a letter-first name of at least three characters. The first version accepted
// `[a-z0-9._-]{1,24}` — digits included — and its first real output was a false
// alarm: a sender writing a NUMBERED LIST ("[1] WIREFRAME ... [2] ...") was read
// as a record with five envelopes (probot-studio, 2026-08-20). Agent names are
// never bare digits, and itemized reports are everyday traffic on this fleet.
//
// The pattern alone is still not the verdict: a candidate only COUNTS as an
// envelope when its name exists in the agentbook (see mergedShape). "[not]" or
// "[ok]" in prose match the shape but no agent answers to them, and the false
// alarm they would raise is the expensive kind — a watchdog whose alarms get
// waved off as "list numbers again" has already stopped guarding the real merge.
var envelopeLine = regexp.MustCompile(`(?m)^\[([a-z][a-z0-9._-]{2,23})\] `)

// mergedShape names the delivery defect in a received text, or "" when the text
// looks like one message. known is the set of agent names the fleet answers to:
// an envelope candidate whose name is not in it is prose, not a delivery.
//
// The truncated-envelope shape deliberately does NOT consult known — a clipped
// name ("t-business") is by definition not in the book, and requiring membership
// would blind the detector to exactly the damage it exists to see.
//
// Carriage returns are folded into newlines first, because that is how a bracketed
// paste's line breaks are RECORDED: the transcript stores "...Agu]\r1) (16 Agu..."
// for a message that held newlines (measured on q163159804 and again here). Without
// the folding, every multi-line delivery would look like a single line and neither
// shape could be seen at all.
func mergedShape(text string, known map[string]bool) string {
	normalized := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	// A leading newline is part of the measured damage rather than a reason to look
	// elsewhere: the record began "\nt-business] ...".
	body := unwrapPaste(strings.TrimLeft(normalized, "\n"))
	normalized = body
	first := body
	if index := strings.IndexByte(body, '\n'); index >= 0 {
		first = body[:index]
	}
	if truncatedEnvelope.MatchString(first) {
		return "torn envelope (first line opens with ']' but has no '[')"
	}
	// Envelopes BELOW a quotation marker do not count. Agents legitimately hand
	// history over verbatim — "HANDOVER: ... --- ORIGINAL TEXT (17 Aug) ---
	// [probot-business] ..." — and the quoted original naturally begins with its
	// own bp envelope. Nine such handovers fired this alarm in one day
	// (2026-08-21, ada), and a detector that accumulates false positives teaches
	// its reader to silence it, which is worse than a silent detector. The real
	// merge class is not lost: a paste race clips or interleaves (shape one), and
	// a raw two-message merge carries no separator line between the envelopes.
	if members, ok := batchMembers(body); ok {
		// bp's own combined paste (msgq batch.go): one envelope per member is
		// the design, not a merge (2026-12-02: a two-member batch to
		// server-main was reported as merged). Each member is still held to
		// one envelope, and the header itself carries none.
		for _, member := range members {
			if envelopeCount(member, known) >= 2 {
				return "two [sender] envelopes in one member of a combined paste"
			}
		}
		return ""
	}
	if envelopeCount(normalized, known) >= 2 {
		return "two [sender] envelopes in one record"
	}
	return ""
}

var (
	pasteOpen  = regexp.MustCompile(`^<pasted_content id="([^"]*)">$`)
	pasteClose = regexp.MustCompile(`^</pasted_content id="([^"]*)">$`)
)

// unwrapPaste removes the tags Claude Code records around a pasted prompt
// (Claude Code 2.1.33x: "<pasted_content id=\"5e55\">" on its own line, the
// paste, then the closing tag with the same id). Without this the first line
// of every pasted delivery is the tag, which hid both a torn envelope and a
// combined paste's header.
func unwrapPaste(text string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) < 2 {
		return text
	}
	open := pasteOpen.FindStringSubmatch(strings.TrimSpace(lines[0]))
	close := pasteClose.FindStringSubmatch(strings.TrimSpace(lines[len(lines)-1]))
	if open == nil || close == nil || open[1] != close[1] {
		return text
	}
	return strings.Join(lines[1:len(lines)-1], "\n")
}

// envelopeCount counts known-sender envelopes at line starts, stopping at the
// first quotation marker.
func envelopeCount(text string, known map[string]bool) int {
	count := 0
	for _, line := range strings.Split(text, "\n") {
		if quoteSeparator.MatchString(line) {
			break
		}
		if match := envelopeLine.FindStringSubmatch(line); match != nil && known[match[1]] {
			count++
		}
	}
	return count
}

var (
	batchHeaderLine    = regexp.MustCompile(`^\[batch (\S+): (\d+) messages delivered together[^\]\n]*\]$`)
	batchSeparatorLine = regexp.MustCompile(`^\[message (\d+) of (\d+), batch (\S+)\]$`)
)

// batchMembers splits a record that is one whole combined paste into its
// members' texts. It accepts only the exact structure bp writes: the header
// as the first line, then separators 1..n of the same batch, in order, with
// nothing but blank lines between the header and the first separator. Any
// other text is not a combined paste and is judged as one record.
func batchMembers(text string) ([]string, bool) {
	lines := strings.Split(text, "\n")
	header := batchHeaderLine.FindStringSubmatch(strings.TrimSpace(lines[0]))
	if header == nil {
		return nil, false
	}
	id, n := header[1], header[2]
	var members []string
	next, started := 1, false
	var b strings.Builder
	for _, line := range lines[1:] {
		if sep := batchSeparatorLine.FindStringSubmatch(strings.TrimSpace(line)); sep != nil && sep[3] == id && sep[2] == n && sep[1] == strconv.Itoa(next) {
			if started {
				members = append(members, b.String())
				b.Reset()
			}
			started = true
			next++
			continue
		}
		if !started {
			if strings.TrimSpace(line) != "" {
				return nil, false
			}
			continue
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	if !started {
		return nil, false
	}
	members = append(members, b.String())
	if strconv.Itoa(len(members)) != n {
		return nil, false
	}
	return members, true
}

// quoteSeparator marks the start of quoted material: a horizontal rule of three
// or more dashes/equals at line start, a ">"-quoted line, or a titled rule
// anywhere in the line ("... --- ORIGINAL TEXT (17 Aug) --- ..." — the
// measured handover shape flows it mid-line). Everything below the first such
// line is somebody's history, not this delivery.
var quoteSeparator = regexp.MustCompile(`^\s*(?:[-=]{3,}|>)|---.+---`)

// mergeScan reads the last day of deliveries for every open agent and reports each
// damaged record ONCE, to the log and to the coordinator (alarm).
//
// Errors are swallowed by design: this is a watchdog, and an agent whose transcript
// cannot be resolved (a Codex pane has none) or whose folder is unknown proves
// nothing about the delivery path. The one thing it must not do is fail the sweep it
// shares a loop with.
func (s *Service) mergeScan(sessions []string, state *busySanityState, now time.Time) {
	fleet, err := book.LoadFleet(book.Paths(s.config.Agentbooks))
	if err != nil {
		return
	}
	known := make(map[string]bool, len(fleet.Agents))
	for name := range fleet.Agents {
		known[name] = true
	}
	seen := make(map[string]bool, len(state.MergeSeen))
	for _, key := range state.MergeSeen {
		seen[key] = true
	}
	// The watermark is what makes SILENCE mean something. The first version of this
	// scan looked back a whole window on its first sweep and promptly reported a
	// record from BEFORE the fix it was deployed to watch — technically true,
	// operationally noise, and exactly the alarm-fatigue class the fleet paid for
	// on 2026-08-17 (a chronic condition reported as an incident teaches everyone
	// to ignore the report). So: the first sweep sets the baseline at deploy time
	// and reports NOTHING — the past has already been examined by the humans who
	// shipped the fix — and every later sweep reads only what arrived since the
	// last one. The overlap guards records whose write races the sweep; the seen
	// set makes the overlap harmless.
	since := now.Add(-mergeOverlap)
	if state.MergeWatermark != "" {
		if mark, err := time.Parse(time.RFC3339, state.MergeWatermark); err == nil && mark.Before(since) {
			since = mark
		}
	}
	baseline := state.MergeWatermark == ""
	defer func() {
		state.MergeWatermark = now.Add(-mergeOverlap).UTC().Format(time.RFC3339)
		if len(state.MergeSeen) > mergeSeenMax {
			state.MergeSeen = state.MergeSeen[len(state.MergeSeen)-mergeSeenMax:]
		}
	}()
	if baseline {
		return
	}
	notices := 0
	for _, session := range sessions {
		folder := fleet.Agents[session].Folder
		if folder == "" {
			continue
		}
		for _, record := range book.RecentUserTexts(bptmux.ClaudeProjectsRoot(), folder, session, since) {
			shape := mergedShape(record.Text, known)
			if shape == "" {
				continue
			}
			key := session + "@" + record.Timestamp.UTC().Format(time.RFC3339)
			if seen[key] {
				continue
			}
			seen[key] = true
			state.MergeSeen = append(state.MergeSeen, key)
			if notices >= mergeMaxPerSweep {
				continue
			}
			notices++
			s.alarm("merge-sanity", mergeMessage(session, record.Timestamp, shape))
		}
	}
}

// mergeMessage is written for a human: which agent, which record, what is wrong
// with it, and what it means for the delivery channel as a whole.
func mergeMessage(agent string, when time.Time, shape string) string {
	return fmt.Sprintf("bp: merged/torn delivery record in %s transcript (%s, %s); bp msg delivery integrity may be compromised — inspect: bp q, bp peek %s",
		agent, when.In(time.Local).Format("2006-01-02 15:04"), shape, agent)
}
