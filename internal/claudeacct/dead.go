package claudeacct

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"time"
)

// Dead reasons bp records for a login it saw die while it was live, next to
// the refresh error kinds (invalid_grant, no_refresh_token) refreshStored
// records for a stored login.
const (
	// DeadLoginCleared: the live credentials file of the active account has
	// no refresh token. Claude Code empties the tokens on disk when its own
	// refresh is rejected (invalid_grant), so every agent on the default
	// login answers "Login expired · Please run /login".
	DeadLoginCleared = "login-cleared"
	// DeadLoggedOut: the active account's identity is in the global config
	// but the credentials file is gone.
	DeadLoggedOut = "logged-out"
	// DeadUsageUnauthorized: the usage endpoint refused the live access
	// token (HTTP 401) on consecutive fetches, or on a credential check
	// called because agents report an expired login.
	DeadUsageUnauthorized = "usage-401"
)

// deadUsageFailures is how many consecutive HTTP 401 answers to the active
// account's usage fetch mark its login dead. Claude Code refreshes its token
// on a 401 of its own, so a second refusal of the token it then holds is no
// longer a race with that refresh.
const deadUsageFailures = 2

// endpointCheckAge is how recent another account's successful usage fetch
// must be for the active account's 401s to count as its own: when the usage
// endpoint refuses everyone, the fault is not the active login, and treating
// it as dead would walk auto switching through every account.
const endpointCheckAge = 2 * time.Hour

// activeDeadReason is why the live login of the active slot can no longer
// work, or "" while it can (as far as bp can tell without refreshing it).
// Transient failures (network, timeouts, 429, 5xx, an unreadable file that
// may be mid-write) never count.
func activeDeadReason(accounts *Accounts, slot *Slot, live *liveLogin, now time.Time) string {
	if slot == nil {
		return ""
	}
	if slot.Dead {
		if slot.DeadReason != "" {
			return slot.DeadReason
		}
		return "dead"
	}
	switch {
	case live.parsed != nil && live.parsed.Tokens().RefreshToken == "":
		return DeadLoginCleared
	case live.parsed == nil && !live.creds.exists:
		return DeadLoggedOut
	}
	if c := slot.LastUsage; c != nil && c.Unauthorized >= deadUsageFailures && endpointAccepts(accounts, slot.Number, now) {
		return DeadUsageUnauthorized
	}
	return ""
}

// endpointAccepts reports whether the usage endpoint recently answered some
// account other than skip.
func endpointAccepts(accounts *Accounts, skip int, now time.Time) bool {
	for _, s := range accounts.Slots {
		c := s.LastUsage
		if s.Number == skip || c == nil || c.FetchedAt.IsZero() {
			continue
		}
		if !c.FetchedAt.Before(c.AttemptAt) && now.Sub(c.FetchedAt) < endpointCheckAge {
			return true
		}
	}
	return false
}

// markDead records reason on slot; it reports whether anything changed.
func markDead(slot *Slot, reason string) bool {
	if slot == nil || reason == "" || slot.Dead && slot.DeadReason != "" {
		return false
	}
	slot.Dead, slot.DeadReason = true, reason
	return true
}

// DeadReasonText explains a dead reason for people.
func DeadReasonText(reason string) string {
	switch reason {
	case DeadLoginCleared:
		return "Claude Code cleared the login after its token refresh was rejected"
	case DeadLoggedOut:
		return "the Claude Code credentials file is gone"
	case DeadUsageUnauthorized:
		return "the usage endpoint rejects its access token (HTTP 401)"
	case "invalid_grant":
		return "its refresh token was rejected (invalid_grant)"
	case "no_refresh_token":
		return "the stored login has no refresh token"
	case "", "dead":
		return "its login is dead"
	}
	return reason
}

// overLimit is the utilization a dead active account is decided with: far
// over any limit, so every account with room ranks above it and no
// hysteresis can keep it.
const overLimit = 1000.0

