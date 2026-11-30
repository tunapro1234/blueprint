package claudeacct

import (
	"strings"
	"testing"
	"time"
)

func TestParsePauseDuration(t *testing.T) {
	for _, c := range []struct {
		in   string
		want time.Duration
	}{{"30m", 30 * time.Minute}, {"2h", 2 * time.Hour}, {"1h30m", 90 * time.Minute}, {"2d", 48 * time.Hour}, {" 7d ", MaxAutoPause}} {
		got, err := ParsePauseDuration(c.in)
		if err != nil || got != c.want {
			t.Errorf("%q: %v %v, want %v", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "0", "0m", "-1h", "8d", "169h", "two hours", "1.5d", "d"} {
		if _, err := ParsePauseDuration(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestFormatPauseLeft(t *testing.T) {
	for in, want := range map[time.Duration]string{
		45 * time.Minute:              "45m",
		70 * time.Minute:              "1h10m",
		2 * time.Hour:                 "2h",
		48 * time.Hour:                "2d",
		26 * time.Hour:                "1d2h",
		47*time.Hour + 50*time.Minute: "2d",
	} {
		if got := formatPauseLeft(in); got != want {
			t.Errorf("%v: %q, want %q", in, got, want)
		}
	}
}

// A pause holds back a usage switch until it ends or is resumed, and the
// decision says so; the live login stays where it is meanwhile.
func TestAutoPauseHoldsUsageSwitch(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(2) // slot 2 is live
	f.setCachedUsage(1, 10, 10)
	f.setCachedUsage(2, 95, 50)
	policy := AutoPolicy{Threshold: 90, Cooldown: 5 * time.Minute}

	pause, err := f.m.PauseAuto(testCtx(t), 2*time.Hour, "testing slot 2")
	if err != nil || !pause.Until.Equal(f.now.Add(2*time.Hour)) || pause.Reason != "testing slot 2" {
		t.Fatalf("pause %+v %v", pause, err)
	}
	state, _ := f.m.Store.LoadAutoState()
	if line := PauseLine(state, f.now); !strings.Contains(line, "PAUSED until") || !strings.Contains(line, "2h left; testing slot 2") {
		t.Fatalf("pause line %q", line)
	}

	res, err := f.m.AutoOnce(testCtx(t), AutoOptions{Policy: policy, PollEvery: time.Hour})
	d := res.Decision
	if err != nil || d.Action != AutoNone || res.Switched != nil || !d.PausedUntil.Equal(pause.Until) {
		t.Fatalf("paused pass %+v %v", res, err)
	}
	if !strings.Contains(d.Reason, "auto switching paused until") || !strings.Contains(d.Reason, "otherwise:") {
		t.Fatalf("reason %q", d.Reason)
	}
	if f.liveIdentity().AccountUUID != "acct-2" {
		t.Fatal("a paused pass switched the live login")
	}

	// The pause ends by itself.
	f.now = f.now.Add(2*time.Hour + time.Minute)
	f.setCachedUsage(1, 10, 10)
	f.setCachedUsage(2, 95, 50)
	res, err = f.m.AutoOnce(testCtx(t), AutoOptions{Policy: policy, PollEvery: time.Hour})
	if err != nil || res.Switched == nil || res.Switched.To.Number != 1 || !res.Decision.PausedUntil.IsZero() {
		t.Fatalf("after the pause %+v %v", res, err)
	}
}

func TestAutoResumeEndsPauseEarly(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(2)
	f.setCachedUsage(1, 10, 10)
	f.setCachedUsage(2, 95, 50)
	policy := AutoPolicy{Threshold: 90, Cooldown: 5 * time.Minute}

	if ended, err := f.m.ResumeAuto(testCtx(t)); err != nil || ended != nil {
		t.Fatalf("resume without a pause: %+v %v", ended, err)
	}
	if _, err := f.m.PauseAuto(testCtx(t), time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	ended, err := f.m.ResumeAuto(testCtx(t))
	if err != nil || ended == nil {
		t.Fatalf("resume: %+v %v", ended, err)
	}
	state, _ := f.m.Store.LoadAutoState()
	if state.Pause != nil || PauseLine(state, f.now) != "" {
		t.Fatalf("pause left behind: %+v", state.Pause)
	}
	res, err := f.m.AutoOnce(testCtx(t), AutoOptions{Policy: policy, PollEvery: time.Hour})
	if err != nil || res.Switched == nil || res.Switched.To.Number != 1 {
		t.Fatalf("after resume %+v %v", res, err)
	}
}

// A dead active login is not something to wait out: it switches even while
// usage switching is paused.
func TestAutoPauseStillSwitchesDeadLogin(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(3) // slot 3 is live
	f.setCachedUsage(1, 20, 20)
	f.setCachedUsage(2, 50, 50)
	f.setCachedUsage(3, 10, 10)
	if _, err := f.m.PauseAuto(testCtx(t), 3*time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	f.clearLive()
	res, err := f.m.AutoOnce(testCtx(t), AutoOptions{Policy: deadPolicy})
	if err != nil || res.Decision.Action != AutoSwitch || res.Decision.DeadReason == "" || res.Switched == nil || !res.Decision.PausedUntil.IsZero() {
		t.Fatalf("dead login while paused: %+v %v", res, err)
	}
	// The pause itself survives the dead-login switch.
	state, _ := f.m.Store.LoadAutoState()
	if !state.Pause.Active(f.now) {
		t.Fatalf("pause lost: %+v", state.Pause)
	}
}
