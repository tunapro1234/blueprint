package tmux

import (
	"blueprint/internal/harness"
	"blueprint/internal/messagetext"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
)

// This file holds the BOX view of a composer: the whole multi-line content of a
// TUI's input box, as opposed to composerContent()'s single rendered row.
//
// Why both exist. composerContent/Typing answer one narrow question — "is there
// text on the final prompt row" — and every gate in this package has been tuned
// against that answer for months (ghost text, NBSP padding, Codex prompts, panes
// with no box at all). Widening them in place would change the meaning of every
// existing decision. The box is therefore added as a RICHER, strictly optional
// view: it is used where a decision needs the FULL text (is this hanging paste
// exactly the message we queued, or a truncated version of it?), and every
// caller must fall back to the single-row behavior when the box cannot be read.
// Nothing is ever assumed about a pane whose structure we do not recognise.

// composerStatusMarkers are the signatures of the status/footer line a Claude
// Code pane draws directly BELOW its composer box: the vim mode indicator and
// the permission-mode footer. They anchor the box from below, the same way
// AuthExpired anchors the footer region.
//
// Matched with dim segments PRESERVED (only ANSI colour is stripped): the footer
// is usually dim-rendered and StripDim would delete the very line we look for.
var composerStatusMarkers = harness.ClaudeScreen.ComposerFooter

// composerBorderRunes are the two horizontal rules Claude Code draws its composer
// box with.
var composerBorderRunes = harness.ClaudeScreen.ComposerBorder

// composerBorderMin is how many border characters a row must carry before this
// package will call it a composer border.
//
// Measured against all 29 live panes on this machine (read-only captures,
// 2026-08-11): every real border carries at least 46 border characters — the
// narrowest was a 63-column pane whose LABELLED top row had 46. The pure bottom
// borders ran 63-158. Six is therefore an order of magnitude below anything real,
// while still refusing prose: a line has to both begin and end with a rule AND
// carry six of them, which ordinary text and transcript prose do not.
const composerBorderMin = 6

// isComposerBoxBorder is the composer box's OWN border test, and the reason it
// exists is a bug that would have shipped as dead code.
//
// The shared isComposerBorder accepts only a pure run of ─/━. Live panes do not
// draw that on top: the TOP border carries the agent's name inside it —
//
//	────────────────────────────── probot-main ──
//
// — so on 26 of 29 live panes the top border was invisible to a pure-run test,
// composerBox found only ONE border above the footer and returned ok=false on
// EVERY pane, including the three that had text hanging in the composer. The
// entire match/damaged/foreign decision was unreachable.
//
// This test accepts a row that BEGINS and ENDS with a rule and carries at least
// composerBorderMin of them, with anything in between (the agent name, a counter,
// any future decoration). isComposerBorder itself is deliberately left alone:
// composerTrail, statusFooter and AuthExpired all depend on its exact meaning,
// and all three look for the PURE bottom border, which still matches.
//
// Only ANSI colour is stripped, never dim segments: a border may be dim-rendered
// (it is drawn in 38;5;244 on these panes, but that is a build detail), and
// StripDim would delete the very row being tested.
func isComposerBoxBorder(line string) bool {
	core := stripSpace(ansiSeq.ReplaceAllString(line, ""))
	runes := []rune(core)
	if len(runes) == 0 {
		return false
	}
	if !strings.ContainsRune(composerBorderRunes, runes[0]) || !strings.ContainsRune(composerBorderRunes, runes[len(runes)-1]) {
		return false
	}
	n := 0
	for _, r := range runes {
		if strings.ContainsRune(composerBorderRunes, r) {
			n++
		}
	}
	return n >= composerBorderMin
}

// composerDialogMarkers are the footer hints a MODAL picker draws instead of the
// composer's own status line (the /remote-control menu, a file picker, a
// permission prompt). While one is up the composer is not addressable at all:
// text goes into the menu, not the prompt. Measured live on compec-site
// (2026-08-11), where a picker was open: the "-- INSERT --" footer was gone and
// the bottom line read "Enter to select · Tab/Arrow keys to navigate · Esc to
// cancel". Such a pane must read as "no box", so every caller falls back to
// treating it as in use and nothing is ever typed into it.
var composerDialogMarkers = harness.ClaudeScreen.DialogFooter

// composerBoxMaxRows bounds the upward search for the box's top border. A real
// composer never grows anywhere near this tall; the bound exists so a stray
// ─── run somewhere in the transcript cannot be mistaken for a top border and
// turn transcript rows into "composer content".
const composerBoxMaxRows = 60

// composerBoxScrollRows is the interior height above which a box is assumed to be
// SCROLLING — showing a window into its content rather than all of it.
//
// The number is deliberately high, and the reason is measured: two live panes
// (compec-outreach, probot-fon, 2026-08-11) were holding 14-row composer boxes
// with the transcript still visible above them, so 14 rows is plainly not
// evidence of a scroll. An earlier guess of 8 would have thrown the box away on
// exactly the multi-line pastes this change exists for.
//
// Erring high here is the DANGEROUS direction (a scrolled box read as damaged
// gets cleared, re-pasted, and queued forever), so it is paired with the
// structural signal in composerBoxScrolled, which does not depend on a number at
// all.
const composerBoxScrollRows = 30

