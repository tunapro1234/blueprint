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
	if err != nil || !strings.Contains(string(rawSettings), `"altScreenMode":"always"`) {
		t.Fatalf("expected default altScreenMode=always, got %q err=%v", string(rawSettings), err)
	}
	// Explicit user altScreenMode must be preserved instead of overridden.
	userCfgDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(userCfgDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userCfgDir, "settings.json"), []byte(`{"altScreenMode":"never"}`), 0600); err != nil {
		t.Fatal(err)
	}
	argsKeep, obsKeep, err := agyObservationArgs([]string{"--sandbox"}, "bp _observe test agy", path)
	if err != nil || obsKeep != path || len(argsKeep) != 3 {
		t.Fatal(argsKeep, obsKeep, err)
	}
	rawKeep, err := os.ReadFile(argsKeep[1])
	if err != nil || strings.Contains(string(rawKeep), "altScreenMode") {
		t.Fatalf("user altScreenMode was overridden: %q err=%v", string(rawKeep), err)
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
