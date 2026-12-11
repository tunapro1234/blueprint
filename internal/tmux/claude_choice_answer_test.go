package tmux

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseClaudeChoiceReadsOptionsAndCursor(t *testing.T) {
	choice, ok := ParseClaudeChoice(autocompactNotice)
	if !ok {
		t.Fatal("autocompact notice not parsed")
	}
	want := []string{"Apply (all models)", "Apply (Haiku 5.5 only)", "Keep 300k"}
	if choice.Title != "Autocompact now defaults to 400k tokens" || !slices.Equal(choice.Options, want) || choice.Cursor != 0 {
		t.Fatalf("got %+v", choice)
	}
	if choice.Footer != "Enter to confirm · Esc to close" {
		t.Fatalf("footer %q", choice.Footer)
	}
}

// Without the blank row between body text and options, the column still
// separates them.
func TestParseClaudeChoiceSeparatesBodyByColumn(t *testing.T) {
	pane := strings.Replace(autocompactNotice, "/autocompact.\n\n", "/autocompact.\n", 1)
	pane = strings.Replace(pane, "  ❯ Apply (all models)\n    Apply (Haiku 5.5 only)\n    Keep 300k", "    1. Apply (all models)\n  ❯ 2. Apply (Haiku 5.5 only)\n    3. Keep 300k", 1)
	choice, ok := ParseClaudeChoice(pane)
	if !ok {
		t.Fatal("not parsed")
	}
	want := []string{"Apply (all models)", "Apply (Haiku 5.5 only)", "Keep 300k"}
	if !slices.Equal(choice.Options, want) || choice.Cursor != 1 {
		t.Fatalf("got %+v", choice)
	}
}

func TestChoicePolicyPlan(t *testing.T) {
	choice := ClaudeChoice{Title: "Autocompact now defaults to 400k tokens", Options: []string{"Apply (all models)", "Apply (Opus 5.5 only)", "Keep 300k"}, Footer: "Enter to confirm · Esc to close"}
	policy := ChoicePolicy{Answers: DefaultChoiceAnswers}
	keys, what, err := policy.Plan(choice)
	if err != nil || !slices.Equal(keys, []string{"Down", "Down", "Enter"}) || what != `picked "Keep 300k"` {
		t.Fatalf("keys %v what %q err %v", keys, what, err)
	}
	choice.Cursor = 2
	if keys, _, _ := policy.Plan(choice); !slices.Equal(keys, []string{"Enter"}) {
		t.Fatalf("already on target: %v", keys)
	}
	configured := ChoicePolicy{Answers: append([]ChoiceAnswer{{Title: "autocompact", Option: "apply (all"}}, DefaultChoiceAnswers...)}
	if keys, _, _ := configured.Plan(choice); !slices.Equal(keys, []string{"Up", "Up", "Enter"}) {
		t.Fatalf("configured answer first: %v", keys)
	}
	unknown := ClaudeChoice{Title: "Something new", Options: []string{"A", "B"}, Footer: "Enter to confirm · Esc to close"}
	if keys, _, err := policy.Plan(unknown); err != nil || !slices.Equal(keys, []string{"Escape"}) {
		t.Fatalf("unknown notice: %v %v", keys, err)
	}
	if _, _, err := (ChoicePolicy{LeaveUnknown: true}).Plan(unknown); !errors.Is(err, ErrChoiceLeft) {
		t.Fatalf("leaveUnknown: %v", err)
	}
	unknown.Footer = "Enter to confirm · Esc to cancel"
	if _, _, err := policy.Plan(unknown); !errors.Is(err, ErrChoiceLeft) {
		t.Fatalf("a cancel footer is left to a person: %v", err)
	}
	missing := ChoicePolicy{Answers: []ChoiceAnswer{{Title: "Autocompact", Option: "Nope"}}}
	if _, _, err := missing.Plan(choice); !errors.Is(err, ErrChoiceLeft) {
		t.Fatalf("missing option: %v", err)
	}
}

// fakeChoicePane draws the autocompact notice and moves its cursor on the
// keys bp sends; Enter or Escape closes it.
type fakeChoicePane struct {
	cursor int
	closed bool
	keys   []string
	stuck  bool
	modal  bool // draw an account selection instead of the autocompact notice
}

