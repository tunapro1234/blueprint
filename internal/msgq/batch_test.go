package msgq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bptmux "blueprint/internal/tmux"
)

// Synthetic member texts: each keeps its own sender prefix, the way bp msg
// stores a local message, and each is long enough for the witness.
var batchTexts = []string{
	"[alpha] first synthetic note for the combined delivery test",
	"[beta] second synthetic note, two lines long\nwith a continuation line",
	"[gamma] third synthetic note for the combined delivery test",
	"[delta] fourth synthetic note for the combined delivery test",
}

// transcriptWitness mimics the Claude witness: a member is found when its text
// occurs anywhere in a prompt the transcript holds.
type transcriptWitness struct{ prompts []string }

func (w *transcriptWitness) has(_ string, text string, _ time.Time) bool {
	for _, prompt := range w.prompts {
		if strings.Contains(prompt, text) {
			return true
		}
	}
	return false
}

func batchQueue(t *testing.T, now *time.Time, transcript *transcriptWitness) *Queue {
	t.Helper()
	q := heldQueue(t, now)
	return batchQueueAt(q, now, transcript)
}

func batchQueueAt(q *Queue, now *time.Time, transcript *transcriptWitness) *Queue {
	q.Now = func() time.Time { return *now }
	q.CanWitness = func(text string) bool { return len([]rune(text)) >= 24 }
	q.Witness = transcript.has
	q.TurnOpen = func(string) bool { return false }
	q.Batch = BatchConfig{Enabled: true}
	q.CanBatch = func(_, binding string) bool { return strings.HasPrefix(binding, "claude:") }
	return q
}

// enqueueLine queues texts to "target" one second apart, in order.
func enqueueLine(t *testing.T, q *Queue, now *time.Time, texts ...string) []string {
	t.Helper()
	ids := make([]string, len(texts))
	for i, text := range texts {
		*now = now.Add(time.Second)
		sender := strings.TrimSuffix(strings.TrimPrefix(strings.Fields(text)[0], "["), "]")
		id, err := q.Enqueue("target", sender, text)
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}
	return ids
}

func chipFor(text string) string {
	return fmt.Sprintf("[Pasted text #3 +%d lines]", strings.Count(text, "\n"))
}

const testBinding = "claude:fixture-thread:100"

// batchOf returns the batch a member carries, pending or closed.
func batchOf(t *testing.T, q *Queue, id string) BatchInfo {
	t.Helper()
	message, err := read(filepath.Join(q.pending(), id+".json"))
	if err != nil {
		message, err = read(filepath.Join(q.done(), id+".json"))
	}
	if err != nil || message.Batch == nil {
		t.Fatalf("%s carries no batch: %v %+v", id, err, message)
	}
	return *message.Batch
}

// pasted is the text the combined paste that member id went into put in the pane.
func pasted(t *testing.T, q *Queue, id string, texts ...string) string {
	t.Helper()
	info := batchOf(t, q, id)
	return combineWires(info.ID, info.Highlight, texts)
}

func noKeys(t *testing.T, target *fakeTarget, sends int) {
	t.Helper()
	if len(target.submitted) != 0 || len(target.cleared) != 0 || target.chipEnters != 0 || target.calls != sends {
		t.Fatalf("keys pressed: submitted=%q cleared=%q chip=%d sends=%d (want %d)", target.submitted, target.cleared, target.chipEnters, target.calls, sends)
	}
}

func rawRecord(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestBatchOffKeepsOnePastePerPass(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	q.Batch = BatchConfig{}
	ids := enqueueLine(t, q, &now, batchTexts[:3]...)
	target := &fakeTarget{alive: true, pane: composerPane("")}
	for pass := 0; pass < 3; pass++ {
		now = now.Add(time.Second)
		dispatchOnce(t, q, target)
		// Every paste of the pass, not only the first: exactly one, alone.
		if len(target.sent) != pass+1 || target.sent[pass] != "target:"+batchTexts[pass] {
			t.Fatalf("after pass %d sent=%q, want one paste per pass, each message alone", pass+1, target.sent)
		}
		if closed := doneRecord(t, q, ids[pass]); closed.Batch != nil {
			t.Fatalf("batch off but %s carries one: %+v", ids[pass], closed.Batch)
		}
	}
}

func TestBatchPastesTheWaitingLineAsOnePromptInOrder(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	ids := enqueueLine(t, q, &now, batchTexts[:3]...)
	target := &fakeTarget{alive: true, pane: composerPane("")}
	var reports []string
	if err := q.Dispatch(context.Background(), target, func(m string) { reports = append(reports, m) }); err != nil {
		t.Fatal(err)
	}
	id := batchOf(t, q, ids[0]).ID
	if !strings.HasPrefix(id, "b") || strings.Count(id, ".") != 2 {
		t.Fatalf("batch id %q", id)
	}
	want := "[batch " + id + ": 3 messages delivered together]\n\n[message 1 of 3, batch " + id + "]\n" + batchTexts[0] +
		"\n\n[message 2 of 3, batch " + id + "]\n" + batchTexts[1] + "\n\n[message 3 of 3, batch " + id + "]\n" + batchTexts[2]
	if len(target.sent) != 1 || target.sent[0] != "target:"+want {
		t.Fatalf("sent=%q\nwant one prompt %q", target.sent, want)
	}
	for i, id := range ids {
		closed := doneRecord(t, q, id)
		if closed.Status != "delivered" || closed.Batch == nil || strings.Join(closed.Batch.Members, ",") != strings.Join(ids, ",") || closed.Batch.Hash != batchHash(want) {
			t.Fatalf("member %d: %+v", i, closed)
		}
		if closed.AttemptBinding == "" {
			t.Fatalf("member %d closed without its binding: %+v", i, closed)
		}
		if status, _ := q.Status(id); !strings.Contains(status, "pasted as one prompt with 2 other message(s)") {
			t.Fatalf("status=%q", status)
		}
	}
	data, err := os.ReadFile(MessageLogPath(q.Root))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), `"batch":"`+id+`"`) != 3 {
		t.Fatalf("messages.jsonl does not name the batch on every member:\n%s", data)
	}
	if !strings.Contains(strings.Join(reports, "\n"), "one prompt of 3") {
		t.Fatalf("reports=%v", reports)
	}
	dispatchOnce(t, q, target)
	if len(target.sent) != 1 {
		t.Fatalf("sent=%q", target.sent)
	}
}

func TestBatchIDsNeverShareAPrefix(t *testing.T) {
	at := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	a := newBatchID("q100", []string{"q100", "q101"}, at)
	b := newBatchID("q100", []string{"q100", "q101"}, at.Add(time.Nanosecond))
	if a == b {
		t.Fatalf("the same head pasted twice got one id %q", a)
	}
	ta, tb := combineWires(a, "", batchTexts[:2]), combineWires(b, "", batchTexts[:2])
	common := 0
	for common < len(ta) && ta[common] == tb[common] {
		common++
	}
	if common >= 32 {
		t.Fatalf("two combined texts share %d leading bytes", common)
	}
}

func TestBatchOfTwoAndTheMessageCap(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	texts := make([]string, 12)
	for i := range texts {
		texts[i] = fmt.Sprintf("[alpha] synthetic note number %02d for the cap test", i)
	}
	ids := enqueueLine(t, q, &now, texts...)
	target := &fakeTarget{alive: true, pane: composerPane("")}
	dispatchOnce(t, q, target)
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	want := []string{"target:" + pasted(t, q, ids[0], texts[:10]...), "target:" + pasted(t, q, ids[10], texts[10:]...)}
	if strings.Join(target.sent, "|") != strings.Join(want, "|") {
		t.Fatalf("prompts=%q", target.sent)
	}
}

