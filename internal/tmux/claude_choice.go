package tmux

import (
	"strings"
)

// BlockedByClaudeChoice is the reason a Claude pane shows while a choice
// screen Claude Code drew on its own is open in place of the composer (for
// example the 2.1.334 startup notice "Autocompact now defaults to 400k
// tokens" with Apply / Keep options). The daemon answers the ones the
// choice policy names within a few minutes (claude_choice_answer.go); any
// other stays for a person.
const BlockedByClaudeChoice = "Claude is showing a choice screen; bp answers known ones within a few minutes, otherwise answer it in the pane"

// ClaudeChoiceScreen recognizes a Claude Code choice screen at the bottom of
// the pane and returns its title. The layout, measured with 2.1.334:
//
//	──────────────────────────────────────────
//	  Autocompact now defaults to 400k tokens
//	  Auto will now compact near 400k tokens instead of 1M. ...
//	  ❯ Apply (all models)
//	    Apply (Haiku 5.5 only)
//	    Keep 300k
//	  Enter to confirm · Esc to close
//
// The footer must be the last text row, a "❯" option must sit between the
// rule and the footer, and no composer footer may be on screen. The title is
// the first text row under the rule. The Esc wording varies ("close",
// "cancel"), so either is accepted.
func ClaudeChoiceScreen(pane string) (string, bool) {
	lines := strings.Split(ansiSeq.ReplaceAllString(pane, ""), "\n")
	last := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			last = i
			break
		}
	}
	if last < 0 {
		return "", false
	}
	footer := strings.TrimSpace(lines[last])
	if !strings.HasPrefix(footer, "Enter to confirm · Esc to ") && !strings.HasPrefix(footer, "Enter to select · Esc to ") {
		return "", false
	}
	rule, cursor := -1, -1
	for i := last - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if isComposerBorder(line) {
			rule = i
			break
		}
		for _, marker := range []string{"-- INSERT --", "-- NORMAL --", "bypass permissions on"} {
			if strings.Contains(line, marker) {
				return "", false
			}
		}
		if strings.HasPrefix(line, "❯") {
			if cursor >= 0 {
				return "", false
			}
			cursor = i
		}
	}
	if rule < 0 || cursor < 0 {
		return "", false
	}
	for i := rule + 1; i < cursor; i++ {
		if title := strings.TrimSpace(lines[i]); title != "" {
			return title, true
		}
	}
	return "", false
}
