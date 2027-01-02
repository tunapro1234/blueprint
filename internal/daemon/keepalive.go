package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"blueprint/internal/book"
	"blueprint/internal/claudeacct"
	"blueprint/internal/config"
	"blueprint/internal/modules"
	bptmux "blueprint/internal/tmux"
	"blueprint/internal/userhome"
)

// LocalBarGap is the tmux background colour between status chips and behind the
// session name plate, shared by bp open/run and daemon keepalive.
const LocalBarGap = "colour236"

// ManagedLauncherEnv starts the env prefix of a managed launcher. It carries
// bp's own environment, except that a bp running inside an account profile
// hands on the default Claude home, never its profile: an unbound agent
// opened by a bound one must not inherit the account.
func ManagedLauncherEnv(home string) string {
	launcher := "env"
	configDir, configSet := claudeacct.OSEnv().DefaultConfigDir()
	if _, inherited := os.LookupEnv("CLAUDE_CONFIG_DIR"); inherited && !configSet {
		launcher += " -u CLAUDE_CONFIG_DIR"
	}
	launcher += " BP_HOME=" + bptmux.ShellQuote(home)
	for _, key := range []string{"HOME", "PATH", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "AGENTBOOK"} {
		value, ok := os.LookupEnv(key)
		if key == "CLAUDE_CONFIG_DIR" {
			value, ok = configDir, configSet
		}
		if ok {
			launcher += " " + key + "=" + bptmux.ShellQuote(value)
		}
	}
	return launcher
}

// LocalBarOptions returns the session-local tmux status options for a bp bar.
func LocalBarOptions(command func(string) string) [][2]string {
	return [][2]string{
		{"status", "on"}, {"status-style", "bg=" + LocalBarGap + ",fg=colour231"},
		{"status-left", localBarStatusFormat("name", command("name"))}, {"status-right", localBarStatusFormat("bar", command("bar"))},
		{"status-left-length", "48"}, {"status-right-length", "120"}, {"status-interval", "2"},
	}
}

func localBarStatusFormat(option, fallback string) string {
	return "#{?@bp-" + option + ",#{@bp-" + option + "}," + fallback + "}"
}

// ConfigureLocalBar changes only this bp-owned session's display. Explicit env
// keeps status jobs on the same installation even when a tmux server is older
// than the invoking terminal's PATH/BP_HOME. No global options or key bindings.
func ConfigureLocalBar(ctx context.Context, client *bptmux.Client, cfg config.Config, barEnabled bool, self, name string) error {
	env := "env BP_HOME=" + bptmux.ShellQuote(cfg.Home)
	for _, key := range []string{"HOME", "PATH", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "AGENTBOOK"} {
		if value, ok := os.LookupEnv(key); ok {
			env += " " + key + "=" + bptmux.ShellQuote(value)
		}
	}
	command := func(sub string) string {
		text := env + " " + bptmux.ShellQuote(self) + " " + sub + " " + bptmux.ShellQuote(name)
		return "#(" + strings.ReplaceAll(text, "#", "##") + ")"
	}
	mouse := "off"
	if cfg.LocalMouse {
		mouse = "on"
	}
	options := [][2]string{{"mouse", mouse}}
	// The status line is the bar module's; mouse belongs to the session.
	if barEnabled {
		options = append(options, LocalBarOptions(command)...)
	}
	for _, option := range options {
		if err := client.SetOption(ctx, "="+name+":", option[0], option[1]); err != nil {
			return fmt.Errorf("configure bp bar for %s: %w", name, err)
		}
	}
	if cfg.LocalMouse {
		// Allow alt-screen TUIs (such as agy) to forward OSC 52 clipboard
		// copies and OSC 9 notifications through tmux 3.3+. Best-effort so
		// older tmux versions without allow-passthrough still succeed.
		_ = client.SetOption(ctx, "="+name+":", "allow-passthrough", "on")
	}
	return nil
}

func (s *Service) selfExecutable() (string, error) {
	if s.executable != nil {
		return s.executable()
	}
	return os.Executable()
}

