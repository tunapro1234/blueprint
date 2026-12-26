package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"blueprint/internal/book"
	"blueprint/internal/userhome"
)

const agySummaryFileName = "summary.json"

var (
	agySQLIdentRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	sqliteHeader   = []byte("SQLite format 3\x00")
	agySQLiteExec  = "sqlite3"
	agySQLiteLimit = 30 * time.Second
)

type agySnapshotFile struct {
	RelPath string
	AbsPath string
	Mode    os.FileMode
	ModTime time.Time
}

type agyConversationSnapshot struct {
	ConvID  string
	TempDir string
	Files   []agySnapshotFile
	ModTime time.Time
}

func (s agyConversationSnapshot) Cleanup() {
	if s.TempDir != "" {
		_ = os.RemoveAll(s.TempDir)
	}
}

type agySummaryColumn struct {
	Name  string `json:"name"`
	Type  string `json:"type"` // "null", "integer", "real", "text", "blob"
	Value any    `json:"value,omitempty"`
}

type agySummaryRecord struct {
	ConversationID string             `json:"conversation_id"`
	Columns        []agySummaryColumn `json:"columns"`
}

// agyConversationIDForAgent returns the bound Antigravity conversation UUID
// (lowercase) for an agent record without guessing by cwd or mtime.
func agyConversationIDForAgent(agent book.Agent) string {
	candidates := []string{}
	if agent.Launch != nil && agent.Launch.ResumeID != "" {
		candidates = append(candidates, agent.Launch.ResumeID)
	}
	if id := book.AgyConversation(agent); id != "" {
		candidates = append(candidates, id)
	}
	if agent.IdentityThreadID != "" {
		candidates = append(candidates, agent.IdentityThreadID)
	}
	for _, raw := range candidates {
		id := strings.ToLower(strings.TrimSpace(raw))
		if claudeResumeUUID.MatchString(id) {
			return id
		}
	}
	return ""
}

// agyDataDirForAgent resolves <home>/.gemini/antigravity-cli for an agent's
// recorded local home or native account slot.
func (a *app) agyDataDirForAgent(agent book.Agent) (string, error) {
	if agent.Local != nil && filepath.IsAbs(agent.Local.Home) {
		return filepath.Join(agent.Local.Home, ".gemini", "antigravity-cli"), nil
	}
	slot := 1
	if agent.Launch != nil && agent.Launch.NativeAccount > 0 {
		slot = agent.Launch.NativeAccount
	}
	if a != nil {
		profiles, err := a.nativeProfiles("agy")
		if err != nil {
			return "", err
		}
		if slot > 1 && !filepath.IsAbs(profiles.dir) {
			return "", fmt.Errorf("cannot resolve agy account %d without a bp state directory", slot)
		}
		return filepath.Join(profiles.home(slot), ".gemini", "antigravity-cli"), nil
	}
	if slot > 1 {
		return "", fmt.Errorf("cannot resolve agy account %d without a bp state directory", slot)
	}
	home, err := userhome.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "antigravity-cli"), nil
}

// resolveAgyTargetSlot selects the destination agy native account slot and its
// .gemini/antigravity-cli data directory.
func (a *app) resolveAgyTargetSlot(accountSelector, convID string) (int, string, error) {
	profiles, err := a.nativeProfiles("agy")
	if err != nil {
		return 0, "", err
	}
	pin, err := a.nativeThreadSlot("agy", convID)
	if err != nil {
		return 0, "", err
	}
	slot, err := profiles.resolve(accountSelector, pin, false)
	if err != nil {
		return 0, "", err
	}
	return slot, filepath.Join(profiles.home(slot), ".gemini", "antigravity-cli"), nil
}

