package claudeacct

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"blueprint/internal/userhome"
)

// Keepalive keeps every usable account's five-hour window running and
// staggers the windows so their resets are spread evenly over the period.
//
// A five-hour window starts with the first request after the previous one
// ran out, so an idle account has no window and no reset to wait for. A
// keepalive pass sends a one-word prompt through Claude Code to each account
// whose window has run out, at the moment the phase plan gives it. With N
// accounts the plan puts the window starts KeepAlivePeriod/N apart (4
// accounts: 1h15m), so under heavy use a fresh reset is never more than one
// step away.
//
// bp can only delay a window, never shorten one. The plan is therefore
// rebuilt on every pass from the times each account can next start a window
// (now when idle, its reset when running): of all evenly spaced grids, it
// takes the one that keeps accounts idle for the least total time. When the
// windows are already staggered that grid is the current one and idle
// accounts are pinged as soon as their window runs out.
//
// The weekly-active scope (KeepAliveScopeWeeklyActive) keeps only one
// account's five-hour window running: the one soonest-weekly-reset auto
// switching is draining, chosen on its seven-day window alone (a preferred
// account while one has seven-day room; see weeklyTarget). Its windows run
// back to back, each pinged the moment the previous one ends, with no grid;
// every other account gets no five-hour pings.
//
// Weekly pings (KeepAliveOptions.Weekly) are separate from the scope: every
// usable account whose seven-day window is not running gets one ping to start
// it, so each account's weekly windows run back to back too. Such a ping also
// starts a five-hour window.

const (
	// KeepAlivePeriod is the length of the five-hour window.
	KeepAlivePeriod = 5 * time.Hour
	// DefaultKeepAliveModel is the model the keepalive prompt uses.
	DefaultKeepAliveModel = "haiku"
	// keepAliveSlack lets a planned start count as due a little early, so
	// a pass a few seconds before the planned time does not wait a tick.
	keepAliveSlack = 30 * time.Second
	// keepAliveSettle is how long a successful ping holds off another one
	// while the usage endpoint catches up with the new window.
	keepAliveSettle = 10 * time.Minute
	// keepAliveConfirmSlack is how far before a full period after the ping a
	// window may end and still count as the one the ping started: the usage
	// endpoint rounds resets_at down (a 07:05 ping showed a 12:00 reset).
	keepAliveConfirmSlack = time.Hour
	keepAliveRetry        = 2 * time.Minute
	keepAliveMaxGap       = 30 * time.Minute
	// keepAliveWeeklyRetry and keepAliveWeeklyMaxGap back off a weekly ping
	// that was answered but started no seven-day window. Each such ping also
	// starts a five-hour window, so retrying it at the five-hour pace would
	// turn it into five-hour keepalive for an account the scope leaves alone.
	keepAliveWeeklyRetry  = time.Hour
	keepAliveWeeklyMaxGap = 24 * time.Hour
	keepAliveTimeout      = 2 * time.Minute
	// keepAliveFresh is the oldest usage a ping is decided on.
	keepAliveFresh = 2 * time.Minute
	// keepAliveBruteForce is the largest account count whose plan is found
	// by trying every assignment; larger counts keep the accounts' order.
	keepAliveBruteForce = 7
)

// Keepalive scopes (KeepAliveOptions.Scope).
const (
	// KeepAliveScopeAll keeps every usable account's window running on the
	// staggered grid (the default; "" means the same).
	KeepAliveScopeAll = "all"
	// KeepAliveScopeWeeklyActive keeps only the weekly-active account's
	// five-hour window running, back to back.
	KeepAliveScopeWeeklyActive = "weekly-active"
)

// ValidKeepAliveScope reports whether scope names a keepalive scope.
func ValidKeepAliveScope(scope string) bool {
	return scope == "" || scope == KeepAliveScopeAll || scope == KeepAliveScopeWeeklyActive
}

// Why an account is due (KeepAliveSlotView.DueReason).
const (
	KeepAliveDueFiveHour = "five-hour window not running"
	KeepAliveDueWeekly   = "weekly window not running"
)

// keepAliveWeek is the length of the seven-day window.
const keepAliveWeek = 7 * 24 * time.Hour

// keepMember is one account in the phase plan.
type keepMember struct {
	slot int
	// ready is the earliest start of the account's next window: now when
	// it has none, its reset while one runs.
	ready time.Time
	// known is false when the account's five-hour window is unknown; it
	// takes whichever position is left and costs nothing.
	known bool
	// backup marks a backup account: the plan alternates normal and backup
	// windows around the cycle (see alternatingRoles), so a used-up normal
	// account always has a backup with a fresh window close by.
	backup bool
}

// phasePlan assigns each account the start of its next window.
type phasePlan struct {
	step   time.Duration
	anchor time.Time
	start  map[int]time.Time
	// idle is the total time the plan leaves accounts without a window.
	idle time.Duration
}

// planPhases finds the evenly spaced grid (KeepAlivePeriod/N apart) and the
// assignment of accounts to it that keeps the total idle time lowest. Some
// account in an optimal plan starts exactly when it is ready, so the grid
// anchors tried are the members' ready times. Ties go to the first anchor and
// assignment tried (members in slot order), so the plan is deterministic.
func planPhases(members []keepMember) phasePlan { return planPhasesNear(members, time.Time{}) }