func TestBatchStopsAtTheByteCap(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	ids := enqueueLine(t, q, &now, batchTexts[:3]...)
	q.Batch.MaxBytes = len(combineWires(newBatchID(ids[0], ids[:2], now), "", batchTexts[:2]))
	target := &fakeTarget{alive: true, pane: composerPane("")}
	dispatchOnce(t, q, target)
	if len(target.sent) != 1 || target.sent[0] != "target:"+pasted(t, q, ids[0], batchTexts[:2]...) {
		t.Fatalf("sent=%q, want the first two only", target.sent)
	}
	if len(strings.TrimPrefix(target.sent[0], "target:")) > q.Batch.MaxBytes {
		t.Fatal("the combined text is over the byte cap")
	}
}

func TestBatchEndsAtTheFirstMessageThatMustGoAlone(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	short := "[beta] ok?"
	command := "/compact keep the synthetic notes"
	texts := []string{batchTexts[0], batchTexts[2], short, batchTexts[3], command, batchTexts[1]}
	ids := enqueueLine(t, q, &now, texts...)
	target := &fakeTarget{alive: true, pane: composerPane("")}
	for pass := 0; pass < 4; pass++ {
		now = now.Add(time.Second)
		dispatchOnce(t, q, target)
	}
	want := []string{
		"target:" + pasted(t, q, ids[0], batchTexts[0], batchTexts[2]),
		"target:" + short,
		"target:" + batchTexts[3],
		"target:" + command,
	}
	if strings.Join(target.sent, "|") != strings.Join(want, "|") {
		t.Fatalf("sent=%q\nwant %q", target.sent, want)
	}
}

func TestBatchKeepsFramedMessagesAlone(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	q.Render = frameExternal
	q.FrameExternal = func(m Message) bool { return m.Origin != nil }
	ids := enqueueLine(t, q, &now, batchTexts[0], batchTexts[1])
	now = now.Add(time.Second)
	external := "[worker] synthetic note from outside this machine"
	if _, err := q.EnqueueOnceOrigin("peer:b1", "target", "worker", external, &Origin{Transport: "libp2p"}); err != nil {
		t.Fatal(err)
	}
	more := enqueueLine(t, q, &now, batchTexts[2], batchTexts[3])
	target := &fakeTarget{alive: true, pane: composerPane("")}
	for pass := 0; pass < 3; pass++ {
		now = now.Add(time.Second)
		dispatchOnce(t, q, target)
	}
	want := []string{
		"target:" + pasted(t, q, ids[0], batchTexts[:2]...),
		"target:FRAME<" + external + ">",
		"target:" + pasted(t, q, more[0], batchTexts[2:4]...),
	}
	if strings.Join(target.sent, "|") != strings.Join(want, "|") {
		t.Fatalf("sent=%q\nwant %q", target.sent, want)
	}
}

// A record from outside this machine goes alone even when nothing wires the
// framing predicate: batchable reads Origin itself.
func TestBatchKeepsOriginRecordsAloneWithoutFrameExternal(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	q.FrameExternal, q.Render = nil, nil
	ids := enqueueLine(t, q, &now, batchTexts[0])
	now = now.Add(time.Second)
	external := "[worker] synthetic note from outside this machine"
	if _, err := q.EnqueueOnceOrigin("peer:b2", "target", "worker", external, &Origin{Transport: "libp2p"}); err != nil {
		t.Fatal(err)
	}
	more := enqueueLine(t, q, &now, batchTexts[2], batchTexts[3])
	target := &fakeTarget{alive: true, pane: composerPane("")}
	for pass := 0; pass < 3; pass++ {
		now = now.Add(time.Second)
		dispatchOnce(t, q, target)
	}
	want := []string{"target:" + batchTexts[0], "target:" + external, "target:" + pasted(t, q, more[0], batchTexts[2:4]...)}
	if strings.Join(target.sent, "|") != strings.Join(want, "|") {
		t.Fatalf("sent=%q\nwant %q", target.sent, want)
	}
	if doneRecord(t, q, ids[0]).Batch != nil {
		t.Fatal("the local record before the external one was batched with it")
	}
}

func TestBatchOnlyWhereTheHarnessIsVerified(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	q.Binding = func(string) string { return "codex:fixture-thread:100" }
	enqueueLine(t, q, &now, batchTexts[:3]...)
	target := &fakeTarget{alive: true, pane: composerPane("")}
	dispatchOnce(t, q, target)
	if len(target.sent) != 1 || target.sent[0] != "target:"+batchTexts[0] {
		t.Fatalf("sent=%q, want single delivery for a codex binding", target.sent)
	}
}

func TestBatchCanceledBeforeThePasteIsLeftOut(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	ids := enqueueLine(t, q, &now, batchTexts[:3]...)
	if _, err := q.Cancel(ids[1]); err != nil {
		t.Fatal(err)
	}
	target := &fakeTarget{alive: true, pane: composerPane("")}
	dispatchOnce(t, q, target)
	if len(target.sent) != 1 || target.sent[0] != "target:"+pasted(t, q, ids[0], batchTexts[0], batchTexts[2]) {
		t.Fatalf("sent=%q", target.sent)
	}
}

