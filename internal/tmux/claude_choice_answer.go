package tmux

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ClaudeChoice is a Claude Code choice screen read from a pane: its title, the
// option labels top to bottom (without the cursor mark or a "1." number), the
// highlighted option and the footer.
type ClaudeChoice struct {
	Title   string
	Options []string
	Cursor  int
	Footer  string
}

// ChoiceAnswer is the option bp picks on a Claude choice screen whose title
// starts with Title; Option is the start of the label to pick. Both compare
// case-insensitively.
type ChoiceAnswer struct {
	Title  string `json:"title" yaml:"title"`
	Option string `json:"option" yaml:"option"`
}

// DefaultChoiceAnswers are the answers bp knows without configuration. Each
// keeps what the person already has: the 2.1.334 autocompact notice offers to
// lower the compaction threshold, and "Keep" leaves it where it was.
var DefaultChoiceAnswers = []ChoiceAnswer{
	{Title: "Autocompact now defaults to", Option: "Keep"},
}

// ChoicePolicy says how bp treats Claude choice screens. Answers are tried in
// order; a screen no answer names is closed with Esc when its footer says
// "Esc to close" (a notice, which closing leaves unchanged) unless
// LeaveUnknown is set. A screen whose footer offers anything else stays for a
// person.
type ChoicePolicy struct {
	Answers      []ChoiceAnswer
	LeaveUnknown bool
}

// ErrChoiceLeft says the screen is one bp leaves to a person.
var ErrChoiceLeft = errors.New("bp has no answer for this choice screen")

var choiceNumber = regexp.MustCompile(`^\d+\.\s+`)

// ParseClaudeChoice reads the choice screen ClaudeChoiceScreen recognizes.
// The options are the rows around the "❯" row whose text starts in the same
// column as the highlighted label; the body text above them starts further
// left, which is what separates the two even without a blank row.
func ParseClaudeChoice(pane string) (ClaudeChoice, bool) {
	title, ok := ClaudeChoiceScreen(pane)
	if !ok {
		return ClaudeChoice{}, false
	}
	lines := choiceLines(pane)
	last := lastText(lines)
	cursor := -1
	for i := last - 1; i >= 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "❯") {
			cursor = i
			break
		}
	}
	if cursor < 0 {
		return ClaudeChoice{}, false
	}
	return choiceBody(lines, cursor, last, title, strings.TrimSpace(lines[last])), true
}

// ParseClaudeModal reads any Claude Code selection drawn at the bottom of the
// pane, not only the screens ClaudeChoiceScreen knows: an option cursor "❯"
// within the last rows, a footer naming Enter or Esc among the last three
// text rows, and no composer between them. The title is the first text row
// under the nearest rule above the cursor ("" when there is none). Used where
// an answer is named explicitly (bp answer, a configured title); it is too
// loose to justify an Esc on its own.
func ParseClaudeModal(pane string) (ClaudeChoice, bool) {
	if choice, ok := ParseClaudeChoice(pane); ok {
		return choice, true
	}
	lines := choiceLines(pane)
	last := lastText(lines)
	if last < 0 {
		return ClaudeChoice{}, false
	}
	footer := -1
	for i, seen := last, 0; i >= 0 && seen < 3; i-- {
		text := strings.TrimSpace(lines[i])
		if text == "" {
			continue
		}
		seen++
		if lower := strings.ToLower(text); strings.Contains(lower, "enter to ") || strings.Contains(lower, "esc to ") {
			footer = i
			break
		}
	}
	if footer < 0 {
		return ClaudeChoice{}, false
	}
	cursor := -1
	for i := footer - 1; i >= 0 && i >= footer-25; i-- {
		text := strings.TrimSpace(lines[i])
		if isChoiceRule(text) {
			break
		}
		for _, marker := range []string{"-- INSERT --", "-- NORMAL --", "bypass permissions on", "? for shortcuts"} {
			if strings.Contains(text, marker) {
				return ClaudeChoice{}, false
			}
		}
		if strings.HasPrefix(text, "❯") {
			cursor = i
			break
		}
	}
	if cursor < 0 || strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[cursor]), "❯")) == "" {
		return ClaudeChoice{}, false
	}
	title := ""
	for i := cursor - 1; i >= 0 && i >= cursor-40; i-- {
		if isChoiceRule(strings.TrimSpace(lines[i])) {
			for j := i + 1; j < cursor; j++ {
				if text := strings.TrimSpace(lines[j]); text != "" {
					title = text
					break
				}
			}
			break
		}
	}
	return choiceBody(lines, cursor, footer, title, strings.TrimSpace(lines[footer])), true
}

