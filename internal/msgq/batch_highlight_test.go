package msgq

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bptmux "blueprint/internal/tmux"
)

// Sender labels of every shape a highlight list may hold: a human channel, an
// agent name with a hyphen, a cron-style label with ?, : and ., and a label
// with a space inside.
var highlightLabels = []string{"whatsapp", "relay-agent", "cron?:job.sh", "night shift"}

var highlightTexts = []string{
	"[cron?:job.sh] synthetic scheduled report for the highlight test",
	"[whatsapp] synthetic note from a person, two lines long\nwith a continuation line",
	"[worker-a] synthetic agent note for the highlight test",
	"[relay-agent] synthetic relayed note for the highlight test",
	"[whatsapp] synthetic second note from a person for the test",
}

const highlightWant = "; from cron?:job.sh: message 1; from whatsapp: message 2, 5; from relay-agent: message 4"

func TestHighlightNoteNamesPositionsBySenderInOrderOfFirstAppearance(t *testing.T) {
	froms := []string{"cron?:job.sh", "whatsapp", "worker-a", "relay-agent", "whatsapp", "night shift"}
	if got := highlightNote(froms, highlightLabels); got != highlightWant+"; from night shift: message 6" {
		t.Fatalf("note=%q", got)
	}
	if got := highlightNote(froms, nil); got != "" {
		t.Fatalf("no labels: %q", got)
	}
	if got := highlightNote([]string{"worker-a", "cron"}, highlightLabels); got != "" {
		t.Fatalf("no highlighted member: %q", got)
	}
	// Exact labels only: an uncertain or differently spelt sender is not one.
	if got := highlightNote([]string{"whatsapp?", "WhatsApp", "relay-agent "}, highlightLabels); got != "" {
		t.Fatalf("inexact match: %q", got)
	}
}

// highlightedBatch pastes highlightTexts as one unverified prompt to a queue
// that highlights highlightLabels, then forgets that config: every later step
// must rebuild from the records alone.
func highlightedBatch(t *testing.T, now *time.Time, transcript *transcriptWitness) (*Queue, *fakeTarget, []string, string) {
	t.Helper()
	q := batchQueue(t, now, transcript)
	q.Batch.Highlight = highlightLabels
	ids := enqueueLine(t, q, now, highlightTexts...)
	target := &fakeTarget{alive: true, pane: composerPane(""), sendErr: bptmux.ErrUnverified}
	dispatchOnce(t, q, target)
	info := batchOf(t, q, ids[0])
	if info.Highlight != highlightWant {
		t.Fatalf("highlight=%q", info.Highlight)
	}
	combined := pasted(t, q, ids[0], highlightTexts...)
	header := "[batch " + info.ID + ": 5 messages delivered together" + highlightWant + "]\n\n[message 1 of 5, batch " + info.ID + "]\n"
	if target.calls != 1 || !strings.HasPrefix(combined, header) {
		t.Fatalf("calls=%d combined=%q\nwant header %q", target.calls, combined, header)
	}
	for _, id := range ids {
		raw := rawRecord(t, filepath.Join(q.pending(), id+".json"))
		batch, _ := raw["batch"].(map[string]any)
		if batch["highlight"] != highlightWant {
			t.Fatalf("%s: highlight not persisted: %v", id, raw["batch"])
		}
	}
	q.Batch.Highlight = nil
	target.sendErr = nil
	return q, target, ids, combined
}

func TestHighlightedBatchIsWitnessedPerMember(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	transcript := &transcriptWitness{}
	q, target, ids, combined := highlightedBatch(t, &now, transcript)
	// The person's second message alone is found by its own probe.
	transcript.prompts = append(transcript.prompts, MemberText(batchOf(t, q, ids[4]).ID, 5, 5, highlightTexts[4]))
	now = now.Add(time.Minute)
	dispatchOnce(t, q, target)
	for i, id := range ids {
		if _, done := q.Finished(id); done != (i == 4) {
			t.Fatalf("%s done=%v after only member 5 was witnessed", id, done)
		}
	}
	transcript.prompts = append(transcript.prompts, combined)
	now = now.Add(time.Minute)
	dispatchOnce(t, q, target)
	for _, id := range ids {
		if status, done := q.Finished(id); !done || status != "delivered (found in transcript)" {
			t.Fatalf("%s: status=%q done=%v", id, status, done)
		}
	}
}

