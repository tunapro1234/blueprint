package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"blueprint/internal/claudeacct"
	bpconfig "blueprint/internal/config"
)

// accountSecret is part of every fake token; no command output may contain it.
const accountSecret = "SECRETTOKEN"

type accountAPI struct {
	server *httptest.Server
	mu     sync.Mutex
	usage  map[string][2]float64
	status map[string][2]string
	// idle tokens report no running five-hour window.
	idle map[string]bool
}

func newAccountAPI(t *testing.T) *accountAPI {
	api := &accountAPI{usage: map[string][2]float64{}, status: map[string][2]string{}, idle: map[string]bool{}}
	mux := http.NewServeMux()
	rotations := 0
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		defer api.mu.Unlock()
		rotations++
		fmt.Fprintf(w, `{"access_token":"%s-access-r%d","refresh_token":"%s-refresh-r%d","expires_in":28800}`, accountSecret, rotations, accountSecret, rotations)
	})
	mux.HandleFunc("/usage", func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		api.mu.Lock()
		defer api.mu.Unlock()
		if forced, ok := api.status[token]; ok {
			w.Header().Set("Retry-After", forced[1])
			var code int
			fmt.Sscan(forced[0], &code)
			w.WriteHeader(code)
			return
		}
		u, ok := api.usage[token]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if api.idle[token] {
			fmt.Fprintf(w, `{"five_hour":{"utilization":0,"resets_at":null},"seven_day":{"utilization":%g,"resets_at":"2099-01-02T00:00:00Z"}}`, u[1])
			return
		}
		fmt.Fprintf(w, `{"five_hour":{"utilization":%g,"resets_at":"2099-01-01T00:00:00Z"},"seven_day":{"utilization":%g,"resets_at":"2099-01-02T00:00:00Z"}}`, u[0], u[1])
	})
	api.server = httptest.NewServer(mux)
	t.Cleanup(api.server.Close)
	return api
}

func (api *accountAPI) set(n int, five, seven float64) {
	api.mu.Lock()
	defer api.mu.Unlock()
	api.usage[accountToken("access", n)] = [2]float64{five, seven}
}

func accountToken(kind string, n int) string { return fmt.Sprintf("%s-%s-%d", accountSecret, kind, n) }

type accountEnv struct {
	t          *testing.T
	configDir  string
	state      string
	api        *accountAPI
	transcript strings.Builder
	// pinged lists the slots keepalive prompted, in order.
	pinged []int
	// now, when set, pins every manager's clock so a test that reasons about the
	// five-hour phase grid is not wall-clock dependent.
	now time.Time
}

// newAccountEnv points HOME and CLAUDE_CONFIG_DIR at a temporary directory and
// routes the OAuth endpoints to an httptest server.
func newAccountEnv(t *testing.T) *accountEnv {
	root := t.TempDir()
	e := &accountEnv{t: t, configDir: filepath.Join(root, "claude"), state: filepath.Join(root, "state"), api: newAccountAPI(t)}
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("CLAUDE_CONFIG_DIR", e.configDir)
	paths, err := claudeacct.OSEnv().Paths()
	if err != nil || !strings.HasPrefix(paths.ConfigHome, root) || !strings.HasPrefix(paths.GlobalConfig, root) {
		t.Fatalf("Claude paths escaped the temp dir: %+v %v", paths, err)
	}
	previous := newAccountManager
	newAccountManager = func(config bpconfig.Config) *claudeacct.Manager {
		m := previous(config)
		m.Client = &claudeacct.Client{TokenURL: e.api.server.URL + "/token", UsageURL: e.api.server.URL + "/usage"}
		m.LockTimeout = 300 * time.Millisecond
		m.LockTouch = 50 * time.Millisecond
		if !e.now.IsZero() {
			fixed := e.now
			m.Now = func() time.Time { return fixed }
			m.Client.Now = func() time.Time { return fixed }
		}
		// Never run the real claude binary: a prompt starts the fake window.
		m.Pinger = func(ctx context.Context, req claudeacct.PingRequest) error {
			e.api.mu.Lock()
			defer e.api.mu.Unlock()
			for n := 1; n <= 9; n++ {
				if req.Token == accountToken("access", n) {
					e.pinged = append(e.pinged, n)
				}
			}
			delete(e.api.idle, req.Token)
			return nil
		}
		return m
	}
	t.Cleanup(func() { newAccountManager = previous })
	return e
}