func TestBatchGateRefusalFallsBackToSingleAndIsReportedOnce(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	q.BatchGate = func() string { return "synthetic: the other process is older" }
	ids := enqueueLine(t, q, &now, batchTexts[:3]...)
	target := &fakeTarget{alive: true, pane: composerPane("")}
	var reports []string
	for pass := 0; pass < 2; pass++ {
		now = now.Add(time.Second)
		if err := q.Dispatch(context.Background(), target, func(m string) { reports = append(reports, m) }); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(target.sent, "|") != "target:"+batchTexts[0]+"|target:"+batchTexts[1] {
		t.Fatalf("sent=%q, want single delivery", target.sent)
	}
	if n := strings.Count(strings.Join(reports, "\n"), "synthetic: the other process is older"); n != 1 {
		t.Fatalf("gate reported %d times: %q", n, reports)
	}
	q.BatchGate = func() string { return "" }
	now = now.Add(time.Second)
	enqueueLine(t, q, &now, batchTexts[3])
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	if len(target.sent) != 3 || target.sent[2] != "target:"+pasted(t, q, ids[2], batchTexts[2], batchTexts[3]) {
		t.Fatalf("sent=%q, want batching back once the gate opens", target.sent)
	}
}

// unverifiedBatch pastes three members and leaves them unverified.
func unverifiedBatch(t *testing.T, now *time.Time, transcript *transcriptWitness) (*Queue, *fakeTarget, []string, string) {
	t.Helper()
	q := batchQueue(t, now, transcript)
	ids := enqueueLine(t, q, now, batchTexts[:3]...)
	target := &fakeTarget{alive: true, pane: composerPane(""), sendErr: bptmux.ErrUnverified}
	dispatchOnce(t, q, target)
	combined := pasted(t, q, ids[0], batchTexts[:3]...)
	for _, id := range ids {
		message := pendingRecord(t, q, id)
		if !message.NoRepaste || message.Batch == nil || message.Batch.Hash != batchHash(combined) || message.UnverifiedAt == 0 {
			t.Fatalf("member not held as one unverified paste: %+v", message)
		}
		if status, _ := q.Status(id); !strings.Contains(status, "will not be pasted again") || !strings.Contains(status, "batch "+message.Batch.ID) {
			t.Fatalf("status=%q", status)
		}
	}
	target.sendErr = nil
	return q, target, ids, combined
}

// On disk only the head says never-paste-again; the followers carry the batch
// and read() restores the flag. An older bp, which ignores the batch field,
// therefore sees one unverified head and followers still to deliver.
func TestBatchOnDiskEncodingForAnOlderBinary(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, _, ids, _ := unverifiedBatch(t, &now, &transcriptWitness{})
	for i, id := range ids {
		raw := rawRecord(t, filepath.Join(q.pending(), id+".json"))
		if raw["batch"] == nil {
			t.Fatalf("%s: no batch on disk", id)
		}
		if got := raw["noRepaste"] == true; got != (i == 0) {
			t.Fatalf("member %d: noRepaste on disk=%v, want only the head", i, raw["noRepaste"])
		}
		// What an older binary decodes: the same struct without the field.
		var old struct {
			NoRepaste bool `json:"noRepaste"`
		}
		data, _ := json.Marshal(raw)
		_ = json.Unmarshal(data, &old)
		if old.NoRepaste != (i == 0) {
			t.Fatalf("member %d looks never-paste-again to an older binary", i)
		}
	}
}

// An older binary rewrote a follower and dropped its batch. The paste no
// longer matches its records: bp presses no key on it, the witness still
// closes what the transcript has, and nothing is lost.
func TestBatchRewrittenByAnOlderBinaryIsWitnessedNotLost(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	transcript := &transcriptWitness{}
	q, target, ids, combined := unverifiedBatch(t, &now, transcript)
	path := filepath.Join(q.pending(), ids[1]+".json")
	raw := rawRecord(t, path)
	delete(raw, "batch")
	data, _ := json.Marshal(raw)
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	target.pane = composerPane(combined)
	now = now.Add(screenSettleGrace + time.Second)
	dispatchOnce(t, q, target)
	noKeys(t, target, 1)
	transcript.prompts = append(transcript.prompts, combined)
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	for _, id := range ids {
		if status, done := q.Finished(id); !done || status != "delivered (found in transcript)" {
			t.Fatalf("%s: status=%q done=%v", id, status, done)
		}
	}
	noKeys(t, target, 1)
}

func TestBatchWitnessConfirmsEveryMember(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	transcript := &transcriptWitness{}
	q, target, ids, combined := unverifiedBatch(t, &now, transcript)
	now = now.Add(time.Minute)
	dispatchOnce(t, q, target)
	if target.calls != 1 {
		t.Fatalf("a member was pasted again: %d sends", target.calls)
	}
	for _, id := range ids {
		pendingRecord(t, q, id)
	}
	transcript.prompts = append(transcript.prompts, "\n\n<pasted_content>\n"+combined+"\n</pasted_content>\n")
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	for _, id := range ids {
		if status, done := q.Finished(id); !done || status != "delivered (found in transcript)" {
			t.Fatalf("%s: status=%q done=%v", id, status, done)
		}
	}
}

// One member in the transcript means the prompt was submitted. A copy of the
// combined text in the composer now can only be a recalled prompt: bp
// presses nothing, the witnessed member closes delivered, and the rest close
// unconfirmed when the window ends unless the witness finds them too.
func TestBatchPartialWitnessPressesNoKeyAgain(t *testing.T) {
	for _, earlier := range []bool{false, true} {
		t.Run(fmt.Sprintf("earlierPass=%v", earlier), func(t *testing.T) {
			now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
			transcript := &transcriptWitness{}
			q, target, ids, combined := unverifiedBatch(t, &now, transcript)
			info := batchOf(t, q, ids[1])
			// The transcript holds member 2 inside this batch, nothing else.
			transcript.prompts = append(transcript.prompts, MemberText(info.ID, 2, 3, batchTexts[1]))
			if earlier {
				now = now.Add(time.Second)
				dispatchOnce(t, q, target)
				if status, done := q.Finished(ids[1]); !done || status != "delivered (found in transcript)" {
					t.Fatalf("witnessed member: %q %v", status, done)
				}
			}
			target.pane = composerPane(combined)
			now = now.Add(screenSettleGrace + time.Second)
			dispatchOnce(t, q, target)
			noKeys(t, target, 1)
			for _, id := range []string{ids[0], ids[2]} {
				if message := pendingRecord(t, q, id); message.Reason != batchSubmittedReason {
					t.Fatalf("%s reason=%q", id, message.Reason)
				}
			}
			if status, _ := q.Finished(ids[1]); status != "delivered (found in transcript)" {
				t.Fatalf("witnessed member status=%q", status)
			}
			now = now.Add(witnessWindow)
			dispatchOnce(t, q, target)
			noKeys(t, target, 1)
			for _, id := range []string{ids[0], ids[2]} {
				if status, done := q.Finished(id); !done || status != StatusUnconfirmed {
					t.Fatalf("%s: status=%q done=%v, want unconfirmed (no delivered-by-association)", id, status, done)
				}
			}
		})
	}
}

// The witness finds a member by its place in this batch: the separator that
// names the batch id, then its text. A member whose own text the witness
// cannot see on its own (a stub witness that only knows probes here) is still
// closed by it.
func TestBatchMemberProbeIsSpecificToTheBatch(t *testing.T) {
	info := BatchInfo{ID: "b1.3.abcdef", Members: []string{"q1", "q2", "q3"}}
	probe, ok := memberProbe(info, "q2", batchTexts[1])
	if !ok || probe != "[message 2 of 3, batch b1.3.abcdef]\n"+batchTexts[1] {
		t.Fatalf("probe=%q", probe)
	}
	other := combineWires("b1.3.fedcba", "", batchTexts[:3])
	if strings.Contains(other, probe) {
		t.Fatal("another batch's text holds this member's probe")
	}
	if !strings.Contains(combineWires(info.ID, "", batchTexts[:3]), probe) {
		t.Fatal("the batch's own text does not hold the probe")
	}
	if _, ok := memberProbe(info, "q9", batchTexts[1]); ok {
		t.Fatal("a record outside the batch got a probe")
	}
}

func TestBatchRecoveryFinishesTheCombinedPasteVerbatim(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, target, ids, combined := unverifiedBatch(t, &now, &transcriptWitness{})
	target.pane = composerPane(combined)
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	if len(target.submitted) != 0 {
		t.Fatal("Enter pressed inside the settle grace")
	}
	now = now.Add(screenSettleGrace)
	dispatchOnce(t, q, target)
	if len(target.submitted) != 1 || target.submitted[0] != combined || target.calls != 1 {
		t.Fatalf("submitted=%q calls=%d, want one Enter on the combined text and no paste", target.submitted, target.calls)
	}
	for _, id := range ids {
		if status, done := q.Finished(id); !done || status != "delivered (hanging paste completed)" {
			t.Fatalf("%s: status=%q done=%v", id, status, done)
		}
	}
}

func TestBatchRecoveryPressesEnterOnceOnTheCombinedChip(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, target, ids, combined := unverifiedBatch(t, &now, &transcriptWitness{})
	target.pane = composerPane(chipFor(combined))
	target.chipKeeps = true
	now = now.Add(screenSettleGrace + time.Second)
	dispatchOnce(t, q, target)
	if target.chipEnters != 1 || target.calls != 1 {
		t.Fatalf("chip enters=%d sends=%d", target.chipEnters, target.calls)
	}
	for _, id := range ids {
		if message := pendingRecord(t, q, id); message.Reason != enterPendingReason {
			t.Fatalf("%s reason=%q", id, message.Reason)
		}
	}
	now = now.Add(screenSettleGrace + time.Second)
	dispatchOnce(t, q, target)
	if target.chipEnters != 2 || target.calls != 1 {
		t.Fatalf("chip enters=%d sends=%d, want 2 and 1", target.chipEnters, target.calls)
	}
	for _, id := range ids {
		if status, done := q.Finished(id); !done || status != StatusHangingComposer {
			t.Fatalf("%s: status=%q done=%v", id, status, done)
		}
	}
	rows, err := q.List()
	if err != nil {
		t.Fatal(err)
	}
	notified := map[string]bool{}
	for _, row := range rows {
		if row.From == "bp" && strings.Contains(row.Msg, "they share this outcome") {
			notified[row.To] = true
		}
	}
	if len(notified) != 3 {
		t.Fatalf("notices reached %v, want each of the three senders", notified)
	}
}

func TestBatchMemberCanceledAfterThePasteStopsAllKeys(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, target, ids, combined := unverifiedBatch(t, &now, &transcriptWitness{})
	if _, err := q.Cancel(ids[1]); err != nil {
		t.Fatal(err)
	}
	target.pane = composerPane(combined)
	now = now.Add(screenSettleGrace + time.Second)
	dispatchOnce(t, q, target)
	noKeys(t, target, 1)
	for _, id := range []string{ids[0], ids[2]} {
		closed := doneRecord(t, q, id)
		if closed.Status != StatusHangingComposer || !strings.Contains(closed.Reason, batchWithdrawnNote) {
			t.Fatalf("%s: %+v", id, closed)
		}
	}
	if status, _ := q.Finished(ids[1]); status != "canceled (by operator)" {
		t.Fatalf("canceled member status=%q", status)
	}
}

func TestBatchRecoveryAfterARestartRebuildsTheSameText(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	transcript := &transcriptWitness{}
	q, target, ids, combined := unverifiedBatch(t, &now, transcript)
	restarted := batchQueueAt(newBoundTestQueue(q.Root), &now, transcript)
	target.pane = composerPane(chipFor(combined))
	now = now.Add(screenSettleGrace + time.Second)
	dispatchOnce(t, restarted, target)
	if target.chipEnters != 1 || target.calls != 1 {
		t.Fatalf("chip enters=%d sends=%d", target.chipEnters, target.calls)
	}
	transcript.prompts = append(transcript.prompts, combined)
	now = now.Add(time.Second)
	dispatchOnce(t, restarted, target)
	for _, id := range ids {
		if status, done := restarted.Finished(id); !done || !strings.HasPrefix(status, "delivered") {
			t.Fatalf("%s: status=%q done=%v", id, status, done)
		}
	}
}

// A unit whose records no longer match what was pasted gets no key. After
// batchReleaseGrace its members become ordinary pending records, each sent
// again on its own unless the transcript has it: a duplicate is possible
// after a missed witness, a silent loss is not.
func TestBatchThatNoLongerMatchesIsReleasedOnlyFromAnEmptyComposer(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, target, ids, combined := unverifiedBatch(t, &now, &transcriptWitness{})
	path := filepath.Join(q.pending(), ids[2]+".json")
	message := pendingRecord(t, q, ids[2])
	message.Msg += " (edited)"
	if err := writePending(path, message); err != nil {
		t.Fatal(err)
	}
	target.pane = composerPane(combined)
	// While the composer holds the paste, nothing is released, whatever the
	// time: released records would go to the send path, which must never see
	// a combined paste.
	for _, step := range []time.Duration{screenSettleGrace + time.Second, batchReleaseGrace, 3 * time.Minute} {
		now = now.Add(step)
		dispatchOnce(t, q, target)
		noKeys(t, target, 1)
		for _, id := range ids {
			if message := pendingRecord(t, q, id); message.Batch == nil || message.Reason != batchHeldReason {
				t.Fatalf("%s after +%s: %+v", id, step, message)
			}
		}
	}
	// Someone cleared the composer: the members go back to the line, one
	// paste each, on a later pass.
	target.pane = composerPane("")
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	noKeys(t, target, 1)
	for _, id := range ids {
		message := pendingRecord(t, q, id)
		if message.Batch != nil || message.NoRepaste || !strings.HasPrefix(message.Reason, "released from combined paste") {
			t.Fatalf("%s: %+v", id, message)
		}
	}
	for pass := 0; pass < 3; pass++ {
		now = now.Add(time.Second)
		dispatchOnce(t, q, target)
	}
	for _, id := range ids {
		if status, done := q.Finished(id); !done || status != "delivered" {
			t.Fatalf("%s: status=%q done=%v", id, status, done)
		}
	}
}

// A torn copy of a combined paste is never cleared and never resent: it cannot
// be told apart from a torn copy of another paste closely enough to erase it.
// Every later pass is checked, not only the first.
func TestBatchTornCopyGetsNoKeysAndNoResend(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, target, ids, combined := unverifiedBatch(t, &now, &transcriptWitness{})
	target.pane = deepPane(strings.Replace(combined, "third synthetic", "third", 1))
	for _, step := range []time.Duration{screenSettleGrace + time.Second, time.Minute, 5 * time.Minute, witnessWindow} {
		now = now.Add(step)
		dispatchOnce(t, q, target)
		noKeys(t, target, 1)
	}
	for _, id := range ids {
		if status, done := q.Finished(id); !done || status != StatusUnconfirmed {
			t.Fatalf("%s: status=%q done=%v", id, status, done)
		}
	}
}

// No second paste goes into a target while a combined paste to it may still
// be in the composer: records queued behind it, forced ones included, wait.
func TestBatchHoldsTheLineWhileTheComposerIsNotEmpty(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, target, ids, combined := unverifiedBatch(t, &now, &transcriptWitness{})
	enqueueLine(t, q, &now, batchTexts[3])
	if _, err := q.EnqueueForce("target", "alpha", "[alpha] synthetic forced note behind the batch"); err != nil {
		t.Fatal(err)
	}
	// A chip that is not this paste's: bp may not act on it, and it is not empty.
	target.pane = composerPane(fmt.Sprintf("[Pasted text #3 +%d lines]", strings.Count(combined, "\n")+4))
	for _, step := range []time.Duration{time.Second, screenSettleGrace, 5 * time.Minute} {
		now = now.Add(step)
		dispatchOnce(t, q, target)
		noKeys(t, target, 1)
	}
	now = now.Add(witnessWindow)
	dispatchOnce(t, q, target)
	for _, id := range ids {
		if _, done := q.Finished(id); !done {
			t.Fatalf("%s still pending after the window", id)
		}
	}
}

// A combined paste that is only waiting for the witness, with the composer
// seen empty, lets a forced record in (as an unresolved single paste does),
// while ordinary records keep waiting behind it. The forced paste can never be
// taken for the combined one afterwards.
func TestForcedRecordPassesAWaitingBatchWithAnEmptyComposer(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, target, ids, _ := unverifiedBatch(t, &now, &transcriptWitness{})
	ordinary := enqueueLine(t, q, &now, batchTexts[3])
	forced := "[alpha] synthetic forced note behind the batch, two lines\nwith a continuation"
	if _, err := q.EnqueueForce("target", "alpha", forced); err != nil {
		t.Fatal(err)
	}
	// Inside the screen-settle grace the hold is hard.
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	noKeys(t, target, 1)
	now = now.Add(screenSettleGrace)
	target.sendErr = bptmux.ErrUnverified
	dispatchOnce(t, q, target)
	if len(target.forced) != 1 || !strings.HasSuffix(target.forced[0], forced) || target.calls != 2 {
		t.Fatalf("forced=%q calls=%d", target.forced, target.calls)
	}
	target.sendErr = nil
	// The forced text now sits in the composer, unverified, as text and then
	// as a chip with the combined paste's line count: the batch acts on
	// neither, and the ordinary record still waits.
	for _, pane := range []string{composerPane(forced), composerPane(fmt.Sprintf("[Pasted text #3 +%d lines]", strings.Count(pasted(t, q, ids[0], batchTexts[:3]...), "\n")))} {
		target.pane = pane
		now = now.Add(time.Minute)
		dispatchOnce(t, q, target)
		if len(target.cleared) != 0 || target.chipEnters != 0 || target.calls != 2 {
			t.Fatalf("keys on the forced paste: submitted=%q cleared=%q chip=%d calls=%d", target.submitted, target.cleared, target.chipEnters, target.calls)
		}
		for _, submitted := range target.submitted {
			if strings.Contains(submitted, "messages delivered together") {
				t.Fatalf("the batch acted on another paste: %q", submitted)
			}
		}
		if _, done := q.Finished(ordinary[0]); done {
			t.Fatal("the ordinary record passed the batch")
		}
	}
}

// No combined paste starts while a single paste to the target is unresolved,
// and the single path itself is unchanged by the switch.
func TestBatchDoesNotStartWhileASinglePasteIsUnresolved(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	q.Batch = BatchConfig{}
	first := enqueueLine(t, q, &now, batchTexts[0])
	target := &fakeTarget{alive: true, pane: composerPane(""), sendErr: bptmux.ErrUnverified}
	dispatchOnce(t, q, target)
	if message := pendingRecord(t, q, first[0]); !message.NoRepaste {
		t.Fatalf("single not unverified: %+v", message)
	}
	target.sendErr = nil
	q.Batch = BatchConfig{Enabled: true}
	enqueueLine(t, q, &now, batchTexts[1], batchTexts[2])
	now = now.Add(screenSettleGrace + time.Second)
	dispatchOnce(t, q, target)
	for _, sent := range target.sent {
		if strings.Contains(sent, "messages delivered together") {
			t.Fatalf("a combined paste started behind an unresolved single: %q", target.sent)
		}
	}
}

// Two combined pastes of the same size to one target, both unresolved (an
// older state, or two processes): recovery of one never acts on the other's
// copy — in text or chip form, with or without a wide character.
func TestTwoSameSizeBatchesNeverStandForEachOther(t *testing.T) {
	wide := []string{
		"[alpha] first synthetic note ✅ for the combined delivery test",
		"[beta] second synthetic note ✍️ two lines long\nwith a continuation line",
	}
	for _, tc := range []struct {
		name  string
		texts []string
		chip  bool
	}{
		{"text", batchTexts[:2], false},
		{"chip", batchTexts[:2], true},
		{"wide text", wide, false},
		{"wide chip", wide, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
			q := batchQueue(t, &now, &transcriptWitness{})
			a := enqueueLine(t, q, &now, tc.texts...)
			target := &fakeTarget{alive: true, pane: composerPane(""), sendErr: bptmux.ErrUnverified}
			dispatchOnce(t, q, target)
			// The same texts again, re-sent by their senders (same size, same
			// line count), pasted while the first paste is unresolved.
			again := make([]string, len(tc.texts))
			for i, text := range tc.texts {
				again[i] = strings.Replace(text, "synthetic", "duplicate", 1)
			}
			b := enqueueLine(t, q, &now, again...)
			records, _, err := q.pendingRecords()
			if err != nil {
				t.Fatal(err)
			}
			var members []record
			for _, rec := range records {
				if rec.ID == b[0] || rec.ID == b[1] {
					members = append(members, rec)
				}
			}
			q.deliverBatch(context.Background(), target, members, testBinding, &lineState{records: members}, nil)
			target.sendErr = nil
			combinedB := pasted(t, q, b[0], again...)
			switch {
			case tc.chip:
				target.pane = composerPane(chipFor(combinedB))
			case tc.name == "wide text":
				// A lossy render of B: one letter lost after a wide glyph.
				target.pane = composerPane(strings.Replace(combinedB, "two lines", "two lnes", 1))
			default:
				target.pane = composerPane(combinedB)
			}
			if tc.name == "wide text" {
				// Without the combined-paste guard (which now refuses it), the
				// lenient single-record classifier would take it as exact:
				// the batch path must not rely on that guard alone.
				restore := bptmux.WithoutBatchGuard()
				lenient := bptmux.ExactPaste(target.pane, []string{combinedB})
				restore()
				if !lenient {
					t.Fatal("fixture: the lenient single-record classifier should call this render exact")
				}
				if bptmux.ExactPaste(target.pane, []string{combinedB}) {
					t.Fatal("the guard let a lossy combined render through")
				}
			}
			now = now.Add(screenSettleGrace + time.Second)
			dispatchOnce(t, q, target)
			noKeys(t, target, 2)
			for _, id := range append(append([]string{}, a...), b...) {
				pendingRecord(t, q, id)
			}
			// A's window ends with B's copy on screen: A is unconfirmed, never
			// hanging, never delivered. Only then, with nothing else
			// unresolved, may B act on its own copy (in the same pass or the
			// next).
			now = now.Add(witnessWindow)
			dispatchOnce(t, q, target)
			for _, id := range a {
				if status, _ := q.Finished(id); status != StatusUnconfirmed {
					t.Fatalf("A member %s: %q", id, status)
				}
			}
			now = now.Add(time.Second)
			dispatchOnce(t, q, target)
			switch {
			case tc.name == "wide text":
				noKeys(t, target, 2)
			case tc.chip:
				if target.chipEnters != 1 || len(target.submitted) != 0 {
					t.Fatalf("chip enters=%d submitted=%q", target.chipEnters, target.submitted)
				}
			default:
				if len(target.submitted) != 1 || target.submitted[0] != combinedB {
					t.Fatalf("submitted=%q", target.submitted)
				}
			}
		})
	}
}