// decideDeadActive is Decide for an active account whose login is dead. The
// account can serve nobody, so thresholds and the cooldown do not apply: the
// existing ordering (roles, preferred, soonest reset or most room) picks the
// best usable account as if the active one were used up. When no account has
// room under its limit, the usable account with the most room is still better
// than a dead one. Only when no other account is usable at all is the answer
// no-target.
func decideDeadActive(accounts *Accounts, active int, reason string, state AutoState, policy AutoPolicy, now time.Time) Decision {
	view := &Accounts{Version: accounts.Version, Active: accounts.Active, Slots: append([]Slot(nil), accounts.Slots...)}
	current := view.Slot(active)
	reset := now.Add(KeepAlivePeriod)
	current.LastUsage = &UsageCache{Usage: &Usage{FiveHour: &Window{overLimit, reset}, SevenDay: &Window{overLimit, reset}}, FetchedAt: now}
	free := state
	free.LastSwitchAt, free.CooldownUntil = time.Time{}, time.Time{}
	d := Decide(view, active, free, policy, now)
	if d.Action == AutoSwitch && d.candidates == nil {
		d.candidates = candidatesFor(view, d, policy, now)
	}
	d.ActiveMax, d.ActiveLimit, d.ActiveWindow, d.DeadReason = 0, 0, "", reason
	why := "active account's login is dead (" + DeadReasonText(reason) + ")"
	fallback := leastUsed(accounts, active, policy, now)
	if d.Action == AutoSwitch {
		// Should every ranked target fail to activate, any usable account
		// still beats the dead one.
		for _, n := range fallback {
			if !slices.Contains(d.candidates, n) {
				d.candidates = append(d.candidates, n)
			}
		}
		d.Reason = fmt.Sprintf("%s; switching at once to slot %d at %s", why, d.To, d.TargetUsage())
		return d
	}
	if len(fallback) == 0 {
		d.Action, d.To, d.candidates = AutoNoTarget, 0, nil
		d.Reason = why + " and no other stored account is usable; log in again (claude /login, then bp account add --slot " + strconv.Itoa(active) + ")"
		return d
	}
	d.Action, d.candidates = AutoSwitch, fallback
	d.To, d.TargetMax, d.TargetWindow = fallback[0], 0, ""
	if target := accounts.Slot(fallback[0]); target != nil {
		if use, ok := policy.use(*target, now); ok {
			d.TargetMax, d.TargetWindow = use.value, use.windowName()
		}
	}
	d.Reason = fmt.Sprintf("%s and every usable account is at its limit; switching at once to slot %d, the one with the most room", why, d.To)
	return d
}

// leastUsed lists the usable accounts other than from, most room first and
// accounts without known usage last, whatever their limits.
func leastUsed(accounts *Accounts, from int, policy AutoPolicy, now time.Time) []int {
	type ranked struct {
		n     int
		room  float64
		known bool
	}
	var list []ranked
	for _, s := range accounts.Slots {
		if s.Number == from || !s.Usable() {
			continue
		}
		room, known := policy.room(s, now)
		list = append(list, ranked{s.Number, room, known})
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].known != list[j].known {
			return list[i].known
		}
		return list[i].room > list[j].room
	})
	out := make([]int, 0, len(list))
	for _, r := range list {
		out = append(out, r.n)
	}
	return out
}

// DeathNotice is a stored account whose login died since the last notices.
type DeathNotice struct {
	Slot Slot `json:"slot"`
	// Active is set when the dead account is still the live login.
	Active bool `json:"active"`
	// Known is set for an account that was already dead when the notices
	// started (the first call on a store): it is recorded without an alert,
	// so turning the notices on does not alarm about old, known deaths.
	Known bool `json:"known,omitempty"`
}