func (e *accountEnv) login(n int) {
	e.t.Helper()
	if err := os.MkdirAll(e.configDir, 0o700); err != nil {
		e.t.Fatal(err)
	}
	creds := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":%q,"expiresAt":%d,"scopes":["user:inference"],"subscriptionType":"max"}}`,
		accountToken("access", n), accountToken("refresh", n), time.Now().Add(6*time.Hour).UnixMilli())
	if err := os.WriteFile(filepath.Join(e.configDir, ".credentials.json"), []byte(creds), 0o600); err != nil {
		e.t.Fatal(err)
	}
	global := fmt.Sprintf(`{"numStartups":1,"oauthAccount":{"accountUuid":"acct-%d","emailAddress":"user%d@example.com","organizationUuid":"org-%d","organizationName":"Org %d"}}`, n, n, n, n)
	if err := os.WriteFile(filepath.Join(e.configDir, ".claude.json"), []byte(global), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *accountEnv) app(cooldown int) *app {
	cfg := bpconfig.DefaultClaudeAccounts()
	cfg.CooldownMinutes = cooldown
	return &app{ctx: context.Background(), config: bpconfig.Config{StateDir: e.state, ClaudeAccounts: cfg, ModulesSet: true, Modules: map[string]bool{"accounts": true}}}
}

// run executes one bp account command and returns stdout, stderr and the
// exit code main would use.
func (e *accountEnv) run(a *app, args ...string) (string, int) {
	e.t.Helper()
	a.out, a.err = testOutput(e.t), testOutput(e.t)
	err := a.run(append([]string{"account"}, args...))
	code := 0
	message := ""
	var exitErr *commandExitError
	switch {
	case errors.As(err, &exitErr):
		code, message = exitErr.code, exitErr.message
	case err != nil:
		code, message = 1, err.Error()
	}
	out := readTestOutput(e.t, a.out) + readTestOutput(e.t, a.err) + message
	fmt.Fprintf(&e.transcript, "$ bp account %s\n%s\n", strings.Join(args, " "), out)
	return out, code
}

func (e *accountEnv) liveAccessIs(n int) bool {
	data, err := os.ReadFile(filepath.Join(e.configDir, ".credentials.json"))
	return err == nil && strings.Contains(string(data), accountToken("access", n)+`"`)
}

