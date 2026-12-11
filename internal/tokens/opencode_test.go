package tokens

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeOpencode is a stand-in opencode CLI: `db path` prints <dir>/opencode.db,
// a query appends its SQL to <dir>/queries.log and prints <dir>/rows.json, and
// a <dir>/fail file makes every call fail the way opencode does.
type fakeOpencode struct {
	dir    string
	script string
	db     string
}

const fakeOpencodeScript = `#!/bin/sh
dir=$(dirname "$0")
if [ -e "$dir/fail" ]; then
	printf 'Error: Unexpected error\n\nno such table: message\n' >&2
	exit 1
fi
if [ "$1" = db ] && [ "$2" = path ]; then
	printf '%s\n' "$dir/opencode.db"
	exit 0
fi
if [ "$1" = db ] && [ "$2" = --format ] && [ "$3" = json ]; then
	printf '%s\n' "$4" >> "$dir/queries.log"
	cat "$dir/rows.json"
	exit 0
fi
echo "unexpected arguments: $*" >&2
exit 2
`

func newFakeOpencode(t *testing.T) fakeOpencode {
	t.Helper()
	// Never let anything reach a real opencode database.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	// opencode's data folder must exist for the source to be read at all.
	if err := os.MkdirAll(filepath.Join(home, ".local", "share", "opencode"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	fake := fakeOpencode{dir: dir, script: filepath.Join(dir, "opencode"), db: filepath.Join(dir, "opencode.db")}
	if err := os.WriteFile(fake.script, []byte(fakeOpencodeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fake.db, []byte("SQLite format 3\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake.setRows(t)
	return fake
}

func (f fakeOpencode) setRows(t *testing.T, rows ...map[string]any) {
	t.Helper()
	if rows == nil {
		rows = []map[string]any{}
	}
	data, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "rows.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// lowerBounds returns the time_created lower bound of each query run so far.
func (f fakeOpencode) lowerBounds(t *testing.T) []int64 {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "queries.log"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var bounds []int64
	for _, match := range regexp.MustCompile(`m\.time_created > (\d+) `).FindAllStringSubmatch(string(data), -1) {
		value, _ := strconv.ParseInt(match[1], 10, 64)
		bounds = append(bounds, value)
	}
	return bounds
}

// opencodeMessage is one row as the collector's query returns it.
func opencodeMessage(id, session, parent, dir string, created time.Time, completed bool, in, out, reasoning, cw, cr int64) map[string]any {
	row := map[string]any{
		"id": id, "session": session, "created": created.UnixMilli(), "completed": nil,
		"model": "test-model", "provider": "test-provider",
		"input": in, "output": out, "reasoning": reasoning, "cache_write": cw, "cache_read": cr,
		"parent": nil, "directory": dir,
	}
	if completed {
		row["completed"] = created.Add(3 * time.Second).UnixMilli()
	}
	if parent != "" {
		row["parent"] = parent
	}
	return row
}

func opencodeConfig(t *testing.T, now time.Time, fake fakeOpencode) Config {
	t.Helper()
	config := testConfig(t, now)
	config.OpencodeCommand = []string{fake.script}
	book := filepath.Join(t.TempDir(), "agentbook.json")
	if err := os.WriteFile(book, []byte(`{"agents":[{"name":"alpha","folder":"/work/alpha"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	config.Agentbooks = []string{book}
	return config
}

func opencodeRawByKey(t *testing.T, config Config, day string) map[string]RawRecord {
	t.Helper()
	rows, err := readRawDay(config.StoreDir, day)
	if err != nil {
		t.Fatal(err)
	}
	result := map[string]RawRecord{}
	for _, row := range rows {
		if row.Src == "opencode" {
			result[row.Key] = row
		}
	}
	return result
}

func TestOpencodeCollectIsIncrementalAndNeverDoubleCounts(t *testing.T) {
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, istanbul)
	fake := newFakeOpencode(t)
	config := opencodeConfig(t, now, fake)
	day := now.Format("2006-01-02")
	t1 := now.Add(-3 * time.Hour)
	t2 := now.Add(-2 * time.Hour)
	running := now.Add(-time.Hour)
	tooOld := now.AddDate(0, 0, -20)

	fake.setRows(t,
		opencodeMessage("msg_a", "ses_main", "", "/work/alpha", t1, true, 100, 20, 5, 30, 400),
		opencodeMessage("msg_b", "ses_child", "ses_main", "/work/alpha", t2, true, 10, 2, 0, 3, 40),
		opencodeMessage("msg_c", "ses_other", "", "/elsewhere/project", t2, true, 7, 1, 0, 0, 0),
		// Still running: not counted yet, and it holds the watermark back.
		opencodeMessage("msg_d", "ses_main", "", "/work/alpha", running, false, 0, 0, 0, 0, 0),
		// Before the retention floor: never turned into a record.
		opencodeMessage("msg_old", "ses_main", "", "/work/alpha", tooOld, true, 1, 1, 0, 0, 0),
	)
	stats, err := Collect(config)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Added != 3 || stats.Files != 1 {
		t.Fatalf("first collect stats = %+v, want 3 added from 1 source", stats)
	}
	floor := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, istanbul).AddDate(0, 0, -14)
	if bounds := fake.lowerBounds(t); len(bounds) != 1 || bounds[0] != floor.UnixMilli() {
		t.Fatalf("first query lower bound = %v, want the retention floor %d", bounds, floor.UnixMilli())
	}
	raw := opencodeRawByKey(t, config, day)
	main := raw["opencode:msg_a"]
	if main.Agent != "alpha" || main.Kind != "" || main.Model != "test-model" ||
		main.In != 100 || main.Out != 25 || main.CacheWrite != 30 || main.CacheRead != 400 || main.Requests != 1 {
		t.Fatalf("main record = %+v", main)
	}
	if main.TS != t1.Format(time.RFC3339Nano) || main.Hour != t1.Hour() {
		t.Fatalf("main record time = %s hour %d, want %s", main.TS, main.Hour, t1)
	}
	if !strings.Contains(main.Prompt, "test-provider") || main.PromptID != "opencode:ses_main" {
		t.Fatalf("main record prompt = %q / %q", main.PromptID, main.Prompt)
	}
	sub := raw["opencode:msg_b"]
	if sub.Kind != "subagent" || sub.Agent != "alpha" || sub.Owner != "alpha" || sub.Out != 2 {
		t.Fatalf("subagent record = %+v", sub)
	}
	if other := raw["opencode:msg_c"]; other.Agent != "/elsewhere/project" {
		t.Fatalf("unresolved directory record = %+v", other)
	}
	if len(raw) != 3 {
		t.Fatalf("raw opencode records = %d, want 3", len(raw))
	}
	var checkpoints map[string]checkpoint
	if err := readJSON(filepath.Join(config.StoreDir, "checkpoints.json"), &checkpoints); err != nil {
		t.Fatal(err)
	}
	watermark := checkpoints["opencode:"+fake.db].Watermark
	// The newest counted message; never past the one still running.
	if watermark != t2.UnixMilli() {
		t.Fatalf("watermark = %d, want the newest counted message %d", watermark, t2.UnixMilli())
	}

	// The running message completes and a new one arrives. The fake returns
	// every row again; none already counted is counted twice.
	t3 := now.Add(-10 * time.Minute)
	fake.setRows(t,
		opencodeMessage("msg_a", "ses_main", "", "/work/alpha", t1, true, 100, 20, 5, 30, 400),
		opencodeMessage("msg_b", "ses_child", "ses_main", "/work/alpha", t2, true, 10, 2, 0, 3, 40),
		opencodeMessage("msg_c", "ses_other", "", "/elsewhere/project", t2, true, 7, 1, 0, 0, 0),
		opencodeMessage("msg_d", "ses_main", "", "/work/alpha", running, true, 50, 60, 0, 0, 0),
		opencodeMessage("msg_e", "ses_main", "", "/work/alpha", t3, true, 1, 2, 3, 4, 5),
	)
	stats, err = Collect(config)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Added != 2 || stats.Deduped != 3 {
		t.Fatalf("second collect stats = %+v, want 2 added and 3 deduped", stats)
	}
	if bounds := fake.lowerBounds(t); len(bounds) != 2 || bounds[1] != watermark-opencodeOverlap.Milliseconds() {
		t.Fatalf("second query lower bound = %v, want watermark minus overlap %d", bounds, watermark-opencodeOverlap.Milliseconds())
	}
	if raw := opencodeRawByKey(t, config, day); len(raw) != 5 {
		t.Fatalf("raw opencode records after second collect = %d, want 5", len(raw))
	}
	stats, err = Collect(config)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Added != 0 {
		t.Fatalf("third collect added %d records, want 0", stats.Added)
	}

	// The fleet view carries the source, the model and the subagent split.
	rows, err := FleetSummary(config.StoreDir, Range{Start: now, End: now})
	if err != nil {
		t.Fatal(err)
	}
	var alpha FleetRow
	for _, row := range rows {
		if row.Agent == "alpha" {
			alpha = row
		}
	}
	if alpha.Src != "opencode" || alpha.Model != "test-model" || alpha.Requests != 4 ||
		alpha.Out != 25+2+60+5 || alpha.SubRequests != 1 || alpha.SubOut != 2 {
		t.Fatalf("fleet row = %+v", alpha)
	}
}

func TestOpencodeMissingBinaryOrDatabaseIsSkippedSilently(t *testing.T) {
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, istanbul)
	fake := newFakeOpencode(t)
	for name, mutate := range map[string]func(*testing.T, *Config){
		"no binary on PATH": func(t *testing.T, config *Config) {
			t.Setenv("PATH", t.TempDir())
			config.OpencodeCommand = []string{"opencode"}
		},
		"absolute path missing": func(t *testing.T, config *Config) {
			config.OpencodeCommand = []string{filepath.Join(t.TempDir(), "opencode")}
		},
		"no database": func(t *testing.T, config *Config) {
			if err := os.Remove(fake.db); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		},
		"disabled": func(_ *testing.T, config *Config) { config.OpencodeCommand = nil },
	} {
		t.Run(name, func(t *testing.T) {
			config := opencodeConfig(t, now, fake)
			mutate(t, &config)
			fake.setRows(t, opencodeMessage("msg_a", "ses_main", "", "/work/alpha", now.Add(-time.Hour), true, 1, 2, 0, 0, 0))
			stats, err := Collect(config)
			if err != nil {
				t.Fatal(err)
			}
			if stats.Added != 0 || stats.Files != 0 {
				t.Fatalf("stats = %+v, want nothing collected", stats)
			}
			if logged := config.Log.(interface{ String() string }).String(); strings.Contains(logged, "opencode") {
				t.Fatalf("a skipped opencode source logged %q", logged)
			}
		})
	}
}

func TestOpencodeFailingCommandDoesNotFailCollect(t *testing.T) {
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, istanbul)
	fake := newFakeOpencode(t)
	config := opencodeConfig(t, now, fake)
	ts := now.Add(-time.Hour).UTC().Format(time.RFC3339)
	writeLines(t, filepath.Join(config.ClaudeRoot, "-work-alpha", "session.jsonl"),
		claudeUser("u1", "", "prompt-1", ts, "hello", false),
		claudeAssistant("a1", "u1", "req-1", ts, 9),
	)
	fake.setRows(t, opencodeMessage("msg_a", "ses_main", "", "/work/alpha", now.Add(-time.Hour), true, 1, 2, 0, 0, 0))
	if err := os.WriteFile(filepath.Join(fake.dir, "fail"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	stats, err := Collect(config)
	if err != nil {
		t.Fatalf("a failing opencode failed the collect: %v", err)
	}
	if stats.Added != 1 {
		t.Fatalf("stats = %+v, want only the Claude record", stats)
	}
	logged := config.Log.(interface{ String() string }).String()
	if !strings.Contains(logged, "opencode skipped") || !strings.Contains(logged, "no such table") {
		t.Fatalf("log = %q, want a skip line naming the error", logged)
	}
	var checkpoints map[string]checkpoint
	if err := readJSON(filepath.Join(config.StoreDir, "checkpoints.json"), &checkpoints); err != nil {
		t.Fatal(err)
	}
	if _, ok := checkpoints["opencode:"+fake.db]; ok {
		t.Fatal("a failed opencode read wrote a checkpoint")
	}

	// Once opencode works again the message is collected.
	if err := os.Remove(filepath.Join(fake.dir, "fail")); err != nil {
		t.Fatal(err)
	}
	stats, err = Collect(config)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Added != 1 {
		t.Fatalf("collect after recovery stats = %+v, want the opencode record", stats)
	}
}

func TestOpencodeCommandTimesOut(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "opencode")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := runOpencode(ctx, []string{script}, "db", "path"); err == nil {
		t.Fatal("a hung opencode returned no error")
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("a hung opencode was waited on for %s", elapsed)
	}
}

func TestDefaultConfigEnablesOpencode(t *testing.T) {
	config := DefaultConfig(t.TempDir(), nil)
	if len(config.OpencodeCommand) != 1 || config.OpencodeCommand[0] != "opencode" {
		t.Fatalf("OpencodeCommand = %v", config.OpencodeCommand)
	}
}

// A message still running holds the watermark just before it even when newer
// messages have completed, so it is read once it completes.
func TestOpencodeRunningMessageHoldsTheWatermark(t *testing.T) {
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, istanbul)
	floor := time.Date(2026, 7, 12, 0, 0, 0, 0, istanbul)
	running := now.Add(-time.Hour)
	abandoned := now.Add(-opencodeOpenHold - time.Hour)
	decode := func(rows ...map[string]any) []opencodeRow {
		data, err := json.Marshal(rows)
		if err != nil {
			t.Fatal(err)
		}
		var found []opencodeRow
		if err := json.Unmarshal(data, &found); err != nil {
			t.Fatal(err)
		}
		return found
	}
	_, next := opencodeRecords(decode(
		opencodeMessage("run", "s", "", "/x", running, false, 0, 0, 0, 0, 0),
		opencodeMessage("done", "s", "", "/x", now.Add(-time.Minute), true, 1, 1, 0, 0, 0),
	), 0, resolver{}, floor, now)
	if next != running.UnixMilli()-1 {
		t.Fatalf("watermark = %d, want just before the running message %d", next, running.UnixMilli())
	}
	_, next = opencodeRecords(decode(
		opencodeMessage("gone", "s", "", "/x", abandoned, false, 0, 0, 0, 0, 0),
		opencodeMessage("done", "s", "", "/x", now.Add(-time.Minute), true, 1, 1, 0, 0, 0),
	), 0, resolver{}, floor, now)
	if next != now.Add(-time.Minute).UnixMilli() {
		t.Fatalf("an abandoned message held the watermark: %d", next)
	}
}

// A stored opencode record whose folder joined an agentbook later is
// re-attributed like a Codex record, keeping a subagent under its owner.
func TestOpencodeStoredRecordIsReattributed(t *testing.T) {
	names := resolver{byFolder: map[string]string{"/work/alpha": "alpha"}, agents: []string{"alpha"}}
	main := names.normalizeRawAgent(RawRecord{Src: "opencode", Agent: "/work/alpha"})
	if main.Agent != "alpha" || main.Owner != "" {
		t.Fatalf("main record = %+v", main)
	}
	sub := names.normalizeRawAgent(RawRecord{Src: "opencode", Agent: "/work/alpha", Owner: "/work/alpha", Kind: "subagent"})
	if sub.Agent != "alpha" || sub.Owner != "alpha" || sub.rollupAgent() != "alpha" {
		t.Fatalf("subagent record = %+v", sub)
	}
}

// `opencode db path` creates an empty database when there is none, so without
// opencode's data folder bp must not run opencode at all.
func TestOpencodeIsNotRunWithoutItsDataFolder(t *testing.T) {
	fake := newFakeOpencode(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(home, ".local")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fake.dir, "fail"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	config := testConfig(t, time.Now())
	config.Log = &log
	config.OpencodeCommand = []string{fake.script}
	if _, err := Collect(config); err != nil {
		t.Fatal(err)
	}
	if log.Len() != 0 {
		t.Fatalf("opencode was run without its data folder: %q", log.String())
	}
}

// Some opencode builds (seen on a phone) do not run `opencode db <query>`;
// with sqlite3 on PATH bp reads opencode's own database file directly and
// read-only, and needs no working opencode at all.
func TestOpencodeDatabaseIsReadWithSqlite3(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 is not installed")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	dataDir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	created := now.Add(-time.Hour).UnixMilli()
	message := func(tokensIn, tokensOut int, completed bool) string {
		data := map[string]any{"role": "assistant", "modelID": "test-model", "providerID": "test-provider",
			"tokens": map[string]any{"input": tokensIn, "output": tokensOut, "reasoning": 0, "cache": map[string]any{"write": 1, "read": 2}},
			"time":   map[string]any{"created": created}}
		if completed {
			data["time"].(map[string]any)["completed"] = created + 2000
		}
		encoded, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(encoded), "'", "''")
	}
	db := filepath.Join(dataDir, "opencode.db")
	setup := strings.Join([]string{
		"CREATE TABLE session (id text PRIMARY KEY, parent_id text, directory text NOT NULL);",
		"CREATE TABLE message (id text PRIMARY KEY, session_id text NOT NULL, time_created integer NOT NULL, data text NOT NULL);",
		"INSERT INTO session VALUES ('ses_main', NULL, '/work/alpha');",
		fmt.Sprintf("INSERT INTO message VALUES ('msg_a', 'ses_main', %d, '%s');", created, message(100, 20, true)),
		fmt.Sprintf("INSERT INTO message VALUES ('msg_b', 'ses_main', %d, '%s');", created+1, message(5, 5, false)),
		fmt.Sprintf("INSERT INTO message VALUES ('msg_u', 'ses_main', %d, '{\"role\":\"user\"}');", created+2),
	}, "\n")
	if out, err := exec.Command(sqlite, db, setup).CombinedOutput(); err != nil {
		t.Fatalf("build test database: %v: %s", err, out)
	}
	var log bytes.Buffer
	config := testConfig(t, now)
	config.Log = &log
	// An opencode that cannot run anything: the database is read without it.
	config.OpencodeCommand = []string{filepath.Join(t.TempDir(), "no-opencode")}
	config.SqliteCommand = []string{sqlite}
	stats, err := Collect(config)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Added != 1 {
		t.Fatalf("collect stats = %+v, log %q; want the one completed assistant message", stats, log.String())
	}
	again, err := Collect(config)
	if err != nil {
		t.Fatal(err)
	}
	if again.Added != 0 {
		t.Fatalf("second collect added %d, want 0", again.Added)
	}
}
