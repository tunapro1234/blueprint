package book

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"blueprint/internal/cache"
	bptmux "blueprint/internal/tmux"
)

func TestAgyRuntime(t *testing.T) {
	dir := t.TempDir()
	const id = "12345678-1234-1234-1234-123456789abc"
	l := &cache.LocalBinding{Harness: "agy", Home: dir, CWD: dir, PID: 123, Path: filepath.Join(dir, "observation.json")}
	agent := Agent{Name: "test", Folder: dir, Launch: &bptmux.OpenOptions{Agy: true}, Local: l}
	o := cache.LocalObservation{SessionID: id, Phase: "idle", CWD: dir, ObservedAt: time.Now(), Model: "model"}
	save := func() {
		b, _ := json.Marshal(o)
		if err := os.WriteFile(l.Path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	save()
	if AgyConversation(agent) != id {
		t.Fatal("no resume binding")
	}
	pane := "────────────────────\n> \n────────────────────\nbp agy · idle\n"
	observe := func(pid int, s string) cache.State {
		v, _ := ObservedRuntimeState(context.Background(), agent, bptmux.PaneProcess{PID: pid, Command: "agy"}, s, nil)
		return v
	}
	v := observe(l.PID, pane)
	if v.Runtime != "agy" || v.Model != "model" || v.Activity.ThreadID != id || v.Activity.DeliveryBlocked || runtimeBlockReason("test", Fleet{}, v, false) != "" {
		t.Fatal(v.Activity)
	}
	wantTranscript := filepath.Join(dir, ".gemini", "antigravity-cli", "brain", id, ".system_generated", "logs", "transcript_full.jsonl")
	if v.Path != wantTranscript || v.Activity.TranscriptPath != wantTranscript {
		t.Fatalf("transcript path=%q activity=%q, want %q", v.Path, v.Activity.TranscriptPath, wantTranscript)
	}
	// A draft in an idle agy composer still blocks fresh sends (DeliveryBlocked
	// and ComposerContentBlockReason), while keeping State="idle" like Claude
	// and Codex so verified stuck-paste recovery and bp qclear can run.
	draftPane := strings.Replace(pane, "> ", "> draft", 1)
	draftState := observe(l.PID, draftPane)
	if !draftState.Activity.DeliveryBlocked || draftState.Activity.State != "idle" || bptmux.ComposerContentBlockReason(draftPane, nil) == "" {
		t.Fatalf("draft state=%+v block=%q", draftState.Activity, bptmux.ComposerContentBlockReason(draftPane, nil))
	}
	for _, v := range []cache.State{observe(999, pane), observe(l.PID, "Select login method:"), observe(l.PID, "unknown screen")} {
		if !v.Activity.DeliveryBlocked || runtimeBlockReason("test", Fleet{}, v, true) == "" {
			t.Fatal(v.Activity)
		}
	}
	o.Phase = "mismatch"
	save()
	if v := observe(l.PID, pane); v.Activity.ThreadID != "" || runtimeBlockReason("test", Fleet{}, v, true) == "" {
		t.Fatal("changed conversation accepted")
	}
	o.Phase = "working"
	save()
	if runtimeBlockReason("test", Fleet{}, observe(l.PID, pane), true) == "" {
		t.Fatal("force broke through busy turn")
	}
	o.CWD = "/foreign"
	save()
	if AgyConversation(agent) != "" {
		t.Fatal("accepted foreign cwd")
	}
}