func TestAccountCLIEndToEnd(t *testing.T) {
	e := newAccountEnv(t)
	a := e.app(5)
	expect := func(out string, code, wantCode int, want ...string) {
		t.Helper()
		if code != wantCode {
			t.Fatalf("exit %d, want %d: %s", code, wantCode, out)
		}
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Fatalf("output lacks %q:\n%s", w, out)
			}
		}
	}

	out, code := e.run(a, "list")
	expect(out, code, 0, "no stored Claude accounts")
	e.login(1)
	out, code = e.run(a, "add", "--alias", "work")
	expect(out, code, 0, "stored the live Claude login as slot 1 (user1@example.com)")
	e.login(2)
	out, code = e.run(a, "add")
	expect(out, code, 0, "slot 2 (user2@example.com)")
	out, code = e.run(a, "add", "--slot", "1")
	expect(out, code, 1, "already stored in slot 2")

	e.api.set(1, 30, 40)
	e.api.set(2, 70, 20)
	out, code = e.run(a, "list")
	expect(out, code, 0, "slot 1 [work]", "* slot 2", "5h 30%", "5h 70%")
	out, code = e.run(a, "list", "--json")
	var overview claudeacct.Overview
	if err := json.Unmarshal([]byte(out), &overview); code != 0 || err != nil || len(overview.Slots) != 2 || overview.LiveSlot != 2 {
		t.Fatalf("list --json code=%d err=%v: %s", code, err, out)
	}
	out, code = e.run(a, "status")
	expect(out, code, 0, "active: slot 2", "stored: 2 accounts, 2 usable", "auto switch: off (threshold 90%")

	out, code = e.run(a, "switch", "work", "--dry-run")
	expect(out, code, 0, "would switch from slot 2 to slot 1")
	if !e.liveAccessIs(2) {
		t.Fatal("dry run changed the live login")
	}
	out, code = e.run(a, "switch", "work")
	expect(out, code, 0, "switched to slot 1 (user1@example.com); running Claude agents pick it up on their next request")
	if !e.liveAccessIs(1) {
		t.Fatal("switch did not install slot 1")
	}
	out, code = e.run(a, "switch", "1")
	expect(out, code, 1, "already the active Claude login")
	out, code = e.run(a, "switch", "--strategy", "fastest")
	expect(out, code, 1, "unknown strategy")

	out, code = e.run(a, "alias", "2", "home")
	expect(out, code, 0, `slot 2 (user2@example.com) is now "home"`)
	out, code = e.run(a, "disable", "2")
	expect(out, code, 0, "disabled")
	out, code = e.run(a, "switch", "home")
	expect(out, code, 1, "is disabled")
	out, code = e.run(a, "enable", "2")
	expect(out, code, 0, "slot 2 (user2@example.com) enabled")
	out, code = e.run(a, "alias", "2", "--unset")
	expect(out, code, 0, "has no alias")

	// The manual switch started the cooldown.
	e.api.set(1, 95, 10)
	e.api.set(2, 20, 30)
	_, _ = e.run(a, "list", "--refresh")
	out, code = e.run(a, "auto", "--once")
	expect(out, code, accountAutoNothing, "cooling down")
	// --threshold 99 gives the active account (95%) room; under the default
	// soonest-reset strategy it already resets soonest, so there is nothing to do.
	out, code = e.run(a, "auto", "--once", "--threshold", "99")
	expect(out, code, accountAutoNothing, "resets soonest among usable accounts")

	a = e.app(0)
	out, code = e.run(a, "auto", "--once", "--dry-run")
	expect(out, code, accountAutoSwitched, "would switch from slot 1 (95%) to slot 2 (30%)")
	if !e.liveAccessIs(1) {
		t.Fatal("auto dry run changed the live login")
	}
	out, code = e.run(a, "auto", "--once", "--json")
	var result claudeacct.AutoResult
	if err := json.Unmarshal([]byte(out), &result); code != 0 || err != nil || result.Switched == nil || result.Switched.To.Number != 2 {
		t.Fatalf("auto --once --json code=%d err=%v: %s", code, err, out)
	}
	if !e.liveAccessIs(2) {
		t.Fatal("auto switch did not install slot 2")
	}

	e.api.set(1, 96, 10)
	e.api.set(2, 97, 10)
	_, _ = e.run(a, "list", "--refresh")
	out, code = e.run(a, "auto", "--once")
	expect(out, code, accountAutoNoTarget, "no viable account")
	// A rate-limited usage fetch is reported per account and never fails list.
	e.api.mu.Lock()
	e.api.status[accountToken("access", 1)] = [2]string{"429", "240"}
	e.api.mu.Unlock()
	out, code = e.run(a, "list", "--refresh")
	expect(out, code, 0, "usage: error (http-429, retry 4m)")
	e.api.mu.Lock()
	delete(e.api.status, accountToken("access", 1))
	e.api.mu.Unlock()

	out, code = e.run(a, "auto", "--once", "--threshold", "abc")
	expect(out, code, 1, "invalid --threshold")

	out, code = e.run(a, "remove", "2")
	expect(out, code, 1, "is the active Claude login")
	out, code = e.run(a, "remove", "1")
	expect(out, code, 0, "removed slot 1 (user1@example.com)")
	out, code = e.run(a, "frobnicate")
	expect(out, code, 1, "unknown account command")

	if strings.Contains(e.transcript.String(), accountSecret) {
		t.Fatalf("a token value reached command output:\n%s", e.transcript.String())
	}
}

