package tmux

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
)

// agy 1.5/1.6 collapses large pastes into:
//   - "[Pasted text #N +K lines]" (multi-line; K counts total lines, or line breaks)
//   - "[Pasted text #N K chars]"  (single-line >1000 chars; K counts chars)
//   - "[Pasted text #N]"          (bare single-line form)
var agyChipLabel = regexp.MustCompile(`^\[Pasted\s+text\s+#\d+(?:\s+\+(\d+)\s+lines?|\s+(\d+)\s+chars?)?\]$`)

// agy 1.6 renders a scrolled composer viewport with "↑ N more lines" on the
// first interior row (and "↓ N more lines" when scrolled above the end).
var agyScrollMark = regexp.MustCompile(`^([↑↓])\s*(\d+)\s+more\s+lines?$`)

// agyMutedSeg matches muted-gray (\x1b[90m) placeholder/ghost text inside an
// agy composer box (measured verbatim on agy 1.6.4:
// "\x1b[94m>\x1b[39m \x1b[90mPlan mode: research & plan only (shift+tab to cycle)\x1b[39m").
// agy also renders scroll indicators ("↑ N more lines") in \x1b[90m, so
// agyComposerBox checks agyScrollMark before stripping muted segments.
var agyMutedSeg = regexp.MustCompile("\x1b\\[90m.*?(?:\x1b\\[(?:0|39)m|$)")

// agyPlaceholderOnly matches agy's known instructional empty-composer
// placeholders when captured without ANSI escapes (plain capture-pane).
func agyPlaceholderOnly(text string) bool {
	collapsed := strings.ToLower(strings.Join(strings.Fields(text), " "))
	if collapsed == "" {
		return false
	}
	if strings.HasPrefix(collapsed, "press shift+tab to cycle modes") {
		return true
	}
	if strings.HasSuffix(collapsed, "(shift+tab to cycle)") {
		return strings.HasPrefix(collapsed, "plan mode:") ||
			strings.HasPrefix(collapsed, "accept-edits mode:") ||
			strings.HasPrefix(collapsed, "auto mode:") ||
			strings.Contains(collapsed, "/model to pick models")
	}
	return false
}

// agyWorkingCancelFooter reports whether a footer row is agy's active-turn
// cancel hint ("esc to cancel" or "-- INSERT -- esc to cancel", without modal
// dialog actions like Enter/Confirm/Select/Navigate/Tab/Approve).
func agyWorkingCancelFooter(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if !strings.HasPrefix(lower, "esc to cancel") && !strings.HasPrefix(lower, "-- insert -- esc to cancel") {
		return false
	}
	for _, blocked := range []string{"enter", "confirm", "select", "navigate", "tab", "approve", "allow", "dismiss", "close", "back"} {
		if strings.Contains(lower, blocked) {
			return false
		}
	}
	return true
}

// agyActiveItemsMaxRows bounds the height of agy 1.6's active-items tray
// (subagents, background tasks, swarms) drawn between the composer and footer.
const agyActiveItemsMaxRows = 12

var agyTrayMoreMark = regexp.MustCompile(`^(?:[↑↓]|…|\.\.\.)\s*\d+\s+more\b`)

// agyActiveItemBullet reports whether plain starts with one of agy's status
// bullet or spinner glyphs used for unfocused active-items tray rows (such as
// "● Agent(self: ...)", "● [12:34:56] ... running", "● Swarm(...)", "○ ...",
// or a braille spinner).
func agyActiveItemBullet(plain string) bool {
	runes := []rune(plain)
	if len(runes) < 3 {
		return false
	}
	first := runes[0]
	isGlyph := first == '●' || first == '○' || first == '◉' || first == '◎' ||
		first == '◐' || first == '◑' || first == '◒' || first == '◓' ||
		(first >= 0x2800 && first <= 0x28FF)
	return isGlyph && runes[1] == ' '
}

