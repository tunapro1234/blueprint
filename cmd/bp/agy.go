package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"blueprint/internal/cache"
	"blueprint/internal/userhome"
)

// Keep the user's status line intact. An explicit settings layer or a custom
// status line takes precedence over automatic observation.
func agyObservationArgs(args []string, command, path string) ([]string, string, error) {
	for _, arg := range args {
		if arg == "--settings" || strings.HasPrefix(arg, "--settings=") {
			return args, "", nil
		}
	}
	home, _ := userhome.Dir()
	var s map[string]json.RawMessage
	data, err := os.ReadFile(filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"))
	if err == nil {
		if json.Unmarshal(data, &s) != nil || s["statusLine"] != nil {
			return args, "", nil
		}
	} else if !os.IsNotExist(err) {
		return nil, "", err
	}
	layer := map[string]any{
		"statusLine": map[string]any{
			"type":               "command",
			"stack_with_default": true,
			"command":            command,
		},
	}
	// Default managed tmux sessions to alt-screen mode so agy enables SGR
	// mouse-wheel scrolling like Codex/Claude instead of tmux copy-mode,
	// unless the user explicitly configured altScreenMode.
	if s["altScreenMode"] == nil {
		layer["altScreenMode"] = "always"
	}
	// Suppress the inline CLI feedback survey ("How's the CLI experience so
	// far? [1] Good [2] Fine [3] Bad [0] Skip") which replaces the composer
	// and stalls bp delivery until skipped, unless the user opted in.
	if s["showFeedbackSurvey"] == nil {
		layer["showFeedbackSurvey"] = false
	}
	// Disable auto-copy-on-release in alt-screen mode by default so mouse
	// selections stay highlighted for manual copy instead of immediately
	// clearing on release, unless the user explicitly configured copyOnSelect.
	if s["copyOnSelect"] == nil {
		layer["copyOnSelect"] = false
	}
	settings, _ := json.Marshal(layer)
	settingsPath := filepath.Join(filepath.Dir(path), "settings.json")
	if err := os.WriteFile(settingsPath, settings, 0600); err != nil {
		return nil, "", err
	}
	return append([]string{"--settings", settingsPath}, args...), path, nil
}

// Select fields explicitly. The CLI also sends account and quota data, which
// must never be copied to the observation or echoed into the pane.
func agyObservation(data []byte) (cache.LocalObservation, error) {
	var in struct {
		Product string `json:"product"`
		ID      string `json:"conversation_id"`
		CWD     string `json:"cwd"`
		State   string `json:"agent_state"`
		Pending int    `json:"pending_input_count"`
		Confirm bool   `json:"tool_confirmation_pending"`
		Vim     struct {
			Mode string `json:"mode"`
		} `json:"vim"`
		Model struct {
			ID     string `json:"id"`
			Effort string `json:"effort"`
		} `json:"model"`
		TranscriptPath string `json:"transcript_path"`
		Window         struct {
			Size    int      `json:"context_window_size"`
			Used    *float64 `json:"used_percentage"`
			Current *struct {
				Input int `json:"input_tokens"`
				Read  int `json:"cache_read_input_tokens"`
				Write int `json:"cache_creation_input_tokens"`
			} `json:"current_usage"`
		} `json:"context_window"`
	}
	if err := json.Unmarshal(data, &in); err != nil {
		return cache.LocalObservation{}, err
	}
	if in.Product != "antigravity" || !filepath.IsAbs(in.CWD) || (in.ID != "" && !launchThreadID.MatchString(in.ID)) {
		return cache.LocalObservation{}, fmt.Errorf("invalid Antigravity status")
	}
	phase := "blocked"
	switch in.State {
	case "idle":
		phase = "idle"
	case "tool_use", "working":
		phase = "working"
	}
	if in.Pending != 0 || in.Confirm || (in.Vim.Mode != "" && in.Vim.Mode != "INSERT") {
		phase = "blocked"
	}
	o := cache.LocalObservation{SessionID: strings.ToLower(in.ID), CWD: in.CWD, Model: in.Model.ID, Effort: in.Model.Effort, Window: in.Window.Size, Phase: phase, ObservedAt: time.Now().UTC()}
	// agy aligns used_percentage with the active auto-compaction ceiling (the
	// model's server-default ceiling or AGY_CLI_AUTO_COMPACT_OVERRIDE) while
	// keeping context_window_size at raw capacity, so multiplying the two
	// inflates ctx_tokens (~2x-2.6x). Prefer exact current_usage tokens when
	// present (matching Claude's local_observation), then the conversation's
	// own transcript PLANNER_RESPONSE tokens, and only fall back to percentage
	// scaled by the effective auto-compact ceiling.
	if u := in.Window.Current; u != nil && u.Input >= 0 && u.Read >= 0 && u.Write >= 0 {
		total := u.Input + u.Read + u.Write
		if total > 0 || in.Window.Used == nil || *in.Window.Used == 0 {
			o.Context = &total
		}
	}
	if o.Context == nil && o.SessionID != "" && (in.Window.Used == nil || *in.Window.Used > 0) {
		if total, ok := agyTranscriptContextTokens(in.TranscriptPath, o.SessionID); ok {
			o.Context = &total
		}
	}
	if o.Context == nil {
		if u := in.Window.Used; u != nil && *u >= 0 && *u <= 100 && o.Window > 0 {
			ceiling := agyAutoCompactCeiling(os.Getenv("AGY_CLI_AUTO_COMPACT_OVERRIDE"), o.Window)
			n := int(float64(ceiling)*(*u)/100 + 0.5)
			o.Context = &n
		}
	}
	return o, nil
}

// agyAutoCompactCeiling resolves agy's AGY_CLI_AUTO_COMPACT_OVERRIDE syntax
// (e.g. "400000", "400K", "1M", "80%") against the raw context window size.
func agyAutoCompactCeiling(raw string, window int) int {
	s := strings.TrimSpace(raw)
	if s == "" || window <= 0 {
		return window
	}
	if strings.HasSuffix(s, "%") {
		pct, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(s, "%")), 64)
		if err != nil || pct <= 0 || pct > 100 {
			return window
		}
		if n := int(float64(window)*pct/100 + 0.5); n > 0 && n < window {
			return n
		}
		return window
	}
	mult := 1.0
	switch upper := strings.ToUpper(s); {
	case strings.HasSuffix(upper, "K"):
		mult = 1000
		s = strings.TrimSpace(s[:len(s)-1])
	case strings.HasSuffix(upper, "M"):
		mult = 1000000
		s = strings.TrimSpace(s[:len(s)-1])
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 {
		return window
	}
	if n := int(v*mult + 0.5); n > 0 && n < window {
		return n
	}
	return window
}