func TestBatchRefusedBeforeThePasteRestoresTheLine(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	ids := enqueueLine(t, q, &now, batchTexts[:3]...)
	before := pendingRecord(t, q, ids[1])
	target := &fakeTarget{alive: true, pane: composerPane(""), sendErr: fmt.Errorf("%w: started a turn", bptmux.ErrBusy)}
	dispatchOnce(t, q, target)
	for _, id := range ids {
		message := pendingRecord(t, q, id)
		if message.NoRepaste || message.Batch != nil {
			t.Fatalf("%s kept a batch intent after a refusal: %+v", id, message)
		}
	}
	if after := pendingRecord(t, q, ids[1]); after.Reason != before.Reason || after.Attempts != before.Attempts {
		t.Fatalf("follower changed: before=%+v after=%+v", before, after)
	}
	target.sendErr = nil
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	if len(target.sent) != 1 || target.sent[0] != "target:"+pasted(t, q, ids[0], batchTexts[:3]...) {
		t.Fatalf("sent=%q", target.sent)
	}
}

// A proven failure reported after the paste (an expired login, a usage-limit
// screen) gives the followers their records back and takes the head down the
// single path for that error: the head alone counts the attempt or waits.
func TestBatchProvenFailureAfterThePaste(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		check func(t *testing.T, head Message)
	}{
		{"not ready", fmt.Errorf("%w: synthetic login screen", bptmux.ErrNotReady), func(t *testing.T, head Message) {
			if head.Attempts != 1 || head.NextTry == 0 {
				t.Fatalf("head=%+v, want one attempt and a backoff", head)
			}
		}},
		{"usage limited", fmt.Errorf("%w: synthetic limit", bptmux.ErrUsageLimited), func(t *testing.T, head Message) {
			if head.NextTry == 0 || !strings.Contains(head.Reason, "synthetic limit") {
				t.Fatalf("head=%+v, want the usage-limit wait", head)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
			q := batchQueue(t, &now, &transcriptWitness{})
			ids := enqueueLine(t, q, &now, batchTexts[:3]...)
			before := []Message{pendingRecord(t, q, ids[1]), pendingRecord(t, q, ids[2])}
			target := &fakeTarget{alive: true, pane: composerPane(""), sendErr: tc.err}
			dispatchOnce(t, q, target)
			head := pendingRecord(t, q, ids[0])
			if head.Batch != nil || head.NoRepaste {
				t.Fatalf("head kept the batch: %+v", head)
			}
			tc.check(t, head)
			for i, id := range ids[1:] {
				after := pendingRecord(t, q, id)
				if after.Batch != nil || after.NoRepaste || after.Reason != before[i].Reason || after.Attempts != 0 {
					t.Fatalf("follower %s not restored: %+v", id, after)
				}
			}
		})
	}
}

