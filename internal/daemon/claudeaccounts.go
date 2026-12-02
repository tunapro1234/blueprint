package daemon

import (
	"context"
	"fmt"
	"log"
	"runtime"
	"strconv"
	"strings"
	"time"

	"blueprint/internal/book"
	"blueprint/internal/claudeacct"
	"blueprint/internal/config"
	"blueprint/internal/ntfy"
	bptmux "blueprint/internal/tmux"
)

const (
	claudeAccountJob = "claude-account-auto"
	// claudeAccountTick is the pass interval; each pass polls at most one
	// account, so usage is fetched at most once a minute.
	claudeAccountTick = time.Minute
	// claudeAccountQuietLog bounds how often a persisting condition (every
	// account exhausted, the same error) is logged again.
	claudeAccountQuietLog = time.Hour
	// claudeAccountDeadLog is how often a dead active login that bp cannot
	// switch away from is logged again: louder than exhaustion, because
	// every agent on it is down.
	claudeAccountDeadLog = 10 * time.Minute
	// loginPaneSweep is how often Claude panes are read for the "Login
	// expired" reply, and loginPaneThreshold how many panes on the default
	// login must show it, on two sweeps in a row, before the active login is
	// checked out of turn.
	loginPaneSweep     = 5 * time.Minute
	loginPaneThreshold = 2
)

// claudeAccountAuto runs the bp account auto decision and the keepalive pass
// once per tick. It holds the memory that keeps the daemon log quiet: one
// line per switch and per keepalive ping, one line per hour while every
// account is exhausted or the same error repeats.
type claudeAccountAuto struct {
	manager    *claudeacct.Manager
	options    claudeacct.AutoOptions
	autoSwitch bool
	keepAlive  *claudeacct.KeepAliveOptions
	log        *log.Logger
	notify     func(context.Context, string) error
	now        func() time.Time
	// alarm reports a dead login to the coordinator (Service.alarm); nil
	// leaves it to the log and the notification.
	alarm func(job, message string)
	// loginPanes lists the Claude panes on the default login whose latest
	// reply is "Login expired"; nil turns the pane signal off.
	loginPanes func(context.Context) ([]string, error)

	exhaustedAt time.Time
	deadAt      time.Time
	// pausedUntil is the end of the auto-switch pause the log last
	// announced, so a pause is logged when it starts and when it ends.
	pausedUntil time.Time
	// switchedAway is the dead-login switch of this pass (from slot ->
	// to slot), for the death notice that follows it.
	switchedAway map[int]claudeacct.Slot
	panes        loginPaneTracker
	panesAt      time.Time
	lastError    string
	errorAt      time.Time
	// keepErrors remembers when each account's keepalive error was logged.
	keepErrors map[int]quietError
}

type quietError struct {
	text string
	at   time.Time
}

func newClaudeAccountAuto(cfg config.Config, logger *log.Logger) *claudeAccountAuto {
	accounts := cfg.ClaudeAccounts
	auto := &claudeAccountAuto{
		manager: &claudeacct.Manager{
			Store:  claudeacct.NewStore(cfg.StateDir),
			Env:    claudeacct.OSEnv(),
			Client: &claudeacct.Client{},
		},
		options: claudeacct.AutoOptions{
			Policy: claudeacct.AutoPolicy{
				Threshold:       float64(accounts.Threshold),
				WeeklyThreshold: float64(accounts.WeeklyThreshold),
				Cooldown:        time.Duration(accounts.CooldownMinutes) * time.Minute,
				Limits:          accounts.LimitPercents(),
				Prefer:          accounts.SwitchPrefer,
				BackupOrder:     accounts.Backup.SwitchOrder,
				PreferredYield:  accounts.PreferredYield(),
			},
			PollEvery: time.Duration(accounts.PollMinutes) * time.Minute,
			MaxPolls:  1,
		},
		autoSwitch: accounts.AutoSwitch,
		log:        logger,
		notify:     func(ctx context.Context, text string) error { return ntfy.Send(ctx, cfg.Ntfy, text) },
		now:        time.Now,
		keepErrors: map[int]quietError{},
	}
	if logger != nil {
		// Token refreshes, copy-backs and attribution changes are logged as
		// account lines, so a dead login can be traced to what spent it.
		auto.manager.Log = func(format string, args ...any) {
			logger.Printf(claudeAccountJob+": "+format, args...)
		}
	}
	if accounts.KeepAlive {
		auto.keepAlive = &claudeacct.KeepAliveOptions{Model: accounts.KeepAliveModel,
			SkipBackups: !accounts.Backup.KeepAliveBackups, FlatStagger: accounts.Backup.Stagger == "flat",
			Scope: accounts.KeepAliveScope, Policy: auto.options.Policy, Weekly: accounts.KeepAliveWeekly}
	}
	return auto
}