func TestAccountCLIKeepAliveAndLimits(t *testing.T) {
	e := newAccountEnv(t)
	a := e.app(0)
	for n := 1; n <= 2; n++ {
		e.login(n)
		if out, code := e.run(a, "add"); code != 0 {
			t.Fatalf("add %d: %s", n, out)
		}
	}
	e.api.set(1, 50, 10)
	e.api.set(2, 10, 10)
	e.api.idle[accountToken("access", 1)] = true
	_, _ = e.run(a, "list", "--refresh")

	// Slot 2 is live at 10%; its own 5% limit makes auto look for room.
	out, code := e.run(a, "auto", "--once", "--dry-run")
	if code != accountAutoNothing {
		t.Fatalf("without limits: code=%d %s", code, out)
	}
	a.config.ClaudeAccounts.Limits = map[string]int{"user2@example.com": 5}
	out, code = e.run(a, "status")
	if code != 0 || !strings.Contains(out, "account limits: user2@example.com 5%") || !strings.Contains(out, "keepalive: off") {
		t.Fatalf("status: %s", out)
	}
	out, code = e.run(a, "auto", "--once", "--dry-run")
	if code != accountAutoSwitched || !strings.Contains(out, "its 5% limit") {
		t.Fatalf("with a limit: code=%d %s", code, out)
	}
	out, code = e.run(a, "switch", "--dry-run")
	if code != 0 || !strings.Contains(out, "to slot 1") {
		t.Fatalf("switch with a limit: code=%d %s", code, out)
	}

	// Pin the clock before reasoning about the phase grid. The active slot resets
	// at a fixed 2099 instant while the idle slot's window is null (ready = now),
	// so the offset between them — and thus whether the idle slot reads "due now"
	// or "next start HH:MM" — was pure wall-clock noise. Choosing now on the same
	// five-hour grid as that reset puts the idle slot at grid position 0 (due now)
	// deterministically; staying within one period of the real clock keeps the
	// six-hour login tokens fresh so no refresh path is taken.
	reset := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	realNow := time.Now()
	phase := reset.Sub(realNow) % claudeacct.KeepAlivePeriod
	if phase < 0 {
		phase += claudeacct.KeepAlivePeriod
	}
	e.now = realNow.Add(phase)

	// The plan alone pings nothing; --once pings the idle slot 1.
	out, code = e.run(a, "keepalive")
	if code != 0 || !strings.Contains(out, "staggered every 2h30m") || !strings.Contains(out, "due now (--once pings it)") || len(e.pinged) != 0 {
		t.Fatalf("keepalive plan: code=%d pinged=%v %s", code, e.pinged, out)
	}
	out, code = e.run(a, "keepalive", "--once")
	if code != 0 || !strings.Contains(out, "started its window") || len(e.pinged) != 1 || e.pinged[0] != 1 {
		t.Fatalf("keepalive --once: code=%d pinged=%v %s", code, e.pinged, out)
	}
	out, code = e.run(a, "keepalive", "--once", "--json")
	var result claudeacct.KeepAliveResult
	if err := json.Unmarshal([]byte(out), &result); code != 0 || err != nil || len(result.Slots) != 2 || len(e.pinged) != 1 {
		t.Fatalf("keepalive --json code=%d err=%v pinged=%v: %s", code, err, e.pinged, out)
	}
	out, code = e.run(a, "keepalive", "--model", "")
	if code != 1 || !strings.Contains(out, "invalid --model") {
		t.Fatalf("empty model: code=%d %s", code, out)
	}
	if strings.Contains(e.transcript.String(), accountSecret) {
		t.Fatalf("a token value reached command output:\n%s", e.transcript.String())
	}
}

func TestAccountCLIRefusesMacOS(t *testing.T) {
	e := newAccountEnv(t)
	previous := accountGOOS
	accountGOOS = "darwin"
	t.Cleanup(func() { accountGOOS = previous })
	out, code := e.run(e.app(5), "list")
	if code != 1 || !strings.Contains(out, "macOS") {
		t.Fatalf("code=%d out=%s", code, out)
	}
}