func TestBatchUnknownSendErrorKeepsEveryIntent(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	ids := enqueueLine(t, q, &now, batchTexts[:2]...)
	target := &fakeTarget{alive: true, pane: composerPane(""), sendErr: errors.New("tmux paste-buffer: synthetic failure")}
	dispatchOnce(t, q, target)
	for _, id := range ids {
		if message := pendingRecord(t, q, id); !message.NoRepaste || message.Batch == nil {
			t.Fatalf("%s lost its never-paste-again intent: %+v", id, message)
		}
	}
	target.sendErr = nil
	now = now.Add(time.Minute)
	dispatchOnce(t, q, target)
	if target.calls != 1 {
		t.Fatalf("pasted again after an unknown failure: %d sends", target.calls)
	}
}

// faultOn fails writes to the given record ids, the n-th time each is
// written (1-based); 0 fails every write.
func faultOn(t *testing.T, faults map[string]int) {
	t.Helper()
	seen := map[string]int{}
	writeFault = func(path string) error {
		id := strings.TrimSuffix(filepath.Base(path), ".json")
		n, ok := faults[id]
		if !ok {
			return nil
		}
		seen[id]++
		if n == 0 || seen[id] == n {
			return fmt.Errorf("synthetic write failure on %s", id)
		}
		return nil
	}
	t.Cleanup(func() { writeFault = nil })
}

