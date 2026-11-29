package claudeacct

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// clearLive leaves the live credentials as Claude Code does after its own
// refresh was rejected: the identity stays, the tokens are emptied.
func (f *fixture) clearLive() {
	f.t.Helper()
	creds := `{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0,"scopes":["user:inference"],"subscriptionType":"max"}}`
	if err := os.WriteFile(f.paths.CredentialsFile(), []byte(creds), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) slot(n int) Slot {
	f.t.Helper()
	accounts, err := f.m.Store.Load()
	if err != nil {
		f.t.Fatal(err)
	}
	s := accounts.Slot(n)
	if s == nil {
		f.t.Fatalf("no slot %d", n)
	}
	return *s
}

func (f *fixture) setSlot(n int, change func(*Slot)) {
	f.t.Helper()
	accounts, err := f.m.Store.Load()
	if err != nil {
		f.t.Fatal(err)
	}
	change(accounts.Slot(n))
	if err := f.m.Store.Save(accounts); err != nil {
		f.t.Fatal(err)
	}
}

var deadPolicy = AutoPolicy{Threshold: 90, Cooldown: time.Hour}

func TestDeadActiveSwitchesDespiteCooldown(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(3) // slot 3 is live
	f.setCachedUsage(1, 20, 20)
	f.setCachedUsage(2, 50, 50)
	f.setCachedUsage(3, 10, 10) // far below the threshold
	if err := f.m.Store.SaveAutoState(AutoState{LastSwitchAt: f.now, LastFrom: 2, LastTo: 3, CooldownUntil: f.now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	f.clearLive()

	dry, err := f.m.AutoOnce(testCtx(t), AutoOptions{Policy: deadPolicy, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Decision.Action != AutoSwitch || dry.Decision.To != 1 || dry.Decision.DeadReason != DeadLoginCleared || f.slot(3).Dead {
		t.Fatalf("dry run %+v, slot 3 %+v", dry.Decision, f.slot(3))
	}

	result, err := f.m.AutoOnce(testCtx(t), AutoOptions{Policy: deadPolicy})
	if err != nil {
		t.Fatal(err)
	}
	d := result.Decision
	if d.Action != AutoSwitch || d.From != 3 || d.To != 1 || d.DeadReason != DeadLoginCleared || result.Switched == nil {
		t.Fatalf("decision %+v switched %+v", d, result.Switched)
	}
	if !strings.Contains(d.Reason, "login is dead") || !strings.Contains(d.Reason, "switching at once to slot 1") {
		t.Fatalf("reason %q", d.Reason)
	}
	if f.liveIdentity().Email != "user1@example.com" {
		t.Fatalf("live is %s", f.liveIdentity().Email)
	}
	// The cleared login was not copied over slot 3's stored login.
	if !result.Switched.KeptStored || result.Switched.Captured || f.slotTokens(3).RefreshToken != fakeToken("refresh", 3) {
		t.Fatalf("slot 3 stored login was replaced: %+v", result.Switched)
	}
	if s := f.slot(3); !s.Dead || s.DeadReason != DeadLoginCleared {
		t.Fatalf("slot 3 not recorded dead: %+v", s)
	}
}

func TestDeadActiveWithoutUsableAccountSaysSoEveryPass(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(3)
	f.setCachedUsage(3, 10, 10)
	f.setSlot(1, func(s *Slot) { s.Disabled = true })
	f.setSlot(2, func(s *Slot) { s.Dead, s.DeadReason = true, "invalid_grant" })
	f.clearLive()
	for pass := 0; pass < 2; pass++ {
		result, err := f.m.AutoOnce(testCtx(t), AutoOptions{Policy: deadPolicy})
		if err != nil {
			t.Fatal(err)
		}
		d := result.Decision
		if d.Action != AutoNoTarget || d.DeadReason != DeadLoginCleared || result.Switched != nil {
			t.Fatalf("pass %d: %+v", pass, d)
		}
		if !strings.Contains(d.Reason, "no other stored account is usable") || !strings.Contains(d.Reason, "bp account add --slot 3") {
			t.Fatalf("pass %d reason %q", pass, d.Reason)
		}
	}
}

func TestDeadActiveTakesMostRoomWhenAllAtLimit(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(3)
	f.setCachedUsage(1, 99, 50)
	f.setCachedUsage(2, 95, 50)
	f.setCachedUsage(3, 10, 10)
	f.clearLive()
	result, err := f.m.AutoOnce(testCtx(t), AutoOptions{Policy: deadPolicy})
	if err != nil {
		t.Fatal(err)
	}
	if d := result.Decision; d.Action != AutoSwitch || d.To != 2 || result.Switched == nil || result.Switched.To.Number != 2 {
		t.Fatalf("decision %+v switched %+v", d, result.Switched)
	}
}

func TestTransientUsageErrorsDoNotKillTheActiveLogin(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(2) // slot 2 is live
	f.api.setUsage(fakeToken("access", 1), 20, 20)
	for n := 101; n <= 120; n++ { // slot 1's refreshed tokens
		f.api.setUsage(fakeToken("access", n), 20, 20)
	}
	opts := AutoOptions{Policy: deadPolicy, PollEvery: time.Minute}
	pass := func(status string) AutoResult {
		t.Helper()
		f.api.mu.Lock()
		f.api.usageStatus[fakeToken("access", 2)] = [2]string{status, ""}
		f.api.mu.Unlock()
		f.now = f.now.Add(time.Hour)
		f.writeLive(login{email: "user2@example.com", account: "acct-2", org: "org-2", access: fakeToken("access", 2), refresh: fakeToken("refresh", 2), expiresAt: f.now.Add(6 * time.Hour).UnixMilli()})
		result, err := f.m.AutoOnce(testCtx(t), opts)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	for _, status := range []string{"429", "500", "503", "429", "401", "429", "401"} {
		if r := pass(status); r.Decision.DeadReason != "" || f.slot(2).Dead {
			t.Fatalf("after %s: %+v", status, r.Decision)
		}
	}
	// Two 401s in a row while the endpoint answers another account: dead.
	r := pass("401")
	if r.Decision.DeadReason != DeadUsageUnauthorized || r.Switched == nil || r.Switched.To.Number != 1 {
		t.Fatalf("two 401s did not switch: %+v", r.Decision)
	}
}

func TestUsageUnauthorizedForEveryoneIsNotADeadLogin(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(2)
	opts := AutoOptions{Policy: deadPolicy, PollEvery: time.Minute}
	for i := 0; i < 4; i++ { // the fake answers 401 to every token
		f.now = f.now.Add(time.Hour)
		f.writeLive(login{email: "user2@example.com", account: "acct-2", org: "org-2", access: fakeToken("access", 2), refresh: fakeToken("refresh", 2), expiresAt: f.now.Add(6 * time.Hour).UnixMilli()})
		r, err := f.m.AutoOnce(testCtx(t), opts)
		if err != nil {
			t.Fatal(err)
		}
		if r.Decision.DeadReason != "" || r.Switched != nil {
			t.Fatalf("pass %d: %+v", i, r.Decision)
		}
	}
	if f.slot(2).LastUsage.Unauthorized < 2 {
		t.Fatalf("401s not counted: %+v", f.slot(2).LastUsage)
	}
}

func TestDeathNoticesOncePerDeathAcrossRestarts(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(3) // slot 3 is live
	f.setSlot(1, func(s *Slot) { s.Dead, s.DeadReason = true, "invalid_grant" })

	notices, err := f.m.DeathNotices(testCtx(t), false)
	if err != nil || len(notices) != 1 || notices[0].Slot.Number != 1 || !notices[0].Known {
		t.Fatalf("first call: %+v %v", notices, err)
	}
	if again, _ := f.m.DeathNotices(testCtx(t), false); len(again) != 0 {
		t.Fatalf("known death reported again: %+v", again)
	}
	f.setSlot(2, func(s *Slot) { s.Dead, s.DeadReason = true, "invalid_grant" })
	// A dry run reports without recording.
	if preview, _ := f.m.DeathNotices(testCtx(t), true); len(preview) != 1 || preview[0].Slot.Number != 2 || preview[0].Known {
		t.Fatalf("preview %+v", preview)
	}
	notices, _ = f.m.DeathNotices(testCtx(t), false)
	if len(notices) != 1 || notices[0].Slot.Number != 2 || notices[0].Known || notices[0].Active {
		t.Fatalf("new death: %+v", notices)
	}
	// A restarted daemon builds a new manager on the same store.
	restarted := &Manager{Store: NewStore(filepath.Dir(f.m.Store.Root())), Env: f.m.Env, Now: f.m.Now, LockTimeout: time.Second}
	if restarted.Store.Root() != f.m.Store.Root() {
		t.Fatalf("store root %s vs %s", restarted.Store.Root(), f.m.Store.Root())
	}
	if after, _ := restarted.DeathNotices(testCtx(t), false); len(after) != 0 {
		t.Fatalf("reported again after a restart: %+v", after)
	}
	// Brought back, then dead again: reported again.
	f.setSlot(2, func(s *Slot) { s.Dead, s.DeadReason = false, "" })
	if none, _ := f.m.DeathNotices(testCtx(t), false); len(none) != 0 {
		t.Fatalf("revived slot reported: %+v", none)
	}
	f.setSlot(2, func(s *Slot) { s.Dead, s.DeadReason = true, "invalid_grant" })
	if again, _ := f.m.DeathNotices(testCtx(t), false); len(again) != 1 || again[0].Slot.Number != 2 {
		t.Fatalf("second death not reported: %+v", again)
	}
}

func TestDeathNoticesFirstCallStillReportsDeadActive(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(2)
	f.setSlot(2, func(s *Slot) { s.Dead, s.DeadReason = true, DeadLoginCleared })
	notices, err := f.m.DeathNotices(testCtx(t), false)
	if err != nil || len(notices) != 1 || notices[0].Known || !notices[0].Active {
		t.Fatalf("%+v %v", notices, err)
	}
}

func TestCredentialsWithoutRefreshTokenNeverReplaceOnesWithIt(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(1)
	cleared, err := ParseCredentials([]byte(`{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.Store.WriteCredentials(1, cleared); !errors.Is(err, ErrDropsRefreshToken) {
		t.Fatalf("err %v", err)
	}
	if f.slotTokens(1).RefreshToken != fakeToken("refresh", 1) {
		t.Fatal("stored refresh token replaced")
	}
	// A slot with no stored login yet may take it (nothing is lost).
	if err := f.m.Store.WriteCredentials(7, cleared); err != nil {
		t.Fatal(err)
	}
	// A sync of a cleared live login leaves the slot alone too.
	f.clearLive()
	if _, err := f.m.PollOnce(testCtx(t), time.Minute, 0); err != nil {
		t.Fatal(err)
	}
	if f.slotTokens(1).RefreshToken != fakeToken("refresh", 1) {
		t.Fatal("poll replaced the stored refresh token")
	}
}

func TestStoredCopyOfTheLiveLoginIsNeverRefreshed(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(1)
	// The global config lost its identity (mid-login, or hand-edited): the
	// live login no longer names slot 1, but slot 1 holds its refresh token.
	if err := os.WriteFile(f.paths.GlobalConfig, []byte(`{"numStartups":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(7 * time.Hour) // the stored access token is expired
	if _, err := f.m.Overview(testCtx(t), OverviewOptions{Fetch: true, Force: true}); err != nil {
		t.Fatal(err)
	}
	if refreshes, _ := f.api.calls(); len(refreshes) != 0 {
		t.Fatalf("refreshed the live lineage: %d refreshes", len(refreshes))
	}
}

func TestCheckActive(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(2)
	f.api.setUsage(fakeToken("access", 2), 10, 10)
	check, err := f.m.CheckActive(testCtx(t))
	if err != nil || !check.Healthy || check.Dead || check.Slot != 2 {
		t.Fatalf("healthy: %+v %v", check, err)
	}
	// 401 while no other account was answered: undecided, not dead.
	f.api.mu.Lock()
	delete(f.api.usage, fakeToken("access", 2))
	f.api.mu.Unlock()
	check, _ = f.m.CheckActive(testCtx(t))
	if check.Dead || check.Healthy || check.Detail == "" || f.slot(2).Dead {
		t.Fatalf("lone 401: %+v", check)
	}
	// 401 while the endpoint answers another account: dead, recorded.
	f.setCachedUsage(1, 10, 10)
	check, _ = f.m.CheckActive(testCtx(t))
	if !check.Dead || check.Reason != DeadUsageUnauthorized || !f.slot(2).Dead {
		t.Fatalf("401: %+v", check)
	}
	// An expired live token is never refreshed by the check.
	g := newFixture(t, true)
	g.addAccounts(1)
	g.now = g.now.Add(7 * time.Hour)
	check, _ = g.m.CheckActive(testCtx(t))
	if check.Dead || check.Healthy || !strings.Contains(check.Detail, "never refreshes") {
		t.Fatalf("expired: %+v", check)
	}
	if refreshes, _ := g.api.calls(); len(refreshes) != 0 {
		t.Fatal("the check refreshed the live login")
	}
}

func TestStatusShowsDeadActiveLine(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(2)
	healthy, err := f.m.Overview(testCtx(t), OverviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if DeadActiveLine(healthy) != "" {
		t.Fatalf("healthy login reported dead: %q", DeadActiveLine(healthy))
	}
	f.clearLive()
	view, err := f.m.Overview(testCtx(t), OverviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var status, list bytes.Buffer
	RenderStatus(&status, view, AutoState{})
	RenderList(&list, view)
	for _, out := range []string{status.String(), list.String()} {
		if strings.Count(out, "ACTIVE ACCOUNT LOGIN IS DEAD: slot 2 user2@example.com") != 1 || !strings.Contains(out, "bp account add --slot 2") {
			t.Fatalf("output:\n%s", out)
		}
		assertNoToken(t, "status", out)
	}
	if !strings.HasPrefix(status.String(), "ACTIVE ACCOUNT LOGIN IS DEAD") || !strings.Contains(status.String(), "token: login cleared (no refresh token)") {
		t.Fatalf("status:\n%s", status.String())
	}
}
