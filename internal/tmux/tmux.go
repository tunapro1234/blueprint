package tmux

import (
	"blueprint/internal/harness"
	"blueprint/internal/messagetext"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"blueprint/internal/identity"
	"blueprint/internal/userhome"
)

var promptLine = regexp.MustCompile("^(?:\x1b\\[[0-9;]*m|[\t ])*[❯›](?:\x1b\\[[0-9;]*m)?")

// Typing reports whether the final rendered composer line contains real text.
// Older prompt lines are deliberately ignored.
func Typing(pane string) bool {
	if agyPhase(pane) != "" {
		box, _, ok := agyComposerBox(pane)
		return !ok || box != ""
	}
	if box, _, ok := codexComposerBox(pane); ok {
		return stripSpace(box) != ""
	}
	if box, _, ok := claudeComposerBoxAt(pane); ok {
		return stripSpace(box) != ""
	}
	if claudeComposerCut(pane) {
		return true
	}
	return composerContent(pane) != ""
}

// composerContent returns the whitespace-stripped text of the final rendered
// composer line, after the prompt marker, with dim placeholder/ghost text and
// ANSI colour removed. NBSP counts as whitespace (unicode.IsSpace covers it),
// so an "empty" composer padded with NBSP returns "".
func composerContent(pane string) string {
	var composer string
	for _, line := range strings.Split(pane, "\n") {
		if promptLine.MatchString(line) {
			composer = line
		}
	}
	if composer == "" {
		return ""
	}
	if HermesPane(pane) {
		// Hermes renders placeholder and ghost text ITALIC (\x1b[3m), not dim,
		// so StripDim below leaves it standing and it would count as typed
		// text. And the text ROTATES: the idle composer shows "Ask anything,
		// or type / for commands…" on some panes and a suggestion like "Draft
		// a reply to the last email in my inbox" on others (both measured
		// 2026-08-22 — blueprint-hermes-test and probot-outreach-ig-error,
		// same wrapper byte for byte: "\x1b[38;5;230m❯ \x1b[3m\x1b[38;5;136m…
		// \x1b[0m"). A text allowlist therefore cannot work — the first
		// version matched only the "Ask anything" sentence, and the first
		// five real Hermes agents opened on this fleet all queued forever
		// behind "composer contains foreign text" over a suggestion nobody
		// typed. The ATTRIBUTE is the signature: italic is Hermes' "this is
		// not input", exactly as dim is Claude's, so italic segments are
		// removed the same way — but only on a pane the screen proves is
		// Hermes, because in a foreign TUI italic could be anybody's real
		// text.
		composer = hermesGhostSeg.ReplaceAllString(composer, "")
	}
	composer = StripDim(composer) // dim placeholder/ghost text is NOT real input (2026-07-10)
	after := promptLine.ReplaceAllString(composer, "")
	if CodexPane(pane) && codexPlaceholderOnly(after) {
		// Codex has a placeholder sentence of its own ("Ask Codex to do
		// anything"), and an idle composer that reads as OCCUPIED blocks its
		// own agent's queue behind text nobody typed — the Hermes lesson,
		// applied before it can be relearned on Codex.
		return ""
	}
	if hermesPlaceholderOnly(after) {
		// The text fallback still matters: most captures in this package are
		// PLAIN (capture-pane without -e), and there the italic wrapper is
		// gone — the "Ask anything" sentence is all there is to recognise.
		return ""
	}
	return stripSpace(after)
}

var codexChip = harness.CodexScreen.PasteChip

// codexPasteChip reports whether Codex's large-paste placeholder chip is present
// in the composer. Codex replaces a large (>~1024 char) bracketed paste with a
// "[Pasted Content N chars]" chip instead of rendering the literal text, so the
// space-collapsed composerContent can never equal the literal message and
// submit()'s retry guard would otherwise bail without pressing Enter again. This
// detector lets submit() recognize the composer still holds OUR own unsubmitted
// paste so it keeps pressing Enter until the composer clears.
//
// Live-observed Codex mechanics (v0.144.x), which drive the shape of this
// matcher:
//   - A fresh large paste renders as the COLLAPSED chip "› [Pasted Content 1024
//     chars]" on a single line (the count is capped at 1024 and is unreliable —
//     a 1216- and a 2000-char paste both report 1024 — so it is matched only as
//     \d+, never compared to len(message)).
//   - The FIRST Enter does NOT submit; it EXPANDS the chip, revealing the >1024
//     overflow tail after the label. The styled chip label then WRAPS across two
//     rendered rows (".. Content 1024" / "chars] <overflow…>"), so the label is
//     no longer a single line and the trailing prompt line is not the whole chip.
//   - A FURTHER Enter submits the expanded paste and clears the composer.
//
// To count both the collapsed and expanded/wrapped forms as "holds our paste",
// detection joins every rendered row from the final prompt line to the end of the
// pane (composer + overflow + status line, never the transcript above), strips
// dim/ANSI and the prompt marker, and matches the chip label anywhere with
// whitespace-tolerant spacing (\s+) so a wrap splitting "1024␤chars]" still
// matches. A message that merely contains the word "Pasted" lacks the bracketed
// "[Pasted Content N chars]" form and does not match.
func codexPasteChip(pane string) bool {
	tail, ok := composerTail(pane)
	return ok && codexChip.MatchString(tail)
}

// claudeChip matches Claude Code's own large/multiline paste placeholder
// ("[Pasted text #1 +2 lines]"). Like the Codex chip it stands IN PLACE of the
// literal message, so a composer showing it is holding OUR paste even though
// composerContent can never equal the message.
var claudeChip = harness.ClaudeScreen.PasteChip

// claudePasteChip reports whether the composer shows Claude's paste placeholder.
// It is used only to CLASSIFY what the composer holds (classifyComposer), never
// to authorize another Enter: composerHoldsMessage deliberately stays limited to
// the literal text and the Codex chip, whose retry mechanics are known.
func claudePasteChip(pane string) bool {
	tail, ok := composerTail(pane)
	return ok && claudeChip.MatchString(tail)
}

// composerTail joins every rendered row from the final prompt line to the end of
// the pane (composer + overflow + status line, never the transcript above) with
// dim/ANSI and the prompt marker removed, so a chip label split by a wrap still
// matches as one string. ok is false when the pane has no prompt line at all.
func composerTail(pane string) (string, bool) {
	lines := strings.Split(pane, "\n")
	last := -1
	for i, line := range lines {
		if promptLine.MatchString(line) {
			last = i
		}
	}
	if last < 0 {
		return "", false
	}
	var b strings.Builder
	for _, line := range lines[last:] {
		b.WriteString(promptLine.ReplaceAllString(StripDim(line), ""))
		b.WriteByte(' ') // a wrap between rows is whitespace, not a join
	}
	return b.String(), true
}

// codexBusyQueuePhrase is the dim footer affordance a BUSY Codex renders under
// the composer: while a turn is running, Enter does NOT submit (it only expands
// the paste chip) and the message must instead be pushed into Codex's OWN native
// queue with Tab. The footer reads "tab to queue message".
var codexBusyQueuePhrase = harness.CodexScreen.BusyQueuePhrase

// codexBusyQueue reports whether the pane shows Codex's busy-composer queue
// affordance, meaning submit() must press Tab (native-queue) rather than Enter.
//
// The phrase is matched on the RAW pane (it is dim-rendered, and StripDim would
// delete it), then gated against false positives: the affordance is a dim footer
// line, so it disappears under StripDim. A user message that merely contains the
// literal words "tab to queue message" is NOT dim, survives StripDim, and is
// therefore rejected. (Codex hides large pastes behind a chip, so such text can
// only reach the composer as a small literal message — still guarded here.)
// Codex-only by construction: Claude never renders this phrase, so a Claude
// target can never be sent Tab.
func codexBusyQueue(pane string) bool {
	if !strings.Contains(pane, codexBusyQueuePhrase) {
		return false
	}
	// Dim footer -> removed by StripDim. If it survives, it is literal composer
	// content (a user message), not the affordance: reject.
	return !strings.Contains(StripDim(pane), codexBusyQueuePhrase)
}

// composerHoldsMessage reports whether the composer still holds exactly our
// unsubmitted message: the FULL box content, the literal text on the final row
// (space-collapsed match), or the Codex large-paste chip that stands in for it.
// When true, pressing Enter again is safe; when false the composer either
// cleared (submitted) or a user edited it, and no key may be sent.
//
// The box is consulted first and only ever WIDENS the answer, and only on proof:
// a message that WRAPPED across several rows has no single row equal to it, so
// the row-only test used to bail without pressing Enter again and leave the
// message hanging. The box compares the whole content, which is exactly the
// evidence needed to press Enter on our own multi-row paste.
func composerHoldsMessage(pane, want string) bool {
	return composerHoldsMessageAtWidth(pane, want, 0)
}

// composerHoldsMessageAtWidth takes the message as injected, not stripped: a
// Claude viewport is judged by how the real text wraps at paneWidth.
func composerHoldsMessageAtWidth(pane, message string, paneWidth int) bool {
	want := stripSpace(message)
	if box, ok := composerBoxText(pane); ok && box == want {
		return true
	}
	if claudeComposerTailMatches(pane, message, paneWidth) {
		return true
	}
	if codexComposerTailMatches(pane, want) {
		return true
	}
	return composerContent(pane) == want || pasteChip(pane)
}

// composerVerdict classifies what the composer holds right after we pasted a
// message into it.
type composerVerdict int

const (
	// composerCleared: nothing is typed. After the composer was seen holding our
	// message this is a submit; before that it proves nothing either way.
	composerCleared composerVerdict = iota
	// composerMine: our message, in one of the forms a TUI renders it in — the
	// literal text, a Codex/Claude paste chip standing in for it, the first
	// rendered row of a message that WRAPPED (a prefix), or our text with
	// something appended (a user typing after our injection).
	composerMine
	// composerOther: content that has nothing to do with our message. Our paste
	// never landed — this is proof of failure, not ambiguity. It is the state the
	// 2026-08-01 incident left behind: a 600-character brief was "sent" while the
	// composer held a 12-character fragment from an earlier interaction.
	composerOther
)

// classifyComposer compares the rendered composer against the whitespace-stripped
// message we injected. The prefix tests run in BOTH directions so neither a
// wrapped render (we see only the first row) nor a user's later keystrokes (our
// text plus theirs) is ever mistaken for a foreign composer: only content with no
// relation at all to ours is called composerOther, because that verdict makes the
// caller queue the message for another delivery attempt.
// When the composer BOX can be read it is preferred over the single row, because
// it is the complete content: a message that merely WRAPPED reads as an exact
// match instead of a prefix, and text that is genuinely unrelated is recognised
// as such even when its first row happens to start like ours.
func classifyComposer(pane, want string) composerVerdict {
	return classifyComposerAtWidth(pane, want, 0)
}

// classifyComposerAtWidth takes the message as injected; see
// composerHoldsMessageAtWidth.
func classifyComposerAtWidth(pane, message string, paneWidth int) composerVerdict {
	want := stripSpace(message)
	if pasteChip(pane) {
		return composerMine
	}
	if claudeComposerTailMatches(pane, message, paneWidth) {
		return composerMine
	}
	if codexComposerTailMatches(pane, want) {
		return composerMine
	}
	if box, top, ok := claudeComposerBoxAt(pane); ok && claudeBoxMarked(pane, top, box) {
		// Only part of the composer is in view and it is not our tail: that
		// proves nothing about the rest, and composerOther would be read as
		// proof that the paste never entered. Mine-but-unowned presses no key
		// and leaves the verdict to the witness.
		return composerMine
	}
	if claudeComposerCut(pane) {
		// The same for a box whose bottom is cut off by a short pane.
		return composerMine
	}
	got, boxed := composerJudgeText(pane)
	if !boxed {
		got = composerContent(pane)
	}
	if got == "" {
		return composerCleared
	}
	if got == want || strings.HasPrefix(want, got) || strings.HasPrefix(got, want) {
		return composerMine
	}
	// The SUBMIT-time twin of the wide-rune rule in classifyPaste, and the half
	// that was missing until 2026-08-24. A message carrying emoji renders with a
	// character missing once the composer WRAPS it ("invisible" -> "invisble",
	// measured on eight of probot-outreach's 68-column panes), so this exact
	// comparison called our own paste FOREIGN, submit() never verified, and the
	// record fell out through the one silent path in the delivery layer
	// (stuckUnresolved -> ErrTyping, which records no reason and no attempt).
	// Eight panes sat with the message in the composer and the queue said
	// nothing at all.
	//
	// The lab missed it because a 200-column pane does not wrap that message: the
	// gate fix alone looked sufficient there. Same message, narrower pane,
	// different answer — which is why the environment that produces a bug is the
	// one that must confirm its fix.
	if hasWideRunes(want) && relatedPaste(got, want) {
		return composerMine
	}
	return composerOther
}

// composerTrail inspects the rendered lines between the final composer line
// (last ❯/› prompt) and the bottom border of the composer box (a run of ─/━).
// It reports how many trailing EMPTY lines sit there — each one is a literal
// newline in the composer, the signature of a paste-detected Enter. A long
// single-line message that merely WRAPS renders non-empty continuation lines;
// any non-empty line in the gap sets foreign instead, because it may be user
// text or wrap and must never be backspaced or submitted. found is false when
// no border follows the prompt (unfamiliar UI); callers should then fall back
// to the plain behavior.
func composerTrail(pane string) (empty int, foreign, found bool) {
	lines := strings.Split(pane, "\n")
	last := -1
	for i, line := range lines {
		if promptLine.MatchString(line) {
			last = i
		}
	}
	if last < 0 {
		return 0, false, false
	}
	var gap []string
	for _, line := range lines[last+1:] {
		s := stripSpace(StripDim(line))
		if isComposerBorder(s) {
			found = true
			break
		}
		gap = append(gap, s)
	}
	if !found {
		return 0, false, false
	}
	for _, s := range gap {
		if s != "" {
			return 0, true, true
		}
	}
	return len(gap), false, true
}

func isComposerBorder(s string) bool {
	n := 0
	for _, r := range s {
		if r != '─' && r != '━' {
			return false
		}
		n++
	}
	return n >= 3
}

