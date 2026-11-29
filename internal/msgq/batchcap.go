package msgq

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// A combined paste is only safe while every bp process that dispatches this
// queue understands batch records (see onDisk for what an older one does).
// The daemon announces that it does by writing batchMarkerName into the queue
// root when it starts: its pid and that process's start time. A CLI pass
// starts a combined paste only while that daemon is still the one running.
// The daemon itself stops starting them once its own executable has been
// replaced on disk, because a CLI started from now on runs that new file,
// which may be older.
//
// Neither check can see a second, older bp binary somewhere else on the host
// (another path, another unit such as a separately run P2P node). What they
// can see is its writes: every record and message-log line this bp writes
// carries Fmt = recordFormat, and an older bp writes them without it. A
// dispatch pass that has batching on looks for such writes made after the
// daemon announced itself (noteOlderWriters) and records the latest one in
// olderWriterName; while that is younger than olderWriterQuiet, no process
// starts a combined paste. An older bp is seen only after its first write, so
// a paste started before that is covered by onDisk: what the older bp does to
// it can duplicate a message, never lose one.
const batchMarkerName = ".batch-capable.json"

// recordFormat is Message.Fmt and LogEntry.Fmt for this bp. 2: batch
// records may carry BatchInfo.Highlight, which a bp writing 1 drops when it
// rewrites a record; its writes therefore count as an older bp's.
const recordFormat = 2

// olderWriterName records the last write by an older bp that a pass saw.
const olderWriterName = ".older-writer.json"

// olderWriterQuiet is how long combined pastes stay off after such a write.
const olderWriterQuiet = time.Hour

// olderWriterLogTail is how much of the message log's end a pass reads.
const olderWriterLogTail = 64 << 10

type olderWriter struct {
	At   float64 `json:"at"`
	What string  `json:"what"`
}

// batchMarkerVersion names the batch record format the marker vouches for
// (2: BatchInfo.Highlight). A CLI that knows another version starts no
// combined paste under this daemon, and this CLI none under another.
const batchMarkerVersion = 2

type batchMarker struct {
	Version int    `json:"version"`
	PID     int    `json:"pid"`
	Start   string `json:"start"`
	// At is when the daemon wrote the marker: writes without Fmt after it
	// come from an older bp (noteOlderWriters).
	At float64 `json:"at"`
}

func (q *Queue) batchMarkerPath() string { return filepath.Join(q.Root, batchMarkerName) }

// procStart is a process's start time in clock ticks since boot (field 22 of
// /proc/<pid>/stat): with the pid it names one process, never a later one
// that reused the pid.
func procStart(pid int) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", err
	}
	text := string(data)
	end := strings.LastIndexByte(text, ')')
	if end < 0 {
		return "", fmt.Errorf("unreadable /proc/%d/stat", pid)
	}
	fields := strings.Fields(text[end+1:])
	// fields[0] is field 3 (state); field 22 is fields[19].
	if len(fields) < 20 {
		return "", fmt.Errorf("short /proc/%d/stat", pid)
	}
	return fields[19], nil
}