func TestHighlightedBatchRecoveryRebuildsFromTheRecords(t *testing.T) {
	for _, chip := range []bool{false, true} {
		t.Run(fmt.Sprintf("chip=%v", chip), func(t *testing.T) {
			now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
			transcript := &transcriptWitness{}
			q, target, ids, combined := highlightedBatch(t, &now, transcript)
			// The rebuilding process highlights other senders: no effect.
			q.Batch.Highlight = []string{"worker-a"}
			target.pane = composerPane(combined)
			if chip {
				target.pane = composerPane(chipFor(combined))
			}
			now = now.Add(screenSettleGrace + time.Second)
			dispatchOnce(t, q, target)
			if chip && target.chipEnters != 1 || !chip && (len(target.submitted) != 1 || target.submitted[0] != combined) {
				t.Fatalf("chip enters=%d submitted=%q", target.chipEnters, target.submitted)
			}
			if chip {
				// A chip's Enter is confirmed by the witness.
				transcript.prompts = append(transcript.prompts, combined)
				now = now.Add(time.Second)
				dispatchOnce(t, q, target)
				if target.chipEnters != 1 {
					t.Fatalf("chip enters=%d", target.chipEnters)
				}
			}
			for _, id := range ids {
				if status, done := q.Finished(id); !done || !strings.HasPrefix(status, "delivered") {
					t.Fatalf("%s: status=%q done=%v", id, status, done)
				}
			}
		})
	}
}

func TestQclearClearsAHighlightedCombinedPaste(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, fake, ids, combined := highlightedBatch(t, &now, &transcriptWitness{})
	fake.pane = deepPane(combined)
	target := &eraseTarget{fakeTarget: fake}
	now = now.Add(screenSettleGrace + time.Second)
	result := clearLeftover(t, q, target, ids[3], false)
	if result.Outcome != LeftoverCleared || len(target.cleared) != 1 || target.cleared[0][0] != combined {
		t.Fatalf("result=%+v cleared=%q", result, target.cleared)
	}
	for _, id := range ids {
		if status, _ := q.Finished(id); status != StatusLeftoverCleared {
			t.Fatalf("%s: %q", id, status)
		}
	}
}

// A member that lost the highlight (rewritten by a bp without the field)
// no longer matches its batch: no key on the paste.
func TestHighlightedBatchMemberWithoutTheFieldGetsNoKeys(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, target, ids, combined := highlightedBatch(t, &now, &transcriptWitness{})
	for _, lost := range []string{ids[0], ids[2]} {
		path := filepath.Join(q.pending(), lost+".json")
		raw := rawRecord(t, path)
		delete(raw["batch"].(map[string]any), "highlight")
		data, _ := json.Marshal(raw)
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	target.pane = composerPane(combined)
	for _, step := range []time.Duration{screenSettleGrace + time.Second, batchReleaseGrace, 5 * time.Minute} {
		now = now.Add(step)
		dispatchOnce(t, q, target)
		noKeys(t, target, 1)
	}
}

// The header's size counts the highlight, computed for each candidate set.
func TestBatchSizeCountsTheHighlight(t *testing.T) {
	texts := []string{highlightTexts[2], highlightTexts[1], highlightTexts[3]}
	for _, slack := range []int{0, -1} {
		now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
		q := batchQueue(t, &now, &transcriptWitness{})
		q.Batch.Highlight = highlightLabels
		ids := enqueueLine(t, q, &now, texts...)
		two := combineWires(newBatchID(ids[0], ids[:2], now), "; from whatsapp: message 2", texts[:2])
		q.Batch.MaxBytes = len(two) + slack
		target := &fakeTarget{alive: true, pane: composerPane("")}
		dispatchOnce(t, q, target)
		switch {
		case slack == 0 && (len(target.sent) != 1 || !strings.HasSuffix(target.sent[0], texts[1]) || !strings.Contains(target.sent[0], "; from whatsapp: message 2]")):
			t.Fatalf("exact fit: sent=%q", target.sent)
		case slack < 0 && (len(target.sent) != 1 || target.sent[0] != "target:"+texts[0]):
			t.Fatalf("one byte short: sent=%q, want the head alone", target.sent)
		}
	}
}

// Every id shape msgq mints, with and without a highlight of every label
// shape, is seen by the composer guard in its header and separators.
func TestEveryHighlightedHeaderIsSeenByTheGuard(t *testing.T) {
	at := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	for _, head := range []string{"q123456789", "q123456789-1", fmt.Sprintf("qp%x", [32]byte{7})} {
		for _, labels := range [][]string{nil, highlightLabels, {"night shift"}} {
			froms := []string{"cron?:job.sh", "whatsapp", "night shift", "relay-agent", "whatsapp"}
			note := highlightNote(froms, labels)
			id := newBatchID(head, []string{head, "q2", "q3", "q4", "q5"}, at)
			header := strings.SplitN(combineWires(id, note, highlightTexts), "\n", 2)[0]
			if !bptmux.CombinedPasteMarked(header) {
				t.Errorf("guard misses header %q", header)
			}
		}
	}
}