// startClaudeAccountAuto starts the opt-in auto-switch and keepalive job.
func (s *Service) startClaudeAccountAuto(ctx context.Context) {
	if !s.config.ClaudeAccounts.AutoSwitch && !s.config.ClaudeAccounts.KeepAlive {
		return
	}
	if runtime.GOOS == "darwin" {
		s.log.Printf("%s: disabled on macOS (Claude Code keeps its login in the Keychain)", claudeAccountJob)
		return
	}
	auto := newClaudeAccountAuto(s.config, s.log)
	auto.alarm = s.alarm
	if s.config.ClaudeAccounts.AutoSwitch && s.tmux != nil {
		auto.loginPanes = s.defaultLoginExpiredPanes
	}
	s.startLoop(ctx, claudeAccountJob, claudeAccountTick, claudeAccountTick, func(run context.Context, interval time.Duration) {
		started := time.Now()
		err := auto.pass(run)
		state := JobState{LastRun: started.Format(time.RFC3339), Status: "ok", NextRun: started.Add(interval).Format(time.RFC3339), Duration: time.Since(started).Round(time.Millisecond).String()}
		if err != nil {
			state.Status, state.Error = "failed", err.Error()
		}
		if run.Err() != nil {
			state.Status, state.Error = "stopped", ""
		}
		s.setState(claudeAccountJob, state)
	})
}

// pass runs one auto check (or, without auto switching, one usage poll) and
// then the keepalive pass.
func (c *claudeAccountAuto) pass(ctx context.Context) error {
	var err error
	c.switchedAway = nil
	if c.autoSwitch {
		err = c.switchPass(ctx)
		if err == nil && ctx.Err() == nil {
			err = c.loginPanePass(ctx)
		}
	} else {
		_, err = c.manager.PollOnce(ctx, c.options.PollEvery, c.options.MaxPolls)
		err = c.quiet(ctx, err)
	}
	if c.autoSwitch && ctx.Err() == nil {
		c.deathPass(ctx)
	}
	if c.keepAlive == nil || ctx.Err() != nil {
		return err
	}
	if keepErr := c.keepAlivePass(ctx); keepErr != nil && err == nil {
		err = keepErr
	}
	return err
}

// quiet logs an error unless the same one was logged within the hour.
func (c *claudeAccountAuto) quiet(ctx context.Context, err error) error {
	if err == nil {
		c.lastError = ""
		return nil
	}
	now := c.now()
	if ctx.Err() == nil && (err.Error() != c.lastError || now.Sub(c.errorAt) >= claudeAccountQuietLog) {
		c.log.Printf("%s: %v", claudeAccountJob, err)
		c.lastError, c.errorAt = err.Error(), now
	}
	return err
}

// keepAlivePass pings the accounts whose window start has come (or whose
// seven-day window is not running, with weekly pings on) and
// logs each ping and, at most hourly, each account's repeating error.
func (c *claudeAccountAuto) keepAlivePass(ctx context.Context) error {
	result, err := c.manager.KeepAliveOnce(ctx, *c.keepAlive)
	if err != nil {
		if ctx.Err() == nil {
			c.log.Printf("%s: keepalive: %v", claudeAccountJob, err)
		}
		return err
	}
	now := c.now()
	for _, view := range result.Slots {
		name := fmt.Sprintf("slot %d (%s)", view.Slot, view.Email)
		switch {
		case view.Pinged && view.Started && view.DueReason == claudeacct.KeepAliveDueWeekly:
			c.log.Printf("%s: keepalive started the seven-day window of %s; it resets at %s", claudeAccountJob, name, view.WeeklyResetsAt.Local().Format("Mon 15:04"))
			delete(c.keepErrors, view.Slot)
		case view.Pinged && view.Started:
			c.log.Printf("%s: keepalive started the five-hour window of %s; it resets at %s", claudeAccountJob, name, view.ResetsAt.Local().Format("15:04"))
			delete(c.keepErrors, view.Slot)
		case view.Pinged:
			c.log.Printf("%s: keepalive pinged %s; usage has not confirmed the window yet", claudeAccountJob, name)
		case view.Attempted && view.Error != "":
			last := c.keepErrors[view.Slot]
			if view.Error != last.text || now.Sub(last.at) >= claudeAccountQuietLog {
				c.log.Printf("%s: keepalive for %s failed: %s", claudeAccountJob, name, view.Error)
				c.keepErrors[view.Slot] = quietError{view.Error, now}
			}
		}
	}
	return nil
}