func stripSpace(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

var busyIndicator = harness.ClaudeScreen.LegacyBusyCounter

// busySpinner is the CURRENT generation of the "this pane is working" signature:
// the animated status row Claude Code draws above its composer while a turn runs.
// All live shapes are one pattern, because the counter grows into the row rather
// than being part of it. Measured on 2026-08-15 by driving a throwaway 2.1.233
// session and polling twice a second across whole turns:
//
//	✽ Unravelling…                                   <- the first seconds
//	· Misting…
//	✻ Marinating… (1s · thinking with medium effort) <- timer, no token count yet
//	· Marinating… (5s · ↓ 256 tokens · thought for 2s)
//	✻ Baking… (2m 32s · ↓ 6.1k tokens · thought for 6s)
//	✽ Baking… (30s · ↓ 943 tokens)
//	· Symbioting… (2m 13s · ↓ 422 tokens)
//
// Neither the counter nor the token segment may therefore be required: a whole
// three-second turn was captured without the timer ever appearing, and the first
// seconds of every longer turn carry a timer with no token count. A pattern
// demanding either would call a live working pane idle — the same silent-false
// shape this rewrite exists to remove.
//
// What is left carries the weight, and each piece is a discriminator against
// QUOTED prose, the historical enemy of this function (2026-07-10, third
// false-positive class — one agent discussing the busy rule made every other agent
// look busy):
//
//   - column 0. The live row starts at the very left edge; a quotation sits inside
//     a paragraph, which on these panes is always indented.
//   - one SYMBOL glyph (never a letter or a digit) plus a space. The frame rune
//     rotates (✻ ✽ ✳ · ✢ * +) and future builds will rotate others, so the set is
//     deliberately NOT enumerated — only "a symbol, alone, first".
//   - a SINGLE word, and the ELLIPSIS that ends it. This is what separates running
//     from finished, and it was measured rather than guessed: the same row reads
//     "✻ Baked for 3s" when the turn is over, "✻ Baked for 6m 19s · 1 shell still
//     running" while a background shell outlives it, and "✻ Waiting for 1
//     background agent to finish" in a pane whose composer is free — none of them
//     one word, none of them with an ellipsis, all of them correctly not busy.
//     The verb itself (Baking/Symbioting/Unravelling/Misting/…) changes with every
//     release and is therefore never matched.
//   - the counter, WHEN present, must be the whole rest of the row: an opening
//     parenthesis, a timer ("30s", "2m 32s"), anything else, and then the row ENDS
//     with the closing parenthesis. A quotation carries the rest of its sentence
//     behind it ("… tokens). Yani …") and fails here.
//
// What this cannot tell apart is a transcript that reproduces the row EXACTLY, at
// column 0, alone on its line — for that there is the region test (busyRegion),
// and beyond it the daemon's busy-sanity watchdog.
//
// One measured GAP, recorded here so the next reader does not rediscover it as a
// bug: while a long assistant message is STREAMING, 2.1.233 draws no indicator at
// all — the spinner is replaced by the growing text, and the pane is
// indistinguishable from an idle one in a single frame. It returns for every
// thinking and tool phase, which is where agent turns spend nearly all of their
// time (in a driven measurement Busy was true for every frame of the working
// phase, 11 of 11). The gap is also the mildest one: a composer typed into during
// streaming QUEUES the text in the TUI instead of interrupting a tool call. Closing
// it would take two frames and a clock, and Busy must stay a pure function of one.
var busySpinner = harness.ClaudeScreen.BusySpinner

// busySpinnerLookback is how far ABOVE the composer box's top border the live
// spinner row is looked for, and busyTailRows the same window for a pane whose box
// cannot be read (a Codex pane, a modal picker, an unfamiliar build). The live
// spinner always sits in that narrow strip; a transcript quote of one usually does
// not, and the region test is what makes the difference cheap.
const (
	busySpinnerLookback = 8
	busyTailRows        = 12
)

// busyRegion returns the rows in which a LIVE spinner may appear: the strip just
// above the composer box, or — when the box is not readable — the tail of the
// capture. Everything else is transcript, where the same text is only ever a
// quotation.
func busyRegion(pane string) []string {
	lines := strings.Split(pane, "\n")
	if _, top, ok := composerBoxAt(pane); ok {
		start := top - busySpinnerLookback
		if start < 0 {
			start = 0
		}
		return lines[start:top]
	}
	start := len(lines) - busyTailRows
	if start < 0 {
		start = 0
	}
	return lines[start:]
}

// Busy reports whether the pane is mid-turn. It reads ONE frame and decides from
// its structure alone: no timing, no history, no side effects — every caller
// (msgq's delivery gate, `bp status`, compact, the send path) depends on that.
//
// TWO GENERATIONS of signature are accepted, because the fleet runs both.
//
// The new one (busySpinner) is the spinner row Claude Code 2.1.233 draws. The old
// one is the "esc to interrupt" affordance, which Codex panes and older Claude
// builds still print; it is kept as an OR branch and its own rules are unchanged —
// the phrase alone was never enough (transcripts quote it, and a "2 shells · esc to
// interrupt" footer only reports background shells), so a live-indicator signature
// is still required next to it on the same row.
//
// Why the rewrite (2026-08-15). Claude Code 2.1.233 stopped printing "esc to
// interrupt" in a working pane entirely — 45+ live samples, zero occurrences — and
// because the old code required that phrase BEFORE looking at anything else, Busy
// returned false for every working Claude pane on the machine. Nothing crashed and
// nothing was logged: `bp status` simply showed an idle fleet, and every guard built
// on top of it (compact, the queue's "do not type into a working pane", the send
// path's pre-flight check) silently became a no-op. That is the failure mode this
// function must be read against — a detector that goes quiet is worse than one that
// is wrong, so the daemon's "busy-sanity" loop now measures THIS function against
// the transcript gate (book.TurnOpen): panes the transcript proves mid-turn should
// also read busy here at least occasionally, and a dozen proven-busy samples with
// zero screen agreement means the signature has drifted again. (The first version
// watched "panes changing for a day while Busy never fires" and false-alarmed on
// a quiet night of point-sampling, 2026-08-18 — activity between sweeps is not
// evidence about the instant a sweep looks.)
//
// What this function CANNOT see, and is not asked to: while a long assistant
// message is being streamed, the TUI draws no spinner and no affordance at all —
// measured on 2026-08-15, a 147-second answer during which every screen sample
// read idle. There is nothing on the frame to match, so the blind window is
// closed one level up, by the second gate in book.TurnOpen, which asks the
// agent's own transcript instead of its screen. Busy stays a pure single-frame
// function; callers OR the two gates together.
//
// The tool-run box a working pane also shows ("⎿ $ cmd (27s · 28 lines)" plus its
// "ctrl+b ctrl+b to run in background" hint) is deliberately NOT a second signal:
// the spinner is present for the WHOLE turn while that box only appears around a
// shell command, so it would add false-positive surface (its shape survives being
// quoted much better) for no coverage.
func Busy(pane string) bool {
	if agyPhase(pane) == "working" || (agyPhase(pane) == "idle" && agyFooterWorking(pane)) {
		return true
	}
	// A THIRD signature, added 2026-08-22: Hermes' busy composer row
	// ("⚕ ❯ msg=interrupt · /queue · /bg · /steer · Ctrl+C cancel"). It is asked
	// first because it is the cheapest and because on a Hermes pane neither of the
	// two branches below can ever fire — Hermes draws no Claude spinner and never
	// prints "esc to interrupt", so without this branch every working Hermes pane
	// would read idle, which is exactly the silent-detector failure the 2026-08-15
	// rewrite of this function was about. It is also the branch with the highest
	// stakes on this fleet: on Hermes a message delivered into a working pane
	// INTERRUPTS the turn (see hermesForceRefused), so a false "idle" here does not
	// merge two messages, it cancels somebody's work.
	if hermesBusy(pane) {
		return true
	}
	// A FOURTH signature (2026-08-26): opencode writes "esc interrupt" — not
	// Claude's "esc to interrupt" — so the loop below misses it by two
	// characters, and it draws no Claude spinner either. Without this branch
	// every working opencode pane reads idle, which is how a message lands
	// mid-turn.
	if openCodeBusy(pane) {
		return true
	}
	for _, line := range busyRegion(pane) {
		// Only ANSI colour is stripped, never dim segments: the spinner may well be
		// dim-rendered, and StripDim would delete the very row being tested.
		clean := strings.TrimRight(cutSidePanel(ansiSeq.ReplaceAllString(line, "")), " \t ")
		if busySpinner.MatchString(clean) {
			return true
		}
	}
	interruptRows := strings.Split(pane, "\n")
	if CodexPane(pane) {
		// Codex history can quote an old Working row. Only the live composer
		// region is evidence; scanning the entire transcript creates false busy.
		interruptRows = busyRegion(pane)
	}
	for _, raw := range interruptRows {
		line := strings.ToLower(ansiSeq.ReplaceAllString(raw, ""))
		if !strings.Contains(line, "esc to interrupt") || strings.Contains(line, "shell") {
			continue
		}
		if busyIndicator.MatchString(line) {
			return true
		}
	}
	return false
}

// cutSidePanel drops a side panel Claude Code may draw to the right of the
// transcript (seen 3 Dec 2026: a git diff beside a working turn): the panel
// starts at a "│" after a space, and its text would otherwise follow the
// spinner on the same row, so the anchored spinner pattern never matched and
// a working pane read idle. A spinner row itself never holds "│".
func cutSidePanel(line string) string {
	if i := strings.Index(line, " │"); i >= 0 {
		return line[:i]
	}
	return line
}

type Client struct {
	Bin            string
	Sleep          func(time.Duration)
	Now            func() time.Time
	exec           func(context.Context, []byte, ...string) ([]byte, error)
	statusSnapshot *statusSnapshot
	// Choices, when set, lets Open answer a Claude choice screen drawn at
	// start-up (config claudeChoices); nil leaves every one to a person.
	Choices *ChoicePolicy
}

type statusSnapshot struct {
	sessions []SessionAttachment
	// reached is false when the listing behind the snapshot found no tmux
	// server at all, which a caller must not read as "every session ended".
	reached  bool
	byName   map[string]SessionAttachment
	captures map[statusCaptureKey]statusCapture
	mu       sync.Mutex
}

// statusCaptureKey keeps plain and ANSI captures apart: Typing needs the
// escapes to tell dim placeholder text from typed input.
type statusCaptureKey struct {
	session string
	ansi    bool
}

type statusCapture struct {
	pane  string
	err   error
	ready bool
}

// Location records both the current pane directory and the directory in which
// its tmux session was created.
type Location struct {
	Session    string
	CurrentDir string
	StartDir   string
}

// PaneProcess identifies the active process in a session's target pane.
type PaneProcess struct {
	Command string
	PID     int
}

// AttachedClient identifies the OS process and session of one tmux client.
type AttachedClient struct {
	PID     int
	Session string
}

func New() *Client {
	return &Client{Bin: "tmux", Sleep: time.Sleep, Now: time.Now}
}

func (c *Client) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	if c.exec != nil {
		return c.exec(ctx, stdin, args...)
	}
	cmd := exec.CommandContext(ctx, c.Bin, utf8Args(os.LookupEnv, args)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("tmux %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// utf8Args prepends -u when tmux would otherwise treat this process as a
// non-UTF-8 client. tmux decides that from TMUX (set inside a pane) or the
// first non-empty of LC_ALL, LC_CTYPE and LANG, and for a non-UTF-8 client it
// replaces every byte outside printable ASCII in command output with "_" —
// tabs included. bp parses tab-separated listings, so on 2026-11-19 a
// bp status run under env -i parsed zero sessions and closed every open agent.
// The check is the stricter reading of tmux's (TMUX set, or the first
// non-empty locale variable names UTF-8; tmux 3.4 also accepts a later one),
// so -u may be added where tmux would not sanitise, never left out where it
// would. A caller whose environment selects UTF-8 runs the same command as
// before.
func utf8Args(lookup func(string) (string, bool), args []string) []string {
	if _, inside := lookup("TMUX"); inside {
		return args
	}
	for _, key := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		value, _ := lookup(key)
		if value == "" {
			continue
		}
		upper := strings.ToUpper(value)
		if strings.Contains(upper, "UTF-8") || strings.Contains(upper, "UTF8") {
			return args
		}
		break
	}
	return append([]string{"-u"}, args...)
}

var ansiSeq = regexp.MustCompile("\x1b\\[[0-9;]*m")
var dimSeg = regexp.MustCompile("\x1b\\[2m.*?\x1b\\[(?:0|22)m")

// StripDim removes dim-rendered segments (placeholders / ghost suggestions render dim in
// both Codex and Claude Code composers), then strips remaining ANSI colour codes.
func StripDim(s string) string {
	return ansiSeq.ReplaceAllString(dimSeg.ReplaceAllString(s, ""), "")
}

// CaptureAnsi returns the pane content with escape sequences preserved (-e), which lets
// Typing distinguish real typed text from dim placeholder/ghost text.
func (c *Client) CaptureAnsi(ctx context.Context, session string) (string, error) {
	if c.statusSnapshot != nil {
		return c.captureStatusPane(ctx, session, true)
	}
	out, err := c.run(ctx, nil, "capture-pane", "-t", "="+session+":", "-e", "-p")
	return string(out), err
}

func (c *Client) Capture(ctx context.Context, session string) (string, error) {
	if c.statusSnapshot != nil {
		return c.captureStatusPane(ctx, session, false)
	}
	out, err := c.run(ctx, nil, "capture-pane", "-t", "="+session+":", "-p")
	return string(out), err
}

// CaptureHistory returns up to lines rows of scrollback plus the visible
// screen, with wrapped lines joined back together.
func (c *Client) CaptureHistory(ctx context.Context, session string, lines int) (string, error) {
	out, err := c.run(ctx, nil, "capture-pane", "-t", "="+session+":", "-p", "-J", "-S", "-"+strconv.Itoa(lines))
	return string(out), err
}

func (c *Client) captureStatusPane(ctx context.Context, session string, ansi bool) (string, error) {
	snapshot := c.statusSnapshot
	snapshot.mu.Lock()
	defer snapshot.mu.Unlock()
	key := statusCaptureKey{session: session, ansi: ansi}
	if capture, ok := snapshot.captures[key]; ok && capture.ready {
		return capture.pane, capture.err
	}
	args := []string{"capture-pane", "-t", "=" + session + ":"}
	if ansi {
		args = append(args, "-e")
	}
	args = append(args, "-p")
	out, err := c.run(ctx, nil, args...)
	capture := statusCapture{pane: string(out), err: err, ready: true}
	snapshot.captures[key] = capture
	return capture.pane, capture.err
}

// PaneCommand returns the foreground command (#{pane_current_command}) of the
// pane that keystrokes would be delivered to. It targets "=<session>:" — exactly
// the pane Send types into — so the agent check matches the actual send target,
// not merely the session's first pane (as Commands' list-panes does).
func (c *Client) PaneCommand(ctx context.Context, session string) (string, error) {
	out, err := c.run(ctx, nil, "display-message", "-p", "-t", "="+session+":", "#{pane_current_command}")
	if err != nil {
		return "", err
	}
	return boxedCommand(session, strings.TrimSpace(string(out))), nil
}

func (c *Client) paneWidth(ctx context.Context, session string) (int, error) {
	out, err := c.run(ctx, nil, "display-message", "-p", "-t", "="+session+":", "#{pane_width}")
	if err != nil {
		return 0, err
	}
	width, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || width < 3 {
		return 0, fmt.Errorf("invalid pane width %q", strings.TrimSpace(string(out)))
	}
	return width, nil
}

// PaneProcess returns the command and PID of the active pane in a session.
func (c *Client) PaneProcess(ctx context.Context, session string) (PaneProcess, error) {
	if c.statusSnapshot != nil {
		entry, ok := c.statusSnapshot.byName[session]
		if !ok || entry.Process.PID == 0 {
			return PaneProcess{}, fmt.Errorf("tmux pane process not found for %s", session)
		}
		return boxedProcess(session, entry.Process), nil
	}
	out, err := c.run(ctx, nil, "list-panes", "-t", "="+session+":", "-F", "#{pane_active}\t#{pane_current_command}\t#{pane_pid}")
	if err != nil {
		return PaneProcess{}, err
	}
	var fallback PaneProcess
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(fields[2]))
		if err != nil {
			continue
		}
		process := PaneProcess{Command: strings.TrimSpace(fields[1]), PID: pid}
		if fallback.PID == 0 {
			fallback = process
		}
		if strings.TrimSpace(fields[0]) == "1" {
			return boxedProcess(session, process), nil
		}
	}
	if fallback.PID != 0 {
		return boxedProcess(session, fallback), nil
	}
	return PaneProcess{}, fmt.Errorf("tmux pane process not found for %s", session)
}

// Exec runs one tmux command and returns its output. It exists for callers
// such as internal/modules that need a generic command until internal/term
// owns terminal access.
func (c *Client) Exec(ctx context.Context, args ...string) (string, error) {
	out, err := c.run(ctx, nil, args...)
	return string(out), err
}

// Option reads one session option, empty when tmux has no value set for it.
func (c *Client) Option(ctx context.Context, session, name string) (string, error) {
	out, err := c.run(ctx, nil, "show-options", "-t", exactWindowTarget(session), "-v", name)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// SetOption sets one session option.
func (c *Client) SetOption(ctx context.Context, session, name, value string) error {
	_, err := c.run(ctx, nil, "set-option", "-t", exactWindowTarget(session), name, value)
	return err
}

// UnsetOption removes one session option.
func (c *Client) UnsetOption(ctx context.Context, session, name string) error {
	_, err := c.run(ctx, nil, "set-option", "-u", "-t", exactWindowTarget(session), name)
	return err
}

func exactWindowTarget(session string) string {
	if strings.HasPrefix(session, "=") {
		return session
	}
	return "=" + session + ":"
}

func (c *Client) HasSession(ctx context.Context, session string) bool {
	if c.statusSnapshot != nil {
		_, ok := c.statusSnapshot.byName[session]
		return ok
	}
	_, err := c.run(ctx, nil, "has-session", "-t", "="+session)
	return err == nil
}

// PaneDead reports whether a pane's foreground command has exited while tmux
// keeps the pane visible with remain-on-exit. Callers must observe this before
// replacing a command so a live process or shell draft is never killed.
func (c *Client) PaneDead(ctx context.Context, session string) (bool, error) {
	out, err := c.run(ctx, nil, "display-message", "-p", "-t", "="+session+":", "#{pane_dead}")
	if err != nil {
		return false, err
	}
	switch strings.TrimSpace(string(out)) {
	case "1":
		return true, nil
	case "0":
		return false, nil
	default:
		return false, fmt.Errorf("unexpected pane-dead response for %s", session)
	}
}

// Sessions lists session names. No running server reads as no sessions; a
// caller that turns absence into a fact (an agent is gone) uses ListSessions,
// which keeps those two cases apart.
func (c *Client) Sessions(ctx context.Context) ([]string, error) {
	listing, err := c.ListSessions(ctx)
	return listing.Names, err
}

// SessionListing is one observation of the tmux server's sessions.
type SessionListing struct {
	Names []string
	// Reached is true when a tmux server answered the listing, so a name
	// missing from Names is a session that server does not have. False means
	// tmux found no server at the socket this process resolves to: after a
	// reboot that is the truth, but from another environment (a different
	// TMUX_TMPDIR, user, or private /tmp) it says nothing about the server
	// the agents run on.
	Reached bool
}

// ListSessions lists session names and records whether a server answered.
func (c *Client) ListSessions(ctx context.Context) (SessionListing, error) {
	if c.statusSnapshot != nil {
		names := make([]string, 0, len(c.statusSnapshot.sessions))
		for _, session := range c.statusSnapshot.sessions {
			names = append(names, session.Name)
		}
		return SessionListing{Names: names, Reached: c.statusSnapshot.reached}, nil
	}
	out, err := c.run(ctx, nil, "list-sessions", "-F", "#{session_name}")
	if err != nil {
		reached, empty := classifyListError(err)
		if empty {
			return SessionListing{Reached: reached}, nil
		}
		return SessionListing{}, err
	}
	var sessions []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			sessions = append(sessions, line)
		}
	}
	return SessionListing{Names: sessions, Reached: true}, nil
}

// classifyListError reports whether a failed listing still means "no
// sessions" (empty) and, if so, whether a server answered (reached). tmux
// prints "no sessions" from a running server with none; "no server running
// on <socket>" when the socket file is left but nothing listens (a crashed or
// exited server); and, in tmux 3.4, "error connecting to <socket> (No such
// file or directory)" when there is no socket file at all — the shape after a
// reboot clears /tmp, but also of a socket file removed while the server and
// its sessions keep running. Reached=false therefore says only that nothing
// answered here; the daemon closes agents on it only when no tmux server
// process is alive, and the CLI never does. Any other connection error
// (permission denied, a sandbox) is not evidence of anything and stays an
// error.
func classifyListError(err error) (reached, empty bool) {
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "no server running"):
		return false, true
	case strings.Contains(lower, "error connecting") && strings.Contains(lower, "no such file or directory"):
		return false, true
	case strings.Contains(lower, "no sessions"):
		return true, true
	default:
		return false, false
	}
}

// SessionAttachment records whether a session has at least one attached client.
// ID is tmux's session id ($N): a session closed and recreated under the same
// name gets a new one, and with it none of the old session's options. Process
// is what PaneProcess would return for the session; its PID is zero when the
// listing carried no usable pane row. HasBar and HasName report whether
// @bp-bar and @bp-name are set, by the same #{?...} test the status line's
// conditional applies, so a caller can find leftover pushed text without one
// show-options request per session.
type SessionAttachment struct {
	Name     string
	Attached int
	ID       string
	Process  PaneProcess
	HasBar   bool
	HasName  bool
}

// SessionsWithAttachments lists every session with its attached-client count,
// id and active-window pane process in a single tmux request, so a caller that
// renders per-session state pays one exec per scan instead of one per session.
func (c *Client) SessionsWithAttachments(ctx context.Context) ([]SessionAttachment, error) {
	sessions, _, err := c.sessionsWithAttachments(ctx)
	return sessions, err
}

func (c *Client) sessionsWithAttachments(ctx context.Context) ([]SessionAttachment, bool, error) {
	if c.statusSnapshot != nil {
		return append([]SessionAttachment(nil), c.statusSnapshot.sessions...), c.statusSnapshot.reached, nil
	}
	out, err := c.run(ctx, nil, "list-panes", "-a", "-F", "#{session_name}\t#{session_attached}\t#{session_id}\t#{window_active}\t#{pane_active}\t#{pane_current_command}\t#{pane_pid}\t#{?@bp-bar,1,0}\t#{?@bp-name,1,0}")
	if err != nil {
		reached, empty := classifyListError(err)
		if empty {
			return nil, reached, nil
		}
		return nil, false, err
	}
	sessions, err := parseSessionPanes(string(out))
	if err != nil {
		return nil, false, err
	}
	// A boxed agent's pane runs systemd-run; its harness is the unit's main
	// process. Every reader of this listing (the daemon's bar renderer,
	// status snapshots) wants the harness, as PaneProcess gives.
	for i := range sessions {
		sessions[i].Process = boxedProcess(sessions[i].Name, sessions[i].Process)
	}
	return sessions, true, nil
}

// StatusSnapshot returns a client clone bound to one list-panes -a result.
// Only callers that keep this clone inside one status invocation can observe
// the snapshot; the original client and its send/delivery paths stay live.
func (c *Client) StatusSnapshot(ctx context.Context) (*Client, error) {
	sessions, reached, err := c.sessionsWithAttachments(ctx)
	if err != nil {
		return nil, err
	}
	snapshot := &statusSnapshot{sessions: sessions, reached: reached, byName: make(map[string]SessionAttachment, len(sessions)), captures: map[statusCaptureKey]statusCapture{}}
	for _, session := range sessions {
		snapshot.byName[session.Name] = session
	}
	return &Client{Bin: c.Bin, Sleep: c.Sleep, Now: c.Now, exec: c.exec, statusSnapshot: snapshot}, nil
}

