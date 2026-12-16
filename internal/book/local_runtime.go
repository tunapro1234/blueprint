package book

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"blueprint/internal/cache"
	"blueprint/internal/codexrpc"
	bptmux "blueprint/internal/tmux"
)

const errWaitingForLocalCodexWriter = "waiting for local Codex writer lock and transcript"

func localRuntime(binding *cache.LocalBinding, pid int, a *cache.Activity) cache.State {
	state := cache.State{LastHumanAge: -1, Runtime: binding.Harness}
	var o cache.LocalObservation
	var err error
	if binding.Harness == "codex" {
		o, err = localCodexObservation(binding, pid)
	} else {
		o, err = cache.ReadLocalObservation(binding, pid)
	}
	if err != nil {
		a.Reason = err.Error()
		return state
	}
	state.Model = o.Model
	a.ThreadID, a.TranscriptPath, a.Binding = o.SessionID, o.TranscriptPath, "local-launch-observer"
	base := filepath.Base(o.TranscriptPath)
	if binding.Harness == "claude" {
		if base != o.SessionID+".jsonl" {
			a.Reason = "Claude observation transcript/session mismatch"
			return state
		}
		state = cache.ReadClaudePath(o.TranscriptPath)
		state.Runtime = "claude"
		phase, stamp, err := readTurnPhase(o.TranscriptPath)
		phase = settleUnsent(phase, stamp, time.Now())
		if err == nil && !stamp.IsZero() && (phase == turnOpenVerdict || phase == turnClosedVerdict) {
			localPhase(a, phase == turnOpenVerdict, stamp, pid)
		} else {
			a.Reason = "waiting for decisive Claude turn event"
		}
		// The status-line input supplies the selected model even before the
		// first response and the actual context window (no model-size table).
		if o.Model != "" && (state.Model == "" || state.UsageAt.IsZero() || !o.ObservedAt.Before(state.UsageAt)) {
			if state.Model != o.Model {
				state.Effort = ""
			}
			state.Model = o.Model
		}
		if o.Window > 0 {
			state.Window = o.Window
		}
		if o.Context != nil && *o.Context >= 0 && (state.UsageAt.IsZero() || o.ObservedAt.After(state.UsageAt)) {
			state.CtxTokens, state.Known = *o.Context, true
			state.UsageAt, state.Age = o.ObservedAt, time.Since(o.ObservedAt)
		}
	} else if binding.Harness == "codex" {
		if !strings.HasSuffix(base, "-"+o.SessionID+".jsonl") || !localCodexMeta(o) {
			a.Reason = "Codex observation transcript/session/cwd mismatch or subagent"
			return state
		}
		state = cache.ReadCodexPath(o.TranscriptPath)
		state.Runtime = "codex"
		if o.Model != "" && state.Model == "" {
			state.Model = o.Model
		}
		if state.TurnKnown && !state.TurnAt.IsZero() && completeTranscriptTail(o.TranscriptPath) {
			localPhase(a, state.Busy, state.TurnAt, pid)
		} else {
			a.Reason = "waiting for decisive Codex turn event"
		}
	} else {
		a.Reason = "unsupported local observation harness"
	}
	return state
}

func localPhase(a *cache.Activity, busy bool, stamp time.Time, pid int) {
	a.LastEventAt = &stamp
	age := a.ObservedAt.Sub(stamp)
	if busy && age > turnOpenCeiling {
		// A crashed harness resumed in the same pane (Codex prints
		// "Conversation interrupted") leaves the pre-crash turn open in the
		// transcript forever. A turn that opened before the pane process was
		// started cannot be running in it; the screen check still vetoes idle.
		if started, ok := processStartedAt(pid); ok && stamp.Before(started) {
			busy = false
		}
	}
	if age < -time.Minute || (busy && age > turnOpenCeiling) {
		a.Reason = "local turn evidence stale"
		return
	}
	a.TurnBusy = &busy
	a.State, a.Source = "idle", "transcript"
	if busy {
		a.State = "working"
	}
}