func (s *Service) keepalive(ctx context.Context) error {
	fleet, err := book.LoadFleet(book.Paths(s.config.Agentbooks))
	if err != nil {
		return err
	}
	name := fleet.Root
	if s.tmux.HasSession(ctx, name) {
		return nil
	}
	agent := fleet.Agents[name]
	// No guessed cwd, harness, permissions or fresh conversation after a crash.
	if agent.Launch == nil {
		return fmt.Errorf("keepalive: %s has no recorded launch; manual recovery required", name)
	}
	opts := *agent.Launch
	opts.NoPrompt, opts.Legacy, opts.Resume = true, s.config.Legacy, true
	opts.RemoteControl = s.config.RemoteControlOnOpen
	if opts.Agy {
		if opts.ResumeID == "" {
			opts.ResumeID = book.AgyConversation(agent)
		}
		opts.ResumeID = strings.ToLower(opts.ResumeID)
		if opts.ResumeID == "" {
			return fmt.Errorf("keepalive: %s has no recorded Antigravity conversation", name)
		}
	}
	if opts.Codex && s.config.CodexDisabled() {
		// Refusing would leave the coordinator down; the record is the
		// operator's to change (bp doctor lists it).
		s.log.Printf("keepalive: %s is relaunched as Codex from its recorded launch although codex.disabled is set", name)
	}
	if opts.Codex {
		if opts.ResumeID == "" {
			return fmt.Errorf("keepalive: %s has no recorded Codex thread", name)
		}
		opts.Resume = true
	}
	dir := book.FirstPath(agent.Folder)
	if dir == "" {
		return fmt.Errorf("keepalive: %s has no workspace", name)
	}
	s.keepaliveAccount(fleet, name, &opts)
	if opts.IsClaude() && opts.ResumeID == "" {
		path, err := bptmux.ResolveSessionPath(opts.ProjectsRoot(), dir, name, "")
		if err != nil {
			return fmt.Errorf("keepalive: %s: %w", name, err)
		}
		opts.ResumeID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	if opts.Agy || opts.Codex {
		if err := s.keepaliveNativeEnv(&opts); err != nil {
			return fmt.Errorf("keepalive: %s: %w", name, err)
		}
	}
	if err := opts.Validate(); err != nil {
		return fmt.Errorf("keepalive: %s: %w", name, err)
	}
	// Use the same managed launcher as bp open so runtime observation
	// (--settings / bp _observe), bp _local-worker, localRuntime and the tmux
	// bar are wired up on revive too.
	if (!s.config.Legacy || opts.Agy) && !opts.Hermes && opts.Remote == "" {
		self, err := s.selfExecutable()
		if err != nil {
			return fmt.Errorf("keepalive: resolve bp executable: %w", err)
		}
		opts.Launcher = ManagedLauncherEnv(s.config.Home) + opts.NativeEnv
		opts.Launcher += " " + bptmux.ShellQuote(self) + " _open-session " + bptmux.ShellQuote(name) + " " + opts.Harness()
	}
	// If an agy conversation id was recovered from local state, persist it
	// before launch so _open-session can pin the conversation file.
	persistedLaunch := false
	if opts.Agy && opts.ResumeID != agent.Launch.ResumeID {
		if err := book.SetStatus(s.config.Agentbooks, name, "opening", dir, book.Registration{Launch: &opts}); err != nil {
			return err
		}
		persistedLaunch = true
	}
	if err := s.tmux.Open(ctx, name, dir, opts, func(message string) { s.log.Print(message) }); err != nil {
		if persistedLaunch && ctx.Err() == nil && !s.tmux.HasSession(ctx, name) {
			if backErr := book.SetStatus(s.config.Agentbooks, name, "closed", dir, book.Registration{}); backErr != nil {
				return errors.Join(err, backErr)
			}
		}
		return err
	}
	s.applyKeepaliveBar(ctx, name)
	reg := book.Registration{}
	if opts.Launcher == "" {
		reg.ClearLocal = true
	}
	return book.SetStatus(s.config.Agentbooks, name, "open", dir, reg)
}

func (s *Service) applyKeepaliveBar(ctx context.Context, name string) {
	if s.config.Legacy {
		return
	}
	self, err := s.selfExecutable()
	if err != nil {
		s.log.Printf("keepalive: configure bp bar for %s: %v", name, err)
		return
	}
	if err := ConfigureLocalBar(ctx, s.tmux, s.config, s.module(modules.Bar), self, name); err != nil {
		s.log.Printf("keepalive: %v", err)
	}
}

func (s *Service) keepaliveNativeEnv(opts *bptmux.OpenOptions) error {
	cli := opts.Harness()
	if cli != "agy" && cli != "codex" {
		return nil
	}
	n := max(1, opts.NativeAccount)
	if cli == "codex" && opts.Remote != "" {
		if n > 1 {
			return errors.New("remote Codex runs on account 1 only")
		}
		return nil
	}
	home, err := userhome.Dir()
	if err != nil {
		return err
	}
	key, base := "HOME", home
	if baseEnv := os.Getenv("BP_AGY_BASE_HOME"); filepath.IsAbs(baseEnv) {
		base = baseEnv
	}
	if cli == "codex" {
		key = "CODEX_HOME"
		switch {
		case filepath.IsAbs(os.Getenv("BP_CODEX_BASE_HOME")):
			base = os.Getenv("BP_CODEX_BASE_HOME")
		case os.Getenv("CODEX_HOME") != "":
			base, err = filepath.Abs(os.Getenv("CODEX_HOME"))
			if err != nil {
				return err
			}
		default:
			base = filepath.Join(base, ".codex")
		}
	}
	profileHome := base
	if n > 1 {
		if !filepath.IsAbs(s.config.StateDir) {
			return errors.New("invalid account slot or missing bp state directory")
		}
		profileHome = filepath.Join(s.config.StateDir, "native-accounts", strconv.Itoa(os.Getuid()), cli, strconv.Itoa(n))
		info, err := os.Lstat(profileHome)
		if os.IsNotExist(err) {
			return fmt.Errorf("unknown %s account %d, run bp account %s login %d", cli, n, cli, n)
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			return fmt.Errorf("unsafe %s account %d directory: expected a private directory owned by this user", cli, n)
		}
	}
	entries := []string{
		key + "=" + profileHome,
		"BP_" + strings.ToUpper(cli) + "_BASE_HOME=" + base,
	}
	if cli == "agy" {
		policy, ok := os.LookupEnv("BP_AGY_BASE_STORAGE")
		if !ok {
			policy = os.Getenv("AGY_CLI_FORCE_FILE_TOKEN_STORAGE")
		}
		entries = append(entries, "BP_AGY_BASE_STORAGE="+policy)
		effective := policy
		if n > 1 {
			effective = "true"
		}
		entries = append(entries, "AGY_CLI_FORCE_FILE_TOKEN_STORAGE="+effective)
	}
	var prefix string
	for _, entry := range entries {
		k, v, _ := strings.Cut(entry, "=")
		prefix += " " + k + "=" + bptmux.ShellQuote(v)
	}
	opts.NativeEnv = prefix
	return nil
}