// keepAliveStickiness is how much more idle time a plan may cost before the
// grid of the previous plan is given up. Without it two nearly equal grids
// take turns as time moves and the planned starts jump between ticks.
const keepAliveStickiness = 10 * time.Minute

// planPhasesNear is planPhases that keeps the previous grid (prev, any point
// on it) while it costs at most keepAliveStickiness more than the best one.
func planPhasesNear(members []keepMember, prev time.Time) phasePlan {
	n := len(members)
	plan := phasePlan{start: map[int]time.Time{}}
	if n == 0 {
		return plan
	}
	sorted := append([]keepMember(nil), members...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].slot < sorted[j].slot })
	plan.step = KeepAlivePeriod / time.Duration(n)
	var anchors []time.Time
	for _, m := range sorted {
		if m.known {
			anchors = append(anchors, m.ready)
		}
	}
	if len(anchors) == 0 {
		return plan
	}
	best := time.Duration(-1)
	var bestAnchor time.Time
	var bestAssign []int
	for _, anchor := range anchors {
		assign, cost := assignPositions(sorted, anchor, plan.step)
		if best < 0 || cost < best {
			best, bestAnchor, bestAssign = cost, anchor, assign
		}
	}
	if !prev.IsZero() {
		if assign, cost := assignPositions(sorted, prev, plan.step); cost <= best+keepAliveStickiness {
			best, bestAnchor, bestAssign = cost, prev, assign
		}
	}
	plan.idle = best
	plan.anchor = bestAnchor
	for i, m := range sorted {
		grid := bestAnchor.Add(time.Duration(bestAssign[i]) * plan.step)
		if !m.known {
			plan.start[m.slot] = grid
			continue
		}
		plan.start[m.slot] = m.ready.Add(waitFor(grid, m.ready))
	}
	return plan
}

// waitFor is how long after ready the grid position next comes round.
func waitFor(grid, ready time.Time) time.Duration {
	wait := grid.Sub(ready) % KeepAlivePeriod
	if wait < 0 {
		wait += KeepAlivePeriod
	}
	return wait
}

// assignPositions gives each member a distinct grid position, returning the
// position per member and the total wait.
func assignPositions(members []keepMember, anchor time.Time, step time.Duration) ([]int, time.Duration) {
	if len(members) <= keepAliveBruteForce {
		return bestAssignment(members, anchor, step)
	}
	return rotatedAssignment(members, anchor, step)
}

// positionCost is how long a member waits for a grid position; an unknown
// member costs nothing anywhere.
func positionCost(m keepMember, anchor time.Time, step time.Duration, position int) time.Duration {
	if !m.known {
		return 0
	}
	return waitFor(anchor.Add(time.Duration(position)*step), m.ready)
}

// bestAssignment tries every assignment.
func bestAssignment(members []keepMember, anchor time.Time, step time.Duration) ([]int, time.Duration) {
	positions := make([]int, len(members))
	for i := range positions {
		positions[i] = i
	}
	best := time.Duration(-1)
	var bestAssign []int
	roles := make([]bool, len(members))
	permute(positions, 0, func(p []int) {
		for i, position := range p {
			roles[position] = members[i].backup
		}
		if !alternatingRoles(roles) {
			return
		}
		var total time.Duration
		for i, position := range p {
			total += positionCost(members[i], anchor, step, position)
		}
		if best < 0 || total < best {
			best, bestAssign = total, append([]int(nil), p...)
		}
	})
	return bestAssign, best
}

// rotatedAssignment keeps the order in which members become ready (after
// the anchor) and tries each rotation of it, for counts too large to try
// every assignment. It does not alternate normal and backup windows.
func rotatedAssignment(members []keepMember, anchor time.Time, step time.Duration) ([]int, time.Duration) {
	n := len(members)
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		return waitFor(members[order[i]].ready, anchor) < waitFor(members[order[j]].ready, anchor)
	})
	best := time.Duration(-1)
	var bestAssign []int
	for shift := 0; shift < n; shift++ {
		assign := make([]int, n)
		var total time.Duration
		for rank, member := range order {
			assign[member] = (rank + shift) % n
			total += positionCost(members[member], anchor, step, assign[member])
		}
		if best < 0 || total < best {
			best, bestAssign = total, assign
		}
	}
	return bestAssign, best
}

// permute calls visit with every permutation of p[k:] (Heap-free swap
// recursion, lexicographic enough for deterministic ties).
func permute(p []int, k int, visit func([]int)) {
	if k == len(p) {
		visit(p)
		return
	}
	for i := k; i < len(p); i++ {
		p[k], p[i] = p[i], p[k]
		permute(p, k+1, visit)
		p[k], p[i] = p[i], p[k]
	}
}

// windowState reads a slot's five-hour window at now.
func windowState(s Slot, now time.Time) (known, active bool, resetsAt time.Time) {
	u := slotUsage(s)
	if u == nil || u.FiveHour == nil {
		return false, false, time.Time{}
	}
	w := u.FiveHour
	if w.ResetsAt.IsZero() || !now.Before(w.ResetsAt) {
		return true, false, time.Time{}
	}
	return true, true, w.ResetsAt
}