// collectAgyConversation builds a consistent, portable snapshot of one
// Antigravity conversation (SQLite DB via VACUUM INTO, brain/<id>/**,
// annotations/<id>.pbtxt, and the conversation_summaries.db row as JSON).
// The caller must invoke snap.Cleanup() once the files have been consumed.
func collectAgyConversation(ctx context.Context, dataDir, convID string) (agyConversationSnapshot, error) {
	convID = strings.ToLower(strings.TrimSpace(convID))
	if !claudeResumeUUID.MatchString(convID) {
		return agyConversationSnapshot{}, fmt.Errorf("invalid Antigravity conversation id: %q", convID)
	}
	if dataDir == "" {
		return agyConversationSnapshot{}, fmt.Errorf("missing Antigravity data directory")
	}

	tmpDir, err := os.MkdirTemp("", "bp-agy-conv-*")
	if err != nil {
		return agyConversationSnapshot{}, err
	}
	snap := agyConversationSnapshot{ConvID: convID, TempDir: tmpDir}
	ok := false
	defer func() {
		if !ok {
			snap.Cleanup()
		}
	}()

	var foundCore bool
	trackMod := func(t time.Time) {
		if t.After(snap.ModTime) {
			snap.ModTime = t
		}
	}

	// 1. Primary conversation SQLite database.
	srcDB := filepath.Join(dataDir, "conversations", convID+".db")
	if info, err := os.Lstat(srcDB); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return agyConversationSnapshot{}, fmt.Errorf("Antigravity conversation DB is not a regular file: %s", srcDB)
		}
		dbMod := info.ModTime()
		if walInfo, walErr := os.Stat(srcDB + "-wal"); walErr == nil && walInfo.ModTime().After(dbMod) {
			dbMod = walInfo.ModTime()
		}
		dstDB := filepath.Join(tmpDir, "conversations", convID+".db")
		if err := os.MkdirAll(filepath.Dir(dstDB), 0o700); err != nil {
			return agyConversationSnapshot{}, err
		}
		if err := snapshotSQLiteDB(ctx, srcDB, dstDB); err != nil {
			return agyConversationSnapshot{}, fmt.Errorf("snapshot %s: %w", filepath.Base(srcDB), err)
		}
		snap.Files = append(snap.Files, agySnapshotFile{
			RelPath: "conversations/" + convID + ".db",
			AbsPath: dstDB,
			Mode:    0o600,
			ModTime: dbMod,
		})
		trackMod(dbMod)
		foundCore = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return agyConversationSnapshot{}, err
	}

	// 2. Brain directory (artifacts, scratch, transcripts).
	brainRoot := filepath.Join(dataDir, "brain", convID)
	if info, err := os.Lstat(brainRoot); err == nil {
		if info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			err := filepath.WalkDir(brainRoot, func(path string, entry fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					if errors.Is(walkErr, os.ErrNotExist) {
						return nil
					}
					return walkErr
				}
				if entry.Type()&os.ModeSymlink != 0 {
					if entry.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if entry.IsDir() {
					return nil
				}
				if !entry.Type().IsRegular() {
					return nil
				}
				rel, err := filepath.Rel(brainRoot, path)
				if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
					return nil
				}
				finfo, err := entry.Info()
				if err != nil {
					if errors.Is(err, os.ErrNotExist) {
						return nil
					}
					return err
				}
				mode := finfo.Mode().Perm()
				if mode == 0 {
					mode = 0o600
				}
				snap.Files = append(snap.Files, agySnapshotFile{
					RelPath: "brain/" + convID + "/" + filepath.ToSlash(rel),
					AbsPath: path,
					Mode:    mode,
					ModTime: finfo.ModTime(),
				})
				trackMod(finfo.ModTime())
				foundCore = true
				return nil
			})
			if err != nil {
				return agyConversationSnapshot{}, err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return agyConversationSnapshot{}, err
	}

	if !foundCore {
		return agyConversationSnapshot{}, fmt.Errorf("%w: no Antigravity conversation files for %s under %s", os.ErrNotExist, convID, dataDir)
	}

	// 3. Optional annotations/<id>.pbtxt.
	srcAnn := filepath.Join(dataDir, "annotations", convID+".pbtxt")
	if info, err := os.Lstat(srcAnn); err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
		mode := info.Mode().Perm()
		if mode == 0 {
			mode = 0o600
		}
		snap.Files = append(snap.Files, agySnapshotFile{
			RelPath: "annotations/" + convID + ".pbtxt",
			AbsPath: srcAnn,
			Mode:    mode,
			ModTime: info.ModTime(),
		})
		trackMod(info.ModTime())
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return agyConversationSnapshot{}, err
	}

	// 4. Optional conversation_summaries.db row exported as structured JSON.
	summaryDB := filepath.Join(dataDir, "conversation_summaries.db")
	if info, err := os.Lstat(summaryDB); err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
		if rec, found, err := exportAgySummaryRow(ctx, summaryDB, convID); err == nil && found {
			data, err := json.Marshal(rec)
			if err != nil {
				return agyConversationSnapshot{}, err
			}
			data = append(data, '\n')
			dstSummary := filepath.Join(tmpDir, agySummaryFileName)
			if err := writeAtomic(dstSummary, data, 0o600); err != nil {
				return agyConversationSnapshot{}, err
			}
			mod := snap.ModTime
			if mod.IsZero() {
				mod = info.ModTime()
			}
			snap.Files = append(snap.Files, agySnapshotFile{
				RelPath: agySummaryFileName,
				AbsPath: dstSummary,
				Mode:    0o600,
				ModTime: mod,
			})
		}
	}

	sort.Slice(snap.Files, func(i, j int) bool { return snap.Files[i].RelPath < snap.Files[j].RelPath })
	ok = true
	return snap, nil
}