// DeathNotices returns each stored account that is dead and has not been
// reported yet, and records it in auto-state so it is reported once per
// death, across daemon restarts. An account that comes back (a new login,
// bp account add) is forgotten, so its next death is reported again. The
// first call on a store records the accounts already dead as known, except
// the live one: a dead live login is reported even then.
//
// With dryRun it returns what it would report and records nothing.
func (m *Manager) DeathNotices(ctx context.Context, dryRun bool) ([]DeathNotice, error) {
	unlock, err := m.lockStore(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	accounts, err := m.Store.Load()
	if err != nil {
		return nil, err
	}
	live, err := m.readLive()
	if err != nil {
		return nil, err
	}
	state, err := m.Store.LoadAutoState()
	if err != nil {
		return nil, err
	}
	active := 0
	if current := live.liveSlot(accounts); current != nil {
		active = current.Number
	}
	now := m.now().UTC()
	changed := false
	first := state.DeadNoticesSince.IsZero()
	if first {
		state.DeadNoticesSince, changed = now, true
	}
	if state.DeadNoticed == nil {
		state.DeadNoticed = map[string]time.Time{}
	}
	var notices []DeathNotice
	for _, s := range accounts.Slots {
		key := strconv.Itoa(s.Number)
		if !s.Dead {
			if _, ok := state.DeadNoticed[key]; ok {
				delete(state.DeadNoticed, key)
				changed = true
			}
			continue
		}
		if _, ok := state.DeadNoticed[key]; ok {
			continue
		}
		state.DeadNoticed[key], changed = now, true
		notices = append(notices, DeathNotice{Slot: s, Active: s.Number == active, Known: first && s.Number != active})
	}
	for key := range state.DeadNoticed {
		if n, err := strconv.Atoi(key); err != nil || accounts.Slot(n) == nil {
			delete(state.DeadNoticed, key)
			changed = true
		}
	}
	if len(state.DeadNoticed) == 0 {
		state.DeadNoticed = nil
	}
	if changed && !dryRun {
		if err := m.Store.SaveAutoState(state); err != nil {
			return notices, err
		}
	}
	return notices, nil
}

// CredentialCheck is the outcome of CheckActive.
type CredentialCheck struct {
	// Slot is the active slot; 0 when the live login is not a stored account.
	Slot int `json:"slot,omitempty"`
	// Dead is set when the check found (and recorded) a dead login.
	Dead   bool   `json:"dead,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Healthy is set when the usage endpoint accepted the live token.
	Healthy bool `json:"healthy,omitempty"`
	// Detail says why the check could not decide (neither Dead nor Healthy).
	Detail string `json:"detail,omitempty"`
}

// CheckActive checks the active account's login now, without waiting for its
// usage to be due: the live credentials file first, then one usage fetch with
// the live access token. A dead login is recorded on the slot.
//
// It never refreshes the live login. Claude Code owns that token lineage and
// rotates the refresh token on every refresh; a second client refreshing it
// would leave Claude Code's copy dead, the failure this check looks for.
func (m *Manager) CheckActive(ctx context.Context) (CredentialCheck, error) {
	unlock, err := m.lockStore(ctx)
	if err != nil {
		return CredentialCheck{}, err
	}
	defer unlock()
	accounts, err := m.Store.Load()
	if err != nil {
		return CredentialCheck{}, err
	}
	live, err := m.readLive()
	if err != nil {
		return CredentialCheck{}, err
	}
	current := live.liveSlot(accounts)
	if current == nil {
		return CredentialCheck{Detail: "the live Claude login is not a stored account"}, nil
	}
	check := CredentialCheck{Slot: current.Number}
	if reason := activeDeadReason(accounts, current, live, m.now()); reason != "" {
		check.Dead, check.Reason = true, reason
		if markDead(current, reason) {
			return check, m.Store.Save(accounts)
		}
		return check, nil
	}
	if live.parsed == nil {
		check.Detail = "the live credentials file is unreadable"
		return check, nil
	}
	tokens := live.parsed.Tokens()
	now := m.now()
	if tokens.AccessToken == "" || expiredAt(tokens, now) {
		check.Detail = "the live access token has expired and Claude Code has not refreshed it; bp never refreshes the live login"
		return check, nil
	}
	timeout := m.UsageTimeout
	if timeout <= 0 {
		timeout = defaultUsageTimeout
	}
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	usage, fetchErr := m.client().FetchUsage(fetchCtx, tokens.AccessToken)
	cancel()
	current.LastUsage = recordUsage(current.LastUsage, m.now(), usage, fetchErr)
	var usageErr *UsageError
	switch {
	case fetchErr == nil:
		check.Healthy = true
	case errors.As(fetchErr, &usageErr) && usageErr.Kind == "http-401" && endpointAccepts(accounts, current.Number, now):
		check.Dead, check.Reason = true, DeadUsageUnauthorized
		markDead(current, DeadUsageUnauthorized)
	default:
		check.Detail = "the usage check failed: " + fetchErr.Error()
	}
	return check, m.Store.Save(accounts)
}

// LiveLoginChangedAt is when the live credentials file last changed (a
// switch, a login, or Claude Code storing a refreshed token); zero when it
// does not exist.
func (m *Manager) LiveLoginChangedAt() (time.Time, error) {
	paths, err := m.Env.Paths()
	if err != nil {
		return time.Time{}, err
	}
	info, err := os.Stat(paths.CredentialsFile())
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}
