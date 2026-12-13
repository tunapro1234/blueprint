package tmux

import (
	"context"
	"strings"
	"testing"
)

const agyID = "12345678-1234-1234-1234-123456789abc"

func TestAgyOpen(t *testing.T) {
	for _, tc := range []struct {
		opts        OpenOptions
		want, avoid string
	}{
		{OpenOptions{Agy: true, Args: []string{"--model", "native model"}}, "'--model' 'native model' --prompt-interactive", "--conversation"},
		{OpenOptions{Agy: true, NoPrompt: true}, "command agy", "--prompt-interactive"},
		{OpenOptions{Agy: true, Resume: true, ResumeID: agyID}, "--conversation '" + agyID + "'", "--prompt-interactive"},
	} {
		h := &openHarness{paneCommand: "zsh", capture: "Welcome to the Antigravity CLI. You are currently not signed in.\nSelect login method:\n> 1. Continue with Google\nbp agy · blocked"}
		c := openClient(h)
		prev := c.exec
		c.exec = func(ctx context.Context, b []byte, args ...string) ([]byte, error) {
			if args[0] == "display-message" && args[len(args)-1] == "#{pane_current_command}" {
				return []byte("agy"), nil
			}
			return prev(ctx, b, args...)
		}
		if err := c.Open(context.Background(), "lab-test", "/tmp", tc.opts, nil); err != nil {
			t.Fatal(err)
		}
		cmd := strings.Join(h.mutations, "\n")
		if !strings.Contains(cmd, tc.want) || strings.Contains(cmd, tc.avoid) || strings.Contains(cmd, "--dangerously") || !strings.Contains(cmd, "command agy") {
			t.Fatal(cmd)
		}
		count := len(h.mutations)
		if err := c.SendForce(context.Background(), "lab-test", "hello"); err == nil || len(h.mutations) != count {
			t.Fatal("login picker was not protected", err, h.mutations)
		}
	}
}

func TestAgyGuards(t *testing.T) {
	for _, opts := range []OpenOptions{{Agy: true, Codex: true}, {Agy: true, Resume: true}, {Agy: true, Args: []string{"--continue"}}, {Agy: true, Args: []string{"--conversation=" + agyID}}, {Agy: true, Args: []string{"--model"}}, {Agy: true, Args: []string{"--print=ask"}}} {
		if opts.Validate() == nil {
			t.Fatalf("accepted %+v", opts)
		}
	}
	idle := "Antigravity CLI\nready\n────────────────────\n> \n────────────────────\n? for shortcuts\nbp agy · idle\n"
	draft := strings.Replace(idle, "> ", "> half written\nsecond line", 1)
	if !IsAgentPane("agy", idle) || !AgyReady(idle) || Typing(idle) || !Typing(draft) || !ExactText(draft, "half written\nsecond line") {
		t.Fatal("editor state")
	}
	if !Busy(strings.Replace(idle, "idle", "working", 1)) || !Dialog(strings.Replace(idle, "idle", "blocked", 1)) {
		t.Fatal("busy or blocked state")
	}
	for _, s := range []string{"", "> \nbp agy · idle", "Select login method:\n" + idle, idle + "Allow?", strings.Replace(idle, "> ", "! ", 1), "bp agy · idle\n$ ls", strings.Replace(idle, "idle", "working", 1)} {
		if AgyReady(s) {
			t.Fatalf("unsafe editor: %q", s)
		}
	}
}
