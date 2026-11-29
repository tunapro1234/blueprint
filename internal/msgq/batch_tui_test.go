package msgq

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"blueprint/internal/messagetext"
	bptmux "blueprint/internal/tmux"
)

// tuiTarget is one Claude pane driven through the real decisions of the tmux
// client: Send asks exactly what resolveStuckPaste asks (ComposerFilled, then
// PasteVerdict on the message and the target's pending texts, then for a
// damaged verdict the ClearOwned check clearWithCtrlU makes before its first
// C-u), and the recovery keys ask what SubmitStuck, SubmitStuckChip,
// ClearDelivered and ClearStuckChip ask. The screen is rendered from what the
// composer really holds; every key is recorded; Enter moves the composer's
// real content into the transcript. Losses and duplicates are therefore
// counted, not argued.
type tuiTarget struct {
	q          *Queue
	composer   string
	chips      bool // a multi-line paste shows as a chip
	sticky     bool // a paste's Enter does not register: ErrUnverified, the text stays
	transcript *transcriptWitness
	keys       []string
	elsewhere  []string
}

func (p *tuiTarget) render() string {
	switch {
	case p.composer == "":
		return deepPane("")
	case p.chips && strings.Contains(p.composer, "\n"):
		return deepPane(chipFor(p.composer))
	}
	return deepPane(p.composer)
}

func (p *tuiTarget) enter() {
	p.keys = append(p.keys, "Enter")
	p.transcript.prompts = append(p.transcript.prompts, p.composer)
	p.composer = ""
}

func (p *tuiTarget) ctrlU() {
	p.keys = append(p.keys, "C-u")
	p.composer = ""
}

func (p *tuiTarget) paste(text string) error {
	p.keys = append(p.keys, "paste")
	p.composer = text
	if p.sticky {
		return bptmux.ErrUnverified
	}
	p.enter()
	return nil
}

// pendingTexts is what the client offers resolveStuckPaste as "ours": the
// pending texts to this target (Queue.PendingFor without its lock, which the
// dispatch pass already holds).
func (p *tuiTarget) pendingTexts(to string) []string {
	records, _, _ := p.q.pendingRecords()
	var texts []string
	for _, rec := range records {
		if rec.To == to && !rec.Cleanup && messagetext.Validate(rec.Wire()) == nil && messagetext.Label(rec.From) == nil {
			texts = append(texts, rec.Wire())
		}
	}
	return texts
}

// Every session exists, but only "target" is this pane: what goes to other
// agents (sender notices) is recorded in elsewhere and never lands here.
func (p *tuiTarget) HasSession(context.Context, string) bool { return true }
func (p *tuiTarget) Capture(_ context.Context, session string) (string, error) {
	if session != "target" {
		return deepPane(""), nil
	}
	return p.render(), nil
}
func (p *tuiTarget) CaptureAnsi(ctx context.Context, session string) (string, error) {
	return p.Capture(ctx, session)
}

func (p *tuiTarget) Send(_ context.Context, to, text string) error {
	if to != "target" {
		p.elsewhere = append(p.elsewhere, to+": "+text)
		return nil
	}
	pane := p.render()
	if bptmux.Busy(pane) {
		return bptmux.ErrBusy
	}
	if bptmux.ComposerFilled(pane) {
		texts := append([]string{text}, p.pendingTexts(to)...)
		verdict, matched := bptmux.PasteVerdict(pane, texts)
		switch verdict {
		case "exact":
			p.enter()
			if matched == text {
				return nil
			}
		case "damaged":
			if _, ok := bptmux.ClearOwned(pane, texts); !ok {
				return bptmux.ErrTyping
			}
			p.ctrlU()
		default:
			return bptmux.ErrTyping
		}
	}
	return p.paste(text)
}

func (p *tuiTarget) SendForce(ctx context.Context, to, text string) error {
	return p.Send(ctx, to, text)
}