var accountOptions = []string{"Continue with this account", "Continue, don't ask again", "Start a new session"}

func (f *fakeChoicePane) accountScreen() string {
	var b strings.Builder
	b.WriteString("● Done.\n\n────────────────────────────────\n Choose an account\n\n This session belongs to another account.\n\n")
	for i, option := range accountOptions {
		mark := "  "
		if i == f.cursor {
			mark = "❯ "
		}
		fmt.Fprintf(&b, " %s%d. %s\n", mark, i+1, option)
	}
	b.WriteString("\n Enter to confirm · Esc to cancel\n")
	return b.String()
}

func (f *fakeChoicePane) screen() string {
	if f.closed {
		return "────\n❯ \n────\n  bypass permissions on\n"
	}
	if f.modal {
		return f.accountScreen()
	}
	options := []string{"Apply (all models)", "Apply (Haiku 5.5 only)", "Keep 300k"}
	var b strings.Builder
	b.WriteString(strings.Split(autocompactNotice, "  ❯ Apply")[0])
	for i, option := range options {
		if i == f.cursor {
			b.WriteString("  ❯ " + option + "\n")
		} else {
			b.WriteString("    " + option + "\n")
		}
	}
	b.WriteString("\n  Enter to confirm · Esc to close\n")
	return b.String()
}

func (f *fakeChoicePane) client() *Client {
	return &Client{Sleep: func(time.Duration) {}, exec: func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
		switch args[0] {
		case "capture-pane":
			return []byte(f.screen()), nil
		case "send-keys":
			key := args[len(args)-1]
			f.keys = append(f.keys, key)
			switch key {
			case "Down":
				f.cursor = min(f.cursor+1, 2)
			case "Up":
				f.cursor = max(f.cursor-1, 0)
			case "Enter", "Escape":
				f.closed = !f.stuck
			}
		}
		return nil, nil
	}}
}

func TestAnswerClaudeChoicePicksKeep(t *testing.T) {
	pane := &fakeChoicePane{}
	choice, what, err := pane.client().AnswerClaudeChoice(context.Background(), "lab", ChoicePolicy{Answers: DefaultChoiceAnswers})
	if err != nil || choice.Title == "" || what != `picked "Keep 300k"` {
		t.Fatalf("choice %+v what %q err %v", choice, what, err)
	}
	if !slices.Equal(pane.keys, []string{"Down", "Down", "Enter"}) || !pane.closed || pane.cursor != 2 {
		t.Fatalf("keys %v closed %v cursor %d", pane.keys, pane.closed, pane.cursor)
	}
}

func TestAnswerClaudeChoiceStopsWhenCursorDoesNotMove(t *testing.T) {
	pane := &fakeChoicePane{}
	client := pane.client()
	inner := client.exec
	client.exec = func(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
		if args[0] == "send-keys" && args[len(args)-1] != "Enter" {
			pane.keys = append(pane.keys, args[len(args)-1]) // swallowed: the cursor stays
			return nil, nil
		}
		return inner(ctx, stdin, args...)
	}
	_, _, err := client.AnswerClaudeChoice(context.Background(), "lab", ChoicePolicy{Answers: DefaultChoiceAnswers})
	if err == nil || slices.Contains(pane.keys, "Enter") || pane.closed {
		t.Fatalf("err %v keys %v closed %v: Enter must not be sent on the wrong option", err, pane.keys, pane.closed)
	}
}

func TestAnswerClaudeChoiceReportsAScreenThatStays(t *testing.T) {
	pane := &fakeChoicePane{stuck: true}
	if _, _, err := pane.client().AnswerClaudeChoice(context.Background(), "lab", ChoicePolicy{Answers: DefaultChoiceAnswers}); err == nil {
		t.Fatal("a screen still showing must be an error")
	}
}

func TestAnswerClaudeChoiceWithoutScreenDoesNothing(t *testing.T) {
	pane := &fakeChoicePane{closed: true}
	choice, what, err := pane.client().AnswerClaudeChoice(context.Background(), "lab", ChoicePolicy{Answers: DefaultChoiceAnswers})
	if err != nil || choice.Title != "" || what != "" || len(pane.keys) != 0 {
		t.Fatalf("choice %+v what %q err %v keys %v", choice, what, err, pane.keys)
	}
}

