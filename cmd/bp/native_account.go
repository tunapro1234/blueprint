package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"blueprint/internal/book"
	"blueprint/internal/userhome"
)

const nativeAccountUsage = `usage:
  bp account <agy|codex> list|status [--json]
  bp account <agy|codex> add N
  bp account <agy|codex> login N [--no-browser (agy) | --device-auth (codex)]
  bp account <agy|codex> switch N|default [--dry-run]`

// Slot 1 always uses the original native home. Separate native homes keep
// refreshes, settings and conversation ownership local to the signed-in CLI.
type nativeProfiles struct {
	cli, dir, key, base string
}

func (a *app) nativeProfiles(cli string) (nativeProfiles, error) {
	if cli != "agy" && cli != "codex" {
		return nativeProfiles{}, errors.New(nativeAccountUsage)
	}
	home, err := userhome.Dir()
	if err != nil {
		return nativeProfiles{}, err
	}
	p := nativeProfiles{cli: cli, key: "HOME", base: home}
	if a.config.StateDir != "" {
		p.dir = filepath.Join(a.config.StateDir, "native-accounts", strconv.Itoa(os.Getuid()), cli)
	}
	// Preserve the original home for bp commands issued inside a secondary
	// profile. The tmux server may have been started by another account.
	if base := os.Getenv("BP_AGY_BASE_HOME"); filepath.IsAbs(base) {
		p.base = base
	}
	if cli == "codex" {
		p.key = "CODEX_HOME"
		switch {
		case filepath.IsAbs(os.Getenv("BP_CODEX_BASE_HOME")):
			p.base = os.Getenv("BP_CODEX_BASE_HOME")
		case os.Getenv("CODEX_HOME") != "":
			p.base, err = filepath.Abs(os.Getenv("CODEX_HOME"))
		default:
			p.base = filepath.Join(p.base, ".codex")
		}
	}
	return p, err
}

func nativeSlot(value string) (int, error) {
	if value == "default" {
		return 1, nil
	}
	n, err := slotNumber(value)
	if err != nil || strconv.Itoa(n) != value {
		return 0, errors.New("expected a positive account number or default")
	}
	return n, nil
}

func (p nativeProfiles) current() (int, error) {
	if p.dir == "" {
		return 1, nil
	}
	data, err := os.ReadFile(filepath.Join(p.dir, "current"))
	if os.IsNotExist(err) {
		return 1, nil
	}
	if err != nil {
		return 0, err
	}
	return nativeSlot(strings.TrimSpace(string(data)))
}

func (p nativeProfiles) home(n int) string {
	if n == 1 {
		return p.base
	}
	return filepath.Join(p.dir, strconv.Itoa(n))
}

func (p nativeProfiles) check(n int, create bool) error {
	if n == 1 {
		return nil
	}
	if n < 1 || !filepath.IsAbs(p.dir) {
		return errors.New("invalid account slot or missing bp state directory")
	}
	dir := p.home(n)
	if create {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return fmt.Errorf("unknown %s account %d, run bp account %s login %d", p.cli, n, p.cli, n)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return fmt.Errorf("unsafe %s account %d directory: expected a private directory owned by this user", p.cli, n)
	}
	return nil
}

func (p nativeProfiles) env(n int) []string {
	env := []string{p.key + "=" + p.home(n), "BP_" + strings.ToUpper(p.cli) + "_BASE_HOME=" + p.base}
	if p.cli == "agy" {
		// A secondary login must never replace the desktop keyring entry.
		// Restore policy for slot 1 even inside a tmux started from slot 2.
		policy, ok := os.LookupEnv("BP_AGY_BASE_STORAGE")
		if !ok {
			policy = os.Getenv("AGY_CLI_FORCE_FILE_TOKEN_STORAGE")
		}
		env = append(env, "BP_AGY_BASE_STORAGE="+policy)
		if n > 1 {
			policy = "true"
		}
		env = append(env, "AGY_CLI_FORCE_FILE_TOKEN_STORAGE="+policy)
	}
	return env
}

func (p nativeProfiles) prefix(n int) string {
	var result string
	for _, entry := range p.env(n) {
		k, v, _ := strings.Cut(entry, "=")
		result += " " + k + "=" + quoteShell(v)
	}
	return result
}

