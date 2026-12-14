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
	chipPane := "Antigravity CLI\nready\n────────────────────\n> [Pasted text #1 +36 lines]\n────────────────────\n-- INSERT --   Gemini 4 Neon · high\nbp agy · idle\n"
	msg35 := strings.Repeat("line\n", 35) + "last"
	if !Typing(chipPane) {
		t.Fatalf("pre-existing agy paste chip must count as typing")
	}
	if !agyHoldsChip(chipPane, msg35) || !agyHoldsChip(chipPane, msg35+"\nextra") {
		t.Fatalf("matching agy paste chip was rejected")
	}
	if agyHoldsChip(chipPane, "short\nmessage") {
		t.Fatalf("mismatched line-count chip was accepted")
	}
	if agyHoldsChip(strings.Replace(chipPane, "+36 lines]", "+36 lines] tail", 1), msg35) {
		t.Fatalf("chip with extra text was accepted")
	}
	singleChip := strings.Replace(chipPane, "+36 lines", "", 1)
	singleChip = strings.Replace(singleChip, "#1 ]", "#1]", 1)
	if !agyHoldsChip(singleChip, "single long line") || agyHoldsChip(singleChip, "two\nlines") {
		t.Fatalf("single-line paste chip handling failed")
	}
}

// Vary the terminal state between quiet checks, paste and Enter. These
// tests count actual input actions, including recovery keys.
func TestAgySendTransitions(t *testing.T) {
	const msg = "[source] test message"
	msgMulti := "[source] " + strings.Repeat("line\n", 35) + "end"
	for _, tc := range []struct {
		name, sendMsg, draft, afterPaste, afterEnter string
		wantPaste, wantEnter                         int
		want                                         error
	}{
		{"delivered", msg, "", "idle", "cleared", 1, 1, nil},
		{"draft matches wire", msg, msg, "idle", "cleared", 0, 0, ErrTyping},
		{"pre-existing paste chip", msg, "[Pasted text #1 +36 lines]", "idle", "cleared", 0, 0, ErrTyping},
		{"dim draft", msg, "\x1b[2mprivate\x1b[0m", "idle", "cleared", 0, 0, ErrTyping},
		{"busy after paste", msg, "", "working", "cleared", 1, 0, ErrUnverified},
		{"approval after paste", msg, "", "blocked", "cleared", 1, 0, ErrUnverified},
		{"lost status after paste", msg, "", "unknown", "cleared", 1, 0, ErrUnverified},
		{"restarted process", msg, "", "newpid", "cleared", 1, 0, ErrUnverified},
		{"switched process", msg, "", "shell", "cleared", 1, 0, ErrUnverified},
		{"edited spaces", msg, "", "spacing", "cleared", 1, 0, ErrUnverified},
		{"changed input", msg, "", "edited", "cleared", 1, 0, ErrUnverified},
		{"paste chip matching line count", msgMulti, "", "chip-36", "working-cancel", 1, 1, nil},
		{"paste chip wrong line count", msgMulti, "", "chip-10", "working-cancel", 1, 0, ErrUnverified},
		{"paste chip with extra text", msgMulti, "", "chip-extra", "working-cancel", 1, 0, ErrUnverified},
		{"delayed paste render settles", msg, "", "delayed", "cleared", 1, 1, nil},
		{"stale frame after enter", msg, "", "idle", "held", 1, 1, ErrUnverified},
		{"lost status after enter", msg, "", "idle", "unknown", 1, 1, ErrUnverified},
		{"active after enter", msg, "", "idle", "working", 1, 1, nil},
		{"active after enter with esc to cancel footer", msg, "", "idle", "working-cancel", 1, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pastes, enters, postPasteCaptures int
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
						postPasteCaptures++
						draft = tc.sendMsg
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
					case "chip-36":
						phase = "idle"
						draft = "[Pasted text #1 +36 lines]"
						footer = "-- INSERT --   Gemini 4 Neon · high"
					case "chip-10":
						phase = "idle"
						draft = "[Pasted text #1 +10 lines]"
						footer = "-- INSERT --   Gemini 4 Neon · high"
					case "chip-extra":
						phase = "idle"
						draft = "[Pasted text #1 +36 lines] extra"
						footer = "-- INSERT --   Gemini 4 Neon · high"
					case "delayed":
						phase = "idle"
						if postPasteCaptures == 1 {
							draft = ""
						}
					case "held", "cleared", "shell", "newpid":
						phase = "idle"
					case "spacing":
						phase = "idle"
						draft = strings.Replace(tc.sendMsg, "test message", "test  message", 1)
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
			err := c.SendForce(context.Background(), "test", tc.sendMsg)
			if !errors.Is(err, tc.want) || pastes != tc.wantPaste || enters != tc.wantEnter {
				t.Fatalf("got paste=%d Enter=%d err=%v, want %d/%d %v", pastes, enters, err, tc.wantPaste, tc.wantEnter, tc.want)
			}
		})
	}
}
