package daemon

import (
	"context"
	"errors"
	"sync"

	bptmux "blueprint/internal/tmux"
)

const claudeChoiceJob = "claude-choice"

// claudeChoiceMemory keeps the screens already reported, so a screen left to
// a person is alarmed about once, not every sweep.
type claudeChoiceMemory struct {
	mu       sync.Mutex
	reported map[string]string // session -> title
}

// claudeChoicePass answers the Claude choice screens on the machine's Claude
// panes under the configured policy (config claudeChoices), and dismisses
// Antigravity's inline CLI experience survey ([0] Skip) on agy panes. Both
// screens draw in place of the composer and block message delivery until
// dismissed. A screen bp has no answer for is alarmed about once.
func (s *Service) claudeChoicePass(ctx context.Context) error {
	policy := s.config.ClaudeChoices.Policy()
	sessions, err := s.tmux.Sessions(ctx)
	if err != nil {
		return err
	}
	s.choices.mu.Lock()
	defer s.choices.mu.Unlock()
	if s.choices.reported == nil {
		s.choices.reported = map[string]string{}
	}
	showing := map[string]bool{}
	for _, session := range sessions {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		process, err := s.tmux.PaneProcess(ctx, session)
		if err != nil {
			continue
		}
		if process.Command == "agy" {
			pane, err := s.tmux.Capture(ctx, session)
			if err != nil || !bptmux.AgyFeedbackSurvey(pane) {
				continue
			}
			const surveyTitle = "Antigravity feedback survey"
			showing[session] = true
			if s.choices.reported[session] == surveyTitle {
				continue
			}
			release, err := bptmux.AcquirePaneLock(s.config.MsgqRoot, session)
			if err != nil {
				continue // a delivery holds the pane; the next sweep tries again
			}
			dismissed, err := s.tmux.DismissAgyFeedbackSurvey(ctx, session)
			release()
			if err == nil && dismissed {
				s.log.Printf("%s: %s: dismissed %s with [0] Skip", claudeChoiceJob, session, surveyTitle)
				delete(showing, session)
			} else if err != nil {
				s.choices.reported[session] = surveyTitle
				s.alarm(claudeChoiceJob, "bp: dismissing "+surveyTitle+" on "+session+" failed: "+err.Error()+"; press 0 in the pane")
			}
			continue
		}
		if policy == nil || process.Command != "claude" {
			continue
		}
		pane, err := s.tmux.Capture(ctx, session)
		if err != nil {
			continue
		}
		seen, ok := bptmux.ParseClaudeChoice(pane)
		if !ok {
			continue
		}
		showing[session] = true
		if s.choices.reported[session] == seen.Title {
			continue
		}
		release, err := bptmux.AcquirePaneLock(s.config.MsgqRoot, session)
		if err != nil {
			continue // a delivery holds the pane; the next sweep tries again
		}
		choice, what, err := s.tmux.AnswerClaudeChoice(ctx, session, *policy)
		release()
		switch {
		case err == nil && choice.Title != "":
			s.log.Printf("%s: %s: Claude choice screen %q: %s", claudeChoiceJob, session, choice.Title, what)
			delete(showing, session)
		case errors.Is(err, bptmux.ErrChoiceLeft):
			s.choices.reported[session] = choice.Title
			s.alarm(claudeChoiceJob, "bp: "+session+" is showing a Claude choice screen (\""+choice.Title+"\") bp has no answer for ("+err.Error()+"); messages to it wait until a person answers it, or add an answer under claudeChoices.answers in the bp config")
		case err != nil:
			s.choices.reported[session] = seen.Title
			s.alarm(claudeChoiceJob, "bp: answering the Claude choice screen (\""+seen.Title+"\") on "+session+" failed: "+err.Error()+"; answer it in the pane")
		}
	}
	for session := range s.choices.reported {
		if !showing[session] {
			delete(s.choices.reported, session)
		}
	}
	return nil
}