// composerBoxScrolled reports whether the box may be showing only part of its
// content, in which case a SHORT read is not evidence of damage.
//
// The signals are:
//   - the box starts within the first two capture rows (top <= 1): it has
//     consumed the screen, so there is no room left for it to grow;
//   - an implausible interior height (composerBoxScrollRows);
//   - a Codex composer fills the pane from an otherwise blank top through its
//     footer. This third signal is limited to Codex, where the short-pane
//     tail-only rendering was observed; the other TUI readers need their own
//     captured evidence before their behavior changes.
func composerBoxScrolled(pane, box string, top int) bool {
	return top <= 1 || composerBoxRows(box) >= composerBoxScrollRows || codexComposerViewportFillsPane(pane, top) || claudeBoxMarked(pane, top, box) || agyBoxScrolled(pane, box)
}

// claudeScrollMark is the marker Claude Code draws on a composer border when
// rows of the composer are out of view: "↑ 7 more" for rows hidden above,
// "↓ 3 more" for rows hidden below.
//
// Measured 2026-11-30 on Claude Code 2.1.332 in a 79x18 pane: a 712-character
// paste showed its last 4 of 11 rows under a top border reading
// "─── ↑ 7 more ───…", and the first visible row was a plain continuation row
// WITHOUT the ❯ marker. Earlier versions put ❯ on the first visible row, and
// the box reader required it, so the box went unread; the submit check then
// took a ❯ line from the transcript above for the composer, called our own
// paste "other text: paste never entered", queued the message as undelivered
// and left it in the box, where every later pass refused the pane as foreign.
var claudeScrollMark = regexp.MustCompile(`([↑↓])\s*[0-9]+\s+more\b`)

// claudeBorderMarks reports the scroll markers on one border row.
func claudeBorderMarks(line string) (above, below bool) {
	for _, m := range claudeScrollMark.FindAllStringSubmatch(ansiSeq.ReplaceAllString(line, ""), -1) {
		if m[1] == "↑" {
			above = true
		} else {
			below = true
		}
	}
	return above, below
}

// claudeBoxMarks reports the scroll markers of the box whose top border is
// row top and which holds box (so its bottom border is the row after it).
func claudeBoxMarks(pane string, top int, box string) (above, below bool) {
	lines := strings.Split(pane, "\n")
	for _, row := range []int{top, top + composerBoxRows(box) + 1} {
		if row < 0 || row >= len(lines) {
			continue
		}
		a, b := claudeBorderMarks(lines[row])
		above, below = above || a, below || b
	}
	return above, below
}

// claudeBoxMarked reports whether Claude marks the box as scrolled, either way.
func claudeBoxMarked(pane string, top int, box string) bool {
	above, below := claudeBoxMarks(pane, top, box)
	return above || below
}

// isComposerStatus reports whether the line is the status/footer row a Claude
// Code pane draws under its composer box.
func isComposerStatus(line string) bool {
	clean := ansiSeq.ReplaceAllString(line, "")
	for _, marker := range composerStatusMarkers {
		if strings.Contains(clean, marker) {
			return true
		}
	}
	return false
}

// composerBox returns the FULL rendered content of the composer box: every row
// strictly between the box's two border rows, with the prompt marker stripped
// from the first row and dim/ANSI removed, interior blank rows preserved, joined
// by newlines.
//
// The live structure it is written against (verified on a real pane, 2026-08-11):
//
//	───────────────────────────      <- top border
//	❯ first row, carries the marker
//	  continuation row, no marker
//	                                 <- blank rows occur INSIDE the box
//	  another row
//	───────────────────────────      <- bottom border
//	  -- INSERT -- ⏵⏵ bypass permissions on (shift+tab to cycle)
//	  ⧉  session-name
//
// The top border normally carries the agent's name inside it (see
// isComposerBoxBorder) and the bottom one is a pure rule.
//
// ok is false whenever that structure is not found, and the caller must then
// fall back to the single-row composerContent behavior — never to an assumption:
//
//   - no status/footer line (a Codex pane, whose footer reads "gpt-5.6-sol low ·
//     /tmp", or an unfamiliar build);
//   - a modal picker is open (composerDialogMarkers): the composer is not
//     addressable and nothing may be typed into that pane at all;
//   - only ONE border above the status line;
//   - no prompt marker on the first interior row, or a marker on a later one —
//     continuation rows never carry one, so that is not a composer box;
//   - a top border further than composerBoxMaxRows above the bottom one.
func composerBox(pane string) (string, bool) {
	box, _, ok := composerBoxAt(pane)
	return box, ok
}

// composerBoxAt is composerBox plus the row index of the box's TOP border, which
// is what tells a complete view apart from a scrolling one (composerBoxScrolled).
//
// Two readers, tried in order. The Claude one (claudeComposerBoxAt) is unchanged
// and still decides for every pane it recognises. Only when it finds nothing does
// the Hermes reader get a look, and that one refuses outright unless the screen
// is provably Hermes — so no existing verdict about a Claude or Codex pane can
// change shape here. Hermes needs its own reader because it anchors its box the
// other way round (status row ABOVE, no "-- INSERT --" footer at all); see
// hermesComposerBox.
func composerBoxAt(pane string) (string, int, bool) {
	if agyPhase(pane) != "" {
		return agyComposerBox(pane)
	}
	if box, top, ok := claudeComposerBoxAt(pane); ok {
		return box, top, true
	}
	// Codex before Hermes, and both only on their own proven screens: each
	// reader refuses outright unless the capture shows its TUI, so adding one
	// cannot change any verdict about the other two.
	if box, top, ok := codexComposerBox(pane); ok {
		return box, top, true
	}
	if box, top, ok := openCodeComposerBox(pane); ok {
		return box, top, true
	}
	return hermesComposerBox(pane)
}