func lastText(lines []string) int {
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			return i
		}
	}
	return -1
}

// choiceBody collects the option rows around the cursor row: the rows whose
// text starts in the highlighted label's column, up to the footer.
func choiceBody(lines []string, cursor, footer int, title, footerText string) ClaudeChoice {
	mark := strings.Index(lines[cursor], "❯")
	after := lines[cursor][mark+len("❯"):]
	column := utf8.RuneCountInString(lines[cursor][:mark]) + 1 + utf8.RuneCountInString(after) - utf8.RuneCountInString(strings.TrimLeft(after, " "))
	option := func(line string) (string, bool) {
		text := strings.TrimLeft(line, " ")
		if text == "" || utf8.RuneCountInString(line)-utf8.RuneCountInString(text) != column {
			return "", false
		}
		return choiceNumber.ReplaceAllString(strings.TrimSpace(text), ""), true
	}
	choice := ClaudeChoice{Title: title, Footer: footerText}
	var above []string
	for i := cursor - 1; i >= 0; i-- {
		label, ok := option(lines[i])
		if !ok {
			break
		}
		above = append([]string{label}, above...)
	}
	choice.Options = append(choice.Options, above...)
	choice.Cursor = len(above)
	choice.Options = append(choice.Options, choiceNumber.ReplaceAllString(strings.TrimSpace(after), ""))
	for i := cursor + 1; i < footer; i++ {
		label, ok := option(lines[i])
		if !ok {
			break
		}
		choice.Options = append(choice.Options, label)
	}
	return choice
}

// Plan returns the keys that answer choice under the policy and a short
// description of the answer, or ErrChoiceLeft.
func (p ChoicePolicy) Plan(choice ClaudeChoice) ([]string, string, error) {
	title := strings.ToLower(choice.Title)
	for _, answer := range p.Answers {
		if answer.Title == "" || !strings.HasPrefix(title, strings.ToLower(answer.Title)) {
			continue
		}
		for i, label := range choice.Options {
			if !strings.HasPrefix(strings.ToLower(label), strings.ToLower(answer.Option)) {
				continue
			}
			return choiceKeys(choice.Cursor, i), "picked \"" + label + "\"", nil
		}
		return nil, "", fmt.Errorf("%w: no option starts with %q", ErrChoiceLeft, answer.Option)
	}
	if !p.LeaveUnknown && strings.Contains(strings.ToLower(choice.Footer), "esc to close") {
		return []string{"Escape"}, "closed it with Esc", nil
	}
	return nil, "", ErrChoiceLeft
}

// AnswerClaudeChoice answers the Claude choice screen on session under the
// policy: it moves the cursor one row at a time, checks the highlighted label
// before Enter, and checks afterwards that the screen is gone. It returns
// the screen it found (Title "" when there was none) and what it did.
// The caller holds the pane lock.
func (c *Client) AnswerClaudeChoice(ctx context.Context, session string, policy ChoicePolicy) (ClaudeChoice, string, error) {
	choice, what, err := c.answerScreen(ctx, session, ParseClaudeChoice, policy.Plan)
	// One answer can open the next screen: the account selection's "Continue,
	// and don't ask again" asks "Continue this session as <account>?". Up to
	// two follow-ups the policy names are answered at once; one it leaves is
	// for the next sweep (and its alarm).
	for step := 0; err == nil && what != "" && step < 2; step++ {
		c.sleep(time.Second)
		next, nextWhat, nextErr := c.answerScreen(ctx, session, ParseClaudeChoice, policy.Plan)
		if (next.Title == "" && len(next.Options) == 0) || errors.Is(nextErr, ErrChoiceLeft) {
			break
		}
		what += "; then \"" + next.Title + "\": " + nextWhat
		err = nextErr
	}
	return choice, what, err
}

