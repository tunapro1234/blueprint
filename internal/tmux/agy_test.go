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
	// Real agy 1.6.4 single-line char-count chip: "[Pasted text #2 1538 chars]"
	longSingle := strings.Repeat("x", 1538)
	charChip := strings.Replace(chipPane, "[Pasted text #1 +36 lines]", "[Pasted text #2 1538 chars]", 1)
	if !pasteChip(charChip) || !AgyChipFor(charChip, longSingle) || !ChipFor(charChip, longSingle) {
		t.Fatalf("char-count agy paste chip was rejected")
	}
	if AgyChipFor(charChip, strings.Repeat("x", 900)) || AgyChipFor(strings.Replace(charChip, "1538 chars]", "1538 chars] extra", 1), longSingle) {
		t.Fatalf("mismatched or edited char-count chip was accepted")
	}
	if reason := ComposerContentBlockReason(charChip, nil); reason != BlockedByPasteChip {
		t.Fatalf("unknown agy paste chip block reason=%q, want %q", reason, BlockedByPasteChip)
	}
	// Real agy 1.6.4 minimal "-- INSERT --" and "-- INSERT -- ? for shortcuts" footers (no " · " model suffix).
	for _, footer := range []string{"-- INSERT --", "-- INSERT -- ? for shortcuts"} {
		p := strings.Replace(idle, "? for shortcuts", footer, 1)
		if !AgyReady(p) {
			t.Fatalf("valid agy footer %q was rejected", footer)
		}
	}
	// Vim NORMAL mode, file picker, and workspace trust prompt must remain rejected.
	for _, footer := range []string{"-- NORMAL --", "↑/↓ Navigate · enter Confirm", "↑/↓ Navigate · enter Select · tab Complete"} {
		p := strings.Replace(idle, "? for shortcuts", footer, 1)
		if AgyReady(p) {
			t.Fatalf("unsafe agy footer %q was accepted", footer)
		}
	}
	// Real agy 1.6.4 scrolled composer: "> ↑ 2 more lines" + visible tail.
	longMsg := "[sender] " + strings.Repeat("alpha beta gamma delta epsilon ", 35) + "final-marker-end"
	tailText := strings.Repeat("alpha beta gamma delta epsilon ", 12) + "final-marker-end"
	scrolledPane := "Antigravity CLI\nready\n────────────────────\n> ↑ 2 more lines\n  " + tailText + "\n────────────────────\n-- INSERT --\nbp agy · idle\n"
	if !agyHoldsMessageAtWidth(scrolledPane, longMsg, 80) {
		t.Fatalf("scrolled agy composer tail was rejected")
	}
	if DamagedPaste(scrolledPane, []string{longMsg}) {
		t.Fatalf("scrolled agy composer was misclassified as torn/damaged paste")
	}
	if agyHoldsMessageAtWidth(strings.Replace(scrolledPane, "final-marker-end", "final-marker-end user-edit", 1), longMsg, 80) {
		t.Fatalf("scrolled agy composer with appended user edit was accepted")
	}
	// Real agy 1.6.4 emoji/variation-selector lossy render ("✍️" dropped, "‼️" -> "‼").
	emojiMsg := "[whatsapp] [WA-TETIK:probot x wattos|Ben#2A2BF6A3] ✅ ✍️ 🚀 Merhaba uzun mesaj ‼️"
	emojiRendered := "[whatsapp] [WA-TETIK:probot x wattos|Ben#2A2BF6A3] ✅   🚀\n  Merhaba uzun mesaj ‼"
	emojiPane := "Antigravity CLI\nready\n────────────────────\n> " + emojiRendered + "\n────────────────────\n-- INSERT --   Gemini 4 Neon · high\nbp agy · idle\n"
	if !agyHoldsMessage(emojiPane, emojiMsg) || !ExactPaste(emojiPane, []string{emojiMsg}) {
		t.Fatalf("lossy emoji agy render was rejected")
	}
	if DamagedPaste(emojiPane, []string{emojiMsg}) {
		t.Fatalf("lossy emoji agy render was misclassified as damaged paste")
	}
	if agyHoldsMessage(strings.Replace(emojiPane, "‼", "‼ user edit", 1), emojiMsg) {
		t.Fatalf("emoji message with appended user edit was accepted")
	}
	// Real agy 1.6.4 tab expansion (\t -> 4 spaces) and NBSP (\u00a0 -> space).
	tabMsg := "col1\tcol2\u00a0col3\n  indented   line"
	tabPane := "Antigravity CLI\nready\n────────────────────\n> col1    col2 col3\n    indented   line\n────────────────────\n-- INSERT --\nbp agy · idle\n"
	if !agyHoldsMessage(tabPane, tabMsg) {
		t.Fatalf("tab/nbsp agy render was rejected")
	}
}