// snapshotSQLiteDB produces a consistent standalone single-file SQLite copy at
// dstPath (which must not yet exist). When sqlite3 is available, it runs
// VACUUM INTO so WAL frames are safely included without blocking live writers.
// Without sqlite3, it fails closed if a non-empty -wal file exists.
func snapshotSQLiteDB(ctx context.Context, srcPath, dstPath string) error {
	if sqliteBin, err := exec.LookPath(agySQLiteExec); err == nil {
		if strings.ContainsAny(dstPath, "\x00\r\n") {
			return fmt.Errorf("unsafe snapshot destination path")
		}
		sql := fmt.Sprintf("VACUUM INTO '%s';", strings.ReplaceAll(dstPath, "'", "''"))
		if _, err := runSQLite(ctx, sqliteBin, "-cmd", ".timeout 5000", srcPath, sql); err != nil {
			return err
		}
		return os.Chmod(dstPath, 0o600)
	}
	if walInfo, err := os.Stat(srcPath + "-wal"); err == nil && walInfo.Size() > 0 {
		return fmt.Errorf("sqlite3 is required to snapshot active WAL database %s; install sqlite3 or close the session cleanly", filepath.Base(srcPath))
	}
	return copyRegularFileAtomic(srcPath, dstPath, 0o600)
}

func runSQLite(ctx context.Context, sqliteBin string, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, agySQLiteLimit)
	defer cancel()
	cmd := exec.CommandContext(runCtx, sqliteBin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return nil, fmt.Errorf("sqlite3: %w: %s", err, detail)
		}
		return nil, fmt.Errorf("sqlite3: %w", err)
	}
	return stdout.Bytes(), nil
}

type sqliteTableInfoRow struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

func sqliteTableColumns(ctx context.Context, sqliteBin, dbPath, table string) ([]string, error) {
	if !agySQLIdentRe.MatchString(table) {
		return nil, fmt.Errorf("invalid sqlite table name %q", table)
	}
	out, err := runSQLite(ctx, sqliteBin, "-cmd", ".timeout 5000", "-json", dbPath, fmt.Sprintf(`PRAGMA table_info("%s");`, table))
	if err != nil {
		return nil, err
	}
	out = sqliteJSONArray(out)
	var rows []sqliteTableInfoRow
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, err
	}
	cols := make([]string, 0, len(rows))
	for _, row := range rows {
		if agySQLIdentRe.MatchString(row.Name) {
			cols = append(cols, row.Name)
		}
	}
	return cols, nil
}