func TestAccountCLIKeepAliveScopeWeeklyAndDryRun(t *testing.T) {
	e := newAccountEnv(t)
	e.now = time.Now().Truncate(time.Second)
	a := e.app(0)
	for n := 1; n <= 2; n++ {
		e.login(n)
		if out, code := e.run(a, "add"); code != 0 {
			t.Fatalf("add %d: %s", n, out)
		}
	}
	// Both weeks reset at the same instant; slot 1 has more room, so it is
	// the weekly-active account. Its five-hour window is idle.
	e.api.set(1, 0, 10)
	e.api.set(2, 30, 50)
	e.api.idle[accountToken("access", 1)] = true
	if out, code := e.run(a, "list", "--refresh"); code != 0 {
		t.Fatalf("list: %s", out)
	}

	out, code := e.run(a, "keepalive", "--scope", "weekly-active", "--once", "--dry-run")
	for _, want := range []string{
		"weekly-active scope: five-hour pings go only to slot 1",
		"user1@example.com [normal] [weekly-active]",
		"due now (dry run: not pinged): five-hour window not running",
		"skipped: not the weekly-active account",
	} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("weekly-active dry run lacks %q: code=%d %s", want, code, out)
		}
	}
	if len(e.pinged) != 0 {
		t.Fatalf("--dry-run pinged %v", e.pinged)
	}
	out, code = e.run(a, "keepalive", "--scope=weekly-active", "--once", "--dry-run", "--json")
	var result claudeacct.KeepAliveResult
	if err := json.Unmarshal([]byte(out), &result); code != 0 || err != nil || result.Scope != claudeacct.KeepAliveScopeWeeklyActive || result.Target != 1 || len(e.pinged) != 0 {
		t.Fatalf("weekly-active --json code=%d err=%v target=%d pinged=%v: %s", code, err, result.Target, e.pinged, out)
	}

	// The configured scope is the default; --scope all overrides it.
	a.config.ClaudeAccounts.KeepAliveScope = claudeacct.KeepAliveScopeWeeklyActive
	if out, code = e.run(a, "keepalive"); code != 0 || !strings.Contains(out, "weekly-active scope") {
		t.Fatalf("configured scope: code=%d %s", code, out)
	}
	if out, code = e.run(a, "keepalive", "--scope", "all"); code != 0 || !strings.Contains(out, "windows staggered every") || strings.Contains(out, "weekly-active") {
		t.Fatalf("--scope all: code=%d %s", code, out)
	}
	for _, bad := range [][]string{{"--scope", "weekly"}, {"--scope", ""}, {"--weekly", "--no-weekly"}} {
		if out, code = e.run(a, append([]string{"keepalive"}, bad...)...); code != 1 {
			t.Fatalf("%v accepted: %s", bad, out)
		}
	}

	// Weekly pings: slot 2's seven-day window has no reset (not running).
	store := claudeacct.NewStore(e.state)
	accounts, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	accounts.Slot(2).LastUsage.Usage.SevenDay.ResetsAt = time.Time{}
	if err := store.Save(accounts); err != nil {
		t.Fatal(err)
	}
	out, code = e.run(a, "keepalive", "--weekly", "--once", "--dry-run")
	for _, want := range []string{
		"weekly pings on",
		"user2@example.com [normal]: active, resets",
		"week not running; due now (dry run: not pinged): weekly window not running",
		"week resets ",
	} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("weekly dry run lacks %q: code=%d %s", want, code, out)
		}
	}
	a.config.ClaudeAccounts.KeepAliveWeekly = true
	if out, code = e.run(a, "keepalive", "--no-weekly", "--once", "--dry-run"); code != 0 || strings.Contains(out, "weekly window not running") || strings.Contains(out, "weekly pings on") {
		t.Fatalf("--no-weekly: code=%d %s", code, out)
	}
	if len(e.pinged) != 0 {
		t.Fatalf("dry runs pinged %v", e.pinged)
	}
	a.config.ClaudeAccounts.KeepAlive = true
	if out, code = e.run(a, "status"); code != 0 || !strings.Contains(out, "keepalive: on (model haiku, scope weekly-active, weekly pings on)") {
		t.Fatalf("status: %s", out)
	}
	if strings.Contains(e.transcript.String(), accountSecret) {
		t.Fatalf("a token value reached command output:\n%s", e.transcript.String())
	}
}

