package tmux

import (
	"context"
	"errors"
	"fmt"
	"regexp"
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
	lines := strings.Split(ansiSeq.ReplaceAllString(pane, ""), "\n")
	last := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			last = i
			break
		}
	}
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
	choice := ClaudeChoice{Title: title, Footer: strings.TrimSpace(lines[last])}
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
	for i := cursor + 1; i < last; i++ {
		label, ok := option(lines[i])
		if !ok {
			break
		}
		choice.Options = append(choice.Options, label)
	}
	return choice, true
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
			var keys []string
			for step := choice.Cursor; step < i; step++ {
				keys = append(keys, "Down")
			}
			for step := choice.Cursor; step > i; step-- {
				keys = append(keys, "Up")
			}
			return append(keys, "Enter"), "picked \"" + label + "\"", nil
		}
		return nil, "", fmt.Errorf("%w: no option starts with %q", ErrChoiceLeft, answer.Option)
	}
	if !p.LeaveUnknown && strings.Contains(choice.Footer, "Esc to close") {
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
	pane, err := c.Capture(ctx, session)
	if err != nil {
		return ClaudeChoice{}, "", err
	}
	choice, ok := ParseClaudeChoice(pane)
	if !ok {
		return ClaudeChoice{}, "", nil
	}
	keys, what, err := policy.Plan(choice)
	if err != nil {
		return choice, "", err
	}
	target := ""
	if keys[len(keys)-1] == "Enter" {
		target = strings.TrimSuffix(strings.TrimPrefix(what, "picked \""), "\"")
	}
	for i, key := range keys {
		if key == "Enter" {
			pane, err := c.Capture(ctx, session)
			if err != nil {
				return choice, "", err
			}
			now, ok := ParseClaudeChoice(pane)
			if !ok || now.Title != choice.Title || now.Cursor >= len(now.Options) || now.Options[now.Cursor] != target {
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
		if now, ok := ParseClaudeChoice(pane); !ok || now.Title != choice.Title {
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
