package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"blueprint/internal/tokens"
)

func fleetAssistantLine(t *testing.T, path, id string, at time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	row := map[string]any{
		"type": "assistant", "uuid": id, "requestId": "req-" + id, "sessionId": "session",
		"timestamp": at.UTC().Format(time.RFC3339),
		"message": map[string]any{
			"model": "claude-test", "content": []any{},
			"usage": map[string]any{"input_tokens": 10, "output_tokens": 5},
		},
	}
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Write(append(data, '\n')); err != nil {
		t.Fatal(err)
	}
}

// A machine with no bp daemon (a phone running only the P2P node) must still
// answer a fleet token query with its current usage, without collecting on
// every query.
func TestFleetTokensQueryRefreshesTheStoreAtMostOnceAMinute(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	config := tokens.Config{
		StoreDir: filepath.Join(root, "store"), ClaudeRoot: filepath.Join(root, "claude"),
		CodexRoot: filepath.Join(root, "codex"), Now: func() time.Time { return now },
		BudgetBytes: 1 << 30, HardLimitBytes: 2 << 30, Log: &bytes.Buffer{},
	}
	transcript := filepath.Join(config.ClaudeRoot, "-home-phone", "session.jsonl")
	period := tokens.LastDaysRange(now.In(time.FixedZone("Europe/Istanbul", 3*60*60)), 1)
	requests := func() int64 {
		rows, err := tokens.FleetSummary(config.StoreDir, period)
		if err != nil {
			t.Fatal(err)
		}
		var total int64
		for _, row := range rows {
			total += row.Requests
		}
		return total
	}
	fleetCollect.Lock()
	fleetCollect.last = time.Time{}
	fleetCollect.Unlock()

	fleetAssistantLine(t, transcript, "a1", now.Add(-time.Minute))
	refreshFleetTokens(config)
	if got := requests(); got != 1 {
		t.Fatalf("after the first query: %d requests, want 1", got)
	}
	fleetAssistantLine(t, transcript, "a2", now)
	refreshFleetTokens(config)
	if got := requests(); got != 1 {
		t.Fatalf("a second query within a minute collected again: %d requests", got)
	}
	fleetCollect.Lock()
	fleetCollect.last = time.Now().Add(-2 * fleetCollectEvery)
	fleetCollect.Unlock()
	refreshFleetTokens(config)
	if got := requests(); got != 2 {
		t.Fatalf("a query after a minute: %d requests, want 2", got)
	}
}