func TestBatchIntentWriteFailureSendsNothing(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	ids := enqueueLine(t, q, &now, batchTexts[:3]...)
	faultOn(t, map[string]int{ids[1]: 1})
	target := &fakeTarget{alive: true, pane: composerPane("")}
	dispatchOnce(t, q, target)
	if target.calls != 0 {
		t.Fatalf("sent after a failed intent: %q", target.sent)
	}
	for _, id := range ids {
		if message := pendingRecord(t, q, id); message.Batch != nil || message.NoRepaste {
			t.Fatalf("%s kept an intent: %+v", id, message)
		}
	}
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	if len(target.sent) != 1 || !strings.Contains(target.sent[0], "3 messages delivered together") {
		t.Fatalf("sent=%q", target.sent)
	}
}

// The intent of the second member fails and so does the restore of the
// first: the first keeps a batch the others do not. That unit cannot be
// verified, so it gets no key and no paste, and is released.
func TestBatchIntentAndRestoreFailureIsReleasedNotLost(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	ids := enqueueLine(t, q, &now, batchTexts[:3]...)
	faultOn(t, map[string]int{ids[1]: 1, ids[0]: 2})
	target := &fakeTarget{alive: true, pane: composerPane("")}
	dispatchOnce(t, q, target)
	if message := pendingRecord(t, q, ids[0]); message.Batch == nil || !message.NoRepaste {
		t.Fatalf("fixture: head should keep its intent: %+v", message)
	}
	writeFault = nil
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	noKeys(t, target, 0)
	now = now.Add(batchReleaseGrace)
	dispatchOnce(t, q, target)
	noKeys(t, target, 0)
	if message := pendingRecord(t, q, ids[0]); message.Batch != nil || message.NoRepaste {
		t.Fatalf("head not released: %+v", message)
	}
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	if target.calls != 1 {
		t.Fatalf("sends=%d after the release", target.calls)
	}
	for _, id := range ids {
		if _, done := q.Finished(id); !done {
			t.Fatalf("%s lost", id)
		}
	}
}

// A refused paste whose follower cannot be given its record back: the head
// goes on alone, the follower still carries the batch, and that unit no
// longer matches — no key on it, released after the grace.
func TestBatchFailedFollowerRestoreIsReleased(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	ids := enqueueLine(t, q, &now, batchTexts[:2]...)
	faultOn(t, map[string]int{ids[1]: 2})
	target := &fakeTarget{alive: true, pane: composerPane(""), sendErr: fmt.Errorf("%w: started a turn", bptmux.ErrBusy)}
	dispatchOnce(t, q, target)
	if message := pendingRecord(t, q, ids[1]); message.Batch == nil {
		t.Fatalf("fixture: follower should keep the batch: %+v", message)
	}
	writeFault = nil
	target.sendErr = nil
	target.pane = composerPane("")
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	noKeys(t, target, 1)
	now = now.Add(batchReleaseGrace)
	dispatchOnce(t, q, target)
	noKeys(t, target, 1)
	if message := pendingRecord(t, q, ids[1]); message.Batch != nil || message.NoRepaste {
		t.Fatalf("follower not released: %+v", message)
	}
	for pass := 0; pass < 2; pass++ {
		now = now.Add(time.Second)
		dispatchOnce(t, q, target)
	}
	for _, id := range ids {
		if _, done := q.Finished(id); !done {
			t.Fatalf("%s lost", id)
		}
	}
}

// A verified paste whose second member could not be closed: that member
// stays pending with its intent, its siblings are delivered, so it is
// submitted — no key, the witness closes it.
func TestBatchFailedMemberFinishPressesNoKey(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	transcript := &transcriptWitness{}
	q := batchQueue(t, &now, transcript)
	ids := enqueueLine(t, q, &now, batchTexts[:3]...)
	faultOn(t, map[string]int{ids[1]: 2})
	target := &fakeTarget{alive: true, pane: composerPane("")}
	dispatchOnce(t, q, target)
	writeFault = nil
	if message := pendingRecord(t, q, ids[1]); !message.NoRepaste || message.Batch == nil {
		t.Fatalf("fixture: %+v", message)
	}
	combined := pasted(t, q, ids[0], batchTexts[:3]...)
	target.pane = composerPane(combined) // a recalled prompt
	now = now.Add(screenSettleGrace + time.Second)
	dispatchOnce(t, q, target)
	noKeys(t, target, 1)
	if message := pendingRecord(t, q, ids[1]); message.Reason != batchSubmittedReason {
		t.Fatalf("reason=%q", message.Reason)
	}
	transcript.prompts = append(transcript.prompts, combined)
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	if status, done := q.Finished(ids[1]); !done || status != "delivered (found in transcript)" {
		t.Fatalf("status=%q done=%v", status, done)
	}
	noKeys(t, target, 1)
}

// An unverified paste whose second member's update failed keeps that member's
// intent (no UnverifiedAt). The unit still matches, so recovery treats it as
// one: the settle grace runs from the paste, then one Enter for all.
func TestBatchFailedMemberUpdateStaysOneUnit(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	ids := enqueueLine(t, q, &now, batchTexts[:3]...)
	faultOn(t, map[string]int{ids[1]: 2})
	target := &fakeTarget{alive: true, pane: composerPane(""), sendErr: bptmux.ErrUnverified}
	dispatchOnce(t, q, target)
	writeFault = nil
	target.sendErr = nil
	if message := pendingRecord(t, q, ids[1]); message.UnverifiedAt != 0 || message.Batch == nil {
		t.Fatalf("fixture: %+v", message)
	}
	combined := pasted(t, q, ids[0], batchTexts[:3]...)
	target.pane = composerPane(combined)
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	noKeys(t, target, 1)
	now = now.Add(screenSettleGrace)
	dispatchOnce(t, q, target)
	if len(target.submitted) != 1 || target.submitted[0] != combined {
		t.Fatalf("submitted=%q", target.submitted)
	}
	for _, id := range ids {
		if status, _ := q.Finished(id); status != "delivered (hanging paste completed)" {
			t.Fatalf("%s: %q", id, status)
		}
	}
}

func TestQclearClearsAWholeCombinedPaste(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, fake, ids, combined := unverifiedBatch(t, &now, &transcriptWitness{})
	fake.pane = deepPane(chipFor(combined))
	target := &eraseTarget{fakeTarget: fake}
	now = now.Add(screenSettleGrace + time.Second)
	result := clearLeftover(t, q, target, ids[1], false)
	if result.Outcome != LeftoverCleared || target.chipErases != 1 {
		t.Fatalf("result=%+v erases=%d", result, target.chipErases)
	}
	for _, id := range ids {
		if status, done := q.Finished(id); !done || status != StatusLeftoverCleared {
			t.Fatalf("%s: status=%q done=%v", id, status, done)
		}
	}
}