// weekState reads a slot's seven-day window at now, the twin of windowState.
// A seven-day window with no reset, or one already past, is known and not
// running. A missing seven-day window (seven_day null, as Team seats
// reported, or usage never fetched) is unknown: a ping is never decided on it.
func weekState(s Slot, now time.Time) (known, active bool, resetsAt time.Time) {
	u := slotUsage(s)
	if u == nil || u.SevenDay == nil {
		return false, false, time.Time{}
	}
	w := u.SevenDay
	if w.ResetsAt.IsZero() || !now.Before(w.ResetsAt) {
		return true, false, time.Time{}
	}
	return true, true, w.ResetsAt
}

// KeepAliveState is keepalive-state.json: the outcome of past pings.
type KeepAliveState struct {
	Slots map[string]*KeepAliveSlot `json:"slots,omitempty"`
	// Anchor is a point on the grid the last plan used, kept so the next
	// plan stays on it (see keepAliveStickiness).
	Anchor time.Time `json:"anchor,omitempty"`
}

// KeepAliveSlot is one account's ping history.
type KeepAliveSlot struct {
	LastPingAt time.Time `json:"lastPingAt,omitempty"`
	Error      string    `json:"error,omitempty"`
	Failures   int       `json:"failures,omitempty"`
	// HoldUntil keeps the account from being pinged again: after a ping
	// while usage catches up, after a failure until the retry.
	HoldUntil time.Time `json:"holdUntil,omitempty"`
	// Unconfirmed marks an answered ping whose window usage did not show
	// yet; it is judged once the hold has passed (settleKeepAlive).
	Unconfirmed bool `json:"unconfirmed,omitempty"`
	// Weekly marks the last ping as a weekly ping: it is confirmed by the
	// seven-day window it started, not the five-hour one.
	Weekly bool `json:"weekly,omitempty"`
	// WeeklyFailures counts answered weekly pings that started no seven-day
	// window; WeeklyHoldUntil keeps weekly pings off until the next retry
	// (keepAliveWeeklyRetry doubling, up to keepAliveWeeklyMaxGap). It holds
	// weekly pings only: a due five-hour ping still goes. Both clear once a
	// seven-day window is seen running.
	WeeklyFailures  int       `json:"weeklyFailures,omitempty"`
	WeeklyHoldUntil time.Time `json:"weeklyHoldUntil,omitzero"`
}

func (s *KeepAliveState) slot(n int) *KeepAliveSlot {
	if s.Slots == nil {
		s.Slots = map[string]*KeepAliveSlot{}
	}
	key := strconv.Itoa(n)
	if s.Slots[key] == nil {
		s.Slots[key] = &KeepAliveSlot{}
	}
	return s.Slots[key]
}

func (s *KeepAliveState) peek(n int) KeepAliveSlot {
	if entry := s.Slots[strconv.Itoa(n)]; entry != nil {
		return *entry
	}
	return KeepAliveSlot{}
}

func (k *KeepAliveSlot) failed(now time.Time, reason string) {
	k.Failures++
	k.Error = reason
	wait := keepAliveRetry << min(k.Failures-1, 4)
	if wait > keepAliveMaxGap {
		wait = keepAliveMaxGap
	}
	k.HoldUntil = now.Add(wait)
}

// weeklyFailed records an answered weekly ping that started no seven-day
// window and holds weekly pings off for the weekly backoff.
func (k *KeepAliveSlot) weeklyFailed(now time.Time, reason string) {
	k.WeeklyFailures++
	k.Error = reason
	wait := keepAliveWeeklyRetry << min(k.WeeklyFailures-1, 5)
	if wait > keepAliveWeeklyMaxGap {
		wait = keepAliveWeeklyMaxGap
	}
	k.WeeklyHoldUntil = now.Add(wait)
}

// startedBy reports whether a window resetting at resetsAt is the one a
// ping at pingAt started.
func startedBy(resetsAt, pingAt time.Time) bool {
	return !pingAt.IsZero() && resetsAt.After(pingAt.Add(KeepAlivePeriod-keepAliveConfirmSlack))
}

// weekStartedBy is startedBy for the seven-day window.
func weekStartedBy(resetsAt, pingAt time.Time) bool {
	return !pingAt.IsZero() && resetsAt.After(pingAt.Add(keepAliveWeek-keepAliveConfirmSlack))
}

// pingStarted reports whether a slot's usage at now shows the window a ping
// at pingAt was for: the seven-day window for a weekly ping, else the
// five-hour one. known is false while that window is unknown.
func pingStarted(s Slot, now, pingAt time.Time, weekly bool) (known, started bool) {
	if weekly {
		known, active, resetsAt := weekState(s, now)
		return known, active && weekStartedBy(resetsAt, pingAt)
	}
	known, active, resetsAt := windowState(s, now)
	return known, active && startedBy(resetsAt, pingAt)
}

