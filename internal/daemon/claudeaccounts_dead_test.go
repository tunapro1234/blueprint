package daemon

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"blueprint/internal/claudeacct"
	"blueprint/internal/config"
)

// deadFixture is a daemon account job on a temporary Claude home and state
// dir, with a fake usage endpoint and recorded alarms and notifications.
type deadFixture struct {
	t          *testing.T
	root       string
	configHome string
	cfg        config.Config
	server     *httptest.Server
	mu         sync.Mutex
	usage      map[string]float64
	now        time.Time
	logs       bytes.Buffer
	alarms     []string
	notes      []string
	panes      []string
}

func newDeadFixture(t *testing.T) *deadFixture {
	f := &deadFixture{t: t, root: t.TempDir(), usage: map[string]float64{}, now: time.Now()}
	f.configHome = filepath.Join(f.root, "claude")
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		u, ok := f.usage[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if r.URL.Path != "/usage" || !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, `{"five_hour":{"utilization":%g},"seven_day":{"utilization":5}}`, u)
	}))
	t.Cleanup(f.server.Close)
	f.cfg = config.Config{StateDir: filepath.Join(f.root, "state"), ClaudeAccounts: config.DefaultClaudeAccounts()}
	f.cfg.ClaudeAccounts.AutoSwitch = true
	return f
}

func (f *deadFixture) token(n int) string { return fmt.Sprintf("%s-access-%d", daemonTokenMarker, n) }

func (f *deadFixture) setUsage(n int, five float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usage[f.token(n)] = five
}

func (f *deadFixture) login(n int) {
	f.t.Helper()
	if err := os.MkdirAll(f.configHome, 0o700); err != nil {
		f.t.Fatal(err)
	}
	creds := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"%s-refresh-%d","expiresAt":%d}}`, f.token(n), daemonTokenMarker, n, f.now.Add(48*time.Hour).UnixMilli())
	global := fmt.Sprintf(`{"oauthAccount":{"accountUuid":"a%d","emailAddress":"u%d@example.com","organizationUuid":"o%d"}}`, n, n, n)
	if os.WriteFile(filepath.Join(f.configHome, ".credentials.json"), []byte(creds), 0o600) != nil ||
		os.WriteFile(filepath.Join(f.configHome, ".claude.json"), []byte(global), 0o600) != nil {
		f.t.Fatal("write live login")
	}
}

// clear empties the live tokens the way Claude Code does after a rejected
// refresh.
func (f *deadFixture) clear() {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.configHome, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0}}`), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// job builds the daemon job as startClaudeAccountAuto would, a fresh one per
// call (a daemon restart).
func (f *deadFixture) job() *claudeAccountAuto {
	env := claudeacct.Env{
		Getenv:   func(key string) string { return map[string]string{"CLAUDE_CONFIG_DIR": f.configHome}[key] },
		UserHome: func() (string, error) { return filepath.Join(f.root, "home"), nil },
	}
	clock := func() time.Time { return f.now }
	auto := newClaudeAccountAuto(f.cfg, log.New(&f.logs, "", 0))
	auto.manager.Env = env
	auto.manager.Now = clock
	auto.manager.Client = &claudeacct.Client{TokenURL: f.server.URL + "/token", UsageURL: f.server.URL + "/usage", Now: clock}
	auto.manager.LockTimeout = 300 * time.Millisecond
	auto.now = clock
	auto.notify = func(_ context.Context, text string) error { f.notes = append(f.notes, text); return nil }
	auto.alarm = func(job, message string) { f.alarms = append(f.alarms, message) }
	auto.loginPanes = func(context.Context) ([]string, error) { return append([]string(nil), f.panes...), nil }
	return auto
}

func (f *deadFixture) add(auto *claudeAccountAuto, n int) {
	f.t.Helper()
	f.login(n)
	if _, err := auto.manager.Add(context.Background(), 0, ""); err != nil {
		f.t.Fatal(err)
	}
}

func (f *deadFixture) pass(auto *claudeAccountAuto) {
	f.t.Helper()
	if err := auto.pass(context.Background()); err != nil {
		f.t.Fatalf("pass: %v\n%s", err, f.logs.String())
	}
}

