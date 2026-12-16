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

func TestLocalRuntimeNeedsLaunchBindingNotCWDTitleOrNewestFile(t *testing.T) {
	t.Run("claude", func(t *testing.T) {
		harness := "claude"
		dir := t.TempDir()
		id := "11111111-1111-1111-1111-111111111111"
		filename := id + ".jsonl"
		path := filepath.Join(dir, filename)
		stamp := time.Now().UTC().Format(time.RFC3339Nano)
		rows := []any{map[string]any{"type": "assistant", "effort": "medium", "timestamp": stamp, "message": map[string]any{"model": "claude-fable-5-1", "stop_reason": "end_turn"}}, map[string]any{"type": "system", "subtype": "turn_duration", "timestamp": stamp}}
		var data []byte
		for _, row := range rows {
			b, _ := json.Marshal(row)
			data = append(data, append(b, '\n')...)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		count := 30000
		o := cache.LocalObservation{SessionID: id, TranscriptPath: path, CWD: dir, Window: 200000, Context: &count, ObservedAt: time.Now().UTC()}
		b := &cache.LocalBinding{Path: filepath.Join(dir, "observation.json"), PID: 123, Harness: harness}
		dump, _ := json.Marshal(o)
		if err := os.WriteFile(b.Path, dump, 0600); err != nil {
			t.Fatal(err)
		}
		a := &cache.Activity{State: "unknown", ObservedAt: time.Now().UTC()}
		s := localRuntime(b, 123, a)
		if a.State != "idle" || a.ThreadID != id || s.Model == "" {
			t.Fatalf("state=%+v activity=%+v", s, a)
		}
		if harness == "claude" && (s.Window != 200000 || s.CtxTokens != 30000 || s.Effort != "medium") {
			t.Fatalf("Claude metrics: %+v", s)
		}
		a = &cache.Activity{State: "unknown", ObservedAt: time.Now().UTC()}
		s = localRuntime(b, 124, a)
		if a.State != "unknown" || s.Model != "" || !strings.Contains(a.Reason, "PID") {
			t.Fatal("reused pane accepted", s, a)
		}
	})
}

func TestLocalCodexMetadataRejectsAnotherThreadAndSubagent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	for _, source := range []any{"cli", map[string]any{"subagent": map[string]string{"parent_thread_id": "parent"}}} {
		data, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": "id", "cwd": dir, "source": source}})
		if err := os.WriteFile(path, append(data, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
		o := cache.LocalObservation{SessionID: "id", CWD: dir, TranscriptPath: path}
		want := false
		if s, ok := source.(string); ok && s == "cli" {
			want = true
		}
		if localCodexMeta(o) != want {
			t.Fatal(source)
		}
		o.SessionID = "other"
		if localCodexMeta(o) {
			t.Fatal("different thread accepted")
		}
	}
}

func TestManualCompactCompletionClearsStaleLocalTurn(t *testing.T) {
	now := time.Now().UTC()
	old := now.Add(-time.Hour).Format(time.RFC3339Nano)
	stamp := now.Format(time.RFC3339Nano)
	prompt := `{"type":"user","timestamp":"` + old + `","message":{"content":"old task"}}`
	boundary := `{"type":"system","subtype":"compact_boundary","timestamp":"` + stamp + `","compactMetadata":{"trigger":"manual"}}`
	summary := `{"type":"user","isCompactSummary":true,"timestamp":"` + stamp + `","message":{"content":"summary"}}`
	done := `{"type":"user","timestamp":"` + stamp + `","message":{"content":"<local-command-stdout>\u001b[2mCompacted (ctrl+o to see full summary)\u001b[22m</local-command-stdout>"}}`
	newer := `{"type":"user","timestamp":"` + now.Add(time.Millisecond).Format(time.RFC3339Nano) + `","message":{"content":"new task"}}`
	for _, tc := range []struct {
		name string
		rows []string
		want string
	}{
		{"manual", []string{prompt, boundary, summary, done}, "idle"},
		{"auto", []string{prompt, strings.ReplaceAll(boundary, "manual", "auto"), summary, done}, "unknown"},
		{"no completion", []string{prompt, boundary, summary}, "unknown"},
		{"no summary", []string{prompt, boundary, done}, "unknown"},
		{"new work", []string{prompt, boundary, summary, done, newer}, "working"},
		{"new work before echo", []string{prompt, boundary, summary, newer, done}, "working"},
		{"sidechain", []string{prompt, boundary, summary, strings.Replace(done, `"type":"user"`, `"type":"user","isSidechain":true`, 1)}, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			id := "11111111-1111-1111-1111-111111111111"
			path := filepath.Join(dir, id+".jsonl")
			if err := os.WriteFile(path, []byte(strings.Join(tc.rows, "\n")+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			obs := cache.LocalObservation{SessionID: id, TranscriptPath: path, CWD: dir, ObservedAt: now}
			b := &cache.LocalBinding{Path: filepath.Join(dir, "observation.json"), PID: 123, Harness: "claude"}
			data, _ := json.Marshal(obs)
			if err := os.WriteFile(b.Path, data, 0600); err != nil {
				t.Fatal(err)
			}
			a := &cache.Activity{State: "unknown", ObservedAt: now}
			localRuntime(b, 123, a)
			if a.State != tc.want {
				t.Fatalf("%+v; want %s", a, tc.want)
			}
		})
	}
}

// A crash-resumed harness leaves the pre-crash turn open in its transcript
// (Codex writes no turn_aborted for "Conversation interrupted"). Before this
// fix such agents read "unknown: local turn evidence stale" forever and bp
// msg queued to them indefinitely.
func TestOpenTurnFromBeforeProcessStartIsNotLive(t *testing.T) {
	now := time.Now().UTC()
	opened := now.Add(-2 * time.Hour)
	for _, tc := range []struct {
		name    string
		started time.Time
		want    string
	}{
		{"resumed after crash", now.Add(-time.Hour), "idle"},
		{"same process still in turn", now.Add(-3 * time.Hour), "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := processStartedAt
			t.Cleanup(func() { processStartedAt = saved })
			processStartedAt = func(pid int) (time.Time, bool) { return tc.started, pid == 123 }
			dir := t.TempDir()
			id := "11111111-1111-1111-1111-111111111111"
			path := filepath.Join(dir, id+".jsonl")
			row := `{"type":"user","timestamp":"` + opened.Format(time.RFC3339Nano) + `","message":{"content":"old task"}}`
			if err := os.WriteFile(path, []byte(row+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			b := &cache.LocalBinding{Path: filepath.Join(dir, "observation.json"), PID: 123, Harness: "claude"}
			data, _ := json.Marshal(cache.LocalObservation{SessionID: id, TranscriptPath: path, CWD: dir, ObservedAt: now})
			if err := os.WriteFile(b.Path, data, 0600); err != nil {
				t.Fatal(err)
			}
			a := &cache.Activity{State: "unknown", ObservedAt: now}
			localRuntime(b, 123, a)
			if a.State != tc.want {
				t.Fatalf("%+v; want %s", a, tc.want)
			}
		})
	}
}

func TestProcessStartedAtReadsThisProcess(t *testing.T) {
	started, ok := processStartedAt(os.Getpid())
	if !ok || started.After(time.Now()) || time.Since(started) > 24*time.Hour {
		t.Fatalf("started=%v ok=%v", started, ok)
	}
}

func TestCodexLocalDisplayFallbackWithoutRelaxingAuthority(t *testing.T) {
	const id = "01a2733f-610d-7551-9613-06c666213351"
	const otherID = "01a2733f-610d-7551-9613-06c666213352"
	home, err := os.MkdirTemp("", "bp-codex-disp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	work := filepath.Join(home, "work")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	writeRollout := func(threadID, cwd string, source any, tokens int, model, effort string) string {
		day := filepath.Join(home, "sessions", "2026", "12", "17")
		if err := os.MkdirAll(day, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(day, "rollout-"+threadID+".jsonl")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		now := time.Now().UTC().Format(time.RFC3339Nano)
		rows := []any{
			map[string]any{"type": "session_meta", "payload": map[string]any{"id": threadID, "cwd": cwd, "source": source}},
			map[string]any{"type": "turn_context", "payload": map[string]any{"model": model, "effort": effort}},
			map[string]any{"type": "event_msg", "timestamp": now, "payload": map[string]any{"type": "token_count", "info": map[string]any{"last_token_usage": map[string]int{"total_tokens": tokens}, "model_context_window": 258400}}},
			map[string]any{"type": "event_msg", "timestamp": now, "payload": map[string]any{"type": "task_complete"}},
		}
		for _, row := range rows {
			if err := json.NewEncoder(f).Encode(row); err != nil {
				t.Fatal(err)
			}
		}
		return path
	}
	rolloutPath := writeRollout(id, work, "vscode", 182500, "gpt-6.3-astra", "high")
	pid := os.Getpid() // live process with no Codex writer lock

	idlePane := "› Ask Codex to do anything\n  gpt-6.3-astra high · " + work + "\n"
	busyPane := "◦ Working (4s • esc to interrupt)\n" + idlePane
	baseAgent := Agent{
		Name:   "advice-cx",
		Folder: work,
		Launch: &bptmux.OpenOptions{Codex: true, Resume: true, ResumeID: id},
		Local:  &cache.LocalBinding{PID: pid, Home: home, Harness: "codex", CWD: work},
	}

	// Quiet pane: display metrics come from the explicit per-thread rollout,
	// while authority/delivery stays strictly fail-closed.
	state, recognized := ObservedRuntimeState(context.Background(), baseAgent, bptmux.PaneProcess{Command: "codex", PID: pid}, idlePane, nil)
	if !recognized || !state.Known || state.CtxTokens != 182500 || state.Model != "gpt-6.3-astra" || state.Effort != "high" {
		t.Fatalf("display fallback missed live metrics: %+v", state)
	}
	a := state.Activity
	if a == nil || a.State != "unknown" || a.ThreadID != "" || a.Binding != "" || a.TranscriptPath != "" || !a.DeliveryBlocked || a.Reason != errWaitingForLocalCodexWriter {
		t.Fatalf("display fallback relaxed authority: %+v", a)
	}
	if reason := runtimeBlockReason("advice-cx", Fleet{Agents: map[string]Agent{"advice-cx": baseAgent}}, state, false); reason == "" {
		t.Fatal("delivery block was relaxed by display fallback")
	}

	// Working pane: live screen spinner stays working alongside live display metrics.
	workingState, _ := ObservedRuntimeState(context.Background(), baseAgent, bptmux.PaneProcess{Command: "codex", PID: pid}, busyPane, nil)
	if !workingState.Known || workingState.CtxTokens != 182500 || workingState.Activity.State != "working" || !workingState.Activity.DeliveryBlocked || workingState.Activity.ThreadID != "" {
		t.Fatalf("working display state wrong: %+v %+v", workingState, workingState.Activity)
	}

	// Shared app-server socket supplies verified thread path/model while keeping
	// authority/delivery strictly fail-closed when local writer lock is absent.
	sock := filepath.Join(home, "app-server-control", "app-server-control.sock")
	_, serverDone := startFakeRuntimeAppServer(t, sock, id, work, rolloutPath, map[string]any{"type": "idle"})
	appState, _ := ObservedRuntimeState(context.Background(), baseAgent, bptmux.PaneProcess{Command: "codex", PID: pid}, idlePane, nil)
	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fake app-server was not queried")
	}
	if !appState.Known || appState.CtxTokens != 182500 || appState.Model != "gpt-6-luna" || appState.Activity.State != "unknown" || !appState.Activity.DeliveryBlocked || appState.Activity.ThreadID != "" {
		t.Fatalf("app-server display fallback wrong: %+v %+v", appState, appState.Activity)
	}
	_ = os.Remove(sock)

	// Conflicting pins fail closed.
	conflict := baseAgent
	conflict.IdentityThreadID = otherID
	s, _ := ObservedRuntimeState(context.Background(), conflict, bptmux.PaneProcess{Command: "codex", PID: pid}, idlePane, nil)
	if s.Known || s.Model != "" {
		t.Fatalf("conflicting thread pins should fail closed: %+v", s)
	}

	// No explicit thread ID never guesses by cwd/mtime.
	unbound := baseAgent
	unbound.Launch = &bptmux.OpenOptions{Codex: true}
	s, _ = ObservedRuntimeState(context.Background(), unbound, bptmux.PaneProcess{Command: "codex", PID: pid}, idlePane, nil)
	if s.Known || s.Model != "" {
		t.Fatalf("unbound session guessed by cwd/mtime: %+v", s)
	}

	// Reused pane (PID mismatch) fails closed.
	s, _ = ObservedRuntimeState(context.Background(), baseAgent, bptmux.PaneProcess{Command: "codex", PID: pid + 1}, idlePane, nil)
	if s.Known || s.Model != "" || !strings.Contains(s.Activity.Reason, "PID") {
		t.Fatalf("reused pane accepted: %+v %+v", s, s.Activity)
	}

	// Subagent rollout is rejected.
	writeRollout(otherID, work, map[string]any{"subagent": map[string]string{"parent_thread_id": id}}, 99999, "gpt-6.3-astra", "low")
	subAgent := baseAgent
	subAgent.Launch = &bptmux.OpenOptions{Codex: true, Resume: true, ResumeID: otherID}
	s, _ = ObservedRuntimeState(context.Background(), subAgent, bptmux.PaneProcess{Command: "codex", PID: pid}, idlePane, nil)
	if s.Known || s.Model != "" {
		t.Fatalf("subagent rollout accepted for root display: %+v", s)
	}

	// CWD mismatch is rejected.
	wrongFolder := baseAgent
	wrongFolder.Folder = "/other/folder"
	wrongFolder.Local = &cache.LocalBinding{PID: pid, Home: home, Harness: "codex", CWD: "/other/folder"}
	s, _ = ObservedRuntimeState(context.Background(), wrongFolder, bptmux.PaneProcess{Command: "codex", PID: pid}, idlePane, nil)
	if s.Known || s.Model != "" {
		t.Fatalf("mismatched cwd accepted: %+v", s)
	}
}