// settleKeepAlive judges answered pings whose window usage had not shown
// right after them. The usage endpoint lags a fresh window by minutes, so
// that check is made once the hold has passed: a window ending about a
// period after the ping confirms it (clearing any failures), a known usage
// with no such window is a failure. A recorded failure is also cleared when
// the running window turns out to be the pinged one. It reports whether
// state changed.
func settleKeepAlive(state *KeepAliveState, accounts *Accounts, now time.Time) bool {
	changed := false
	for key, entry := range state.Slots {
		if entry == nil {
			continue
		}
		n, err := strconv.Atoi(key)
		if err != nil {
			continue
		}
		slot := accounts.Slot(n)
		if slot == nil {
			continue
		}
		if entry.WeeklyFailures > 0 || !entry.WeeklyHoldUntil.IsZero() {
			// A running seven-day window ends the weekly backoff, whoever
			// started it.
			if _, active, _ := weekState(*slot, now); active {
				entry.WeeklyFailures, entry.WeeklyHoldUntil = 0, time.Time{}
				changed = true
			}
		}
		if !entry.Unconfirmed && entry.Error == "" || now.Before(entry.HoldUntil) {
			continue
		}
		known, started := pingStarted(*slot, now, entry.LastPingAt, entry.Weekly)
		switch {
		case started:
			entry.Error, entry.Failures, entry.Unconfirmed = "", 0, false
		case entry.Unconfirmed && known && entry.Weekly:
			entry.Unconfirmed = false
			entry.weeklyFailed(now, "the prompt was answered but no seven-day window started")
		case entry.Unconfirmed && known:
			entry.Unconfirmed = false
			entry.failed(now, "the prompt was answered but no five-hour window started")
		default:
			continue
		}
		changed = true
	}
	return changed
}

func (s *Store) keepAliveStateFile() string { return filepath.Join(s.root, "keepalive-state.json") }

// KeepAliveHome is the private Claude Code config home keepalive prompts run
// in, so they never touch the live login or its history.
func (s *Store) KeepAliveHome() string { return filepath.Join(s.root, "keepalive-home") }

// LoadKeepAliveState reads keepalive-state.json; missing means no pings yet.
func (s *Store) LoadKeepAliveState() (KeepAliveState, error) {
	var state KeepAliveState
	data, err := os.ReadFile(s.keepAliveStateFile())
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return KeepAliveState{}, fmt.Errorf("parse %s: %v", s.keepAliveStateFile(), err)
	}
	return state, nil
}

// SaveKeepAliveState writes keepalive-state.json atomically.
func (s *Store) SaveKeepAliveState(state KeepAliveState) error {
	if err := s.ensureRoot(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(s.keepAliveStateFile(), append(data, '\n'), secretFileMode)
}

// PingRequest is one keepalive prompt.
type PingRequest struct {
	// Token is the account's OAuth access token. It is handed to Claude
	// Code through the environment and never logged or returned.
	Token string
	Model string
	// Home is the private config home and working directory to run in.
	Home string
}

// Pinger sends one keepalive prompt. Tests inject a fake; production runs
// Claude Code (ExecPinger).
type Pinger func(ctx context.Context, req PingRequest) error

// ClaudeBinary finds the claude executable: PATH first, then the native
// installer's ~/.local/bin (a daemon's PATH often lacks it).
func ClaudeBinary(env Env) (string, error) {
	if path, err := exec.LookPath("claude"); err == nil {
		return path, nil
	}
	userHome := env.UserHome
	if userHome == nil {
		userHome = userhome.Dir
	}
	if home, err := userHome(); err == nil && home != "" {
		candidate := filepath.Join(home, ".local", "bin", "claude")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", errors.New("claude executable not found in PATH or ~/.local/bin")
}

// ExecPinger runs `claude -p` with the account's token in a private config
// home: no tools, no MCP servers, no settings, no session saved, one word
// asked and answered.
func ExecPinger(env Env) Pinger {
	return func(ctx context.Context, req PingRequest) error {
		binary, err := ClaudeBinary(env)
		if err != nil {
			return err
		}
		if err := ensurePrivateDir(req.Home); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, keepAliveTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "-p",
			"--model", req.Model,
			"--no-session-persistence",
			"--tools", "",
			"--strict-mcp-config",
			"--disable-slash-commands",
			"--setting-sources", "",
			"--system-prompt", "Reply with the single word OK.",
			"ok")
		cmd.Dir = req.Home
		cmd.Env = pingEnv(os.Environ(), req)
		var stderr bytes.Buffer
		cmd.Stdout = nil
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			detail := strings.TrimSpace(stderr.String())
			if req.Token != "" {
				detail = strings.ReplaceAll(detail, req.Token, "<token>")
			}
			if len(detail) > 200 {
				detail = detail[:200]
			}
			if ctx.Err() != nil {
				return errors.New("claude timed out")
			}
			if detail != "" {
				return fmt.Errorf("claude failed: %v: %s", err, detail)
			}
			return fmt.Errorf("claude failed: %v", err)
		}
		return nil
	}
}

// pingEnv drops every inherited Claude Code and Anthropic variable (a leaked
// session or API key would change which account pays) and sets the token
// and the private config home.
func pingEnv(base []string, req PingRequest) []string {
	out := make([]string, 0, len(base)+2)
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, "CLAUDE") || strings.HasPrefix(upper, "ANTHROPIC") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "CLAUDE_CODE_OAUTH_TOKEN="+req.Token, "CLAUDE_CONFIG_DIR="+req.Home)
}