func (f *deadFixture) assertNoToken() {
	f.t.Helper()
	all := f.logs.String() + strings.Join(f.alarms, "\n") + strings.Join(f.notes, "\n")
	if strings.Contains(all, daemonTokenMarker) {
		f.t.Fatalf("token value in daemon output: %s", all)
	}
}

func TestClaudeAccountDeadLoginAlertsOncePerDeath(t *testing.T) {
	f := newDeadFixture(t)
	auto := f.job()
	for _, n := range []int{1, 2, 3} {
		f.add(auto, n)
		f.setUsage(n, 10)
	}
	// Slot 1 has long been dead (a known backup): no alarm, no switch.
	f.login(2)
	if _, err := auto.manager.SetDisabled(context.Background(), 1, false); err != nil {
		t.Fatal(err)
	}
	markDead(t, auto, 1)
	for i := 0; i < 3; i++ {
		f.now = f.now.Add(time.Minute)
		f.pass(auto)
	}
	if len(f.alarms) != 0 || len(f.notes) != 0 || strings.Count(f.logs.String(), "slot 1 (u1@example.com) was already dead") != 1 {
		t.Fatalf("known dead slot: alarms=%v notes=%v logs:\n%s", f.alarms, f.notes, f.logs.String())
	}
	// The live login (slot 2) dies: switched away at once, one alarm.
	f.clear()
	f.now = f.now.Add(time.Minute)
	f.pass(auto)
	if len(f.alarms) != 1 || !strings.Contains(f.alarms[0], "slot 2 (u2@example.com) login is dead") ||
		!strings.Contains(f.alarms[0], "switched the default login away from it to slot 3") ||
		!strings.Contains(f.alarms[0], "claude /login") || !strings.Contains(f.alarms[0], "bp account add --slot 2") {
		t.Fatalf("alarms=%v\n%s", f.alarms, f.logs.String())
	}
	if !strings.Contains(f.logs.String(), "switched from slot 2 (login dead: login-cleared) to slot 3") {
		t.Fatalf("switch log:\n%s", f.logs.String())
	}
	for i := 0; i < 5; i++ {
		f.now = f.now.Add(time.Minute)
		f.pass(auto)
	}
	restarted := f.job()
	f.pass(restarted)
	if len(f.alarms) != 1 {
		t.Fatalf("alarmed again: %v", f.alarms)
	}
	f.assertNoToken()
}

func TestClaudeAccountDeadLoginWithNothingToSwitchTo(t *testing.T) {
	f := newDeadFixture(t)
	auto := f.job()
	f.add(auto, 1)
	f.setUsage(1, 10)
	f.pass(auto)
	f.clear()
	for i := 0; i < 12; i++ {
		f.now = f.now.Add(time.Minute)
		f.pass(auto)
	}
	if len(f.alarms) != 1 || !strings.Contains(f.alarms[0], "STILL THE ACTIVE LOGIN") {
		t.Fatalf("alarms=%v", f.alarms)
	}
	// Logged loudly, but not every minute.
	if got := strings.Count(f.logs.String(), "ACTIVE CLAUDE LOGIN IS DEAD"); got != 2 {
		t.Fatalf("dead-active log lines %d:\n%s", got, f.logs.String())
	}
}

func markDead(t *testing.T, auto *claudeAccountAuto, n int) {
	t.Helper()
	accounts, err := auto.manager.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	accounts.Slot(n).Dead, accounts.Slot(n).DeadReason = true, "invalid_grant"
	if err := auto.manager.Store.Save(accounts); err != nil {
		t.Fatal(err)
	}
}