func agyRowHasDialogHint(plain string) bool {
	lower := strings.ToLower(plain)
	for _, marker := range []string{"enter to", "enter confirm", "enter select", "approve", "allow once", "tab complete", "navigate", "esc to"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// agyActiveItemsBlock reports whether rows strictly between two matching
// borders form an unfocused agy active-items tray (active subagents,
// background tasks, or swarms) rather than the composer or a modal dialog.
func agyActiveItemsBlock(rows []string) bool {
	if len(rows) == 0 || len(rows) > agyActiveItemsMaxRows {
		return false
	}
	bullets := 0
	for _, raw := range rows {
		plain := strings.TrimSpace(ansiSeq.ReplaceAllString(raw, ""))
		if plain == "" {
			continue
		}
		if strings.HasPrefix(plain, ">") || strings.HasPrefix(plain, "❯") || strings.HasPrefix(plain, "›") {
			return false
		}
		if agyRowHasDialogHint(plain) {
			return false
		}
		switch {
		case agyActiveItemBullet(plain):
			bullets++
		case agyTrayMoreMark.MatchString(plain):
			// Tray overflow indicator ("↓ 2 more", "… 3 more").
		case bullets > 0:
			// Wrapped continuation line of a preceding active-item row.
			untrimmed := ansiSeq.ReplaceAllString(raw, "")
			if !strings.HasPrefix(untrimmed, "  ") {
				return false
			}
		default:
			return false
		}
	}
	return bullets > 0
}

// agyFooterWorking reports whether an agy pane's live footer shows its
// active-turn "esc to cancel" hint — even if the bottom "bp agy · idle"
// status line has not yet caught up to "bp agy · working".
func agyFooterWorking(pane string) bool {
	if agyPhase(pane) == "" || AgyBlock(pane) != "" {
		return false
	}
	rows := strings.Split(strings.TrimRight(pane, " \r\t\n"), "\n")
	for i := len(rows) - 2; i >= 0 && i >= len(rows)-5; i-- {
		raw := strings.TrimSpace(ansiSeq.ReplaceAllString(rows[i], ""))
		if isComposerBorder(raw) && len([]rune(raw)) >= 12 {
			return false
		}
		if agyWorkingCancelFooter(raw) {
			return true
		}
	}
	return false
}

// AgyValueFlags is shared by batch detection and the launch record parser.
// In particular, "login" after --project or -i is data, not a subcommand.
var AgyValueFlags = map[string]bool{
	"--agent": true, "--effort": true, "--model": true, "--mode": true, "--add-dir": true,
	"--settings": true, "--log-file": true, "--project": true, "--conversation": true,
	"--resume": true, "-r": true, "-i": true, "--prompt-interactive": true,
	"--input-format": true, "--output-format": true, "--json-schema": true, "--print-timeout": true,
}

func AgyBatch(args []string) bool {
	for i := 0; i < len(args); i++ {
		flag, _, inline := strings.Cut(args[i], "=")
		switch flag {
		case "--":
			return false
		case "-h", "--help", "-v", "--version", "--print", "-p", "--prompt", "--input-format":
			return true
		case "acp", "agent", "agents", "changelog", "conversations", "help", "install", "login", "logout", "mcp", "mic-serve", "models", "plugin", "plugins", "remote-control", "update", "usage":
			return true
		}
		if !strings.HasPrefix(flag, "-") {
			return false
		}
		if AgyValueFlags[flag] && !inline {
			i++
		}
	}
	return false
}

func (o OpenOptions) validateAgy() error {
	if o.Resume && o.ResumeID == "" {
		return fmt.Errorf("agy resume requires a conversation id; use --thread <uuid>")
	}
	if AgyBatch(o.Args) {
		return fmt.Errorf("bp open requires interactive agy; use bp run agy for native commands")
	}
	for i := 0; i < len(o.Args); i++ {
		name, _, inline := strings.Cut(o.Args[i], "=")
		switch name {
		case "--continue", "-c", "--conversation", "--resume", "-r":
			return fmt.Errorf("use bp open --thread <uuid> to select an agy conversation")
		case "-i", "--prompt-interactive", "--":
			return fmt.Errorf("bp open supplies the agy startup prompt; use bp run agy for a custom prompt")
		}
		if !strings.HasPrefix(name, "-") {
			return fmt.Errorf("unexpected agy argument; use bp run agy for native commands")
		}
		if AgyValueFlags[name] && !inline {
			i++
			if i == len(o.Args) {
				return fmt.Errorf("agy %s requires a value", name)
			}
		}
	}
	return nil
}

// The login picker is a live process, but never a destination for input.
func AgyBlock(pane string) string {
	if strings.Contains(pane, "Select login method:") || strings.Contains(pane, "You are currently not signed in") {
		return "Antigravity needs sign-in"
	}
	return ""
}

// AgyFeedbackSurvey reports whether an agy pane is currently displaying the
// inline CLI experience survey banner ("How's the CLI experience so far? ...
// [1] Good  [2] Fine  [3] Bad  [0] Skip") in place of the composer. Transcript
// quotes above a live composer are ignored because agyComposerBox returns true.
func AgyFeedbackSurvey(pane string) bool {
	if agyPhase(pane) == "" || AgyBlock(pane) != "" {
		return false
	}
	if _, _, hasBox := agyComposerBox(pane); hasBox {
		return false
	}
	rows := strings.Split(strings.TrimRight(pane, " \r\t\n"), "\n")
	// Locate the status row ("bp agy · ...") at the bottom.
	statusRow := -1
	for i := len(rows) - 1; i >= 0; i-- {
		if strings.TrimSpace(ansiSeq.ReplaceAllString(rows[i], "")) != "" {
			statusRow = i
			break
		}
	}
	if statusRow < 2 {
		return false
	}
	// Scan upward across the footer and the inline survey banner (at most 8
	// non-empty rows above the status line).
	nonEmpty := 0
	qRow, oRow := -1, -1
	for i := statusRow - 1; i >= 0 && nonEmpty < 8; i-- {
		raw := strings.TrimSpace(ansiSeq.ReplaceAllString(rows[i], ""))
		if raw == "" {
			continue
		}
		nonEmpty++
		lower := strings.ToLower(raw)
		if agyRowHasDialogHint(raw) && !agyWorkingCancelFooter(raw) {
			return false
		}
		// Skip the normal footer row directly above "bp agy · ...".
		if nonEmpty == 1 {
			insertFooter := raw == "-- INSERT --" || strings.HasPrefix(raw, "-- INSERT -- ")
			if strings.HasPrefix(raw, "? for shortcuts") || insertFooter || strings.Contains(raw, " · ") {
				continue
			}
		}
		if oRow < 0 && strings.Contains(raw, "[0] Skip") && strings.Contains(raw, "[1]") {
			oRow = i
			continue
		}
		if oRow >= 0 && qRow < 0 && strings.Contains(lower, "how's the cli experience so far?") {
			if oRow-i <= 2 {
				qRow = i
				break
			}
		}
		if oRow < 0 && (strings.HasPrefix(raw, ">") || strings.HasPrefix(raw, "❯") || strings.HasPrefix(raw, "›")) {
			return false
		}
	}
	return qRow >= 0 && oRow > qRow
}

// DismissAgyFeedbackSurvey sends literal "0" ([0] Skip) to an agy pane that is
// showing the inline feedback survey banner and waits for the banner to clear.
// The caller should hold the pane lock.
func (c *Client) DismissAgyFeedbackSurvey(ctx context.Context, session string) (bool, error) {
	cmd, err := c.PaneCommand(ctx, session)
	if err != nil {
		return false, err
	}
	if cmd != "agy" {
		return false, nil
	}
	pane, err := c.Capture(ctx, session)
	if err != nil {
		return false, err
	}
	if !AgyFeedbackSurvey(pane) {
		return false, nil
	}
	if _, err := c.run(ctx, nil, "send-keys", "-t", "="+session+":", "-l", "0"); err != nil {
		return false, err
	}
	for wait := 0; wait < 6; wait++ {
		c.sleep(250 * time.Millisecond)
		pane, err := c.Capture(ctx, session)
		if err != nil {
			return false, err
		}
		if !AgyFeedbackSurvey(pane) {
			return true, nil
		}
	}
	return false, fmt.Errorf("Antigravity feedback survey remained open after sending 0 (Skip)")
}

// Only the last nonblank row can be bp's status line. A transcript quote
// above the editor never enables delivery.
func agyPhase(pane string) string {
	if !strings.Contains(pane, "bp agy") {
		return ""
	}
	lines := strings.Split(pane, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(ansiSeq.ReplaceAllString(lines[i], ""))
		if line == "" {
			continue
		}
		switch line {
		case "bp agy · idle":
			return "idle"
		case "bp agy · working":
			return "working"
		case "bp agy · blocked":
			return "blocked"
		}
		break
	}
	return ""
}

// The status callback knows about pending sends and permission requests,
// but not unsent keyboard input. Require a complete bounded editor too.
func agyComposerBox(pane string) (string, int, bool) {
	phase := agyPhase(pane)
	if phase == "" || AgyBlock(pane) != "" {
		return "", -1, false
	}
	rows := strings.Split(strings.TrimRight(pane, " \r\t\n"), "\n")
	bottom := -1
	footerLimit := len(rows) - 5
	trayRowsBelowBorder := 0
	for i := len(rows) - 2; i >= 0 && i >= footerLimit; i-- {
		raw := strings.TrimSpace(ansiSeq.ReplaceAllString(rows[i], ""))
		if isComposerBorder(raw) && len([]rune(raw)) >= 12 {
			bottom = i
			break
		}
		lower := strings.ToLower(raw)
		if strings.Contains(lower, "enter to") || strings.Contains(lower, "enter confirm") || strings.Contains(lower, "enter select") ||
			strings.Contains(lower, "approve") || strings.Contains(lower, "allow once") || strings.Contains(lower, "tab complete") || strings.Contains(lower, "navigate") {
			return "", -1, false
		}
		if strings.HasPrefix(lower, "-- normal --") || strings.HasPrefix(lower, "-- visual --") ||
			strings.HasPrefix(lower, "-- v-line --") || strings.HasPrefix(lower, "-- v-block --") ||
			strings.HasPrefix(lower, "-- replace --") {
			return "", -1, false
		}
		// While agy is generating a turn right after submit, its normal footer
		// switches from "? for shortcuts" to "esc to cancel" (optionally
		// prefixed by "-- INSERT --"). The bottom "bp agy · idle" status line
		// can lag behind that footer repaint, so accept the clean working-cancel
		// footer for both working and lagging-idle phases so post-submit
		// verification still sees the cleared composer. AgyReady/Busy treat
		// agyFooterWorking as busy, so new sends never paste into it.
		workingCancel := (phase == "working" || phase == "idle") && agyWorkingCancelFooter(raw)
		if strings.Contains(lower, "esc") && !workingCancel {
			return "", -1, false
		}
		// Allow an unbordered active-items tray row directly above the footer.
		if (agyActiveItemBullet(raw) || agyTrayMoreMark.MatchString(raw)) && trayRowsBelowBorder < agyActiveItemsMaxRows {
			trayRowsBelowBorder++
			footerLimit--
			continue
		}
		insertFooter := raw == "-- INSERT --" || strings.HasPrefix(raw, "-- INSERT -- ")
		if raw != "" && !strings.HasPrefix(raw, "? for shortcuts") && !insertFooter && !strings.Contains(raw, " · ") && !workingCancel {
			return "", -1, false
		}
	}
	if bottom < 0 {
		return "", -1, false
	}
	// agy 1.6 draws an active-items tray (running subagents, background tasks,
	// swarms) between the composer's bottom border and the footer with its own
	// lower horizontal border. Skip at most one proven unfocused tray block so
	// bottom points to the composer's real bottom border.
	bottomBorder := strings.TrimSpace(ansiSeq.ReplaceAllString(rows[bottom], ""))
	for traySkipped := false; ; {
		top := -1
		for cand := bottom - 2; cand >= 0 && bottom-cand <= composerBoxMaxRows; cand-- {
			border := strings.TrimSpace(ansiSeq.ReplaceAllString(rows[cand], ""))
			if !isComposerBorder(border) {
				continue
			}
			if border != bottomBorder {
				return "", -1, false
			}
			top = cand
			break
		}
		if top < 0 {
			return "", -1, false
		}
		if !traySkipped && agyActiveItemsBlock(rows[top+1:bottom]) {
			bottom = top
			traySkipped = true
			continue
		}
		body := make([]string, 0, bottom-top)
		nonEmpty := false
		for i := top + 1; i < bottom; i++ {
			plain := strings.TrimSpace(ansiSeq.ReplaceAllString(rows[i], ""))
			if i == top+1 {
				if !strings.HasPrefix(plain, ">") && !strings.HasPrefix(plain, "❯") && !strings.HasPrefix(plain, "›") {
					return "", -1, false
				}
				plain = strings.TrimSpace(string([]rune(plain)[1:]))
				// A cursor ">" directly before an active-item bullet ("● Agent(...)")
				// indicates a focused active-items tray, not the prompt editor.
				if agyActiveItemBullet(plain) {
					return "", -1, false
				}
			}
			line := plain
			// Strip muted-gray (\x1b[90m) placeholders/ghost hints while keeping
			// agy's own scroll markers ("↑ N more lines" / "↓ N more lines").
			if !agyScrollMark.MatchString(plain) && strings.Contains(rows[i], "\x1b[90m") {
				cleaned := strings.TrimSpace(ansiSeq.ReplaceAllString(agyMutedSeg.ReplaceAllString(rows[i], ""), ""))
				if i == top+1 && (strings.HasPrefix(cleaned, ">") || strings.HasPrefix(cleaned, "❯") || strings.HasPrefix(cleaned, "›")) {
					cleaned = strings.TrimSpace(string([]rune(cleaned)[1:]))
				}
				line = cleaned
			}
			if line != "" {
				nonEmpty = true
			}
			body = append(body, line)
		}
		if !nonEmpty {
			return "", top, true
		}
		joined := strings.Join(body, "\n")
		if agyPlaceholderOnly(joined) {
			return "", top, true
		}
		return joined, top, true
	}
}

func AgyReady(pane string) bool {
	if agyPhase(pane) != "idle" || agyFooterWorking(pane) {
		return false
	}
	_, _, ok := agyComposerBox(pane)
	return ok
}

// agyBoxScrollMarks inspects the first and last interior rows of an agy
// composer box for agy 1.6's scroll indicators ("↑ N more lines" / "↓ N more lines").
func agyBoxScrollMarks(box string) (above, below int) {
	if box == "" {
		return 0, 0
	}
	rows := strings.Split(box, "\n")
	if m := agyScrollMark.FindStringSubmatch(strings.TrimSpace(rows[0])); m != nil && m[1] == "↑" {
		if n, err := strconv.Atoi(m[2]); err == nil && n > 0 {
			above = n
		}
	}
	if m := agyScrollMark.FindStringSubmatch(strings.TrimSpace(rows[len(rows)-1])); m != nil && m[1] == "↓" {
		if n, err := strconv.Atoi(m[2]); err == nil && n > 0 {
			below = n
		}
	}
	return above, below
}

func agyBoxScrolled(pane, box string) bool {
	if agyPhase(pane) == "" {
		return false
	}
	above, below := agyBoxScrollMarks(box)
	return above > 0 || below > 0
}

func agyPasteChip(pane string) bool {
	if agyPhase(pane) == "" {
		return false
	}
	box, _, ok := agyComposerBox(pane)
	return ok && agyChipLabel.MatchString(strings.TrimSpace(box))
}

// agyConsumeRow matches one visual composer row against remaining message text.
// Tabs in remaining match a run of 1..8 spaces (measured on agy 1.6.4, which
// renders \t as 4 spaces), and NBSP (\u00a0) matches a regular space, while
// literal ASCII spaces must still match strictly.
func agyConsumeRow(remaining, row string) (string, bool) {
	if strings.HasPrefix(remaining, row) {
		return strings.TrimLeftFunc(strings.TrimPrefix(remaining, row), unicode.IsSpace), true
	}
	if !strings.ContainsRune(remaining, '\t') && !strings.ContainsRune(remaining, '\u00a0') {
		return "", false
	}
	remRunes, rowRunes := []rune(remaining), []rune(row)
	ri, wi := 0, 0
	for wi < len(rowRunes) {
		if ri >= len(remRunes) {
			return "", false
		}
		if remRunes[ri] == '\t' {
			spaces := 0
			for wi < len(rowRunes) && rowRunes[wi] == ' ' && spaces < 8 {
				wi++
				spaces++
			}
			if spaces == 0 {
				return "", false
			}
			ri++
			continue
		}
		if remRunes[ri] == '\u00a0' && rowRunes[wi] == ' ' {
			ri++
			wi++
			continue
		}
		if remRunes[ri] != rowRunes[wi] {
			return "", false
		}
		ri++
		wi++
	}
	return strings.TrimLeftFunc(string(remRunes[ri:]), unicode.IsSpace), true
}

func isWideOrJoiner(r rune) bool {
	switch {
	case r == 0xFE0F || r == 0x200D:
		return true
	case r >= 0x1F000 && r <= 0x1FAFF:
		return true
	case r >= 0x2600 && r <= 0x27BF:
		return true
	case r == 0x203C || r == 0x2049: // double exclamation / interrobang (‼️ ⁉️)
		return true
	case r >= 0x1100 && r <= 0x11FF, r >= 0x2E80 && r <= 0xA4CF:
		return true
	case r >= 0xAC00 && r <= 0xD7A3, r >= 0xF900 && r <= 0xFAFF:
		return true
	}
	return false
}

func stripVariationSelectors(s string) string {
	return strings.Map(func(r rune) rune {
		if r == 0xFE0F || r == 0x200D {
			return -1
		}
		return r
	}, s)
}

func stripWideRunes(s string) string {
	return strings.Map(func(r rune) rune {
		if isWideOrJoiner(r) {
			return -1
		}
		return r
	}, s)
}

// agyHasLossyGlyphs reports whether text contains characters agy's terminal
// renderer may drop or shift column accounting on (emoji, variation selectors,
// CJK, or U+203C/U+2049 with variation selector — measured on agy 1.6.4 where
// "✍️" disappeared into spaces and "‼️" lost U+FE0F).
func agyHasLossyGlyphs(text string) bool {
	if hasWideRunes(text) {
		return true
	}
	for _, r := range text {
		if r == 0x203C || r == 0x2049 {
			return true
		}
	}
	return false
}

// agyWideRuneMatch accepts an agy render of a message carrying emoji/wide
// glyphs when every non-wide character still matches (never allowing extra
// user-appended text).
func agyWideRuneMatch(box, message string) bool {
	if !agyHasLossyGlyphs(message) {
		return false
	}
	got, want := stripSpace(box), stripSpace(message)
	if got == "" || want == "" {
		return false
	}
	if stripVariationSelectors(got) == stripVariationSelectors(want) {
		return true
	}
	gotPlain, wantPlain := stripWideRunes(got), stripWideRunes(want)
	if gotPlain != "" && gotPlain == wantPlain {
		return true
	}
	gRunes, wRunes := []rune(gotPlain), []rune(wantPlain)
	if len([]rune(got)) >= pasteRelatedMin && len(gRunes) <= len(wRunes) && relatedPaste(got, want) {
		// Allow a narrow wrap column-shift overwrite (1-4 chars) without
		// accepting appended user edits.
		if commonPrefix(gRunes, wRunes)+commonSuffix(gRunes, wRunes) >= len(gRunes)-4 {
			return true
		}
	}
	return false
}

// agyComposerTailMatches recognizes an agy scrolled composer viewport
// ("> ↑ K more lines" followed by the visible tail rows of message).
func agyComposerTailMatches(pane, message string, paneWidth int) bool {
	if agyPhase(pane) == "" {
		return false
	}
	box, _, ok := agyComposerBox(pane)
	if !ok || box == "" {
		return false
	}
	above, below := agyBoxScrollMarks(box)
	if above <= 0 || below > 0 {
		return false
	}
	rows := strings.Split(box, "\n")
	if len(rows) < 2 {
		return false
	}
	tailRows := rows[1:]
	// Drop any trailing blank lines only for measuring the visible tail text.
	tail := strings.TrimSpace(strings.Join(tailRows, "\n"))
	got, want := stripSpace(tail), stripSpace(message)
	if len([]rune(got)) < pasteRelatedMin || strings.HasPrefix(want, got) {
		return false
	}
	matched := strings.HasSuffix(want, got)
	if !matched && agyHasLossyGlyphs(message) {
		gotV, wantV := stripVariationSelectors(got), stripVariationSelectors(want)
		gotP, wantP := stripWideRunes(got), stripWideRunes(want)
		matched = (gotV != "" && strings.HasSuffix(wantV, gotV)) ||
			(gotP != "" && strings.HasSuffix(wantP, gotP))
	}
	if !matched {
		return false
	}
	if paneWidth > 0 {
		expectedRows, err := wrappedMessageRows(message, paneWidth)
		if err != nil || expectedRows <= len(tailRows) {
			return false
		}
	}
	return true
}

// Only visual row boundaries may split words or hide spaces. Preserve
// all interior spaces on each row, including those in pasted code.
func agyHoldsMessage(pane, message string) bool {
	return agyHoldsMessageAtWidth(pane, message, 0)
}

func agyHoldsMessageAtWidth(pane, message string, paneWidth int) bool {
	box, top, ok := agyComposerBox(pane)
	if !ok || box == "" || pasteChip(pane) {
		return false
	}
	if above, below := agyBoxScrollMarks(box); above > 0 || below > 0 {
		return agyComposerTailMatches(pane, message, paneWidth)
	}
	if composerBoxScrolled(pane, box, top) {
		return false
	}
	trimmedBox := strings.TrimRight(box, "\n")
	remaining := strings.TrimSpace(message)
	strictOK := true
	for _, row := range strings.Split(trimmedBox, "\n") {
		var ok bool
		remaining, ok = agyConsumeRow(remaining, row)
		if !ok {
			strictOK = false
			break
		}
	}
	if strictOK && remaining == "" {
		return true
	}
	return agyWideRuneMatch(trimmedBox, message)
}

// agyTrailingBlankRows returns how many trailing empty lines sit at the end of
// an agy composer box (e.g. when a paste-folded Enter inserted a literal
// newline instead of submitting).
func agyTrailingBlankRows(box string) int {
	if box == "" {
		return 0
	}
	rows := strings.Split(box, "\n")
	n := 0
	for i := len(rows) - 1; i >= 0 && rows[i] == ""; i-- {
		n++
	}
	return n
}

func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

// AgyChipFor reports whether an idle agy composer holds nothing but a single
// collapsed paste chip ("[Pasted text #N]", "[Pasted text #N +K lines]", or
// "[Pasted text #N K chars]") whose line or character count matches message.
func AgyChipFor(pane, message string) bool {
	if agyPhase(pane) != "idle" {
		return false
	}
	return agyHoldsChip(pane, message)
}

// agyHoldsChip reports whether an agy composer holds nothing but a single
// collapsed paste chip ("[Pasted text #N]", "[Pasted text #N +K lines]", or
// "[Pasted text #N K chars]") whose line or character count matches message.
func agyHoldsChip(pane, message string) bool {
	box, top, ok := agyComposerBox(pane)
	if !ok || box == "" || composerBoxScrolled(pane, box, top) {
		return false
	}
	match := agyChipLabel.FindStringSubmatch(strings.TrimSpace(box))
	if match == nil {
		return false
	}
	newlines := len(lineBreak.FindAllString(message, -1))
	if match[1] != "" {
		n, err := strconv.Atoi(match[1])
		if err != nil || n <= 0 {
			return false
		}
		// agy 1.5/1.6 counts total lines (line breaks + 1, e.g. 35 newlines -> "+36 lines");
		// also accept Claude-style line break count.
		return n == newlines || n == newlines+1
	}
	if match[2] != "" {
		n, err := strconv.Atoi(match[2])
		if err != nil || n <= 0 {
			return false
		}
		// agy 1.6 collapses single-line pastes >1000 chars into "[Pasted text #N K chars]".
		trimmed := strings.TrimRight(message, " ")
		return n == len([]rune(message)) || n == utf16Len(message) || n == len(message) ||
			(trimmed != message && (n == len([]rune(trimmed)) || n == utf16Len(trimmed) || n == len(trimmed)))
	}
	return newlines == 0
}

// agyWaitForPaste waits up to pasteFillAttempts settle windows for a freshly
// pasted message to become visible and settle in an agy composer. Unlike the
// old loop that broke as soon as box != "", this keeps waiting while the paste
// is still arriving (prefix) or during a staged render (one extra look before
// concluding damage, matching Claude's checkPaste).
func (c *Client) agyWaitForPaste(ctx context.Context, session, message string, paneWidth int, sameProcess func() bool) (pane string, ok, sawText bool) {
	for attempt := 0; attempt <= pasteFillAttempts; attempt++ {
		c.Sleep(composerSettleWindow)
		pane, ok = c.composerStable(ctx, session)
		if !ok || paneDialog(pane) || Busy(pane) || !sameProcess() {
			return pane, ok, sawText
		}
		if !AgyReady(pane) {
			// Transient redraw frame (e.g. footer repainting): keep waiting.
			continue
		}
		if agyHoldsMessageAtWidth(pane, message, paneWidth) || agyHoldsChip(pane, message) {
			return pane, true, true
		}
		box, _, readable := agyComposerBox(pane)
		if !readable || box == "" {
			continue
		}
		sawText = true
		got, want := stripSpace(box), stripSpace(message)
		if strings.HasPrefix(want, got) || attempt == 0 {
			continue
		}
		return pane, true, true
	}
	return pane, ok, sawText
}

// agyRecoverTrailingNewlines mirrors recoverTrailingNewlines for agy: if a
// paste-folded Enter inserted literal trailing blank lines instead of
// submitting, erase only those blank lines with BSpace and re-verify exact
// ownership before allowing one final Enter.
func (c *Client) agyRecoverTrailingNewlines(ctx context.Context, target, session, message string, paneWidth, count int, sameProcess func() bool) bool {
	for i := 0; i < count; i++ {
		_, _ = c.run(ctx, nil, "send-keys", "-t", target, "BSpace")
		c.Sleep(submitBackspaceDelay)
	}
	pane, ok := c.composerStable(ctx, session)
	if !ok || !AgyReady(pane) || paneDialog(pane) || Busy(pane) || !sameProcess() {
		return false
	}
	box, _, readable := agyComposerBox(pane)
	return readable && agyTrailingBlankRows(box) == 0 && agyHoldsMessageAtWidth(pane, message, paneWidth)
}

// sendAgy owns only the paste made here, while the same agy process holds our
// exact text (verbatim, scrolled tail, wide-rune equivalent, or matching paste
// chip) in an idle editor. It mirrors Claude's battle-tested reliability path:
// bounded fill/staged-render wait, one-time repair of our own torn paste before
// Enter, guarded Enter retries with trailing-newline BSpace recovery, and a
// quiet settle window for late TUI repaints.
func (c *Client) sendAgy(ctx context.Context, session, message string) error {
	proc, err := c.PaneProcess(ctx, session)
	if err != nil || proc.Command != "agy" || proc.PID <= 0 {
		return ErrNotAgent
	}
	sameProcess := func() bool {
		current, err := c.PaneProcess(ctx, session)
		return err == nil && current.Command == "agy" && current.PID == proc.PID
	}
	pane, err := c.CaptureAnsi(ctx, session)
	if err != nil {
		return err
	}
	if agyPhase(pane) == "working" || (agyPhase(pane) == "idle" && agyFooterWorking(pane)) {
		return ErrBusy
	}
	if !AgyReady(pane) {
		return ErrDialog
	}
	ready, err := c.readyToSend(ctx, session, pane, false)
	if err != nil {
		return err
	}
	if !ready {
		return ErrTyping
	}
	if !sameProcess() {
		return ErrNotAgent
	}
	paneWidth, _ := c.paneWidth(ctx, session)
	target := "=" + session + ":"
	if err := c.inject(ctx, target, message); err != nil {
		return fmt.Errorf("%w: agy paste: %v", ErrUnverified, err)
	}
	pane, ok, sawText := c.agyWaitForPaste(ctx, session, message, paneWidth, sameProcess)
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnverified, UnverifiedClientActive)
	}
	if !sameProcess() || paneDialog(pane) || Busy(pane) || !AgyReady(pane) {
		return fmt.Errorf("%w: %s", ErrUnverified, UnverifiedComposerOwnership)
	}
	if !sawText && ComposerEmpty(pane) {
		return ErrPasteNotVisible
	}
	if !agyHoldsMessageAtWidth(pane, message, paneWidth) && !agyHoldsChip(pane, message) {
		// One-time repair of our own provably torn paste before any Enter was
		// pressed (matching Claude's checkPaste). Never touches foreign drafts,
		// user-appended text, or short ambiguous fragments.
		if DamagedPaste(pane, []string{message}) {
			if err := c.clearWithCtrlU(ctx, session, []string{message}); err != nil {
				return fmt.Errorf("mangled-paste repair stopped: %w", err)
			}
			if !sameProcess() {
				return fmt.Errorf("%w: %s", ErrUnverified, UnverifiedComposerOwnership)
			}
			if err := c.inject(ctx, target, message); err != nil {
				return fmt.Errorf("%w: agy paste: %v", ErrUnverified, err)
			}
			pane, ok, sawText = c.agyWaitForPaste(ctx, session, message, paneWidth, sameProcess)
			if !ok {
				return fmt.Errorf("%w: %s", ErrUnverified, UnverifiedClientActive)
			}
			if !sameProcess() || paneDialog(pane) || Busy(pane) || !AgyReady(pane) {
				return fmt.Errorf("%w: %s", ErrUnverified, UnverifiedComposerOwnership)
			}
			if !sawText && ComposerEmpty(pane) {
				return ErrPasteNotVisible
			}
			if !agyHoldsMessageAtWidth(pane, message, paneWidth) && !agyHoldsChip(pane, message) {
				if DamagedPaste(pane, []string{message}) {
					if err := c.clearWithCtrlU(ctx, session, []string{message}); err != nil {
						return fmt.Errorf("mangled-paste repair stopped: %w", err)
					}
					if cleared, stable := c.composerStable(ctx, session); stable {
						pane = cleared
					}
				}
				return c.provenFailure(ctx, session, pane, composerBrokenReason)
			}
		} else {
			return fmt.Errorf("%w: %s", ErrUnverified, UnverifiedComposerOwnership)
		}
	}

	// Submit with guarded Enter retries (like Claude's submit), never repasting.
	for attempt := 0; attempt <= submitRetries; attempt++ {
		if attempt > 0 {
			// Only retry Enter while the same idle process still holds our exact
			// unsubmitted message (or matching chip). If it already switched to
			// working or changed, stop pressing keys and let settle/witness decide.
			if !AgyReady(pane) || paneDialog(pane) || Busy(pane) || !sameProcess() {
				break
			}
			holdsMsg := agyHoldsMessageAtWidth(pane, message, paneWidth)
			holdsChip := agyHoldsChip(pane, message)
			if !holdsMsg && !holdsChip {
				return fmt.Errorf("%w: %s", ErrUnverified, UnverifiedSubmitUnconfirmed)
			}
			if holdsMsg {
				box, _, _ := agyComposerBox(pane)
				if blank := agyTrailingBlankRows(box); blank > 0 && !strings.HasSuffix(message, "\n") {
					if blank > submitBackspaceMax {
						return fmt.Errorf("%w: %s", ErrUnverified, UnverifiedSubmitUnconfirmed)
					}
					if c.agyRecoverTrailingNewlines(ctx, target, session, message, paneWidth, blank, sameProcess) {
						_, _ = c.run(ctx, nil, "send-keys", "-t", target, "Enter")
					}
					return fmt.Errorf("%w: %s", ErrUnverified, UnverifiedSubmitUnconfirmed)
				}
			}
		}
		if _, err := c.run(ctx, nil, "send-keys", "-t", target, "Enter"); err != nil {
			return fmt.Errorf("%w: agy submit: %v", ErrUnverified, err)
		}
		// Give agy two verify windows (600ms) after each Enter to clear before
		// deciding to press Enter again, so ordinary redraws never get an extra key.
		for wait := 0; wait < 2; wait++ {
			c.Sleep(submitVerifyWindow)
			pane, ok = c.composerStable(ctx, session)
			if !ok || !sameProcess() || paneDialog(pane) {
				return fmt.Errorf("%w: %s", ErrUnverified, UnverifiedSubmitUnconfirmed)
			}
			box, _, readable := agyComposerBox(pane)
			if readable && box == "" {
				return nil
			}
			if !AgyReady(pane) || Busy(pane) {
				break
			}
		}
	}
	// Watch up to submitSettleWindow (3s) without extra keys for a late repaint.
	for waited := time.Duration(0); waited < submitSettleWindow; waited += submitVerifyWindow {
		c.Sleep(submitVerifyWindow)
		pane, ok = c.composerStable(ctx, session)
		if !ok || !sameProcess() || paneDialog(pane) {
			return fmt.Errorf("%w: %s", ErrUnverified, UnverifiedSubmitUnconfirmed)
		}
		box, _, readable := agyComposerBox(pane)
		if readable && box == "" {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrUnverified, UnverifiedSubmitUnconfirmed)
}