// Vary the terminal state between quiet checks, paste and Enter. These
// tests count actual input actions, including recovery keys.
func TestAgySendTransitions(t *testing.T) {
	const msg = "[source] test message"
	msgMulti := "[source] " + strings.Repeat("line\n", 35) + "end"
	msgLong := "[source] " + strings.Repeat("x", 1200)
	msgEmoji := "[whatsapp] [WA-TETIK:probot x wattos] ✅ ✍️ 🚀 Merhaba uzun Türkçe mesaj ‼️"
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
		{"paste never visible", msg, "", "empty", "cleared", 1, 0, ErrPasteNotVisible},
		{"paste chip matching line count", msgMulti, "", "chip-36", "working-cancel", 1, 1, nil},
		{"paste chip matching char count", msgLong, "", "chip-chars", "working-cancel", 1, 1, nil},
		{"paste chip wrong line count", msgMulti, "", "chip-10", "working-cancel", 1, 0, ErrUnverified},
		{"paste chip with extra text", msgMulti, "", "chip-extra", "working-cancel", 1, 0, ErrUnverified},
		{"minimal insert footer after paste", msg, "", "insert-only", "cleared", 1, 1, nil},
		{"emoji lossy render after paste", msgEmoji, "", "emoji-lossy", "working-cancel", 1, 1, nil},
		{"delayed paste render settles", msg, "", "delayed", "cleared", 1, 1, nil},
		{"partial paste fills then submits", msg, "", "partial-fill", "cleared", 1, 1, nil},
		{"swallowed first enter retries and delivers", msg, "", "idle", "retry-once", 1, 2, nil},
		{"held after all enter retries", msg, "", "idle", "held", 1, 3, ErrUnverified},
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
						if phase == "retry-once" {
							if enters == 1 {
								phase = "idle"
								draft = tc.sendMsg
							} else {
								phase = "working-cancel"
								draft = ""
							}
						} else if phase != "held" {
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
					case "insert-only":
						phase = "idle"
						footer = "-- INSERT --"
					case "emoji-lossy":
						phase = "idle"
						draft = strings.ReplaceAll(strings.ReplaceAll(tc.sendMsg, "✍️", "  "), "‼️", "‼")
						footer = "-- INSERT --   Gemini 4 Neon · high"
					case "empty":
						phase = "idle"
						draft = ""
					case "chip-36":
						phase = "idle"
						draft = "[Pasted text #1 +36 lines]"
						footer = "-- INSERT --   Gemini 4 Neon · high"
					case "chip-chars":
						phase = "idle"
						draft = "[Pasted text #1 1209 chars]"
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
					case "partial-fill":
						phase = "idle"
						if postPasteCaptures == 1 {
							draft = tc.sendMsg[:10]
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

func TestAgyTornPasteRepairAndRecovery(t *testing.T) {
	msg := "[source] this is a sufficiently long message that must be repaired cleanly if the first paste loses a character"
	torn := msg[:45] + msg[46:]
	var pastes, enters, clears int
	var draft string
	c := New()
	c.Sleep = func(time.Duration) {}
	c.exec = func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if args[len(args)-1] == "#{pane_width}" {
				return []byte("120"), nil
			}
			return []byte("agy"), nil
		case "list-panes":
			return []byte("1\tagy\t123\n"), nil
		case "list-clients", "load-buffer":
			return nil, nil
		case "paste-buffer":
			pastes++
			if pastes == 1 {
				draft = torn
			} else {
				draft = msg
			}
			return nil, nil
		case "send-keys":
			switch args[len(args)-1] {
			case "C-u":
				clears++
				draft = ""
			case "Enter":
				enters++
				draft = ""
			default:
				t.Fatalf("unexpected key %v", args)
			}
			return nil, nil
		case "capture-pane":
			return []byte("Antigravity CLI\nready\n────────────────────\n> " + draft + "\n────────────────────\n-- INSERT --\nbp agy · idle\n"), nil
		default:
			t.Fatalf("unexpected tmux operation %v", args)
			return nil, nil
		}
	}
	if err := c.Send(context.Background(), "test", msg); err != nil {
		t.Fatalf("torn paste repair failed: %v", err)
	}
	if pastes != 2 || clears != 1 || enters != 1 {
		t.Fatalf("pastes=%d clears=%d enters=%d, want 2/1/1", pastes, clears, enters)
	}
}

func TestAgyStuckSubmitAndClearMultilineAndChips(t *testing.T) {
	// 1. SubmitStuck and ClearStuckChip on agy paste chips (+lines and chars)
	msgMulti := "[source] " + strings.Repeat("line\n", 14) + "end"
	msgLong := "[source] " + strings.Repeat("z", 1200)
	for _, tc := range []struct {
		name, chip, text string
	}{
		{"multiline chip", "[Pasted text #1 +15 lines]", msgMulti},
		{"char chip", "[Pasted text #2 1209 chars]", msgLong},
	} {
		t.Run("submit_"+tc.name, func(t *testing.T) {
			draft := tc.chip
			enters := 0
			c := New()
			c.Sleep = func(time.Duration) {}
			c.exec = func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
				switch args[0] {
				case "display-message":
					return []byte("agy"), nil
				case "send-keys":
					if args[len(args)-1] == "Enter" {
						enters++
						draft = ""
					}
					return nil, nil
				case "capture-pane":
					phase, footer := "idle", "-- INSERT --"
					if draft == "" {
						phase, footer = "working", "-- INSERT -- esc to cancel   Gemini 4 Neon · high"
					}
					return []byte("Antigravity CLI\nready\n────────────────────\n> " + draft + "\n────────────────────\n" + footer + "\nbp agy · " + phase + "\n"), nil
				default:
					return nil, nil
				}
			}
			submitted, err := c.SubmitStuckChip(context.Background(), "test", tc.text)
			if err != nil || !submitted || enters != 1 {
				t.Fatalf("submitted=%v err=%v enters=%d", submitted, err, enters)
			}
		})
		t.Run("clear_"+tc.name, func(t *testing.T) {
			draft := tc.chip
			clears := 0
			c := New()
			c.Sleep = func(time.Duration) {}
			c.exec = func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
				switch args[0] {
				case "display-message":
					return []byte("agy"), nil
				case "list-clients":
					return nil, nil
				case "send-keys":
					if args[len(args)-1] == "C-u" {
						clears++
						draft = ""
					}
					return nil, nil
				case "capture-pane":
					return []byte("Antigravity CLI\nready\n────────────────────\n> " + draft + "\n────────────────────\n-- INSERT --\nbp agy · idle\n"), nil
				default:
					return nil, nil
				}
			}
			cleared, err := c.ClearStuckChip(context.Background(), "test", tc.text)
			if err != nil || !cleared || clears != 1 {
				t.Fatalf("cleared=%v err=%v clears=%d", cleared, err, clears)
			}
		})
	}

	// 2. Multi-line C-u clearing in agy 1.6.4 takes 2 C-u per logical line
	// (first deletes line text leaving an empty row, second deletes the newline).
	multi := "[source] first line of multi-line message\nsecond line content\nthird line content"
	lines := strings.Split(multi, "\n")
	clears := 0
	c := New()
	c.Sleep = func(time.Duration) {}
	c.exec = func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if args[len(args)-1] == "#{pane_width}" {
				return []byte("80"), nil
			}
			return []byte("agy"), nil
		case "list-clients":
			return nil, nil
		case "send-keys":
			if args[len(args)-1] == "C-u" {
				clears++
				if len(lines) > 0 {
					if lines[len(lines)-1] != "" {
						lines[len(lines)-1] = ""
					} else if len(lines) > 1 {
						lines = lines[:len(lines)-1]
					}
				}
			}
			return nil, nil
		case "capture-pane":
			body := "> " + lines[0]
			for _, l := range lines[1:] {
				if l == "" {
					body += "\n"
				} else {
					body += "\n  " + l
				}
			}
			return []byte("Antigravity CLI\nready\n────────────────────\n" + body + "\n────────────────────\n-- INSERT --\nbp agy · idle\n"), nil
		default:
			return nil, nil
		}
	}
	cleared, err := c.ClearDelivered(context.Background(), "test", []string{multi})
	if err != nil || !cleared || clears != 5 {
		t.Fatalf("multiline agy clear: cleared=%v err=%v clears=%d (want 5)", cleared, err, clears)
	}
}