const agyTranscriptTailBytes = 256 * 1024

// agyTranscriptContextTokens reads the tail of the conversation's own
// transcript.jsonl / transcript_full.jsonl and returns the latest
// PLANNER_RESPONSE token sum (input_tokens + cache_read_tokens +
// cache_creation_tokens), stopping at any newer CHECKPOINT (compaction) record.
func agyTranscriptContextTokens(path, sessionID string) (int, bool) {
	if sessionID == "" || !filepath.IsAbs(path) {
		return 0, false
	}
	if !pathHasSegment(path, sessionID) {
		return 0, false
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() || info.Size() == 0 {
		return 0, false
	}
	start := int64(0)
	if info.Size() > agyTranscriptTailBytes {
		start = info.Size() - agyTranscriptTailBytes
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return 0, false
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, agyTranscriptTailBytes+1))
	if err != nil || len(data) == 0 {
		return 0, false
	}
	lines := strings.Split(string(data), "\n")
	if start > 0 && len(lines) > 0 {
		lines = lines[1:] // drop partial first line after seek
	}
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		var rec struct {
			Type          string `json:"type"`
			InputTokens   int    `json:"input_tokens"`
			CacheRead     int    `json:"cache_read_tokens"`
			CacheCreation int    `json:"cache_creation_tokens"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if rec.Type == "CHECKPOINT" {
			return 0, false
		}
		if rec.Type == "PLANNER_RESPONSE" && rec.InputTokens >= 0 && rec.CacheRead >= 0 && rec.CacheCreation >= 0 {
			if total := rec.InputTokens + rec.CacheRead + rec.CacheCreation; total > 0 {
				return total, true
			}
		}
	}
	return 0, false
}

func pathHasSegment(path, segment string) bool {
	target := strings.ToLower(segment)
	for _, part := range strings.Split(filepath.Clean(path), string(filepath.Separator)) {
		if strings.ToLower(part) == target {
			return true
		}
	}
	return false
}

// Strip only the per-launch settings generated by prepareLocalObservation.
// Replaying this file would write the previous run's observation.
func recordedSessionArgs(args []string) []string {
	native := args[4:]
	if args[1] == "agy" && args[2] != "" && len(native) >= 2 && native[0] == "--settings" && native[1] == filepath.Join(filepath.Dir(args[2]), "settings.json") {
		return native[2:]
	}
	return native
}

// A status callback may follow /new or an in-UI conversation switch. The
// first conversation of this launch stays the owner of its queue. O_EXCL
// keeps concurrent callbacks from replacing a prior pin. Never pick a
// conversation by cwd, title, or modification time.
func pinAgyConversation(path, id string) (string, error) {
	pin := filepath.Join(filepath.Dir(path), "agy-conversation")
	if id != "" {
		if !launchThreadID.MatchString(id) {
			return "", fmt.Errorf("invalid Antigravity conversation ID")
		}
		f, err := os.OpenFile(pin, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			_, writeErr := f.WriteString(strings.ToLower(id))
			closeErr := f.Close()
			if writeErr != nil {
				return "", writeErr
			}
			if closeErr != nil {
				return "", closeErr
			}
			return strings.ToLower(id), nil
		}
		if !os.IsExist(err) {
			return "", err
		}
	}
	b, err := os.ReadFile(pin)
	if id == "" && os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !launchThreadID.Match(b) {
		return "", fmt.Errorf("incomplete Antigravity conversation pin")
	}
	return string(b), nil
}

func recordAgyStatus(path string, data []byte) (string, error) {
	o, err := agyObservation(data)
	if err != nil {
		return "blocked", err
	}
	pinned, err := pinAgyConversation(path, o.SessionID)
	if err != nil {
		return "blocked", err
	}
	if pinned == "" || pinned != o.SessionID {
		// Keep the original ID for revival, without attributing a different
		// conversation's usage or activity to it.
		o = cache.LocalObservation{SessionID: pinned, CWD: o.CWD, ObservedAt: o.ObservedAt, Phase: "blocked"}
		if pinned != "" {
			o.Phase = "mismatch"
		}
	}
	if err := writeObservation(path, o); err != nil {
		return "blocked", err
	}
	if o.Phase == "mismatch" {
		return "blocked", nil
	}
	return o.Phase, nil
}

// Antigravity reports a percentage of the complete window. The displayed
// token count is an estimate, not a prompt or billing token count.
func agyContextLabel(s cache.State) string {
	if !s.Known {
		return "ctx —"
	}
	label := "ctx " + humanTokens(s.CtxTokens)
	if s.Window > 0 {
		label += fmt.Sprintf("/%s %.0f%%", humanTokens(s.Window), 100*float64(s.CtxTokens)/float64(s.Window))
	}
	return label
}

// Keep multi-word model names intact. agy may include the effort in the model
// name already. Both fields come from the native CLI, never tmux format code.
func agyModelLabel(model, effort string) string {
	clean := func(s string) string {
		s = strings.Map(func(r rune) rune {
			if r == '#' || !unicode.IsPrint(r) {
				return ' '
			}
			return r
		}, s)
		return strings.Join(strings.Fields(s), " ")
	}
	model, effort = clean(model), clean(effort)
	if model == "" {
		return ""
	}
	if effort != "" && !strings.HasSuffix(strings.ToLower(model), "("+strings.ToLower(effort)+")") {
		model += " (" + effort + ")"
	}
	if r := []rune(model); len(r) > 48 {
		return string(r[:47]) + "…"
	}
	return model
}

// Match the compact tmux bar model format used for Codex and Claude panes
// (for example "neon high" for "Gemini 4 Neon (High)").
func agyBarModelLabel(model, effort string) string {
	clean := func(s string) string {
		s = strings.Map(func(r rune) rune {
			if r == '#' || !unicode.IsPrint(r) {
				return ' '
			}
			return r
		}, s)
		return strings.Join(strings.Fields(s), " ")
	}
	model, effort = clean(model), clean(effort)
	if model == "" {
		return ""
	}
	lower := strings.ToLower(model)
	for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
		suffix := "(" + level + ")"
		if strings.HasSuffix(lower, suffix) {
			if effort == "" {
				effort = level
			}
			if trimmed := strings.TrimSpace(model[:len(model)-len(suffix)]); trimmed != "" {
				model = trimmed
				lower = strings.ToLower(model)
			}
			break
		}
	}
	tokens := strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	matched := false
	for _, name := range []string{"neon", "carbon", "hydrogen", "argon", "opus", "fable", "sonnet", "haiku", "astra", "sol", "terra", "luna", "flash", "pro"} {
		for _, tok := range tokens {
			if tok == name {
				model = name
				matched = true
				break
			}
		}
		if matched {
			break
		}
	}
	if !matched {
		if r := []rune(model); len(r) > 10 {
			model = string(r[:10])
		}
	}
	switch strings.ToLower(effort) {
	case "medium":
		effort = "med"
	case "low", "high", "xhigh", "max":
		effort = strings.ToLower(effort)
	default:
		effort = ""
	}
	return strings.TrimSpace(model + " " + effort)
}