func localCodexMeta(o cache.LocalObservation) bool {
	id, cwd, ok := localCodexHeader(o.TranscriptPath)
	return ok && id == o.SessionID && filepath.Clean(cwd) == filepath.Clean(o.CWD)
}

func localCodexHeader(path string) (string, string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 2<<20)
	if !scanner.Scan() {
		return "", "", false
	}
	var r struct {
		Type    string `json:"type"`
		Payload struct {
			ID     string          `json:"id"`
			CWD    string          `json:"cwd"`
			Source json.RawMessage `json:"source"`
		} `json:"payload"`
	}
	if json.Unmarshal(scanner.Bytes(), &r) != nil {
		return "", "", false
	}
	var source string
	ok := r.Type == "session_meta" && filepath.IsAbs(r.Payload.CWD) && json.Unmarshal(r.Payload.Source, &source) == nil && source == "cli"
	return r.Payload.ID, r.Payload.CWD, ok
}

func localCodexObservation(binding *cache.LocalBinding, pid int) (cache.LocalObservation, error) {
	var found cache.LocalObservation
	if binding.PID != pid || pid <= 0 {
		return found, fmt.Errorf("local launch PID no longer matches pane")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ids, err := bptmux.CodexWriterIDs(ctx, pid, binding.Home)
	if err != nil {
		return found, err
	}
	for _, id := range ids {
		paths := cache.RolloutPathsByID(binding.Home, id)
		if len(paths) != 1 {
			continue
		}
		actualID, cwd, ok := localCodexHeader(paths[0])
		if !ok || actualID != id {
			continue
		}
		// The held writer lock selects the thread. Its own metadata supplies
		// cwd, including --cd and a resume picker switching directories.
		o := cache.LocalObservation{SessionID: id, TranscriptPath: paths[0], CWD: cwd, ObservedAt: time.Now().UTC()}
		if found.SessionID != "" {
			return cache.LocalObservation{}, fmt.Errorf("multiple root Codex writers under this pane")
		}
		found = o
	}
	if found.SessionID == "" {
		return found, fmt.Errorf(errWaitingForLocalCodexWriter)
	}
	return found, nil
}

// codexDisplayHeader verifies a rollout file's session_meta header for
// display-only attribution: exact thread id, absolute cwd, and a non-subagent
// string source (e.g. "cli" or "vscode" when resumed via a shared app-server).
func codexDisplayHeader(path string) (string, string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 2<<20)
	if !scanner.Scan() {
		return "", "", false
	}
	var r struct {
		Type    string `json:"type"`
		Payload struct {
			ID     string          `json:"id"`
			CWD    string          `json:"cwd"`
			Source json.RawMessage `json:"source"`
		} `json:"payload"`
	}
	if json.Unmarshal(scanner.Bytes(), &r) != nil {
		return "", "", false
	}
	var source string
	ok := r.Type == "session_meta" && filepath.IsAbs(r.Payload.CWD) && json.Unmarshal(r.Payload.Source, &source) == nil && source != ""
	return r.Payload.ID, r.Payload.CWD, ok
}