func TestAgyPlaceholdersLaggingFooterAndVimModes(t *testing.T) {
	wrap := func(body, footer, phase string) string {
		return "Antigravity CLI\nready\n" +
			"\x1b[90m────────────────────────────────────────\x1b[39m\n" +
			body + "\n" +
			"\x1b[90m────────────────────────────────────────\x1b[39m\n" +
			footer + "\n" +
			"bp agy · " + phase + "\n"
	}
	insertFooter := "\x1b[1m-- INSERT --\x1b[0m \x1b[90m? for shortcuts\x1b[39m     \x1b[2mGemini 4 Neon · high"

	// 1. Muted-gray (\x1b[90m) placeholders measured on real agy 1.6.4, plus
	// wrapped 2-line and plain-text captures, must read as an empty composer
	// rather than "composer contains foreign text".
	placeholders := []string{
		"\x1b[94m>\x1b[39m \x1b[90mPlan mode: research & plan only (shift+tab to cycle)\x1b[39m",
		"\x1b[94m>\x1b[39m \x1b[90mAccept-edits mode: file edits auto-approved (shift+tab to cycle)\x1b[39m",
		"\x1b[94m>\x1b[39m \x1b[90mPress shift+tab to cycle modes (default, accept-edits, plan).\x1b[39m",
		"\x1b[94m>\x1b[39m \x1b[90mAccept-edits mode: file edits auto-approved\x1b[39m\n  \x1b[90m(shift+tab to cycle)\x1b[39m",
		"\x1b[94m>\x1b[39m \x1b[90mAny future muted placeholder text\x1b[39m",
		"> Plan mode: research & plan only (shift+tab to cycle)",
		"> Accept-edits mode: file edits auto-approved (shift+tab to cycle)",
		"> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)",
		"> Press shift+tab to cycle modes (default, accept-edits, plan).",
	}
	for _, body := range placeholders {
		pane := wrap(body, insertFooter, "idle")
		if !AgyReady(pane) || Typing(pane) {
			t.Fatalf("placeholder falsely flagged as typing: ready=%v typing=%v body=%q", AgyReady(pane), Typing(pane), body)
		}
		if reason := ComposerContentBlockReason(pane, nil); reason != "" {
			t.Fatalf("placeholder blocked delivery: reason=%q body=%q", reason, body)
		}
	}

	// 2. Scroll indicators (\x1b[90m↑ 6 more lines\x1b[39m) MUST stay intact, and
	// real user text followed by a muted ghost suffix MUST still count as typing.
	scrolled := wrap("\x1b[94m>\x1b[39m \x1b[90m↑ 6 more lines\x1b[39m\n  tail line of message", insertFooter, "idle")
	box, _, ok := agyComposerBox(scrolled)
	if !ok || !Typing(scrolled) {
		t.Fatalf("scrolled ansi pane lost content: ok=%v box=%q", ok, box)
	}
	if above, _ := agyBoxScrollMarks(box); above != 6 {
		t.Fatalf("scroll mark stripped: above=%d box=%q", above, box)
	}
	ghostSuffix := wrap("\x1b[94m>\x1b[39m hello \x1b[90mworld\x1b[39m", insertFooter, "idle")
	if !Typing(ghostSuffix) || ComposerContentBlockReason(ghostSuffix, nil) != BlockedByForeignText {
		t.Fatalf("real text with muted suffix must remain blocked as foreign text: typing=%v reason=%q", Typing(ghostSuffix), ComposerContentBlockReason(ghostSuffix, nil))
	}

	// 3. Vim non-insert modes with a model suffix (" · ") must remain rejected.
	for _, footer := range []string{
		"\x1b[1m-- VISUAL --\x1b[0m   \x1b[2mGemini 4 Neon · high",
		"\x1b[1m-- V-LINE --\x1b[0m   \x1b[2mGemini 4 Neon · high",
		"\x1b[1m-- NORMAL --\x1b[0m   \x1b[2mGemini 4 Neon · high",
		"\x1b[1m-- REPLACE --\x1b[0m  \x1b[2mGemini 4 Neon · high",
	} {
		pane := wrap("\x1b[94m>\x1b[39m", footer, "idle")
		if AgyReady(pane) {
			t.Fatalf("vim non-insert mode footer accepted as ready: %q", footer)
		}
	}

	// 4. Lagging "bp agy · idle" with "-- INSERT -- esc to cancel" footer
	// (live capture from server-necati-agy): Busy/BlockedByBusyPane for new sends,
	// yet agyComposerBox still reads the cleared composer during post-submit check.
	laggingWorking := "⣻  Generating...\n" + wrap("\x1b[94m>\x1b[39m", "\x1b[1m-- INSERT --\x1b[0m \x1b[90mesc to cancel\x1b[39m   \x1b[2mGemini 4 Neon · high", "idle")
	if !Busy(laggingWorking) || AgyReady(laggingWorking) {
		t.Fatalf("lagging working footer: busy=%v ready=%v", Busy(laggingWorking), AgyReady(laggingWorking))
	}
	if reason := ComposerContentBlockReason(laggingWorking, nil); reason != BlockedByBusyPane {
		t.Fatalf("lagging working footer reason=%q, want %q", reason, BlockedByBusyPane)
	}
	if gotBox, _, gotOK := agyComposerBox(laggingWorking); !gotOK || gotBox != "" {
		t.Fatalf("lagging working footer should let post-submit verification see empty composer: ok=%v box=%q", gotOK, gotBox)
	}

	// 5. Post-submit verification succeeds when agy paints "-- INSERT -- esc to cancel"
	// before "bp agy · idle" flips to "bp agy · working".
	var pastes, enters int
	c := New()
	c.Sleep = func(time.Duration) {}
	c.exec = func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if args[len(args)-1] == "#{pane_width}" {
				return []byte("80"), nil
			}
			return []byte("agy"), nil
		case "list-panes":
			return []byte("1\tagy\t123\n"), nil
		case "list-clients", "load-buffer":
			return nil, nil
		case "paste-buffer":
			pastes++
			return nil, nil
		case "send-keys":
			enters++
			return nil, nil
		case "capture-pane":
			if enters > 0 {
				return []byte(laggingWorking), nil
			}
			if pastes > 0 {
				return []byte(wrap("\x1b[94m>\x1b[39m [wa] hello", insertFooter, "idle")), nil
			}
			// Initial empty composer shows a muted mode placeholder.
			return []byte(wrap("\x1b[94m>\x1b[39m \x1b[90mPlan mode: research & plan only (shift+tab to cycle)\x1b[39m", insertFooter, "idle")), nil
		default:
			return nil, nil
		}
	}
	if err := c.SendForce(context.Background(), "test", "[wa] hello"); err != nil || pastes != 1 || enters != 1 {
		t.Fatalf("delivery with placeholder + lagging working footer failed: err=%v pastes=%d enters=%d", err, pastes, enters)
	}

	// 6. Active user keyboard during pre-Enter settle reports UnverifiedClientActive
	// (not UnverifiedComposerOwnership) and never presses Enter.
	pastes, enters = 0, 0
	now := time.Unix(1700000100, 0)
	c2 := New()
	c2.Sleep = func(time.Duration) {}
	c2.Now = func() time.Time { return now }
	c2.exec = func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if args[len(args)-1] == "#{pane_width}" {
				return []byte("80"), nil
			}
			return []byte("agy"), nil
		case "list-panes":
			return []byte("1\tagy\t123\n"), nil
		case "list-clients":
			if pastes > 0 {
				// Simulate user touching keyboard right after paste.
				return []byte("test\t1700000099\n"), nil
			}
			return []byte("test\t1700000000\n"), nil
		case "load-buffer":
			return nil, nil
		case "paste-buffer":
			pastes++
			return nil, nil
		case "send-keys":
			enters++
			return nil, nil
		case "capture-pane":
			if pastes > 0 {
				return []byte(wrap("\x1b[94m>\x1b[39m [wa] hello", insertFooter, "idle")), nil
			}
			return []byte(wrap("\x1b[94m>\x1b[39m", insertFooter, "idle")), nil
		default:
			return nil, nil
		}
	}
	err := c2.SendForce(context.Background(), "test", "[wa] hello")
	if !errors.Is(err, ErrUnverified) || !strings.Contains(err.Error(), UnverifiedClientActive) || enters != 0 {
		t.Fatalf("active client after paste: err=%v enters=%d (want UnverifiedClientActive, 0 enters)", err, enters)
	}
}