func sqliteJSONArray(out []byte) []byte {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return []byte("[]")
	}
	if idx := bytes.IndexByte(out, '['); idx > 0 {
		out = out[idx:]
	}
	return out
}

// exportAgySummaryRow reads the conversation_summaries row for convID as typed
// columns (with BLOBs hex-encoded) so it can be transferred safely without raw SQL.
func exportAgySummaryRow(ctx context.Context, dbPath, convID string) (agySummaryRecord, bool, error) {
	if !claudeResumeUUID.MatchString(convID) {
		return agySummaryRecord{}, false, fmt.Errorf("invalid conversation id: %q", convID)
	}
	sqliteBin, err := exec.LookPath(agySQLiteExec)
	if err != nil {
		return agySummaryRecord{}, false, nil
	}
	cols, err := sqliteTableColumns(ctx, sqliteBin, dbPath, "conversation_summaries")
	if err != nil || len(cols) == 0 {
		return agySummaryRecord{}, false, err
	}
	selects := make([]string, 0, len(cols)*2)
	for _, col := range cols {
		selects = append(selects,
			fmt.Sprintf(`CASE WHEN typeof("%s")='blob' THEN hex("%s") ELSE "%s" END AS "%s"`, col, col, col, col),
			fmt.Sprintf(`typeof("%s") AS "__type__%s"`, col, col),
		)
	}
	query := fmt.Sprintf(
		`SELECT %s FROM "conversation_summaries" WHERE "conversation_id" = '%s' LIMIT 1;`,
		strings.Join(selects, ", "),
		convID,
	)
	out, err := runSQLite(ctx, sqliteBin, "-cmd", ".timeout 5000", "-json", dbPath, query)
	if err != nil {
		return agySummaryRecord{}, false, err
	}
	var rawRows []map[string]any
	dec := json.NewDecoder(bytes.NewReader(sqliteJSONArray(out)))
	dec.UseNumber()
	if err := dec.Decode(&rawRows); err != nil {
		return agySummaryRecord{}, false, err
	}
	if len(rawRows) == 0 {
		return agySummaryRecord{}, false, nil
	}
	row := rawRows[0]
	rec := agySummaryRecord{ConversationID: convID, Columns: make([]agySummaryColumn, 0, len(cols))}
	for _, col := range cols {
		typ, _ := row["__type__"+col].(string)
		val := row[col]
		switch typ {
		case "null", "integer", "real", "text", "blob":
			rec.Columns = append(rec.Columns, agySummaryColumn{Name: col, Type: typ, Value: val})
		}
	}
	return rec, true, nil
}

// upsertAgySummaryRow safely inserts or replaces a single validated convID row
// into an existing destination conversation_summaries.db. Only columns present
// in the destination table are written, values are strictly typed/hex-encoded,
// and conversation_id is pinned to convID.
func upsertAgySummaryRow(ctx context.Context, dbPath, convID string, rec agySummaryRecord) error {
	if !claudeResumeUUID.MatchString(convID) {
		return fmt.Errorf("invalid conversation id: %q", convID)
	}
	if !strings.EqualFold(rec.ConversationID, convID) {
		return fmt.Errorf("summary conversation_id %q does not match %s", rec.ConversationID, convID)
	}
	info, err := os.Lstat(dbPath)
	if errors.Is(err, os.ErrNotExist) {
		// Let agy initialize its own conversation_summaries.db schema on first run.
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil
	}
	sqliteBin, err := exec.LookPath(agySQLiteExec)
	if err != nil {
		return nil
	}
	destCols, err := sqliteTableColumns(ctx, sqliteBin, dbPath, "conversation_summaries")
	if err != nil || len(destCols) == 0 {
		return nil
	}
	allowed := make(map[string]bool, len(destCols))
	for _, col := range destCols {
		allowed[col] = true
	}

	var colNames []string
	var literals []string
	seen := map[string]bool{}
	for _, col := range rec.Columns {
		if !allowed[col.Name] || seen[col.Name] || !agySQLIdentRe.MatchString(col.Name) {
			continue
		}
		seen[col.Name] = true
		if col.Name == "conversation_id" {
			colNames = append(colNames, `"conversation_id"`)
			literals = append(literals, fmt.Sprintf("'%s'", convID))
			continue
		}
		lit, err := sqliteSafeLiteral(col)
		if err != nil {
			return fmt.Errorf("summary column %s: %w", col.Name, err)
		}
		colNames = append(colNames, fmt.Sprintf(`"%s"`, col.Name))
		literals = append(literals, lit)
	}
	if !seen["conversation_id"] {
		if !allowed["conversation_id"] {
			return nil
		}
		colNames = append(colNames, `"conversation_id"`)
		literals = append(literals, fmt.Sprintf("'%s'", convID))
	}
	sql := fmt.Sprintf(
		`INSERT OR REPLACE INTO "conversation_summaries" (%s) VALUES (%s);`,
		strings.Join(colNames, ", "),
		strings.Join(literals, ", "),
	)
	_, err = runSQLite(ctx, sqliteBin, "-cmd", ".timeout 5000", dbPath, sql)
	return err
}

