package tmux

import (
	"strings"
	"testing"
)

// Captured from a fresh Claude Code 2.1.334 launch on an account that had
// not seen the notice yet (2026-12-02).
const autocompactNotice = ` ▐▛███▜▌   Claude Code v2.1.334
▝▜█████▛▘  Haiku 5.5 · Claude Team
  ▘▘ ▝▝    /work/lab
⚠ CLAUDE_CODE_EVEN_MORE_DANGEROUSLY_SKIP_PERMISSIONS is set, so dangerous rm commands can run without a prompt in bypass permissions mode once managed settings and plugin hooks have loaded.
⚠ Your login expires in 2 days · run /login to renew
────────────────────────────────────────────────────────────────────────────────
  Autocompact now defaults to 400k tokens
  Auto will now compact near 400k tokens instead of 1M. Quality should stay the same for most tasks at lower usage and cost, especially on long sessions. You can change your model's compaction
  threshold at any time with /autocompact.

  ❯ Apply (all models)
    Apply (Haiku 5.5 only)
    Keep 300k

  Enter to confirm · Esc to close

`

func TestClaudeChoiceScreenRecognizesAutocompactNotice(t *testing.T) {
	title, ok := ClaudeChoiceScreen(autocompactNotice)
	if !ok || title != "Autocompact now defaults to 400k tokens" {
		t.Fatalf("title %q ok %v", title, ok)
	}
	if !Dialog(autocompactNotice) {
		t.Fatal("the notice does not block delivery")
	}
	if got := launchWait(autocompactNotice); !strings.Contains(got, "Autocompact now defaults to 400k tokens") {
		t.Fatalf("launch wait %q", got)
	}
	// Its "bypass permissions" banner text is not an idle composer.
	if ClaudeEmptyComposer(autocompactNotice) {
		t.Fatal("the notice reads as an empty composer")
	}
}

func TestClaudeChoiceScreenIgnoresComposerAndTranscript(t *testing.T) {
	for name, pane := range map[string]string{
		"composer": "● done\n────────\n❯ \n────────\n  -- INSERT -- ⏵⏵ bypass permissions on (shift+tab to cycle)\n",
		// The notice's words in the conversation above an idle composer.
		"quoted": "  ❯ Apply (all models)\n  Enter to confirm · Esc to close\n────────\n❯ \n────────\n  ⏵⏵ bypass permissions on\n",
		// No option cursor: a footer alone is not a choice.
		"no cursor": "────────\n  Something happened\n  Enter to confirm · Esc to close\n",
		// Footer not the last row.
		"footer above": "────────\n  Title\n  ❯ Yes\n  Enter to confirm · Esc to close\n  more text\n",
	} {
		if title, ok := ClaudeChoiceScreen(pane); ok {
			t.Errorf("%s: read as a choice screen %q", name, title)
		}
	}
}