func TestAgyActiveItemsTrayBelowComposer(t *testing.T) {
	const sep = "──────────────────────────────────────────────────"
	footer := "-- INSERT -- ? for shortcuts        auto · Gemini Neon"

	// 1. Active subagent + background task tray separated by an extra border
	// below the composer: empty idle composer stays ready and deliverable.
	borderedTray := strings.Join([]string{
		"Antigravity CLI",
		"ready",
		sep,
		">",
		sep,
		" ● Agent(self: investigate status bar)",
		" ● [23:01:12] python train.py running",
		sep,
		footer,
		"bp agy · idle",
		"",
	}, "\n")
	if !AgyReady(borderedTray) || Typing(borderedTray) || ComposerContentBlockReason(borderedTray, nil) != "" {
		t.Fatalf("bordered active-items tray blocked idle composer: ready=%v typing=%v reason=%q",
			AgyReady(borderedTray), Typing(borderedTray), ComposerContentBlockReason(borderedTray, nil))
	}

	// 2. Same tray while composer holds a user draft: draft MUST still be read
	// and protected as foreign text.
	borderedDraft := strings.Replace(borderedTray, "\n>\n", "\n> half written user draft\n", 1)
	if !Typing(borderedDraft) || ComposerContentBlockReason(borderedDraft, nil) != BlockedByForeignText {
		t.Fatalf("user draft above active-items tray was not protected: typing=%v reason=%q",
			Typing(borderedDraft), ComposerContentBlockReason(borderedDraft, nil))
	}
	if !ExactText(borderedDraft, "half written user draft") {
		t.Fatalf("exact text mismatch above active-items tray")
	}

	// 3. Unbordered active-items tray directly between composer border and footer.
	unborderedTray := strings.Join([]string{
		"Antigravity CLI",
		"ready",
		sep,
		">",
		sep,
		" ● [23:01:12] python train.py running",
		" ● Swarm(review-team)",
		footer,
		"bp agy · idle",
		"",
	}, "\n")
	if !AgyReady(unborderedTray) || Typing(unborderedTray) {
		t.Fatalf("unbordered active-items tray blocked idle composer: ready=%v typing=%v",
			AgyReady(unborderedTray), Typing(unborderedTray))
	}

	// 4. Active-items tray during working state (post-submit verification).
	workingTray := strings.Join([]string{
		"⣻ Generating...",
		sep,
		">",
		sep,
		" ● Agent(self: background worker)",
		sep,
		"-- INSERT -- esc to cancel          auto · Gemini Neon",
		"bp agy · working",
		"",
	}, "\n")
	if box, _, ok := agyComposerBox(workingTray); !ok || box != "" {
		t.Fatalf("working tray should leave cleared composer readable: ok=%v box=%q", ok, box)
	}
	if AgyReady(workingTray) || !Busy(workingTray) {
		t.Fatalf("working tray must stay busy: ready=%v busy=%v", AgyReady(workingTray), Busy(workingTray))
	}

	// 5. Focused tray (selection cursor or navigation footer) and modal/unknown
	// blocks between borders MUST remain rejected (fail-closed).
	focusedCursor := strings.Join([]string{
		"Antigravity CLI",
		sep,
		">",
		sep,
		"> ● Agent(self: selected)",
		sep,
		footer,
		"bp agy · idle",
		"",
	}, "\n")
	if AgyReady(focusedCursor) {
		t.Fatalf("focused active-items tray with cursor was accepted as ready")
	}
	focusedFooter := strings.Replace(borderedTray, footer, "↑/↓ Navigate · enter Select · esc Close", 1)
	if AgyReady(focusedFooter) {
		t.Fatalf("focused active-items tray with navigation footer was accepted as ready")
	}
	dialogBlock := strings.Join([]string{
		"Antigravity CLI",
		sep,
		">",
		sep,
		"Allow tool execution?",
		"1. Allow once",
		sep,
		footer,
		"bp agy · idle",
		"",
	}, "\n")
	if AgyReady(dialogBlock) {
		t.Fatalf("non-tray dialog block between borders was accepted as ready")
	}
}