// WriteBatchMarker records that this process (the daemon) understands batch
// records. It is written whatever delivery.batch says: understanding the
// records is what matters to a CLI that has batching on.
func (q *Queue) WriteBatchMarker() error {
	if q.Root == "" {
		return fmt.Errorf("queue has no root directory")
	}
	pid := os.Getpid()
	start, err := procStart(pid)
	if err != nil {
		return err
	}
	data, err := json.Marshal(batchMarker{Version: batchMarkerVersion, PID: pid, Start: start, At: float64(q.Now().UnixNano()) / 1e9})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(q.Root, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(q.Root, ".batch-capable-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	_, err = tmp.Write(append(data, '\n'))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(name, 0644)
	}
	if err != nil {
		return err
	}
	return os.Rename(name, q.batchMarkerPath())
}

// DaemonBatchCheck reports why the running daemon must not start a combined
// paste, or "": its marker must be in place (a CLI depends on it) and the
// executable it was started from must still be the same file.
func (q *Queue) DaemonBatchCheck(executable string) func() string {
	started, err := os.Stat(executable)
	return func() string {
		if err != nil {
			return "cannot identify the bp executable: " + err.Error()
		}
		now, statErr := os.Stat(executable)
		if statErr != nil || !sameFile(started, now) {
			return "the bp executable " + executable + " changed since the daemon started; restart the daemon"
		}
		if reason := q.batchMarkerCheck(); reason != "" {
			return reason
		}
		return ""
	}
}

// CLIBatchCheck reports why a CLI pass must not start a combined paste, or "".
func (q *Queue) CLIBatchCheck() func() string { return q.batchMarkerCheck }

func (q *Queue) batchMarkerCheck() string {
	marker, reason := q.readBatchMarker()
	if reason != "" {
		return reason
	}
	start, err := procStart(marker.PID)
	if err != nil || start != marker.Start {
		return "the bp daemon that understood combined pastes is no longer running"
	}
	return q.olderWriterCheck()
}

func (q *Queue) readBatchMarker() (batchMarker, string) {
	data, err := os.ReadFile(q.batchMarkerPath())
	if err != nil {
		return batchMarker{}, "no running bp daemon has announced that it understands combined pastes"
	}
	var marker batchMarker
	if json.Unmarshal(data, &marker) != nil || marker.Version != batchMarkerVersion || marker.PID <= 0 {
		return batchMarker{}, "the daemon's combined-paste marker is unreadable or from another version"
	}
	return marker, ""
}

// olderWriterCheck reports a write by an older bp less than olderWriterQuiet
// ago, or "".
func (q *Queue) olderWriterCheck() string {
	data, err := os.ReadFile(filepath.Join(q.Root, olderWriterName))
	if err != nil {
		return ""
	}
	var seen olderWriter
	if json.Unmarshal(data, &seen) != nil {
		return "the record of an older bp writing to this queue is unreadable"
	}
	at := time.Unix(0, int64(seen.At*1e9))
	if q.Now().Sub(at) >= olderWriterQuiet {
		return ""
	}
	return fmt.Sprintf("an older bp wrote %s at %s; combined pastes stay off until %s after its last write (replace every bp binary on this host and restart the daemon)",
		seen.What, at.Format(time.RFC3339), olderWriterQuiet)
}

// noteOlderWriters looks for writes an older bp made to this queue after the
// daemon announced itself: pending records without Fmt modified since, and
// message-log lines without Fmt for messages finished since. The latest one
// goes into olderWriterName. It costs one stat per unstamped pending record
// and one read of the log's last olderWriterLogTail bytes when the log has
// changed since the previous pass.
func (q *Queue) noteOlderWriters(records []record, report func(string)) {
	marker, reason := q.readBatchMarker()
	if reason != "" || marker.At == 0 {
		return
	}
	since := marker.At
	var latest float64
	what := ""
	for _, rec := range records {
		if rec.Fmt == recordFormat {
			continue
		}
		info, err := os.Stat(rec.path)
		if err != nil {
			continue
		}
		if at := float64(info.ModTime().UnixNano()) / 1e9; at > since && at > latest {
			latest, what = at, "pending record "+rec.ID
		}
	}
	if at, id := q.olderLogLine(since); at > latest {
		latest, what = at, "the message-log line of "+id
	}
	if latest == 0 {
		return
	}
	path := filepath.Join(q.Root, olderWriterName)
	if data, err := os.ReadFile(path); err == nil {
		var seen olderWriter
		if json.Unmarshal(data, &seen) == nil && seen.At >= latest {
			return
		}
	}
	data, err := json.Marshal(olderWriter{At: latest, What: what})
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(q.Root, ".older-writer-*")
	if err != nil {
		return
	}
	name := tmp.Name()
	defer os.Remove(name)
	_, err = tmp.Write(append(data, '\n'))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(name, 0644)
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		return
	}
	if report != nil {
		report(fmt.Sprintf("msgq: an older bp wrote %s to this queue; combined pastes stay off for %s after its last write", what, olderWriterQuiet))
	}
}

// olderLogLine returns the latest finish time, after since, of a message-log
// line without Fmt in the log's tail, and its id. The tail is read again only
// when the log's size or modification time changed.
func (q *Queue) olderLogLine(since float64) (float64, string) {
	path := MessageLogPath(q.Root)
	info, err := os.Stat(path)
	if err != nil {
		return 0, ""
	}
	key := fmt.Sprintf("%d/%d", info.Size(), info.ModTime().UnixNano())
	if key == q.olderLogKey {
		return q.olderLogAt, q.olderLogID
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, ""
	}
	defer f.Close()
	offset := info.Size() - olderWriterLogTail
	if offset < 0 {
		offset = 0
	}
	data, err := io.ReadAll(io.NewSectionReader(f, offset, info.Size()-offset))
	if err != nil {
		return 0, ""
	}
	if offset > 0 {
		// The first line may be cut; skip to the next whole one.
		if cut := bytes.IndexByte(data, '\n'); cut >= 0 {
			data = data[cut+1:]
		}
	}
	var latest float64
	id := ""
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var entry struct {
			ID       string  `json:"id"`
			Finished float64 `json:"finished"`
			Fmt      int     `json:"fmt"`
		}
		if json.Unmarshal(line, &entry) != nil || entry.Fmt == recordFormat {
			continue
		}
		if entry.Finished > since && entry.Finished > latest {
			latest, id = entry.Finished, entry.ID
		}
	}
	q.olderLogKey, q.olderLogAt, q.olderLogID = key, latest, id
	return latest, id
}

func sameFile(a, b os.FileInfo) bool {
	if a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime()) {
		return false
	}
	as, aok := a.Sys().(*syscall.Stat_t)
	bs, bok := b.Sys().(*syscall.Stat_t)
	if aok && bok {
		return as.Ino == bs.Ino && as.Dev == bs.Dev
	}
	return os.SameFile(a, b)
}