func TestQclearCombinedPasteWithAWithdrawnMember(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, fake, ids, combined := unverifiedBatch(t, &now, &transcriptWitness{})
	if _, err := q.Cancel(ids[1]); err != nil {
		t.Fatal(err)
	}
	fake.pane = deepPane(combined)
	target := &eraseTarget{fakeTarget: fake}
	now = now.Add(screenSettleGrace + time.Second)
	result := clearLeftover(t, q, target, ids[0], false)
	if result.Outcome != LeftoverCleared || len(target.cleared) != 1 || target.cleared[0][0] != combined {
		t.Fatalf("result=%+v cleared=%q", result, target.cleared)
	}
	for _, id := range []string{ids[0], ids[2]} {
		if status, _ := q.Finished(id); status != StatusLeftoverCleared {
			t.Fatalf("%s: %q", id, status)
		}
	}
	if status, _ := q.Finished(ids[1]); status != "canceled (by operator)" {
		t.Fatalf("withdrawn member rewritten: %q", status)
	}
}

func TestQclearRefusesAChipWhileAnotherPasteIsUnresolved(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, fake, ids, combined := unverifiedBatch(t, &now, &transcriptWitness{})
	if _, err := enqueueBoundUnverified(t, q, "target", "alpha", "[alpha] synthetic single unverified paste"); err != nil {
		t.Fatal(err)
	}
	fake.pane = deepPane(chipFor(combined))
	target := &eraseTarget{fakeTarget: fake}
	now = now.Add(screenSettleGrace + time.Second)
	result, _ := q.ClearLeftover(context.Background(), target, ids[0], LeftoverOptions{Actor: "operator", Authorize: allowAll})
	if result.Outcome != LeftoverRefused || target.keys() != 0 {
		t.Fatalf("result=%+v keys=%d", result, target.keys())
	}
}

func TestQclearRefusesACombinedPasteItCannotRebuild(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, fake, ids, combined := unverifiedBatch(t, &now, &transcriptWitness{})
	path := filepath.Join(q.pending(), ids[0]+".json")
	message := pendingRecord(t, q, ids[0])
	message.Msg += " (edited)"
	if err := writePending(path, message); err != nil {
		t.Fatal(err)
	}
	fake.pane = deepPane(combined)
	target := &eraseTarget{fakeTarget: fake}
	now = now.Add(screenSettleGrace + time.Second)
	result := clearLeftover(t, q, target, ids[2], false)
	if result.Outcome != LeftoverRefused || target.keys() != 0 || !strings.Contains(result.Detail, "message text") {
		t.Fatalf("result=%+v keys=%d", result, target.keys())
	}
}

