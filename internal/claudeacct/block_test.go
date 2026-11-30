package claudeacct

import (
	"strings"
	"testing"
	"time"
)

// A blocked account is passed over by auto switching, which takes the next
// best one, and the decision names the block.
func TestBlockedAccountIsPassedOverByAutoSwitching(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(3) // slot 3 is live
	f.setCachedUsage(1, 10, 10)
	f.setCachedUsage(2, 30, 30)
	f.setCachedUsage(3, 95, 50)
	policy := AutoPolicy{Threshold: 90, Cooldown: 5 * time.Minute}

	slot, block, err := f.m.BlockAccount(testCtx(t), "1", 2*testDay, "saving it")
	if err != nil || slot.Number != 1 || !block.Until.Equal(f.now.Add(2*testDay)) {
		t.Fatalf("block %+v %+v %v", slot, block, err)
	}
	res, err := f.m.AutoOnce(testCtx(t), AutoOptions{Policy: policy, PollEvery: time.Hour})
	if err != nil || res.Switched == nil || res.Switched.To.Number != 2 {
		t.Fatalf("switch with slot 1 blocked: %+v %v", res, err)
	}
	if !strings.Contains(res.Decision.Reason, "blocked from auto switching: slot 1 until") {
		t.Fatalf("reason %q", res.Decision.Reason)
	}
	state, _ := f.m.Store.LoadAutoState()
	accounts, _ := f.m.Store.Load()
	if lines := BlockLines(accounts, state, f.now); len(lines) != 1 || !strings.Contains(lines[0], "slot 1 BLOCKED from auto switching") || !strings.Contains(lines[0], "2d left; saving it") {
		t.Fatalf("block lines %q", lines)
	}
}

// With the only other account blocked there is no target until the block
// ends; then auto switching uses it again.
func TestBlockLeavesNoTargetUntilItEnds(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(2) // slot 2 is live
	f.setCachedUsage(1, 10, 10)
	f.setCachedUsage(2, 95, 50)
	policy := AutoPolicy{Threshold: 90, Cooldown: 5 * time.Minute}
	if _, _, err := f.m.BlockAccount(testCtx(t), "1", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	res, err := f.m.AutoOnce(testCtx(t), AutoOptions{Policy: policy, PollEvery: time.Hour})
	if err != nil || res.Switched != nil || res.Decision.Action != AutoNoTarget || !strings.Contains(res.Decision.Reason, "blocked from auto switching") {
		t.Fatalf("blocked pass %+v %v", res, err)
	}
	f.now = f.now.Add(time.Hour + time.Minute)
	f.setCachedUsage(1, 10, 10)
	f.setCachedUsage(2, 95, 50)
	res, err = f.m.AutoOnce(testCtx(t), AutoOptions{Policy: policy, PollEvery: time.Hour})
	if err != nil || res.Switched == nil || res.Switched.To.Number != 1 || strings.Contains(res.Decision.Reason, "blocked") {
		t.Fatalf("after the block %+v %v", res, err)
	}
}

// A dead active login does not switch to a blocked account either.
func TestDeadLoginDoesNotSwitchToBlockedAccount(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(3) // slot 3 is live
	f.setCachedUsage(1, 20, 20)
	f.setCachedUsage(2, 50, 50)
	f.setCachedUsage(3, 10, 10)
	if _, _, err := f.m.BlockAccount(testCtx(t), "1", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	f.clearLive()
	res, err := f.m.AutoOnce(testCtx(t), AutoOptions{Policy: deadPolicy})
	if err != nil || res.Switched == nil || res.Switched.To.Number != 2 || res.Decision.DeadReason == "" {
		t.Fatalf("dead login with slot 1 blocked: %+v %v", res, err)
	}
}

// Blocking the active account does not move away from it.
func TestBlockingTheActiveAccountKeepsIt(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(2) // slot 2 is live
	f.setCachedUsage(1, 10, 10)
	f.setCachedUsage(2, 50, 50)
	if _, _, err := f.m.BlockAccount(testCtx(t), "2", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	res, err := f.m.AutoOnce(testCtx(t), AutoOptions{Policy: AutoPolicy{Threshold: 90, Cooldown: 5 * time.Minute}, PollEvery: time.Hour})
	if err != nil || res.Switched != nil || res.Decision.Action != AutoNone {
		t.Fatalf("active blocked: %+v %v", res, err)
	}
}

// A strategy switch passes over a blocked account; naming it still works.
func TestStrategySwitchSkipsBlockedButExplicitSwitchDoesNot(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(3) // slot 3 is live
	f.setCachedUsage(1, 5, 5)
	f.setCachedUsage(2, 40, 40)
	f.setCachedUsage(3, 95, 95)
	if _, _, err := f.m.BlockAccount(testCtx(t), "1", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	res, err := f.m.Switch(testCtx(t), SwitchOptions{Strategy: StrategyBest, DryRun: true})
	if err != nil || res.To.Number != 2 {
		t.Fatalf("strategy switch %+v %v", res, err)
	}
	res, err = f.m.Switch(testCtx(t), SwitchOptions{Selector: "1"})
	if err != nil || res.To.Number != 1 {
		t.Fatalf("explicit switch %+v %v", res, err)
	}
}

func TestUnblockEndsBlockEarly(t *testing.T) {
	f := newFixture(t, true)
	f.addAccounts(2)
	if _, ended, err := f.m.UnblockAccount(testCtx(t), "1"); err != nil || ended != nil {
		t.Fatalf("unblock without a block: %+v %v", ended, err)
	}
	if _, _, err := f.m.BlockAccount(testCtx(t), "1", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.m.BlockAccount(testCtx(t), "1", 10*time.Minute, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.m.BlockAccount(testCtx(t), "1", 8*testDay, ""); err == nil {
		t.Fatal("an 8-day block was accepted")
	}
	state, _ := f.m.Store.LoadAutoState()
	if len(state.Blocks) != 1 {
		t.Fatalf("a new block did not replace the old one: %+v", state.Blocks)
	}
	slot, ended, err := f.m.UnblockAccount(testCtx(t), "1")
	if err != nil || ended == nil || slot.Number != 1 || !ended.Until.Equal(f.now.Add(10*time.Minute)) {
		t.Fatalf("unblock %+v %+v %v", slot, ended, err)
	}
	state, _ = f.m.Store.LoadAutoState()
	if state.Blocks != nil {
		t.Fatalf("block left behind: %+v", state.Blocks)
	}
}

// The weekly-active keepalive account is never a blocked one.
func TestWeeklyActiveTargetSkipsBlocked(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	accounts := weekAccounts(now,
		weekCase{week: 50, weekIn: 3 * testDay},
		weekCase{week: 10, weekIn: testDay},
	)
	opts := weeklyActive
	opts.blocked = map[int]AccountBlock{2: {Slot: 2, Until: now.Add(time.Hour)}}
	if got := weeklyTarget(accounts, opts, now); got != 1 {
		t.Fatalf("target %d, want slot 1 with slot 2 blocked", got)
	}
}