// parseSessionPanes folds list-panes -a rows into one entry per session, in
// listing order. The process follows PaneProcess: the active pane of the
// session's current window, else that window's first pane.
//
// A row that does not carry the requested fields fails the whole listing.
// Skipping it would drop a session that exists, and callers read a missing
// session as a closed agent: tmux output sanitised for a non-UTF-8 client
// (every tab turned into "_") once parsed as zero sessions without an error.
func parseSessionPanes(out string) ([]SessionAttachment, error) {
	var sessions []SessionAttachment
	index := make(map[string]int)
	activePane := make(map[string]bool)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		// Seven fields is the listing without the bar option flags; it is
		// still accepted so a row from an older format parses as "unset".
		fields := strings.SplitN(line, "\t", 9)
		if len(fields) != 7 && len(fields) != 9 || fields[0] == "" {
			return nil, fmt.Errorf("tmux list-panes: unparseable row %q", truncateRow(line))
		}
		attached, parseErr := strconv.Atoi(strings.TrimSpace(fields[1]))
		if parseErr != nil || attached < 0 {
			return nil, fmt.Errorf("tmux list-panes: unparseable attached count in row %q", truncateRow(line))
		}
		i, seen := index[fields[0]]
		if !seen {
			i = len(sessions)
			index[fields[0]] = i
			session := SessionAttachment{Name: fields[0], Attached: attached, ID: strings.TrimSpace(fields[2])}
			if len(fields) == 9 {
				session.HasBar = strings.TrimSpace(fields[7]) == "1"
				session.HasName = strings.TrimSpace(fields[8]) == "1"
			}
			sessions = append(sessions, session)
		}
		if strings.TrimSpace(fields[3]) != "1" || activePane[fields[0]] {
			continue
		}
		pid, pidErr := strconv.Atoi(strings.TrimSpace(fields[6]))
		if pidErr != nil {
			continue
		}
		process := PaneProcess{Command: strings.TrimSpace(fields[5]), PID: pid}
		if strings.TrimSpace(fields[4]) == "1" {
			sessions[i].Process = process
			activePane[fields[0]] = true
		} else if sessions[i].Process.PID == 0 {
			sessions[i].Process = process
		}
	}
	return sessions, nil
}

func truncateRow(row string) string {
	if len(row) > 120 {
		return row[:120] + "..."
	}
	return row
}

// Clients returns attached client processes, which lets callers associate a
// terminal window with the tmux session displayed inside it.
func (c *Client) Clients(ctx context.Context) ([]AttachedClient, error) {
	out, err := c.run(ctx, nil, "list-clients", "-F", "#{client_pid}\t#{session_name}")
	if err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "no server running") || strings.Contains(lower, "no current client") || strings.Contains(lower, "no clients") {
			return nil, nil
		}
		return nil, err
	}
	var clients []AttachedClient
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.SplitN(line, "\t", 2)
		if len(fields) != 2 {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(fields[0]))
		session := strings.TrimSpace(fields[1])
		if err == nil && pid > 0 && session != "" {
			clients = append(clients, AttachedClient{PID: pid, Session: session})
		}
	}
	return clients, nil
}

func (c *Client) Locations(ctx context.Context) ([]Location, error) {
	out, err := c.run(ctx, nil, "list-panes", "-a", "-F", "#{session_name}\t#{pane_current_path}\t#{session_path}")
	if err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "no server running") || strings.Contains(lower, "no sessions") {
			return nil, nil
		}
		return nil, err
	}
	var locations []Location
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 || strings.TrimSpace(fields[0]) == "" {
			continue
		}
		locations = append(locations, Location{Session: fields[0], CurrentDir: fields[1], StartDir: fields[2]})
	}
	return locations, nil
}

func (c *Client) IsTyping(ctx context.Context, session string) (bool, error) {
	pane, err := c.CaptureAnsi(ctx, session)
	return Typing(pane), err
}

func (c *Client) IsBusy(ctx context.Context, session string) (bool, error) {
	pane, err := c.Capture(ctx, session)
	return Busy(pane), err
}

var ErrTyping = errors.New("composer is not empty")

// ErrBusy is returned when a pane is mid-turn ("esc to interrupt"). Nothing may
// be typed into a working agent: Escape would cancel its turn and any other key
// would land in the middle of someone's work.
var ErrBusy = errors.New("pane is working (esc to interrupt)")

// ErrNotAgent is returned by Send when the target pane is not running an agent
// CLI (e.g. it dropped to a root shell). It signals the caller to skip delivery
// rather than inject the message text into a shell prompt.
var ErrNotAgent = errors.New("target pane is not an agent CLI")

// ErrNotReady reports a PROVABLE non-delivery: either the pane could not accept
// the message at all (an expired login, where a Claude session renders a /login
// banner and silently eats input) or the composer was observed holding content
// unrelated to what we pasted. Wrapped with the concrete reason at the return
// site. The message did not land, so callers MUST queue it: it is retried and
// leaves a record, exactly as ErrTyping already does.
var ErrNotReady = errors.New("message was not delivered")

// ErrUsageLimited is a WAIT outcome, not a proven delivery failure. Callers
// keep the message pending without charging a retry attempt while Claude's
// usage-limit notice is visible.
var ErrUsageLimited = errors.New("target usage limit reached")

// ErrUnverified reports the third outcome: the message was injected and Enter
// was pressed, but the delivery could not be confirmed either way (a capture
// failed, a client started typing, or the composer was never observed holding
// our text). It may well have landed, so it must NOT be re-injected or queued —
// a retry would duplicate it. The CLI reports it instead of calling it sent.
var ErrUnverified = errors.New("delivery could not be verified")

// The named causes of an unverified delivery. They are wrapped onto
// ErrUnverified (errors.Is still matches) so the record a human reads says
// WHICH signal failed, not merely that one did. The distinction is operational,
// not cosmetic: the first cause leaves the text sitting in the composer with no
// Enter ever pressed. The second can also mean ownership became ambiguous
// before the first key; it must not claim that Enter was sent.
const (
	UnverifiedClientActive      = "screen unreadable or keyboard active in pane — Enter WAS NOT PRESSED; text may remain in the composer"
	UnverifiedSubmitUnconfirmed = "submission from composer was unverified"
	UnverifiedPasteNotVisible   = "the paste never became visible in the composer — Enter WAS NOT PRESSED; the text may still appear there"
	UnverifiedComposerOwnership = "could not prove the composer text belongs to this message; no extra Enter/Tab was sent"
)

// ErrSubmitUnconfirmed is SubmitStuck's answer when it DID press Enter on our
// exact hanging text but the composer had not cleared by the time it looked
// again. That is not evidence the Enter failed: a loaded TUI repaints late. The
// caller must wait for the transcript witness rather than read the next frames
// as "still hanging" (a delivered announcement was reported as hanging in the
// composer this way while the target's turn had already started).
var ErrSubmitUnconfirmed = fmt.Errorf("%w: Enter pressed on the hanging paste; the composer had not cleared yet", ErrUnverified)

// ErrPasteNotVisible is checkPaste's answer for a composer that stayed EMPTY
// for the whole fill wait after the paste. No key was pressed; the paste may be
// late (a loaded or long-idle TUI drew it seconds later and it then hung
// unsubmitted, 2026-11-28) or it may never have arrived.
var ErrPasteNotVisible = fmt.Errorf("%w: %s", ErrUnverified, UnverifiedPasteNotVisible)

// authExpiredMarkers are the phrases a Claude Code session renders in its status
// footer when its credentials expired ("● Login expired · Please run /login").
// Such a pane looks exactly like a healthy idle one to Typing/readyToSend — an
// empty, stable composer — but it does not consume input, which is how a
// 600-character brief was reported "sent" and never arrived.
var authExpiredMarkers = harness.ClaudeScreen.AuthExpired

var usageLimitNotice = harness.ClaudeScreen.UsageLimit
var usageLimitReset = harness.ClaudeScreen.UsageReset

// authStatusBullet is the marker Claude Code prefixes its status banners with.
// Requiring it keeps prose that merely mentions the words from matching.
var authStatusBullet = harness.ClaudeScreen.StatusBullet

// AuthExpired reports whether the pane's LIVE STATUS FOOTER shows the
// expired-credentials state.
//
// The region matters more than the phrase. A first version of this scanned the
// whole pane and immediately fired on healthy agents: every agent discussing
// this very incident carries "Login expired" somewhere in its scrollback, which
// turned working delivery into a permanently queued message — worse than the bug
// it was meant to catch. So the match follows the same discipline as Busy(),
// codexBusyQueue() and composerTrail(): look only where the live UI is, and
// require a signature rather than bare words. (Busy() arrived at the region half
// of that discipline late — its 2026-08-15 rewrite — and its legacy "esc to
// interrupt" branch still scans the whole pane, leaning on a two-part signature
// on one row instead. The rule here is unchanged either way: this function reads
// the footer region only.)
//
//   - Scan starts BELOW the last prompt line, so transcript text (which is
//     always above the composer) can never match, however often an agent quotes
//     the banner.
//   - When the composer box has a bottom border, the scan starts below THAT, so
//     a message holding the phrase — typed, pasted or wrapped inside the
//     composer — cannot match either.
//   - The matching line must also carry the status bullet ●, the way the real
//     banner renders.
//
// Only ANSI colour is stripped, never dim segments: the footer may itself be
// dim-rendered and StripDim would delete the very line we look for.
//
// The residual direction is now a MISSED detection (a build that renders the
// banner somewhere else), and that costs little: such a pane swallows the paste,
// the composer is never seen holding our message, and Send already reports the
// delivery as unverified instead of "sent".
func AuthExpired(pane string) bool {
	for _, line := range statusFooter(pane) {
		clean := ansiSeq.ReplaceAllString(line, "")
		if !strings.Contains(clean, authStatusBullet) {
			continue
		}
		clean = strings.ToLower(clean)
		for _, marker := range authExpiredMarkers {
			if strings.Contains(clean, marker) {
				return true
			}
		}
	}
	return false
}

var loginExpiredReply = harness.ClaudeScreen.LoginExpiredReply

// LoginExpired reports whether the newest status line Claude Code printed in
// the conversation (the last line starting with its ● bullet above the live
// composer) is "Login expired · Please run /login": the agent's latest turn
// was refused for want of a login. A user message after it (a ❯ row) means
// the agent has not answered since, so the pane says nothing either way. A
// ● line later than the banner (any reply) means the login works again.
//
// Unlike AuthExpired this reads the conversation, not the footer: Claude Code
// prints the banner as a reply. The whole line must be the banner, so prose
// that quotes it does not match.
func LoginExpired(pane string) bool {
	lines := strings.Split(strings.TrimRight(pane, "\n"), "\n")
	composer := -1
	for i, line := range lines {
		if promptLine.MatchString(line) {
			composer = i
		}
	}
	if composer < 0 {
		return false
	}
	for i := composer - 1; i >= 0; i-- {
		clean := ansiSeq.ReplaceAllString(lines[i], "")
		if promptLine.MatchString(clean) {
			return false
		}
		trimmed := strings.TrimSpace(clean)
		if !strings.HasPrefix(trimmed, authStatusBullet) {
			continue
		}
		return loginExpiredReply.MatchString(trimmed)
	}
	return false
}

// UsageLimitReason returns a readable reason only when a Claude composer is
// present and its live footer contains the anchored usage-limit notice. The
// transcript above the composer is deliberately excluded.
func UsageLimitReason(pane string) string {
	if _, _, ok := claudeComposerBoxAt(pane); !ok {
		return ""
	}
	for _, line := range statusFooter(pane) {
		clean := ansiSeq.ReplaceAllString(line, "")
		if !usageLimitNotice.MatchString(strings.TrimSpace(clean)) {
			continue
		}
		if match := usageLimitReset.FindStringSubmatch(clean); len(match) == 2 {
			reset := strings.TrimSpace(match[1])
			if reset != "" {
				return ErrUsageLimited.Error() + " (limit resets " + reset + ")"
			}
		}
		return ErrUsageLimited.Error()
	}
	return ""
}

func usageLimitError(pane string) error {
	reason := UsageLimitReason(pane)
	if reason == "" || reason == ErrUsageLimited.Error() {
		return ErrUsageLimited
	}
	return fmt.Errorf("%w%s", ErrUsageLimited, strings.TrimPrefix(reason, ErrUsageLimited.Error()))
}

// statusFooter returns the rendered rows BELOW the live composer — where a TUI
// draws its status/footer lines. Everything above (the transcript) and the
// composer's own content are excluded. A pane with no prompt line at all has no
// live composer to speak of and yields nothing.
func statusFooter(pane string) []string {
	lines := strings.Split(pane, "\n")
	last := -1
	for i, line := range lines {
		if promptLine.MatchString(line) {
			last = i
		}
	}
	if last < 0 {
		return nil
	}
	rest := lines[last+1:]
	// Claude draws a border under the composer; anything above it is still
	// composer content (a wrapped message), so the footer starts below it.
	// Codex has no border: there the rows under the prompt line ARE the footer.
	for i, line := range rest {
		if isComposerBorder(stripSpace(StripDim(line))) {
			return rest[i+1:]
		}
	}
	return rest
}

// IsAgentCommand reports whether cmd (a tmux pane's #{pane_current_command}) is
// one of the agent runtimes we may safely inject keystrokes into: "claude",
// "codex", or "bwrap" (a sandboxed Codex runs inside bubblewrap and reports
// "bwrap"; a --yolo/no-sandbox Codex reports "codex" — both are accepted).
// Everything else — an interactive shell ("zsh"/"bash"/"sh"/"dash"/"fish"),
// "tmux", a bare "node", or the empty string — is NOT an agent and must never
// receive a delivered message. The whitelist is deliberately a small, documented
// set: only known agent runtimes are allowed.
//
// It stays a pure COMMAND test on purpose, and Hermes is the reason that is worth
// saying out loud: a Hermes pane reports "python" (measured 2026-08-22 in
// blueprint-hermes-test), which is far too generic to whitelist — every REPL,
// script and long-running job on this machine would become a legal target. Hermes
// is therefore recognised by command AND screen together, in IsAgentPane. Callers
// holding a capture should use that one; callers holding only a command string
// keep this function and simply do not see Hermes, which fails in the safe
// direction.
func IsAgentCommand(cmd string) bool {
	switch cmd {
	case "claude", "codex", "bwrap":
		return true
	default:
		return false
	}
}

// requireAgentPane is the single guard every keypress path starts with: it
// answers "may bp type into this pane at all" and returns ErrNotAgent when it may
// not.
//
// For claude/codex/bwrap it is exactly the old check — one display-message, no
// capture, no behavior change. The extra capture happens ONLY for a pane whose
// command could be Hermes (python/python3/hermes), where the command alone proves
// nothing and the screen has to be consulted. Anything else is refused before a
// capture is even attempted, so a shell pane costs no more than it used to.
//
// A capture that fails is a refusal, not a pass: we do not type into panes we
// cannot see.
func (c *Client) requireAgentPane(ctx context.Context, session string) error {
	cmd, err := c.PaneCommand(ctx, session)
	if err != nil {
		return err
	}
	return c.requireAgentCommand(ctx, session, cmd)
}

func (c *Client) requireAgentCommand(ctx context.Context, session, cmd string) error {
	if IsAgentCommand(cmd) {
		return nil
	}
	if !IsHermesCommand(cmd) && !IsCodexCommand(cmd) && !IsOpenCodeCommand(cmd) && cmd != "agy" {
		return ErrNotAgent
	}
	pane, err := c.Capture(ctx, session)
	if err != nil {
		return err
	}
	if cmd == "agy" {
		if agyPhase(pane) == "working" {
			return ErrBusy
		}
		if !AgyReady(pane) {
			return ErrDialog
		}
		return nil
	}
	if IsHermesCommand(cmd) && HermesPane(pane) ||
		IsCodexCommand(cmd) && CodexPane(pane) ||
		IsOpenCodeCommand(cmd) && OpenCodePane(pane) {
		return nil
	}
	return ErrNotAgent
}

// IsShellCommand is isShellCommand for callers outside this package: the
// pane-recognition watchdog needs to tell "an agent bp cannot see" from "a pane
// with a shell in it", and that distinction belongs here, beside the list.
func IsShellCommand(cmd string) bool { return isShellCommand(cmd) }

// isShellCommand reports whether cmd is an interactive shell — the pane state
// left behind when an agent exits or crashes. Only such a pane may be reused
// to relaunch an agent; anything else (vim, htop, ...) is someone's live work.
func isShellCommand(cmd string) bool {
	switch cmd {
	case "zsh", "bash", "sh", "dash", "fish":
		return true
	default:
		return false
	}
}

// ShellQuote quotes s as a single POSIX shell argument.
func ShellQuote(s string) string {
	return shellQuote(s)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// RemoteControlMenu reports whether the pane shows the Remote Control modal
// (Continue / Disconnect / QR, cursor on Continue). It appears at startup when
// a resumed session reconnects remote control, and after /remote-control when
// RC is already active. While it is up the composer is blocked: delivered text
// falls into the menu instead of the prompt, so it must be dismissed (Enter =
// Continue) before anything is sent.
func RemoteControlMenu(pane string) bool {
	if !strings.Contains(pane, harness.ClaudeScreen.RemoteControlMenu) {
		return false
	}
	for _, item := range harness.ClaudeScreen.RemoteControlMenuItems {
		if strings.Contains(pane, item) {
			return true
		}
	}
	return false
}

// RemoteControl is what a Claude pane last said about Remote Control.
type RemoteControl int

const (
	// RemoteUnknown: the pane never showed a Remote Control status line.
	RemoteUnknown RemoteControl = iota
	// RemoteActive: the latest status line says the session is reachable.
	RemoteActive
	// RemoteDisconnected: Claude Code dropped the session after it was active,
	// for example when the signed-in account or organization changed.
	RemoteDisconnected
	// RemoteOff: the session was disconnected on purpose ("Disconnect this
	// session" in the /remote-control menu, as bp remote --off does).
	RemoteOff
)

var (
	remoteURLPattern    = harness.ClaudeScreen.RemoteControlURL
	remoteActiveLine    = harness.ClaudeScreen.RemoteControlActive
	remoteDisconnectRow = harness.ClaudeScreen.RemoteControlDisconnected
)

// RemoteControlStatus reads Claude Code's own status lines, newest last. Only
// lines Claude Code renders itself count, so a conversation that quotes the
// text (indented tool output, prose) does not change the result. url is the
// newest claude.ai/code link printed after the last disconnect; reason is the
// disconnect line as shown (it may be cut where the pane wrapped it).
func RemoteControlStatus(pane string) (state RemoteControl, url, reason string) {
	for _, line := range strings.Split(pane, "\n") {
		switch {
		case remoteDisconnectRow.MatchString(line):
			state, url = RemoteDisconnected, ""
			reason = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "●"))
		case remoteStoppedLine.MatchString(line):
			state, url, reason = RemoteOff, "", ""
		case remoteActiveLine.MatchString(line):
			state, reason = RemoteActive, ""
		}
		if state == RemoteActive || state == RemoteUnknown {
			if matches := remoteURLPattern.FindAllString(line, -1); len(matches) > 0 {
				url = strings.TrimRight(matches[len(matches)-1], ".,)")
			}
		}
	}
	return state, url, reason
}

func parseClientActivity(output, session string) time.Time {
	var latest time.Time
	for _, line := range strings.Split(output, "\n") {
		fields := strings.SplitN(line, "\t", 2)
		if len(fields) != 2 || fields[0] != session {
			continue
		}
		seconds, err := strconv.ParseInt(strings.TrimSpace(fields[1]), 10, 64)
		if err == nil && seconds > latest.Unix() {
			latest = time.Unix(seconds, 0)
		}
	}
	return latest
}

func (c *Client) clientActivity(ctx context.Context, session string) (time.Time, error) {
	out, err := c.run(ctx, nil, "list-clients", "-F", "#{session_name}\t#{client_activity}")
	if err != nil {
		return time.Time{}, err
	}
	return parseClientActivity(string(out), session), nil
}