// KeepAliveOptions controls one keepalive pass.
type KeepAliveOptions struct {
	Model string
	// blocked are the accounts blocked from auto switching at plan time
	// (set by planKeepAlive); the weekly-active scope does not pick them.
	blocked map[int]AccountBlock
	// DryRun plans without pinging.
	DryRun bool
	// SkipBackups leaves backup accounts out of keepalive: they are not
	// planned or pinged.
	SkipBackups bool
	// FlatStagger plans every account on one grid regardless of role, instead
	// of alternating normal and backup windows.
	FlatStagger bool
	// Scope is KeepAliveScopeAll (or empty) or KeepAliveScopeWeeklyActive;
	// it governs five-hour pings only.
	Scope string
	// Policy supplies the weekly threshold (the threshold when unset) and
	// per-account limits the weekly-active scope measures seven-day room
	// against, and the preferred yield it orders by, as auto switching does.
	// Prefer, Cooldown and BackupOrder are not used. Ignored in the all scope.
	Policy AutoPolicy
	// Weekly also pings every usable account (backups as SkipBackups says)
	// whose seven-day window is not running, in either scope.
	Weekly bool
}

func (o KeepAliveOptions) weeklyActive() bool { return o.Scope == KeepAliveScopeWeeklyActive }

// KeepAliveSlotView is one account in a keepalive pass.
type KeepAliveSlotView struct {
	Slot  int    `json:"slot"`
	Email string `json:"email"`
	Alias string `json:"alias,omitempty"`
	Role  string `json:"role"`
	// Known is false while the account's five-hour window is unknown.
	Known    bool      `json:"known"`
	Active   bool      `json:"active"`
	ResetsAt time.Time `json:"resetsAt,omitempty"`
	// NextStart is when the plan starts the account's next window.
	NextStart time.Time `json:"nextStart,omitempty"`
	Due       bool      `json:"due,omitempty"`
	// Attempted is set when this pass sent the prompt; Pinged when it was
	// answered.
	Attempted bool `json:"attempted,omitempty"`
	Pinged    bool `json:"pinged,omitempty"`
	// Started is set when usage confirmed the pinged window (the seven-day
	// one for a weekly ping).
	Started bool `json:"started,omitempty"`
	// DueReason says why a due account is pinged: KeepAliveDueFiveHour or
	// KeepAliveDueWeekly (a ping for both is a weekly ping).
	DueReason string `json:"dueReason,omitempty"`
	// WeeklyKnown is false while the seven-day window is unknown;
	// WeeklyActive and WeeklyResetsAt describe a running one.
	WeeklyKnown    bool      `json:"weeklyKnown,omitempty"`
	WeeklyActive   bool      `json:"weeklyActive,omitempty"`
	WeeklyResetsAt time.Time `json:"weeklyResetsAt,omitempty"`
	Skipped        string    `json:"skipped,omitempty"`
	LastPingAt     time.Time `json:"lastPingAt,omitempty"`
	Error          string    `json:"error,omitempty"`
}

// KeepAliveResult is the plan and what a pass did.
type KeepAliveResult struct {
	// Scope is set to KeepAliveScopeWeeklyActive for a weekly-active pass;
	// it is empty for the all scope.
	Scope string `json:"scope,omitempty"`
	// Target is the weekly-active account in the weekly-active scope; 0 when
	// no account qualifies (or in the all scope).
	Target int `json:"target,omitempty"`
	// Weekly is set when weekly pings are on.
	Weekly bool                `json:"weekly,omitempty"`
	Step   time.Duration       `json:"step"`
	Anchor time.Time           `json:"anchor,omitempty"`
	Idle   time.Duration       `json:"idle"`
	Slots  []KeepAliveSlotView `json:"slots"`
}

type keepAliveJob struct {
	slot  int
	token string
}

// KeepAliveOnce plans the window starts and pings every account whose
// planned start has come and whose window has run out. Disabled and dead
// accounts are left alone. The live account is pinged with the live access
// token and never refreshed; while that token is expired the account is
// skipped (Claude Code refreshes it on its next request). Pings run outside
// the store lock; their usage is fetched afterwards to confirm the window.
//
// In the weekly-active scope only the weekly-active account is planned for
// five-hour pings (see weeklyTarget); the others are listed with the reason
// they are left alone. With Weekly, an account whose seven-day window is not
// running is pinged as well, in either scope.
func (m *Manager) KeepAliveOnce(ctx context.Context, opts KeepAliveOptions) (KeepAliveResult, error) {
	if opts.Model == "" {
		opts.Model = DefaultKeepAliveModel
	}
	if !ValidKeepAliveScope(opts.Scope) {
		return KeepAliveResult{}, fmt.Errorf("unknown keepalive scope %q (use all or weekly-active)", opts.Scope)
	}
	result, jobs, state, err := m.planKeepAlive(ctx, opts)
	if err != nil || opts.DryRun || len(jobs) == 0 {
		return result, err
	}
	pinger := m.Pinger
	if pinger == nil {
		pinger = ExecPinger(m.Env)
	}
	outcome := map[int]error{}
	for _, job := range jobs {
		if ctx.Err() != nil {
			break
		}
		outcome[job.slot] = pinger(ctx, PingRequest{Token: job.token, Model: opts.Model, Home: m.Store.KeepAliveHome()})
	}
	unlock, err := m.lockStore(ctx)
	if err != nil {
		return result, err
	}
	defer unlock()
	accounts, err := m.Store.Load()
	if err != nil {
		return result, err
	}
	live, err := m.readLive()
	if err != nil {
		return result, err
	}
	var pinged []int
	for n, pingErr := range outcome {
		if pingErr == nil && accounts.Slot(n) != nil {
			pinged = append(pinged, n)
		}
	}
	sort.Ints(pinged)
	if len(pinged) > 0 {
		m.refreshUsage(ctx, accounts, live, pinged)
		if err := m.Store.Save(accounts); err != nil {
			return result, err
		}
	}
	now := m.now()
	for i := range result.Slots {
		view := &result.Slots[i]
		pingErr, tried := outcome[view.Slot]
		if !tried {
			continue
		}
		entry := state.slot(view.Slot)
		entry.LastPingAt = now
		view.LastPingAt = now
		view.Attempted = true
		if pingErr != nil {
			entry.failed(now, pingErr.Error())
			view.Error = entry.Error
			continue
		}
		view.Pinged = true
		weekly := view.DueReason == KeepAliveDueWeekly
		entry.Weekly = weekly
		slot := accounts.Slot(view.Slot)
		if slot == nil {
			continue
		}
		view.Known, view.Active, view.ResetsAt = windowState(*slot, now)
		view.WeeklyKnown, view.WeeklyActive, view.WeeklyResetsAt = weekState(*slot, now)
		if _, started := pingStarted(*slot, now, now, weekly); started {
			view.Started = true
			entry.Error, entry.Failures, entry.Unconfirmed, entry.HoldUntil = "", 0, false, now.Add(keepAliveSettle)
			if weekly {
				entry.WeeklyFailures, entry.WeeklyHoldUntil = 0, time.Time{}
			}
			continue
		}
		// The usage endpoint shows a fresh window only minutes later (or
		// could not be read): the window is judged once the hold has passed.
		entry.Error, entry.Unconfirmed, entry.HoldUntil = "", true, now.Add(keepAliveSettle)
	}
	if err := m.Store.SaveKeepAliveState(state); err != nil {
		return result, err
	}
	return result, nil
}