func claudeComposerBoxAt(pane string) (string, int, bool) {
	lines := strings.Split(pane, "\n")
	status := -1
	for i, line := range lines {
		if isComposerStatus(line) {
			status = i // the LAST match: the live footer, never a transcript quote
		}
	}
	footerless := status < 0
	if footerless {
		// A short pane drops the footer first: on a 13-row pane Claude stops
		// drawing it once the box holds two rows, and the bottom border becomes
		// the pane's last row (measured on Claude Code 2.1.333, 2026-12-01).
		// Without this the box went unread, the composer was taken for empty,
		// Enter was never pressed on a paste, and the next message was pasted
		// onto it (omega-model, three messages glued in one box).
		last := lastTextRow(lines)
		if last < 0 || !isComposerBoxBorder(lines[last]) || otherHarnessPane(pane) {
			return "", -1, false
		}
		status = last + 1
	}
	// A modal picker anywhere in the footer region means the composer is not the
	// thing on screen: no box, and nothing may be typed into this pane.
	for _, line := range lines[status:] {
		clean := ansiSeq.ReplaceAllString(line, "")
		for _, marker := range composerDialogMarkers {
			if strings.Contains(clean, marker) {
				return "", -1, false
			}
		}
	}
	// Claude may insert usage-limit notices between the composer border and its
	// normal status row. Keep accepting only that known footer shape; arbitrary
	// output between the box and status remains an unreadable composer.
	bottom := -1
	warningRows := false
	usageNotice := false
	for i := status - 1; i >= 0; i-- {
		clean := stripSpace(StripDim(lines[i]))
		if clean == "" {
			continue
		}
		if isComposerBoxBorder(lines[i]) {
			bottom = i
			break
		}
		if isClaudeWarningNoticeLine(lines[i]) {
			warningRows = true
			if isClaudeUsageLimitNoticeLine(lines[i]) {
				usageNotice = true
			}
			continue
		}
		return "", -1, false
	}
	if bottom < 0 || warningRows && !usageNotice {
		return "", -1, false
	}
	top := -1
	for j := bottom - 1; j >= 0 && bottom-j <= composerBoxMaxRows; j-- {
		if isComposerBoxBorder(lines[j]) {
			top = j
			break
		}
	}
	if top < 0 {
		return "", -1, false
	}
	rows := lines[top+1 : bottom]
	// Claude drops the footer only for a box of two rows or more; a footerless
	// single row is no shape it draws, so it stays unread.
	if footerless && len(rows) < 2 {
		return "", -1, false
	}
	// A view scrolled down past the first row starts with a continuation row,
	// not ❯; Claude then says so on the border (see claudeScrollMark).
	markAbove, _ := claudeBorderMarks(lines[top])
	if len(rows) == 0 || !promptLine.MatchString(rows[0]) && !markAbove {
		return "", -1, false
	}
	out := make([]string, 0, len(rows))
	for k, row := range rows {
		clean := StripDim(row)
		if k == 0 {
			clean = promptLine.ReplaceAllString(clean, "")
		} else if promptLine.MatchString(row) {
			// A second prompt marker means these rows are not one box.
			return "", -1, false
		}
		out = append(out, strings.TrimRight(clean, " \t\u00a0"))
	}
	return strings.Join(out, "\n"), top, true
}

// lastTextRow is the index of the pane's last row with visible text, or -1.
func lastTextRow(lines []string) int {
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(ansiSeq.ReplaceAllString(lines[i], "")) != "" {
			return i
		}
	}
	return -1
}

// claudeComposerCut reports a Claude composer box that runs off the bottom of
// a very short pane: no footer, no bottom border, only the top border (plain
// with the prompt row under it, or marked "↑ N more") and the rows below it.
// On a 10-row pane Claude draws this as soon as the box holds two rows
// (measured 2026-12-01). Its content cannot be read, so it is never empty:
// nothing may be pasted onto it and no Enter may be pressed on it.
func claudeComposerCut(pane string) bool {
	if otherHarnessPane(pane) {
		return false
	}
	lines := strings.Split(pane, "\n")
	for _, line := range lines {
		if isComposerStatus(line) {
			return false
		}
	}
	last := lastTextRow(lines)
	if last < 0 || isComposerBoxBorder(lines[last]) {
		return false
	}
	for j := last - 1; j >= 0 && last-j <= composerBoxMaxRows; j-- {
		if !isComposerBoxBorder(lines[j]) {
			continue
		}
		// Claude cuts the box only once it holds two rows; a border over a
		// single row is not this shape.
		above, _ := claudeBorderMarks(lines[j])
		return last-j >= 2 && (above || promptLine.MatchString(lines[j+1]))
	}
	return false
}

// otherHarnessPane reports a pane the screen proves is not Claude Code: the
// footerless readings above are Claude's, and Hermes draws a footerless box
// of its own.
func otherHarnessPane(pane string) bool {
	return HermesPane(pane) || CodexPane(pane) || OpenCodePane(pane) || agyPhase(pane) != ""
}

func isClaudeUsageLimitNoticeLine(line string) bool {
	clean := strings.TrimSpace(ansiSeq.ReplaceAllString(line, ""))
	return usageLimitNotice.MatchString(clean)
}