const (
	composerQuietWindow  = 300 * time.Millisecond
	composerSettleWindow = 400 * time.Millisecond
	// pasteFillAttempts bounds the wait for a paste that is still arriving. Four
	// settle windows is 1.6 s; the fill was measured completing inside 150 ms on
	// an idle pane, and the one torn paste in 25 had SETTLED short at 1.5 s — so
	// this is generous for the slow case and still short enough that a lost
	// chunk is answered promptly with "queued" rather than a partial delivery.
	pasteFillAttempts = 4
	clientIdleWindow  = 2 * time.Second
	// submitVerifyWindow is the pause between submitting and re-checking whether
	// the composer actually cleared before pressing Enter again.
	submitVerifyWindow = 300 * time.Millisecond
	// submitRetries bounds the extra Enter keypresses after the first one.
	submitRetries = 2
	// submitSettleWindow is how long a still-held composer is watched, without
	// keys, after the last Enter before the submit is called unverified.
	submitSettleWindow = 3 * time.Second
	// submitBackspaceDelay separates the BSpace presses of a multiline recovery.
	submitBackspaceDelay = 150 * time.Millisecond
	// submitBackspaceMax caps how many trailing newlines a recovery will delete;
	// more than that is not a state our own keypresses could have created.
	submitBackspaceMax = 5
)

// readyToSend requires a stable empty composer and a short period without
// keyboard activity in any client attached to the target session. The second
// composer check closes the old check-then-paste window in which a user could
// begin typing just as a queued message was injected.
//
// firstPane is the capture the stuck-paste gate (resolveStuckPaste) already took;
// it becomes this function's first pass, so the pane is not captured twice in a
// row. An empty string means "look yourself", which is what the gate passes after
// it pressed any key, since its own capture is then stale.
//
// It also refuses a pane whose credentials expired. That state passes every
// other check — the composer is empty and perfectly stable — yet the session
// consumes nothing, so pasting into it loses the message silently. Both captures
// are tested, so a login that expires inside the quiet window is caught too. The
// refusal is an ErrNotReady error rather than a plain not-ready result: it is
// PROOF the message cannot land, and the caller must queue it.
func (c *Client) readyToSend(ctx context.Context, session, firstPane string, force bool) (bool, error) {
	if firstPane == "" {
		captured, err := c.CaptureAnsi(ctx, session)
		if err != nil {
			return false, err
		}
		firstPane = captured
	}
	if paneDialog(firstPane) {
		return false, ErrDialog
	}
	if Typing(firstPane) {
		return false, nil
	}
	if AuthExpired(firstPane) {
		return false, fmt.Errorf("%w: %s", ErrNotReady, authExpiredReason)
	}
	if UsageLimitReason(firstPane) != "" {
		return false, usageLimitError(firstPane)
	}
	firstActivity, err := c.clientActivity(ctx, session)
	if err != nil {
		return false, err
	}
	c.Sleep(composerQuietWindow)
	secondPane, err := c.CaptureAnsi(ctx, session)
	if err != nil || Typing(secondPane) {
		return false, err
	}
	if agyPhase(firstPane) != "" && !AgyReady(secondPane) {
		return false, ErrDialog
	}
	if paneDialog(secondPane) {
		return false, ErrDialog
	}
	if Busy(secondPane) && (!force || agyPhase(secondPane) != "" || hermesForceRefused(secondPane)) {
		return false, ErrBusy
	}
	if AuthExpired(secondPane) {
		return false, fmt.Errorf("%w: %s", ErrNotReady, authExpiredReason)
	}
	if UsageLimitReason(secondPane) != "" {
		return false, usageLimitError(secondPane)
	}
	secondActivity, err := c.clientActivity(ctx, session)
	if err != nil {
		return false, err
	}
	if secondActivity.After(firstActivity) {
		return false, nil
	}
	now := c.Now()
	if !secondActivity.IsZero() && now.Sub(secondActivity) < clientIdleWindow {
		return false, nil
	}
	return true, nil
}

const (
	// composerClearWindow is the pause between a clearing keypress and the capture
	// that checks what it did.
	composerClearWindow = 250 * time.Millisecond
	// composerClearMargin covers prompt/footer reflow while a key is applied.
	composerClearMargin = 4
	// composerClearAttemptsMax is a hard ceiling, not the ordinary budget. The
	// ordinary budget is the message's wrapped row count plus the margin.
	composerClearAttemptsMax = 64
	// composerClearStallMax consecutive presses without a visible change stop
	// the clear: C-u is not acting on this composer.
	composerClearStallMax = 2
)

// ClearComposer prepares a pane for a SLASH COMMAND bp is about to type into it
// (/rename, /compact). It is deliberately NOT part of Send: Send also delivers
// ordinary messages, and clearing on every delivery would eventually wipe a
// half-typed line out of someone's composer.
//
// Why it exists: a Claude composer sitting in vim INSERT mode can hold state
// that renders as an empty line yet still makes the pre-send emptiness check
// (Typing) report "composer is not empty", so the slash command is never
// delivered — the false positive that left `bp rename` half-done, with the tmux
// session and the agentbook renamed but the agent's own transcript title still
// on the old name.
//
// ESCAPE IS RETRACTED (operator's instruction, 2026-08-11). This function used
// to press Escape first and this comment used to call that safe because "it
// never destroys typed text". That claim is withdrawn: Escape CANCELS a running
// turn, the Busy check that was supposed to keep it away from working panes has
// been wrong in both directions before, and a cancelled turn destroys work that
// cannot be recovered. Nothing in bp may press Escape into an agent pane again.
// The vim-INSERT state Escape used to settle is now simply refused instead
// (ErrTyping), which costs a `bp rename` retry and risks nothing.
//
// The steps, in order, and the reason each one is where it is:
//
//  1. Refuse a working pane (Busy) before pressing anything.
//  2. Read the composer. Real visible text — the full box when it can be read,
//     otherwise the final row — is left EXACTLY as it is and reported with
//     ErrTyping: destroying a human's half-written line is a worse outcome than
//     any command bp wanted to send. Dim ghost text is not input (StripDim).
//  3. C-u, repeated only for our own complete composer view. Claude and Codex
//     remove one visible wrapped row per press, so the budget is derived from
//     that row count with a small margin. Every press is followed by a fresh
//     capture; a foreign, busy, or unreadable state stops the loop immediately.
//  4. The last capture is the caller's guarantee: it hands off to Send with a
//     composer that has been OBSERVED empty rather than assumed empty.
func (c *Client) ClearComposer(ctx context.Context, session string) error {
	// Same chokepoint discipline as Send: C-u at a shell prompt would erase
	// whatever a human left typed there.
	if err := c.requireAgentPane(ctx, session); err != nil {
		return err
	}
	pane, err := c.CaptureAnsi(ctx, session)
	if err != nil {
		return err
	}
	if Busy(pane) {
		return ErrBusy
	}
	if composerFilled(pane) {
		// Someone's text (or a paste we cannot read): never erase it. nil `mine`
		// below would refuse it anyway; refusing here also keeps the promise that
		// not a single key is pressed in this case.
		return ErrTyping
	}
	return c.clearWithCtrlU(ctx, session, nil)
}

// Size of a freshly created, still detached agent window.
const detachedWindowWidth, detachedWindowHeight = 200, 50

// sizeDetachedWindow gives a new session a usable size. With window-size
// "latest", tmux sizes a window no client shows yet from the SMALLEST attached
// client on the whole server, and new-session -x/-y does not override that.
// Measured 2026-09-25: small tiled clients made every new agent 38x14, the
// onboarding prompt did not fit the composer, its paste was judged mangled, and
// the half-erased leftover blocked the first queued message. resize-window pins
// the size (it sets window-size manual on the window); unsetting the window
// option right away hands sizing back to the global setting, and the size stays
// until a client attaches and takes it over. Best effort: a failure leaves the
// window exactly as tmux made it.
func (c *Client) sizeDetachedWindow(ctx context.Context, session string) {
	target := "=" + session + ":"
	if _, err := c.run(ctx, nil, "resize-window", "-t", target, "-x", strconv.Itoa(detachedWindowWidth), "-y", strconv.Itoa(detachedWindowHeight)); err != nil {
		return
	}
	_, _ = c.run(ctx, nil, "set-option", "-wu", "-t", target, "window-size")
}

// sendStartupCommand types one of bp open's own slash commands and makes sure it
// did not stay in the composer. A fresh Claude pane can swallow the Enter (the
// slash-command menu is still drawing), which left "/remote-control" sitting
// unsubmitted: the onboarding prompt then bounced off a non-empty composer and
// every queued message waited behind it. SubmitStuck presses Enter only while
// the composer holds exactly this text, so a retry can never submit anything
// else.
func (c *Client) sendStartupCommand(ctx context.Context, session, command string) {
	if err := c.Send(ctx, session, command); err != nil {
		c.finishStartupCommand(ctx, session, command)
	}
}

// finishStartupCommand presses Enter on a startup command still sitting whole in
// the composer. Send leaves it there when the pane is still redrawing after the
// paste (the slash-command menu): it reports ErrUnverified and never presses
// Enter, by design.
func (c *Client) finishStartupCommand(ctx context.Context, session, command string) {
	for tries := 0; tries < 3; tries++ {
		// An Enter whose effect has not shown yet is retried like before:
		// SubmitStuck presses again only while the box still holds the command.
		if submitted, err := c.SubmitStuck(ctx, session, []string{command}); submitted || (err != nil && !errors.Is(err, ErrSubmitUnconfirmed)) {
			return
		}
		c.Sleep(500 * time.Millisecond)
	}
}

// SubmitStuck presses ENTER on a composer that provably holds one of texts
// EXACTLY, and does nothing else. It reports whether the composer then cleared.
//
// It closes a measured hole. When a delivery cannot be verified bp stops
// pasting — correctly, since the message may have arrived — and the record goes
// to the transcript witness. But if the paste is sitting UNSUBMITTED in the
// composer, the witness will never find it: nothing re-reads that pane, so the
// text hangs there and the agent never sees the message. On 2026-08-23
// probot-outreach found exactly that on ig-kuanta and finished it by hand after
// checking three signals themselves. That is bp's job, not theirs.
//
// What it must never become is a second delivery, so the rules are strict:
//
//   - EXACT match only. A damaged composer is left alone — repairing means
//     re-pasting, and this path exists precisely for records that may not be
//     pasted again.
//   - The caller must have asked the transcript FIRST. Dispatch does: the
//     witness runs before the NoRepaste branch, so a message already in the
//     transcript is closed as delivered and never reaches here.
//   - Every refusal the ordinary send path has still applies — a dialog, a busy
//     pane, a foreign composer, a non-agent pane. On a Hermes pane mid-turn an
//     Enter would cancel the turn, which is why Busy is checked here too.
//
// Pressing Enter on our own unsubmitted text is not a new delivery; it is the
// same one, finished. When Enter was pressed but the box has not cleared yet it
// returns ErrSubmitUnconfirmed, so the caller knows a key went in.
func (c *Client) SubmitStuck(ctx context.Context, session string, texts []string) (bool, error) {
	if err := messagetext.Validate(texts...); err != nil {
		return false, err
	}
	if err := c.requireAgentPane(ctx, session); err != nil {
		return false, err
	}
	pane, err := c.CaptureAnsi(ctx, session)
	if err != nil {
		return false, err
	}
	if paneDialog(pane) {
		return false, ErrDialog
	}
	if Busy(pane) {
		return false, ErrBusy
	}
	if agyPhase(pane) != "" {
		width, _ := c.paneWidth(ctx, session)
		matched := false
		for _, text := range texts {
			if agyHoldsMessageAtWidth(pane, text, width) {
				matched = true
				break
			}
		}
		if !matched {
			return false, nil
		}
		return c.pressStuckEnter(ctx, session)
	}
	if _, complete := composerJudgeText(pane); !complete {
		return false, nil
	}
	if verdict, _ := classifyPaste(pane, texts); verdict != pasteExact {
		return false, nil
	}
	return c.pressStuckEnter(ctx, session)
}

// pressStuckEnter is SubmitStuck's single Enter and its check, shared with
// SubmitStuckChip once each has proved the composer holds our paste.
func (c *Client) pressStuckEnter(ctx context.Context, session string) (bool, error) {
	target := "=" + session + ":"
	if _, err := c.run(ctx, nil, "send-keys", "-t", target, "Enter"); err != nil {
		return false, err
	}
	c.Sleep(composerSettleWindow)
	after, err := c.CaptureAnsi(ctx, session)
	if err != nil {
		return false, err
	}
	if paneDialog(after) {
		return false, ErrUnverified
	}
	// Only an observed empty composer is evidence that this Enter finished the
	// hanging message. A changed or unreadable box could be someone else's text,
	// so leave it for the queue's transcript witness rather than guessing.
	if !ComposerEmpty(after) {
		return false, ErrSubmitUnconfirmed
	}
	return true, nil
}

// ClearDelivered is the legacy name of the guarded torn-paste eraser.
// The queue uses it only for unconfirmed recovery, never after a delivery witness.
func (c *Client) ClearDelivered(ctx context.Context, session string, texts []string) (bool, error) {
	if err := messagetext.Validate(texts...); err != nil {
		return false, err
	}
	if err := c.requireAgentPane(ctx, session); err != nil {
		return false, err
	}
	pane, err := c.CaptureAnsi(ctx, session)
	if err != nil {
		return false, err
	}
	if paneDialog(pane) {
		return false, ErrDialog
	}
	if Busy(pane) {
		return false, ErrBusy
	}
	if !composerFilled(pane) {
		return false, nil // nothing hanging: the ordinary case
	}
	if _, ours := StuckPaste(pane, texts); !ours {
		return false, nil // not provably ours: leave it exactly as it is
	}
	if err := c.clearWithCtrlU(ctx, session, texts); err != nil {
		return false, err
	}
	return true, nil
}

// composerFilled reports whether a composer holds anything visible, using the
// full box when it can be read and the final rendered row otherwise. A paste
// chip counts as content: it stands in for text we cannot read.
func composerFilled(pane string) bool {
	if box, ok := composerBoxText(pane); ok {
		return box != "" || pasteChip(pane)
	}
	return Typing(pane) || pasteChip(pane)
}

// clearWithCtrlU empties a composer with repeated C-u presses — never Escape,
// which would cancel a running turn.
//
// mine lists the texts C-u is allowed to erase: our own message and any queue
// record pending for this target. The moment what remains in the composer is NOT
// one of those (a human started typing, or a paste chip made the content
// unreadable) the loop stops at once with ErrTyping and leaves the rest alone.
// A nil/empty mine therefore means "erase nothing that is visible", which is what
// ClearComposer wants: it presses C-u only to settle an INVISIBLE state.
//
// At least one press always happens, because that invisible state is the whole
// reason ClearComposer exists — a composer that reads empty can still refuse the
// next paste.
// Claude Code and Codex render wrapped message rows in their composer box. On
// Claude each C-u removes one visible wrapped row, so a 10-row paste needs at
// least 10 presses, not the old fixed 8. Codex CLI 0.157.0 was measured in an
// isolated 76x20 pane on 2026-09-25: a 666-character paste rendered as 10 rows,
// and one C-u emptied the entire composer. The row-based budget remains safe
// there because the loop stops immediately on the observed empty box. Hermes
// needs two C-u presses per rendered row (measured 2026-08-22) and keeps its
// pane-specific budget.
func (c *Client) clearWithCtrlU(ctx context.Context, session string, mine []string) error {
	if err := messagetext.Validate(mine...); err != nil {
		return err
	}
	target := "=" + session + ":"
	pane, err := c.CaptureAnsi(ctx, session)
	if err != nil {
		return err
	}
	if paneDialog(pane) {
		return clearStopped(ErrDialog, pane)
	}
	if Busy(pane) {
		return clearStopped(ErrBusy, pane)
	}
	budget := 1 // ClearComposer uses this only for a visually empty, stuck editor state.
	ownedText := ""
	if len(mine) == 0 {
		if composerFilled(pane) {
			return clearStopped(ErrTyping, pane)
		}
	} else {
		owned, ours := ClearOwned(pane, mine)
		if !ours {
			return clearStopped(ErrTyping, pane)
		}
		ownedText = stripSpace(owned)
		width, widthErr := c.paneWidth(ctx, session)
		if widthErr != nil {
			return clearStopped(fmt.Errorf("%w: pane width unavailable: %v", ErrTyping, widthErr), pane)
		}
		budget, err = composerClearBudget(pane, owned, width)
		if err != nil {
			return clearStopped(ErrTyping, pane)
		}
	}
	previousText, previousRaw, stalled := "", "", 0
	trackTextTail := len(mine) > 0
	if trackTextTail {
		previousText, _ = composerBoxText(pane)
		previousRaw, _ = composerBox(pane)
	}
	for attempt := 0; attempt < budget; attempt++ {
		activity, err := c.clientActivity(ctx, session)
		if err != nil {
			return clearStopped(err, pane)
		}
		if !activity.IsZero() && c.Now().Sub(activity) < clientIdleWindow {
			return clearStopped(ErrTyping, pane)
		}
		if _, err := c.run(ctx, nil, "send-keys", "-t", target, "C-u"); err != nil {
			return clearStopped(err, pane)
		}
		c.Sleep(composerClearWindow)
		pane, err := c.CaptureAnsi(ctx, session)
		if err != nil {
			return fmt.Errorf("%w: clear stopped after %d C-u press(es); composer could not be captured", ErrTyping, attempt+1)
		}
		if paneDialog(pane) {
			return clearStopped(ErrDialog, pane)
		}
		if Busy(pane) {
			return clearStopped(ErrBusy, pane)
		}
		if ComposerEmpty(pane) {
			return nil
		}
		if !composerFilled(pane) {
			if len(mine) == 0 {
				// The slash-command settle press: nothing visible before or after,
				// on a pane whose composer is not drawn as a readable box.
				return nil
			}
			return clearStopped(ErrTyping, pane)
		}
		if trackTextTail {
			currentText, readable := composerBoxText(pane)
			currentRaw, _ := composerBox(pane)
			// What remains must still be ours: either a part of our message (a
			// clipped view scrolls earlier rows in) or a prefix of what was there
			// (a torn render shrinking from the end).
			if !readable || !(strings.Contains(ownedText, currentText) || strings.HasPrefix(previousText, currentText)) {
				return clearStopped(ErrTyping, pane)
			}
			// On multi-line agy composers, one C-u clears the current line's text
			// and the next C-u deletes the now-empty line's newline, so raw rows
			// shrink even when whitespace-stripped text is unchanged.
			if currentText == previousText && currentRaw == previousRaw {
				// One press may land before the redraw; two in a row means C-u is
				// not doing anything here, and pressing on is blind.
				if stalled++; stalled >= composerClearStallMax {
					return clearStopped(ErrTyping, pane)
				}
				continue
			}
			stalled = 0
			previousText = currentText
			previousRaw = currentRaw
		}
	}
	return clearStopped(ErrTyping, pane)
}

// ClearOwned is the check clearWithCtrlU makes before its first C-u: the
// composer must hold one of mine (StuckPaste), readable, with nothing of
// anyone else's around it. It returns the text it would erase. It reads only
// the pane, so tests can ask it about a captured screen.
func ClearOwned(pane string, mine []string) (string, bool) {
	owned, ours := StuckPaste(pane, mine)
	if !ours {
		return "", false
	}
	if _, _, readable := composerBoxAt(pane); !readable {
		return "", false
	}
	ownedText := stripSpace(owned)
	visibleText, readable := composerBoxText(pane)
	// An intact clipped prefix/suffix is a substring. A torn rendering may
	// omit interior characters, so keep the existing related-paste recovery
	// for that case, but reject extra text appended around our whole message.
	// The one appended text that is ours is a mention completion: Claude
	// Code's picker extended our trailing @token (mentionCompleted). Refusing
	// it left q915605609's completed copy in the composer with nothing able
	// to remove it (2026-11-21). Each C-u then removes a row from the end, so
	// the tail check in clearWithCtrlU sees a prefix of this view and keeps
	// going.
	if !readable || visibleText == "" ||
		(!mentionCompleted(pane, owned) && !strings.Contains(ownedText, visibleText) &&
			(strings.Contains(visibleText, ownedText) || !relatedPaste(visibleText, ownedText))) {
		return "", false
	}
	return owned, true
}