func sqliteSafeLiteral(col agySummaryColumn) (string, error) {
	switch col.Type {
	case "null":
		return "NULL", nil
	case "integer":
		switch v := col.Value.(type) {
		case json.Number:
			n, err := v.Int64()
			if err != nil {
				return "", err
			}
			return strconv.FormatInt(n, 10), nil
		case float64:
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return "", fmt.Errorf("non-finite integer")
			}
			return strconv.FormatInt(int64(v), 10), nil
		case int64:
			return strconv.FormatInt(v, 10), nil
		case int:
			return strconv.Itoa(v), nil
		default:
			return "", fmt.Errorf("expected integer, got %T", col.Value)
		}
	case "real":
		var f float64
		var err error
		switch v := col.Value.(type) {
		case json.Number:
			f, err = v.Float64()
		case float64:
			f = v
		case int64:
			f = float64(v)
		default:
			return "", fmt.Errorf("expected real, got %T", col.Value)
		}
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return "", fmt.Errorf("invalid real number")
		}
		return strconv.FormatFloat(f, 'g', -1, 64), nil
	case "text":
		s, ok := col.Value.(string)
		if !ok {
			return "", fmt.Errorf("expected text, got %T", col.Value)
		}
		if s == "" {
			return "''", nil
		}
		// Hex-encoded CAST is immune to SQLite quote, newline, NUL and dot-command injection.
		return fmt.Sprintf("CAST(X'%s' AS TEXT)", strings.ToUpper(hex.EncodeToString([]byte(s)))), nil
	case "blob":
		if col.Value == nil {
			return "NULL", nil
		}
		s, ok := col.Value.(string)
		if !ok {
			return "", fmt.Errorf("expected hex blob string, got %T", col.Value)
		}
		raw, err := hex.DecodeString(s)
		if err != nil {
			return "", fmt.Errorf("invalid hex blob: %w", err)
		}
		return fmt.Sprintf("X'%s'", strings.ToUpper(hex.EncodeToString(raw))), nil
	default:
		return "", fmt.Errorf("unsupported column type %q", col.Type)
	}
}

