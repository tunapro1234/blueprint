package book

import (
	"context"
	"strings"
	"testing"

	bptmux "blueprint/internal/tmux"
)

// A Claude start-up choice screen blocks delivery and names itself in the
// runtime reason, which bp status and the queue show.
func TestClaudeChoiceScreenBlocksWithItsTitle(t *testing.T) {
	pane := "⚠ CLAUDE_CODE_EVEN_MORE_DANGEROUSLY_SKIP_PERMISSIONS is set ... in bypass permissions mode once managed settings have loaded.\n" +
		"────────────────────────────────────────\n" +
		"  Autocompact now defaults to 400k tokens\n" +
		"  Auto will now compact near 400k tokens instead of 1M.\n" +
		"  ❯ Apply (all models)\n" +
		"    Apply (Haiku 5.5 only)\n" +
		"    Keep 300k\n" +
		"  Enter to confirm · Esc to close\n"
	state, _ := ObservedRuntimeState(context.Background(), Agent{Name: "lab", Folder: t.TempDir()}, bptmux.PaneProcess{PID: 1 << 30, Command: "claude"}, pane, nil)
	a := state.Activity
	if a.State != "blocked" || !a.DeliveryBlocked || !strings.HasPrefix(a.Reason, bptmux.BlockedByClaudeChoice) || !strings.Contains(a.Reason, "(Autocompact now defaults to 400k tokens)") {
		t.Fatalf("activity %+v", a)
	}
}