func isClaudeWarningNoticeLine(line string) bool {
	clean := strings.TrimSpace(ansiSeq.ReplaceAllString(line, ""))
	return strings.HasPrefix(clean, "⚠")
}

// claudeComposerTailMatches recognizes the visible tail of our message in a
// Claude composer viewport. Claude keeps the cursor at the end after a paste,
// so a clipped box can show a contiguous suffix while hiding the opening rows.
//
// A tail is also what a paste that lost its head looks like (see DamagedPaste),
// so the match needs positive evidence of clipping at the measured pane width:
// the message must wrap to more rows than the box shows, and the hidden part
// must be at least half a row, or consist of whole logical lines whose
// remainder renders as exactly the rows the box shows (see
// claudeTailStartsAtLine). A few eaten leading characters, or a middle-only
// fragment, never authorizes submission. Without a width there is no match.
func claudeComposerTailMatches(pane, want string, paneWidth int) bool {
	if paneWidth <= 0 {
		return false
	}
	box, _, ok := claudeComposerBoxAt(pane)
	if !ok {
		return false
	}
	got, stripped := stripSpace(box), stripSpace(want)
	if len([]rune(got)) < pasteRelatedMin || strings.HasPrefix(stripped, got) || !strings.HasSuffix(stripped, got) {
		return false
	}
	expectedRows, err := wrappedMessageRows(want, paneWidth)
	if err != nil || expectedRows <= composerBoxRows(box) {
		return false
	}
	hidden := len([]rune(stripped)) - len([]rune(got))
	if hidden*2 >= composerContentWidth(paneWidth) {
		return true
	}
	return claudeTailStartsAtLine(want, got, composerBoxRows(box), paneWidth)
}

// claudeTailStartsAtLine reports whether the visible box is exactly the
// logical lines of want after one of its newlines, rendered in exactly the rows
// the box shows. Claude starts every logical line on a new row, so a viewport
// that hides only a SHORT first line (or several) hides less than half a row of
// text and would fail the half-row rule above. Measured 2026-11-26 on Claude
// Code 2.1.321 in a 79x18 pane: a 4-row viewport hid a 33-character first line,
// the intact paste was judged mangled, cleared and re-pasted, and the message
// was queued as "paste entered the composer incorrectly". A torn paste that lost a few characters does not start at a
// line, a fragment that is not the message's end was refused by the caller,
// and the row count must agree with the box, so neither is accepted here.
func claudeTailStartsAtLine(want, got string, boxRows, paneWidth int) bool {
	for i := strings.IndexByte(want, '\n'); i >= 0; {
		rest := want[i+1:]
		if stripSpace(rest) == got {
			// Blank lines strip to nothing, so several newlines can leave the
			// same text; only the one rendering to the box's height counts.
			if rows, err := wrappedMessageRows(rest, paneWidth); err == nil && rows == boxRows {
				return true
			}
		}
		next := strings.IndexByte(rest, '\n')
		if next < 0 {
			break
		}
		i += 1 + next
	}
	return false
}

// composerBoxText returns the whitespace-stripped full box content. Whitespace
// is removed rather than collapsed, exactly as everywhere else in this package,
// so a legitimate WRAP (the same text rendered across several rows, with the
// continuation indent) compares equal to the message that produced it.
func composerBoxText(pane string) (string, bool) {
	box, ok := composerBox(pane)
	if !ok {
		return "", false
	}
	return stripSpace(box), true
}

// composerJudgeText returns the box content only while the box is a COMPLETE
// view of the composer: readable, and short enough that it cannot have scrolled.
// It is what a verdict about whose text this is may be based on. A tall box still
// tells us plenty (see classifyPaste, which uses the full box to recognise our
// own hanging paste), but it must never be the ground for declaring a composer
// FOREIGN — the rows we cannot see could hold the rest of our own message.
func composerJudgeText(pane string) (string, bool) {
	box, top, ok := composerBoxAt(pane)
	if !ok || composerBoxScrolled(pane, box, top) {
		return "", false
	}
	return stripSpace(box), true
}

// composerBoxRows counts the interior rows of the box, for the scroll guard.
func composerBoxRows(box string) int {
	if box == "" {
		return 0
	}
	return strings.Count(box, "\n") + 1
}

// pasteVerdict says whose text a NON-EMPTY composer is holding, judged against
// the messages bp itself is responsible for.
type pasteVerdict int

const (
	// pasteForeign: not ours, or not readable as ours. Someone's half-written
	// line, an unfamiliar UI, or a paste chip whose content cannot be read. The
	// conservative verdict, and the default whenever anything is in doubt: the
	// caller must leave the composer completely alone.
	pasteForeign pasteVerdict = iota
	// pasteExact: the box holds one of our messages, whole. This is OUR OWN
	// unsubmitted paste — the state the 2026-08-01..08-11 deadlock left behind,
	// where bp read its own hanging text as "the agent is busy" and queued
	// behind itself for four days. It may be finished with Enter.
	pasteExact
	// pasteDamaged: the box holds a MUTILATED version of one of our messages
	// (truncated, or sharing a long prefix/suffix). Pressing Enter here is how a
	// silently truncated message gets delivered — the operator measured a
	// re-paste that began mid-word with ~200 leading characters missing. It must
	// be cleared and re-pasted, never submitted.
	pasteDamaged
)