// composerClearBudget sizes one clear pass from the full message rather than
// the visible viewport. Claude can show only the cursor-side rows of a taller
// composer, so the visible row count alone can leave a hidden prefix behind.
func composerClearBudget(pane, message string, width int) (int, error) {
	rows, err := wrappedMessageRows(message, width)
	if err != nil {
		return 0, err
	}
	pressesPerRow, margin, limit := 1, composerClearMargin, composerClearAttemptsMax
	if hermesClearBudget(pane) > 0 {
		pressesPerRow, margin, limit = hermesClearPressesPerRow, hermesClearMargin, hermesClearAttemptsMax
	} else if agyPhase(pane) != "" {
		// Measured on agy 1.6.4: single logical lines and chips clear in 1 C-u,
		// while multi-line pastes take 2 C-u presses per logical line (one for
		// the line's text, one for the empty newline).
		pressesPerRow = 2
	}
	// A message taller than the cap is still ours: clearing part of it is safe,
	// and the next pass sees the remainder. Refusing would leave it all in place.
	return min(rows*pressesPerRow+margin, limit), nil
}

// composerIndent is the prompt marker column that precedes every composer row.
const composerIndent = 2

// composerRightMargin is the column span Claude keeps free at the right edge of
// the composer. Measured on Claude Code 2.1.284 at 40, 59, 64 and 100 columns:
// text wraps at pane width minus 4 (2026-09-29).
const composerRightMargin = 2

// composerContentWidth is the number of cells a composer row holds.
func composerContentWidth(paneWidth int) int {
	return paneWidth - composerIndent - composerRightMargin
}

// wrappedMessageRows counts the rows Claude renders the message in. Claude
// wraps at words: a word that does not fit moves to the next row, and only a
// word wider than a whole row is split. Counting at character wrap across the
// full width instead undercounted a 597-character message at 64 columns (10
// rows against the real 11), so a 10-row clipped viewport of our own paste
// read as a damaged paste and was left in the composer (2026-09-29,
// q319700699).
func wrappedMessageRows(message string, paneWidth int) (int, error) {
	contentWidth := composerContentWidth(paneWidth)
	if contentWidth < 1 {
		return 0, fmt.Errorf("invalid pane width %d", paneWidth)
	}
	rows := 0
	for _, line := range strings.Split(message, "\n") {
		lineRows, column := 1, 0
		for i, word := range strings.Split(line, " ") {
			cells := 0
			for _, r := range word {
				cells += composerRuneWidth(r)
			}
			if i > 0 {
				// The separating space fits, or the word starts the next row.
				if column+1+cells <= contentWidth {
					column += 1 + cells
					continue
				}
				if cells == 0 {
					continue
				}
				lineRows++
				column = 0
			}
			for column+cells > contentWidth {
				cells -= contentWidth - column
				lineRows++
				column = 0
			}
			column += cells
		}
		rows += lineRows
	}
	return rows, nil
}

func composerRuneWidth(r rune) int {
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || r == 0x200d {
		return 0
	}
	switch {
	case r >= 0x1100 && r <= 0x11ff,
		r >= 0x2e80 && r <= 0xa4cf,
		r >= 0xac00 && r <= 0xd7a3,
		r >= 0xf900 && r <= 0xfaff,
		r >= 0xfe10 && r <= 0xfe6f,
		r >= 0xff01 && r <= 0xff60,
		r >= 0xffe0 && r <= 0xffe6,
		r >= 0x1f300 && r <= 0x1faff:
		return 2
	default:
		return 1
	}
}

// clearStopped always records the exact visible remainder when a clear cannot
// finish. This is intentionally a loud refusal: it prevents a partial prefix
// from being mistaken for a clean composer or a delivered message.
func clearStopped(cause error, pane string) error {
	remaining, ok := composerBoxText(pane)
	if !ok {
		remaining = pane
	}
	return fmt.Errorf("%w: composer clear stopped; remaining visible composer text=%q", cause, remaining)
}

var bufferSequence uint64

const (
	authExpiredReason    = "pane session ended (Login expired / run /login)"
	composerOtherReason  = "composer contains other text: paste never entered"
	composerBrokenReason = "paste entered the composer incorrectly (rewritten, still does not match)"
)

// Send resolves anything of ours already hanging in the composer, then injects
// the message, lets the TUI turn a large paste into its internal "Pasted text"
// object, verifies what landed, and submits it. The return value tells the caller
// exactly which of three things happened:
//
//	nil            verified: the composer was observed holding our message and
//	               then observed to clear. (Also the outcome when the message was
//	               ALREADY sitting in the composer from an earlier attempt and one
//	               Enter finished it.)
//	ErrNotReady    proven failure: the pane could not receive it (expired login),
//	               the composer held unrelated text after the paste, or our paste
//	               landed damaged and a second attempt did not fix it. Nothing was
//	               delivered; the caller must queue the message. A verdict read
//	               off a pane that is still MOVING is not proof of anything and
//	               becomes ErrUnverified instead (see provenFailure).
//	ErrUnverified  unknown: injected and Enter pressed, but nothing confirmed it
//	               either way. The caller must NOT retry (it may have landed) and
//	               must not report it as sent either.
//
// Any other error is a plumbing failure (tmux itself, a non-agent pane, a busy
// composer) with the same meaning as before.
//
// DELIVERY is at-most-once: Enter is pressed only on content verified to be
// exactly this message, so no caller can be told "sent" twice for one message.
// The TEXT may be pasted twice — once by the damage repair — but only after the
// composer was observed empty and with no Enter in between, so a repair cannot
// produce a second delivery.
//
// If a user touches the attached client during the settle window, their mixed
// composer is left alone and Enter is deliberately not sent.
func (c *Client) Send(ctx context.Context, session, message string) error {
	_, err := c.SendWithPending(ctx, session, message, nil)
	return err
}

// SendWithPending is Send with the queue's own records in hand.
//
// pending lists the message texts already QUEUED for this target. They are used
// for one purpose: recognising bp's OWN unsubmitted paste in a non-empty
// composer. Without them a hanging paste of an earlier queued message reads as
// "a human is typing", every later delivery queues behind it, and the queue
// blocks itself — measured at four days for compec-main and 25 hours for another
// target, with `bp qstat` cheerfully reporting "still busy" at three idle agents.
//
// finished names the pending texts this call SUBMITTED out of the composer (it
// pressed Enter on text that was already sitting there, whole). The caller owns
// those queue records and must close them; leaving them open is what let a
// hand-delivered message be pasted a second time.
func (c *Client) SendWithPending(ctx context.Context, session, message string, pending []string) (finished []string, err error) {
	return c.send(ctx, session, message, pending, false)
}

// SendForce delivers a message into a pane that is MID-TURN, and it is the only
// entry point that may.
//
// Exactly one refusal is dropped: the pre-send gate's "this pane is working, do
// not touch it". Everything else stands — a target that is not an agent CLI, an
// expired login, a composer holding somebody's text, a keyboard that was in use
// a moment ago, our own hanging paste and its repair, and every verification
// step after the paste. What is being overridden is the agent's concentration,
// never anybody's input.
//
// The caller must expect ErrUnverified here, and must treat it as the ORDINARY
// outcome rather than a fault: a redrawing pane hands back torn frames, so the
// screen cannot confirm a paste it is in the middle of repainting (that is why
// provenFailure downgrades every verdict read off a busy pane). In force mode the
// screen is therefore not the decider — the transcript witness is. The queue
// record stays open, never pasted again, until the witness settles it. A "sent"
// that the screen cannot back up is precisely the claim this package refuses to
// make.
//
// It exists because the alternative was measurably worse. The WhatsApp bridge
// carried Tuna's own messages into busy panes by typing into them directly, with
// no pane lock, no duplicate guard, no witness and no cooldown; two writers in
// one composer is how two messages became one on 2026-08-17. Doing the same
// delivery HERE puts it back under all of that.
func (c *Client) SendForce(ctx context.Context, session, message string) error {
	_, err := c.send(ctx, session, message, nil, true)
	return err
}

// send is the body of every delivery. force drops the busy refusal and nothing
// else; see SendForce.
func (c *Client) send(ctx context.Context, session, message string, pending []string, force bool) (finished []string, err error) {
	if err := messagetext.Validate(pending...); err != nil {
		return nil, err
	}
	if err := messagetext.Validate(message); err != nil {
		return nil, err
	}
	// A trailing @token would open Claude Code's mention picker and the submit
	// Enter would complete it instead of sending (see TrailingMention). The
	// queue already stores the safe form; this covers callers that paste
	// directly (digest flush, workflow prompts). The appended space is invisible
	// to every verification below, which compares with whitespace stripped.
	message, _ = messagetext.NeutralizeTrailingMention(message)
	// Guard first: never inject keystrokes into a pane that is not running an
	// agent CLI. A session that dropped to a root shell (zsh) would otherwise
	// receive the message text at its shell prompt. Send is the single delivery
	// chokepoint, so checking here covers every path (deliver->Send,
	// msgq.Dispatch->Send). The check targets the exact pane keystrokes go to.
	cmd, err := c.PaneCommand(ctx, session)
	if err != nil {
		return nil, err
	}
	if cmd == "agy" {
		return nil, c.sendAgy(ctx, session, message)
	}
	if err := c.requireAgentCommand(ctx, session, cmd); err != nil {
		return nil, err
	}
	target := "=" + session + ":"
	finished, firstPane, outcome, err := c.resolveStuckPaste(ctx, target, session, message, pending, force)
	if err != nil {
		return finished, err
	}
	switch outcome {
	case stuckDelivered:
		// The composer was already holding THIS message, whole, from an earlier
		// paste whose Enter never registered. It has now been submitted: a normal
		// delivery, and emphatically not something to queue behind.
		return finished, nil
	case stuckUnresolved:
		// Ours, but it could not be finished or cleaned up. Behave exactly as a
		// busy composer does: the message is queued and nothing was mangled.
		return finished, ErrTyping
	}
	ready, err := c.readyToSend(ctx, session, firstPane, force)
	if err != nil {
		return finished, err
	}
	if !ready {
		return finished, ErrTyping
	}
	if err := c.inject(ctx, target, message); err != nil {
		return finished, err
	}

	// From this point onward the text is in the pane, so an error must never
	// mean "paste it again" unless we PROVED it did not land: ErrNotReady is
	// returned only for a composer holding foreign content or a paste that
	// arrived broken, and the ambiguous case gets ErrUnverified, which no caller
	// retries.
	c.Sleep(composerSettleWindow)
	pane, stable := c.composerStable(ctx, session)
	if stable && paneDialog(pane) {
		return finished, ErrUnverified
	}
	if !stable {
		// A client is typing or the pane could not be read: no key may be pressed
		// and nothing confirms the delivery either way, which is exactly what
		// submit would have reported after the same check.
		//
		// NOTE the consequence, measured 2026-08-23: the text is already in the
		// composer at this point and Enter is NOT pressed here, so this branch
		// leaves a hanging paste by construction. Which branch produced an
		// unverified delivery therefore matters to whoever has to clean up, and
		// that is why the causes below are named rather than collapsed into one
		// opaque verdict (six of seven panes in one salvo hit this class and
		// nobody could tell which cause it was).
		return finished, fmt.Errorf("%w: %s", ErrUnverified, UnverifiedClientActive)
	}
	pane, ok, repairErr := c.checkPaste(ctx, target, session, message, pane)
	if errors.Is(repairErr, ErrPasteNotVisible) {
		return finished, repairErr
	}
	if repairErr != nil {
		return finished, fmt.Errorf("mangled-paste repair stopped: %w", repairErr)
	}
	if !ok {
		return finished, c.provenFailure(ctx, session, pane, composerBrokenReason)
	}
	switch c.submit(ctx, target, session, message, &pane) {
	case sendVerified:
		return finished, nil
	case sendUsageLimited:
		limitedPane, captureErr := c.CaptureAnsi(ctx, session)
		if captureErr == nil {
			return finished, usageLimitError(limitedPane)
		}
		return finished, ErrUsageLimited
	case sendMismatch:
		return finished, c.provenFailure(ctx, session, pane, composerOtherReason)
	case sendUnowned:
		return finished, fmt.Errorf("%w: %s", ErrUnverified, UnverifiedComposerOwnership)
	case sendPasteNotSeen:
		return finished, ErrPasteNotVisible
	default:
		return finished, fmt.Errorf("%w: %s", ErrUnverified, UnverifiedSubmitUnconfirmed)
	}
}

// provenFailure decides whether a non-delivery verdict may be reported as PROOF
// (ErrNotReady, which the caller retries) or only as doubt (ErrUnverified, which
// nobody retries).
//
// The verdict itself was read off ONE capture. That is sound on a still pane and
// worthless on a moving one: a pane redrawing mid-turn hands back torn frames,
// and on q163159804 (2026-08-15) those frames produced alternating
// "composer contains other text" / "paste entered the composer incorrectly" verdicts for a
// message the agent had ALREADY queued internally. Each verdict said "provably
// not delivered", the record stayed pending, and the daemon pasted the same
// message again every 30 seconds.
//
// So the screen is asked a second time before the word "proof" is used. The
// verdict stands only when a fresh capture shows the very same still composer:
//
//   - the capture fails       -> we cannot see anything, so we know nothing
//   - the pane reads BUSY     -> the frame the verdict came from was a moving one
//   - the composer changed    -> likewise; the verdict described a frame, not a state
//
// Every one of those downgrades to ErrUnverified. Nothing is re-injected on
// either path, so this can never produce a second delivery — it only decides
// what the caller is allowed to believe.
func (c *Client) provenFailure(ctx context.Context, session, verdictPane, reason string) error {
	fresh, err := c.CaptureAnsi(ctx, session)
	if err != nil || Busy(fresh) {
		return ErrUnverified
	}
	if composerSnapshot(fresh) != composerSnapshot(verdictPane) {
		return ErrUnverified
	}
	return fmt.Errorf("%w: %s", ErrNotReady, reason)
}

// composerSnapshot reduces a capture to the composer state a verdict rests on,
// read the same way every verdict in this package reads it: the full box while
// it is a complete view, the final rendered row otherwise, and a bare marker for
// a paste chip (whose content cannot be read at all, so two chips are as equal
// as they can ever be known to be). The prefix keeps the three readings from
// comparing equal to one another by accident.
func composerSnapshot(pane string) string {
	if pasteChip(pane) {
		return "chip"
	}
	if box, ok := composerJudgeText(pane); ok {
		return "box:" + box
	}
	return "row:" + composerContent(pane)
}

// inject delivers one bracketed paste in every supported TUI. Without -p,
// Codex Vim Normal interprets rapid characters as commands, and Hermes/OpenCode
// may submit individual lines. No Escape or insert-mode keystrokes are needed.
// tmux emits the markers only when the application enabled bracketed paste.
func (c *Client) inject(ctx context.Context, target, message string) error {
	if err := messagetext.Validate(message); err != nil {
		return err
	}
	buffer := fmt.Sprintf("bp-agentmsg-%d-%d", os.Getpid(), atomic.AddUint64(&bufferSequence, 1))
	if _, err := c.run(ctx, []byte(message), "load-buffer", "-b", buffer, "-"); err != nil {
		return err
	}
	paste := []string{"paste-buffer", "-b", buffer, "-d", "-p", "-t", target}
	if _, err := c.run(ctx, nil, paste...); err != nil {
		// A failed paste may leave the uniquely named buffer behind.
		_, _ = c.run(ctx, nil, "delete-buffer", "-b", buffer)
		return err
	}
	return nil
}

// stuckOutcome is what the pre-send gate made of a non-empty composer.
type stuckOutcome int

const (
	// stuckAbsent: nothing of ours to resolve. Either the composer is empty, or
	// it holds text we may not touch — readyToSend then makes the same call it
	// always did (empty -> proceed, anything else -> ErrTyping -> queue).
	stuckAbsent stuckOutcome = iota
	// stuckDelivered: the composer held the message we were about to send, and
	// pressing Enter submitted it. Nothing left to paste.
	stuckDelivered
	// stuckUnresolved: ours, but not resolvable right now (Enter did not clear
	// it, or the clearing was refused). The caller queues, as for a busy pane.
	stuckUnresolved
)

// resolveStuckPaste is the fix for the deadlock, and the one place bp is allowed
// to touch a composer it did not just paste into.
//
// It answers a question the old code never asked: is this text in the composer
// SOMEONE ELSE'S, or is it OUR OWN paste whose Enter never registered? The full
// box content (never the single visible row — a multi-line paste could never be
// compared against the message that produced it) is matched against the message
// about to be sent and every queue record pending for this target:
//
//	exact    -> our unsubmitted paste, intact. Finish it with the same submit
//	            machinery a fresh paste uses, verify the composer clears, and
//	            report it as the normal delivery it is. Never queue behind it.
//	damaged  -> our paste, mutilated (truncated, or sharing a long affix). Enter
//	            is NEVER pressed: that is precisely how the operator's message
//	            went out with its leading ~200 characters missing. The composer is
//	            cleared with C-u and the caller re-pastes the whole message.
//	foreign  -> somebody's half-written line, an unreadable paste chip, or a pane
//	            whose structure we do not recognise. Untouched, queued, exactly as
//	            before. Every doubt resolves into this branch.
//
// Two refusals come before any of that: a BUSY pane is never touched at all, and
// neither is a composer whose attached client showed keyboard activity inside
// clientIdleWindow — if a human is at the keyboard, whatever is in the box is
// theirs by default.
//
// The returned pane is the capture this gate took, handed on to readyToSend as
// its first pass so an untouched pane is never captured twice; it is empty
// whenever a key was pressed and the capture is therefore stale.
func (c *Client) resolveStuckPaste(ctx context.Context, target, session, message string, pending []string, force bool) ([]string, string, stuckOutcome, error) {
	pane, err := c.CaptureAnsi(ctx, session)
	if err != nil {
		return nil, "", stuckAbsent, err
	}
	// A pane asking its human a question is refused before anything else, force
	// or not. Measured 2026-08-23 (probot-outreach-ig-kuanta): a Hermes
	// permission prompt draws an EMPTY composer and no spinner, so every other
	// gate here reads it as idle — and the paste's Enter would have answered
	// "Allow once" on a security dialog. bp does not answer questions put to
	// people; it waits, and says why (BlockedByDialog).
	if paneDialog(pane) {
		return nil, "", stuckAbsent, ErrDialog
	}
	if Busy(pane) && (!force || agyPhase(pane) != "" || hermesForceRefused(pane)) {
		// A pane mid-turn is refused HERE, before anything is pasted. It used to
		// fall through as stuckAbsent into readyToSend, which asks about typing,
		// credentials and client activity but never about BUSY — so a message was
		// pasted into a running turn, the redrawing screen was then read for
		// verification, and the torn frames it produced became "proof" of
		// non-delivery. That is the loop measured on q163159804 (2026-08-15): one
		// message delivered three times. The caller queues it, exactly as it does
		// for a busy composer.
		//
		// force is the single exception, and it is narrow on purpose: it says the
		// sender already knows the agent is working and wants the message in the
		// pane anyway (SendForce). The verification below still runs and will still
		// read torn frames off the redrawing screen — which is why a forced
		// delivery normally comes back ErrUnverified and is settled by the
		// transcript rather than by the screen. The gates BELOW this one are not
		// touched by force: a filled composer, a keyboard in use and an expired
		// login refuse a forced message exactly as they refuse any other.
		//
		// AND ONE PANE TYPE TAKES BACK THE EXCEPTION (2026-08-22). On a Hermes
		// pane the busy gate is ABSOLUTE, force or not. Measured in
		// blueprint-hermes-test: a working Hermes draws
		// "⚕ ❯ msg=interrupt · /queue · /bg · /steer · Ctrl+C cancel" — Enter
		// while busy INTERRUPTS the turn rather than queueing behind it (Hermes'
		// own queue needs a /queue prefix, i.e. rewriting the operator's message,
		// which bp does not do). Everything --force-busy was designed around
		// assumes the worst case is an awkwardly interleaved message; here the
		// worst case is a cancelled turn, the same harm as pressing Escape, which
		// bp has been forbidden from doing since 2026-08-11. So a forced message
		// to a busy Hermes queues like any other and goes in when the turn ends.
		return nil, "", stuckAbsent, ErrBusy
	}
	// An empty composer is the overwhelmingly common case and needs nothing from
	// this gate — not even the client-activity round trip readyToSend will make.
	if !composerFilled(pane) {
		return nil, pane, stuckAbsent, nil
	}
	activity, err := c.clientActivity(ctx, session)
	if err != nil {
		return nil, "", stuckAbsent, err
	}
	if !activity.IsZero() && c.Now().Sub(activity) < clientIdleWindow {
		// Someone is at the keyboard: the composer is theirs until proven
		// otherwise, and readyToSend will queue the message.
		return nil, pane, stuckAbsent, nil
	}
	texts := append([]string{message}, pending...)
	verdict, text := classifyPaste(pane, texts)
	switch verdict {
	case pasteExact:
		if c.submitWithUsageLimit(ctx, target, session, text, &pane, false) != sendVerified {
			// Enter did not clear it. Nothing was re-injected and nothing was
			// destroyed; the message goes to the queue like any busy pane.
			return nil, "", stuckUnresolved, nil
		}
		if text == message {
			return nil, "", stuckDelivered, nil
		}
		// A DIFFERENT queued message was sitting there and has now been
		// delivered. Its record must be closed by the caller (or the queue would
		// paste it again), and our own message still has to go in.
		return []string{text}, "", stuckAbsent, nil
	case pasteDamaged:
		if err := c.clearWithCtrlU(ctx, session, texts); err != nil {
			return nil, "", stuckUnresolved, nil
		}
		return nil, "", stuckAbsent, nil
	default:
		// bp open's own onboarding prompt is bp's text too. Measured 2026-10-08
		// (probot-equity, load ~30): its Enter never registered, and every queued
		// message then waited behind "someone is typing" for half an hour. Only an
		// exact match is submitted; the agent then starts its first turn, so the
		// message waits for the next pass like any busy pane.
		if onboarding := OnboardingPrompt(session); message != onboarding {
			if verdict, text := classifyPaste(pane, []string{onboarding}); verdict == pasteExact {
				c.submitWithUsageLimit(ctx, target, session, text, &pane, false)
				return nil, "", stuckUnresolved, nil
			}
		}
		return nil, pane, stuckAbsent, nil
	}
}

