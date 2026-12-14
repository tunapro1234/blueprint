package main

import (
	"blueprint/internal/modules"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"blueprint/internal/claudeacct"
	bpconfig "blueprint/internal/config"
	bptmux "blueprint/internal/tmux"
)

const accountUsage = nativeAccountUsage + `

Claude accounts:
  bp account add [--slot N] [--alias A] [--login EMAIL]
  bp account list [--json] [--refresh]
  bp account status [--json]
  bp account switch [N|email|alias] [--strategy best|next-available|soonest-reset] [--dry-run]
  bp account remove N
  bp account alias N A | bp account alias N --unset
  bp account disable N | bp account enable N
  bp account role N normal|backup|preferred | bp account priority N P
  bp account auto [--once] [--dry-run] [--threshold P] [--weekly-threshold P] [--json]
  bp account auto pause DURATION [--reason TEXT] | bp account auto resume
  bp account block N|email|alias DURATION [--reason TEXT] | bp account unblock N|email|alias
  bp account keepalive [--once] [--dry-run] [--scope all|weekly-active] [--weekly|--no-weekly] [--model M] [--json]
  bp account bind <agent> N|email|alias|default
  bp account unbind <agent>
  bp account bindings [--json]
  bp account login N|email|alias
  bp account profile [N|email|alias] [--json]

An agent bound to an account runs in that account's profile home, and so do
its descendants unless they are bound themselves; "default" stops a parent's
binding. A binding applies when the agent is next opened or resumed. Each
profile has its own login, made once with bp account login.

bp account add stores the live Claude login. With --login EMAIL it signs that
account in through Claude Code's own browser login in a separate home and
stores it in a new slot; the live login and the active account stay as they
are.

bp account keepalive shows the plan that keeps every account's five-hour
window running, staggered by 5h/N; --once sends the minimal prompt to the
accounts that are due now (with --dry-run it plans the same pass without
fetching usage or pinging). The daemon does this when claudeAccounts.keepAlive
is on. --scope overrides claudeAccounts.keepAliveScope for one run:
weekly-active gives five-hour pings only to the weekly-active account (the one
soonest-weekly-reset switching drains, chosen on its seven-day window), its
windows back to back, and none to the other accounts. --weekly and
--no-weekly override claudeAccounts.keepAliveWeekly for one run: with weekly
pings every account whose seven-day window is not running is pinged once to
start it.

bp account auto runs the daemon's auto-switch decision by hand. An account
counts as used up when its five-hour usage reaches claudeAccounts.threshold or
its seven-day usage reaches claudeAccounts.weeklyThreshold (the threshold when
unset), each lowered by the account's own limit; --threshold and
--weekly-threshold override them for one run.

bp account auto pause DURATION stops usage-based auto switching for that long
(30m, 2h, 1h30m, 2d; at most 7d), for the daemon and for bp account auto
alike; a new pause replaces the old one and bp account auto resume ends it
early. A dead active login still switches during a pause. bp account status
shows the pause.

bp account block N DURATION keeps automatic switching away from one account
for that long (same durations as pause): auto switching, a dead-login switch,
bp account switch with a strategy and the weekly-active keepalive choice all
pass it over. It does not move away from the account if it is already active,
and bp account switch N still switches to it by hand. bp account unblock N
ends the block early; bp account status lists the blocks.

A preferred account is used by auto switching first whenever one has room,
even while the active account still has room, and auto switching returns to
it as soon as its window resets. A backup account is used only when every
preferred and normal account is used up, lowest priority first, and auto
switching returns to a normal account once one has room again; keepalive
alternates normal and backup windows. Priority numbers apply to backups only.
With claudeAccounts.preferredYieldHours set, a normal account whose seven-day
window resets within that many hours is used before the preferred accounts.`

// Exit codes of bp account auto --once.
const (
	accountAutoSwitched = 0
	accountAutoNothing  = 2
	accountAutoNoTarget = 3
)

// accountAutoTick is how often the foreground bp account auto loop runs one
// pass; each pass polls at most one account.
const accountAutoTick = time.Minute

// accountGOOS is the platform guard; tests override it.
var accountGOOS = runtime.GOOS