// planKeepAlive builds the plan under the store lock and collects the tokens
// of the accounts to ping (refreshing a stored login that is about to expire,
// as a usage fetch would). An account that looks due on usage older than
// keepAliveFresh is refetched first, so a window someone has started since is
// not pinged again, and the plan is rebuilt on the fresh data (see
// keepAliveStale for what the weekly-active scope and weekly pings refetch).
func (m *Manager) planKeepAlive(ctx context.Context, opts KeepAliveOptions) (KeepAliveResult, []keepAliveJob, KeepAliveState, error) {
	unlock, err := m.lockStore(ctx)
	if err != nil {
		return KeepAliveResult{}, nil, KeepAliveState{}, err
	}
	defer unlock()
	accounts, err := m.Store.Load()
	if err != nil {
		return KeepAliveResult{}, nil, KeepAliveState{}, err
	}
	live, err := m.readLive()
	if err != nil {
		return KeepAliveResult{}, nil, KeepAliveState{}, err
	}
	state, err := m.Store.LoadKeepAliveState()
	if err != nil {
		return KeepAliveResult{}, nil, KeepAliveState{}, err
	}
	autoState, err := m.Store.LoadAutoState()
	if err != nil {
		return KeepAliveResult{}, nil, KeepAliveState{}, err
	}
	opts.blocked = blockedSlots(accounts, autoState, m.now())
	result := buildKeepAlive(accounts, state, m.now(), opts)
	if !opts.DryRun {
		// The all scope refetches once. The weekly-active scope may pick
		// another target on the fresh data, which is then checked in turn; no
		// account is refetched twice, so this ends.
		refetched := map[int]bool{}
		for {
			stale := keepAliveStale(result, accounts, opts, m.now(), refetched)
			if len(stale) == 0 {
				break
			}
			m.refreshUsage(ctx, accounts, live, stale)
			if err := m.Store.Save(accounts); err != nil {
				return result, nil, state, err
			}
			result = buildKeepAlive(accounts, state, m.now(), opts)
			if !opts.weeklyActive() {
				break
			}
			for _, n := range stale {
				refetched[n] = true
			}
		}
	}
	if opts.DryRun {
		return result, nil, state, nil
	}
	if settleKeepAlive(&state, accounts, m.now()) {
		if err := m.Store.SaveKeepAliveState(state); err != nil {
			return result, nil, state, err
		}
		result = buildKeepAlive(accounts, state, m.now(), opts)
	}
	if !result.Anchor.IsZero() && !result.Anchor.Equal(state.Anchor) {
		state.Anchor = result.Anchor
		if err := m.Store.SaveKeepAliveState(state); err != nil {
			return result, nil, state, err
		}
	}
	now := m.now()
	current := live.liveSlot(accounts)
	var jobs []keepAliveJob
	changed := false
	for i := range result.Slots {
		view := &result.Slots[i]
		if !view.Due || view.Skipped != "" {
			continue
		}
		token, reason := m.keepAliveToken(ctx, accounts, accounts.Slot(view.Slot), current, live, now, &changed)
		if reason != "" {
			view.Skipped = reason
			continue
		}
		jobs = append(jobs, keepAliveJob{slot: view.Slot, token: token})
	}
	if changed {
		if err := m.Store.Save(accounts); err != nil {
			return result, nil, state, err
		}
	}
	return result, jobs, state, nil
}