func TestAccountCLIWeeklyThreshold(t *testing.T) {
	e := newAccountEnv(t)
	a := e.app(0)
	for n := 1; n <= 2; n++ {
		e.login(n)
		if out, code := e.run(a, "add"); code != 0 {
			t.Fatalf("add %d: %s", n, out)
		}
	}
	// Slot 2 is live at 5h 50% / 7d 92%. The room strategy states the
	// deciding window in its "nothing to do" reason.
	a.config.ClaudeAccounts.SwitchPrefer = "room"
	e.api.set(1, 10, 10)
	e.api.set(2, 50, 92)
	if out, code := e.run(a, "list", "--refresh"); code != 0 {
		t.Fatalf("list: %s", out)
	}

	out, code := e.run(a, "status")
	if code != 0 || !strings.Contains(out, "auto switch: off (threshold 90%, cooldown") {
		t.Fatalf("status without weekly threshold: %s", out)
	}
	out, code = e.run(a, "auto", "--once", "--dry-run")
	if code != accountAutoSwitched || !strings.Contains(out, "would switch from slot 2 (92%) to slot 1") {
		t.Fatalf("7d 92%% over threshold 90%%: code=%d %s", code, out)
	}
	out, code = e.run(a, "auto", "--once", "--dry-run", "--weekly-threshold", "95")
	if code != accountAutoNothing || !strings.Contains(out, "seven-day 92%") || !strings.Contains(out, "weekly threshold 95%") {
		t.Fatalf("--weekly-threshold 95: code=%d %s", code, out)
	}
	out, code = e.run(a, "auto", "--once", "--weekly-threshold", "abc")
	if code != 1 || !strings.Contains(out, "invalid --weekly-threshold") {
		t.Fatalf("bad --weekly-threshold: code=%d %s", code, out)
	}
	out, code = e.run(a, "auto", "--once", "--weekly-threshold", "101")
	if code != 1 || !strings.Contains(out, "invalid --weekly-threshold") {
		t.Fatalf("out-of-range --weekly-threshold: code=%d %s", code, out)
	}

	// The configured weekly threshold is the default; the flag overrides it.
	a.config.ClaudeAccounts.WeeklyThreshold = 95
	out, code = e.run(a, "status")
	if code != 0 || !strings.Contains(out, "auto switch: off (threshold 90% five-hour, 95% seven-day, cooldown") {
		t.Fatalf("status with weekly threshold: %s", out)
	}
	out, code = e.run(a, "auto", "--once", "--dry-run")
	if code != accountAutoNothing || !strings.Contains(out, "seven-day 92%, below weekly threshold 95%") {
		t.Fatalf("configured weekly threshold: code=%d %s", code, out)
	}
	out, code = e.run(a, "auto", "--once", "--dry-run", "--weekly-threshold", "90")
	if code != accountAutoSwitched || !strings.Contains(out, "would switch from slot 2 (92%) to slot 1 (10%)") {
		t.Fatalf("--weekly-threshold 90 over a configured 95: code=%d %s", code, out)
	}
	// Over the weekly threshold the switch line names the deciding windows.
	e.api.set(2, 50, 96)
	if out, code := e.run(a, "list", "--refresh"); code != 0 {
		t.Fatalf("list: %s", out)
	}
	out, code = e.run(a, "auto", "--once", "--dry-run")
	if code != accountAutoSwitched || !strings.Contains(out, "would switch from slot 2 (seven-day 96%) to slot 1 (five-hour 10%): active account at seven-day 96% (weekly threshold 95%)") {
		t.Fatalf("seven-day switch line: code=%d %s", code, out)
	}
	e.api.set(2, 50, 92)
	if out, code := e.run(a, "list", "--refresh"); code != 0 {
		t.Fatalf("list: %s", out)
	}

	// Keepalive's weekly-active scope reads the configured weekly threshold.
	out, code = e.run(a, "keepalive", "--scope", "weekly-active", "--dry-run")
	if code != 0 || strings.Contains(out, "is at its") {
		t.Fatalf("keepalive with weekly threshold 95: code=%d %s", code, out)
	}
	a.config.ClaudeAccounts.WeeklyThreshold = 0
	out, code = e.run(a, "keepalive", "--scope", "weekly-active", "--dry-run")
	if code != 0 || !strings.Contains(out, "seven-day usage 92% is at its 90% limit") {
		t.Fatalf("keepalive without weekly threshold: code=%d %s", code, out)
	}
}

func TestAccountCLIRoles(t *testing.T) {
	e := newAccountEnv(t)
	a := e.app(0)
	expect := func(out string, code, wantCode int, want ...string) {
		t.Helper()
		if code != wantCode {
			t.Fatalf("exit %d, want %d: %s", code, wantCode, out)
		}
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Fatalf("output lacks %q:\n%s", w, out)
			}
		}
	}
	roles := func() map[int]string {
		t.Helper()
		out, code := e.run(a, "list", "--json")
		var overview claudeacct.Overview
		if err := json.Unmarshal([]byte(out), &overview); code != 0 || err != nil {
			t.Fatalf("list --json code=%d err=%v: %s", code, err, out)
		}
		got := map[int]string{}
		for _, s := range overview.Slots {
			got[s.Number] = s.Role
		}
		return got
	}
	for n := 1; n <= 3; n++ {
		e.login(n)
		if out, code := e.run(a, "add"); code != 0 {
			t.Fatalf("add %d: %s", n, out)
		}
	}
	e.api.set(1, 50, 10)
	e.api.set(2, 10, 10)
	e.api.set(3, 20, 10)

	out, code := e.run(a, "role", "1", "preferred")
	expect(out, code, 0, "slot 1 (user1@example.com) is now a preferred account")
	out, code = e.run(a, "role", "2", "backup")
	expect(out, code, 0, "slot 2 (user2@example.com) is now a backup account")
	out, code = e.run(a, "role", "3", "primary")
	expect(out, code, 1, "role must be normal, backup or preferred")
	out, code = e.run(a, "list", "--refresh")
	expect(out, code, 0, "slot 1  user1@example.com (Org 1)  max, preferred", "backup, priority 0", "slot 3  user3@example.com (Org 3)  max, normal")
	if got := roles(); got[1] != claudeacct.RolePreferred || got[2] != claudeacct.RoleBackup || got[3] != "" {
		t.Fatalf("list --json roles %v", got)
	}
	out, code = e.run(a, "priority", "1", "3")
	expect(out, code, 0, "slot 1 (user1@example.com) has backup priority 3",
		"note: slot 1 is a preferred account; priority applies once it is a backup")

	// Slot 3 is live with more room; the preferred slot 1 has room too, so
	// auto switching moves to it.
	out, code = e.run(a, "auto", "--once", "--dry-run")
	expect(out, code, accountAutoSwitched, "would switch from slot 3 (20%) to slot 1 (50%)", "preferred slot 1 has room")
	if !e.liveAccessIs(3) {
		t.Fatal("auto dry run changed the live login")
	}

	out, code = e.run(a, "role", "1", "normal")
	expect(out, code, 0, "slot 1 (user1@example.com) is now a normal account")
	if got := roles(); got[1] != "" {
		t.Fatalf("normal role stored as %q", got[1])
	}
	out, code = e.run(a, "auto", "--once", "--dry-run")
	expect(out, code, accountAutoNothing)
	if !strings.Contains(accountUsage, "bp account role N normal|backup|preferred") {
		t.Fatalf("usage lacks the preferred role:\n%s", accountUsage)
	}
	if strings.Contains(e.transcript.String(), accountSecret) {
		t.Fatalf("a token value reached command output:\n%s", e.transcript.String())
	}
}

