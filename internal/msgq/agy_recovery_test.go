package msgq

import (
	"context"
	"strings"
	"testing"
	"time"

	bptmux "blueprint/internal/tmux"
)

func agyIdlePane(body string) string {
	return "Antigravity CLI\nready\n────────────────────\n> " + body + "\n────────────────────\n-- INSERT --   Gemini 4 Neon · high\nbp agy · idle\n"
}

func TestAgyRecoverySubmitsHangingVerbatimAndChips(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, tc := range []struct {
		name     string
		message  string
		paneBody string
		isChip   bool
	}{
		{
			name:     "verbatim hanging paste",
			message:  "[lead] please finish the agy composer delivery audit and report back",
			paneBody: "[lead] please finish the agy composer delivery audit and report back",
		},
		{
			name:     "multiline agy paste chip",
			message:  "[lead] " + strings.Repeat("line\n", 14) + "final line of the note",
			paneBody: "[Pasted text #1 +15 lines]",
			isChip:   true,
		},
		{
			name:     "char-count agy paste chip",
			message:  "[lead] " + strings.Repeat("x", 1200),
			paneBody: "[Pasted text #2 1207 chars]",
			isChip:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := New(t.TempDir())
			current := now
			q.Now = func() time.Time { return current }
			q.Binding = func(string) string { return "agy:12345678-1234-1234-1234-123456789abc:42" }
			q.RuntimeBlock = func(string, bool) string { return "" }
			q.HasTranscript = func(string) bool { return true }
			q.CanWitness = func(string) bool { return true }
			witnessed := false
			q.Witness = func(string, string, time.Time) bool { return witnessed }

			target := &fakeTarget{
				alive:   true,
				pane:    agyIdlePane(""),
				sendErr: bptmux.ErrUnverified,
			}
			// Simulate paste landing in composer without verified submit.
			origSend := target.sendErr
			_ = origSend
			id, err := q.Enqueue("lab-agy", "lead", tc.message)
			if err != nil {
				t.Fatal(err)
			}
			if err := q.Dispatch(context.Background(), target, nil); err != nil {
				t.Fatal(err)
			}
			// Now composer holds the unsubmitted paste (verbatim or chip).
			target.pane = agyIdlePane(tc.paneBody)
			current = current.Add(screenSettleGrace + time.Second)
			if err := q.Dispatch(context.Background(), target, nil); err != nil {
				t.Fatal(err)
			}
			if tc.isChip {
				if target.chipEnters != 1 {
					t.Fatalf("chipEnters=%d, want 1", target.chipEnters)
				}
				// Chip Enter waits for transcript witness; once witnessed it closes delivered.
				witnessed = true
				current = current.Add(time.Second)
				if err := q.Dispatch(context.Background(), target, nil); err != nil {
					t.Fatal(err)
				}
				status, ok := q.Finished(id)
				if !ok || !IsVerifiedDelivery(status) {
					t.Fatalf("finished=%v status=%q, want verified delivery", ok, status)
				}
			} else {
				if len(target.submitted) != 1 {
					t.Fatalf("SubmitStuck calls=%d, want 1", len(target.submitted))
				}
				status, ok := q.Finished(id)
				if !ok || status != "delivered (hanging paste completed)" {
					t.Fatalf("finished=%v status=%q, want delivered (hanging paste completed)", ok, status)
				}
			}
		})
	}
}

func TestAgyQClearErasesChipsAndVerbatimLeftovers(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, tc := range []struct {
		name     string
		message  string
		paneBody string
		wantChip bool
	}{
		{
			name:     "verbatim leftover",
			message:  "[lead] leftover agy text that should be cleared cleanly by qclear",
			paneBody: "[lead] leftover agy text that should be cleared cleanly by qclear",
		},
		{
			name:     "multiline chip leftover",
			message:  "[lead] " + strings.Repeat("row\n", 14) + "last",
			paneBody: "[Pasted text #1 +15 lines]",
			wantChip: true,
		},
		{
			name:     "char chip leftover",
			message:  "[lead] " + strings.Repeat("k", 1100),
			paneBody: "[Pasted text #1 1107 chars]",
			wantChip: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := New(t.TempDir())
			current := now
			q.Now = func() time.Time { return current }
			q.Binding = func(string) string { return "agy:12345678-1234-1234-1234-123456789abc:42" }
			q.RuntimeBlock = func(string, bool) string { return "" }
			q.TurnOpen = func(string) bool { return false }
			q.CanWitness = func(string) bool { return true }
			q.Witness = func(string, string, time.Time) bool { return false }

			target := &eraseTarget{
				fakeTarget: &fakeTarget{
					alive:   true,
					pane:    agyIdlePane(""),
					sendErr: bptmux.ErrUnverified,
				},
			}
			id, err := q.Enqueue("lab-agy", "lead", tc.message)
			if err != nil {
				t.Fatal(err)
			}
			if err := q.Dispatch(context.Background(), target, nil); err != nil {
				t.Fatal(err)
			}
			target.pane = agyIdlePane(tc.paneBody)
			current = current.Add(screenSettleGrace + time.Second)
			res, err := q.ClearLeftover(context.Background(), target, id, LeftoverOptions{
				Actor:     "owner",
				Authorize: func(Message) error { return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != LeftoverCleared || res.Chip != tc.wantChip {
				t.Fatalf("outcome=%v chip=%v detail=%q checks=%+v", res.Outcome, res.Chip, res.Detail, res.Checks)
			}
		})
	}
}

type surveyDismissTarget struct {
	*fakeTarget
	dismissCalls int
	afterDismiss string
}

func (s *surveyDismissTarget) DismissAgyFeedbackSurvey(_ context.Context, _ string) (bool, error) {
	s.dismissCalls++
	s.pane = s.afterDismiss
	return true, nil
}

func TestAgyDispatchDismissesFeedbackSurveyAndDelivers(t *testing.T) {
	q := New(t.TempDir())
	q.Binding = func(string) string { return "agy:12345678-1234-1234-1234-123456789abc:42" }
	surveyPane := "Response text\n\nHow's the CLI experience so far? Help us improve:\n[1] Good  [2] Fine  [3] Bad  [0] Skip\n\n-- INSERT -- ? for shortcuts   Gemini 4 Neon · high\nbp agy · idle\n"
	target := &surveyDismissTarget{
		fakeTarget: &fakeTarget{
			alive: true,
			pane:  surveyPane,
		},
		afterDismiss: agyIdlePane(""),
	}
	q.RuntimeBlock = func(string, bool) string {
		if bptmux.AgyFeedbackSurvey(target.pane) {
			return "Antigravity feedback survey is open"
		}
		return ""
	}
	id, err := q.Enqueue("server-necati-agy", "whatsapp", "ping after survey")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Dispatch(context.Background(), target, nil); err != nil {
		t.Fatal(err)
	}
	if target.dismissCalls != 1 {
		t.Fatalf("dismissCalls=%d, want 1", target.dismissCalls)
	}
	status, ok := q.Finished(id)
	if !ok || !IsVerifiedDelivery(status) {
		t.Fatalf("finished=%v status=%q, want verified delivery right after survey skip", ok, status)
	}
}