// checkPaste verifies, BEFORE any Enter, that what landed in the composer is
// what we pasted, and returns the pane capture the submit step should judge on.
//
// pane is the capture taken after the settle window; it has already passed the
// client-activity check. The verdicts:
//
//   - the box reads exactly our message (a wrap included, since whitespace is
//     stripped): submit.
//   - the box cannot be read (no status footer, a collapsed empty composer, a
//     Codex pane, a paste chip standing in for the text): unchanged behavior —
//     submit decides on the single rendered row, as it always has.
//   - the box is tall enough to scroll (composerBoxScrollRows) or starts at the
//     top of the capture: the render is a window, not the content. Treated as
//     unreadable rather than damaged: a scrolled box read as damaged every time
//     would clear, re-paste and queue the same message forever.
//   - the box is a PREFIX of our message: keep waiting, then refuse if it never
//     fills; Enter would deliver only the fragment.
//   - Codex fills a short pane from a blank top and shows a later part of the
//     message: unreadable, for the same reason. Checked after the prefix rule.
//   - the box is related to our message but shorter/altered: our paste arrived
//     broken. Clear it and paste it ONCE more. If the second attempt still does
//     not match, ok=false and the caller returns ErrNotReady so the message is
//     queued rather than delivered mangled.
//   - the box holds something unrelated: our paste never landed. ok=false, and
//     no key is pressed on someone else's text.
//
// What this cannot catch: anything the pane does not RENDER. Content scrolled out
// of the visible box, a truncation hidden behind a paste chip, or bytes the TUI
// accepted but drew differently are all invisible here — the box is evidence
// about the screen, not about the composer's internal buffer. The final witness
// for a delivery is still the agent's own transcript (see msgq reconciliation).
func (c *Client) checkPaste(ctx context.Context, target, session, message, pane string) (string, bool, error) {
	paneWidth := 0
	if _, _, isClaude := claudeComposerBoxAt(pane); isClaude {
		paneWidth, _ = c.paneWidth(ctx, session)
	}
	verdict := c.pasteIntegrity(pane, message, paneWidth)
	// A paste still landing is given time before anything is decided about it.
	// The wait is bounded and it presses no keys: either the composer completes,
	// or the message is queued with nothing partial delivered. An EMPTY box is
	// a paste not drawn yet and waits the same way: pressing Enter on it would
	// submit nothing, and giving up at once left the paste to appear later and
	// hang unsubmitted. A paste visible on the first capture never waits.
	for attempt := 0; (verdict == pasteIncomplete || verdict == pasteAbsent) && attempt < pasteFillAttempts; attempt++ {
		c.Sleep(composerSettleWindow)
		next, ok := c.composerStable(ctx, session)
		if !ok {
			if verdict == pasteAbsent {
				// Never ok=false here: the caller would read a still-empty box
				// as proof of failure and paste again, while ours may yet appear.
				return pane, false, ErrPasteNotVisible
			}
			return pane, false, nil
		}
		pane = next
		verdict = c.pasteIntegrity(next, message, paneWidth)
	}
	if verdict == pasteIncomplete {
		return pane, false, nil
	}
	if verdict == pasteAbsent {
		return pane, false, ErrPasteNotVisible
	}
	if verdict == pasteMangled {
		// LOOK TWICE before acting on bad news. A TUI may render a long paste in
		// stages, and the first frame is then a partial view that is
		// indistinguishable from a torn paste. Measured 2026-08-26 on the first
		// real delivery to an opencode agent: the settle-window capture caught
		// the literal half-drawn text, bp cleared and re-pasted it, and the
		// SECOND read raced the same way — the message was queued as broken while
		// what actually sat in the composer was a perfectly good "[Pasted ~1
		// lines]" chip.
		//
		// Scoped to MANGLED on purpose: that is the verdict that presses C-u on
		// somebody's pane. The unrelated-content verdict (pasteBroken) already
		// has its own second look one level up — the still-frame check in Send —
		// and duplicating it here would only make a refusal slower.
		c.Sleep(composerSettleWindow)
		if next, ok := c.composerStable(ctx, session); ok {
			pane = next
			verdict = c.pasteIntegrity(next, message, paneWidth)
		}
	}
	switch verdict {
	case pasteIntact:
		return pane, true, nil
	case pasteMangled:
		// Repair exactly once: clear our own broken text, paste it again, and
		// re-verify. Re-pasting is not a second DELIVERY — no Enter has been
		// pressed, and the composer was observed empty in between.
		if err := c.clearWithCtrlU(ctx, session, []string{message}); err != nil {
			return pane, false, err
		}
		if err := c.inject(ctx, target, message); err != nil {
			return pane, false, err
		}
		c.Sleep(composerSettleWindow)
		next, ok := c.composerStable(ctx, session)
		if !ok {
			return pane, false, nil
		}
		switch c.pasteIntegrity(next, message, paneWidth) {
		case pasteIntact:
			return next, true, nil
		case pasteMangled:
			if paneWidth == 0 {
				break
			}
			// Claude: still our own broken text, so take it back out. Leaving
			// it made the next attempt read the composer as foreign and block
			// the target until a human pressed Enter on it (2026-09-29,
			// q319700699).
			if err := c.clearWithCtrlU(ctx, session, []string{message}); err != nil {
				return next, false, err
			}
			if cleared, ok := c.composerStable(ctx, session); ok {
				next = cleared
			}
		}
		return next, false, nil
	case pasteBroken:
		return pane, false, nil
	case pasteAbsent:
		return pane, false, ErrPasteNotVisible
	default:
		return pane, true, nil
	}
}

// pasteVerification is checkPaste's reading of a pane.
type pasteVerification int

const (
	// pasteUnreadable: no usable box view; judge as before, on the single row.
	pasteUnreadable pasteVerification = iota
	// pasteIntact: the box holds exactly our message.
	pasteIntact
	// pasteMangled: our message, damaged — repairable by clear + re-paste.
	pasteMangled
	// pasteBroken: unrelated content where our paste should be. Proof of failure.
	pasteBroken
	// pasteIncomplete: a view of the composer holding only the OPENING of our
	// message. Never submittable: Enter would deliver the fragment and close the
	// record as if the whole message had gone.
	pasteIncomplete
	// pasteAbsent: a readable, EMPTY box right after the paste. The paste has
	// not been drawn yet (or never arrived); checkPaste waits for it like an
	// incomplete one and presses nothing.
	pasteAbsent
)

func (c *Client) pasteIntegrity(pane, message string, paneWidths ...int) pasteVerification {
	if pasteChip(pane) {
		return pasteUnreadable
	}
	box, top, ok := composerBoxAt(pane)
	if !ok {
		return pasteUnreadable
	}
	got, want := stripSpace(box), stripSpace(message)
	switch {
	case got == want:
		return pasteIntact
	case got == "":
		// Empty right after the paste: not drawn yet, or the pane swallowed it.
		return pasteAbsent
	case composerBoxRows(box) >= composerBoxScrollRows || top <= 1:
		// A window onto a taller composer, not proof of anything about content.
		return pasteUnreadable
	case strings.HasPrefix(want, got):
		// A visible prefix of our message: the paste is still arriving, or part
		// of it was lost on the way in. This check precedes the short Codex
		// viewport test, so a prefix remains non-submittable even when the pane
		// is short. Pressing Enter here is exactly how the fleet lost message
		// bodies. Measured on the receiving side: q952220088
		// arrived at probot-outreach as 81 characters of 716, and the 31 Aug cron
		// trigger arrived at probot-main as 135 of 701, both cut mid-word, both
		// closed as delivered. The other half of the same event is the composer
		// left holding the REST (q379943625), which is what a tail looks like once
		// its head has been submitted without it.
		//
		// The tear itself is app-side and rare — reproduced once in 25 pastes of
		// a 701-character message into a disposable Claude pane, settling short,
		// so bytes are genuinely lost rather than merely late. bp cannot stop it;
		// it can refuse to turn it into a delivery.
		return pasteIncomplete
	case len(paneWidths) > 0 && claudeComposerTailMatches(pane, message, paneWidths[0]):
		// Claude's cursor-anchored viewport can show a contiguous suffix while
		// hiding the opening rows. The tail match proves this is our full paste,
		// so submission can continue without treating the clipped view as damage.
		return pasteIntact
	case claudeBoxMarked(pane, top, box):
		// Claude says rows are out of view, and what shows is not our tail: a
		// part of the composer, not evidence that the paste is damaged.
		return pasteUnreadable
	case codexComposerViewportFillsPane(pane, top):
		// A short Codex pane showing a later part of the composer. Checked only
		// after the prefix rule, so a paste still arriving is never submitted.
		return pasteUnreadable
	case relatedPaste(got, want):
		return pasteMangled
	default:
		return pasteBroken
	}
}

// sendResult is submit's verdict, mapped to Send's error contract above.
type sendResult int

const (
	// sendUnverified is the default: nothing observed contradicts delivery, and
	// nothing confirms it.
	sendUnverified sendResult = iota
	// sendVerified: the composer was seen holding our message and later seen
	// empty (or, on a busy Codex, moved into its native queue).
	sendVerified
	// sendUsageLimited means Enter left our exact text in Claude's composer while
	// its usage-limit notice was visible, and the owned clear succeeded.
	sendUsageLimited
	// sendMismatch: the composer holds content unrelated to our message, which
	// proves the paste never landed.
	sendMismatch
	// Text may contain an edit or a partial render; leave it untouched.
	sendUnowned
	// sendPasteNotSeen: the composer read empty straight after the paste, so
	// no Enter was pressed (ErrPasteNotVisible).
	sendPasteNotSeen
)

// submit presses Enter to send the freshly injected message, then verifies the
// composer actually cleared. Under load Claude Code's paste detector can fold
// the injecting text and the Enter into a single PTY read and treat the
// trailing newline as pasted content instead of a submit, leaving the message
// stuck in a now-MULTILINE composer ("/compact" plus a literal trailing
// newline). On current builds a later, separately-read Enter submits that
// state; on older long-running builds every further Enter only appends another
// newline. submit therefore distinguishes the two verified states:
//
//   - composer still holds exactly our message on a single line: press Enter
//     again (bounded by submitRetries).
//   - composer holds our message plus trailing EMPTY lines before the box
//     border: do NOT press Enter; delete one newline per empty line with
//     BSpace, re-verify the composer is single-line and still exactly our
//     message, and only then press Enter once. One recovery attempt total; if
//     the BSpaces were ignored (old-build vim insert boundary) give up
//     silently — ambiguity resolves to delivered, as before.
//
// The retries never re-inject the text — only keypresses repeat — so the
// operation stays at-most-once. No key is ever sent while the composer content
// differs from our message or an attached client showed recent activity, so a
// user who started editing is never disturbed and their input never mangled.
//
// Alongside the keypresses submit REPORTS what it observed. A delivery counts as
// verified only when the composer was seen holding our message (held) and later
// seen empty; an empty composer that never held it is not evidence of anything,
// because that is exactly what a pane that swallowed the paste looks like. A
// composer holding unrelated content is the opposite: proof the paste is gone.
// first, when non-nil, is a capture already taken (and already checked for
// client activity) that the first attempt judges on instead of capturing again:
// the integrity check in Send/resolveStuckPaste has just looked at the composer,
// and a second capture would only widen the window between looking and pressing.
func (c *Client) submit(ctx context.Context, target, session, message string, first *string) sendResult {
	return c.submitWithUsageLimit(ctx, target, session, message, first, true)
}

func (c *Client) submitWithUsageLimit(ctx context.Context, target, session, message string, first *string, detectUsageLimit bool) sendResult {
	want := stripSpace(message)
	held := false
	// entered: the last key was Enter, so a late repaint can still confirm it.
	entered := false
	for attempt := 0; attempt <= submitRetries; attempt++ {
		var pane string
		var ok bool
		if attempt == 0 && first != nil {
			pane, ok = *first, true
		} else {
			pane, ok = c.composerStable(ctx, session)
		}
		if !ok {
			return sendUnverified
		}
		// A dialog may appear after paste or the first Enter. It receives
		// keys instead of the composer, even over a stale native-queue hint.
		if paneDialog(pane) {
			return sendUnverified
		}
		paneWidth := 0
		if _, _, isClaude := claudeComposerBoxAt(pane); isClaude {
			paneWidth, _ = c.paneWidth(ctx, session)
		}
		if detectUsageLimit && attempt > 0 && UsageLimitReason(pane) != "" {
			if box, readable := composerBoxText(pane); readable && box == want {
				if err := c.clearWithCtrlU(ctx, session, []string{message}); err == nil {
					return sendUsageLimited
				}
				return sendUnverified
			}
		}
		verdict := classifyComposerAtWidth(pane, message, paneWidth)
		owned := composerHoldsMessageAtWidth(pane, message, paneWidth)
		// Classification accepts prefixes to avoid repasting ambiguous text.
		// That is not permission to submit a user's suffix or a partial frame.
		// Claude's collapsed chip supports the first Enter only.
		if verdict == composerMine && !owned && !(attempt == 0 && claudePasteChip(pane)) {
			return sendUnowned
		}
		if codexBusyQueue(pane) {
			if verdict != composerMine || !owned {
				return sendUnowned
			}
			// TOCTOU: the target went BUSY after Dispatch's idle check and our
			// paste. On a busy Codex, Enter never submits (it only expands the
			// chip); the message must be pushed into Codex's own native queue
			// with Tab. This branch takes precedence over the Enter/BSpace paths
			// so Enter is never sent while the affordance is present.
			_, _ = c.run(ctx, nil, "send-keys", "-t", target, "Tab")
			held, entered = true, false // the affordance renders under OUR paste chip
			c.Sleep(submitVerifyWindow)
			next, ok := c.composerStable(ctx, session)
			if !ok || paneDialog(next) {
				return sendUnverified
			}
			if !Typing(next) && !codexPasteChip(next) {
				// Composer cleared: the message moved into Codex's queue.
				// Tab-queuing is a real delivery, and it was observed both
				// holding and clearing, so it counts as verified.
				return sendVerified
			}
			// Still holding our paste: retry Tab, bounded by the loop. If it
			// never clears we give up silently at the bound WITHOUT ever
			// falling through to Enter.
			continue
		}
		switch verdict {
		case composerCleared:
			// Empty composer. After we watched it hold our message this is the
			// submit we were waiting for; before that (attempt 0, straight after
			// the paste) it proves nothing — the paste may never have registered.
			if held {
				return sendVerified
			}
			if !entered {
				// No Enter was pressed: say so, rather than the generic
				// "submission unverified", which reads as if one was.
				return sendPasteNotSeen
			}
			return sendUnverified
		case composerOther:
			// The pane holds someone else's text where our paste should be: the
			// message is provably gone. Report it so the caller queues it.
			return sendMismatch
		}
		held = true
		if attempt > 0 {
			if !composerHoldsMessageAtWidth(pane, message, paneWidth) {
				// Ours, but not in a form another Enter may be pressed on: a
				// partial/wrapped render, or our text with a user's keystrokes
				// appended. Stop pressing keys; the outcome is unknown.
				return sendUnverified
			}
			empty, foreign, found := composerTrail(pane)
			if foreign {
				// Continuation rows can be our own soft-wrapped message. The
				// complete box must match before another Enter; never backspace
				// these rows as if they were empty lines inserted by paste mode.
				if box, ok := composerBoxText(pane); !ok || box != want {
					return sendUnverified
				}
				empty = 0
			}
			if found && empty > 0 {
				// Multiline-stuck: Enter would only append newlines here.
				// One recovery attempt total, and never for a newline count
				// our own keypresses could not have produced.
				if empty > submitBackspaceMax {
					return sendUnverified
				}
				if c.recoverTrailingNewlines(ctx, target, session, want, empty) {
					// Verified single-line composer holding exactly our
					// message: one final Enter, then stop either way. Nothing
					// re-checks the composer afterwards, so the outcome of that
					// last Enter is honestly reported as unverified.
					_, _ = c.run(ctx, nil, "send-keys", "-t", target, "Enter")
				}
				return sendUnverified
			}
		}
		_, _ = c.run(ctx, nil, "send-keys", "-t", target, "Enter")
		entered = true
		if attempt < submitRetries {
			c.Sleep(submitVerifyWindow)
		}
	}
	// The bound was reached with the composer still holding our message. A
	// loaded TUI repaints late (load 31-36 on 2026-10-08: the transcript had
	// the message while three reads in 600ms still showed it), so watch a
	// little longer WITHOUT pressing keys: a clear after we saw it held is
	// the submit we were waiting for.
	for waited := time.Duration(0); held && entered && waited < submitSettleWindow; waited += submitVerifyWindow {
		c.Sleep(submitVerifyWindow)
		pane, ok := c.composerStable(ctx, session)
		if !ok || paneDialog(pane) {
			return sendUnverified
		}
		paneWidth := 0
		if _, _, isClaude := claudeComposerBoxAt(pane); isClaude {
			paneWidth, _ = c.paneWidth(ctx, session)
		}
		switch classifyComposerAtWidth(pane, message, paneWidth) {
		case composerCleared:
			return sendVerified
		case composerMine:
			continue
		}
		return sendUnverified
	}
	// Every Enter was ignored, and we cannot tell whether the first one landed.
	return sendUnverified
}