func (p *tuiTarget) SubmitStuck(_ context.Context, _ string, texts []string) (bool, error) {
	if !bptmux.ExactPaste(p.render(), texts) {
		return false, nil
	}
	p.enter()
	return true, nil
}

func (p *tuiTarget) SubmitStuckChip(_ context.Context, _ string, text string) (bool, error) {
	if !bptmux.ClaudeChipFor(p.render(), text) {
		return false, nil
	}
	p.enter()
	return true, nil
}

func (p *tuiTarget) ClearDelivered(_ context.Context, _ string, texts []string) (bool, error) {
	pane := p.render()
	if !bptmux.ComposerFilled(pane) {
		return false, nil
	}
	if _, ours := bptmux.StuckPaste(pane, texts); !ours {
		return false, nil
	}
	if _, ok := bptmux.ClearOwned(pane, texts); !ok {
		return false, bptmux.ErrTyping
	}
	p.ctrlU()
	return true, nil
}

func (p *tuiTarget) ClearStuckChip(_ context.Context, _ string, text string) (bool, error) {
	if !bptmux.ClaudeChipFor(p.render(), text) {
		return false, nil
	}
	p.ctrlU()
	return true, nil
}

func (p *tuiTarget) RequireAgentPane(context.Context, string) error { return nil }

func dispatchTUI(t *testing.T, q *Queue, pane *tuiTarget) {
	t.Helper()
	if err := q.Dispatch(context.Background(), pane, nil); err != nil {
		t.Fatal(err)
	}
}

// copies counts how often text reached the agent.
func (p *tuiTarget) copies(text string) int {
	n := 0
	for _, prompt := range p.transcript.prompts {
		n += strings.Count(prompt, text)
	}
	return n
}

// combinedForms are the three shapes a combined paste can sit in a composer
// in: plain text, text whose head carries a wide character (the classifier's
// lenient case), and a chip.
var combinedForms = []struct {
	name  string
	texts []string
	chips bool
}{
	{"text", batchTexts[:3], false},
	{"wide head", []string{
		"[alpha] first synthetic note ✅ for the combined delivery test",
		"[beta] second synthetic note for the combined delivery test",
		"[gamma] third synthetic note for the combined delivery test",
	}, false},
	{"chip", batchTexts[:3], true},
}

// stuckCombinedPaste pastes texts as one combined prompt whose Enter never
// registers: the combined text stays in the composer.
func stuckCombinedPaste(t *testing.T, now *time.Time, texts []string, chips bool) (*Queue, *tuiTarget, []string, string) {
	t.Helper()
	transcript := &transcriptWitness{}
	q := batchQueue(t, now, transcript)
	ids := enqueueLine(t, q, now, texts...)
	pane := &tuiTarget{q: q, chips: chips, sticky: true, transcript: transcript}
	dispatchTUI(t, q, pane)
	combined := pasted(t, q, ids[0], texts...)
	if pane.composer != combined || len(pane.keys) != 1 {
		t.Fatalf("fixture: composer=%q keys=%q", pane.composer, pane.keys)
	}
	pane.sticky = false
	pane.keys = nil
	return q, pane, ids, combined
}

// stripBatch rewrites a record the way an older bp does: the batch and the
// format stamp are gone, every other field is kept.
func stripBatch(t *testing.T, q *Queue, id string) {
	t.Helper()
	path := filepath.Join(q.pending(), id+".json")
	raw := rawRecord(t, path)
	delete(raw, "batch")
	delete(raw, "fmt")
	data, _ := json.Marshal(raw)
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
}