// switchPass runs one auto check and logs/notifies its outcome.
func (c *claudeAccountAuto) switchPass(ctx context.Context) error {
	result, err := c.manager.AutoOnce(ctx, c.options)
	now := c.now()
	if err != nil {
		if ctx.Err() == nil && (err.Error() != c.lastError || now.Sub(c.errorAt) >= claudeAccountQuietLog) {
			c.log.Printf("%s: %v", claudeAccountJob, err)
			c.lastError, c.errorAt = err.Error(), now
		}
		return err
	}
	c.lastError = ""
	d := result.Decision
	c.notePause(d)
	switch d.Action {
	case claudeacct.AutoSwitch:
		c.exhaustedAt, c.deadAt = time.Time{}, time.Time{}
		if result.Switched == nil {
			return nil
		}
		message := switchMessage(d, result.Switched.To)
		if d.DeadReason != "" {
			if c.switchedAway == nil {
				c.switchedAway = map[int]claudeacct.Slot{}
			}
			c.switchedAway[d.From] = result.Switched.To
			if result.Switched.KeptStored {
				message += "; the cleared live login was not copied over slot " + strconv.Itoa(d.From) + "'s stored login"
			}
		}
		c.log.Printf("%s: %s", claudeAccountJob, message)
		if err := c.notify(ctx, message); err != nil {
			c.log.Printf("%s: notification failed: %v", claudeAccountJob, err)
		}
	case claudeacct.AutoNoTarget:
		if d.DeadReason != "" {
			if c.deadAt.IsZero() || now.Sub(c.deadAt) >= claudeAccountDeadLog {
				c.log.Printf("%s: ACTIVE CLAUDE LOGIN IS DEAD and there is nothing to switch to, staying on slot %d: %s", claudeAccountJob, d.From, d.Reason)
				c.deadAt = now
			}
			return nil
		}
		if c.exhaustedAt.IsZero() || now.Sub(c.exhaustedAt) >= claudeAccountQuietLog {
			c.log.Printf("%s: no viable Claude account to switch to, staying on slot %d: %s", claudeAccountJob, d.From, d.Reason)
			c.exhaustedAt = now
		}
	default:
		c.exhaustedAt = time.Time{}
	}
	return nil
}

// notePause logs a pause of auto switching once when the daemon first sees
// it (or a new end time) and once when switching is back.
func (c *claudeAccountAuto) notePause(d claudeacct.Decision) {
	switch {
	case !d.PausedUntil.IsZero() && !d.PausedUntil.Equal(c.pausedUntil):
		c.log.Printf("%s: auto switching paused until %s (bp account auto pause); a dead active login still switches", claudeAccountJob, d.PausedUntil.Local().Format("2006-01-02 15:04"))
		c.pausedUntil = d.PausedUntil
	case d.PausedUntil.IsZero() && d.DeadReason == "" && !c.pausedUntil.IsZero():
		c.log.Printf("%s: auto switching resumed", claudeAccountJob)
		c.pausedUntil = time.Time{}
	}
}

// switchMessage is the log line and notification of an auto switch. Its shape
// ("switched from slot A (...) to slot B (...)") is parsed by log readers; the
// usages name their window only when an account's five-hour and seven-day
// limits differ.
func switchMessage(d claudeacct.Decision, to claudeacct.Slot) string {
	if d.DeadReason != "" {
		return fmt.Sprintf("Claude account switched from slot %d (login dead: %s) to slot %d (%s, %s); running Claude agents pick it up on their next request",
			d.From, d.DeadReason, to.Number, to.Email, d.TargetUsage())
	}
	return fmt.Sprintf("Claude account switched from slot %d (%s) to slot %d (%s, %s); running Claude agents pick it up on their next request",
		d.From, d.ActiveUsage(), to.Number, to.Email, d.TargetUsage())
}