// newAccountManager builds the manager for the live machine. Tests replace
// it to inject a temporary Claude home and fake OAuth endpoints.
var newAccountManager = func(config bpconfig.Config) *claudeacct.Manager {
	return &claudeacct.Manager{
		Store:  claudeacct.NewStore(config.StateDir),
		Env:    claudeacct.OSEnv(),
		Client: &claudeacct.Client{},
	}
}

func (a *app) account(args []string) error {
	if len(args) > 0 && (args[0] == "agy" || args[0] == "codex") {
		return a.nativeAccount(args[0], args[1:])
	}
	if accountGOOS == "darwin" {
		return errors.New("bp account is not supported on macOS: Claude Code keeps its login in the Keychain there, not in a credentials file")
	}
	if len(args) == 0 {
		return errors.New(accountUsage)
	}
	if a.config.StateDir == "" {
		return errors.New("bp account needs a state directory (stateDir in the bp config)")
	}
	command, rest := args[0], args[1:]
	switch command {
	case "list", "ls", "status", "bindings":
	default:
		if !a.moduleEnabled(modules.Accounts) {
			return errors.New("Claude account management is the accounts module: run bp enable accounts first")
		}
	}
	manager := newAccountManager(a.config)
	switch command {
	case "add":
		return a.accountAdd(manager, rest)
	case "list", "ls":
		return a.accountList(manager, rest)
	case "status":
		return a.accountStatus(manager, rest)
	case "switch":
		return a.accountSwitch(manager, rest)
	case "remove", "rm":
		return a.accountRemove(manager, rest)
	case "alias":
		return a.accountAlias(manager, rest)
	case "role":
		return a.accountRole(manager, rest)
	case "priority":
		return a.accountPriority(manager, rest)
	case "disable", "enable":
		return a.accountSetDisabled(manager, command == "disable", rest)
	case "auto":
		return a.accountAuto(manager, rest)
	case "block":
		return a.accountBlock(manager, rest)
	case "unblock":
		return a.accountUnblock(manager, rest)
	case "keepalive":
		return a.accountKeepAlive(manager, rest)
	case "bind":
		return a.accountBind(manager, rest)
	case "unbind":
		return a.accountUnbind(rest)
	case "bindings":
		return a.accountBindings(rest)
	case "login":
		return a.accountLogin(manager, rest)
	case "profile", "profiles":
		return a.accountProfile(manager, rest)
	}
	return fmt.Errorf("unknown account command %q\n%s", command, accountUsage)
}

// accountFlags parses the small flag sets of bp account. Flags listed in
// valued take one value (as "--flag v" or "--flag=v"); positional arguments
// are returned in order.
func accountFlags(args []string, valued map[string]bool, boolean map[string]bool) (map[string]string, []string, error) {
	flags := map[string]string{}
	var positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			continue
		}
		name, value, hasValue := strings.Cut(arg, "=")
		if _, seen := flags[name]; seen {
			return nil, nil, fmt.Errorf("%s given twice\n%s", name, accountUsage)
		}
		switch {
		case valued[name]:
			if !hasValue {
				if i+1 >= len(args) {
					return nil, nil, fmt.Errorf("%s needs a value\n%s", name, accountUsage)
				}
				i++
				value = args[i]
			}
			flags[name] = value
		case boolean[name] && !hasValue:
			flags[name] = "true"
		default:
			return nil, nil, fmt.Errorf("unknown option %s\n%s", arg, accountUsage)
		}
	}
	return flags, positional, nil
}

func slotNumber(text string) (int, error) {
	n, err := strconv.Atoi(text)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid slot %q: expected a positive number", text)
	}
	return n, nil
}