func TestAccountCLIPreferredYield(t *testing.T) {
	e := newAccountEnv(t)
	a := e.app(0)
	for n := 1; n <= 3; n++ {
		e.login(n)
		if out, code := e.run(a, "add"); code != 0 {
			t.Fatalf("add %d: %s", n, out)
		}
	}
	// Every seven-day window resets at 2099-01-02T00:00Z, the five-hour ones
	// at 2099-01-01T00:00Z. Slot 1 is preferred, slot 3 is live.
	e.api.set(1, 10, 10)
	e.api.set(2, 20, 20)
	e.api.set(3, 30, 30)
	if out, code := e.run(a, "list", "--refresh"); code != 0 {
		t.Fatalf("list: %s", out)
	}
	if out, code := e.run(a, "role", "1", "preferred"); code != 0 {
		t.Fatalf("role: %s", out)
	}
	// Decide four hours before the weekly reset, from the cached usage.
	e.now = time.Date(2099, 1, 1, 20, 0, 0, 0, time.UTC)

	out, code := e.run(a, "auto", "--once", "--dry-run")
	if code != accountAutoSwitched || !strings.Contains(out, "would switch from slot 3 (30%) to slot 1 (10%)") {
		t.Fatalf("yield off: code=%d %s", code, out)
	}
	a.config.ClaudeAccounts.PreferredYieldHours = 9
	out, code = e.run(a, "auto", "--once", "--dry-run")
	if code != accountAutoNothing || !strings.Contains(out, "active account's seven-day window resets in 4h, within the preferred yield 9h") {
		t.Fatalf("yield 9h: code=%d %s", code, out)
	}
	out, code = e.run(a, "status")
	if code != 0 || !strings.Contains(out, "prefer soonest-reset, preferred accounts yield to a seven-day reset within 9h)") {
		t.Fatalf("status: %s", out)
	}
	a.config.ClaudeAccounts.PreferredYieldHours = 3
	out, code = e.run(a, "auto", "--once", "--dry-run")
	if code != accountAutoSwitched || !strings.Contains(out, "to slot 1") {
		t.Fatalf("reset outside a 3h yield: code=%d %s", code, out)
	}
	if !e.liveAccessIs(3) {
		t.Fatal("dry run changed the live login")
	}
}