func TestParseClaudeModalReadsAnAccountSelection(t *testing.T) {
	pane := &fakeChoicePane{modal: true, cursor: 1}
	choice, ok := ParseClaudeModal(pane.screen())
	if !ok || choice.Title != "Choose an account" || choice.Cursor != 1 || !slices.Equal(choice.Options, accountOptions) {
		t.Fatalf("%v %+v", ok, choice)
	}
	for _, screen := range []string{
		"────\n❯ \n────\n  bypass permissions on\n",
		"● Options:\n ❯ 1. one\n   2. two\n────\n❯ say Enter to confirm\n────\n  ? for shortcuts\n",
	} {
		if choice, ok := ParseClaudeModal(screen); ok {
			t.Fatalf("composer read as a selection: %+v", choice)
		}
	}
}

func TestPickChoiceOption(t *testing.T) {
	choice := ClaudeChoice{Options: accountOptions}
	for option, want := range map[string]int{"2": 1, "start": 2, "Continue with this account": 0, "continue, don't": 1} {
		if got, err := PickChoiceOption(choice, option); err != nil || got != want {
			t.Fatalf("%q: %d %v", option, got, err)
		}
	}
	for _, option := range []string{"continue", "4", "0", "nope", ""} {
		if _, err := PickChoiceOption(choice, option); err == nil {
			t.Fatalf("%q picked an option", option)
		}
	}
}

func TestAnswerClaudeModalPicksTheNamedOption(t *testing.T) {
	pane := &fakeChoicePane{modal: true}
	choice, what, err := pane.client().AnswerClaudeModal(context.Background(), "lab", "2")
	if err != nil || choice.Title != "Choose an account" || what != `picked "Continue, don't ask again"` {
		t.Fatalf("choice %+v what %q err %v", choice, what, err)
	}
	if !slices.Equal(pane.keys, []string{"Down", "Enter"}) || !pane.closed {
		t.Fatalf("keys %v closed %v", pane.keys, pane.closed)
	}
}

func TestAnswerClaudeModalRefusesAnAmbiguousOption(t *testing.T) {
	pane := &fakeChoicePane{modal: true}
	if _, _, err := pane.client().AnswerClaudeModal(context.Background(), "lab", "continue"); err == nil || len(pane.keys) != 0 {
		t.Fatalf("err %v keys %v", err, pane.keys)
	}
}

// fakeAccountFlow draws Claude Code 2.1.345's account selection (lower-case
// footer) and, after "Continue, and don't ask again", its confirmation with
// the cursor on "Go Back"; boxed draws both inside a rounded box.
type fakeAccountFlow struct {
	screen int // 0 selection, 1 confirmation, 2 closed
	cursor int
	boxed  bool
	rule   string // the rule over an unboxed screen; "" is "─"
	keys   []string
}

func (f *fakeAccountFlow) draw() string {
	var title, footer string
	var options []string
	switch f.screen {
	case 0:
		title, footer = "This session belongs to another account", "enter to confirm · esc to exit"
		options = []string{"Exit Claude Code", "Change login", "Copy to azra and continue", "Continue, and don't ask again for tuna → azra"}
	case 1:
		title, footer = "Continue this session as azra?", "enter to confirm · esc to cancel"
		options = []string{"Continue", "Go Back"}
	default:
		return "────\n❯ \n────\n  bypass permissions on\n"
	}
	rows := []string{" " + title, "", " The session was started by tuna.", ""}
	for i, option := range options {
		mark := "  "
		if i == f.cursor {
			mark = "❯ "
		}
		rows = append(rows, fmt.Sprintf(" %s%d. %s", mark, i+1, option))
	}
	rows = append(rows, "", " "+footer)
	var b strings.Builder
	b.WriteString("● Done.\n\n")
	if !f.boxed {
		rule := f.rule
		if rule == "" {
			rule = "─"
		}
		b.WriteString(strings.Repeat(rule, 30) + "\n")
		for _, row := range rows {
			b.WriteString(row + "\n")
		}
		return b.String()
	}
	b.WriteString("╭──────────────────────────────────────────────────────╮\n")
	for _, row := range rows {
		fmt.Fprintf(&b, "│%-54s│\n", row)
	}
	b.WriteString("╰──────────────────────────────────────────────────────╯\n")
	return b.String()
}

