package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestAgyLocal(t *testing.T) {
	for _, args := range [][]string{{"--model", "foo", "login"}, {"--prompt=ok"}, {"-p", "ask"}, {"conversations", "list"}, {"--agent=default", "mcp", "list"}, {"--version"}, {"acp"}} {
		if !batchCommand("agy", args) {
			t.Fatal(args)
		}
	}
	id := "12345678-1234-1234-1234-123456789abc"
	mode := []string{"--effort", "high", "--project", "login", "--sandbox"}
	args := append(append([]string{}, mode...), "-i", "help", "--conversation="+id)
	if !localHarness("agy") || batchCommand("agy", args) {
		t.Fatal(args)
	}
	o := nativeLaunch("agy", args)
	if o == nil || !o.Agy || o.ResumeID != id || !o.Resume || !reflect.DeepEqual(o.Args, mode) || launchHarnessName(*o) != "agy" || hopHarness(o) != "agy" {
		t.Fatalf("%+v", o)
	}
	if err := o.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestAgyObservation(t *testing.T) {
	t.Setenv("AGY_CLI_AUTO_COMPACT_OVERRIDE", "")
	data := `{"product":"antigravity","conversation_id":"12345678-1234-1234-1234-123456789abc","agent_state":"idle","cwd":"/tmp","model":{"id":"test-model","effort":"high"},"context_window":{"context_window_size":10000,"used_percentage":12.5},"email":"private","quota":{"private":true}}`
	o, err := agyObservation([]byte(data))
	if err != nil || o.Phase != "idle" || o.Model != "test-model" || o.Effort != "high" || o.Context == nil || *o.Context != 1250 {
		t.Fatal(o, err)
	}
	b, _ := json.Marshal(o)
	if strings.Contains(string(b), "private") {
		t.Fatal("private field copied")
	}
	for _, field := range []string{`"pending_input_count":1`, `"tool_confirmation_pending":true`, `"vim":{"mode":"NORMAL"}`} {
		obs, err := agyObservation([]byte("{" + field + "," + data[1:]))
		if err != nil || obs.Phase != "blocked" {
			t.Fatal(field, obs, err)
		}
	}
	for _, state := range []string{"tool_use", "working", "initializing", "error", "reviewing", "future"} {
		obs, err := agyObservation([]byte(strings.Replace(data, "idle", state, 1)))
		if err != nil || obs.Phase == "idle" {
			t.Fatal(state, obs, err)
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, "observation.json")
	args, obs, err := agyObservationArgs([]string{"--sandbox"}, "bp _observe test agy", path)
	if err != nil || obs != path || len(args) != 3 {
		t.Fatal(args, obs, err)
	}
	stat, err := os.Stat(args[1])
	if err != nil || stat.Mode().Perm() != 0600 {
		t.Fatal(stat, err)
	}
	rawSettings, err := os.ReadFile(args[1])
	if err != nil || !strings.Contains(string(rawSettings), `"altScreenMode":"always"`) ||
		!strings.Contains(string(rawSettings), `"showFeedbackSurvey":false`) ||
		!strings.Contains(string(rawSettings), `"copyOnSelect":false`) {
		t.Fatalf("expected default altScreenMode/showFeedbackSurvey/copyOnSelect, got %q err=%v", string(rawSettings), err)
	}
	// Explicit user settings must be preserved instead of overridden.
	userCfgDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(userCfgDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userCfgDir, "settings.json"), []byte(`{"altScreenMode":"never","showFeedbackSurvey":true,"copyOnSelect":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	argsKeep, obsKeep, err := agyObservationArgs([]string{"--sandbox"}, "bp _observe test agy", path)
	if err != nil || obsKeep != path || len(argsKeep) != 3 {
		t.Fatal(argsKeep, obsKeep, err)
	}
	rawKeep, err := os.ReadFile(argsKeep[1])
	if err != nil || strings.Contains(string(rawKeep), "altScreenMode") ||
		strings.Contains(string(rawKeep), "showFeedbackSurvey") ||
		strings.Contains(string(rawKeep), "copyOnSelect") {
		t.Fatalf("user agy settings were overridden: %q err=%v", string(rawKeep), err)
	}
	got := recordedSessionArgs(append([]string{"lab-test", "agy", path, "/bin/agy"}, args...))
	if !reflect.DeepEqual(got, []string{"--sandbox"}) {
		t.Fatal(got)
	}
	custom := []string{"--settings", "mine.json"}
	args, obs, err = agyObservationArgs(custom, "", path)
	if err != nil || obs != "" || !reflect.DeepEqual(custom, args) {
		t.Fatal(args, obs, err)
	}
}

func TestAgyConversationSwitch(t *testing.T) {
	const a = "12345678-1234-1234-1234-123456789abc"
	const b = "12345678-1234-1234-1234-123456789def"
	for _, explicit := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "observation.json")
		if explicit {
			if _, err := pinAgyConversation(path, strings.ToUpper(a)); err != nil {
				t.Fatal(err)
			}
		}
		for _, tc := range []struct{ id, phase string }{{"", "blocked"}, {a, "idle"}, {b, "blocked"}, {"", "blocked"}, {a, "idle"}} {
			data := []byte(`{"product":"antigravity","cwd":"/tmp","agent_state":"idle","conversation_id":"` + tc.id + `"}`)
			got, err := recordAgyStatus(path, data)
			if err != nil || got != tc.phase {
				t.Fatalf("explicit=%v id=%s phase=%s err=%v", explicit, tc.id, got, err)
			}
			raw, err := os.ReadFile(path)
			if err != nil || strings.Contains(string(raw), b) {
				t.Fatal("foreign conversation persisted", err)
			}
			if tc.id == b && (!strings.Contains(string(raw), a) || !strings.Contains(string(raw), "mismatch")) {
				t.Fatal("original conversation lost")
			}
		}
	}
}

func TestAgyLabels(t *testing.T) {
	for _, tc := range []struct{ model, effort, want string }{
		{"Gemini 4 Neon (High)", "high", "Gemini 4 Neon (High)"},
		{"Gemini 4 Neon", "medium", "Gemini 4 Neon (medium)"},
		{"", "high", ""},
		{"Gemini\n4\x1b#(test)", "", "Gemini 4 (test)"},
	} {
		if got := agyModelLabel(tc.model, tc.effort); got != tc.want {
			t.Fatalf("got %q want %q", got, tc.want)
		}
	}
	for _, tc := range []struct{ model, effort, want string }{
		{"Gemini 4 Neon (High)", "high", "neon high"},
		{"Gemini 4 Neon (High)", "", "neon high"},
		{"Gemini 4 Neon (Medium)", "medium", "neon med"},
		{"Gemini 4 Carbon (Low)", "low", "carbon low"},
		{"Gemini 4 Hydrogen (XHigh)", "xhigh", "hydrogen xhigh"},
		{"Claude Opus 5.5 (High)", "high", "opus high"},
		{"Orchestrator (Neon)", "", "neon"},
		{"test-model", "high", "test-model high"},
		{"Gemini\n4\x1b#Neon (High)", "high", "neon high"},
		{"", "high", ""},
	} {
		if got := agyBarModelLabel(tc.model, tc.effort); got != tc.want {
			t.Fatalf("bar label(%q, %q) = %q, want %q", tc.model, tc.effort, got, tc.want)
		}
	}
}

func TestAgyObservationRealContextTokens(t *testing.T) {
	const id = "97c7eeb2-1163-41ac-97b6-f6ed4dd15636"
	t.Setenv("AGY_CLI_AUTO_COMPACT_OVERRIDE", "")

	// 1. Prefer exact current_usage tokens over used_percentage * context_window_size
	// (which inflates ~2.62x under AGY_CLI_AUTO_COMPACT_OVERRIDE=400000 or server
	// default auto-compact ceilings).
	withUsage := `{"product":"antigravity","conversation_id":"` + id + `","agent_state":"idle","cwd":"/tmp","model":{"id":"Gemini 4 Neon (High)","effort":"high"},"context_window":{"context_window_size":1048576,"used_percentage":84.9,"current_usage":{"input_tokens":6826,"output_tokens":1253,"cache_creation_input_tokens":0,"cache_read_input_tokens":332774}}}`
	o, err := agyObservation([]byte(withUsage))
	if err != nil || o.Context == nil || *o.Context != 339600 || o.Window != 1048576 {
		t.Fatalf("current_usage: got ctx=%v win=%d err=%v, want 339600/1048576", o.Context, o.Window, err)
	}

	// 2. When current_usage is null/absent, read latest PLANNER_RESPONSE from the
	// conversation's own transcript_path (stopping at CHECKPOINT).
	dir := t.TempDir()
	logsDir := filepath.Join(dir, "brain", id, ".system_generated", "logs")
	if err := os.MkdirAll(logsDir, 0700); err != nil {
		t.Fatal(err)
	}
	txPath := filepath.Join(logsDir, "transcript.jsonl")
	lines := strings.Join([]string{
		`{"type":"PLANNER_RESPONSE","input_tokens":50000,"cache_read_tokens":200000}`,
		`{"type":"CHECKPOINT"}`,
		`{"type":"PLANNER_RESPONSE","input_tokens":4200,"cache_read_tokens":335400}`,
		`{"type":"USER_INPUT","content":"hello"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(txPath, []byte(lines), 0600); err != nil {
		t.Fatal(err)
	}
	withTx := `{"product":"antigravity","conversation_id":"` + id + `","agent_state":"idle","cwd":"/tmp","transcript_path":` + mustJSONString(t, txPath) + `,"context_window":{"context_window_size":1048576,"used_percentage":84.9,"current_usage":null}}`
	o, err = agyObservation([]byte(withTx))
	if err != nil || o.Context == nil || *o.Context != 339600 {
		t.Fatalf("transcript fallback: got ctx=%v err=%v, want 339600", o.Context, err)
	}

	// After a CHECKPOINT with no subsequent PLANNER_RESPONSE, do not reuse stale
	// pre-compaction tokens; fall back to percentage scaled by AGY_CLI_AUTO_COMPACT_OVERRIDE.
	if err := os.WriteFile(txPath, []byte(`{"type":"PLANNER_RESPONSE","input_tokens":50000,"cache_read_tokens":200000}`+"\n"+`{"type":"CHECKPOINT"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGY_CLI_AUTO_COMPACT_OVERRIDE", "400K")
	o, err = agyObservation([]byte(withTx))
	if err != nil || o.Context == nil || *o.Context != 339600 {
		t.Fatalf("post-checkpoint override fallback: got ctx=%v err=%v, want 339600", o.Context, err)
	}

	// Foreign transcript path (different conversation UUID) must be ignored.
	otherDir := filepath.Join(dir, "brain", "11111111-1111-1111-1111-111111111111", ".system_generated", "logs")
	if err := os.MkdirAll(otherDir, 0700); err != nil {
		t.Fatal(err)
	}
	otherTx := filepath.Join(otherDir, "transcript.jsonl")
	if err := os.WriteFile(otherTx, []byte(`{"type":"PLANNER_RESPONSE","input_tokens":999,"cache_read_tokens":1}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := agyTranscriptContextTokens(otherTx, id); ok {
		t.Fatal("accepted transcript from another conversation")
	}

	// 3. Auto-compact override parser cases.
	for _, tc := range []struct {
		raw    string
		window int
		want   int
	}{
		{"400000", 1048576, 400000},
		{"400K", 1048576, 400000},
		{"400k", 1048576, 400000},
		{"0.5M", 1048576, 500000},
		{"50%", 1000000, 500000},
		{"2000000", 1048576, 1048576}, // clamped to raw window
		{"invalid", 1048576, 1048576},
		{"", 1048576, 1048576},
	} {
		if got := agyAutoCompactCeiling(tc.raw, tc.window); got != tc.want {
			t.Fatalf("agyAutoCompactCeiling(%q, %d) = %d, want %d", tc.raw, tc.window, got, tc.want)
		}
	}
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