// A combined paste whose records no longer match (here: an older bp dropped
// the batch from one record) stays in the composer across the release time.
// The new bp presses no key on it — not through recovery and not through the
// real send path of the records behind it — closes the members when it knows
// their state, and bp qclear on any member, the rewritten one included,
// removes the paste.
func TestUnmatchedCombinedPasteGetsNoKeysAndQclearRemovesIt(t *testing.T) {
	for _, form := range combinedForms {
		for _, lost := range []int{1, 0} {
			name := form.name + map[int]string{0: ", head rewritten", 1: ", follower rewritten"}[lost]
			t.Run(name, func(t *testing.T) {
				now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
				q, pane, ids, combined := stuckCombinedPaste(t, &now, form.texts, form.chips)
				stripBatch(t, q, ids[lost])
				// Records queued behind it must wait, not reach the composer.
				behind := enqueueLine(t, q, &now, batchTexts[3])
				for _, step := range []time.Duration{screenSettleGrace, batchReleaseGrace, time.Minute, 5 * time.Minute, witnessWindow, time.Minute, time.Minute} {
					now = now.Add(step)
					dispatchTUI(t, q, pane)
					if len(pane.keys) != 0 {
						t.Fatalf("after +%s keys=%q", step, pane.keys)
					}
					if pane.composer != combined {
						t.Fatalf("after +%s the composer changed: %q", step, pane.composer)
					}
				}
				for i, id := range ids {
					if i == lost {
						continue
					}
					status, done := q.Finished(id)
					want := StatusUnconfirmed
					if !form.chips {
						want = StatusHangingComposer
					}
					if !done || status != want {
						t.Fatalf("member %s: status=%q done=%v, want %q", id, status, done, want)
					}
				}
				if _, done := q.Finished(behind[0]); done {
					t.Fatalf("the record behind the paste was closed")
				}
				result := clearLeftover(t, q, pane, ids[lost], false)
				if result.Outcome != LeftoverCleared || pane.composer != "" || len(pane.keys) != 1 || pane.keys[0] != "C-u" {
					t.Fatalf("qclear on the rewritten member: %+v keys=%q", result, pane.keys)
				}
				for _, id := range ids {
					if status, _ := q.Finished(id); status != StatusLeftoverCleared {
						t.Fatalf("%s: %q after qclear", id, status)
					}
				}
				// With the composer free the record behind it goes in alone.
				now = now.Add(time.Second)
				dispatchTUI(t, q, pane)
				if pane.copies(batchTexts[3]) != 1 {
					t.Fatalf("the record behind the paste: keys=%q transcript=%q", pane.keys, pane.transcript.prompts)
				}
				for _, text := range form.texts {
					if pane.copies(text) != 0 {
						t.Fatalf("a cleared member reached the agent: %q", text)
					}
				}
			})
		}
	}
}

// The same paste when bp can no longer rebuild its text (a record was
// edited): it is never acted on, its members close unconfirmed when the
// window ends, and bp qclear refuses because it cannot prove what the
// composer holds.
func TestUnrebuildableCombinedPasteGetsNoKeys(t *testing.T) {
	for _, form := range combinedForms {
		t.Run(form.name, func(t *testing.T) {
			now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
			q, pane, ids, combined := stuckCombinedPaste(t, &now, form.texts, form.chips)
			path := filepath.Join(q.pending(), ids[2]+".json")
			message := pendingRecord(t, q, ids[2])
			message.Msg += " (edited)"
			if err := writePending(path, message); err != nil {
				t.Fatal(err)
			}
			for _, step := range []time.Duration{screenSettleGrace, batchReleaseGrace, 5 * time.Minute, witnessWindow, time.Minute} {
				now = now.Add(step)
				dispatchTUI(t, q, pane)
				if len(pane.keys) != 0 || pane.composer != combined {
					t.Fatalf("after +%s keys=%q", step, pane.keys)
				}
			}
			for _, id := range ids {
				if status, _ := q.Finished(id); status != StatusUnconfirmed {
					t.Fatalf("%s: %q", id, status)
				}
			}
			notice := false
			for _, sent := range pane.elsewhere {
				if strings.Contains(sent, "THE COMPOSER WAS NOT EMPTY") && strings.Contains(sent, "bp qclear") {
					notice = true
				}
			}
			if !notice {
				t.Fatal("no sender was told the composer may still hold the paste")
			}
			if result := clearLeftover(t, q, pane, ids[0], false); result.Outcome != LeftoverRefused || len(pane.keys) != 0 {
				t.Fatalf("qclear: %+v keys=%q", result, pane.keys)
			}
		})
	}
}