// restoreAgyConversation validates and installs a portable Antigravity
// conversation tree (from hop or history) into destDataDir (.gemini/antigravity-cli).
// Only paths scoped to convID are accepted; any unexpected path fails closed.
func restoreAgyConversation(ctx context.Context, srcDir, destDataDir, convID string) error {
	convID = strings.ToLower(strings.TrimSpace(convID))
	if !claudeResumeUUID.MatchString(convID) {
		return fmt.Errorf("invalid Antigravity conversation id: %q", convID)
	}
	info, err := os.Stat(srcDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("Antigravity conversation source is not a directory: %s", srcDir)
	}

	type restoreItem struct {
		rel  string
		src  string
		mode os.FileMode
	}
	dbRel := "conversations/" + convID + ".db"
	annRel := "annotations/" + convID + ".pbtxt"
	brainPrefix := "brain/" + convID + "/"

	var items []restoreItem
	err = filepath.WalkDir(srcDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink in Antigravity conversation bundle: %s", path)
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("refusing non-regular file in Antigravity conversation bundle: %s", path)
		}
		relPath, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(filepath.Clean(relPath))
		if rel == "." || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "../") || rel == ".." {
			return fmt.Errorf("unsafe Antigravity conversation entry: %q", rel)
		}
		allowed := rel == dbRel || rel == annRel || rel == agySummaryFileName ||
			(strings.HasPrefix(rel, brainPrefix) && len(rel) > len(brainPrefix))
		if !allowed {
			return fmt.Errorf("unexpected Antigravity conversation entry %q for %s", rel, convID)
		}
		finfo, err := entry.Info()
		if err != nil {
			return err
		}
		mode := finfo.Mode().Perm()
		if mode == 0 {
			mode = 0o600
		}
		items = append(items, restoreItem{rel: rel, src: path, mode: mode})
		return nil
	})
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}

	// Validate DB header and summary JSON before modifying destination files.
	var summaryRec *agySummaryRecord
	for _, it := range items {
		switch it.rel {
		case dbRel:
			if err := verifySQLiteFileHeader(it.src); err != nil {
				return fmt.Errorf("invalid Antigravity conversation DB %s: %w", it.rel, err)
			}
		case agySummaryFileName:
			data, err := os.ReadFile(it.src)
			if err != nil {
				return err
			}
			var rec agySummaryRecord
			dec := json.NewDecoder(bytes.NewReader(data))
			dec.UseNumber()
			if err := dec.Decode(&rec); err != nil {
				return fmt.Errorf("decode %s: %w", agySummaryFileName, err)
			}
			if !strings.EqualFold(rec.ConversationID, convID) {
				return fmt.Errorf("%s conversation_id %q does not match %s", agySummaryFileName, rec.ConversationID, convID)
			}
			summaryRec = &rec
		}
	}

	if err := os.MkdirAll(destDataDir, 0o700); err != nil {
		return err
	}
	absDest, err := filepath.Abs(destDataDir)
	if err != nil {
		return err
	}

	for _, it := range items {
		if it.rel == agySummaryFileName {
			continue
		}
		target := filepath.Join(absDest, filepath.FromSlash(it.rel))
		if !pathInside(absDest, target) {
			return fmt.Errorf("Antigravity entry %q escapes %s", it.rel, absDest)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if it.rel == dbRel {
			// Clear stale WAL/SHM sidecars so SQLite never replays an old journal
			// onto the newly restored conversation snapshot.
			_ = os.Remove(target + "-wal")
			_ = os.Remove(target + "-shm")
			if err := copyRegularFileAtomic(it.src, target, 0o600); err != nil {
				return err
			}
			_ = os.Remove(target + "-wal")
			_ = os.Remove(target + "-shm")
			continue
		}
		if err := copyRegularFileAtomic(it.src, target, it.mode); err != nil {
			return err
		}
	}

	if summaryRec != nil {
		if err := upsertAgySummaryRow(ctx, filepath.Join(absDest, "conversation_summaries.db"), convID, *summaryRec); err != nil {
			return fmt.Errorf("update conversation_summaries.db: %w", err)
		}
	}
	return nil
}

func verifySQLiteFileHeader(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, len(sqliteHeader))
	n, err := io.ReadFull(f, buf)
	if err != nil {
		return fmt.Errorf("truncated file (%d bytes)", n)
	}
	if !bytes.Equal(buf, sqliteHeader) {
		return fmt.Errorf("not a SQLite database")
	}
	return nil
}

func copyRegularFileAtomic(src, dst string, mode os.FileMode) error {
	if mode == 0 {
		mode = 0o600
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".bp-agy-copy-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, dst)
}