// keepaliveAccount puts the coordinator back on its bound Claude account. A
// binding that cannot be honoured (no profile login yet) is logged and the
// coordinator comes back on the default login: being up matters more than
// which account pays for it.
func (s *Service) keepaliveAccount(fleet book.Fleet, name string, opts *bptmux.OpenOptions) {
	opts.ClaudeAccount, opts.ClaudeConfigDir = "", ""
	if opts.Codex || opts.Hermes || opts.OpenCode || opts.User != "" {
		return // an agent run as another user has that user's own login
	}
	binding, _ := fleet.EffectiveClaudeAccount(name)
	if binding == "" || s.config.StateDir == "" {
		return
	}
	manager := &claudeacct.Manager{Store: claudeacct.NewStore(s.config.StateDir), Env: claudeacct.OSEnv()}
	dir, slot, err := manager.LaunchDir(binding)
	if err != nil {
		s.log.Printf("keepalive: %s is bound to Claude account %s but relaunches on the default login: %v", name, binding, err)
		return
	}
	opts.ClaudeAccount, opts.ClaudeConfigDir = slot.Email, dir
}

// deathPass reports each stored account whose login died, once per death
// (the record survives restarts; see Manager.DeathNotices). Accounts already
// dead when the notices first ran are logged once and not alarmed about.
func (c *claudeAccountAuto) deathPass(ctx context.Context) {
	notices, err := c.manager.DeathNotices(ctx, false)
	if err != nil {
		if ctx.Err() == nil {
			c.log.Printf("%s: death notices: %v", claudeAccountJob, err)
		}
	}
	for _, notice := range notices {
		if notice.Known {
			c.log.Printf("%s: %s was already dead (%s) when death alerts started; not alerting about it", claudeAccountJob, slotName(notice.Slot), notice.Slot.DeadReason)
			continue
		}
		message := deathMessage(notice, c.switchedAway[notice.Slot.Number], c.autoSwitch)
		if c.alarm != nil {
			c.alarm(claudeAccountJob, message)
		} else {
			c.log.Print(message)
		}
		if err := c.notify(ctx, message); err != nil {
			c.log.Printf("%s: notification failed: %v", claudeAccountJob, err)
		}
	}
}

func slotName(s claudeacct.Slot) string {
	name := fmt.Sprintf("slot %d", s.Number)
	if s.Alias != "" {
		name += " [" + s.Alias + "]"
	}
	return name + " (" + s.Email + ")"
}

// deathMessage is the alert for one dead login: which account, why, whether
// bp switched away from it, and how to bring it back.
func deathMessage(notice claudeacct.DeathNotice, to claudeacct.Slot, autoSwitch bool) string {
	s := notice.Slot
	var b strings.Builder
	fmt.Fprintf(&b, "%s: Claude account %s login is dead: %s.", claudeAccountJob, slotName(s), claudeacct.DeadReasonText(s.DeadReason))
	switch {
	case to.Number != 0:
		fmt.Fprintf(&b, " bp switched the default login away from it to %s.", slotName(to))
	case notice.Active && autoSwitch:
		b.WriteString(" It is STILL THE ACTIVE LOGIN: bp found no usable account to switch to, so agents on the default login get \"Login expired\" until it is fixed.")
	case notice.Active:
		b.WriteString(" It is STILL THE ACTIVE LOGIN and auto switching is off: switch with bp account switch, or agents on the default login keep getting \"Login expired\".")
	default:
		b.WriteString(" It is not the active login; auto switching skips it.")
	}
	fmt.Fprintf(&b, " To bring it back: run claude /login as that account, then bp account add --slot %d.", s.Number)
	return b.String()
}