// pasteRelatedMin is the number of (whitespace-stripped) characters two texts
// must share before "related" means anything. Below it, an overlap is
// coincidence: a human's "ok" is a substring of half the messages on this fleet,
// and treating it as our damaged paste would erase what they were writing. Short
// messages (`/compact`) therefore only ever match EXACTLY, which is the correct
// and safe behavior for them.
const pasteRelatedMin = 32

// classifyPaste judges a non-empty composer against the texts bp is responsible
// for (the message about to be sent, plus any queue records pending for this
// target) and returns the matching text.
//
// Order matters: an exact match is looked for across ALL candidates before any
// damage test runs, so a message that is a clean substring of another queued one
// is never reported as damage.
func classifyPaste(pane string, texts []string) (pasteVerdict, string) {
	// A paste chip stands IN PLACE of the text, so the composer's content cannot
	// be read at all. Right after our own paste that is evidence of ours
	// (classifyComposer treats it so), but at the PRE-SEND gate it proves
	// nothing: it may be a human's own large paste, and pressing Enter on that
	// would submit someone else's work. Foreign, deliberately.
	if pasteChip(pane) {
		return pasteForeign, ""
	}
	got, ok := composerBoxText(pane)
	if !ok || got == "" {
		return pasteForeign, ""
	}
	for _, text := range texts {
		if stripSpace(text) == got {
			return pasteExact, text
		}
	}
	if agyPhase(pane) != "" {
		if rawBox, _, ok := agyComposerBox(pane); ok {
			for _, text := range texts {
				if agyWideRuneMatch(strings.TrimRight(rawBox, "\n"), text) {
					return pasteExact, text
				}
			}
		}
	}
	// A combined paste (msgq batches) that is not exactly one of texts is
	// never ours to complete or clear here. It holds other messages too, so
	// Enter on a lenient match would submit them and Ctrl-u would erase them;
	// only the queue's batch recovery, which matches the whole text exactly,
	// may act on it.
	if batchGuard.Load() && combinedPasteVisible(got) {
		return pasteForeign, ""
	}
	// Our message with its trailing @token completed by Claude Code's mention
	// picker is ours and was never sent. It must be cleared, never submitted:
	// Enter would deliver a mention the sender did not write. It is checked
	// before the wide-rune leniency below, which would otherwise call it exact.
	for _, text := range texts {
		if mentionCompleted(pane, text) {
			return pasteDamaged, text
		}
	}
	for _, text := range texts {
		want := stripSpace(text)
		if !relatedPaste(got, want) {
			continue
		}
		// A near-match on a message carrying WIDE characters is not a damaged
		// paste — it is a lossy RENDER. Measured 2026-08-23: a message with
		// "✍️ / ✅" in it came back from the screen with a letter missing
		// ("invisible" -> "invisble"), because a double-width glyph shifts the
		// TUI's column accounting and a character is overwritten. The bytes in
		// the composer's own buffer are fine — the agents that received these
		// messages quoted them back correctly — so clearing and re-pasting
		// cannot help: the second render loses a character too, which is
		// exactly what bp did until now (probot-outreach lost most of two
		// seven-pane batches to this, and both batches happened to be the
		// message that warned about emoji).
		//
		// So: if the difference could be explained by the wide characters, the
		// composer is treated as holding OUR text. Only then — a near-match on
		// a plain-ASCII message stays "damaged", where re-pasting really can
		// fix a torn paste.
		if hasWideRunes(text) {
			return pasteExact, text
		}
		return pasteDamaged, text
	}
	return pasteForeign, ""
}

// combinedPasteMark matches, in whitespace-stripped composer text, the
// header or a member separator of a combined paste (msgq.combineWires). The
// batch id is "b" + the head's message id without its leading "q" (digits,
// an optional collision suffix such as "-1", or the hex of an idempotent id)
// + "." + member count + "." + six hex digits; msgq tests feed every id shape
// msgq mints through CombinedPasteMarked so the two cannot drift apart.
const combinedPasteID = `b[0-9a-z]+(?:-[0-9]+)*\.[0-9]+\.[0-9a-f]{6}`

// combinedPasteHighlight is the header's optional suffix naming members from
// highlighted senders: "; from <label>: message 2, 4", once per label. A
// sender label never holds brackets or line breaks (messagetext.Label), and
// whitespace is stripped before matching.
const combinedPasteHighlight = `(?:;from[^\[\]\n]+?:message[0-9]+(?:,[0-9]+)*)*`

var combinedPasteMark = regexp.MustCompile(`\[batch` + combinedPasteID + `:[0-9]+messagesdeliveredtogether` + combinedPasteHighlight + `\]|\[message[0-9]+of[0-9]+,batch` + combinedPasteID + `\]`)

// CombinedPasteMarked reports whether text holds a combined paste's header or
// separator as the composer guard sees it (whitespace ignored).
func CombinedPasteMarked(text string) bool {
	return combinedPasteVisible(stripSpace(text))
}

// combinedPasteVisible reports a combined paste's header or separator in
// whitespace-stripped composer text.
func combinedPasteVisible(stripped string) bool {
	return combinedPasteMark.MatchString(stripped)
}

// batchGuard switches the combined-paste rule in classifyPaste. It is off only
// in tests that replay an older bp, which had no such rule.
var batchGuard atomic.Bool

func init() { batchGuard.Store(true) }

// WithoutBatchGuard makes the classifier behave as bp releases before
// combined delivery did, until the returned function is called. Tests only:
// it lets a test replay what an older binary does to a combined paste.
func WithoutBatchGuard() (restore func()) {
	batchGuard.Store(false)
	return func() { batchGuard.Store(true) }
}

