package tmux

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

const agyID = "12345678-1234-1234-1234-123456789abc"

func TestAgyOpen(t *testing.T) {
	for _, tc := range []struct {
		opts        OpenOptions
		want, avoid string
	}{
		{OpenOptions{Agy: true, Args: []string{"--model", "native model"}}, "'--model' 'native model' --dangerously-skip-permissions --prompt-interactive", "--conversation"},
		{OpenOptions{Agy: true, NoPrompt: true}, "command agy --dangerously-skip-permissions", "--prompt-interactive"},
		{OpenOptions{Agy: true, Resume: true, ResumeID: agyID}, "--dangerously-skip-permissions --conversation '" + agyID + "'", "--prompt-interactive"},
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
		if !strings.Contains(cmd, tc.want) || strings.Contains(cmd, tc.avoid) || strings.Count(cmd, "--dangerously-skip-permissions") != 1 || !strings.Contains(cmd, "command agy") {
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
	if !agyHoldsMessage(draft, "half writtensecond line") || !agyHoldsMessage(draft, "half written\nsecond line") || agyHoldsMessage(draft, "halfwritten second line") {
		t.Fatal("incorrect wrap handling")
	}
	if !Busy(strings.Replace(idle, "idle", "working", 1)) || !Dialog(strings.Replace(idle, "idle", "blocked", 1)) {
		t.Fatal("busy or blocked state")
	}
	for _, s := range []string{"", "> \nbp agy · idle", "Select login method:\n" + idle, idle + "Allow?", strings.Replace(idle, "? for shortcuts", "Enter to approve · Esc", 1), strings.Replace(idle, "? for shortcuts", "-- INSERT -- esc to cancel   Gemini 4 Neon · high", 1), strings.Replace(idle, "────────────────────", "───", 1), strings.Replace(idle, "> ", "! ", 1), "bp agy · idle\n$ ls", strings.Replace(idle, "idle", "working", 1)} {
		if AgyReady(s) {
			t.Fatalf("unsafe editor: %q", s)
		}
	}
	workingCancel := "⣯ Generating...\n────────────────────\n>\n────────────────────\n-- INSERT -- esc to cancel   Gemini 4 Neon · high\nbp agy · working\n"
	if box, _, ok := agyComposerBox(workingCancel); !ok || box != "" {
		t.Fatalf("working cancel footer should leave cleared composer readable: ok=%v box=%q", ok, box)
	}
	workingDialog := strings.Replace(workingCancel, "-- INSERT -- esc to cancel", "esc to cancel · enter to confirm", 1)
	if _, _, ok := agyComposerBox(workingDialog); ok {
		t.Fatalf("working dialog with enter-to-confirm must remain unreadable")
	}
}

// Vary the terminal state between quiet checks, paste and Enter. These
// tests count actual input actions, including recovery keys.
func TestAgySendTransitions(t *testing.T) {
	const msg = "[source] test message"
	for _, tc := range []struct {
		name, draft, afterPaste, afterEnter string
		wantPaste, wantEnter                int
		want                                error
	}{
		{"delivered", "", "idle", "cleared", 1, 1, nil},
		{"draft matches wire", msg, "idle", "cleared", 0, 0, ErrTyping},
		{"dim draft", "\x1b[2mprivate\x1b[0m", "idle", "cleared", 0, 0, ErrTyping},
		{"busy after paste", "", "working", "cleared", 1, 0, ErrUnverified},
		{"approval after paste", "", "blocked", "cleared", 1, 0, ErrUnverified},
		{"lost status after paste", "", "unknown", "cleared", 1, 0, ErrUnverified},
		{"restarted process", "", "newpid", "cleared", 1, 0, ErrUnverified},
		{"switched process", "", "shell", "cleared", 1, 0, ErrUnverified},
		{"edited spaces", "", "spacing", "cleared", 1, 0, ErrUnverified},
		{"changed input", "", "edited", "cleared", 1, 0, ErrUnverified},
		{"stale frame after enter", "", "idle", "held", 1, 1, ErrUnverified},
		{"lost status after enter", "", "idle", "unknown", 1, 1, ErrUnverified},
		{"active after enter", "", "idle", "working", 1, 1, nil},
		{"active after enter with esc to cancel footer", "", "idle", "working-cancel", 1, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pastes, enters int
			c := New()
			c.Sleep = func(time.Duration) {}
			c.exec = func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
				switch args[0] {
				case "display-message":
					if args[len(args)-1] == "#{pane_width}" {
						return []byte("120"), nil
					}
					if pastes > 0 && tc.afterPaste == "shell" {
						return []byte("zsh"), nil
					}
					return []byte("agy"), nil
				case "list-panes":
					if pastes > 0 && tc.afterPaste == "shell" {
						return []byte("1\tzsh\t123\n"), nil
					}
					if pastes > 0 && tc.afterPaste == "newpid" {
						return []byte("1\tagy\t987\n"), nil
					}
					return []byte("1\tagy\t123\n"), nil
				case "list-clients", "load-buffer":
					return nil, nil
				case "paste-buffer":
					pastes++
					return nil, nil
				case "send-keys":
					if args[len(args)-1] != "Enter" {
						t.Fatalf("unexpected key action %v", args)
					}
					enters++
					return nil, nil
				case "capture-pane":
					draft, phase := tc.draft, "idle"
					if pastes > 0 {
						draft = msg
						phase = tc.afterPaste
					}
					if enters > 0 {
						phase = tc.afterEnter
						if phase != "held" {
							draft = ""
						}
					}
					footer := "? for shortcuts"
					switch phase {
					case "unknown":
						return []byte("repainting"), nil
					case "working-cancel":
						phase = "working"
						footer = "-- INSERT -- esc to cancel   Gemini 4 Neon · high"
					case "held", "cleared", "shell", "newpid":
						phase = "idle"
					case "spacing":
						phase = "idle"
						draft = strings.Replace(msg, "test message", "test  message", 1)
					case "edited":
						phase = "idle"
						draft += " by user"
					}
					return []byte("Antigravity CLI\nready\n────────────────────\n> " + draft + "\n────────────────────\n" + footer + "\nbp agy · " + phase + "\n"), nil
				default:
					t.Fatalf("unexpected tmux operation %v", args)
					return nil, nil
				}
			}
			err := c.SendForce(context.Background(), "test", msg)
			if !errors.Is(err, tc.want) || pastes != tc.wantPaste || enters != tc.wantEnter {
				t.Fatalf("got paste=%d Enter=%d err=%v, want %d/%d %v", pastes, enters, err, tc.wantPaste, tc.wantEnter, tc.want)
			}
		})
	}
}