// loginPanePass reads the Claude panes on the default login every
// loginPaneSweep. When loginPaneThreshold or more of them reply "Login
// expired" on two sweeps in a row, the active login is checked at once: a
// dead one is switched away from now; a healthy (or undecidable) one is
// alarmed about once, as the panes and the credentials disagree.
func (c *claudeAccountAuto) loginPanePass(ctx context.Context) error {
	if c.loginPanes == nil {
		return nil
	}
	now := c.now()
	if !c.panesAt.IsZero() && now.Sub(c.panesAt) < loginPaneSweep {
		return nil
	}
	c.panesAt = now
	expired, err := c.loginPanes(ctx)
	if err != nil {
		return nil // the next sweep tries again; tmux errors are not the account's
	}
	changed, err := c.manager.LiveLoginChangedAt()
	if err != nil {
		return nil
	}
	count, trigger := c.panes.observe(expired, changed, now)
	if !trigger {
		return nil
	}
	check, err := c.manager.CheckActive(ctx)
	if err != nil {
		return c.quiet(ctx, err)
	}
	shown := strings.Join(firstN(expired, 5), ", ")
	switch {
	case check.Dead:
		c.log.Printf("%s: %d agents on the default login reply \"Login expired\" (%s); slot %d's login is dead (%s), switching now", claudeAccountJob, count, shown, check.Slot, check.Reason)
		return c.switchPass(ctx)
	case check.Healthy:
		c.alarmOnce(fmt.Sprintf("%s: %d agents on the default login reply \"Login expired\" (%s), but the active Claude login (slot %d) answers normally; check those agents (a /login in them, or a restart) - bp will not alarm again until they recover", claudeAccountJob, count, shown, check.Slot))
	default:
		c.alarmOnce(fmt.Sprintf("%s: %d agents on the default login reply \"Login expired\" (%s), and bp could not confirm the active login (slot %d): %s - bp will not alarm again until they recover", claudeAccountJob, count, shown, check.Slot, check.Detail))
	}
	return nil
}

func (c *claudeAccountAuto) alarmOnce(message string) {
	if c.alarm != nil {
		c.alarm(claudeAccountJob, message)
		return
	}
	c.log.Print(message)
}

func firstN(list []string, n int) []string {
	if len(list) > n {
		return append(append([]string(nil), list[:n]...), "...")
	}
	return list
}

// loginPaneTracker is the memory of the pane signal. A pane counts from the
// sweep its "Login expired" reply was first seen, and only while that is
// after the live login last changed: replies left on screen from before a
// switch or a new login are history, not news. Panes already showing the
// reply on the first sweep after a start are treated as history too.
type loginPaneTracker struct {
	started bool
	seen    map[string]time.Time
	streak  int
	fired   bool
}

// observe records one sweep; it returns how many panes count and whether the
// signal fires (count at or over loginPaneThreshold on two sweeps in a row,
// once until the count falls below it).
func (t *loginPaneTracker) observe(expired []string, loginChanged, now time.Time) (int, bool) {
	if t.seen == nil {
		t.seen = map[string]time.Time{}
	}
	current := make(map[string]bool, len(expired))
	for _, pane := range expired {
		current[pane] = true
		if _, ok := t.seen[pane]; !ok {
			first := now
			if !t.started {
				first = time.Time{}
			}
			t.seen[pane] = first
		}
	}
	for pane := range t.seen {
		if !current[pane] {
			delete(t.seen, pane)
		}
	}
	t.started = true
	count := 0
	for _, first := range t.seen {
		if !first.IsZero() && !first.Before(loginChanged) {
			count++
		}
	}
	if count < loginPaneThreshold {
		t.streak, t.fired = 0, false
		return count, false
	}
	t.streak++
	if t.streak < 2 || t.fired {
		return count, false
	}
	t.fired = true
	return count, true
}

// defaultLoginExpiredPanes lists the Claude panes whose latest reply is
// "Login expired" and that run on the default login. A pane bound to an
// account (its own or an ancestor's binding) runs on that account's own
// profile and is left out, even when its launch fell back to the default
// login.
func (s *Service) defaultLoginExpiredPanes(ctx context.Context) ([]string, error) {
	sessions, err := s.tmux.Sessions(ctx)
	if err != nil {
		return nil, err
	}
	fleet, _ := book.LoadFleet(book.Paths(s.config.Agentbooks))
	var out []string
	for _, session := range sessions {
		if binding, _ := fleet.EffectiveClaudeAccount(session); binding != "" {
			continue
		}
		process, err := s.tmux.PaneProcess(ctx, session)
		if err != nil || process.Command != "claude" {
			continue
		}
		pane, err := s.tmux.Capture(ctx, session)
		if err != nil {
			continue
		}
		if bptmux.LoginExpired(pane) {
			out = append(out, session)
		}
	}
	return out, nil
}