// What an OLDER bp (no batch field, no combined-paste guard in its
// classifier, single-record recovery) does to a combined paste left in the
// composer: the worst case is a duplicate, never a loss, and every record
// says what is true. Measured per form:
//
//   - text: nothing. Its torn-copy clear and its send path both refuse
//     (ClearOwned: the composer holds more than the message), so the paste
//     stays and the records stay open or close as not delivered.
//   - wide head: the lenient match calls the paste the head's exact text and
//     Enter submits all of it; the witness then closes every member.
//   - chip: nothing; a chip is foreign to the send path and its line count is
//     not the head's.
func TestOlderBinaryOnACombinedPasteDuplicatesNeverLoses(t *testing.T) {
	for _, form := range combinedForms {
		t.Run(form.name, func(t *testing.T) {
			now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
			q, pane, ids, combined := stuckCombinedPaste(t, &now, form.texts, form.chips)
			// The older bp takes over: it decodes records without the batch
			// (stripBatch is what its first rewrite leaves), pastes one record
			// at a time, and its classifier has no combined-paste guard.
			for _, id := range ids {
				stripBatch(t, q, id)
			}
			restore := bptmux.WithoutBatchGuard()
			defer restore()
			q.Batch = BatchConfig{}
			for _, step := range []time.Duration{screenSettleGrace, time.Minute, 5 * time.Minute, witnessWindow, time.Second, time.Second, time.Minute} {
				now = now.Add(step)
				dispatchTUI(t, q, pane)
			}
			t.Logf("keys=%q composer holds the paste: %v", pane.keys, pane.composer == combined)
			for i, id := range ids {
				text := form.texts[i]
				copies := pane.copies(text)
				status, done := q.Finished(id)
				switch {
				case copies > 2:
					t.Errorf("%s reached the agent %d times", id, copies)
				case done && strings.HasPrefix(status, "delivered") && copies == 0:
					t.Errorf("%s closed as %q but never reached the agent", id, status)
				case copies == 0 && pane.composer != combined:
					t.Errorf("%s was lost: not delivered and no longer in the composer (status %q)", id, status)
				case copies == 0 && done && !strings.HasPrefix(status, "not delivered") && status != StatusUnconfirmed && status != StatusHangingComposer:
					t.Errorf("%s: undelivered but closed as %q", id, status)
				}
				t.Logf("%s: copies=%d done=%v status=%q", id, copies, done, status)
			}
			switch form.name {
			case "wide head":
				if len(pane.keys) != 1 || pane.keys[0] != "Enter" {
					t.Fatalf("keys=%q, want the one Enter of the lenient match", pane.keys)
				}
			default:
				if len(pane.keys) != 0 {
					t.Fatalf("keys=%q, want none", pane.keys)
				}
			}
		})
	}
}

// A head whose id carries a collision suffix (q...-1) gives the batch id that
// suffix too. The guard still sees the paste: records an older bp rewrote
// (all of them here) get no Enter from the lenient single-record match on a
// wide-character head.
func TestSuffixedBatchIDKeepsTheGuard(t *testing.T) {
	var wide []string
	for _, form := range combinedForms {
		if form.name == "wide head" {
			wide = form.texts
		}
	}
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	transcript := &transcriptWitness{}
	q := batchQueue(t, &now, transcript)
	taken, err := q.Enqueue("target", "alpha", "[alpha] synthetic note that takes the id first")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Cancel(taken); err != nil {
		t.Fatal(err)
	}
	head, err := q.Enqueue("target", "alpha", wide[0])
	if err != nil || head != taken+"-1" {
		t.Fatalf("fixture: head id %q (%v), want %q", head, err, taken+"-1")
	}
	ids := append([]string{head}, enqueueLine(t, q, &now, wide[1:]...)...)
	pane := &tuiTarget{q: q, sticky: true, transcript: transcript}
	dispatchTUI(t, q, pane)
	combined := pasted(t, q, ids[0], wide...)
	info := batchOf(t, q, head)
	if !strings.Contains(info.ID, "-1.") || pane.composer != combined {
		t.Fatalf("fixture: batch %q composer=%q", info.ID, pane.composer)
	}
	pane.sticky, pane.keys = false, nil
	for _, id := range ids {
		stripBatch(t, q, id)
	}
	for _, step := range []time.Duration{screenSettleGrace, time.Minute, 5 * time.Minute, witnessWindow, time.Second} {
		now = now.Add(step)
		dispatchTUI(t, q, pane)
	}
	if len(pane.keys) != 0 || pane.composer != combined {
		t.Fatalf("keys=%q composer changed=%v", pane.keys, pane.composer != combined)
	}
}