func (a *app) accountJSON(value any) error {
	encoder := json.NewEncoder(a.out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func (a *app) accountAdd(m *claudeacct.Manager, args []string) error {
	flags, positional, err := accountFlags(args, map[string]bool{"--slot": true, "--alias": true, "--login": true}, nil)
	if err != nil {
		return err
	}
	if len(positional) > 0 {
		return errors.New(accountUsage)
	}
	number := 0
	if text, ok := flags["--slot"]; ok {
		if number, err = slotNumber(text); err != nil {
			return err
		}
	}
	if email, ok := flags["--login"]; ok {
		return a.accountAddLogin(m, number, flags["--alias"], email)
	}
	result, err := m.Add(a.ctx, number, flags["--alias"])
	if err != nil {
		return err
	}
	verb := "stored"
	if result.Updated {
		verb = "updated"
	}
	fmt.Fprintf(a.out, "%s the live Claude login as slot %d (%s)\n", verb, result.Slot.Number, result.Slot.Email)
	return nil
}

// accountAddLogin signs a new account in with `claude auth login` run in a
// throwaway config home, so the live login every agent uses is not touched,
// and stores that login in a slot. The home is removed afterwards: the slot
// keeps the only copy, as two copies of one refresh token break each other.
func (a *app) accountAddLogin(m *claudeacct.Manager, number int, alias, email string) error {
	if !strings.Contains(email, "@") {
		return fmt.Errorf("--login: %q is not an email address", email)
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		return errors.New("claude is not on PATH")
	}
	dir, err := os.MkdirTemp(m.Store.Root(), "login-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	fmt.Fprintf(a.out, "signing %s in; finish the login in the browser (the live login is not changed)\n", email)
	cmd := exec.CommandContext(a.ctx, claude, "auth", "login", "--claudeai", "--email", email)
	env, _ := bptmux.ScrubClaudeSessionEnv(os.Environ())
	cmd.Env = append(withoutEnv(env, "CLAUDE_CONFIG_DIR", "CLAUDE_SECURESTORAGE_CONFIG_DIR"), "CLAUDE_CONFIG_DIR="+dir)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, a.out, a.err
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("claude auth login: %w", err)
	}
	signedIn, err := claudeacct.LoginEmail(dir)
	if err != nil {
		return err
	}
	if !strings.EqualFold(signedIn, email) {
		return fmt.Errorf("the browser signed in %s, not %s; nothing stored", signedIn, email)
	}
	result, err := m.AddFrom(a.ctx, number, alias, dir)
	if err != nil {
		return err
	}
	verb := "stored"
	if result.Updated {
		verb = "updated"
	}
	fmt.Fprintf(a.out, "%s %s as slot %d; the active account is unchanged\n", verb, result.Slot.Email, result.Slot.Number)
	return nil
}

func (a *app) accountList(m *claudeacct.Manager, args []string) error {
	flags, positional, err := accountFlags(args, nil, map[string]bool{"--json": true, "--refresh": true})
	if err != nil {
		return err
	}
	if len(positional) > 0 {
		return errors.New(accountUsage)
	}
	overview, err := m.Overview(a.ctx, claudeacct.OverviewOptions{Fetch: true, Force: flags["--refresh"] != "", MaxAge: claudeacct.ListMaxAge})
	if err != nil {
		return err
	}
	if flags["--json"] != "" {
		return a.accountJSON(overview)
	}
	claudeacct.RenderList(a.out, overview)
	return nil
}

func (a *app) accountStatus(m *claudeacct.Manager, args []string) error {
	flags, positional, err := accountFlags(args, nil, map[string]bool{"--json": true})
	if err != nil {
		return err
	}
	if len(positional) > 0 {
		return errors.New(accountUsage)
	}
	// status is a cheap local read: cached usage only, no network.
	overview, err := m.Overview(a.ctx, claudeacct.OverviewOptions{})
	if err != nil {
		return err
	}
	state, err := m.Store.LoadAutoState()
	if err != nil {
		return err
	}
	cfg := a.config.ClaudeAccounts
	if flags["--json"] != "" {
		return a.accountJSON(struct {
			*claudeacct.Overview
			Auto       claudeacct.AutoState          `json:"autoState"`
			AutoConfig bpconfig.ClaudeAccountsConfig `json:"autoConfig"`
		}{overview, state, cfg})
	}
	claudeacct.RenderStatus(a.out, overview, state)
	mode := "off"
	if cfg.AutoSwitch {
		mode = "on"
	}
	prefer := cfg.SwitchPrefer
	if prefer == "" {
		prefer = "room"
	}
	threshold := fmt.Sprintf("threshold %d%%", cfg.Threshold)
	if weekly := cfg.WeeklyThresholdPercent(); weekly != cfg.Threshold {
		threshold = fmt.Sprintf("threshold %d%% five-hour, %d%% seven-day", cfg.Threshold, weekly)
	}
	yield := ""
	if cfg.PreferredYieldHours > 0 {
		yield = fmt.Sprintf(", preferred accounts yield to a seven-day reset within %dh", cfg.PreferredYieldHours)
	}
	fmt.Fprintf(a.out, "auto switch: %s (%s, cooldown %dm, poll every %dm, prefer %s%s)\n", mode, threshold, cfg.CooldownMinutes, cfg.PollMinutes, prefer, yield)
	if line := claudeacct.PauseLine(state, time.Now()); line != "" {
		fmt.Fprintln(a.out, line)
	}
	if accounts, err := m.Store.Load(); err == nil {
		for _, line := range claudeacct.BlockLines(accounts, state, time.Now()) {
			fmt.Fprintln(a.out, line)
		}
	}
	if len(cfg.Limits) > 0 {
		keys := make([]string, 0, len(cfg.Limits))
		for key := range cfg.Limits {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			parts = append(parts, fmt.Sprintf("%s %d%%", key, cfg.Limits[key]))
		}
		fmt.Fprintf(a.out, "account limits: %s\n", strings.Join(parts, ", "))
	}
	keep := "off"
	if cfg.KeepAlive {
		scope := cfg.KeepAliveScope
		if scope == "" {
			scope = claudeacct.KeepAliveScopeAll
		}
		weekly := "off"
		if cfg.KeepAliveWeekly {
			weekly = "on"
		}
		keep = "on (model " + cfg.KeepAliveModel + ", scope " + scope + ", weekly pings " + weekly + ")"
	}
	fmt.Fprintf(a.out, "keepalive: %s\n", keep)
	fmt.Fprintf(a.out, "backup accounts: switch order %s, keepalive %t, stagger %s\n", cfg.Backup.SwitchOrder, cfg.Backup.KeepAliveBackups, cfg.Backup.Stagger)
	return nil
}

func (a *app) accountCooldown() time.Duration {
	return time.Duration(a.config.ClaudeAccounts.CooldownMinutes) * time.Minute
}

func (a *app) accountSwitch(m *claudeacct.Manager, args []string) error {
	flags, positional, err := accountFlags(args, map[string]bool{"--strategy": true}, map[string]bool{"--dry-run": true})
	if err != nil {
		return err
	}
	if len(positional) > 1 {
		return errors.New(accountUsage)
	}
	opts := claudeacct.SwitchOptions{Strategy: flags["--strategy"], DryRun: flags["--dry-run"] != "", Cooldown: a.accountCooldown(), Limits: a.config.ClaudeAccounts.LimitPercents()}
	if _, given := flags["--strategy"]; given && opts.Strategy == "" {
		return errors.New("--strategy needs best, next-available or soonest-reset")
	}
	if len(positional) == 1 {
		opts.Selector = positional[0]
	}
	result, err := m.Switch(a.ctx, opts)
	if err != nil {
		return err
	}
	if result.DryRun {
		from := "the live login"
		if result.From != 0 {
			from = fmt.Sprintf("slot %d", result.From)
		}
		fmt.Fprintf(a.out, "would switch from %s to slot %d (%s); nothing changed\n", from, result.To.Number, result.To.Email)
		return nil
	}
	a.printSwitchNotes(result)
	fmt.Fprintf(a.out, "switched to slot %d (%s); running Claude agents pick it up on their next request\n", result.To.Number, result.To.Email)
	if state, err := m.Store.LoadAutoState(); err == nil {
		if block := state.BlockFor(result.To, time.Now()); block != nil {
			fmt.Fprintf(a.out, "note: slot %d is blocked from auto switching until %s; auto switching may still move away from it, and will not come back to it before then\n",
				result.To.Number, block.Until.Local().Format("2006-01-02 15:04"))
		}
	}
	return nil
}

func (a *app) accountBlock(m *claudeacct.Manager, args []string) error {
	flags, positional, err := accountFlags(args, map[string]bool{"--reason": true}, nil)
	if err != nil {
		return err
	}
	if len(positional) != 2 {
		return errors.New(accountUsage)
	}
	d, err := claudeacct.ParsePauseDuration(positional[1])
	if err != nil {
		return err
	}
	slot, block, err := m.BlockAccount(a.ctx, positional[0], d, flags["--reason"])
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "slot %d (%s) blocked from auto switching until %s; bp account unblock %d ends it early\n",
		slot.Number, slot.Email, block.Until.Local().Format("2006-01-02 15:04"), slot.Number)
	if overview, err := m.Overview(a.ctx, claudeacct.OverviewOptions{}); err == nil && overview.LiveSlot == slot.Number {
		fmt.Fprintf(a.out, "note: slot %d is the active account; the block does not move away from it, it only keeps auto switching from coming back to it\n", slot.Number)
	}
	return nil
}

func (a *app) accountUnblock(m *claudeacct.Manager, args []string) error {
	if len(args) != 1 {
		return errors.New(accountUsage)
	}
	slot, ended, err := m.UnblockAccount(a.ctx, args[0])
	if err != nil {
		return err
	}
	if ended == nil {
		fmt.Fprintf(a.out, "slot %d (%s) was not blocked\n", slot.Number, slot.Email)
		return nil
	}
	fmt.Fprintf(a.out, "slot %d (%s) unblocked; auto switching may use it again\n", slot.Number, slot.Email)
	return nil
}

func (a *app) printSwitchNotes(result claudeacct.SwitchResult) {
	if result.Captured && result.From != 0 {
		fmt.Fprintf(a.out, "saved the current login back into slot %d\n", result.From)
	}
	if result.Displaced != "" {
		fmt.Fprintf(a.out, "the previous live login was not a stored account; kept a copy at %s\n", result.Displaced)
	}
	if result.KeptStored && result.From != 0 {
		fmt.Fprintf(a.out, "the live login had no refresh token (Claude Code cleared it); slot %d keeps its stored login\n", result.From)
	}
}

func (a *app) accountRemove(m *claudeacct.Manager, args []string) error {
	if len(args) != 1 {
		return errors.New(accountUsage)
	}
	n, err := slotNumber(args[0])
	if err != nil {
		return err
	}
	slot, err := m.Remove(a.ctx, n)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "removed slot %d (%s); its files were moved under %s/removed\n", slot.Number, slot.Email, m.Store.Root())
	return nil
}