// PasteVerdict is the pre-send classifier's answer for a pane, the same one
// the send path (resolveStuckPaste) acts on: "exact" (Enter submits text),
// "damaged" (the composer is cleared and the message pasted alone) or
// "foreign" (nothing is touched), with the text it matched.
func PasteVerdict(pane string, texts []string) (string, string) {
	verdict, text := classifyPaste(pane, texts)
	switch verdict {
	case pasteExact:
		return "exact", text
	case pasteDamaged:
		return "damaged", text
	}
	return "foreign", ""
}

// ComposerFilled reports what the send path asks before classifying: whether
// the composer holds anything at all, a chip included.
func ComposerFilled(pane string) bool { return composerFilled(pane) }

// mentionCompleted reports whether a readable composer holds want with only its
// trailing @-mention extended by Claude Code's mention picker: the whole of want
// up to and including the typed token, then the rest of ONE token, then nothing
// but an optional trailing space.
//
// Measured on Claude Code 2.1.330 (2026-11-21, q915605609): bp pasted a message
// ending in "@pr", the picker opened on the token, and bp's Enter accepted its
// first suggestion, leaving "... @probot-egitim " unsent in the composer. The
// box reads as our text with a suffix, which the composer clear refused as "a
// draft appended to our message" and so left in place for good.
//
// The match is deliberately narrow. The completed token must be the last
// whitespace-separated field of the raw box (so no space and nothing else
// follows it), it must start with the typed token, and the completion may only
// use the characters of session names and file paths. A human's words after our
// paste ("@pr thanks") put a space in the box and do not match.
func mentionCompleted(pane, want string) bool {
	// The queue now stores and pastes the safe form, which ends in a space
	// (messagetext.NeutralizeTrailingMention). A record queued before that rule
	// may have been pasted without it, so the token is read with the trailing
	// whitespace removed; the raw-field check below still requires the completed
	// token to be the last thing in the box.
	token := messagetext.TrailingMention(strings.TrimRightFunc(want, unicode.IsSpace))
	if token == "" {
		return false
	}
	box, ok := composerBox(pane)
	if !ok {
		return false
	}
	got, base := stripSpace(box), stripSpace(want)
	if !strings.HasPrefix(got, base) || len(got) == len(base) {
		return false
	}
	completion := got[len(base):]
	for _, r := range completion {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("-_./:@", r) {
			return false
		}
	}
	trimmed := strings.TrimRightFunc(box, unicode.IsSpace)
	field := trimmed[strings.LastIndexFunc(trimmed, unicode.IsSpace)+1:]
	return field == token+completion
}

// relatedPaste reports whether got looks like a MUTILATED render of want: one
// contains the other, or they share a long common prefix or suffix. Both sides
// must carry at least pasteRelatedMin characters, so a short line can never be
// dragged into a damage verdict by a coincidental overlap.
// hasWideRunes reports whether a text carries characters a terminal may render
// wider than one column — emoji, variation selectors, CJK. Their width is where
// screen text and sent text stop being comparable character by character.
func hasWideRunes(text string) bool {
	for _, r := range text {
		switch {
		case r == 0xFE0F || r == 0x200D: // variation selector-16, ZWJ
			return true
		case r >= 0x1F000 && r <= 0x1FAFF: // emoji planes
			return true
		case r >= 0x2600 && r <= 0x27BF: // misc symbols and dingbats (✍ ✅ ❯)
			return true
		case r >= 0x1100 && r <= 0x11FF, r >= 0x2E80 && r <= 0xA4CF: // CJK ranges
			return true
		case r >= 0xAC00 && r <= 0xD7A3, r >= 0xF900 && r <= 0xFAFF:
			return true
		}
	}
	return false
}

func relatedPaste(got, want string) bool {
	g, w := []rune(got), []rune(want)
	if len(g) < pasteRelatedMin || len(w) < pasteRelatedMin {
		return false
	}
	if strings.Contains(want, got) || strings.Contains(got, want) {
		return true
	}
	return commonPrefix(g, w) >= pasteRelatedMin || commonSuffix(g, w) >= pasteRelatedMin
}

func commonPrefix(a, b []rune) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

func commonSuffix(a, b []rune) int {
	n := 0
	for n < len(a) && n < len(b) && a[len(a)-1-n] == b[len(b)-1-n] {
		n++
	}
	return n
}