func TestAccountCLIAutoPause(t *testing.T) {
	e := newAccountEnv(t)
	a := e.app(0)
	a.config.ClaudeAccounts.AutoSwitch = true
	e.login(1)
	if out, code := e.run(a, "add"); code != 0 {
		t.Fatal(out)
	}
	e.login(2)
	if out, code := e.run(a, "add"); code != 0 {
		t.Fatal(out)
	}
	e.api.set(1, 10, 10)
	e.api.set(2, 95, 50)
	if out, code := e.run(a, "list", "--refresh"); code != 0 {
		t.Fatal(out)
	}

	for _, bad := range [][]string{{"auto", "pause"}, {"auto", "pause", "8d"}, {"auto", "pause", "soon"}, {"auto", "resume", "now"}} {
		if out, code := e.run(a, bad...); code != 1 {
			t.Fatalf("%v accepted: %s", bad, out)
		}
	}
	out, code := e.run(a, "auto", "pause", "2h", "--reason", "trying slot 2")
	if code != 0 || !strings.Contains(out, "auto switching paused until") || !strings.Contains(out, "a dead active login still switches") || strings.Contains(out, "note:") {
		t.Fatalf("pause: %d %s", code, out)
	}
	out, code = e.run(a, "status")
	if code != 0 || !strings.Contains(out, "auto switching PAUSED until") || !strings.Contains(out, "trying slot 2") {
		t.Fatalf("status: %s", out)
	}
	out, code = e.run(a, "auto", "--once")
	if code != accountAutoNothing || !strings.Contains(out, "nothing to do: auto switching paused until") || !e.liveAccessIs(2) {
		t.Fatalf("paused auto --once: %d %s", code, out)
	}
	out, code = e.run(a, "auto", "resume")
	if code != 0 || !strings.Contains(out, "auto switching resumed") {
		t.Fatalf("resume: %s", out)
	}
	out, code = e.run(a, "auto", "resume")
	if code != 0 || !strings.Contains(out, "was not paused") {
		t.Fatalf("second resume: %s", out)
	}
	out, code = e.run(a, "auto", "--once")
	if code != 0 || !e.liveAccessIs(1) {
		t.Fatalf("auto --once after resume: %d %s", code, out)
	}
	out, _ = e.run(a, "status")
	if strings.Contains(out, "PAUSED") {
		t.Fatalf("status still paused: %s", out)
	}
}

func TestAccountCLIBlock(t *testing.T) {
	e := newAccountEnv(t)
	a := e.app(0)
	a.config.ClaudeAccounts.AutoSwitch = true
	e.login(1)
	if out, code := e.run(a, "add"); code != 0 {
		t.Fatal(out)
	}
	e.login(2)
	if out, code := e.run(a, "add"); code != 0 {
		t.Fatal(out)
	}
	e.api.set(1, 10, 10)
	e.api.set(2, 95, 50)
	if out, code := e.run(a, "list", "--refresh"); code != 0 {
		t.Fatal(out)
	}

	for _, bad := range [][]string{{"block"}, {"block", "1"}, {"block", "1", "8d"}, {"block", "9", "1d"}, {"unblock"}} {
		if out, code := e.run(a, bad...); code != 1 {
			t.Fatalf("%v accepted: %s", bad, out)
		}
	}
	out, code := e.run(a, "block", "1", "2d", "--reason", "keep it for the weekend")
	if code != 0 || !strings.Contains(out, "slot 1 (") || !strings.Contains(out, "blocked from auto switching until") || strings.Contains(out, "note:") {
		t.Fatalf("block: %d %s", code, out)
	}
	out, code = e.run(a, "status")
	if code != 0 || !strings.Contains(out, "slot 1 BLOCKED from auto switching until") || !strings.Contains(out, "keep it for the weekend") {
		t.Fatalf("status: %s", out)
	}
	out, code = e.run(a, "auto", "--once")
	if code != accountAutoNoTarget || !strings.Contains(out, "blocked from auto switching: slot 1") || !e.liveAccessIs(2) {
		t.Fatalf("blocked auto --once: %d %s", code, out)
	}
	out, code = e.run(a, "block", "2", "1h")
	if code != 0 || !strings.Contains(out, "note: slot 2 is the active account") {
		t.Fatalf("block active: %d %s", code, out)
	}
	if out, code = e.run(a, "unblock", "2"); code != 0 || !strings.Contains(out, "unblocked") {
		t.Fatalf("unblock 2: %s", out)
	}
	if out, code = e.run(a, "unblock", "1"); code != 0 || !strings.Contains(out, "slot 1 (") || !strings.Contains(out, "unblocked") {
		t.Fatalf("unblock 1: %s", out)
	}
	if out, code = e.run(a, "unblock", "1"); code != 0 || !strings.Contains(out, "was not blocked") {
		t.Fatalf("second unblock: %s", out)
	}
	out, code = e.run(a, "auto", "--once")
	if code != 0 || !e.liveAccessIs(1) {
		t.Fatalf("auto --once after unblock: %d %s", code, out)
	}
}