// AnswerClaudeModal picks option on the selection Claude Code shows at the
// bottom of session (see ParseClaudeModal): an option number ("2"), a label
// equal to the option, or the start of exactly one label, case ignored. It
// checks the highlighted row before Enter and that the selection is gone
// afterwards, like AnswerClaudeChoice. With no selection showing it returns
// an empty ClaudeChoice and no error.
func (c *Client) AnswerClaudeModal(ctx context.Context, session, option string) (ClaudeChoice, string, error) {
	return c.answerScreen(ctx, session, ParseClaudeModal, func(choice ClaudeChoice) ([]string, string, error) {
		index, err := PickChoiceOption(choice, option)
		if err != nil {
			return nil, "", err
		}
		return choiceKeys(choice.Cursor, index), "picked \"" + choice.Options[index] + "\"", nil
	})
}

// PickChoiceOption finds the option the caller named: its number, its label,
// or the start of exactly one label, case ignored.
func PickChoiceOption(choice ClaudeChoice, option string) (int, error) {
	want := strings.ToLower(strings.TrimSpace(option))
	if want == "" {
		return 0, errors.New("name an option")
	}
	if n, err := strconv.Atoi(want); err == nil {
		if n < 1 || n > len(choice.Options) {
			return 0, fmt.Errorf("there is no option %d (options: %s)", n, listOptions(choice))
		}
		return n - 1, nil
	}
	var matches []int
	for i, label := range choice.Options {
		lower := strings.ToLower(label)
		if lower == want {
			return i, nil
		}
		if strings.HasPrefix(lower, want) {
			matches = append(matches, i)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return 0, fmt.Errorf("no option starts with %q (options: %s)", option, listOptions(choice))
	}
	return 0, fmt.Errorf("%q starts more than one option; name it by number (options: %s)", option, listOptions(choice))
}

func listOptions(choice ClaudeChoice) string {
	parts := make([]string, len(choice.Options))
	for i, label := range choice.Options {
		parts[i] = fmt.Sprintf("%d. %s", i+1, label)
	}
	return strings.Join(parts, "; ")
}

func choiceKeys(from, to int) []string {
	var keys []string
	for step := from; step < to; step++ {
		keys = append(keys, "Down")
	}
	for step := from; step > to; step-- {
		keys = append(keys, "Up")
	}
	return append(keys, "Enter")
}

// answerScreen reads the screen with parse, sends the keys plan returns and
// confirms the result: before Enter the highlighted option must be the one
// planned, and afterwards that screen (same title and options) must be gone.
func (c *Client) answerScreen(ctx context.Context, session string, parse func(string) (ClaudeChoice, bool), plan func(ClaudeChoice) ([]string, string, error)) (ClaudeChoice, string, error) {
	pane, err := c.Capture(ctx, session)
	if err != nil {
		return ClaudeChoice{}, "", err
	}
	choice, ok := parse(pane)
	if !ok {
		return ClaudeChoice{}, "", nil
	}
	keys, what, err := plan(choice)
	if err != nil {
		return choice, "", err
	}
	target := ""
	if keys[len(keys)-1] == "Enter" {
		target = strings.TrimSuffix(strings.TrimPrefix(what, "picked \""), "\"")
	}
	same := func(now ClaudeChoice) bool {
		return now.Title == choice.Title && strings.Join(now.Options, "\n") == strings.Join(choice.Options, "\n")
	}
	for i, key := range keys {
		if key == "Enter" {
			pane, err := c.Capture(ctx, session)
			if err != nil {
				return choice, "", err
			}
			now, ok := parse(pane)
			if !ok || !same(now) || now.Cursor >= len(now.Options) || now.Options[now.Cursor] != target {
				return choice, "", fmt.Errorf("the highlighted option is not %q before Enter; bp stopped without confirming", target)
			}
		}
		if _, err := c.run(ctx, nil, "send-keys", "-t", "="+session+":", key); err != nil {
			return choice, "", err
		}
		if i < len(keys)-1 {
			c.sleep(300 * time.Millisecond)
		}
	}
	for wait := 0; wait < 6; wait++ {
		c.sleep(500 * time.Millisecond)
		pane, err := c.Capture(ctx, session)
		if err != nil {
			return choice, what, err
		}
		if now, ok := parse(pane); !ok || !same(now) {
			return choice, what, nil
		}
	}
	return choice, what, fmt.Errorf("the choice screen %q is still showing after bp %s", choice.Title, what)
}

func (c *Client) sleep(d time.Duration) {
	if c.Sleep != nil {
		c.Sleep(d)
		return
	}
	time.Sleep(d)
}
