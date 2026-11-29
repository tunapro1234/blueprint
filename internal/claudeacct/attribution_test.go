package claudeacct

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// recordLog collects the manager's attribution lines.
func recordLog(f *fixture) *[]string {
	var mu sync.Mutex
	lines := &[]string{}
	f.m.Log = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		*lines = append(*lines, fmt.Sprintf(format, args...))
	}
	return lines
}

func assertLogCount(t *testing.T, lines []string, part string, want int) {
	t.Helper()
	assertNoToken(t, "log", strings.Join(lines, "\n"))
	got := 0
	for _, line := range lines {
		if strings.Contains(line, part) {
			got++
		}
	}
	if got != want {
		t.Fatalf("%d log lines contain %q, want %d:\n%s", got, part, want, strings.Join(lines, "\n"))
	}
}

func assertLogOnce(t *testing.T, lines []string, part string) {
	t.Helper()
	assertLogCount(t, lines, part, 1)
}

// stripIdentity leaves the live credentials but drops oauthAccount from the
// global config, so the live login cannot be attributed to a slot.
func (f *fixture) stripIdentity() {
	f.t.Helper()
	if err := os.WriteFile(f.paths.GlobalConfig, []byte(`{"numStartups":1}`), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func refreshedWith(f *fixture, refresh string) bool {
	refreshes, _ := f.api.calls()
	for _, r := range refreshes {
		if r == refresh {
			return true
		}
	}
	return false
}

func TestUnattributedLiveLoginBlocksEveryStoredRefresh(t *testing.T) {
	f := newFixture(t, true)
	lines := recordLog(f)
	f.addAccounts(2) // slot 2 live
	f.stripIdentity()
	f.now = f.now.Add(7 * time.Hour) // both stored access tokens expired
	for i := 0; i < 3; i++ {
		if _, err := f.m.Overview(testCtx(t), OverviewOptions{Fetch: true, Force: true}); err != nil {
			t.Fatal(err)
		}
	}
	accounts, err := f.m.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	live, err := f.m.readLive()
	if err != nil {
		t.Fatal(err)
	}
	changed := false
	if token, reason := f.m.keepAliveToken(testCtx(t), accounts, accounts.Slot(1), nil, live, f.now, &changed); token != "" || !strings.Contains(reason, "no readable account identity") {
		t.Fatalf("keepalive token for slot 1: reason %q", reason)
	}
	if refreshes, _ := f.api.calls(); len(refreshes) != 0 {
		t.Fatalf("refreshed %d stored logins while the live one was unattributed", len(refreshes))
	}
	assertLogOnce(t, *lines, "no readable account identity")

	// The identity reads again: the inactive account is refreshed on the
	// next pass, and both the change and the refresh are logged once.
	f.writeLive(f.account(2))
	f.api.setUsage(fakeToken("access", 101), 10, 10)
	if _, err := f.m.Overview(testCtx(t), OverviewOptions{Fetch: true, Force: true}); err != nil {
		t.Fatal(err)
	}
	if !refreshedWith(f, fakeToken("refresh", 1)) {
		t.Fatal("slot 1 was not refreshed once the live login was attributed")
	}
	assertLogOnce(t, *lines, "identity is readable again")
	assertLogOnce(t, *lines, "token refresh (usage): slot 1 (user1@example.com) rotated; expiry ")
}

func TestStoredRefreshWithoutAnUnattributedLiveLogin(t *testing.T) {
	cases := map[string]func(*fixture){
		"no live file": func(f *fixture) {
			if err := os.Remove(f.paths.CredentialsFile()); err != nil {
				f.t.Fatal(err)
			}
		},
		"empty live refresh token": func(f *fixture) {
			f.clearLive()
			f.stripIdentity()
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, true)
			lines := recordLog(f)
			f.addAccounts(2)
			setup(f)
			f.now = f.now.Add(7 * time.Hour)
			if _, err := f.m.Overview(testCtx(t), OverviewOptions{Fetch: true, Force: true}); err != nil {
				t.Fatal(err)
			}
			if !refreshedWith(f, fakeToken("refresh", 1)) {
				t.Fatal("slot 1 was not refreshed")
			}
			assertLogCount(t, *lines, "no readable account identity", 0)
		})
	}
}

