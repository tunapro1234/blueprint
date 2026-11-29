package tmux

import "testing"

func TestLoginExpiredReadsTheNewestReply(t *testing.T) {
	const box = "────────────────────────────────────────\n❯ \n────────────────────────────────────────\n  -- INSERT -- ⏵⏵ bypass permissions on (shift+tab to cycle)\n"
	cases := []struct {
		name string
		pane string
		want bool
	}{
		{"banner is the newest reply", "● Background command \"build\" completed (exit code 0)\n\n● Login expired · Please run /login\n\n✻ Churned for 0s · done 8:13 AM\n\n" + box, true},
		{"coloured banner", "\x1b[31m●\x1b[39m Login expired · Please run /login\n\n" + box, true},
		{"scheduled tasks keep failing", "✻ Running scheduled task (Nov 29 8:43am)\n\n● Login expired · Please run /login\n\n✻ Running scheduled task (Nov 29 9:13am)\n\n● Login expired · Please run /login\n\n" + box, true},
		{"answered since", "● Login expired · Please run /login\n\n❯ the login was renewed, carry on\n\n  Ran 3 shell commands\n\n● Done.\n\n" + box, false},
		{"message after it, no answer yet", "● Login expired · Please run /login\n\n❯ the login was renewed, carry on\n\n✻ Thinking…\n\n" + box, false},
		{"quoted in prose", "● The banner \"Login expired · Please run /login\" came from the cleared token.\n\n" + box, false},
		{"bullet with more text", "● Login expired · Please run /login to continue the plan\n\n" + box, false},
		{"no composer", "● Login expired · Please run /login\n", false},
		{"healthy", "● All checks passed.\n\n" + box, false},
	}
	for _, c := range cases {
		if got := LoginExpired(c.pane); got != c.want {
			t.Errorf("%s: LoginExpired = %v, want %v", c.name, got, c.want)
		}
	}
}
