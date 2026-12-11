package tokens

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// opencode keeps its sessions in a SQLite database. bp is built without cgo and
// carries no SQLite driver, so it asks the opencode CLI itself: `opencode db
// path` names the database and `opencode db --format json "<SQL>"` returns the
// rows as a JSON array. The query extracts numbers and ids only, never message
// text.

const (
	// opencodeTimeout bounds both opencode invocations of one collect together.
	opencodeTimeout = 30 * time.Second
	// opencodeOverlap re-reads a few minutes before the watermark so a row
	// written slightly out of order is not missed; the dedup key drops the
	// rows already counted.
	opencodeOverlap = 5 * time.Minute
	// opencodeOpenHold is how long a still-running (not completed) assistant
	// message holds the watermark back. An older one is taken as abandoned so
	// it cannot pin the watermark for good.
	opencodeOpenHold = 6 * time.Hour
	// opencodeMaxOutput caps what one opencode invocation may print.
	opencodeMaxOutput = 256 << 20
)

// opencodeQuery selects every assistant message created after a millisecond
// timestamp, with its session's parent (set for a subagent session) and
// working directory. %d is the only substitution and is always an integer.
const opencodeQuery = `SELECT m.id AS id, m.session_id AS session, m.time_created AS created, ` +
	`json_extract(m.data, '$.time.completed') AS completed, ` +
	`json_extract(m.data, '$.modelID') AS model, ` +
	`json_extract(m.data, '$.providerID') AS provider, ` +
	`json_extract(m.data, '$.tokens.input') AS input, ` +
	`json_extract(m.data, '$.tokens.output') AS output, ` +
	`json_extract(m.data, '$.tokens.reasoning') AS reasoning, ` +
	`json_extract(m.data, '$.tokens.cache.write') AS cache_write, ` +
	`json_extract(m.data, '$.tokens.cache.read') AS cache_read, ` +
	`s.parent_id AS parent, s.directory AS directory ` +
	`FROM message m LEFT JOIN session s ON s.id = m.session_id ` +
	`WHERE m.time_created > %d AND json_extract(m.data, '$.role') = 'assistant' ` +
	`ORDER BY m.time_created, m.id`

// jsonInt decodes an integer column that SQLite may hand back as an integer,
// a real or NULL (NULL and anything unparsable read as 0).
type jsonInt int64

func (v *jsonInt) UnmarshalJSON(data []byte) error {
	text := strings.Trim(string(data), `"`)
	if text == "null" || text == "" {
		*v = 0
		return nil
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		*v = jsonInt(n)
		return nil
	}
	if f, err := strconv.ParseFloat(text, 64); err == nil {
		*v = jsonInt(int64(f))
		return nil
	}
	*v = 0
	return nil
}

type opencodeRow struct {
	ID         string  `json:"id"`
	Session    string  `json:"session"`
	Created    jsonInt `json:"created"`
	Completed  jsonInt `json:"completed"`
	Model      string  `json:"model"`
	Provider   string  `json:"provider"`
	Input      jsonInt `json:"input"`
	Output     jsonInt `json:"output"`
	Reasoning  jsonInt `json:"reasoning"`
	CacheWrite jsonInt `json:"cache_write"`
	CacheRead  jsonInt `json:"cache_read"`
	Parent     string  `json:"parent"`
	Directory  string  `json:"directory"`
}

// collectOpencode reads new completed assistant messages from the opencode
// database and returns them as raw records, advancing the watermark stored in
// checkpoints under "opencode:"+dbpath. It never fails the collect: no opencode
// on PATH or no database is skipped silently, and a failing command is skipped
// with a line to log. dbs reports how many databases were read (0 or 1).
func collectOpencode(config Config, checkpoints map[string]checkpoint, names resolver, retentionFloor time.Time) (rows []RawRecord, dbs int) {
	if len(config.OpencodeCommand) == 0 || config.OpencodeCommand[0] == "" {
		return nil, 0
	}
	// `opencode db path` creates an empty database when there is none, so a
	// machine with opencode installed but never used is left alone: without
	// opencode's data folder there is nothing to count.
	dataDir, ok := opencodeDataDir()
	if !ok {
		return nil, 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), opencodeTimeout)
	defer cancel()
	haveOpencode := onPath(config.OpencodeCommand)
	dbPath := filepath.Join(dataDir, "opencode.db")
	if _, err := os.Stat(dbPath); err != nil {
		if !haveOpencode {
			return nil, 0
		}
		out, err := runOpencode(ctx, config.OpencodeCommand, "db", "path")
		if err != nil {
			fmt.Fprintf(config.Log, "tokens collect: opencode skipped: db path: %v\n", err)
			return nil, 0
		}
		dbPath = lastLine(out)
		if !filepath.IsAbs(dbPath) {
			fmt.Fprintf(config.Log, "tokens collect: opencode skipped: db path printed no absolute path\n")
			return nil, 0
		}
		if _, err := os.Stat(dbPath); err != nil {
			return nil, 0
		}
	}
	key := "opencode:" + dbPath
	cp := checkpoints[key]

	floorMS := retentionFloor.UnixMilli()
	lower := cp.Watermark - opencodeOverlap.Milliseconds()
	if cp.Watermark == 0 || lower < floorMS {
		lower = floorMS
	}
	query := fmt.Sprintf(opencodeQuery, lower)
	var out []byte
	var err error
	switch {
	case onPath(config.SqliteCommand):
		// Direct and read-only; also works where `opencode db <query>` does not.
		out, err = runOpencode(ctx, config.SqliteCommand, "-readonly", "-json", dbPath, query)
	case haveOpencode:
		out, err = runOpencode(ctx, config.OpencodeCommand, "db", "--format", "json", query)
	default:
		return nil, 0
	}
	if err != nil {
		fmt.Fprintf(config.Log, "tokens collect: opencode skipped: query: %v\n", err)
		return nil, 0
	}
	var found []opencodeRow
	if err := json.Unmarshal(jsonArray(out), &found); err != nil {
		fmt.Fprintf(config.Log, "tokens collect: opencode skipped: unreadable query output: %v\n", err)
		return nil, 0
	}
	rows, watermark := opencodeRecords(found, cp.Watermark, names, retentionFloor, config.Now())
	cp.Watermark = watermark
	checkpoints[key] = cp
	return rows, 1
}