// keepAliveStale lists the accounts whose usage a pass refetches before it
// pings (skipping those in done). An account that looks due is refetched once
// its usage is older than keepAliveFresh, so a window someone has started
// since is not pinged again; so is one whose five-hour window is unknown,
// except an account the weekly-active scope gives no five-hour pings. The
// seven-day window is needed for the weekly-active choice of target (of every
// account but the target) and for weekly pings (of every account): while it
// is unknown or past its reset the account is refetched, no more often than
// auto switching refetches before a choice (ListMaxAge). Known seven-day
// windows are used as stored, as auto switching uses them.
func keepAliveStale(result KeepAliveResult, accounts *Accounts, opts KeepAliveOptions, now time.Time, done map[int]bool) []int {
	var stale []int
	for _, view := range result.Slots {
		if done[view.Slot] || opts.SkipBackups && view.Role == RoleBackup {
			continue
		}
		slot := accounts.Slot(view.Slot)
		nonTarget := opts.weeklyActive() && view.Slot != result.Target
		fresh := view.Due && view.Skipped == "" || !view.Known && !nonTarget
		if fresh && slot.LastUsage.due(now, keepAliveFresh) {
			stale = append(stale, view.Slot)
			continue
		}
		if (opts.Weekly || nonTarget) && slotUsage(*slot).SevenDayResetAt(now).IsZero() && slot.LastUsage.due(now, ListMaxAge) {
			stale = append(stale, view.Slot)
		}
	}
	return stale
}

// weeklyTarget is the weekly-active scope's account: the one
// soonest-weekly-reset auto switching drains, with its five-hour state left
// out. It takes the switch strategy's own order, tier by tier: with a
// preferred account and AutoPolicy.PreferredYield set, the first normal
// account with seven-day room whose seven-day window resets within the yield
// (expiringTargets); then among usable preferred accounts with room under their seven-day limit
// (AutoPolicy.WeeklyLimitFor), the one whose seven-day window resets soonest
// (preferredTargets); when no preferred account has room, the same among the
// normal accounts (normalTargets); only when no normal account has room
// either, the first backup by priority (backupTargets), unless backups are
// skipped. An account whose seven-day window is unknown has no measured room
// and is not a candidate. 0 means no account qualifies.
func weeklyTarget(accounts *Accounts, opts KeepAliveOptions, now time.Time) int {
	// A blocked account is not where auto switching will be, so it is not
	// the weekly-active account either.
	accounts = withoutBlocked(accounts, opts.blocked, 0)
	policy := weeklyPolicy(opts)
	if hasPreferred(accounts) {
		if expiring := expiringTargets(accounts, policy, now); len(expiring) > 0 {
			return expiring[0].n
		}
	}
	if preferred := preferredTargets(accounts, 0, policy, now); len(preferred) > 0 {
		return preferred[0].n
	}
	if normals := normalTargets(accounts, 0, policy, now); len(normals) > 0 {
		return normals[0].n
	}
	if opts.SkipBackups {
		return 0
	}
	if backups := backupTargets(accounts, 0, policy, now); len(backups) > 0 {
		return backups[0].n
	}
	return 0
}

// weeklyPolicy is the options' policy as soonest-weekly-reset measuring the
// seven-day window alone.
func weeklyPolicy(opts KeepAliveOptions) AutoPolicy {
	policy := opts.Policy
	policy.Prefer, policy.sevenDayOnly = StrategySoonestWeeklyReset, true
	return policy
}

// weeklyActiveSkip is why the weekly-active scope gives a usable account no
// five-hour pings.
func weeklyActiveSkip(s Slot, opts KeepAliveOptions, now time.Time) string {
	policy := weeklyPolicy(opts)
	use, known := policy.use(s, now)
	switch {
	case !known:
		return "not the weekly-active account; seven-day window unknown"
	case use.room() <= 0:
		return fmt.Sprintf("not the weekly-active account; seven-day usage %.0f%% is at its %.0f%% limit", use.value, use.limit)
	default:
		return "not the weekly-active account"
	}
}

// buildKeepAlive plans the usable accounts' next windows at now and marks
// which are due for a ping.
func buildKeepAlive(accounts *Accounts, state KeepAliveState, now time.Time, opts KeepAliveOptions) KeepAliveResult {
	if opts.weeklyActive() {
		return buildWeeklyActiveKeepAlive(accounts, state, now, opts)
	}
	var members []keepMember
	for _, s := range accounts.Slots {
		if !s.Usable() || opts.SkipBackups && s.IsBackup() {
			continue
		}
		known, _, resetsAt := windowState(s, now)
		ready := now
		if !resetsAt.IsZero() {
			ready = resetsAt
		}
		members = append(members, keepMember{slot: s.Number, ready: ready, known: known, backup: s.IsBackup() && !opts.FlatStagger})
	}
	plan := planPhasesNear(members, state.Anchor)
	result := KeepAliveResult{Step: plan.step, Anchor: plan.anchor, Idle: plan.idle, Weekly: opts.Weekly}
	result.Slots = keepAliveViews(accounts, state, now, opts, plan.start, nil)
	return result
}

