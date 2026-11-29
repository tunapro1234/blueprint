package book

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"blueprint/internal/cache"
	bptmux "blueprint/internal/tmux"
)

// TurnOpen is the SECOND gate on "is this agent working". The first one reads
// the screen (bptmux.Busy), and the screen has a measured blind window: while a
// long assistant message is being STREAMED, the TUI draws no spinner and no
// "esc to interrupt" line at all — nothing a regex could ever match. Measured in
// a lab pane on 2026-08-15 (Claude Code 2.1.233): a single 8373-token answer
// streamed for 147 seconds during which every screen sample read idle. A
// message delivered into that window lands in a working pane.
//
// So when the screen says "idle", the agent's own session file is asked. The
// same measurement gives the rules, and they are structural rather than
// timing-based, because the file is NOT written while a message streams: Claude
// Code buffers a whole assistant message and appends its records when the
// message completes (the two records of that 147-second answer carry timestamps
// 143 seconds apart but hit the disk in the same 43-millisecond burst). The tail
// of the file therefore does not say "how long ago" — it says WHERE IN THE TURN
// the agent is:
//
//	phase                    last decisive record        verdict
//	prompt accepted          user (real prompt)          open
//	thinking / streaming     user (real prompt)          open   (no write at all)
//	tool running             assistant, stop=tool_use    open   (no write for its duration)
//	tool finished            user (tool_result)          open
//	turn over                system/turn_duration        closed
//	turn over (pre-2.1.233)  assistant, stop=end_turn    closed
//	interrupted              user + interruptedMessageId closed
//
// The asymmetry of the decision is the spine of every threshold below. A wrong
// BUSY is harmless — the message waits one more dispatch pass and the queue
// record names the reason — while a wrong IDLE puts text into a pane that is
// mid-turn. Doubt therefore reads as busy: an unknown record type is skipped
// rather than trusted, and a stop_reason nobody has seen before counts as open.
// The one thing that must not happen is doubt lasting forever, which is what
// turnOpenCeiling bounds.
//
// Every uncertainty that is not doubt about the PHASE — no folder in the
// agentbook, no resolvable session file (a Codex pane has none), an unreadable
// or unparsable file — returns false and leaves the screen's verdict standing.
// That is the same philosophy as the delivery witness: this gate may only ever
// ADD busy, never take a verdict away from the gate that came before it.
func TurnOpen(projectsRoot, folder, agent string, now time.Time) bool {
	dir := FirstPath(folder)
	if dir == "" || agent == "" {
		return false
	}
	path, ok := bptmux.ResumeSessionPath(projectsRoot, dir, agent)
	if !ok {
		return false
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	age := now.Sub(info.ModTime())
	if age < 0 {
		age = 0 // a clock that runs behind the writer's is not evidence of anything
	}
	// The mtime bound comes first, and it is what keeps this gate cheap: an agent
	// whose FILE has not been written to in a quarter of an hour cannot hold any
	// record younger than that, so it is answered with a single stat — and that
	// is most of the fleet most of the time. It is only the outer bound, though:
	// the real ceiling is measured inside the tail, against the decisive record's
	// own timestamp. mtime alone was the reference at first, and it lied within
	// hours of shipping (see turnOpenCeiling).
	if age > turnOpenCeiling {
		return false
	}
	// The tail decides whenever it CAN. The freshness shortcut below used to run
	// first and answer "open" on mtime alone, which made this gate fire on writes
	// that are not turns at all: Claude Code appends timestamp-less metadata
	// records (bridge-session, agent-name, mode, permission-mode) to session files
	// long after the last turn ended, and each one of them read as a working
	// agent for five seconds.
	//
	// That is the SAME refutation turnOpenCeiling carries in its own comment —
	// mtime says something wrote the FILE, never that the TURN moved — applied
	// there in August and left standing here. server-main measured the live
	// consequence on 2026-08-28: the busy-sanity counter was filling with samples
	// that had no turn behind them, so the screen could never agree with them and
	// the watchdog blamed the screen signature. Two gates, one of them counting
	// phantoms, and the alarm pointed at the wrong one.
	open, decisive := tailTurnPhase(path, now)
	if decisive {
		return open
	}
	// Undecidable tail. THIS is what the freshness window is for and all it is
	// for: a read that lands inside a write burst can see a torn tail — the answer
	// written, its end marker not yet — and doubt about the phase reads as busy.
	// Outside the window an undecidable tail is not doubt, it is a file with no
	// recent turn in it.
	return age <= turnOpenFresh
}

const (
	// turnOpenCeiling bounds how long a structurally open turn may keep an agent
	// busy. Without it a turn that ended without ever recording an end — a killed
	// pane, a crashed CLI, a session file left mid-turn (one such tail was found
	// in the fleet on 2026-08-15: -srv-compec, last record a tool_result, 17
	// minutes cold) — would block that agent's queue forever.
	//
	// It is measured against the longest blind stretch a HEALTHY turn can have.
	// The lab turn produced 8373 output tokens in 147 seconds (~57 tok/s) with no
	// write; a reply running into the 32k output cap is therefore ~9.5 minutes of
	// silence. 15 minutes clears that with margin and matches msgq's witnessWindow,
	// so no record can be held by this gate longer than the window in which the
	// transcript witness would settle it anyway.
	//
	// WHAT IT COUNTS FROM: the decisive record's own timestamp, never the file's
	// mtime. The first version counted from mtime and was refuted the same day it
	// shipped: Claude Code appends timestamp-LESS metadata records (last-prompt,
	// agent-name, mode, permission-mode, bridge-session) to session files long
	// after their last turn, so two agents whose half-finished turns were days old
	// (compec-mail 08-03, probot-vitrin 08-11) read "working" for exactly fifteen
	// minutes after every metadata touch — server-main predicted both flips to the
	// minute from the mtimes. Same lesson as the streaming measurement, from the
	// other side: mtime says something wrote the FILE, never that the TURN moved.
	turnOpenCeiling = 15 * time.Minute
	// turnOpenFresh is the "written just now, do not think about it" shortcut. A
	// turn's records land in one burst (the 16 KB answer, its turn_duration and
	// four meta records were written 43 ms apart), so a read that lands INSIDE a
	// burst can see a tail that is torn: the answer written but its end marker
	// not yet. 5 seconds is a hundred times the measured burst and costs nothing
	// but calling a just-finished agent busy for one heartbeat.
	turnOpenFresh = 5 * time.Second
	// turnOpenTailBytes bounds the read. Only the LAST decisive record matters, so
	// this window is much smaller than TranscriptTailBytes, which has to hold a
	// delivery for fifteen minutes of growth. It still has to be generous: a single
	// tool_result line runs to hundreds of KiB (q163159804), and the record that
	// decides the verdict may be one of those. 1 MiB covers the measured ones and
	// keeps `bp status` at ~1 MiB per agent, read from page cache.
	turnOpenTailBytes = 1024 * 1024
	// turnUnsentGrace is how long a prompt with no API request after it still
	// counts as a turn starting. Claude Code records the request within
	// milliseconds of the prompt (measured 2026-11-04: 50-160 ms), so two
	// minutes only covers a slow write, never a real turn.
	turnUnsentGrace = 2 * time.Minute
)

// turn verdicts. none means "this record says nothing about the phase".
const (
	turnNone = iota
	turnOpenVerdict
	turnClosedVerdict
	turnUncertainVerdict
	// turnUnsentVerdict: the last decisive record is a prompt, the transcript
	// does record API requests, and none was made after the prompt. Claude Code
	// writes such a prompt on its own after a resume (server-3dprinter,
	// 2026-11-04 13:15: a <task-notification> about background tasks the
	// reboot killed) and then waits at an empty composer; the agent read as
	// working until someone forced a message through. See settleUnsent.
	turnUnsentVerdict
)

// settleUnsent turns an unsent-prompt verdict into open while the prompt is
// young enough to be a turn still starting, and closed after that.
func settleUnsent(verdict int, stamp, now time.Time) int {
	if verdict != turnUnsentVerdict {
		return verdict
	}
	if !stamp.IsZero() && now.Sub(stamp) > turnUnsentGrace {
		return turnClosedVerdict
	}
	return turnOpenVerdict
}

// tailTurnPhase reads the bounded tail and returns the verdict of the LAST
// decisive record in it, aged against that record's OWN timestamp. Records are
// classified going forward and the verdict is overwritten, which is the same
// thing as scanning backwards without having to hold the tail in memory.
//
// It reads the tail and reports the turn's phase, plus whether the
// tail could answer AT ALL. The second value is the whole point: "no decisive
// record in this window" and "the turn has ended" are different facts, and the
// caller treats them differently — the first one is doubt, and doubt inside a
// write burst reads as busy.
//
// An unreadable file is undecidable rather than closed, for the same reason: it
// is a failure to look, not an observation.
func tailTurnPhase(path string, now time.Time) (open, decisive bool) {
	verdict, stamp, err := readTurnPhase(path)
	if err != nil || verdict == turnNone {
		return false, false
	}
	verdict = settleUnsent(verdict, stamp, now)
	if verdict == turnUncertainVerdict {
		return true, true
	}
	if verdict != turnOpenVerdict {
		return false, true
	}
	if stamp.IsZero() {
		return true, true
	}
	return now.Sub(stamp) <= turnOpenCeiling, true
}

// readTurnPhase returns event time separately from file mtime. A truncated or
// unreadable tail cannot provide an idle verdict to unattended callers.
func readTurnPhase(path string) (int, time.Time, error) {
	scan, err := readTurnScan(path)
	return scan.verdict, scan.stamp, err
}

// turnScan is everything one pass over a transcript tail yields. verdict and
// stamp are the phase (see tailTurnPhase); the other two fields only describe,
// they never change the phase.
type turnScan struct {
	verdict int
	stamp   time.Time
	// turnStart is the timestamp of the record that opened the turn still
	// open at the end of the tail, zero when the last turn is closed. It is
	// what lets a queue reason say how long an agent has been working.
	turnStart time.Time
	// turnStartExact is false when the tail window began inside that turn, so
	// turnStart is only a lower bound of its age.
	turnStartExact bool
	// authFailedAt is the newest main-chain API error that is an
	// authentication failure ("Login expired · Please run /login") and that no
	// real answer followed. Zero when there is none.
	authFailedAt time.Time
}

// readTurnScan is readTurnPhase with the descriptive fields, cached together.
func readTurnScan(path string) (turnScan, error) {
	info, err := os.Stat(path)
	if err != nil {
		return turnScan{verdict: turnNone}, err
	}
	turnPhases.Lock()
	entry, ok := turnPhases.entries[path]
	turnPhases.Unlock()
	if ok && entry.size == info.Size() && entry.modified.Equal(info.ModTime()) {
		return entry.scan, entry.err
	}
	scan, err := scanTurn(path)
	turnPhases.Lock()
	if len(turnPhases.entries) > 256 {
		turnPhases.entries = map[string]turnPhaseEntry{}
	}
	turnPhases.entries[path] = turnPhaseEntry{size: info.Size(), modified: info.ModTime(), scan: scan, err: err}
	turnPhases.Unlock()
	return scan, err
}

// turnPhases caches readTurnPhase by path, size and modification time: the
// verdict is a pure function of the transcript bytes, transcripts only grow,
// and the daemon asks for every attached agent every few seconds.
var turnPhases = struct {
	sync.Mutex
	entries map[string]turnPhaseEntry
}{entries: map[string]turnPhaseEntry{}}

type turnPhaseEntry struct {
	size     int64
	modified time.Time
	scan     turnScan
	err      error
}

func scanTurnPhase(path string) (int, time.Time, error) {
	scan, err := scanTurn(path)
	return scan.verdict, scan.stamp, err
}

func scanTurn(path string) (turnScan, error) {
	none := turnScan{verdict: turnNone}
	file, err := os.Open(path)
	if err != nil {
		return none, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return none, err
	}
	if info.Size() > 0 {
		last := make([]byte, 1)
		if _, err := file.ReadAt(last, info.Size()-1); err != nil || last[0] != '\n' {
			return none, fmt.Errorf("incomplete transcript tail")
		}
	}
	partial := info.Size() > turnOpenTailBytes
	if partial {
		if _, err = file.Seek(info.Size()-turnOpenTailBytes, io.SeekStart); err != nil {
			return none, err
		}
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	if partial {
		scanner.Scan()
	}
	verdict, stamp := turnNone, time.Time{}
	// lastRequest is the newest API request seen anywhere in the tail. Claude
	// Code writes it just BEFORE the prompt line in file order, so it is
	// compared by timestamp, not by position. prompt marks a decisive record
	// that is a real prompt (not a tool_result, which is answered mid-turn).
	var lastRequest time.Time
	sawRequest, prompt := false, false
	var manualCompactAt time.Time
	compactSummary := false
	var turnStart, authFailedAt time.Time
	turnStartExact, sawClose := false, !partial
	for scanner.Scan() {
		line := scanner.Bytes()
		if at, ok := apiRequestTime(line); ok {
			sawRequest = true
			if at.After(lastRequest) {
				lastRequest = at
			}
			continue
		}
		if cache.DefinitelyOtherCompactRecordType(line, "system", "user", "assistant") {
			continue
		}
		rowDecoded := len(line) <= 4*1024 || cache.HasCompactRecordTypePrefix(line, "system", "user", "assistant") || cache.MayHaveRecordType(line, "system", "user", "assistant")
		if rowDecoded && bytes.HasPrefix(bytes.TrimLeft(line, " \t"), []byte("{")) {
			row, ok := decodeTurnRecord(line)
			rowDecoded = ok
			if rowDecoded {
				if !row.IsSidechain {
					ts, _ := time.Parse(time.RFC3339Nano, row.Timestamp)
					if row.Type == "system" && row.Subtype == "compact_boundary" {
						manualCompactAt, compactSummary = time.Time{}, false
						if row.CompactMetadata.Trigger == "manual" {
							manualCompactAt = ts
						}
					} else if !manualCompactAt.IsZero() {
						if row.Type == "user" && row.IsCompactSummary {
							compactSummary = true
						}
						if compactSummary && row.Type == "user" && !row.IsMeta && !ts.Before(manualCompactAt) && compactCommandCompleted(row.Message.Content) {
							verdict, stamp, turnStart, sawClose = turnClosedVerdict, ts, time.Time{}, true
							manualCompactAt = time.Time{}
							continue
						}
						// A new actual turn invalidates the pending compact completion.
						// Compaction can replay older records; those are not new work.
						if v, _ := classifyTurnRecordValue(row); v != turnNone && ts.After(manualCompactAt) {
							manualCompactAt = time.Time{}
						}
					}
				}
				if !row.IsSidechain && row.Type == "assistant" {
					// An authentication failure is recorded as a synthetic
					// assistant message; any real answer after it means the
					// session can talk to the API again.
					if row.IsAPIErrorMessage && apiErrorKind(row.Error) == authFailedError {
						authFailedAt, _ = time.Parse(time.RFC3339Nano, row.Timestamp)
					} else if !row.IsAPIErrorMessage {
						authFailedAt = time.Time{}
					}
				}
				if v, ts := classifyTurnRecordValue(row); v != turnNone {
					verdict = v
					stamp, _ = time.Parse(time.RFC3339Nano, ts)
					if v == turnClosedVerdict {
						turnStart, sawClose = time.Time{}, true
					} else if turnStart.IsZero() {
						turnStart, turnStartExact = stamp, sawClose
					}
					prompt = row.Type == "user" && v == turnOpenVerdict && !toolResult(row.Message.Content)
					if row.Type == "assistant" && v == turnOpenVerdict && row.Message.StopReason != "tool_use" {
						verdict = turnUncertainVerdict
					}
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return none, err
	}
	if verdict == turnOpenVerdict && prompt && sawRequest && !stamp.IsZero() && lastRequest.Before(stamp) {
		verdict = turnUnsentVerdict
	}
	return turnScan{verdict: verdict, stamp: stamp, turnStart: turnStart, turnStartExact: turnStartExact, authFailedAt: authFailedAt}, nil
}

// authFailedError is the "error" value Claude Code puts on the synthetic
// assistant record of a request refused for authentication ("Login expired ·
// Please run /login", "Not logged in", "OAuth session expired"), measured on
// Claude Code 2.1.332. The record carries stop_reason "stop_sequence" and a
// system/turn_duration follows it, so the turn is closed; what this marks is
// that the NEXT prompt will fail the same way until the login is renewed.
const authFailedError = "authentication_failed"

// apiErrorKind decodes the "error" field of a transcript record. It is kept raw
// in turnRecord because other record kinds may carry an object there, and a
// type mismatch must not make the whole record undecodable.
func apiErrorKind(raw json.RawMessage) string {
	var kind string
	if json.Unmarshal(raw, &kind) != nil {
		return ""
	}
	return kind
}

// apiRequestPrefix opens every "api-request" record Claude Code writes when it
// sends a request (2.1.309 onward). Older transcripts have none, and the
// unsent-prompt rule then never applies.
var apiRequestPrefix = []byte(`{"type":"api-request",`)

func apiRequestTime(line []byte) (time.Time, bool) {
	if !bytes.HasPrefix(bytes.TrimLeft(line, " \t"), apiRequestPrefix) {
		return time.Time{}, false
	}
	var row struct {
		Timestamp string `json:"timestamp"`
	}
	if json.Unmarshal(line, &row) != nil {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, row.Timestamp)
	return at, err == nil
}

// toolResult reports whether a user record's content is a tool result.
func toolResult(content json.RawMessage) bool {
	var blocks []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return false
	}
	for _, block := range blocks {
		if block.Type == "tool_result" {
			return true
		}
	}
	return false
}

// turnRecord is the part of a transcript record this gate reads. Everything else
// in the line — usage counters, attachments, the answer itself — is ignored.
type turnRecord struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype"`
	IsSidechain bool   `json:"isSidechain"`
	IsMeta      bool   `json:"isMeta"`
	// InterruptedMessageID is present ONLY on the record Claude Code writes when
	// a turn is interrupted, which makes it the reliable half of that detection.
	InterruptedMessageID string `json:"interruptedMessageId"`
	// IsCompactSummary marks the "This session is being continued..." user record
	// that /compact writes. It is not a prompt anyone is answering.
	IsCompactSummary bool `json:"isCompactSummary"`
	// IsAPIErrorMessage marks the synthetic assistant record Claude Code writes
	// when a request failed for good (authentication, usage limit, server
	// unreachable after retries); Error names the failure.
	IsAPIErrorMessage bool            `json:"isApiErrorMessage"`
	Error             json.RawMessage `json:"error"`
	CompactMetadata   struct {
		Trigger string `json:"trigger"`
	} `json:"compactMetadata"`
	// Timestamp is when the record was RECORDED (not written — a streamed answer's
	// records carry timestamps minutes apart and hit the disk together). It is
	// what the ceiling measures against.
	Timestamp string `json:"timestamp"`
	Message   struct {
		Role       string          `json:"role"`
		StopReason string          `json:"stop_reason"`
		Content    json.RawMessage `json:"content"`
	} `json:"message"`
}

// interruptedPrefix is what the interrupt record carries as its only text block:
// "[Request interrupted by user]" or "[Request interrupted by user for tool
// use]". It is checked on the DECODED content of a user record, never on the raw
// line, because transcripts quote that string all the time — this very package
// was written in a session whose own tool output contains it, and a raw-substring
// test would have read a working agent as idle.
const interruptedPrefix = "[Request interrupted"

// classifyTurnRecord maps one transcript line to a phase verdict.
//
// Records that belong to a Task subagent (isSidechain) are skipped: they run
// INSIDE a tool call of the main chain, so their own end_turn says nothing about
// the turn that is waiting for them — reading one would call a working agent
// idle at exactly the moment it is busiest.
//
// Injected user records (isMeta) are skipped for the mirror-image reason: the
// "<system-reminder> The user named this session ..." line is written when a
// session OPENS, and treating it as a prompt would make every freshly opened
// agent look mid-turn until the ceiling expired — bp opens agents and briefs
// them seconds later, so that false busy would be felt on every open.
//
// Unknown types (bridge-session, queue-operation, ai-title, last-prompt, mode,
// permission-mode, attachment, file-history-snapshot, custom-title, summary, and
// whatever the next Claude Code version adds) fall through as "says nothing".
// That is deliberate: an unrecognised record must not be able to overwrite the
// verdict of the record that actually knows.
func classifyTurnRecord(line []byte) (int, string) {
	if !bytes.HasPrefix(bytes.TrimLeft(line, " \t"), []byte("{")) {
		return turnNone, ""
	}
	record, ok := decodeTurnRecord(line)
	if !ok {
		return turnNone, ""
	}
	return classifyTurnRecordValue(record)
}

func classifyTurnRecordValue(record turnRecord) (int, string) {
	if record.IsSidechain {
		return turnNone, ""
	}
	switch record.Type {
	case "system":
		// turn_duration is written the instant a turn ends, and it is the only
		// system record that means anything here (local_command and friends are
		// noise from slash commands).
		if record.Subtype == "turn_duration" {
			return turnClosedVerdict, record.Timestamp
		}
		return turnNone, ""
	case "user":
		if record.InterruptedMessageID != "" || interruptedText(record.Message.Content) {
			return turnClosedVerdict, record.Timestamp
		}
		if record.IsMeta {
			return turnNone, ""
		}
		// /compact leaves user records nobody is answering, and they held this
		// fleet's own control agent "working" for 6.5 measured minutes on
		// 2026-08-22 (message 12:14, compact 12:08 — the queue waited on the
		// ceiling while the pane sat at an empty composer). The continuation
		// summary carries isCompactSummary; the slash-command echoes
		// ("<command-name>...", "<local-command-stdout>...") carry no flag but
		// no other record starts with those tags. None of them is a prompt: in
		// a manual compact the turn-closing records before the boundary keep
		// the verdict, and in an auto-compact mid-turn the surrounding tool
		// records do — either way the record that knows the phase still wins.
		if record.IsCompactSummary || localCommandEcho(record.Message.Content) {
			return turnNone, ""
		}
		// A real prompt and a tool_result are the same thing to this gate: the
		// agent has been handed something and no answer has been recorded yet.
		return turnOpenVerdict, record.Timestamp
	case "assistant":
		if turnEndingStop[record.Message.StopReason] {
			return turnClosedVerdict, record.Timestamp
		}
		// stop_reason "tool_use" is a turn that continues, and an empty or
		// unrecognised one is a doubt — both read as open.
		return turnOpenVerdict, record.Timestamp
	}
	return turnNone, ""
}

// turnEndingStop lists the stop reasons that hand control back to the human.
// Anything outside it — "tool_use", an absent value, a reason a later model
// introduces — counts as a turn still running, which is the harmless mistake.
var turnEndingStop = map[string]bool{
	"end_turn":      true,
	"stop_sequence": true,
	"max_tokens":    true,
	"refusal":       true,
}

// localCommandEcho reports whether a user record is a slash command's local echo
// rather than a prompt. Checked on the DECODED content for the same reason as
// interruptedText: transcripts quote these tags constantly.
func localCommandEcho(content json.RawMessage) bool {
	for _, text := range contentTexts(content) {
		trimmed := strings.TrimSpace(text)
		if strings.HasPrefix(trimmed, "<command-name>") ||
			strings.HasPrefix(trimmed, "<local-command-stdout>") ||
			strings.HasPrefix(trimmed, "<local-command-caveat>") {
			return true
		}
	}
	return false
}

// A completed LOCAL /compact command, observed in native Claude transcripts.
// Only used after a manual boundary and summary, never as a standalone idle cue.
func compactCommandCompleted(content json.RawMessage) bool {
	for _, text := range contentTexts(content) {
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\x1b[2m", ""), "\x1b[22m", "")
		if strings.TrimSpace(text) == "<local-command-stdout>Compacted (ctrl+o to see full summary)</local-command-stdout>" {
			return true
		}
	}
	return false
}

// contentTexts decodes a user record's content into its text pieces. Both
// measured shapes are read: a plain string (older records) and a list of text
// blocks.
func contentTexts(content json.RawMessage) []string {
	if len(content) == 0 {
		return nil
	}
	var text string
	if json.Unmarshal(content, &text) == nil {
		return []string{text}
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return nil
	}
	texts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "text" {
			texts = append(texts, block.Text)
		}
	}
	return texts
}

// interruptedText reports whether a user record's content is the interrupt
// marker. The content is a list of text blocks in every interrupt record
// measured, but older records store plain strings, so both shapes are read.
func interruptedText(content json.RawMessage) bool {
	for _, text := range contentTexts(content) {
		if strings.HasPrefix(strings.TrimSpace(text), interruptedPrefix) {
			return true
		}
	}
	return false
}

// TurnOpenProbe builds the function msgq.Queue.TurnOpen and the CLI expect. Like
// DeliveryWitness it re-reads the agentbooks on every call, because the fleet
// changes under a long-running daemon, and answers false for anything it cannot
// resolve.
func TurnOpenProbe(agentbooks []string, projectsRoot string) func(agent string) bool {
	return func(name string) bool {
		fleet, err := LoadFleet(Paths(agentbooks))
		if err != nil {
			return true
		}
		_, ok := fleet.Agents[name]
		if !ok {
			return true
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		state := RuntimeFor(ctx, bptmux.New(), fleet, name)
		return state.Activity == nil || state.Activity.State != "idle"
	}
}
