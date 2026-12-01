package tmux

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// shortPane drops what a short pane cannot show under a composer box: the
// status rows, and with cut the bottom border as well.
func shortPane(pane string, cut bool) string {
	var out []string
	for _, line := range strings.Split(pane, "\n") {
		if line == boxStatus || line == boxChip || cut && line == boxBorderBottom {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// 2026-12-01, omega-model on a 76x13 pane: the box of a pasted message lost
// its status row, bp read the composer as empty, pressed no Enter and pasted
// the next two messages onto it. The box must read without its footer.
func TestShortPaneBoxWithoutFooterIsRead(t *testing.T) {
	two := shortPane(claudePane("❯ first row of a message", "  second row"), false)
	if box, _, ok := claudeComposerBoxAt(two); !ok || !strings.Contains(box, "second row") {
		t.Fatalf("footerless box not read (%q %v):\n%s", box, ok, two)
	}
	if !Typing(two) || ComposerEmpty(two) {
		t.Fatal("a footerless box holding text was taken for an empty composer")
	}
	if got := ComposerContentBlockReason(two, nil); !strings.HasPrefix(got, BlockedByForeignText) {
		t.Fatalf("reason %q", got)
	}
	marked := strings.Replace(two, boxBorderTop, markedBorder("↑", 3), 1)
	marked = strings.Replace(marked, "❯ first row", "  first row", 1)
	if _, _, ok := claudeComposerBoxAt(marked); !ok || !Typing(marked) {
		t.Fatal("footerless marked box not read")
	}
}

// A box with its bottom border cut off cannot be read: never empty, never
// other text, and no paste goes onto it.
func TestCutComposerIsNeverEmpty(t *testing.T) {
	cut := shortPane(claudePane("❯ first row of a message", "  second row"), true)
	if !claudeComposerCut(cut) || !Typing(cut) || ComposerEmpty(cut) {
		t.Fatalf("cut box taken for empty:\n%s", cut)
	}
	if got := ComposerContentBlockReason(cut, nil); got != BlockedByCutComposer {
		t.Fatalf("reason %q", got)
	}
	if got := classifyComposerAtWidth(cut, markerMessage, 76); got != composerMine {
		t.Fatalf("classify = %v, want composerMine (no proof either way)", got)
	}
	marked := strings.Replace(cut, boxBorderTop, markedBorder("↑", 2), 1)
	marked = strings.Replace(marked, "❯ first row", "  first row", 1)
	if !claudeComposerCut(marked) {
		t.Fatal("cut marked box not recognised")
	}
	// Ordinary panes are never "cut".
	for _, pane := range []string{claudePane(emptyRow), claudePane("❯ hello"), shortPane(claudePane("❯ a", "  b"), false)} {
		if claudeComposerCut(pane) {
			t.Fatalf("an intact pane read as cut:\n%s", pane)
		}
	}
	terminal := &claudeViewportTerminal{width: 76, visibleRows: 3, marker: true, cut: true, composer: markerMessage}
	err := terminal.client().Send(context.Background(), "target", "[ops] the next message")
	if !errors.Is(err, ErrTyping) || terminal.pastes != 0 || len(terminal.keys) != 0 {
		t.Fatalf("Send onto a cut box: err=%v pastes=%d keys=%v", err, terminal.pastes, terminal.keys)
	}
}

// The omega-model delivery end to end on a 76x13 pane: one paste, one Enter.
func TestShortPaneMessageDeliversOnce(t *testing.T) {
	terminal := &claudeViewportTerminal{width: 76, visibleRows: 3, marker: true, short: true}
	if err := terminal.client().Send(context.Background(), "target", markerMessage); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if terminal.pastes != 1 || countClaudeEnter(terminal.keys) != 1 || len(terminal.submitted) != 1 || terminal.submitted[0] != markerMessage {
		t.Fatalf("pastes=%d keys=%v submitted=%q", terminal.pastes, terminal.keys, terminal.submitted)
	}
	// A second message waits behind a footerless box holding the first.
	terminal = &claudeViewportTerminal{width: 76, visibleRows: 3, marker: true, short: true, composer: markerMessage}
	if err := terminal.client().Send(context.Background(), "target", "[ops] the next message"); err == nil || terminal.pastes != 0 {
		t.Fatalf("pasted onto a held box: err=%v pastes=%d", err, terminal.pastes)
	}
}

// A paste into a box that then cannot be read presses no Enter, and the error
// says so instead of claiming an unconfirmed submission.
func TestCutComposerAfterPastePressesNoEnter(t *testing.T) {
	terminal := &claudeViewportTerminal{width: 76, visibleRows: 3, marker: true, cut: true}
	err := terminal.client().Send(context.Background(), "target", markerMessage)
	if !errors.Is(err, ErrUnverified) || countClaudeEnter(terminal.keys) != 0 || terminal.pastes != 1 {
		t.Fatalf("err=%v pastes=%d keys=%v", err, terminal.pastes, terminal.keys)
	}
	if strings.Contains(err.Error(), UnverifiedSubmitUnconfirmed) {
		t.Fatalf("cause %q claims a submission", err)
	}
}
