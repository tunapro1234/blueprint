package tmux

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var agyChipLabel = regexp.MustCompile(`^\[Pastedtext#\d+(?:\+(\d+)lines?)?\]$`)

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
	for i := len(rows) - 2; i >= 0 && i >= len(rows)-5; i-- {
		raw := strings.TrimSpace(ansiSeq.ReplaceAllString(rows[i], ""))
		if isComposerBorder(raw) && len([]rune(raw)) >= 12 {
			bottom = i
			break
		}
		lower := strings.ToLower(raw)
		if strings.Contains(lower, "enter to") || strings.Contains(lower, "approve") || strings.Contains(lower, "allow once") {
			return "", -1, false
		}
		// While agy is generating a turn right after submit, its normal footer
		// switches from "? for shortcuts" to "esc to cancel" (optionally
		// prefixed by "-- INSERT --"). Allow only that working footer so
		// post-submit verification can confirm the composer cleared, while
		// idle/blocked dialogs mentioning Esc stay rejected.
		workingCancel := phase == "working" && (strings.HasPrefix(lower, "esc to cancel") || strings.HasPrefix(lower, "-- insert -- esc to cancel"))
		if strings.Contains(lower, "esc") && !workingCancel {
			return "", -1, false
		}
		if raw != "" && !strings.HasPrefix(raw, "? for shortcuts") && !strings.Contains(raw, " · ") && !workingCancel {
			return "", -1, false
		}
	}
	for top := bottom - 2; top >= 0 && bottom-top <= composerBoxMaxRows; top-- {
		border := strings.TrimSpace(ansiSeq.ReplaceAllString(rows[top], ""))
		if !isComposerBorder(border) {
			continue
		}
		if border != strings.TrimSpace(ansiSeq.ReplaceAllString(rows[bottom], "")) {
			return "", -1, false
		}
		body := make([]string, 0, bottom-top)
		for i := top + 1; i < bottom; i++ {
			line := strings.TrimSpace(ansiSeq.ReplaceAllString(rows[i], ""))
			if i == top+1 {
				if !strings.HasPrefix(line, ">") && !strings.HasPrefix(line, "❯") && !strings.HasPrefix(line, "›") {
					return "", -1, false
				}
				line = strings.TrimSpace(string([]rune(line)[1:]))
			}
			body = append(body, line)
		}
		return strings.TrimSpace(strings.Join(body, "\n")), top, true
	}
	return "", -1, false
}

func AgyReady(pane string) bool {
	if agyPhase(pane) != "idle" {
		return false
	}
	_, _, ok := agyComposerBox(pane)
	return ok
}

// Only visual row boundaries may split words or hide spaces. Preserve
// all interior spaces on each row, including those in pasted code.
func agyHoldsMessage(pane, message string) bool {
	box, top, ok := agyComposerBox(pane)
	if !ok || box == "" || pasteChip(pane) || composerBoxScrolled(pane, box, top) {
		return false
	}
	remaining := strings.TrimSpace(message)
	for _, row := range strings.Split(box, "\n") {
		if !strings.HasPrefix(remaining, row) {
			return false
		}
		remaining = strings.TrimLeft(strings.TrimPrefix(remaining, row), " \r\n\t")
	}
	return remaining == ""
}

// agyHoldsChip reports whether an agy composer holds nothing but a single
// collapsed paste chip ("[Pasted text #N]" or "[Pasted text #N +K lines]")
// whose line count matches message. Only consulted immediately after sendAgy
// pasted into a verified-empty composer with no client activity.
func agyHoldsChip(pane, message string) bool {
	box, top, ok := agyComposerBox(pane)
	if !ok || box == "" || composerBoxScrolled(pane, box, top) {
		return false
	}
	match := agyChipLabel.FindStringSubmatch(stripSpace(box))
	if match == nil {
		return false
	}
	newlines := len(lineBreak.FindAllString(message, -1))
	if match[1] == "" {
		return newlines == 0
	}
	n, err := strconv.Atoi(match[1])
	if err != nil || n <= 0 {
		return false
	}
	// agy 1.5.x counts total lines (line breaks + 1, e.g. 35 newlines -> "+36 lines");
	// also accept Claude-style line break count.
	return n == newlines || n == newlines+1
}

// sendAgy only owns the paste made here, and only while the same process
// shows that exact input (or its matching collapsed paste chip) in an idle
// editor. Once paste was attempted there is no safe retry or automatic cleanup
// without a transcript witness.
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
	if agyPhase(pane) == "working" {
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
	target := "=" + session + ":"
	if err := c.inject(ctx, target, message); err != nil {
		return fmt.Errorf("%w: agy paste: %v", ErrUnverified, err)
	}
	var ok bool
	for attempt := 0; attempt <= pasteFillAttempts; attempt++ {
		c.Sleep(composerSettleWindow)
		pane, ok = c.composerStable(ctx, session)
		if !ok || !AgyReady(pane) || paneDialog(pane) || Busy(pane) || !sameProcess() {
			break
		}
		box, _, readable := agyComposerBox(pane)
		if !readable || box != "" {
			break
		}
	}
	if !ok || !AgyReady(pane) || paneDialog(pane) || Busy(pane) || (!agyHoldsMessage(pane, message) && !agyHoldsChip(pane, message)) || !sameProcess() {
		return fmt.Errorf("%w: %s", ErrUnverified, UnverifiedComposerOwnership)
	}
	if _, err := c.run(ctx, nil, "send-keys", "-t", target, "Enter"); err != nil {
		return fmt.Errorf("%w: agy submit: %v", ErrUnverified, err)
	}
	// A delayed redraw warrants another read, never a second Enter.
	for attempt := 0; attempt <= submitRetries; attempt++ {
		c.Sleep(submitVerifyWindow)
		pane, ok = c.composerStable(ctx, session)
		if !ok || !sameProcess() || paneDialog(pane) {
			break
		}
		box, _, readable := agyComposerBox(pane)
		if readable && box == "" {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrUnverified, UnverifiedSubmitUnconfirmed)
}
