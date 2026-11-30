package tmux

import (
	"context"
	"strconv"
	"strings"
	"testing"
)

// markedBorder is a composer border as Claude Code 2.1.33x draws it over a
// clipped view: "─── ↑ 7 more ───…── agent ─".
func markedBorder(arrow string, hidden int) string {
	return "─── " + arrow + " " + strconv.Itoa(hidden) + " more " + strings.Repeat("─", 40) + " agent ─"
}

// markerMessage is one long paragraph, like the 712-character request that
// hit this on 2026-11-30: no newline for the short-first-line rule to use.
var markerMessage = "[ops] two requests for the course site (the owner asked: record what visitors do and where they click, " +
	"and let an agent check the written answers). (1) web server: under the course host, location /api/ goes to a local " +
	"collector on port 8501 (POST and GET, body limit 64k, a rate limit as you see fit; every other path stays as it is). " +
	"The port is from the course range and is written in the ports list. (2) service: when the collector is ready I will " +
	"leave its unit file next to it, installing it is yours; I will write again when it is ready. For now only (1) is " +
	"enough, until the service is up it answers 502, that is fine. Also thanks for the speech permission; it ends at " +
	"00:48, and I will ask for an extension if the speech work does not finish tonight."

// A 79x18 pane shows the last 4 rows of the paste under a marked border. The
// box must read as our own clipped paste, never as other text.
func TestClaudeMarkedViewportIsOurTail(t *testing.T) {
	width := 79
	rows := composerRows(markerMessage, composerContentWidth(width))
	if len(rows) < 8 {
		t.Fatalf("fixture wraps to %d rows, want a clipped viewport", len(rows))
	}
	visible := make([]string, 0, 4)
	for _, row := range rows[len(rows)-4:] {
		visible = append(visible, "  "+strings.TrimSuffix(row, "\n"))
	}
	// The transcript above holds a ❯ line of its own: the reader must not take
	// it for the composer.
	pane := strings.Replace(claudePane(visible...), boxBorderTop, markedBorder("↑", len(rows)-4), 1)
	pane = "❯ did the message arrive\n\n" + pane
	if _, _, ok := claudeComposerBoxAt(pane); !ok {
		t.Fatalf("marked box not read:\n%s", pane)
	}
	if _, ok := composerJudgeText(pane); ok {
		t.Fatal("a marked view counted as a complete composer")
	}
	if !claudeComposerTailMatches(pane, markerMessage, width) {
		t.Fatal("tail of our own paste not recognised")
	}
	if got := classifyComposerAtWidth(pane, markerMessage, width); got != composerMine {
		t.Fatalf("classify = %v, want composerMine", got)
	}
	if got := testClient(&sendHarness{}).pasteIntegrity(pane, markerMessage, width); got != pasteIntact {
		t.Fatalf("pasteIntegrity = %v, want pasteIntact", got)
	}
	if _, ours := StuckPaste(pane, []string{markerMessage}); !ours {
		t.Fatal("the gate would call our own clipped paste foreign")
	}
	if DamagedPaste(pane, []string{markerMessage}) || ExactPaste(pane, []string{markerMessage}) {
		t.Fatal("a partial view gave a damaged or exact verdict")
	}
}

// What a marked view shows, when it is not our tail, proves nothing: it is
// never "other text" (proof of non-delivery) nor damage to repair.
func TestClaudeMarkedViewportIsNeverProofOfOtherText(t *testing.T) {
	width := 79
	rows := composerRows(markerMessage, composerContentWidth(width))
	middle := make([]string, 0, 4)
	for _, row := range rows[2:6] {
		middle = append(middle, "  "+strings.TrimSuffix(row, "\n"))
	}
	for _, arrow := range []string{"↑", "↓"} {
		pane := strings.Replace(claudePane(middle...), boxBorderTop, markedBorder(arrow, 3), 1)
		if got := classifyComposerAtWidth(pane, markerMessage, width); got == composerOther {
			t.Fatalf("%s: a partial view was called other text", arrow)
		}
		if got := testClient(&sendHarness{}).pasteIntegrity(pane, markerMessage, width); got != pasteUnreadable {
			t.Fatalf("%s: pasteIntegrity = %v, want pasteUnreadable", arrow, got)
		}
	}
	foreign := strings.Replace(claudePane("  someone else's long draft that has nothing to do with it"), boxBorderTop, markedBorder("↑", 5), 1)
	if got := classifyComposerAtWidth(foreign, markerMessage, width); got == composerOther {
		t.Fatal("a partial view of a draft was called proof that the paste never entered")
	}
}

// The 2026-11-30 delivery end to end: one paste, one Enter, the whole message.
func TestClaudeMarkedClippedMessageDeliversOnce(t *testing.T) {
	terminal := &claudeViewportTerminal{width: 79, visibleRows: 4, marker: true}
	if err := terminal.client().Send(context.Background(), "target", markerMessage); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if terminal.pastes != 1 || countClaudeEnter(terminal.keys) != 1 {
		t.Fatalf("pastes=%d Enter=%d keys=%v, want one paste and one Enter", terminal.pastes, countClaudeEnter(terminal.keys), terminal.keys)
	}
	if len(terminal.submitted) != 1 || terminal.submitted[0] != markerMessage {
		t.Fatalf("submitted = %q, want one complete message", terminal.submitted)
	}
}