func TestLoginPaneTracker(t *testing.T) {
	var tr loginPaneTracker
	start := time.Now()
	at := func(m int) time.Time { return start.Add(time.Duration(m) * 5 * time.Minute) }
	changed := start.Add(-time.Hour)
	// Panes already showing the reply at the first sweep are history.
	if n, fire := tr.observe([]string{"old1", "old2"}, changed, at(0)); n != 0 || fire {
		t.Fatalf("first sweep counted %d", n)
	}
	if n, fire := tr.observe([]string{"old1", "old2", "a", "b"}, changed, at(1)); n != 2 || fire {
		t.Fatalf("sweep 1: %d %v", n, fire)
	}
	if n, fire := tr.observe([]string{"old1", "old2", "a", "b"}, changed, at(2)); n != 2 || !fire {
		t.Fatalf("sweep 2 did not fire: %d %v", n, fire)
	}
	if _, fire := tr.observe([]string{"a", "b", "c"}, changed, at(3)); fire {
		t.Fatal("fired twice for one episode")
	}
	// A new login after the replies makes them history.
	if n, fire := tr.observe([]string{"a", "b", "c"}, at(4), at(4)); n != 0 || fire {
		t.Fatalf("stale replies counted: %d", n)
	}
	// One pane alone never fires.
	var one loginPaneTracker
	one.observe(nil, changed, at(0))
	for i := 1; i < 6; i++ {
		if _, fire := one.observe([]string{"a"}, changed, at(i)); fire {
			t.Fatal("one pane fired")
		}
	}
	// Two sweeps must be consecutive.
	var gap loginPaneTracker
	gap.observe(nil, changed, at(0))
	gap.observe([]string{"a", "b"}, changed, at(1))
	gap.observe([]string{"a"}, changed, at(2))
	if _, fire := gap.observe([]string{"a", "b"}, changed, at(3)); fire {
		t.Fatal("fired on non-consecutive sweeps")
	}
}

func TestClaudeAccountLoginPanesWithHealthyCredentialsAlarmOnce(t *testing.T) {
	f := newDeadFixture(t)
	auto := f.job()
	f.add(auto, 1)
	f.setUsage(1, 10)
	f.pass(auto) // first pane sweep: baseline
	f.panes = []string{"agent-a", "agent-b"}
	for i := 0; i < 6; i++ {
		f.now = f.now.Add(loginPaneSweep)
		f.pass(auto)
	}
	if len(f.alarms) != 1 || !strings.Contains(f.alarms[0], "answers normally") || !strings.Contains(f.alarms[0], "agent-a") {
		t.Fatalf("alarms=%v\n%s", f.alarms, f.logs.String())
	}
	if len(f.notes) != 0 {
		t.Fatalf("switched or notified: %v", f.notes)
	}
}

func TestClaudeAccountLoginPanesFindDeadCredentials(t *testing.T) {
	f := newDeadFixture(t)
	f.cfg.ClaudeAccounts.PollMinutes = 600 // no routine poll in this test's window
	auto := f.job()
	for _, n := range []int{1, 2} {
		f.add(auto, n)
		f.setUsage(n, 10)
	}
	f.pass(auto) // polls slot 2 (live)
	f.now = f.now.Add(time.Minute)
	f.pass(auto) // polls slot 1
	// The live token stops working while its file still looks fine.
	f.mu.Lock()
	delete(f.usage, f.token(2))
	f.mu.Unlock()
	f.panes = []string{"agent-a", "agent-b"}
	for i := 0; i < 2; i++ {
		f.now = f.now.Add(loginPaneSweep)
		f.pass(auto)
	}
	if len(f.alarms) != 1 || !strings.Contains(f.alarms[0], "slot 2 (u2@example.com) login is dead") {
		t.Fatalf("alarms=%v", f.alarms)
	}
	// The switch notification, then the dead-login alert's.
	if len(f.notes) != 2 || !strings.Contains(f.notes[0], "switched from slot 2 (login dead: usage-401) to slot 1") || f.notes[1] != f.alarms[0] {
		t.Fatalf("notes=%v\n%s", f.notes, f.logs.String())
	}
	f.assertNoToken()
}

// The manager's attribution lines (token refreshes, copy-backs) reach the
// daemon log as account lines.
func TestClaudeAccountManagerLogsThroughTheDaemonLogger(t *testing.T) {
	var logs bytes.Buffer
	auto := newClaudeAccountAuto(config.Config{StateDir: t.TempDir()}, log.New(&logs, "", 0))
	if auto.manager.Log == nil {
		t.Fatal("the account manager has no logger")
	}
	auto.manager.Log("token refresh (%s): slot %d rotated", "usage", 3)
	if got := strings.TrimSpace(logs.String()); got != claudeAccountJob+": token refresh (usage): slot 3 rotated" {
		t.Fatalf("log line %q", got)
	}
}
