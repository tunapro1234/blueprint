package msgq

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bptmux "blueprint/internal/tmux"
)

// An unverified paste keeps its cause and the screen it left behind on the
// record, even after the reason is rewritten by later passes.
func TestUnverifiedPasteKeepsCauseAndScreen(t *testing.T) {
	now := time.Date(2026, 11, 30, 14, 47, 0, 0, time.UTC)
	q := heldQueue(t, &now)
	id, err := q.Enqueue("target", "sender", witnessable)
	if err != nil {
		t.Fatal(err)
	}
	cause := fmt.Errorf("%w: %s", bptmux.ErrUnverified, bptmux.UnverifiedClientActive)
	target := &fakeTarget{alive: true, pane: composerPane(""), sendErr: cause}
	if err := q.Dispatch(context.Background(), target, nil); err != nil {
		t.Fatal(err)
	}
	record, err := read(filepath.Join(q.pending(), id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if record.UnverifiedCause != cause.Error() || record.UnverifiedScreen == "" || record.UnverifiedScreen != paneTail(target.pane, unverifiedSnapshotRows) {
		t.Fatalf("cause=%q screen=%q", record.UnverifiedCause, record.UnverifiedScreen)
	}
}

// Our text, whole, with another message pasted after it: the record must say
// it was not sent and is still in the box, not that it left the composer.
func TestMixedComposerIsReportedAsNotSent(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	q := newBoundTestQueue(t.TempDir())
	q.Now = func() time.Time { return now }
	q.NoticeOwner = "coordinator"
	id, err := enqueueBoundUnverified(t, q, "target", "server-main", witnessable)
	if err != nil {
		t.Fatal(err)
	}
	later := "[whatsapp] a later message pasted onto the same composer"
	target := &fakeTarget{pane: deepPane(witnessable + later), sessions: map[string]bool{"target": true, "server-main": true}}
	if bptmux.ExactPaste(target.pane, []string{witnessable}) || !bptmux.ComposerContains(target.pane, witnessable) {
		t.Fatalf("fixture is not a mixed composer: %s", target.pane)
	}
	now = now.Add(witnessWindow + time.Minute)
	if err := q.Dispatch(context.Background(), target, nil); err != nil {
		t.Fatal(err)
	}
	if len(target.submitted) != 0 || len(target.cleared) != 0 {
		t.Fatalf("a mixed composer got keys: %+v", target)
	}
	status, done := q.Finished(id)
	if !done || status != StatusMixedComposer {
		pending, _ := q.Record(id)
		t.Fatalf("status=%q done=%v pending=%+v", status, done, pending)
	}
	notices, err := q.List()
	if err != nil || len(notices) != 1 || notices[0].To != "server-main" ||
		!strings.Contains(notices[0].Msg, "message was not delivered") || !strings.Contains(notices[0].Msg, "STILL IN THE COMPOSER WITH OTHER TEXT") {
		t.Fatalf("notice=%+v err=%v", notices, err)
	}
}