// Only the exit code is part of the status protocol. Native output may
// contain account identifiers and must never reach bp's JSON or logs.
func (p nativeProfiles) status(ctx context.Context, n int) string {
	if p.check(n, false) != nil {
		return "unavailable"
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	arg := "status"
	if p.cli == "agy" {
		arg = "--status"
	}
	cmd := exec.CommandContext(ctx, p.cli, "login", arg)
	cmd.Env = append(os.Environ(), p.env(n)...)
	if err := cmd.Run(); err != nil {
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1 {
			return "signed-out"
		}
		return "unavailable"
	}
	return "signed-in"
}

type nativeAccountRow struct {
	Slot   int    `json:"slot"`
	Active bool   `json:"active"`
	Status string `json:"status"`
}

func (a *app) nativeAccount(cli string, args []string) error {
	if len(args) == 0 || a.config.StateDir == "" {
		return errors.New(nativeAccountUsage)
	}
	p, err := a.nativeProfiles(cli)
	if err != nil {
		return err
	}
	action := args[0]
	var allowed string
	switch action {
	case "list", "ls", "status":
		allowed = "--json"
	case "switch":
		allowed = "--dry-run"
	case "login":
		allowed = "--no-browser"
		if cli == "codex" {
			allowed = "--device-auth"
		}
	case "add":
	default:
		return errors.New(nativeAccountUsage)
	}
	flags, pos, err := accountFlags(args[1:], nil, map[string]bool{allowed: true})
	if err != nil {
		return err
	}
	if action == "list" || action == "ls" || action == "status" {
		if len(pos) != 0 {
			return errors.New(nativeAccountUsage)
		}
		current, err := p.current()
		if err != nil {
			return err
		}
		entries, err := os.ReadDir(p.dir)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		slots := []int{1}
		if current != 1 {
			slots = append(slots, current)
		}
		for _, entry := range entries {
			if n, err := nativeSlot(entry.Name()); err == nil && n > 1 && n != current {
				slots = append(slots, n)
			}
		}
		sort.Ints(slots)
		var rows []nativeAccountRow
		for _, n := range slots {
			row := nativeAccountRow{n, n == current, p.status(a.ctx, n)}
			rows = append(rows, row)
			if flags["--json"] == "" {
				marker := " "
				if row.Active {
					marker = "*"
				}
				fmt.Fprintf(a.out, "%s %s %d  %s\n", marker, cli, n, row.Status)
			}
		}
		if flags["--json"] != "" {
			return a.accountJSON(rows)
		}
		return nil
	}
	if len(pos) != 1 {
		return errors.New(nativeAccountUsage)
	}
	n, err := nativeSlot(pos[0])
	if err != nil {
		return err
	}
	if err := p.check(n, action == "login" || action == "add"); err != nil {
		return err
	}
	switch action {
	case "add":
		fmt.Fprintf(a.out, "%s account %d ready for login: bp account %s login %d\n", cli, n, cli, n)
		return nil
	case "login":
		argv := []string{"login"}
		if flags[allowed] != "" {
			argv = append(argv, allowed)
		}
		cmd := exec.CommandContext(a.ctx, cli, argv...)
		cmd.Env = append(os.Environ(), p.env(n)...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, a.out, a.err
		if err := cmd.Run(); err != nil {
			return err
		}
		if p.status(a.ctx, n) != "signed-in" {
			return fmt.Errorf("could not verify %s account %d after login", cli, n)
		}
		fmt.Fprintf(a.out, "%s account %d signed in\n", cli, n)
		return nil
	}
	if status := p.status(a.ctx, n); status != "signed-in" {
		return fmt.Errorf("%s account %d is %s, selection unchanged (bp account %s login %d)", cli, n, status, cli, n)
	}
	if flags["--dry-run"] != "" {
		fmt.Fprintf(a.out, "would select %s account %d for new sessions\n", cli, n)
		return nil
	}
	if err := os.MkdirAll(p.dir, 0700); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(p.dir, "current"), []byte(strconv.Itoa(n)+"\n"), 0600); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "selected %s account %d for new sessions\n", cli, n)
	return nil
}

// Existing conversations predate account support and therefore belong to
// slot 1. A fresh launch takes a snapshot of the selection exactly once.
func (p nativeProfiles) resolve(selector string, pin int, remote bool) (int, error) {
	var err error
	n := pin
	if selector != "" {
		n, err = nativeSlot(selector)
	} else if n == 0 {
		n, err = p.current()
	}
	if err != nil {
		return 0, err
	}
	if pin != 0 && pin != n {
		return 0, fmt.Errorf("%s conversation belongs to account %d, start a new conversation to use another account", p.cli, pin)
	}
	if remote && (n != 1 || selector != "") {
		return 0, fmt.Errorf("remote %s authentication is managed by its server", p.cli)
	}
	if err := p.check(n, false); err != nil {
		return 0, err
	}
	return n, nil
}

// bp run can exec the CLI directly, fall back to it or resolve a native
// resume picker. All three must inspect the same home as the eventual TUI.
func (p nativeProfiles) enter(n int, bpHome string) (func(), error) {
	saved := map[string]*string{}
	restore := func() {
		for k, v := range saved {
			if v == nil {
				os.Unsetenv(k)
			} else {
				os.Setenv(k, *v)
			}
		}
	}
	for _, entry := range append(p.env(n), "BP_HOME="+bpHome) {
		key, value, _ := strings.Cut(entry, "=")
		saved[key] = nil
		if old, ok := os.LookupEnv(key); ok {
			saved[key] = &old
		}
		if err := os.Setenv(key, value); err != nil {
			restore()
			return nil, err
		}
	}
	return restore, nil
}

// A direct run, named open and adoption must agree about an existing UUID.
// Do not infer ownership from the most recent transcript in a directory.
func (a *app) nativeThreadSlot(cli, id string) (int, error) {
	if id == "" {
		return 0, nil
	}
	records, err := book.Records(a.config.Agentbooks)
	if err != nil {
		return 0, err
	}
	pin := 0
	for _, r := range records {
		old := r.Agent.Launch
		if old == nil || launchHarnessName(*old) != cli {
			continue
		}
		thread := old.ResumeID
		if thread == "" {
			if old.Agy {
				thread = book.AgyConversation(r.Agent)
			} else {
				thread = r.Agent.IdentityThreadID
			}
		}
		if !strings.EqualFold(id, thread) {
			continue
		}
		n := old.NativeAccount
		if n == 0 {
			n = 1
		}
		if pin != 0 && n != pin {
			return 0, fmt.Errorf("conflicting account records for this conversation")
		}
		pin = n
	}
	return pin, nil
}