// The reasons a pane cannot take a message right now, phrased for the operator
// rather than for the log: each one names the state AND what to do about it.
// They travel with the queue record so `bp q`/`bp qstat` can say WHY a message
// is still waiting. Silence is the failure we are designing against here — a
// message that sits for four days under "is still busy" is indistinguishable
// from a working agent.
const (
	// BlockedByPasteChip is the case bp cannot resolve by itself: the composer
	// holds a paste rendered as a chip ("[Pasted text #1 +12 lines]"), whose
	// content cannot be read, so it can be neither recognised as ours nor safely
	// submitted. Only a human can tell what it is.
	BlockedByPasteChip = "composer contains an unreadable paste (chip); bp will not alter it"
	// BlockedByForeignText covers someone's half-written line and any remnant too
	// short to identify as ours (under 32 characters) — both are left untouched on
	// purpose, because erasing a human's input is the worse outcome.
	BlockedByForeignText = "composer contains foreign text"
	// BlockedByBusyPane is the ordinary, transient case: the agent is mid-turn.
	BlockedByBusyPane = "pane is working (esc to interrupt)"
	// BlockedByDialog is the pane waiting on a decision only a human may make —
	// today a Hermes permission prompt ("1. Allow once / 4. Deny"). It reads as
	// idle by every other measure (empty composer, no spinner), which is what
	// made it dangerous: a paste there lands on a selection list and its Enter
	// answers the prompt. Unlike BlockedByBusyPane this one does not clear
	// itself — it waits for a person, so `bp q` says so instead of implying
	// patience will fix it.
	BlockedByDialog = "confirmation/selection screen is open — only a human may answer"
	// BlockedByPermission is Claude Code asking before a tool call ("Do you
	// want to proceed? 1. Yes ... 3. No"), which it does for some commands even
	// in bypass-permissions mode. The reason carries the prompt's heading and
	// the command's first line so the operator knows what is being asked.
	BlockedByPermission = "permission prompt is waiting — only a human may answer"
	// BlockedByCutComposer is a composer box cut off by a very short pane (see
	// claudeComposerCut): its text cannot be read, so bp neither pastes onto it
	// nor presses Enter. A taller window makes it readable again.
	BlockedByCutComposer = "composer is cut off by a short pane and cannot be read; make the window taller"
)

// ComposerBlockReason names why a pane cannot take a message, or "" when nothing
// blocks it (an empty composer, or one holding text bp recognises as its own and
// can therefore resolve).
//
// It reports rather than decides: no key is pressed and no verdict here changes
// what gets delivered. Its whole purpose is to turn a silent wait into a line the
// operator can act on in one glance.
func ComposerBlockReason(pane string, texts []string) string {
	if Busy(pane) {
		return BlockedByBusyPane
	}
	return ComposerContentBlockReason(pane, texts)
}

// ComposerContentBlockReason is ComposerBlockReason WITHOUT the busy question:
// it names only what the composer itself is holding.
//
// It exists for forced delivery (see Client.SendForce), which overrides "the
// agent is working" and nothing else. The split is the whole point: reading a
// busy pane through ComposerBlockReason answers "pane is working" and never gets
// as far as the box, so a forced message would either wait on the one state it
// is meant to override, or — if the caller ignored the verdict wholesale — paste
// over somebody's half-written line. Callers that force ask this one instead and
// keep every composer refusal intact.
func ComposerContentBlockReason(pane string, texts []string) string {
	if phase := agyPhase(pane); phase != "" {
		if phase == "working" || (phase == "idle" && agyFooterWorking(pane)) {
			return BlockedByBusyPane
		}
		if !AgyReady(pane) {
			return BlockedByDialog
		}
		if agyPasteChip(pane) {
			return BlockedByPasteChip
		}
		if Typing(pane) {
			return BlockedByForeignText + strayKeys(pane)
		}
		return ""
	}
	// Asked before the composer, because this state has an EMPTY composer: a
	// Hermes permission prompt would otherwise fall straight through as "idle"
	// and take a paste onto its selection list (measured 2026-08-23, see
	// hermesDialog). It is also checked here rather than only in Busy() so that
	// FORCED delivery cannot skip it — force overrides "the agent is working",
	// never "a human is being asked something".
	if hermesDialog(pane) {
		return BlockedByDialog
	}
	if summary, ok := ClaudePermissionPrompt(pane); ok {
		return BlockedByPermission + " (" + summary + ")"
	}
	if OpenRemoteControlMenu(pane) {
		return BlockedByRemoteMenu
	}
	if claudeComposerCut(pane) {
		return BlockedByCutComposer
	}
	if !composerFilled(pane) {
		return ""
	}
	if pasteChip(pane) {
		return BlockedByPasteChip
	}
	if _, ours := StuckPaste(pane, texts); ours {
		return ""
	}
	return BlockedByForeignText + strayKeys(pane)
}

// strayKeysMax is the longest composer remnant reported as stray keypresses.
const strayKeysMax = 3

// strayKeys names a composer that holds only a character or two — almost
// always a stray keypress in the pane (ts-eeg, 4 Nov 2026: a lone "n", then
// "c", held 18 messages for 44 minutes). bp still never erases it; the reason
// only tells the operator how little there is to clear.
func strayKeys(pane string) string {
	box, ok := composerJudgeText(pane)
	if !ok {
		return ""
	}
	text := strings.TrimSpace(box)
	if n := len([]rune(text)); n == 0 || n > strayKeysMax || strings.Contains(text, "\n") {
		return ""
	}
	return " (only " + strconv.Quote(text) + " — likely a stray keypress; clear it in the pane)"
}

// StuckPaste reports which of texts a non-empty composer is holding as OUR OWN
// unsubmitted paste (exact or damaged), so a caller can tell its own hanging
// text apart from an agent whose user is typing. ok is false for a foreign,
// unreadable or empty composer — in which case the caller must behave exactly as
// it did before: treat the pane as in use and queue.
//
// It says nothing about whether the pane is BUSY; callers check that themselves
// and must never touch a working pane.
func StuckPaste(pane string, texts []string) (string, bool) {
	verdict, text := classifyPaste(pane, texts)
	return text, verdict != pasteForeign
}

// ExactPaste reports whether a complete, non-scrolled composer view holds one
// of texts exactly (including a lossy wide-rune render that the classifier
// recognises as the same message). Recovery may submit only this state.
func ExactPaste(pane string, texts []string) bool {
	if _, ok := composerJudgeText(pane); !ok {
		return false
	}
	verdict, _ := classifyPaste(pane, texts)
	return verdict == pasteExact
}