// Every batch id shape msgq mints is one the composer guard recognises, in
// the header and in each separator.
func TestEveryBatchIDShapeIsSeenByTheGuard(t *testing.T) {
	at := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	digest := fmt.Sprintf("qp%x", [32]byte{1, 2, 3})
	for _, head := range []string{"q000000001", "q123456789", "q123456789-1", "q123456789-23", digest} {
		id := newBatchID(head, []string{head, "q2", "q3"}, at)
		combined := combineWires(id, "", batchTexts[:3])
		for _, line := range strings.Split(combined, "\n") {
			if !strings.HasPrefix(line, "[batch ") && !strings.HasPrefix(line, "[message ") {
				continue
			}
			if !bptmux.CombinedPasteMarked(line) {
				t.Errorf("head %s: the guard misses %q", head, line)
			}
		}
	}
}

// The real classifier with a highlighted header: recovery finishes the exact
// combined text with one Enter, and once the records lose their batch (an
// older bp rewrote them) the guard still recognises the paste: no key.
func TestHighlightedCombinedPasteOnTheRealClassifier(t *testing.T) {
	for _, stripped := range []bool{false, true} {
		t.Run(fmt.Sprintf("stripped=%v", stripped), func(t *testing.T) {
			now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
			transcript := &transcriptWitness{}
			q := batchQueue(t, &now, transcript)
			q.Batch.Highlight = highlightLabels
			texts := append([]string{"[whatsapp] synthetic note from a person ✅ with a wide glyph"}, highlightTexts[2:4]...)
			ids := enqueueLine(t, q, &now, texts...)
			pane := &tuiTarget{q: q, sticky: true, transcript: transcript}
			dispatchTUI(t, q, pane)
			combined := pasted(t, q, ids[0], texts...)
			if !strings.Contains(strings.SplitN(combined, "\n", 2)[0], "; from whatsapp: message 1; from relay-agent: message 3]") || pane.composer != combined {
				t.Fatalf("fixture: composer=%q", pane.composer)
			}
			pane.sticky, pane.keys = false, nil
			q.Batch.Highlight = nil
			if stripped {
				for _, id := range ids {
					stripBatch(t, q, id)
				}
			}
			for _, step := range []time.Duration{screenSettleGrace + time.Second, time.Minute, 5 * time.Minute} {
				now = now.Add(step)
				dispatchTUI(t, q, pane)
			}
			if stripped {
				if len(pane.keys) != 0 || pane.composer != combined {
					t.Fatalf("keys=%q on a paste whose records lost the batch", pane.keys)
				}
				return
			}
			if len(pane.keys) != 1 || pane.keys[0] != "Enter" || pane.copies(texts[1]) != 1 {
				t.Fatalf("keys=%q copies=%d", pane.keys, pane.copies(texts[1]))
			}
			for _, id := range ids {
				if status, done := q.Finished(id); !done || !strings.HasPrefix(status, "delivered") {
					t.Fatalf("%s: status=%q done=%v", id, status, done)
				}
			}
		})
	}
}