func (f *fakeAccountFlow) client() *Client {
	return &Client{Sleep: func(time.Duration) {}, exec: func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
		switch args[0] {
		case "capture-pane":
			return []byte(f.draw()), nil
		case "send-keys":
			key := args[len(args)-1]
			f.keys = append(f.keys, key)
			switch key {
			case "Down":
				f.cursor++
			case "Up":
				f.cursor--
			case "Enter":
				if f.screen == 0 && f.cursor == 3 {
					f.screen, f.cursor = 1, 1
				} else if f.screen == 1 && f.cursor == 0 {
					f.screen = 2
				}
			}
		}
		return nil, nil
	}}
}

func TestAnswerClaudeChoiceFollowsTheAccountSelectionToItsConfirmation(t *testing.T) {
	policy := ChoicePolicy{Answers: append([]ChoiceAnswer{
		{Title: "This session belongs to another account", Option: "Continue, and don't ask again"},
		{Title: "Continue this session as", Option: "Continue"},
	}, DefaultChoiceAnswers...)}
	for _, flow := range []*fakeAccountFlow{{}, {rule: "▔"}, {boxed: true}} {
		boxed := fmt.Sprintf("%v/%q", flow.boxed, flow.rule)
		if title, ok := ClaudeChoiceScreen(flow.draw()); !ok || title != "This session belongs to another account" {
			t.Fatalf("layout %s: screen not recognized: %q %v\n%s", boxed, title, ok, flow.draw())
		}
		choice, what, err := flow.client().AnswerClaudeChoice(context.Background(), "lab", policy)
		if err != nil || choice.Title != "This session belongs to another account" || flow.screen != 2 {
			t.Fatalf("layout %s: choice %+v what %q err %v screen %d keys %v", boxed, choice, what, err, flow.screen, flow.keys)
		}
		if !slices.Equal(flow.keys, []string{"Down", "Down", "Down", "Enter", "Up", "Enter"}) {
			t.Fatalf("layout %s: keys %v", boxed, flow.keys)
		}
		if !strings.Contains(what, `then "Continue this session as azra?": picked "Continue"`) {
			t.Fatalf("layout %s: what %q", boxed, what)
		}
	}
}

func TestParseClaudeModalReadsALowerCaseFooter(t *testing.T) {
	flow := &fakeAccountFlow{screen: 1, cursor: 1, boxed: true}
	choice, ok := ParseClaudeModal(flow.draw())
	if !ok || choice.Title != "Continue this session as azra?" || choice.Cursor != 1 || !slices.Equal(choice.Options, []string{"Continue", "Go Back"}) {
		t.Fatalf("%v %+v", ok, choice)
	}
}

// accountSelection2_1_345 is the account selection as Claude Code 2.1.345
// drew it (addresses replaced): an eighth-block rule, no option numbers.
const accountSelection2_1_345 = `● Working on it.

▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔
  This session belongs to another account

  Started as    old@example.com (Org)
  Logged in as  new@example.com (Org)

  ❯ Exit Claude Code
    Change login
    Copy to new@example.com (Org) and continue
    Continue, and don't ask again for old@example.com (Org) → new@example.com (Org)


  Enter to confirm · Esc to exit
`

func TestTheRealAccountSelectionIsAnswered(t *testing.T) {
	title, ok := ClaudeChoiceScreen(accountSelection2_1_345)
	if !ok || title != "This session belongs to another account" {
		t.Fatalf("%q %v", title, ok)
	}
	choice, _ := ParseClaudeChoice(accountSelection2_1_345)
	policy := ChoicePolicy{Answers: []ChoiceAnswer{{Title: "This session belongs to another account", Option: "Continue, and don't ask again"}}}
	keys, what, err := policy.Plan(choice)
	if err != nil || !slices.Equal(keys, []string{"Down", "Down", "Down", "Enter"}) || !strings.HasPrefix(what, `picked "Continue, and don't ask again for old@example.com`) {
		t.Fatalf("%+v: %v %q %v", choice, keys, what, err)
	}
}