func TestBatchMarkerGates(t *testing.T) {
	root := t.TempDir()
	q := New(root)
	if reason := q.CLIBatchCheck()(); reason == "" {
		t.Fatal("no marker, yet the CLI may batch")
	}
	if err := q.WriteBatchMarker(); err != nil {
		t.Fatal(err)
	}
	if reason := q.CLIBatchCheck()(); reason != "" {
		t.Fatalf("live marker refused: %s", reason)
	}
	// A marker left by a daemon that is gone (same pid, other start time).
	write := func(m batchMarker) {
		data, _ := json.Marshal(m)
		if err := os.WriteFile(filepath.Join(root, batchMarkerName), data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(batchMarker{Version: batchMarkerVersion, PID: os.Getpid(), Start: "1"})
	if q.CLIBatchCheck()() == "" {
		t.Fatal("stale start time accepted")
	}
	write(batchMarker{Version: batchMarkerVersion + 1, PID: os.Getpid()})
	if q.CLIBatchCheck()() == "" {
		t.Fatal("other version accepted")
	}
	if err := q.WriteBatchMarker(); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "bp")
	if err := os.WriteFile(exe, []byte("v1"), 0755); err != nil {
		t.Fatal(err)
	}
	gate := q.DaemonBatchCheck(exe)
	if reason := gate(); reason != "" {
		t.Fatalf("unchanged executable refused: %s", reason)
	}
	replacement := exe + ".new"
	if err := os.WriteFile(replacement, []byte("v0-older"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, exe); err != nil {
		t.Fatal(err)
	}
	if gate() == "" {
		t.Fatal("a replaced executable did not stop combined pastes")
	}
}

func TestSlowPassIsReportedOnceAndRateLimited(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	q.SlowPass = time.Nanosecond
	enqueueLine(t, q, &now, batchTexts[0])
	target := &fakeTarget{alive: true, pane: composerPane("")}
	var reports []string
	for pass := 0; pass < 2; pass++ {
		if err := q.Dispatch(context.Background(), target, func(m string) { reports = append(reports, m) }); err != nil {
			t.Fatal(err)
		}
	}
	slow := 0
	for _, line := range reports {
		if strings.HasPrefix(line, "msgq: slow delivery pass:") {
			slow++
			if !strings.Contains(line, "target ") || !strings.Contains(line, "1 lines") {
				t.Fatalf("line=%q", line)
			}
		}
	}
	if slow != 1 {
		t.Fatalf("slow-pass lines=%d, want 1: %q", slow, reports)
	}
}

func TestBatchInfoSurvivesARoundTrip(t *testing.T) {
	info := BatchInfo{ID: "b1.2", Members: []string{"q1", "q2"}, Hash: batchHash("x"), At: 1.5}
	m := Message{ID: "q1", To: "target", From: "alpha", Msg: "[alpha] x", Batch: &info}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var back Message
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.Batch == nil || back.Batch.ID != info.ID || strings.Join(back.Batch.Members, ",") != "q1,q2" || back.Batch.Hash != info.Hash {
		t.Fatalf("back=%+v", back.Batch)
	}
	plain, _ := json.Marshal(Message{ID: "q3"})
	if strings.Contains(string(plain), "batch") {
		t.Fatalf("a record without a batch carries the key: %s", plain)
	}
}

// A member is witnessed only inside its own batch (separator plus text): the
// same text in another prompt neither closes it nor makes qclear treat the
// combined paste as submitted.
func TestBatchMemberIsWitnessedOnlyInsideItsBatch(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	transcript := &transcriptWitness{}
	q, fake, ids, combined := unverifiedBatch(t, &now, transcript)
	transcript.prompts = append(transcript.prompts, batchTexts[:3]...)
	now = now.Add(time.Minute)
	dispatchOnce(t, q, fake)
	for _, id := range ids {
		if _, done := q.Finished(id); done {
			t.Fatalf("%s closed by its bare text", id)
		}
	}
	fake.pane = deepPane(combined)
	target := &eraseTarget{fakeTarget: fake}
	result := clearLeftover(t, q, target, ids[1], false)
	if result.Outcome != LeftoverCleared || len(target.cleared) != 1 {
		t.Fatalf("result=%+v cleared=%q", result, target.cleared)
	}
}

// One pass reads the transcript once per combined paste, through WitnessAll,
// and never asks per member.
func TestBatchWitnessReadsTheTranscriptOncePerPass(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, target, ids, _ := unverifiedBatch(t, &now, &transcriptWitness{})
	single, all := 0, 0
	q.Witness = func(string, string, time.Time) bool { single++; return false }
	q.WitnessAll = func(_ string, texts []string, _ time.Time) []bool {
		all++
		if len(texts) != len(ids) {
			t.Fatalf("asked for %d texts, want %d", len(texts), len(ids))
		}
		for i, text := range texts {
			if !strings.HasPrefix(text, "[message ") || !strings.HasSuffix(text, batchTexts[i]) {
				t.Fatalf("text %d is not a probe: %q", i, text)
			}
		}
		return make([]bool, len(texts))
	}
	for pass := 1; pass <= 3; pass++ {
		now = now.Add(time.Minute)
		dispatchOnce(t, q, target)
		if all != pass || single != 0 {
			t.Fatalf("after pass %d: WitnessAll=%d Witness=%d", pass, all, single)
		}
	}
}

// The batch clause stands as its own sentence before the hints, and Start:
// stays last.
func TestBatchNoticeKeepsItsOwnSentence(t *testing.T) {
	info := BatchInfo{ID: "b1.3.abcdef", Members: []string{"q1", "q2", "q3"}}
	message := Message{ID: "q2", To: "target", From: "alpha", Msg: "[alpha] synthetic note", Batch: &info}
	for _, external := range []bool{false, true} {
		notice := noticeText(message, false, false, external)
		together := strings.Index(notice, ". It was pasted as one prompt with 2 other message(s): q1, q3 (batch b1.3.abcdef); they share this outcome. Inspect with")
		if together < 0 {
			t.Fatalf("external=%v notice=%q", external, notice)
		}
		if start := strings.Index(notice, "Start:"); !external && start < together {
			t.Fatalf("Start: before the batch clause: %q", notice)
		}
	}
}

// delivery.batchTargets limits combined pastes to the listed agents.
func TestBatchTargetsLimitWhoGetsCombinedPastes(t *testing.T) {
	if !(BatchConfig{}).covers("anyone") {
		t.Fatal("an empty list must cover every target")
	}
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	q.Batch.Targets = []string{"other", "target-2"}
	enqueueLine(t, q, &now, batchTexts[:3]...)
	target := &fakeTarget{alive: true, pane: composerPane("")}
	dispatchOnce(t, q, target)
	if len(target.sent) != 1 || target.sent[0] != "target:"+batchTexts[0] {
		t.Fatalf("an unlisted target got %q", target.sent)
	}
	q.Batch.Targets = []string{"target"}
	now = now.Add(time.Second)
	dispatchOnce(t, q, target)
	if len(target.sent) != 2 || !strings.HasPrefix(target.sent[1], "target:[batch ") || !strings.HasSuffix(target.sent[1], batchTexts[2]) {
		t.Fatalf("a listed target got %q", target.sent)
	}
}

// Every record and log line this bp writes carries fmt. A write without it
// after the daemon announced itself is an older bp's: no combined paste
// starts for an hour after the last one.
func TestOlderWriterStopsCombinedPastes(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q := batchQueue(t, &now, &transcriptWitness{})
	if err := q.WriteBatchMarker(); err != nil {
		t.Fatal(err)
	}
	gate := q.CLIBatchCheck()
	target := &fakeTarget{alive: true, pane: composerPane("")}
	var reports []string
	pass := func() {
		t.Helper()
		if err := q.Dispatch(context.Background(), target, func(m string) { reports = append(reports, m) }); err != nil {
			t.Fatal(err)
		}
	}
	older := func(id string, at time.Time) {
		t.Helper()
		path := filepath.Join(q.pending(), id+".json")
		raw := rawRecord(t, path)
		if raw["fmt"] != float64(recordFormat) {
			t.Fatalf("%s written without fmt: %v", id, raw)
		}
		delete(raw, "fmt")
		data, _ := json.Marshal(raw)
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	// Written before the daemon started: not evidence.
	before := enqueueLine(t, q, &now, batchTexts[0])
	older(before[0], now.Add(-time.Hour))
	pass()
	if reason := gate(); reason != "" {
		t.Fatalf("a record from before the daemon stopped combined pastes: %s", reason)
	}
	if _, err := os.Stat(filepath.Join(q.Root, olderWriterName)); err == nil {
		t.Fatal("evidence written for a record from before the daemon")
	}
	// Rewritten after it: evidence, reported once, and the gate refuses.
	after := enqueueLine(t, q, &now, batchTexts[1])
	older(after[0], now)
	now = now.Add(time.Second)
	pass()
	pass()
	if reason := gate(); !strings.Contains(reason, "an older bp wrote pending record "+after[0]) {
		t.Fatalf("gate=%q", reason)
	}
	if n := strings.Count(strings.Join(reports, "\n"), "msgq: an older bp wrote"); n != 1 {
		t.Fatalf("reported %d times: %q", n, reports)
	}
	now = now.Add(olderWriterQuiet)
	if reason := gate(); reason != "" {
		t.Fatalf("still refused after the quiet time: %s", reason)
	}
	// A message-log line without fmt for a message finished after the marker.
	data, err := os.ReadFile(MessageLogPath(q.Root))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if !strings.Contains(line, fmt.Sprintf(`"fmt":%d`, recordFormat)) {
			t.Fatalf("log line without fmt: %s", line)
		}
	}
	f, err := os.OpenFile(MessageLogPath(q.Root), os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(f, `{"id":"q900","to":"target","from":"alpha","msg":"x","ts":%d,"finished":%d,"status":"delivered"}`+"\n", now.Unix(), now.Unix())
	f.Close()
	now = now.Add(time.Second)
	pass()
	if reason := gate(); !strings.Contains(reason, "the message-log line of q900") {
		t.Fatalf("gate=%q", reason)
	}
}

// blindTarget is a pane that exists but whose screen cannot be read.
type blindTarget struct{ *fakeTarget }

func (b *blindTarget) Capture(context.Context, string) (string, error) {
	return "", errors.New("synthetic capture failure")
}
func (b *blindTarget) CaptureAnsi(context.Context, string) (string, error) {
	return "", errors.New("synthetic capture failure")
}

// A combined paste that no longer matches its records, on a pane whose screen
// cannot be read, holds its line without keys only until the witness window
// ends; then its members close unconfirmed, and the notice claims nothing
// about the composer.
func TestUnmatchedBatchOnAnUnreadablePaneClosesWithTheWindow(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.Local)
	q, fake, ids, _ := unverifiedBatch(t, &now, &transcriptWitness{})
	stripBatch(t, q, ids[1])
	target := &blindTarget{fakeTarget: fake}
	for _, step := range []time.Duration{screenSettleGrace + time.Second, batchReleaseGrace, 5 * time.Minute} {
		now = now.Add(step)
		if err := q.Dispatch(context.Background(), target, nil); err != nil {
			t.Fatal(err)
		}
		noKeys(t, fake, 1)
		for _, id := range ids {
			if _, done := q.Finished(id); done {
				t.Fatalf("%s closed early after +%s", id, step)
			}
		}
	}
	if message := pendingRecord(t, q, ids[0]); message.Reason != batchUnreadReason {
		t.Fatalf("reason=%q", message.Reason)
	}
	now = now.Add(witnessWindow)
	if err := q.Dispatch(context.Background(), target, nil); err != nil {
		t.Fatal(err)
	}
	noKeys(t, fake, 1)
	for i, id := range ids {
		if i == 1 {
			// The rewritten record is an ordinary pending message again; it
			// goes in alone once the screen can be read and the box is empty.
			if message := pendingRecord(t, q, id); message.Batch != nil || message.NoRepaste {
				t.Fatalf("rewritten member: %+v", message)
			}
			continue
		}
		if status, done := q.Finished(id); !done || status != StatusUnconfirmed {
			t.Fatalf("%s: status=%q done=%v", id, status, done)
		}
	}
	notice := noticeText(doneRecord(t, q, ids[0]), false, false, false)
	if !strings.Contains(notice, "COULD NOT READ THE TARGET'S SCREEN") || strings.Contains(notice, "no longer in the composer") || strings.Contains(notice, "COMPOSER WAS NOT EMPTY") {
		t.Fatalf("notice=%q", notice)
	}
}
