package book

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"blueprint/internal/cache"
)

// Record shapes measured on Claude Code 2.1.332 (trimmed to the fields the
// scanners read). An authentication failure is a synthetic assistant message
// with stop_reason "stop_sequence", followed by turn_duration: the turn is
// closed, the login is not.
const (
	recAuthFailed = `{"type":"assistant","isSidechain":false,"isApiErrorMessage":true,"error":"authentication_failed","message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"Login expired · Please run /login"}],"stop_reason":"stop_sequence"},"timestamp":"2026-11-28T20:13:50.102Z"}`
	recUsageLimit = `{"type":"assistant","isSidechain":false,"isApiErrorMessage":true,"error":"rate_limit","message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"You've hit your session limit"}],"stop_reason":"stop_sequence"},"timestamp":"2026-11-28T20:13:50.102Z"}`
	// A record whose "error" is an object must still decode: the field is read
	// raw for exactly this reason.
	recObjectError = `{"type":"assistant","isSidechain":false,"error":{"code":1},"message":{"role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"},"timestamp":"2026-11-28T20:20:00.000Z"}`
)

func writeScanFixture(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestScanTurnRemembersAnUnansweredAuthFailure(t *testing.T) {
	base := time.Now().Add(-10 * time.Minute)
	at := func(d time.Duration) time.Time { return base.Add(d) }
	failed := writeScanFixture(t,
		restamp(recPrompt, at(0)),
		restamp(recAuthFailed, at(time.Second)),
		restamp(recTurnDone, at(time.Second)),
	)
	scan, err := scanTurn(failed)
	if err != nil {
		t.Fatal(err)
	}
	if scan.verdict != turnClosedVerdict {
		t.Fatalf("an auth-failed turn must read closed, got verdict %d", scan.verdict)
	}
	if scan.authFailedAt.Sub(at(time.Second)).Abs() > time.Millisecond {
		t.Fatalf("auth failure at %s, want %s", scan.authFailedAt, at(time.Second))
	}

	answered := writeScanFixture(t,
		restamp(recPrompt, at(0)),
		restamp(recAuthFailed, at(time.Second)),
		restamp(recTurnDone, at(time.Second)),
		restamp(recPrompt, at(time.Minute)),
		restamp(recAnswer, at(2*time.Minute)),
		restamp(recTurnDone, at(2*time.Minute)),
	)
	if scan, err := scanTurn(answered); err != nil || !scan.authFailedAt.IsZero() {
		t.Fatalf("a real answer after the failure must clear it: %+v %v", scan, err)
	}

	other := writeScanFixture(t,
		restamp(recPrompt, at(0)),
		restamp(recUsageLimit, at(time.Second)),
		restamp(recTurnDone, at(time.Second)),
	)
	if scan, err := scanTurn(other); err != nil || !scan.authFailedAt.IsZero() || scan.verdict != turnClosedVerdict {
		t.Fatalf("a usage-limit error is not an auth failure: %+v %v", scan, err)
	}

	object := writeScanFixture(t, restamp(recPrompt, at(0)), restamp(recObjectError, at(time.Second)))
	if scan, err := scanTurn(object); err != nil || scan.verdict != turnClosedVerdict {
		t.Fatalf("an object-valued error field must not make the record undecodable: %+v %v", scan, err)
	}
}

func TestScanTurnReportsWhenTheOpenTurnBegan(t *testing.T) {
	base := time.Now().Add(-time.Hour)
	at := func(d time.Duration) time.Time { return base.Add(d) }
	open := writeScanFixture(t,
		restamp(recPrompt, at(0)),
		restamp(recAnswer, at(time.Second)),
		restamp(recTurnDone, at(time.Second)),
		restamp(recPrompt, at(10*time.Minute)),
		restamp(recToolUse, at(11*time.Minute)),
		restamp(recToolResult, at(40*time.Minute)),
	)
	scan, err := scanTurn(open)
	if err != nil || scan.verdict != turnOpenVerdict {
		t.Fatalf("want an open turn: %+v %v", scan, err)
	}
	if scan.turnStart.Sub(at(10*time.Minute)).Abs() > time.Millisecond || !scan.turnStartExact {
		t.Fatalf("turn start %s exact=%v, want %s exact", scan.turnStart, scan.turnStartExact, at(10*time.Minute))
	}
	closed := writeScanFixture(t, restamp(recPrompt, at(0)), restamp(recAnswer, at(time.Second)), restamp(recTurnDone, at(time.Second)))
	if scan, err := scanTurn(closed); err != nil || !scan.turnStart.IsZero() {
		t.Fatalf("a closed turn has no start: %+v %v", scan, err)
	}

	// A tail window that begins inside the turn only bounds its age.
	padding := `{"type":"file-history-snapshot","snapshot":"` + strings.Repeat("x", 64*1024) + `"}`
	lines := []string{restamp(recPrompt, at(0)), restamp(recToolUse, at(time.Minute))}
	for i := 0; i < turnOpenTailBytes/(64*1024)+2; i++ {
		lines = append(lines, padding)
	}
	lines = append(lines, restamp(recToolResult, at(50*time.Minute)))
	partial := writeScanFixture(t, lines...)
	scan, err = scanTurn(partial)
	if err != nil || scan.verdict != turnOpenVerdict || scan.turnStartExact || scan.turnStart.Sub(at(50*time.Minute)).Abs() > time.Millisecond {
		t.Fatalf("a turn that began before the window must be a lower bound: %+v %v", scan, err)
	}
}

// fakeClaudeProcess lays out the /proc entries claudeConfigHome reads: a shell
// pane process whose child is a claude process with the given environment.
func fakeClaudeProcess(t *testing.T, environ ...string) (root string, panePID int) {
	t.Helper()
	root = t.TempDir()
	write := func(pid int, name, content string) {
		dir := filepath.Join(root, strconv.Itoa(pid))
		if name == "children" {
			dir = filepath.Join(dir, "task", strconv.Itoa(pid))
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(100, "comm", "zsh\n")
	write(100, "children", "200 ")
	write(200, "comm", "claude\n")
	write(200, "environ", strings.Join(environ, "\x00")+"\x00")
	return root, 100
}

func TestLoginHoldFollowsTheCredentialsFile(t *testing.T) {
	failedAt := time.Now().Add(-20 * time.Minute)
	transcript := writeScanFixture(t,
		restamp(recPrompt, failedAt.Add(-time.Second)),
		restamp(recAuthFailed, failedAt),
		restamp(recTurnDone, failedAt),
	)
	home := t.TempDir()
	credentials := filepath.Join(home, ".credentials.json")
	if err := os.WriteFile(credentials, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	setMtime := func(when time.Time) {
		if err := os.Chtimes(credentials, when, when); err != nil {
			t.Fatal(err)
		}
	}
	root, pane := fakeClaudeProcess(t, "HOME=/nonexistent", "CLAUDE_CONFIG_DIR="+home)
	saved := procRoot
	procRoot = root
	t.Cleanup(func() { procRoot = saved })
	idle := func() *cache.Activity {
		return &cache.Activity{State: "idle", Source: "transcript", ThreadID: "t1", TranscriptPath: transcript}
	}
	now := time.Now()

	setMtime(failedAt.Add(-time.Hour))
	a := idle()
	if !applyClaudeLoginHold(a, pane, now) || a.State != "blocked" || a.Reason != reasonLoginExpired {
		t.Fatalf("a login that failed after the last credentials write must hold: %+v", a)
	}
	if got := runtimeBlockReason("agent", Fleet{}, cache.State{Activity: a}, false); got != reasonLoginExpired {
		t.Fatalf("queue reason %q", got)
	}
	if got := runtimeBlockReason("agent", Fleet{}, cache.State{Activity: a}, true); got != "" {
		t.Fatalf("a forced message must pass the login hold, got %q", got)
	}

	setMtime(failedAt.Add(time.Minute))
	if a := idle(); applyClaudeLoginHold(a, pane, now) || a.State != "idle" {
		t.Fatalf("credentials written after the failure (re-login) must release: %+v", a)
	}

	setMtime(failedAt.Add(-time.Hour))
	if a := idle(); applyClaudeLoginHold(a, pane, failedAt.Add(loginHoldCeiling+time.Minute)) {
		t.Fatalf("the hold must end at its ceiling: %+v", a)
	}
	if a := (&cache.Activity{State: "working", TranscriptPath: transcript}); applyClaudeLoginHold(a, pane, now) {
		t.Fatalf("only an idle observation can be held: %+v", a)
	}
	procRoot = t.TempDir()
	if a := idle(); applyClaudeLoginHold(a, pane, now) {
		t.Fatalf("no Claude process means no way to see the login return; must not hold: %+v", a)
	}
}

func TestClaudeConfigHomeFallsBackToHome(t *testing.T) {
	root, pane := fakeClaudeProcess(t, "HOME=/home/someone")
	if home, ok := claudeConfigHome(root, pane); !ok || home != filepath.Join("/home/someone", ".claude") {
		t.Fatalf("home %q ok=%v", home, ok)
	}
	if _, ok := claudeConfigHome(root, 999); ok {
		t.Fatal("a missing process must not resolve")
	}
}

func TestRuntimeBlockReasonSaysSinceWhenTheTurnRuns(t *testing.T) {
	observed := time.Date(2026, 11, 29, 12, 0, 0, 0, time.Local)
	since := time.Date(2026, 11, 29, 10, 34, 0, 0, time.Local)
	a := &cache.Activity{State: "working", ThreadID: "t1", ObservedAt: observed, TurnOpenSince: &since}
	if got := runtimeBlockReason("agent", Fleet{}, cache.State{Activity: a}, false); got != "runtime working (turn in progress since 10:34)" {
		t.Fatalf("reason %q", got)
	}
	a.TurnOpenSinceLowerBound = true
	if got := runtimeBlockReason("agent", Fleet{}, cache.State{Activity: a}, false); got != "runtime working (turn in progress since 10:34 or earlier)" {
		t.Fatalf("reason %q", got)
	}
	earlier := time.Date(2026, 11, 27, 10, 34, 0, 0, time.Local)
	a.TurnOpenSince, a.TurnOpenSinceLowerBound = &earlier, false
	if got := runtimeBlockReason("agent", Fleet{}, cache.State{Activity: a}, false); got != "runtime working (turn in progress since Nov 27 10:34)" {
		t.Fatalf("reason %q", got)
	}
}