// opencodeRecords turns query rows into raw records and returns the next
// watermark: the newest creation time counted, held back to just before the
// oldest assistant message that is still running (and not yet abandoned), so a
// long reply is picked up once it completes.
func opencodeRecords(found []opencodeRow, watermark int64, names resolver, retentionFloor, now time.Time) ([]RawRecord, int64) {
	next := watermark
	var hold int64
	openSince := now.Add(-opencodeOpenHold).UnixMilli()
	var rows []RawRecord
	for _, row := range found {
		created := int64(row.Created)
		if row.ID == "" || created <= 0 {
			continue
		}
		if row.Completed <= 0 {
			if created > openSince && (hold == 0 || created < hold) {
				hold = created
			}
			continue
		}
		if created > next {
			next = created
		}
		ts := time.UnixMilli(created).In(istanbul)
		day := time.Date(ts.Year(), ts.Month(), ts.Day(), 0, 0, 0, 0, istanbul)
		if !day.After(retentionFloor) {
			continue
		}
		in, out := int64(row.Input), int64(row.Output)+int64(row.Reasoning)
		cacheWrite, cacheRead := int64(row.CacheWrite), int64(row.CacheRead)
		if in == 0 && out == 0 && cacheWrite == 0 && cacheRead == 0 {
			continue
		}
		agent, owner := names.codexAgent(row.Directory)
		kind := ""
		label := "[opencode"
		if row.Parent != "" {
			// A subagent session's usage rolls up under the agent whose
			// directory it ran in, separable by Kind as for Claude subagents.
			kind = "subagent"
			label += " subagent"
			if owner == "" {
				owner = agent
			}
		}
		if row.Provider != "" {
			label += " " + row.Provider
		}
		rows = append(rows, RawRecord{
			Key:        "opencode:" + row.ID,
			TS:         ts.Format(time.RFC3339Nano),
			Day:        ts.Format("2006-01-02"),
			Hour:       ts.Hour(),
			Src:        "opencode",
			Agent:      agent,
			Owner:      owner,
			Model:      valueOr(row.Model, "?"),
			Requests:   1,
			In:         in,
			Out:        out,
			CacheWrite: cacheWrite,
			CacheRead:  cacheRead,
			PromptID:   "opencode:" + valueOr(row.Session, "?"),
			Prompt:     label + "] " + truncate(row.Session, 40),
			Kind:       kind,
		})
	}
	if hold > 0 && hold-1 < next {
		next = hold - 1
	}
	return rows, next
}

// runOpencode runs the opencode command with args and returns its stdout. The
// command runs in its own process group so the whole group is killed when ctx
// expires.
func runOpencode(ctx context.Context, command []string, args ...string) ([]byte, error) {
	argv := append(append([]string(nil), command[1:]...), args...)
	cmd := exec.CommandContext(ctx, command[0], argv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	stdout := &cappedBuffer{limit: opencodeMaxOutput}
	stderr := &cappedBuffer{limit: 4096}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, stdout, stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("timed out after %s", opencodeTimeout)
		}
		detail := strings.Join(strings.Fields(stripANSI(stderr.String())), " ")
		if detail != "" {
			return nil, fmt.Errorf("%w: %s", err, truncate(detail, 200))
		}
		return nil, err
	}
	if stdout.overflow {
		return nil, errors.New("output too large")
	}
	return stdout.Bytes(), nil
}

type cappedBuffer struct {
	bytes.Buffer
	limit    int
	overflow bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.Len(); room < len(p) {
		b.overflow = true
		if room > 0 {
			b.Buffer.Write(p[:room])
		}
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

func lastLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// jsonArray trims anything printed before the JSON array (a notice on stdout).
func jsonArray(out []byte) []byte {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		// sqlite3 -json prints nothing for no rows.
		return []byte("[]")
	}
	if index := bytes.IndexByte(out, '['); index > 0 {
		out = out[index:]
	}
	return out
}

func stripANSI(text string) string {
	var result strings.Builder
	for index := 0; index < len(text); index++ {
		if text[index] == 0x1b && index+1 < len(text) && text[index+1] == '[' {
			index += 2
			for index < len(text) && (text[index] < '@' || text[index] > '~') {
				index++
			}
			continue
		}
		result.WriteByte(text[index])
	}
	return result.String()
}

// onPath reports whether command names a program that can be run.
func onPath(command []string) bool {
	if len(command) == 0 || command[0] == "" {
		return false
	}
	_, err := exec.LookPath(command[0])
	return err == nil
}

// opencodeDataDir returns opencode's data folder ($XDG_DATA_HOME/opencode,
// else ~/.local/share/opencode) and whether it exists.
func opencodeDataDir() (string, bool) {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false
		}
		base = filepath.Join(home, ".local", "share")
	}
	dir := filepath.Join(base, "opencode")
	info, err := os.Stat(dir)
	return dir, err == nil && info.IsDir()
}