func (a *app) accountAlias(m *claudeacct.Manager, args []string) error {
	if len(args) != 2 {
		return errors.New(accountUsage)
	}
	n, err := slotNumber(args[0])
	if err != nil {
		return err
	}
	alias := args[1]
	if alias == "--unset" {
		alias = ""
	} else if strings.HasPrefix(alias, "-") {
		return fmt.Errorf("unknown option %s\n%s", alias, accountUsage)
	}
	slot, err := m.SetAlias(a.ctx, n, alias)
	if err != nil {
		return err
	}
	if slot.Alias == "" {
		fmt.Fprintf(a.out, "slot %d (%s) has no alias\n", slot.Number, slot.Email)
	} else {
		fmt.Fprintf(a.out, "slot %d (%s) is now %q\n", slot.Number, slot.Email, slot.Alias)
	}
	return nil
}

func (a *app) accountRole(m *claudeacct.Manager, args []string) error {
	if len(args) != 2 {
		return errors.New(accountUsage)
	}
	n, err := slotNumber(args[0])
	if err != nil {
		return err
	}
	slot, err := m.SetRole(a.ctx, n, args[1])
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "slot %d (%s) is now a %s account\n", slot.Number, slot.Email, slot.RoleName())
	return nil
}

func (a *app) accountPriority(m *claudeacct.Manager, args []string) error {
	if len(args) != 2 {
		return errors.New(accountUsage)
	}
	n, err := slotNumber(args[0])
	if err != nil {
		return err
	}
	priority, err := strconv.Atoi(args[1])
	if err != nil {
		return fmt.Errorf("priority must be a number, got %q", args[1])
	}
	slot, err := m.SetPriority(a.ctx, n, priority)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "slot %d (%s) has backup priority %d\n", slot.Number, slot.Email, slot.Priority)
	if !slot.IsBackup() {
		fmt.Fprintf(a.out, "note: slot %d is a %s account; priority applies once it is a backup (bp account role %d backup)\n", slot.Number, slot.RoleName(), slot.Number)
	}
	return nil
}