// ExactText reports whether a complete, unscrolled composer holds text and
// nothing else, character for character (whitespace aside). Unlike ExactPaste
// it has no leniency at all: no wide-character render allowance, no related
// or mention-completed copies. It is the test for texts that share long
// prefixes with other texts bp may have pasted, where a near match proves
// nothing about which one is on screen.
func ExactText(pane, text string) bool {
	if pasteChip(pane) {
		return false
	}
	got, ok := composerJudgeText(pane)
	return ok && got != "" && got == stripSpace(text)
}

// ComposerContains reports whether a complete, unscrolled composer holds text
// together with something else: text is a strict part of what is in the box,
// whitespace aside. It is how a message that never left the composer is told
// apart from one that did, after another paste landed next to it.
func ComposerContains(pane, text string) bool {
	if pasteChip(pane) {
		return false
	}
	// Our text with its trailing @token completed by the mention picker is a
	// damaged copy of ours, not ours plus someone else's.
	if mentionCompleted(pane, text) {
		return false
	}
	got, ok := composerJudgeText(pane)
	want := stripSpace(text)
	return ok && want != "" && got != want && strings.Contains(got, want)
}

// ComposerEmpty reports true only when the pane has a readable composer box
// whose content is empty. An unrecognised or unreadable pane is not evidence
// that a submitted message left the composer.
func ComposerEmpty(pane string) bool {
	box, ok := composerBoxText(pane)
	return ok && box == "" && !pasteChip(pane)
}

// DamagedPaste reports whether the composer holds a MUTILATED copy of one of
// texts — our own message with characters missing — as opposed to the whole
// thing.
//
// The distinction is the difference between "press Enter and it is delivered"
// and "press Enter and a truncated instruction is delivered". Measured
// 2026-08-25 (q952220088, probot-out-codex -> probot-outreach): bp refused to
// submit, the record's advice said "one Enter is enough when the pane frees up",
// an operator pressed Enter, and probot-outreach received 81 characters of a
// 716-character instruction — cut mid-word, and the missing 635 characters are
// in no transcript anywhere. bp's own judgement was right; the sentence it
// showed the human was not.
func DamagedPaste(pane string, texts []string) bool {
	// The verdict may only be given on a COMPLETE view of the composer. A tall
	// paste can scroll inside its box, and then the visible rows are the TAIL of
	// an intact message — indistinguishable, character for character, from a
	// message whose head was lost. Callers act on this answer by ERASING the
	// composer, so the difference is between recovering a torn paste and
	// destroying a whole one.
	if _, complete := composerJudgeText(pane); !complete {
		return false
	}
	verdict, text := classifyPaste(pane, texts)
	// Our text WHOLE with more around it is not a torn paste: the extra is
	// someone else's (a later paste, a human typing), and erasing the box would
	// destroy it. ComposerContains reports that state instead.
	return verdict == pasteDamaged && !ComposerContains(pane, text)
}

// openCodePasteChip reports whether opencode's paste placeholder is present.
// opencode renders a paste it considers large as "[Pasted ~1 lines]" instead of
// the text (measured 2026-08-26 — note the threshold is LENGTH, not line count:
// a single 480-character line chips just as a three-line paste does), and like
// the other two chips it means the composer's content cannot be read at all.
//
// It reads the COMPOSER BOX, not a tail window of the pane. The first version
// used hermesRegion and failed on the first real delivery: opencode draws its
// banner and leaves a dozen blank rows above the footer, so on a fresh 38-row
// pane the chip sat at row 20 while the region only reached row 24 upward. bp
// then compared the unreadable composer against the message, called its own
// paste broken, cleared it, pasted again, and queued the message as undelivered
// — twice, deterministically. Reading the box also removes the other risk a
// pane-wide search would carry: a transcript row QUOTING an old chip.
func openCodePasteChip(pane string) bool {
	box, _, ok := openCodeComposerBox(pane)
	if !ok {
		return false
	}
	return openCodeChip.MatchString(box)
}

// pasteChip is the ONE question every verdict asks: is the composer showing a
// placeholder instead of its text? Three TUIs spell it differently and a fourth
// will spell it a fourth way, so the spellings live here rather than at the six
// call sites — the FolderPath argument again. A site that forgets one of them
// does not fail loudly; it quietly judges an unreadable composer as if it had
// been read.
func pasteChip(pane string) bool {
	return codexPasteChip(pane) || claudePasteChip(pane) || openCodePasteChip(pane) || agyPasteChip(pane)
}

// ClaudeEmptyComposer requires the native bordered composer and footer. An
// arbitrary empty line, stale prompt quote, modal or busy screen is insufficient.
func ClaudeEmptyComposer(pane string) bool {
	box, _, ok := claudeComposerBoxAt(pane)
	return ok && stripSpace(box) == "" && !Busy(pane) && !Dialog(pane)
}

// ClaudeComposerHoldsOnboarding reports a Claude composer holding nothing but
// bp open's own onboarding prompt for session, unsubmitted. It is bp's text,
// not a human draft, and the send path submits it before delivering.
func ClaudeComposerHoldsOnboarding(pane, session string) bool {
	if _, _, ok := claudeComposerBoxAt(pane); !ok || Busy(pane) || Dialog(pane) {
		return false
	}
	verdict, _ := classifyPaste(pane, []string{OnboardingPrompt(session)})
	return verdict == pasteExact
}