// buildWeeklyActiveKeepAlive is buildKeepAlive in the weekly-active scope.
// Only the target is planned, with no grid: its next window starts the moment
// it can, now when idle and at its reset while one runs. The grid anchor is
// left as it is, so the all scope resumes on its old grid.
func buildWeeklyActiveKeepAlive(accounts *Accounts, state KeepAliveState, now time.Time, opts KeepAliveOptions) KeepAliveResult {
	result := KeepAliveResult{Scope: KeepAliveScopeWeeklyActive, Target: weeklyTarget(accounts, opts, now), Weekly: opts.Weekly}
	start := map[int]time.Time{}
	if target := accounts.Slot(result.Target); target != nil {
		known, _, resetsAt := windowState(*target, now)
		switch {
		case !known:
		case resetsAt.IsZero():
			start[target.Number] = now
		default:
			start[target.Number] = resetsAt
		}
	}
	result.Slots = keepAliveViews(accounts, state, now, opts, start, func(s Slot) string {
		if s.Number == result.Target {
			return ""
		}
		return weeklyActiveSkip(s, opts, now)
	})
	return result
}

// keepAliveViews lists the usable accounts with their planned starts and
// marks which are due. leftOut, when set, gives the reason an account gets no
// five-hour pings in this scope ("" for one that does). With opts.Weekly an
// account whose seven-day window is known and not running is due as well,
// whatever its five-hour plan; while that window is unknown it is never
// pinged for it.
func keepAliveViews(accounts *Accounts, state KeepAliveState, now time.Time, opts KeepAliveOptions, start map[int]time.Time, leftOut func(Slot) string) []KeepAliveSlotView {
	var views []KeepAliveSlotView
	for _, s := range accounts.Slots {
		if !s.Usable() {
			continue
		}
		known, active, resetsAt := windowState(s, now)
		weekKnown, weekActive, weekResetsAt := weekState(s, now)
		past := state.peek(s.Number)
		view := KeepAliveSlotView{Slot: s.Number, Email: s.Email, Alias: s.Alias, Role: s.RoleName(), Known: known, Active: active, ResetsAt: resetsAt,
			NextStart: start[s.Number], LastPingAt: past.LastPingAt, Error: past.Error,
			WeeklyKnown: weekKnown, WeeklyActive: weekActive, WeeklyResetsAt: weekResetsAt}
		reason := ""
		if leftOut != nil {
			reason = leftOut(s)
		}
		if active && past.Error != "" && !past.LastPingAt.After(resetsAt.Add(-KeepAlivePeriod)) {
			// A failure from before the running window started is history,
			// not the account's state.
			view.Error = ""
		}
		fiveDue := false
		switch {
		case opts.SkipBackups && s.IsBackup():
			view.Skipped = "backup account; keepalive for backups is off"
		case reason != "":
			view.Skipped = reason
		case !known:
			view.Skipped = "five-hour window unknown until its usage is fetched"
		case active:
		case view.NextStart.After(now.Add(keepAliveSlack)):
		default:
			fiveDue = true
		}
		weekDue := opts.Weekly && weekKnown && !weekActive && !(opts.SkipBackups && s.IsBackup())
		// HoldUntil holds every ping; WeeklyHoldUntil holds weekly pings
		// only, so a due five-hour ping goes through a weekly backoff (as a
		// five-hour ping).
		fiveHeld := now.Before(past.HoldUntil)
		weekHeld := fiveHeld || now.Before(past.WeeklyHoldUntil)
		hold := past.HoldUntil
		switch {
		case weekDue && !weekHeld:
			view.DueReason = KeepAliveDueWeekly
		case fiveDue && !fiveHeld:
			view.DueReason = KeepAliveDueFiveHour
		case weekDue:
			view.DueReason = KeepAliveDueWeekly
			if past.WeeklyHoldUntil.After(hold) {
				hold = past.WeeklyHoldUntil
			}
		case fiveDue:
			view.DueReason = KeepAliveDueFiveHour
		default:
			views = append(views, view)
			continue
		}
		view.Due, view.Skipped = true, ""
		if now.Before(hold) {
			view.Skipped = "held until " + hold.Format(time.RFC3339)
		}
		views = append(views, view)
	}
	return views
}

// keepAliveToken returns the access token to ping a slot with, or why it
// cannot be pinged now.
func (m *Manager) keepAliveToken(ctx context.Context, accounts *Accounts, s, current *Slot, live *liveLogin, now time.Time, changed *bool) (string, string) {
	if current != nil && current.Number == s.Number {
		if live.parsed == nil {
			return "", "the live login has no readable token"
		}
		tokens := live.parsed.Tokens()
		if tokens.AccessToken == "" || expiresWithin(tokens, now, time.Minute) {
			return "", "the live login's token has expired; Claude Code refreshes it on its next request"
		}
		return tokens.AccessToken, ""
	}
	creds, err := m.Store.ReadCredentials(s.Number)
	if err != nil {
		return "", "stored login unreadable"
	}
	tokens := creds.Tokens()
	if expiresWithin(tokens, now, refreshMargin) {
		if live.ownsLineage(creds) {
			return "", "the stored login is the live one; only Claude Code refreshes it"
		}
		if live.unattributed() {
			return "", "the live login has no readable account identity; refresh waits a pass"
		}
		slot := accounts.Slot(s.Number)
		rotated, err := m.refreshStored(ctx, slot, creds, "keepalive")
		*changed = true
		if err != nil {
			slot.LastUsage = recordUsage(slot.LastUsage, now, nil, err)
			return "", "login refresh failed"
		}
		tokens = rotated
	}
	return tokens.AccessToken, ""
}