func (a *app) accountSetDisabled(m *claudeacct.Manager, disabled bool, args []string) error {
	if len(args) != 1 {
		return errors.New(accountUsage)
	}
	n, err := slotNumber(args[0])
	if err != nil {
		return err
	}
	slot, err := m.SetDisabled(a.ctx, n, disabled)
	if err != nil {
		return err
	}
	state := "enabled"
	if disabled {
		state = "disabled; switching and auto switching skip it"
	}
	fmt.Fprintf(a.out, "slot %d (%s) %s\n", slot.Number, slot.Email, state)
	return nil
}

func (a *app) accountAuto(m *claudeacct.Manager, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "pause":
			return a.accountAutoPause(m, args[1:])
		case "resume":
			if len(args) > 1 {
				return errors.New(accountUsage)
			}
			ended, err := m.ResumeAuto(a.ctx)
			if err != nil {
				return err
			}
			if ended == nil {
				fmt.Fprintln(a.out, "auto switching was not paused")
				return nil
			}
			fmt.Fprintf(a.out, "auto switching resumed (the pause would have lasted until %s)\n", ended.Until.Local().Format("2006-01-02 15:04"))
			return nil
		}
	}
	flags, positional, err := accountFlags(args, map[string]bool{"--threshold": true, "--weekly-threshold": true}, map[string]bool{"--once": true, "--dry-run": true, "--json": true})
	if err != nil {
		return err
	}
	if len(positional) > 0 {
		return errors.New(accountUsage)
	}
	cfg := a.config.ClaudeAccounts
	policy := claudeacct.AutoPolicy{Threshold: float64(cfg.Threshold), WeeklyThreshold: float64(cfg.WeeklyThreshold),
		Cooldown: a.accountCooldown(), Limits: cfg.LimitPercents(), Prefer: cfg.SwitchPrefer, BackupOrder: cfg.Backup.SwitchOrder,
		PreferredYield: cfg.PreferredYield()}
	for _, flag := range []struct {
		name   string
		target *float64
	}{{"--threshold", &policy.Threshold}, {"--weekly-threshold", &policy.WeeklyThreshold}} {
		text, ok := flags[flag.name]
		if !ok {
			continue
		}
		value, err := strconv.ParseFloat(strings.TrimSuffix(text, "%"), 64)
		if err != nil || value <= 0 || value > 100 {
			return fmt.Errorf("invalid %s %q: expected a percentage in (0, 100]", flag.name, text)
		}
		*flag.target = value
	}
	opts := claudeacct.AutoOptions{Policy: policy, DryRun: flags["--dry-run"] != "", PollEvery: time.Duration(cfg.PollMinutes) * time.Minute}
	jsonOutput := flags["--json"] != ""
	if flags["--once"] != "" {
		result, err := m.AutoOnce(a.ctx, opts)
		if err != nil {
			return err
		}
		if jsonOutput {
			if err := a.accountJSON(result); err != nil {
				return err
			}
		} else {
			a.printAutoResult(result, opts.DryRun)
			if opts.DryRun {
				a.printDeathPreview(m, result.Decision)
			}
		}
		switch result.Decision.Action {
		case claudeacct.AutoSwitch:
			return nil
		case claudeacct.AutoNoTarget:
			return &commandExitError{code: accountAutoNoTarget}
		default:
			return &commandExitError{code: accountAutoNothing}
		}
	}
	// Foreground loop: one pass per minute, polling at most one account per
	// pass, the same cadence as the daemon job.
	opts.MaxPolls = 1
	ctx, stop := signal.NotifyContext(a.ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	at := fmt.Sprintf("%.0f%%", policy.Threshold)
	if policy.WeeklyThreshold > 0 && policy.WeeklyThreshold != policy.Threshold {
		at = fmt.Sprintf("%.0f%% five-hour, %.0f%% seven-day", policy.Threshold, policy.WeeklyThreshold)
	}
	fmt.Fprintf(a.err, "auto switching at %s every %s; Ctrl-C stops\n", at, accountAutoTick)
	ticker := time.NewTicker(accountAutoTick)
	defer ticker.Stop()
	for {
		result, err := m.AutoOnce(ctx, opts)
		stamp := time.Now().Format("15:04:05")
		switch {
		case err != nil:
			fmt.Fprintf(a.err, "%s error: %v\n", stamp, err)
		case jsonOutput:
			_ = a.accountJSON(result)
		default:
			fmt.Fprintf(a.out, "%s ", stamp)
			a.printAutoResult(result, opts.DryRun)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (a *app) accountAutoPause(m *claudeacct.Manager, args []string) error {
	flags, positional, err := accountFlags(args, map[string]bool{"--reason": true}, nil)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return errors.New(accountUsage)
	}
	d, err := claudeacct.ParsePauseDuration(positional[0])
	if err != nil {
		return err
	}
	pause, err := m.PauseAuto(a.ctx, d, flags["--reason"])
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "auto switching paused until %s; a dead active login still switches; bp account auto resume ends the pause\n", pause.Until.Local().Format("2006-01-02 15:04"))
	if !a.config.ClaudeAccounts.AutoSwitch {
		fmt.Fprintln(a.out, "note: claudeAccounts.autoSwitch is off, so the daemon does not switch anyway")
	}
	return nil
}

func (a *app) printAutoResult(result claudeacct.AutoResult, dryRun bool) {
	d := result.Decision
	from := d.ActiveUsage()
	if d.DeadReason != "" {
		from = "login dead: " + d.DeadReason
	}
	switch d.Action {
	case claudeacct.AutoSwitch:
		if dryRun || result.Switched == nil {
			fmt.Fprintf(a.out, "would switch from slot %d (%s) to slot %d (%s): %s\n", d.From, from, d.To, d.TargetUsage(), d.Reason)
			return
		}
		a.printSwitchNotes(*result.Switched)
		fmt.Fprintf(a.out, "switched from slot %d (%s) to slot %d (%s); running Claude agents pick it up on their next request\n",
			d.From, from, result.Switched.To.Number, result.Switched.To.Email)
	case claudeacct.AutoNoTarget:
		fmt.Fprintf(a.out, "no viable account to switch to: %s\n", d.Reason)
	default:
		fmt.Fprintf(a.out, "nothing to do: %s\n", d.Reason)
	}
}

// printDeathPreview says which dead logins the daemon would alert about on
// its next pass (a dry run records nothing).
func (a *app) printDeathPreview(m *claudeacct.Manager, d claudeacct.Decision) {
	notices, err := m.DeathNotices(a.ctx, true)
	if err != nil {
		fmt.Fprintf(a.err, "dead-login alerts: %v\n", err)
		return
	}
	activeListed := false
	for _, n := range notices {
		activeListed = activeListed || n.Slot.Number == d.From
		if n.Known {
			fmt.Fprintf(a.out, "slot %d is dead (%s) and would be recorded as already dead; no alert\n", n.Slot.Number, n.Slot.DeadReason)
			continue
		}
		fmt.Fprintf(a.out, "would alert: slot %d login is dead (%s)\n", n.Slot.Number, n.Slot.DeadReason)
	}
	if d.DeadReason != "" && !activeListed {
		fmt.Fprintf(a.out, "would alert: slot %d (active) login is dead (%s), unless already alerted\n", d.From, d.DeadReason)
	}
}

func (a *app) accountKeepAlive(m *claudeacct.Manager, args []string) error {
	flags, positional, err := accountFlags(args, map[string]bool{"--model": true, "--scope": true},
		map[string]bool{"--once": true, "--dry-run": true, "--json": true, "--weekly": true, "--no-weekly": true})
	if err != nil {
		return err
	}
	if len(positional) > 0 {
		return errors.New(accountUsage)
	}
	cfg := a.config.ClaudeAccounts
	backup := cfg.Backup
	opts := claudeacct.KeepAliveOptions{Model: cfg.KeepAliveModel, DryRun: flags["--once"] == "" || flags["--dry-run"] != "",
		SkipBackups: !backup.KeepAliveBackups, FlatStagger: backup.Stagger == "flat", Scope: cfg.KeepAliveScope,
		Policy: claudeacct.AutoPolicy{Threshold: float64(cfg.Threshold), WeeklyThreshold: float64(cfg.WeeklyThreshold), Limits: cfg.LimitPercents(),
			PreferredYield: cfg.PreferredYield()},
		Weekly: cfg.KeepAliveWeekly}
	if scope, ok := flags["--scope"]; ok {
		if scope != claudeacct.KeepAliveScopeAll && scope != claudeacct.KeepAliveScopeWeeklyActive {
			return fmt.Errorf("invalid --scope %q: expected all or weekly-active", scope)
		}
		opts.Scope = scope
	}
	switch {
	case flags["--weekly"] != "" && flags["--no-weekly"] != "":
		return errors.New("give --weekly or --no-weekly, not both")
	case flags["--weekly"] != "":
		opts.Weekly = true
	case flags["--no-weekly"] != "":
		opts.Weekly = false
	}
	if model, ok := flags["--model"]; ok {
		if strings.TrimSpace(model) == "" || strings.HasPrefix(model, "-") {
			return fmt.Errorf("invalid --model %q", model)
		}
		opts.Model = model
	}
	result, err := m.KeepAliveOnce(a.ctx, opts)
	if err != nil {
		return err
	}
	if flags["--json"] != "" {
		return a.accountJSON(result)
	}
	dueNote := "due now (--once pings it)"
	if flags["--dry-run"] != "" {
		dueNote = "due now (dry run: not pinged)"
	}
	a.printKeepAlive(result, opts.DryRun, dueNote)
	return nil
}

// printKeepAlive renders a keepalive pass; dueNote is the action shown for a
// due account in a dry run.
func (a *app) printKeepAlive(result claudeacct.KeepAliveResult, dryRun bool, dueNote string) {
	if len(result.Slots) == 0 {
		fmt.Fprintln(a.out, "no stored accounts to keep alive")
		return
	}
	weeklyActive := result.Scope == claudeacct.KeepAliveScopeWeeklyActive
	switch {
	case weeklyActive && result.Target != 0:
		fmt.Fprintf(a.out, "weekly-active scope: five-hour pings go only to slot %d, the weekly-active account, its windows back to back\n", result.Target)
	case weeklyActive:
		fmt.Fprintln(a.out, "weekly-active scope: no account has seven-day room under its limit; no five-hour pings")
	default:
		fmt.Fprintf(a.out, "windows staggered every %s; planned idle %s in total\n", claudeacct.FormatDuration(result.Step), claudeacct.FormatDuration(result.Idle))
	}
	if result.Weekly {
		fmt.Fprintln(a.out, "weekly pings on: an account whose seven-day window is not running is pinged once to start it")
	}
	clock := func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.Local().Format("15:04")
	}
	day := func(t time.Time) string { return t.Local().Format("Mon 15:04") }
	for _, s := range result.Slots {
		name := s.Email
		if s.Alias != "" {
			name = s.Alias + " (" + s.Email + ")"
		}
		name += " [" + s.Role + "]"
		if weeklyActive && s.Slot == result.Target {
			name += " [weekly-active]"
		}
		var window string
		switch {
		case !s.Known:
			window = "window unknown"
		case s.Active:
			window = "active, resets " + clock(s.ResetsAt)
		default:
			window = "idle"
		}
		if result.Weekly || weeklyActive {
			switch {
			case !s.WeeklyKnown:
				window += ", week unknown"
			case s.WeeklyActive:
				window += ", week resets " + day(s.WeeklyResetsAt)
			default:
				window += ", week not running"
			}
		}
		due := func(text string) string {
			if s.DueReason == "" {
				return text
			}
			return text + ": " + s.DueReason
		}
		var action string
		switch {
		case s.Skipped != "":
			action = "skipped: " + s.Skipped
		case s.Started && s.DueReason == claudeacct.KeepAliveDueWeekly:
			action = "started its seven-day window"
		case s.Started:
			action = "started its window"
		case s.Attempted && s.Error != "":
			action = "ping failed: " + s.Error
		case s.Pinged:
			action = "pinged; window not confirmed yet"
		case s.Due && dryRun:
			action = due(dueNote)
		case s.Due:
			action = due("due now")
		case !s.NextStart.IsZero():
			action = "next start " + clock(s.NextStart)
		}
		if action == "" {
			fmt.Fprintf(a.out, "  %d %s: %s\n", s.Slot, name, window)
		} else {
			fmt.Fprintf(a.out, "  %d %s: %s; %s\n", s.Slot, name, window, action)
		}
		if !s.Attempted && s.Error != "" {
			fmt.Fprintf(a.out, "    last ping %s failed: %s\n", clock(s.LastPingAt), s.Error)
		}
	}
}