func TestFailedStoredRefreshIsLogged(t *testing.T) {
	f := newFixture(t, true)
	lines := recordLog(f)
	f.addAccounts(2)
	f.api.refreshFail[fakeToken("refresh", 1)] = [2]string{"400", "invalid_grant"}
	f.now = f.now.Add(7 * time.Hour)
	if _, err := f.m.Overview(testCtx(t), OverviewOptions{Fetch: true, Force: true}); err != nil {
		t.Fatal(err)
	}
	assertLogOnce(t, *lines, "token refresh (usage): slot 1 (user1@example.com) failed: token refresh rejected (invalid_grant)")
}

func TestCopyBackOfARotatedLiveLoginIsLoggedOnce(t *testing.T) {
	f := newFixture(t, false)
	lines := recordLog(f)
	f.addAccounts(2)
	rotated := f.account(2)
	rotated.access, rotated.refresh = fakeToken("access", 222), fakeToken("refresh", 222)
	rotated.expiresAt = f.now.Add(8 * time.Hour).UnixMilli()
	f.writeLive(rotated)
	for i := 0; i < 2; i++ {
		if _, err := f.m.PollOnce(testCtx(t), time.Hour, 0); err != nil {
			t.Fatal(err)
		}
	}
	if f.slotTokens(2).RefreshToken != rotated.refresh {
		t.Fatal("slot 2 was not synced")
	}
	assertLogOnce(t, *lines, "live login copy-back: slot 2 (user2@example.com) replaced a stored copy with another refresh token")
	assertLogCount(t, *lines, "WARNING", 0)
}

func TestCopyBackKeepsTheStoredCopyOfAClearedLiveLogin(t *testing.T) {
	f := newFixture(t, false)
	lines := recordLog(f)
	f.addAccounts(1)
	f.clearLive()
	if _, err := f.m.PollOnce(testCtx(t), time.Hour, 0); err != nil {
		t.Fatal(err)
	}
	if f.slotTokens(1).RefreshToken != fakeToken("refresh", 1) {
		t.Fatal("a cleared live login replaced the stored copy")
	}
	assertLogCount(t, *lines, "copy-back", 0)
}

func TestSwitchAwayMatchesAnUnattributedLiveLoginByRefreshToken(t *testing.T) {
	f := newFixture(t, false)
	lines := recordLog(f)
	f.addAccounts(2)
	account2, err := f.m.Store.ReadAccount(2)
	if err != nil {
		t.Fatal(err)
	}
	// Claude Code renewed the access token under the same refresh token,
	// and the global config lost its identity.
	renewed := f.account(2)
	renewed.access = fakeToken("access", 23)
	f.writeLive(renewed)
	f.stripIdentity()
	res, err := f.m.Switch(testCtx(t), SwitchOptions{Selector: "1"})
	if err != nil || !res.Captured || res.Displaced != "" || res.From != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := f.slotTokens(2).AccessToken; got != renewed.access {
		t.Fatal("the live login was not captured into slot 2")
	}
	if after, _ := f.m.Store.ReadAccount(2); string(after) != string(account2) {
		t.Fatal("the stored account identity of slot 2 changed")
	}
	assertLogOnce(t, *lines, "switch: the live login has no readable account identity; matched it to slot 2 (user2@example.com)")
}

func TestSwitchOntoAnUnattributedLiveLoginNeverRefreshesIt(t *testing.T) {
	f := newFixture(t, false)
	f.addAccounts(2)
	f.stripIdentity()
	f.now = f.now.Add(7 * time.Hour) // slot 2's stored (and live) token expired
	if _, err := f.m.Switch(testCtx(t), SwitchOptions{Selector: "2"}); err == nil || !strings.Contains(err.Error(), "already the active") {
		t.Fatalf("switch onto the live lineage: %v", err)
	}
	if refreshes, _ := f.api.calls(); len(refreshes) != 0 {
		t.Fatalf("refreshed the live lineage: %d refreshes", len(refreshes))
	}
}

func TestSwitchAwayDisplacesAnUnmatchedUnattributedLogin(t *testing.T) {
	f := newFixture(t, false)
	f.addAccounts(2)
	f.writeLive(f.account(9))
	f.stripIdentity()
	res, err := f.m.Switch(testCtx(t), SwitchOptions{Selector: "1"})
	if err != nil || res.Captured || res.Displaced == "" {
		t.Fatalf("%+v %v", res, err)
	}
	if f.slotTokens(2).RefreshToken != fakeToken("refresh", 2) {
		t.Fatal("an unmatched login was captured into a slot")
	}
}
