package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"blueprint/internal/book"
	"blueprint/internal/config"
	"blueprint/internal/hop"
	"blueprint/internal/p2p"
	bptmux "blueprint/internal/tmux"
)

func requireSQLite3(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 is not installed")
	}
	return bin
}

func makeTestAgyConversation(t *testing.T, dataDir, convID string, withWAL bool, summaryTitle string) {
	t.Helper()
	sqliteBin := requireSQLite3(t)

	convPath := filepath.Join(dataDir, "conversations", convID+".db")
	if err := os.MkdirAll(filepath.Dir(convPath), 0o700); err != nil {
		t.Fatal(err)
	}
	initSQL := `
PRAGMA journal_mode=WAL;
CREATE TABLE trajectory_meta (trajectory_id TEXT PRIMARY KEY, cascade_id TEXT);
CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER NOT NULL DEFAULT 0, step_payload BLOB);
INSERT INTO trajectory_meta VALUES ('traj-1', '` + convID + `');
INSERT INTO steps VALUES (1, 2, X'DEADBEEF');
`
	if _, err := runSQLite(context.Background(), sqliteBin, convPath, initSQL); err != nil {
		t.Fatalf("init conv db: %v", err)
	}
	if withWAL {
		// Disable automatic checkpointing so step 2 remains in the -wal file.
		walSQL := `
PRAGMA wal_autocheckpoint=0;
INSERT INTO steps VALUES (2, 3, X'CAFEBABE');
`
		if _, err := runSQLite(context.Background(), sqliteBin, convPath, walSQL); err != nil {
			t.Fatalf("write WAL row: %v", err)
		}
	}

	logsDir := filepath.Join(dataDir, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(logsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logsDir, "transcript.jsonl"), []byte("{\"step\":1}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logsDir, "transcript_full.jsonl"), []byte("{\"step\":1,\"full\":true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "brain", convID, "artifact.md"), []byte("# artifact\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	annPath := filepath.Join(dataDir, "annotations", convID+".pbtxt")
	if err := os.MkdirAll(filepath.Dir(annPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(annPath, []byte("title:\"Test Conversation\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if summaryTitle != "" {
		sumPath := filepath.Join(dataDir, "conversation_summaries.db")
		sumSQL := `
CREATE TABLE IF NOT EXISTS conversation_summaries (
	conversation_id TEXT PRIMARY KEY,
	title TEXT NOT NULL DEFAULT '',
	step_count INTEGER NOT NULL DEFAULT 0,
	raw_summary BLOB,
	extra_source_col TEXT NOT NULL DEFAULT ''
);
INSERT OR REPLACE INTO conversation_summaries (conversation_id, title, step_count, raw_summary, extra_source_col)
VALUES ('` + convID + `', CAST(X'` + hexEncodeString(summaryTitle) + `' AS TEXT), 42, X'010203FF', 'only-in-source');
`
		if _, err := runSQLite(context.Background(), sqliteBin, sumPath, sumSQL); err != nil {
			t.Fatalf("init summary db: %v", err)
		}
	}
}

func hexEncodeString(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		const digits = "0123456789ABCDEF"
		b.WriteByte(digits[s[i]>>4])
		b.WriteByte(digits[s[i]&0x0f])
	}
	return b.String()
}

func TestAgySQLiteWALSnapshotAndSummaryRoundTrip(t *testing.T) {
	sqliteBin := requireSQLite3(t)
	convID := "11111111-2222-4333-8444-555555555555"
	srcData := filepath.Join(t.TempDir(), "src", ".gemini", "antigravity-cli")
	// Injection-shaped title with quotes, SQL comment, newline and sqlite3 dot-command.
	nastyTitle := "hello'); DROP TABLE conversation_summaries; --\n.quit"
	makeTestAgyConversation(t, srcData, convID, true, nastyTitle)

	snap, err := collectAgyConversation(context.Background(), srcData, convID)
	if err != nil {
		t.Fatalf("collectAgyConversation: %v", err)
	}
	defer snap.Cleanup()

	// Stage collected files into a portable directory as hop/history would.
	portable := t.TempDir()
	for _, f := range snap.Files {
		dst := filepath.Join(portable, filepath.FromSlash(f.RelPath))
		if err := copyRegularFileAtomic(f.AbsPath, dst, f.Mode); err != nil {
			t.Fatal(err)
		}
	}

	// Prepare destination with an existing summaries DB (different schema: omits extra_source_col)
	// and a stale WAL sidecar that must be removed on restore.
	dstData := filepath.Join(t.TempDir(), "dst", ".gemini", "antigravity-cli")
	if err := os.MkdirAll(filepath.Join(dstData, "conversations"), 0o700); err != nil {
		t.Fatal(err)
	}
	staleWAL := filepath.Join(dstData, "conversations", convID+".db-wal")
	if err := os.WriteFile(staleWAL, []byte("stale wal bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	dstSumDB := filepath.Join(dstData, "conversation_summaries.db")
	dstSumInit := `
CREATE TABLE conversation_summaries (
	conversation_id TEXT PRIMARY KEY,
	title TEXT NOT NULL DEFAULT '',
	step_count INTEGER NOT NULL DEFAULT 0,
	raw_summary BLOB,
	dest_only_col TEXT NOT NULL DEFAULT 'keep'
);
INSERT INTO conversation_summaries (conversation_id, title, step_count)
VALUES ('aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee', 'existing-other', 7);
`
	if _, err := runSQLite(context.Background(), sqliteBin, dstSumDB, dstSumInit); err != nil {
		t.Fatal(err)
	}

	if err := restoreAgyConversation(context.Background(), portable, dstData, convID); err != nil {
		t.Fatalf("restoreAgyConversation: %v", err)
	}

	// Stale WAL must be gone.
	if _, err := os.Stat(staleWAL); !os.IsNotExist(err) {
		t.Fatalf("stale WAL was not removed: %v", err)
	}

	// Restored DB must pass integrity_check and include the uncheckpointed WAL row (idx=2).
	dstConvDB := filepath.Join(dstData, "conversations", convID+".db")
	out, err := runSQLite(context.Background(), sqliteBin, dstConvDB, "PRAGMA integrity_check; SELECT count(*) FROM steps; SELECT hex(step_payload) FROM steps WHERE idx=2;")
	if err != nil {
		t.Fatalf("verify restored DB: %v", err)
	}
	got := strings.TrimSpace(string(out))
	if got != "ok\n2\nCAFEBABE" {
		t.Fatalf("restored DB check = %q, want ok/2/CAFEBABE", got)
	}

	// Brain files and annotations restored.
	for rel, want := range map[string]string{
		"brain/" + convID + "/.system_generated/logs/transcript.jsonl":      "{\"step\":1}\n",
		"brain/" + convID + "/.system_generated/logs/transcript_full.jsonl": "{\"step\":1,\"full\":true}\n",
		"brain/" + convID + "/artifact.md":                                  "# artifact\n",
		"annotations/" + convID + ".pbtxt":                                  "title:\"Test Conversation\"\n",
	} {
		data, err := os.ReadFile(filepath.Join(dstData, filepath.FromSlash(rel)))
		if err != nil || string(data) != want {
			t.Fatalf("%s = %q, %v; want %q", rel, data, err, want)
		}
	}

	// Summary row upserted safely without disturbing other rows or executing injected SQL.
	sumOut, err := runSQLite(context.Background(), sqliteBin, "-json", dstSumDB,
		"SELECT conversation_id, title, step_count, hex(raw_summary) AS raw_hex FROM conversation_summaries ORDER BY conversation_id;")
	if err != nil {
		t.Fatalf("query destination summaries: %v", err)
	}
	var rows []struct {
		ConversationID string `json:"conversation_id"`
		Title          string `json:"title"`
		StepCount      int    `json:"step_count"`
		RawHex         string `json:"raw_hex"`
	}
	if err := json.Unmarshal(sumOut, &rows); err != nil {
		t.Fatalf("decode destination summaries: %v (%s)", err, sumOut)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 summary rows, got %d: %+v", len(rows), rows)
	}
	if rows[0].ConversationID != convID || rows[0].Title != nastyTitle || rows[0].StepCount != 42 || rows[0].RawHex != "010203FF" {
		t.Fatalf("upserted summary row = %+v", rows[0])
	}
	if rows[1].ConversationID != "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" || rows[1].Title != "existing-other" {
		t.Fatalf("existing summary row was altered: %+v", rows[1])
	}
}

func TestAgySnapshotFailsClosedWithoutSQLiteOnActiveWAL(t *testing.T) {
	convID := "22222222-3333-4444-8555-666666666666"
	dataDir := filepath.Join(t.TempDir(), ".gemini", "antigravity-cli")
	dbPath := filepath.Join(dataDir, "conversations", convID+".db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	dbBytes := append(append([]byte(nil), sqliteHeader...), make([]byte, 100)...)
	if err := os.WriteFile(dbPath, dbBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	walPath := dbPath + "-wal"
	if err := os.WriteFile(walPath, []byte("uncheckpointed wal"), 0o600); err != nil {
		t.Fatal(err)
	}

	orig := agySQLiteExec
	agySQLiteExec = "nonexistent-sqlite3-binary-for-test"
	t.Cleanup(func() { agySQLiteExec = orig })

	if _, err := collectAgyConversation(context.Background(), dataDir, convID); err == nil || !strings.Contains(err.Error(), "sqlite3 is required") {
		t.Fatalf("active WAL without sqlite3 must fail closed, got %v", err)
	}

	// Removing the WAL allows direct copy fallback.
	if err := os.Remove(walPath); err != nil {
		t.Fatal(err)
	}
	snap, err := collectAgyConversation(context.Background(), dataDir, convID)
	if err != nil {
		t.Fatalf("clean DB without WAL should copy cleanly: %v", err)
	}
	snap.Cleanup()
}

func TestAgyRestoreRejectsUnexpectedPathsAndTamperedSummary(t *testing.T) {
	convID := "33333333-4444-4555-8666-777777777777"
	otherID := "99999999-4444-4555-8666-777777777777"
	dstData := filepath.Join(t.TempDir(), ".gemini", "antigravity-cli")

	// Reject settings.json hijack attempt.
	badSettings := t.TempDir()
	if err := os.WriteFile(filepath.Join(badSettings, "settings.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restoreAgyConversation(context.Background(), badSettings, dstData, convID); err == nil || !strings.Contains(err.Error(), "unexpected Antigravity conversation entry") {
		t.Fatalf("settings.json in bundle must fail closed, got %v", err)
	}

	// Reject another conversation's DB.
	badOther := t.TempDir()
	if err := os.MkdirAll(filepath.Join(badOther, "conversations"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badOther, "conversations", otherID+".db"), append(append([]byte(nil), sqliteHeader...), 0, 0), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restoreAgyConversation(context.Background(), badOther, dstData, convID); err == nil || !strings.Contains(err.Error(), "unexpected Antigravity conversation entry") {
		t.Fatalf("other conversation DB must fail closed, got %v", err)
	}

	// Reject tampered summary conversation_id.
	badSummary := t.TempDir()
	if err := os.WriteFile(filepath.Join(badSummary, agySummaryFileName), []byte(`{"conversation_id":"`+otherID+`","columns":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restoreAgyConversation(context.Background(), badSummary, dstData, convID); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("mismatched summary conversation_id must fail closed, got %v", err)
	}
}

func TestAgyHopSingleNoFilesAndNativeAccountRoundTrip(t *testing.T) {
	requireSQLite3(t)
	t.Setenv("TMUX", "")
	t.Setenv("BP_AGY_BASE_HOME", "")

	convID := "44444444-5555-4666-8777-888888888888"
	root := t.TempDir()
	srcHome := filepath.Join(root, "src-home")
	srcState := filepath.Join(root, "src-state")
	srcSlot2 := filepath.Join(srcState, "native-accounts", strconv.Itoa(os.Getuid()), "agy", "2")
	if err := os.MkdirAll(srcSlot2, 0o700); err != nil {
		t.Fatal(err)
	}
	makeTestAgyConversation(t, filepath.Join(srcSlot2, ".gemini", "antigravity-cli"), convID, true, "delta-loss session")

	t.Setenv("HOME", srcHome)
	srcApp := &app{
		ctx:    context.Background(),
		config: config.Config{StateDir: srcState},
		out:    testOutput(t),
		err:    testOutput(t),
	}

	// Simulate an agent like delta-loss whose folder is a non-empty home directory, hopped with --no-files.
	agentFolder := filepath.Join(root, "tuna-home")
	if err := os.MkdirAll(agentFolder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentFolder, "unrelated.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcAgent := book.Agent{
		Name:   "delta-loss",
		Folder: agentFolder,
		Launch: &bptmux.OpenOptions{Agy: true, Resume: true, ResumeID: convID, NativeAccount: 2},
	}

	plan, err := srcApp.resolveHopAgent("delta-loss", srcAgent, false)
	if err != nil {
		t.Fatalf("resolveHopAgent: %v", err)
	}
	defer plan.cleanup()

	if plan.harness != "agy" || plan.spec.SessionID != convID || plan.spec.ThreadID != convID {
		t.Fatalf("unexpected plan spec: %+v", plan.spec)
	}
	if len(plan.transcripts) == 0 {
		t.Fatal("expected agy conversation files so --no-files succeeds")
	}

	var bundleBuf bytes.Buffer
	manifest, err := hop.Write(&bundleBuf, hop.WriteOptions{
		Agent:        plan.spec,
		Folder:       plan.folder,
		IncludeFiles: false,
		Transcripts:  plan.transcripts,
		Source:       hop.Origin{Host: "laptop", Agent: "delta-loss"},
		Clock:        func() time.Time { return time.Unix(0, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("hop.Write: %v", err)
	}
	if manifest.IncludeFiles || len(manifest.Files) < 4 {
		t.Fatalf("unexpected manifest: includeFiles=%v files=%d", manifest.IncludeFiles, len(manifest.Files))
	}

	// Stage on destination machine with slot 2 prepared and a non-empty target --dir.
	dstHome := filepath.Join(root, "dst-home")
	dstState := filepath.Join(root, "dst-state")
	dstSlot2 := filepath.Join(dstState, "native-accounts", strconv.Itoa(os.Getuid()), "agy", "2")
	if err := os.MkdirAll(dstSlot2, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dstHome)

	bookPath := filepath.Join(root, "dst-agentbook.json")
	if err := os.WriteFile(bookPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	hopID := "p00000000000000000000000000000009"
	meta := p2p.HopMeta{
		ID:        hopID,
		PeerAlias: "laptop",
		State:     "pending",
		Header: p2p.HopHeader{
			Agent: "delta-loss", Harness: "agy", Thread: convID, Session: convID,
			FolderBase: "tuna-home", IncludeFiles: false, Format: hop.Format,
		},
	}
	if err := os.MkdirAll(p2p.HopStagingDir(dstState, hopID), 0o755); err != nil {
		t.Fatal(err)
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p2p.HopStagingDir(dstState, hopID), "meta.json"), metaBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2p.HopBundlePath(dstState, meta), bundleBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	tmuxBin := filepath.Join(t.TempDir(), "tmux")
	if err := os.WriteFile(tmuxBin, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var gotOpenArgs []string
	dstApp := &app{
		ctx:    context.Background(),
		config: config.Config{Agentbooks: []string{bookPath}, StateDir: dstState},
		tmux:   &bptmux.Client{Bin: tmuxBin},
		out:    testOutput(t),
		err:    testOutput(t),
		openForHop: func(args []string) error {
			gotOpenArgs = append([]string(nil), args...)
			return nil
		},
	}

	// Non-empty destination dir should work WITHOUT --yes because the bundle carries no work files.
	destDir := filepath.Join(root, "dst-existing-dir")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "existing.txt"), []byte("stay"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := dstApp.hopAccept([]string{hopID, "--dir", destDir, "--account", "2"}); err != nil {
		t.Fatalf("hopAccept: %v", err)
	}

	// Verify files landed in destination slot 2.
	dstDB := filepath.Join(dstSlot2, ".gemini", "antigravity-cli", "conversations", convID+".db")
	if err := verifySQLiteFileHeader(dstDB); err != nil {
		t.Fatalf("restored DB in slot 2 invalid: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dstSlot2, ".gemini", "antigravity-cli", "brain", convID, ".system_generated", "logs", "transcript.jsonl")); err != nil {
		t.Fatalf("restored transcript missing: %v", err)
	}
	wantArgs := []string{"delta-loss", destDir, "--resume", "--thread", convID, "--account", "2", "--agy"}
	if !reflect.DeepEqual(gotOpenArgs, wantArgs) {
		t.Fatalf("openArgs = %v, want %v", gotOpenArgs, wantArgs)
	}
}

func TestAgyHopTreeRoundTrip(t *testing.T) {
	requireSQLite3(t)
	t.Setenv("TMUX", "")
	t.Setenv("BP_AGY_BASE_HOME", "")

	convID := "55555555-6666-4777-8888-999999999999"
	root := t.TempDir()
	home := filepath.Join(root, "home")
	t.Setenv("HOME", home)
	srcData := filepath.Join(root, "src-agy", ".gemini", "antigravity-cli")
	makeTestAgyConversation(t, srcData, convID, false, "tree agy root")

	snap, err := collectAgyConversation(context.Background(), srcData, convID)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Cleanup()
	var transcripts []hop.TranscriptFile
	for _, f := range snap.Files {
		transcripts = append(transcripts, hop.TranscriptFile{AbsPath: f.AbsPath, Name: f.RelPath})
	}

	var buf bytes.Buffer
	if _, err := hop.WriteTree(&buf, hop.TreeWriteOptions{
		Root: "agy-lead",
		Agents: []hop.TreeWriteAgent{{
			Spec:        hop.AgentSpec{Name: "agy-lead", Harness: "agy", SessionID: convID, ThreadID: convID, FolderBase: "agy-lead", Role: "lead"},
			Transcripts: transcripts,
		}},
		Source: hop.Origin{Host: "laptop", Agent: "agy-lead"},
		Clock:  func() time.Time { return time.Unix(0, 0).UTC() },
	}); err != nil {
		t.Fatal(err)
	}

	stateDir := filepath.Join(root, "state")
	bookPath := filepath.Join(root, "agentbook.json")
	if err := os.WriteFile(bookPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	hopID := "p00000000000000000000000000000010"
	meta := p2p.HopMeta{ID: hopID, PeerAlias: "laptop", State: "pending"}
	if err := os.MkdirAll(p2p.HopStagingDir(stateDir, hopID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2p.HopBundlePath(stateDir, meta), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	tmuxBin := filepath.Join(t.TempDir(), "tmux")
	if err := os.WriteFile(tmuxBin, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := &app{
		ctx:    context.Background(),
		config: config.Config{Agentbooks: []string{bookPath}, StateDir: stateDir},
		tmux:   &bptmux.Client{Bin: tmuxBin},
		out:    testOutput(t),
		err:    testOutput(t),
	}
	destBase := filepath.Join(root, "landing")
	if err := a.hopAcceptTree(hopID, meta, destBase, "server-main-agy", "", false, false); err != nil {
		t.Fatalf("hopAcceptTree: %v", err)
	}

	dstDB := filepath.Join(home, ".gemini", "antigravity-cli", "conversations", convID+".db")
	if err := verifySQLiteFileHeader(dstDB); err != nil {
		t.Fatalf("restored tree agy DB invalid: %v", err)
	}
	fleet, err := book.LoadFleet([]string{bookPath})
	if err != nil {
		t.Fatal(err)
	}
	launch := fleet.Agents["agy-lead"].Launch
	if launch == nil || !launch.Agy || !launch.Resume || launch.ResumeID != convID || launch.NativeAccount != 1 {
		t.Fatalf("agy-lead launch = %+v", launch)
	}
}