func TestAgyFeedbackSurveyDetectionAndDismiss(t *testing.T) {
	surveyPane := strings.Join([]string{
		"  Bilinen köprü bildirimi kuyruktan düştü.",
		"",
		"How's the CLI experience so far? Help us improve:",
		"[1] Good  [2] Fine  [3] Bad  [0] Skip",
		"",
		"-- INSERT -- ? for shortcuts                          Gemini 4 Neon · high",
		"bp agy · idle",
		"",
	}, "\n")
	if !AgyFeedbackSurvey(surveyPane) {
		t.Fatal("expected AgyFeedbackSurvey to match inline survey banner")
	}
	if AgyReady(surveyPane) {
		t.Fatal("survey pane must not be treated as composer-ready")
	}

	// Transcript quoting the survey text above a normal composer must NOT match.
	sep := strings.Repeat("─", 40)
	quotedInTranscript := strings.Join([]string{
		"How's the CLI experience so far? Help us improve:",
		"[1] Good  [2] Fine  [3] Bad  [0] Skip",
		sep,
		">",
		sep,
		"-- INSERT -- ? for shortcuts                          Gemini 4 Neon · high",
		"bp agy · idle",
		"",
	}, "\n")
	if AgyFeedbackSurvey(quotedInTranscript) {
		t.Fatal("transcript quote above live composer falsely matched AgyFeedbackSurvey")
	}

	// A modal dialog footer must fail closed.
	modalPane := strings.Replace(surveyPane, "-- INSERT -- ? for shortcuts", "enter to confirm · esc to cancel", 1)
	if AgyFeedbackSurvey(modalPane) {
		t.Fatal("modal dialog footer falsely matched AgyFeedbackSurvey")
	}

	// DismissAgyFeedbackSurvey sends literal 0 and confirms the survey clears.
	idlePane := strings.Join([]string{
		"Antigravity CLI",
		sep,
		">",
		sep,
		"-- INSERT -- ? for shortcuts                          Gemini 4 Neon · high",
		"bp agy · idle",
		"",
	}, "\n")
	state := surveyPane
	var sent []string
	c := &Client{
		Sleep: func(time.Duration) {},
		exec: func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
			switch args[0] {
			case "display-message":
				return []byte("agy\n"), nil
			case "capture-pane":
				return []byte(state), nil
			case "send-keys":
				sent = append(sent, strings.Join(args, " "))
				state = idlePane
				return nil, nil
			}
			return nil, nil
		},
	}
	dismissed, err := c.DismissAgyFeedbackSurvey(context.Background(), "server-necati-agy")
	if err != nil || !dismissed {
		t.Fatalf("DismissAgyFeedbackSurvey = (%v, %v), want (true, nil)", dismissed, err)
	}
	if len(sent) != 1 || sent[0] != "send-keys -t =server-necati-agy: -l 0" {
		t.Fatalf("sent keys = %v, want single literal 0", sent)
	}
	// Second call on now-idle pane is a no-op.
	dismissed, err = c.DismissAgyFeedbackSurvey(context.Background(), "server-necati-agy")
	if err != nil || dismissed || len(sent) != 1 {
		t.Fatalf("idle DismissAgyFeedbackSurvey = (%v, %v) sent=%v", dismissed, err, sent)
	}
}