// composerStable captures the pane and reports false on any error or when an
// attached client showed keyboard activity inside the idle window — the signal
// to abort all further keypresses and leave the composer to its user.
func (c *Client) composerStable(ctx context.Context, session string) (string, bool) {
	pane, captureErr := c.CaptureAnsi(ctx, session)
	activity, activityErr := c.clientActivity(ctx, session)
	if captureErr != nil || activityErr != nil {
		return "", false
	}
	if !activity.IsZero() && c.Now().Sub(activity) < clientIdleWindow {
		return "", false
	}
	return pane, true
}

// recoverTrailingNewlines deletes count literal newlines from the end of the
// composer with individual BSpace presses, then verifies the composer is a
// single line again and still holds exactly want. It returns true only in that
// fully verified state; any other outcome (BSpace ignored by an old build,
// content changed, client activity, capture error) returns false so the caller
// gives up without sending Enter.
func (c *Client) recoverTrailingNewlines(ctx context.Context, target, session, want string, count int) bool {
	for i := 0; i < count; i++ {
		_, _ = c.run(ctx, nil, "send-keys", "-t", target, "BSpace")
		c.Sleep(submitBackspaceDelay)
	}
	pane, ok := c.composerStable(ctx, session)
	if !ok {
		return false
	}
	if composerContent(pane) != want {
		return false
	}
	empty, foreign, found := composerTrail(pane)
	return found && !foreign && empty == 0
}

// OpenOptions records how to reopen an agent. Model, effort and service tier
// remain owned by Codex's persisted thread and configuration, never bp defaults.
type OpenOptions struct {
	Resume        bool   `json:"resume,omitempty"`
	ResumeID      string `json:"resumeId,omitempty"`
	Codex         bool   `json:"codex,omitempty"`
	Remote        string `json:"remote,omitempty"`
	Hermes        bool   `json:"hermes,omitempty"`
	OpenCode      bool   `json:"opencode,omitempty"`
	Agy           bool   `json:"agy,omitempty"`
	NativeAccount int    `json:"nativeAccount,omitempty"`
	// NativeEnv is assembled and shell-quoted at launch. Never accept
	// environment assignments from a stored agentbook.
	NativeEnv string `json:"-"`
	NoSandbox bool   `json:"noSandbox,omitempty"`
	// Args are the native CLI flags the agent was launched with (model,
	// reasoning effort, --search, --yolo, …). They are recorded so a revive or
	// resume comes back in the same mode rather than the harness default
	// (#25), and are passed verbatim after the harness binary.
	Args []string `json:"args,omitempty"`
	// ClaudeAccount is the stored Claude account a Claude agent was launched
	// on, and ClaudeConfigDir the account profile it ran in. bp recomputes
	// both from the agentbook binding at every launch; they are recorded
	// for inspection only.
	ClaudeAccount   string `json:"claudeAccount,omitempty"`
	ClaudeConfigDir string `json:"claudeConfigDir,omitempty"`
	// User is the Unix user the agent runs as; empty means bp's own user
	// (docs/non-root-agents.md). Its Claude data lives in that user's home.
	User string `json:"user,omitempty"`
	// Progress, when set, receives one line per launch step and names what a
	// slow launch is waiting on, instead of a silent multi-minute wait (#22).
	Progress func(string) `json:"-"`
	NoPrompt bool         `json:"-"`
	// RemoteControl connects a Claude pane to Remote Control at startup
	// (/remote-control, then /rename so the bridge shows the agent name). Off
	// by default (config remoteControlOnOpen); a resumed session that
	// reconnects on its own is then disconnected.
	RemoteControl bool `json:"-"`
	Legacy        bool `json:"-"`
	// Launcher is an internal, shell-quoted wrapper for local managed sessions.
	// It receives the complete native command as one argument.
	Launcher string `json:"-"`
}