// codexLocalDisplayFallback populates display-only metrics (context tokens,
// age, model, effort, window) when a local Codex pane resumed via a shared
// app-server whose daemon holds the writer lock outside this pane's process
// tree. It requires a single explicit, non-conflicting per-thread ID and NEVER
// relaxes Activity state, ThreadID, Binding, DeliveryBlocked, or identity.
func codexLocalDisplayFallback(ctx context.Context, pid int, agent Agent, state cache.State) cache.State {
	if agent.Local == nil || agent.Local.Harness != "codex" || agent.Local.PID != pid || pid <= 0 {
		return state
	}
	info := bptmux.CodexProcessInfo(pid)
	if agent.Local.Home != "" {
		info.Home = agent.Local.Home
	}
	if info.Home == "" {
		return state
	}
	id := ""
	for _, candidate := range []string{agent.IdentityThreadID, launchThread(agent, true), info.ThreadID} {
		if candidate == "" {
			continue
		}
		if id != "" && id != candidate {
			return state // conflicting explicit thread bindings: fail closed
		}
		id = candidate
	}
	if id == "" && agent.NativeTitle != nil && filepath.Base(filepath.Clean(agent.NativeTitle.Path)) == "session_index.jsonl" {
		id = agent.NativeTitle.ThreadID
	}
	if !threadUUID.MatchString(id) {
		return state
	}
	var expectedCWDs []string
	if f := FirstPath(agent.Folder); f != "" {
		expectedCWDs = append(expectedCWDs, f)
	}
	if agent.Local.CWD != "" {
		expectedCWDs = append(expectedCWDs, agent.Local.CWD)
	}
	cwdMatches := func(cwd string) bool {
		if len(expectedCWDs) == 0 {
			return false
		}
		for _, want := range expectedCWDs {
			if sameFolder(filepath.Clean(cwd), filepath.Clean(want)) {
				return true
			}
		}
		return false
	}

	var display cache.State
	remote := info.Remote
	if remote == "" && agent.Launch != nil && agent.Launch.Remote != "" {
		remote = agent.Launch.Remote
	}
	if remote == "" {
		remote = "unix://"
	}
	if socket := bptmux.CodexSocket(info.Home, remote); socket != "" {
		if _, err := os.Stat(socket); err == nil {
			probe, cancel := context.WithTimeout(ctx, 2*time.Second)
			rpc, err := codexrpc.DialUnix(probe, socket)
			if err == nil {
				thread, readErr := rpc.ThreadRead(probe, id)
				_ = rpc.Close()
				if readErr == nil && thread.ID == id && cwdMatches(thread.CWD) && thread.Status.Type != "notLoaded" {
					if remoteTranscript(info.Home, id, thread.Path) {
						display = cache.ReadCodexPath(thread.Path)
					}
					if thread.Model != "" {
						display.Model = thread.Model
					}
					if thread.ReasoningEffort != "" {
						display.Effort = thread.ReasoningEffort
					}
				}
			}
			cancel()
		}
	}
	if !display.Known && display.Model == "" {
		paths := cache.RolloutPathsByID(info.Home, id)
		if len(paths) == 1 {
			if actualID, cwd, ok := codexDisplayHeader(paths[0]); ok && actualID == id && cwdMatches(cwd) {
				display = cache.ReadCodexPath(paths[0])
			}
		}
	}
	if !display.Known && display.Model == "" && display.Effort == "" {
		return state
	}
	state.Known = display.Known
	state.CtxTokens = display.CtxTokens
	state.Window = display.Window
	state.Age = display.Age
	state.UsageAt = display.UsageAt
	state.LastHumanAge = display.LastHumanAge
	state.Model = display.Model
	state.Effort = display.Effort
	state.ModelAt = display.ModelAt
	return state
}

// ProcessStartedAt reports when pid started; false where /proc cannot say.
func ProcessStartedAt(pid int) (time.Time, bool) { return processStartedAt(pid) }

// processStartedAt reports when pid started, from /proc/<pid>/stat field 22
// (clock ticks since boot) and the boot time in /proc/stat.
var processStartedAt = func(pid int) (time.Time, bool) {
	if pid <= 0 {
		return time.Time{}, false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return time.Time{}, false
	}
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return time.Time{}, false
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 20 {
		return time.Time{}, false
	}
	ticks, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	stat, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, false
	}
	for _, line := range strings.Split(string(stat), "\n") {
		if rest, ok := strings.CutPrefix(line, "btime "); ok {
			boot, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
			if err != nil {
				return time.Time{}, false
			}
			// USER_HZ is 100 on every Linux ABI bp ships for.
			return time.Unix(boot, 0).Add(time.Duration(ticks) * time.Second / 100), true
		}
	}
	return time.Time{}, false
}