var codexThreadID = regexp.MustCompile(`^[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// IsClaude reports the default harness when no other CLI was selected.
func (o OpenOptions) IsClaude() bool {
	return !o.Codex && !o.Hermes && !o.OpenCode && !o.Agy
}

// Harness returns the CLI name selected by these launch options.
func (o OpenOptions) Harness() string {
	switch {
	case o.Codex:
		return "codex"
	case o.Hermes:
		return "hermes"
	case o.OpenCode:
		return "opencode"
	case o.Agy:
		return "agy"
	}
	return "claude"
}

func (o OpenOptions) Validate() error {
	if boolCount(o.Codex, o.Hermes, o.OpenCode, o.Agy) > 1 {
		return fmt.Errorf("choose one harness")
	}
	if o.Agy {
		if err := o.validateAgy(); err != nil {
			return err
		}
	}
	if o.NoSandbox && !o.Codex {
		return fmt.Errorf("--no-sandbox requires Codex")
	}
	if o.Remote != "" {
		if !o.Codex || CodexSocket("/home", o.Remote) == "" {
			return fmt.Errorf("--remote requires Codex and a unix:// endpoint")
		}
		if !o.NoSandbox {
			return fmt.Errorf("remote execution leaves the TUI sandbox; use an explicitly approved --no-sandbox launch")
		}
	}
	if o.ResumeID != "" && !codexThreadID.MatchString(o.ResumeID) {
		return fmt.Errorf("invalid session/thread id")
	}
	return nil
}

func boolCount(values ...bool) int {
	count := 0
	for _, value := range values {
		if value {
			count++
		}
	}
	return count
}

const (
	portableOnboarding = "You are the '%s' bp agent. Follow the user's instructions and the agent rules in your own working directory. Read bp help, bp config path and bp book to learn this machine's configuration and coordinator; do not assume server-specific paths or privileges. Use bp status, bp msg and bp qstat for communication; let the queue preserve busy agents and user input. Do not manually type into other panes. Briefly report readiness in the user's language."
)

// OnboardingPrompt is the first prompt bp open gives a new agent named session.
func OnboardingPrompt(session string) string {
	return fmt.Sprintf(portableOnboarding, session)
}

// mungeProjectPath replicates Claude Code's cwd -> project-dir encoding: every
// byte that is not an ASCII letter or digit becomes '-' (so "/srv/probot-business"
// -> "-srv-probot-business", and "/srv/kitap/.worktrees/x" -> "-srv-kitap--worktrees-x").
func mungeProjectPath(dir string) string {
	b := make([]byte, len(dir))
	for i := 0; i < len(dir); i++ {
		c := dir[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			b[i] = c
		default:
			b[i] = '-'
		}
	}
	return string(b)
}

// ClaudeProjectsRoot is the directory where Claude Code stores per-cwd session
// logs: $CLAUDE_CONFIG_DIR/projects, else ~/.claude/projects. The home falls back
// to the user database when HOME is unset (systemd units), so a HOME-less bp
// reads the same directory as the daemon running as the same user. Account
// profiles link their projects directory to the base home, so this one root
// serves every agent whatever CLAUDE_CONFIG_DIR it runs with. The result is
// empty, never relative, when no home directory is known; path builders below
// refuse an empty root with ErrClaudeHomeUnknown.
func ClaudeProjectsRoot() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, "projects")
	}
	home, err := userhome.Dir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "projects")
}

// ErrClaudeHomeUnknown reports that this process cannot locate Claude Code's
// transcripts: no CLAUDE_CONFIG_DIR, no HOME and no user database home.
var ErrClaudeHomeUnknown = errors.New("Claude transcript root unknown in this process: no CLAUDE_CONFIG_DIR, HOME is not set and the user database has no home for this uid")

// ClaudeProjectDir is the native transcript directory for one absolute cwd,
// empty when ClaudeProjectsRoot is unknown.
func ClaudeProjectDir(dir string) string {
	root := ClaudeProjectsRoot()
	if root == "" {
		return ""
	}
	return filepath.Join(root, mungeProjectPath(dir))
}

// readCustomTitle returns the customTitle set for a Claude session file (via the
// `{"type":"custom-title",...}` records bp writes with /rename).
//
// A session can be renamed more than once, and each /rename APPENDS a fresh
// record rather than rewriting the first one, so the newest record is the
// session's real name. Reading whichever record comes first would report the
// name the agent used to have — which is exactly what made a renamed agent show
// "-" in bp status and made `bp open --resume` miss its own conversation.
//
// So: never stop at the first hit. Small files are read whole; large ones get a
// bounded head scan (the common case: titled on line 1 and never renamed) plus a
// bounded tail scan, and the tail wins whenever it holds a record, because a
// later rename can only have landed at the end.
func ReadCustomTitle(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", false
	}

	if info.Size() <= titleTailBytes {
		return lastCustomTitle(f, -1)
	}

	head, headOK := lastCustomTitle(f, 200)
	if _, err := f.Seek(info.Size()-titleTailBytes, io.SeekStart); err != nil {
		return head, headOK
	}
	tail := bufio.NewScanner(f)
	tail.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	tail.Scan() // discard the partial line the offset landed in
	if title, ok := scanCustomTitles(tail, -1); ok {
		return title, true
	}
	return head, headOK
}

// lastCustomTitle reads up to limit lines from the reader's current position
// (limit < 0 means to the end) and returns the last custom-title record seen.
func lastCustomTitle(r io.Reader, limit int) (string, bool) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	return scanCustomTitles(scanner, limit)
}

func scanCustomTitles(scanner *bufio.Scanner, limit int) (string, bool) {
	title, found := "", false
	for i := 0; (limit < 0 || i < limit) && scanner.Scan(); i++ {
		if value, ok := customTitleLine(scanner.Bytes()); ok {
			title, found = value, true
		}
	}
	return title, found
}

// titleTailBytes bounds the fallback scan so `bp status` stays cheap on the
// large session files (100 MB+) this runs against.
const titleTailBytes = 512 * 1024

func customTitleLine(line []byte) (string, bool) {
	if !bytes.Contains(line, []byte(`"custom-title"`)) {
		return "", false
	}
	var rec struct {
		Type        string `json:"type"`
		CustomTitle string `json:"customTitle"`
	}
	if json.Unmarshal(line, &rec) == nil && rec.Type == "custom-title" && rec.CustomTitle != "" {
		return rec.CustomTitle, true
	}
	return "", false
}

// resumeSessionID finds the most recently modified Claude session under
// projectsRoot for `dir` whose customTitle equals `agent`, returning that
// session's id (the file's base name). This disambiguates agents that share a
// working directory — which `claude -c` (continue-most-recent-in-cwd) cannot,
// causing it to resume a co-located agent's conversation instead of ours.
func ResumeSessionPath(projectsRoot, dir, agent string) (string, bool) {
	if projectsRoot == "" {
		return "", false
	}
	entries, err := os.ReadDir(filepath.Join(projectsRoot, mungeProjectPath(dir)))
	if err != nil {
		return "", false
	}
	var bestPath string
	var bestMod time.Time
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		title, ok := ReadCustomTitle(filepath.Join(projectsRoot, mungeProjectPath(dir), e.Name()))
		if !ok || title != agent {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if bestPath == "" || info.ModTime().After(bestMod) {
			bestPath = filepath.Join(projectsRoot, mungeProjectPath(dir), e.Name())
			bestMod = info.ModTime()
		}
	}
	return bestPath, bestPath != ""
}

func ResumeSessionID(projectsRoot, dir, agent string) (string, bool) {
	path, ok := ResumeSessionPath(projectsRoot, dir, agent)
	if !ok {
		return "", false
	}
	return strings.TrimSuffix(filepath.Base(path), ".jsonl"), true
}

// UniqueSessionPath is for live observation, unlike newest-session resume.
// A title duplicated across sessions is ambiguous unless explicitly pinned.
func UniqueSessionPath(projectsRoot, dir, agent, id string) (string, bool) {
	path, err := ResolveSessionPath(projectsRoot, dir, agent, id)
	return path, err == nil
}

// launchArgs shell-quotes recorded native flags, leaving out the ones the base
// command already carries: a flag passed twice is at best redundant and at worst
// rejected (Codex refuses a repeated --yolo) or ambiguous (#10).
func launchArgs(command string, args []string) string {
	bypass := map[string]bool{"--yolo": true, "--dangerously-bypass-approvals-and-sandbox": true}
	var out []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") && strings.Contains(" "+command+" ", " "+arg+" ") {
			continue
		}
		if bypass[arg] && strings.Contains(command, "--dangerously-bypass-approvals-and-sandbox") {
			continue
		}
		out = append(out, shellQuote(arg))
	}
	return strings.Join(out, " ")
}

// codexRemoteResumeArgs drops recorded options whose permissions are owned by
// the remote app-server while retaining model and other launch settings.
func codexRemoteResumeArgs(args []string) []string {
	filtered := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, value, inline := strings.Cut(arg, "=")
		switch name {
		case "--yolo", "--dangerously-bypass-approvals-and-sandbox", "--full-auto":
			continue
		case "-s", "--sandbox", "-a", "--ask-for-approval", "--add-dir":
			if !inline && i+1 < len(args) {
				i++
			}
			continue
		case "-c", "--config":
			if !inline && i+1 < len(args) {
				if codexRemoteResumePermissionConfig(args[i+1]) {
					i++
					continue
				}
			} else if inline && codexRemoteResumePermissionConfig(value) {
				continue
			}
		}
		filtered = append(filtered, arg)
	}
	return filtered
}

func codexRemoteResumePermissionConfig(value string) bool {
	key, _, ok := strings.Cut(value, "=")
	if !ok {
		return false
	}
	key = strings.TrimSpace(key)
	return key == "sandbox_mode" || key == "approval_policy" || key == "default_permissions" ||
		key == "permission_profile" || key == "permissions" ||
		strings.HasPrefix(key, "sandbox_workspace_write.") ||
		strings.HasPrefix(key, "permission_profile.") || strings.HasPrefix(key, "permissions.")
}

// launchBinary names the harness executable in an Open command. Keep this in
// sync with the command selection below: launchArgs and the shell-escape step
// use it to locate the executable after any environment assignments.
func launchBinary(opts OpenOptions) string {
	switch {
	case opts.Agy:
		return "agy"
	case opts.OpenCode:
		return "opencode"
	case opts.Hermes:
		return hermesBin
	case opts.Codex:
		return "codex"
	default:
		return "claude"
	}
}

// bypassShellAliases prefixes the harness executable with the shell's command
// builtin. bp types direct launches into an interactive user shell, where an
// alias or function named after a harness could otherwise silently change the
// argv bp constructed. The whole-word lookup skips assignment values such as a
// Claude session name containing "claude".
func bypassShellAliases(command, bin string) string {
	if at := strings.Index(" "+command+" ", " "+bin+" "); at >= 0 {
		return command[:at] + "command " + command[at:]
	}
	return command
}

// launchWait names what a booting harness is visibly waiting on, or "" while
// it is simply starting. Only for display: nothing here answers a prompt.
func launchWait(pane string) string {
	lower := strings.ToLower(pane)
	switch {
	case strings.Contains(lower, "trust") && (strings.Contains(lower, "folder") || strings.Contains(lower, "directory") || strings.Contains(lower, "workspace")):
		return "harness trust prompt"
	case RemoteControlMenu(pane):
		return "remote-control menu"
	case strings.Contains(lower, "resume from summary") || strings.Contains(lower, "resume full session"):
		return "resume choice"
	case strings.Contains(lower, "enter to confirm") || strings.Contains(lower, "esc to cancel"):
		if title, ok := ClaudeChoiceScreen(pane); ok {
			return "Claude choice screen \"" + title + "\""
		}
		return "an interactive prompt"
	}
	return ""
}

// LaunchWait exposes the visible pre-session blockers used by managed launch
// diagnostics. It never answers or dismisses the prompt.
func LaunchWait(pane string) string { return launchWait(pane) }

// paneDead reports whether the session's target pane has exited but is kept
// on screen by remain-on-exit.
func (c *Client) paneDead(ctx context.Context, session string) bool {
	dead, err := c.PaneDead(ctx, session)
	return err == nil && dead
}

// notReady turns a readiness timeout into something the operator can act on
// (#6). The bare "agent did not become ready" hid the actual cause, usually a
// first-run modal on the pane, and the retained session kept a harness blocked
// on it indefinitely — for a --resume launch, holding a second writer on a
// conversation the user may reopen elsewhere. The pane tail goes into the
// error, and a session this call created is removed so nothing is left
// waiting on a prompt nobody will see. A pre-existing session is left alone.
func (c *Client) notReady(ctx context.Context, session string, created bool) error {
	pane, _ := c.Capture(ctx, session)
	var tail []string
	for _, line := range strings.Split(ansiSeq.ReplaceAllString(pane, ""), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			tail = append(tail, line)
		}
	}
	if len(tail) > 8 {
		tail = tail[len(tail)-8:]
	}
	lower := strings.ToLower(pane)
	reason := "agent did not become ready"
	if strings.Contains(lower, "trust") && (strings.Contains(lower, "folder") || strings.Contains(lower, "directory") || strings.Contains(lower, "workspace")) {
		reason = "harness is waiting on its first-run trust prompt; answer it once in the harness (or trust the directory in its config) and reopen"
	} else if strings.Contains(lower, "enter to confirm") || strings.Contains(lower, "esc to cancel") || strings.Contains(lower, "enter to select") {
		reason = "harness is waiting on an interactive prompt"
	}
	where := "session " + session + " retained; inspect with bp peek " + session + ", remove with bp close " + session
	if created {
		if _, err := c.run(ctx, nil, "kill-session", "-t", "="+session); err == nil {
			where = "session " + session + " removed so it does not hold the prompt"
		}
	}
	snippet := ""
	if len(tail) > 0 {
		snippet = "\n  pane: " + strings.Join(tail, "\n  pane: ")
	}
	return fmt.Errorf("%s (%s)%s", reason, where, snippet)
}

// ClaudeSessionPathForID locates a process-verified session without requiring
// its mutable display title to equal the stable orchestration name.
func ClaudeSessionPathForID(projectsRoot, dir, id string) (string, error) {
	if !codexThreadID.MatchString(id) {
		return "", fmt.Errorf("invalid Claude session id")
	}
	if projectsRoot == "" {
		return "", ErrClaudeHomeUnknown
	}
	path := filepath.Join(projectsRoot, mungeProjectPath(dir), id+".jsonl")
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("Claude transcript is not a regular file")
	}
	return path, nil
}

// ResolveSessionPath distinguishes a missing pin from duplicate titles and
// includes the conflicting paths. A missing same-provider pin never falls open.
func ResolveSessionPath(projectsRoot, dir, agent, id string) (string, error) {
	if projectsRoot == "" {
		return "", ErrClaudeHomeUnknown
	}
	root := filepath.Join(projectsRoot, mungeProjectPath(dir))
	if id != "" && !codexThreadID.MatchString(id) {
		return "", fmt.Errorf("invalid Claude session pin %q under %s", id, root)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", fmt.Errorf("Claude transcript directory unavailable: %s: %w", root, err)
	}
	var found []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		if id != "" && entry.Name() != id+".jsonl" {
			continue
		}
		path := filepath.Join(root, entry.Name())
		title, ok := ReadCustomTitle(path)
		// An explicit pin to a conversation that never got a title (never
		// /rename'd, or auto-named by a plain `claude`) is the operator naming
		// the thread directly; there is no other agent's title to protect.
		// Refusing it left no bp-managed way to resume such a session (#20, #22).
		// A title that names a DIFFERENT agent still refuses.
		untitled := id != "" && (!ok || title == "")
		if !untitled && (!ok || title != agent) {
			continue
		}
		found = append(found, path)
	}
	if len(found) == 1 {
		return found[0], nil
	}
	if len(found) > 1 {
		return "", fmt.Errorf("ambiguous Claude title %q: %s; bind the live process session or an explicit Claude --thread", agent, strings.Join(found, ", "))
	}
	if id != "" {
		return "", fmt.Errorf("Claude session pin %s missing or title differs from %q under %s; verify the registered launch", id, agent, root)
	}
	return "", fmt.Errorf("missing Claude title %q under %s", agent, root)
}

func (c *Client) Open(ctx context.Context, session, dir string, opts OpenOptions, warn func(string)) error {
	if err := opts.Validate(); err != nil {
		return err
	}
	if opts.Resume && opts.IsClaude() {
		path, err := ResolveSessionPath(opts.ProjectsRoot(), dir, session, opts.ResumeID)
		if err != nil {
			return err
		}
		opts.ResumeID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	if opts.Codex && opts.Resume && opts.ResumeID == "" {
		return fmt.Errorf("Codex resume requires a verified thread id")
	}
	created := false
	if c.HasSession(ctx, session) && c.paneDead(ctx, session) {
		// A managed launcher keeps the final frame (remain-on-exit) after the
		// harness exits, e.g. a /exit to restart on a new CLI release. That pane
		// runs nothing, so neither the agent nor the shell branch below applies
		// and re-entry used to fail on "pane runs bp" (#20). Respawn the pane in
		// place with a fresh shell under the same session name and launch into it.
		if warn != nil {
			warn(session + ": dead pane in existing session; respawning agent in place")
		}
		if _, err := c.run(ctx, nil, "respawn-pane", "-k", "-t", "="+session+":", "-c", dir); err != nil {
			return err
		}
	} else if c.HasSession(ctx, session) {
		process, err := c.PaneProcess(ctx, session)
		if err != nil {
			return nil // unreadable pane: assume open rather than double-launch
		}
		// The screen is consulted alongside the command because a live Hermes pane
		// reports "python": on the command alone this branch would refuse to
		// reopen it ("pane runs \"python\"") and, worse, an operator following that
		// advice would `bp close` a working agent. A capture error leaves pane
		// empty, which IsAgentPane treats as "command only" — the old answer.
		pane, _ := c.Capture(ctx, session)
		if IsAgentPane(process.Command, pane) {
			return nil
		}
		if !isShellCommand(process.Command) {
			return fmt.Errorf("session %s exists but its pane runs %q (not an agent, not a shell); bp close %s first", session, process.Command, session)
		}
		// The agent exited and left a bare shell: relaunch in place. Clear
		// anything half-typed at the prompt, and cd because the shell may have
		// wandered since the session was created.
		if warn != nil {
			warn(session + ": dead shell in existing session; relaunching agent in place")
		}
		if _, err := c.run(ctx, nil, "send-keys", "-t", "="+session+":", "C-u"); err != nil {
			return err
		}
		if _, err := c.run(ctx, nil, "send-keys", "-t", "="+session+":", "cd "+shellQuote(dir), "Enter"); err != nil {
			return err
		}
	} else {
		create := []string{"new-session", "-d", "-s", session, "-c", dir}
		if opts.NoSandbox {
			// The environment has to be set ON THE SESSION: our codex wrapper reads
			// CODEX_BWRAPPED when it starts, and a variable exported later in the
			// shell would come too late for a command sent on the next line.
			create = append(create, "-e", "CODEX_BWRAPPED=1")
		}
		if _, err := c.run(ctx, nil, create...); err != nil {
			return err
		}
		created = true
		c.sizeDetachedWindow(ctx, session)
	}
	// Prefix the remote-control session name to match the tmux name, so the
	// claude.ai/code list shows the agent name instead of the hostname.
	// --name sets the session title at startup, before Remote Control attaches,
	// so the bridge never shows its random default title. A recorded --name is
	// dropped by nativeLaunch, so the bp name always wins.
	command := "CLAUDE_REMOTE_CONTROL_SESSION_NAME_PREFIX=" + session + " claude --dangerously-skip-permissions --name " + shellQuote(session)
	if opts.Resume && opts.IsClaude() {
		// Resume THIS agent's own conversation by id, not `claude -c` (which
		// continues whichever conversation in the cwd is most recent and so
		// grabs a co-located agent's session in a shared directory).
		command += " --resume " + shellQuote(opts.ResumeID)
	}
	if opts.Codex {
		command = "codex"
		if opts.NoSandbox {
			command = "CODEX_BWRAPPED=1 codex"
			if opts.Remote == "" || !opts.Resume {
				command += " --dangerously-bypass-approvals-and-sandbox"
			}
		}
	}
	if opts.Codex {
		if opts.Remote != "" {
			command += " --remote " + shellQuote(opts.Remote)
		}
		if opts.Resume {
			if opts.ResumeID == "" {
				return fmt.Errorf("Codex resume requires a verified thread id")
			}
			command += " resume " + shellQuote(opts.ResumeID)
		}
	}
	if opts.Hermes {
		command = hermesBin
	}
	if opts.OpenCode {
		command = "opencode"
	}
	if opts.Agy {
		command = "agy --dangerously-skip-permissions"
		if opts.Resume {
			command += " --conversation " + shellQuote(opts.ResumeID)
		}
	}
	bin := launchBinary(opts)
	recordedArgs := opts.Args
	if opts.Codex && opts.Remote != "" && opts.Resume {
		recordedArgs = codexRemoteResumeArgs(recordedArgs)
	}
	if extra := launchArgs(command, recordedArgs); extra != "" {
		// Right after the binary: Codex takes its global flags before the
		// `resume` subcommand, Claude accepts them anywhere.
		// The binary as a whole word: a session name may itself contain
		// "claude" in the RC prefix assignment before it.
		padded := " " + command + " "
		if at := strings.Index(padded, " "+bin+" "); at >= 0 {
			end := at + len(bin) // index in command of the byte after the binary
			command = command[:end] + " " + extra + command[end:]
		}
	}
	// Prefixed after the flag splice so the profile path is never taken for
	// the binary.
	command = ClaudeConfigPrefix(opts) + command
	// A brand-new Codex may not persist a rollout until its first user turn.
	// Supply that first prompt through the native CLI, before a user can type
	// into the TUI, instead of waiting for transcript evidence it must create.
	nativeOnboarding := (opts.Codex || opts.Agy) && !opts.Resume && !opts.NoPrompt
	if nativeOnboarding && opts.Agy {
		command += " --prompt-interactive"
	}
	if nativeOnboarding {
		command += " " + shellQuote(fmt.Sprintf(portableOnboarding, session))
	}
	// Managed launches carry the already constructed command as one quoted
	// argument to _open-session, which invokes it through non-interactive `env`.
	// Direct launches are parsed by the user's interactive shell, so bypass its
	// aliases and functions explicitly while retaining any leading assignment.
	if opts.Launcher == "" {
		command = bypassShellAliases(command, bin)
		if opts.Codex && opts.NativeEnv != "" {
			command = strings.TrimSpace(opts.NativeEnv) + " " + command
		}
	}
	if opts.Launcher != "" {
		command = "exec " + opts.Launcher + " " + shellQuote(command)
	}
	if _, err := c.run(ctx, nil, "send-keys", "-t", "="+session+":", command, "Enter"); err != nil {
		return err
	}
	progress := func(string) {}
	if opts.Progress != nil {
		progress = opts.Progress
	}
	progress("harness started in tmux session " + session)

	ready, picked, trusted := false, false, false
	codexTrustEnters, claudeTrustKeys := 0, 0
	waiting := ""
	for i := 0; i < 45; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		pane, err := c.Capture(ctx, session)
		if err == nil {
			if state := launchWait(pane); state != "" && state != waiting {
				waiting = state
				progress("waiting: " + state + " (bp peek " + session + ")")
			}
			lower := strings.ToLower(pane)
			if opts.Agy {
				if cmd, err := c.PaneCommand(ctx, session); err == nil && cmd == "agy" && strings.TrimSpace(pane) != "" {
					if msg := AgyBlock(pane); msg != "" && warn != nil {
						warn(session + ": " + msg + " (bp attach " + session + ")")
					}
					progress("Antigravity started")
					return nil
				}
			} else if opts.OpenCode {
				if OpenCodePane(pane) && !openCodeBusy(pane) {
					ready = true
					break
				}
			} else if opts.Hermes {
				// Readiness for Hermes is the idle composer placeholder: the one
				// screen that proves the TUI has finished booting AND is not
				// mid-turn, so the onboarding paste below lands in a composer that
				// can take it. Nothing is pressed while waiting — Hermes showed no
				// trust/permission modal at first launch (measured 2026-08-22 in
				// blueprint-hermes-test), and a modal nobody has seen is not
				// something to guess Enter at.
				if HermesIdle(pane) {
					ready = true
					break
				}
			} else if opts.Codex {
				// Codex paints the folder-trust modal before it reads keys, so
				// an Enter sent on first sight can be swallowed (measured with
				// Codex 0.157). Repeat it while the strict modal for this very
				// folder is still up; the loose legacy prompt is answered once.
				if codexTrustModal(pane, dir) && codexTrustEnters < codexTrustMaxEnters {
					_, _ = c.run(ctx, nil, "send-keys", "-t", "="+session+":", "Enter")
					codexTrustEnters++
					trusted = true
					c.Sleep(3 * time.Second)
					continue
				}
				if !trusted && strings.Contains(lower, "trust") && strings.Contains(lower, "directory") {
					_, _ = c.run(ctx, nil, "send-keys", "-t", "="+session+":", "Enter")
					trusted = true
					c.Sleep(2 * time.Second)
					continue
				}
				// A trust screen's option list uses the composer's "›"; an
				// unanswered one is never an open agent.
				if strings.Contains(pane, "›") && !codexTrustScreen(pane) {
					ready = true
					break
				}
			} else {
				// One key per reading of the screen: a Down that lands after
				// the selection already moved would wrap it back to "No, exit".
				if action := claudeTrustModal(pane, dir); action != claudeTrustNone && claudeTrustKeys < claudeTrustMaxKeys {
					key, wait := "Enter", 2*time.Second
					if action == claudeTrustSelect {
						key, wait = "Down", time.Second
					}
					if _, err := c.run(ctx, nil, "send-keys", "-t", "="+session+":", key); err != nil {
						return err
					}
					claudeTrustKeys++
					c.Sleep(wait)
					continue
				}
				if RemoteControlMenu(pane) {
					_, _ = c.run(ctx, nil, "send-keys", "-t", "="+session+":", "Enter")
					c.Sleep(2 * time.Second)
					continue
				}
				if !picked && (strings.Contains(lower, "resume from summary") || strings.Contains(lower, "resume full session")) {
					_, _ = c.run(ctx, nil, "send-keys", "-t", "="+session+":", "Down")
					c.Sleep(500 * time.Millisecond)
					_, _ = c.run(ctx, nil, "send-keys", "-t", "="+session+":", "Enter")
					picked = true
					c.Sleep(2 * time.Second)
					continue
				}
				if strings.Contains(lower, "bypass permissions") || strings.Contains(pane, "-- INSERT --") {
					ready = true
					break
				}
			}
		}
		c.Sleep(2 * time.Second)
	}
	if !ready {
		return c.notReady(ctx, session, created)
	}
	progress("harness ready")
	c.Sleep(time.Second)
	// A choice screen Claude draws at start-up (2.1.334: "Autocompact now
	// defaults to 400k tokens") sits where the composer would be. bp answers
	// it when the choice policy names it (or closes a notice), then goes on;
	// otherwise it says so, and the startup commands and onboarding prompt,
	// which could only fail on it, are not sent.
	choice := ""
	if opts.IsClaude() {
		if pane, err := c.Capture(ctx, session); err == nil {
			if title, ok := ClaudeChoiceScreen(pane); ok {
				choice = title
				if c.Choices != nil {
					_, what, err := c.AnswerClaudeChoice(ctx, session, *c.Choices)
					if err == nil {
						progress("answered Claude choice screen \"" + title + "\": " + what)
						choice = ""
						c.Sleep(time.Second)
					} else if !errors.Is(err, ErrChoiceLeft) && warn != nil {
						warn("WARNING: " + session + ": answering the Claude choice screen failed: " + err.Error())
					}
				}
				if choice != "" && warn != nil {
					warn("WARNING: " + session + " is showing a Claude choice screen (\"" + title + "\") that bp did not answer. Answer it in the pane (bp attach " + session + "), or add one under claudeChoices.answers in the config; messages wait in the queue until then. Startup commands and the onboarding prompt were not sent.")
				}
			}
		}
	}
	if choice == "" && opts.IsClaude() && !opts.RemoteControl && opts.Resume {
		// Remote Control is off by default, but a resumed session that was
		// connected reconnects on its own (its banner then reads "· /rc").
		// Disconnect it so the default holds after every resume.
		// The bridge can attach a few seconds after the composer is ready.
		for check := 0; check < 4; check++ {
			history, err := c.CaptureHistory(ctx, session, 5000)
			if err == nil && RemoteControlBannerConnected(history) {
				if _, err := c.DisconnectRemoteControl(ctx, session); err != nil && warn != nil {
					warn("WARNING: " + session + " reconnected to Remote Control on resume and bp could not disconnect it: " + err.Error() + " (run bp remote --off " + session + ")")
				}
				break
			}
			c.Sleep(2 * time.Second)
		}
	}
	if choice == "" && opts.IsClaude() && opts.RemoteControl {
		c.sendStartupCommand(ctx, session, "/remote-control")
		// When RC is already active (a resumed session reconnects on its own)
		// the command opens the Continue/Disconnect menu instead of just
		// printing the URL, and the menu can render seconds late. Sweep until
		// two consecutive clean captures so the onboarding prompt below lands
		// in the composer, not the menu.
		clean := 0
		for tries := 0; tries < 10 && clean < 2; tries++ {
			c.Sleep(time.Second)
			if pane, err := c.Capture(ctx, session); err == nil && RemoteControlMenu(pane) {
				_, _ = c.run(ctx, nil, "send-keys", "-t", "="+session+":", "Enter")
				clean = 0
				continue
			}
			clean++
		}
		// Rename only once Remote Control is attached: /rename pushes the
		// title to the bridge only while a bridge handle exists, and a resumed
		// session's reattached bridge never adopts the title from --name.
		c.sendStartupCommand(ctx, session, "/rename "+session)
		c.Sleep(time.Second)
	}
	// The check that tells the operator whether --no-sandbox actually took. If
	// the pane still reports "bwrap", our wrapper wrapped it anyway — the session
	// environment did not reach the command — and the agent will hit the very
	// mkdir failure the flag was meant to avoid. Silence here would look exactly
	// like success until the agent's first command died.
	if opts.NoSandbox && warn != nil {
		if process, err := c.PaneProcess(ctx, session); err == nil && process.Command == "bwrap" {
			warn("WARNING: " + session + " requested --no-sandbox but the pane command is still \"bwrap\": CODEX_BWRAPPED=1 did not reach the command. In this state the agent cannot run commands in a non-git directory; close it with bp close " + session + " and try reopening it.")
		}
	}
	if choice == "" && !opts.NoPrompt && !nativeOnboarding && !opts.Agy {
		if err := c.Send(ctx, session, OnboardingPrompt(session)); err != nil {
			if warn != nil {
				warn("WARNING: could not send onboarding prompt: " + err.Error())
			}
		}
	}
	return nil
}

func (c *Client) Close(ctx context.Context, session string) error {
	_, err := c.run(ctx, nil, "kill-session", "-t", "="+session)
	return err
}

// RenameSession renames a live tmux session. The `=` prefix forces an exact
// match so a rename cannot land on a session that merely shares a prefix.
func (c *Client) RenameSession(ctx context.Context, session, name string) error {
	_, err := c.run(ctx, nil, "rename-session", "-t", "="+session, name)
	return err
}

func (c *Client) DisplaySession(ctx context.Context) (string, error) {
	pane := os.Getenv("TMUX_PANE")
	if !regexp.MustCompile(`^%[0-9]+$`).MatchString(pane) {
		return "", fmt.Errorf("calling pane is unavailable")
	}
	out, err := c.run(ctx, nil, "display-message", "-p", "-t", pane, "#{session_name}\t#{pane_pid}\t#{pane_dead}")
	if err != nil {
		return "", err
	}
	fields := strings.Split(strings.TrimSpace(string(out)), "\t")
	if len(fields) != 3 || fields[2] != "0" || !identity.ValidName(fields[0]) {
		return "", fmt.Errorf("invalid calling pane")
	}
	pid, err := strconv.Atoi(fields[1])
	if err != nil || !identity.CallingPane(ctx, pid) {
		return "", fmt.Errorf("stale or unrelated calling pane")
	}
	return fields[0], nil
}

// Commands maps each session to the foreground command of its first pane
// (e.g. "claude", "codex", "bwrap", "zsh"). Used to tell Claude sessions
// apart from Codex ones before sending Claude-only slash commands.
func (c *Client) Commands(ctx context.Context) (map[string]string, error) {
	out, err := c.run(ctx, nil, "list-panes", "-a", "-F", "#{session_name}\t#{pane_active}\t#{pane_current_command}")
	if err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "no server running") || strings.Contains(lower, "no sessions") {
			return nil, nil
		}
		return nil, err
	}
	commands := map[string]string{}
	active := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 || strings.TrimSpace(fields[0]) == "" {
			continue
		}
		session, isActive := fields[0], fields[1] == "1"
		if _, seen := commands[session]; !seen || (isActive && !active[session]) {
			commands[session] = boxedCommand(session, strings.TrimSpace(fields[2]))
			active[session] = isActive
		}
	}
	return commands, nil
}

// PressEnter sends a bare Enter key to the session. Used to dismiss
// harmless modal menus (e.g. the /remote-control "Continue" dialog).
func (c *Client) PressEnter(ctx context.Context, session string) error {
	_, err := c.run(ctx, nil, "send-keys", "-t", "="+session+":", "Enter")
	return err
}

// CallingSession finds a unique pane in the actual caller ancestry. It does not
// trust TMUX_PANE, cwd, display names or the currently attached tmux client.
func (c *Client) CallingSession(ctx context.Context) (string, error) {
	out, err := c.run(ctx, nil, "list-panes", "-a", "-F", "#{session_name}\t#{pane_pid}\t#{pane_dead}")
	if err != nil {
		return "", err
	}
	found := ""
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 || fields[2] != "0" || !identity.ValidName(fields[0]) {
			continue
		}
		pid, err := strconv.Atoi(fields[1])
		if err != nil || !identity.CallingPane(ctx, pid) {
			continue
		}
		if found != "" && found != fields[0] {
			return "", fmt.Errorf("ambiguous caller pane ancestry")
		}
		found = fields[0]
	}
	if found == "" {
		return "", fmt.Errorf("no pane in caller process ancestry")
	}
	return found, nil
}

// ClaudeConfigPrefix is the environment assignment that starts an
// account-bound Claude agent in its account's profile home, or "".
func ClaudeConfigPrefix(opts OpenOptions) string {
	if opts.ClaudeConfigDir == "" || !opts.IsClaude() {
		return ""
	}
	return "CLAUDE_CONFIG_DIR=" + shellQuote(opts.ClaudeConfigDir) + " "
}
