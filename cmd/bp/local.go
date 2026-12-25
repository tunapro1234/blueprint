package main

import (
	"blueprint/internal/modules"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"blueprint/internal/book"
	"blueprint/internal/cache"
	"blueprint/internal/identity"
	bptmux "blueprint/internal/tmux"
	"blueprint/internal/userhome"
)

func localHarness(name string) bool {
	return name == "codex" || name == "claude" || name == "opencode" || name == "agy" || name == "hermes" || name == "custom"
}

// Administrative and batch commands must retain their pipes and exit status.
func batchCommand(harness string, args []string) bool {
	if harness == "agy" {
		return bptmux.AgyBatch(args)
	}
	for _, arg := range args {
		if arg == "--help" || arg == "-h" || arg == "--version" || arg == "-v" || (harness == "claude" && (arg == "-p" || arg == "--print")) {
			return true
		}
	}
	if len(args) == 0 {
		return false
	}
	commands := map[string]string{
		"codex":    " exec e review login logout mcp mcp-server app-server completion sandbox debug apply cloud features ",
		"claude":   " auth mcp doctor install update upgrade plugin plugins setup-token ",
		"opencode": " run serve web auth models mcp agent acp github export import stats upgrade uninstall debug ",
		"hermes":   " setup model tools config doctor update version ",
	}
	values := map[string]string{
		"codex":    " -c --config -m --model -p --profile -C --cd -i --image -a --ask-for-approval -s --sandbox --remote --enable --disable --add-dir ",
		"claude":   " --model --effort --permission-mode --settings --setting-sources --append-system-prompt --system-prompt --output-format --input-format ",
		"opencode": " -m --model --agent --port --hostname --log-level ",
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return false
		}
		if strings.HasPrefix(arg, "-") {
			if strings.Contains(values[harness], " "+arg+" ") {
				i++
			}
			continue
		}
		return strings.Contains(commands[harness], " "+arg+" ")
	}
	return false
}

func terminal(file *os.File) bool {
	probe := exec.Command("/bin/sh", "-c", "test -t 0")
	probe.Stdin = file
	return probe.Run() == nil
}

func quoteShell(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }

func (a *app) nativeFallback(program, harness string, args []string, reason string) error {
	hint := "command " + harness
	if harness == "claude" {
		for _, arg := range args {
			if arg == "-c" || arg == "--continue" {
				hint += " -c"
				break
			}
		}
	}
	if a.err != nil {
		fmt.Fprintf(a.err, "bp: managed session unavailable (%s); falling back to native CLI. Escape hatch: %s\n", reason, hint)
	}
	argv := append([]string{program}, args...)
	if a.execNative != nil {
		return a.execNative(program, argv, os.Environ())
	}
	return syscall.Exec(program, argv, os.Environ())
}

func (a *app) interactiveTerminal() bool {
	if a.interactive != nil {
		return a.interactive()
	}
	return terminal(os.Stdin) && terminal(a.out)
}

func (a *app) initLocalBook() error {
	if a.config.Legacy {
		return fmt.Errorf("bp run/setup is for local installations; use bp open here, or set a separate BP_HOME")
	}
	paths := book.Paths(a.config.Agentbooks)
	if len(paths) == 0 {
		return fmt.Errorf("agentbook is not configured")
	}
	if err := os.MkdirAll(filepath.Dir(paths[0]), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(paths[0], os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString("{\"orchestrator\":\"local\",\"agents\":[]}\n")
	return errors.Join(err, f.Close())
}

func (a *app) localRun(args []string) error {
	name, parent, role := "", "", ""
	accountSelector := ""
	nameExplicit, adopt, allowCodex := false, false, false
	lifetime := book.LifetimePersistent
	if a.config.Lifecycle.EphemeralDefault {
		lifetime = book.LifetimeEphemeral
	}
	lifetimeExplicit := false
	// bp's own options come before the harness; everything after it belongs to
	// the native CLI. --parent/--role mirror bp open, so a coordinator can
	// launch with native flags AND place the agent in the right tree (#23).
options:
	for len(args) > 0 {
		switch args[0] {
		case "--account":
			if len(args) < 2 || args[1] == "" || accountSelector != "" {
				return fmt.Errorf("--account requires one account selector")
			}
			accountSelector = args[1]
		case "--name":
			if len(args) < 2 {
				return fmt.Errorf("--name requires an agent name")
			}
			name, nameExplicit = args[1], true
		case "--parent":
			if len(args) < 2 {
				return fmt.Errorf("--parent requires an agent name")
			}
			parent = args[1]
		case "--role":
			if len(args) < 2 {
				return fmt.Errorf("--role requires role text")
			}
			role = args[1]
		case "--adopt":
			adopt = true
			args = args[1:]
			continue
		case "--allow-codex":
			allowCodex = true
			args = args[1:]
			continue
		case "--ephemeral":
			lifetime, lifetimeExplicit = book.LifetimeEphemeral, true
			args = args[1:]
			continue
		case "--persistent":
			lifetime, lifetimeExplicit = book.LifetimePersistent, true
			args = args[1:]
			continue
		default:
			break options
		}
		args = args[2:]
	}
	if len(args) == 0 || !localHarness(args[0]) {
		return fmt.Errorf("usage: bp run [--account N|default] [--name <name>] [--parent <name>] [--role <text>] [--ephemeral|--persistent] [--adopt] [--allow-codex] <codex|claude|opencode|hermes|agy> [arguments...]")
	}
	if adopt && !nameExplicit {
		return fmt.Errorf("--adopt requires --name so the thread has an explicit destination")
	}
	if args[0] == "codex" && a.config.CodexDisabled() && !allowCodex {
		return codexDisabledError("bp run codex")
	}
	slot := 0
	var profiles nativeProfiles
	if args[0] == "codex" || args[0] == "agy" {
		var err error
		profiles, err = a.nativeProfiles(args[0])
		if err != nil {
			return err
		}
		remote := args[0] == "codex" && parseCodexResume(args[1:]).remote
		launch := nativeLaunch(args[0], args[1:])
		pin, err := a.nativeThreadSlot(args[0], launch.ResumeID)
		if err != nil {
			return err
		}
		slot, err = profiles.resolve(accountSelector, pin, remote)
		if err != nil {
			return err
		}
		restore, err := profiles.enter(slot, a.config.Home)
		if err != nil {
			return err
		}
		defer restore()
	} else if accountSelector != "" {
		return fmt.Errorf("bp run --account supports agy and codex")
	}
	programName := args[0]
	if programName == "custom" {
		if len(args) < 2 {
			return fmt.Errorf("bp run custom requires an executable")
		}
		programName = args[1]
		args = append([]string{"custom"}, args[2:]...)
	}
	nativeArgs := append([]string(nil), args[1:]...)
	program, err := exec.LookPath(programName)
	if err != nil {
		return fmt.Errorf("install %s first: %w", args[0], err)
	}
	program, err = filepath.Abs(program)
	if err != nil {
		return err
	}
	if os.Getenv("TMUX") != "" || !a.interactiveTerminal() || batchCommand(args[0], args[1:]) {
		if adopt {
			return fmt.Errorf("--adopt requires a managed interactive bp run outside tmux")
		}
		return syscall.Exec(program, append([]string{program}, args[1:]...), os.Environ())
	}
	a.updateNotice()
	if _, err := exec.LookPath(a.tmux.Bin); err != nil {
		return a.nativeFallback(program, programName, nativeArgs, "tmux is unavailable")
	}
	if name != "" && (!identity.ValidName(name) || len(name) > 64) {
		return fmt.Errorf("invalid agent name: %s", name)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	logicalCWD := cwd
	cwd = physicalPath(cwd)
	if err := a.initLocalBook(); err != nil {
		return err
	}
	var resumeGuard *localResumeGuard
	resumeThread := ""
	if args[0] == "codex" {
		resolved, guard, existing, handled, err := a.routeCodexResume(args[1:], cwd)
		if err != nil {
			if errors.Is(err, errManagedSessionUnavailable) {
				return a.nativeFallback(program, programName, nativeArgs, err.Error())
			}
			return err
		}
		if guard != nil {
			defer guard.close()
		}
		if existing != "" {
			if nameExplicit && name != existing {
				guard.close()
				return fmt.Errorf("Codex thread %s is held by live tmux session %s; use bp attach %s", guard.thread, existing, existing)
			}
			if err := a.recordClaudeResume(guard); err != nil {
				return err
			}
			guard.close()
			return a.attachLocal(existing)
		}
		if handled {
			return nil
		}
		if guard != nil {
			resumeThread = guard.thread
			if name == "" && guard.name != "" {
				name = guard.name
			}
			resumeGuard = guard
			if guard.cwd != "" {
				cwd = guard.cwd
			}
			args = append([]string{"codex"}, resolved...)
		}
	}
	if args[0] == "claude" {
		thread, resolved, err := claudeResumeArgs(args[1:], logicalCWD, bptmux.ClaudeProjectsRoot())
		if err != nil {
			return err
		}
		if thread != "" {
			resumeThread = thread
			var existing string
			resumeGuard, existing, err = a.guardClaudeResume(thread, name, cwd)
			if err != nil {
				if errors.Is(err, errManagedSessionUnavailable) {
					return a.nativeFallback(program, programName, nativeArgs, err.Error())
				}
				return err
			}
			defer resumeGuard.close()
			if existing != "" {
				if nameExplicit && name != existing {
					resumeGuard.close()
					return fmt.Errorf("Claude conversation %s is held by live tmux session %s; use bp attach %s", thread, existing, existing)
				}
				resumeGuard.close()
				return a.attachLocal(existing)
			}
			name = resumeGuard.name
			args = append([]string{"claude"}, resolved...)
		}
	}
	if args[0] == "agy" {
		resumeThread = nativeLaunch("agy", args[1:]).ResumeID
		if resumeThread != "" && !nameExplicit {
			bindings, err := book.ThreadBindings(a.config.Agentbooks, resumeThread)
			if err != nil {
				return err
			}
			if len(bindings) > 0 {
				return fmt.Errorf("agy conversation %s is registered to %s; use bp attach %s", resumeThread, bindings[0].Name, bindings[0].Name)
			}
		}
	}
	if adopt && resumeThread == "" {
		return fmt.Errorf("--adopt requires a resolved resume thread")
	}
	if resumeThread != "" {
		if nameExplicit {
			if err := a.checkThreadBinding(name, resumeThread, adopt); err != nil {
				return err
			}
			if adopt {
				if err := a.adoptThreadBinding(name, resumeThread); err != nil {
					return err
				}
			}
		} else {
			existing, attach, err := a.adoptNativeThread(resumeThread, name)
			if err != nil {
				return err
			}
			if existing != "" {
				name = existing
				if resumeGuard != nil {
					resumeGuard.close()
				}
				if attach {
					return a.attachLocal(existing)
				}
			}
		}
	}
	if name == "" {
		var suffix [3]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return err
		}
		folder := strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
				return r
			}
			return '-'
		}, filepath.Base(cwd))
		if len(folder) > 28 {
			folder = folder[:28]
		}
		name = args[0] + "-" + folder + "-" + hex.EncodeToString(suffix[:])
	}
	if resumeGuard != nil {
		resumeGuard.name = name
	}
	if err := a.initLocalBook(); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if archived, err := book.IsArchived(a.config.Agentbooks, name); err != nil {
		return err
	} else if archived {
		return a.nativeFallback(program, programName, nativeArgs, name+" is archived")
	}
	if parent != "" {
		fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
		if err != nil {
			return err
		}
		if _, ok := fleet.Agents[parent]; !ok || parent == name {
			return fmt.Errorf("unknown parent: %s", parent)
		}
	}
	// Only our window runs this launcher. Exiting the agent exits the pane;
	// there is no interactive shell underneath it and no global tmux changes.
	harnessArgs := args[1:]
	if args[0] == "claude" && !claudeKeepsTitle(harnessArgs) {
		// Title a new session with the bp name before Remote Control
		// attaches, so the Claude app does not list it under a random title.
		harnessArgs = append([]string{"--name", name}, harnessArgs...)
	}
	cliArgs, observationPath, err := a.prepareLocalObservation(args[0], harnessArgs)
	if err != nil {
		return err
	}
	exitDir := filepath.Dir(observationPath)
	if observationPath == "" {
		root := filepath.Join(a.config.StateDir, "local")
		if err := os.MkdirAll(root, 0700); err != nil {
			return err
		}
		exitDir, err = os.MkdirTemp(root, "run-")
		if err != nil {
			return err
		}
	}
	exitReport := filepath.Join(exitDir, "exit.json")
	command := []string{self, "_session", name, args[0], observationPath, program}
	command = append(command, cliArgs...)
	for index := range command {
		command[index] = quoteShell(command[index])
	}
	// Placement travels on the launcher's own environment, not the session's,
	// so nothing else started in this tmux session inherits it.
	lifetimeUpdate := ""
	if lifetimeExplicit {
		lifetimeUpdate = "1"
	}
	command = append([]string{"env", "BP_RUN_PARENT=" + quoteShell(parent), "BP_RUN_ROLE=" + quoteShell(role), "BP_RUN_LIFETIME=" + quoteShell(lifetime), "BP_RUN_LIFETIME_UPDATE=" + quoteShell(lifetimeUpdate)}, command...)
	argv := []string{"new-session", "-s", name, "-c", cwd, "-e", "BP_EXIT_REPORT=" + exitReport}
	if resumeGuard != nil {
		argv = append(argv, "-d")
	}
	for _, key := range []string{"BP_HOME", "PATH", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "AGENTBOOK"} {
		value, ok := os.LookupEnv(key)
		if key == "BP_HOME" {
			value, ok = a.config.Home, true
		}
		if ok {
			argv = append(argv, "-e", key+"="+value)
		}
	}
	if slot != 0 {
		command[0] = "env BP_NATIVE_SLOT=" + strconv.Itoa(slot) + profiles.prefix(slot)
	}
	argv = append(argv, "exec "+strings.Join(command, " "))
	fmt.Fprintf(a.out, "bp: %s — messages: bp msg %s <text>\n", name, name)
	cmd := exec.Command(a.tmux.Bin, argv...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, a.out, a.err
	if err := cmd.Run(); err != nil {
		return err
	}
	if resumeGuard != nil {
		if err := a.recordClaudeResume(resumeGuard); err != nil {
			return err
		}
		resumeGuard.close()
		if err := a.attachLocal(name); err != nil {
			return err
		}
	}
	return a.reportLocalExit(exitReport)
}

// localSession replaces itself with the CLI. tmux sees the real harness as its
// foreground process, and no supervising shell remains when that process exits.
func (a *app) localSession(args []string) error {
	return a.startLocalSession(args, false)
}

// managedSession uses the same lifetime, observations and bar as bp run,
// preserving the hierarchy already registered by bp open.
func (a *app) managedSession(args []string) error {
	if len(args) != 3 || (args[1] != "codex" && args[1] != "claude" && args[1] != "opencode" && args[1] != "agy") || !identity.ValidName(args[0]) {
		return fmt.Errorf("invalid managed session")
	}
	var extra []string
	var path string
	var err error
	if args[1] != "agy" || !strings.Contains(args[2], "--settings") {
		extra, path, err = a.prepareLocalObservation(args[1], nil)
		if err != nil {
			return err
		}
	}
	command := args[2]
	// Claude observes through its --settings layer (a SessionStart hook and the
	// status line), which bp open never passed: its panes had no run file and
	// no worker, so their records stayed "opening" forever (#10).
	for _, arg := range extra {
		command += " " + quoteShell(arg)
	}
	exitDir := filepath.Dir(path)
	if path == "" {
		root := filepath.Join(a.config.StateDir, "local")
		if err := os.MkdirAll(root, 0700); err != nil {
			return err
		}
		exitDir, err = os.MkdirTemp(root, "run-")
		if err != nil {
			return err
		}
	}
	if err := os.Setenv("BP_EXIT_REPORT", filepath.Join(exitDir, "exit.json")); err != nil {
		return err
	}
	// A non-interactive sh: the user's `alias claude=…` / `alias codex=…` are
	// not expanded, so the harness receives exactly bp's argument list (#10).
	return a.startLocalSession([]string{args[0], args[1], path, "/bin/sh", "-c", "exec env " + command}, true)
}

func (a *app) startLocalSession(args []string, managed bool) error {
	if len(args) < 4 || os.Getenv("TMUX") == "" || !identity.ValidName(args[0]) || !localHarness(args[1]) || !filepath.IsAbs(args[3]) {
		return fmt.Errorf("invalid internal session invocation")
	}
	name := args[0]
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	cwd = physicalPath(cwd)
	serverAgy := managed && a.config.Legacy && args[1] == "agy"
	if !serverAgy {
		if err := a.initLocalBook(); err != nil {
			return err
		}
	}
	owner := exec.Command(a.tmux.Bin, "set-environment", "-t", "="+name, "BP_HOME", a.config.Home)
	if output, err := owner.CombinedOutput(); err != nil {
		return fmt.Errorf("record session installation: %w: %s", err, output)
	}
	cmd := exec.Command(a.tmux.Bin, "set-option", "-w", "-t", "="+name+":", "remain-on-exit", "off")
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("configure own pane: %w: %s", err, output)
	}
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return err
	}
	var local *cache.LocalBinding
	if args[2] != "" {
		nativeHome := os.Getenv("CODEX_HOME")
		if nativeHome == "" {
			userHome, _ := userhome.Dir()
			nativeHome = filepath.Join(userHome, ".codex")
		}
		if absolute, err := filepath.Abs(nativeHome); err == nil {
			nativeHome = absolute
		}
		if realHome, err := filepath.EvalSymlinks(nativeHome); err == nil {
			nativeHome = realHome
		}
		localCWD := cwd
		if realCWD, err := filepath.EvalSymlinks(cwd); err == nil {
			localCWD = realCWD
		}
		local = &cache.LocalBinding{Path: args[2], PID: os.Getpid(), Harness: args[1], Home: nativeHome, CWD: localCWD}
		if args[1] == "agy" {
			agyHome := os.Getenv("HOME")
			if agyHome == "" {
				agyHome, _ = userhome.Dir()
			}
			if absolute, err := filepath.Abs(agyHome); err == nil {
				agyHome = absolute
			}
			if realHome, err := filepath.EvalSymlinks(agyHome); err == nil {
				agyHome = realHome
			}
			local.Home = agyHome
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(args[2]), "pid"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			return err
		}
	}
	reg := book.Registration{Local: local, ClearLocal: local == nil, Lifetime: os.Getenv("BP_RUN_LIFETIME"), UpdateLifetime: os.Getenv("BP_RUN_LIFETIME_UPDATE") == "1"}
	reg.Parent, reg.Role = localPlacement(fleet, name, os.Getenv("BP_RUN_PARENT"), os.Getenv("BP_RUN_ROLE"))
	os.Unsetenv("BP_RUN_PARENT")
	os.Unsetenv("BP_RUN_ROLE")
	os.Unsetenv("BP_RUN_LIFETIME")
	os.Unsetenv("BP_RUN_LIFETIME_UPDATE")
	slot := os.Getenv("BP_NATIVE_SLOT")
	os.Unsetenv("BP_NATIVE_SLOT")
	if managed {
		reg.Role, reg.Parent = "", ""
	} else if launch := nativeLaunch(args[1], recordedSessionArgs(args)); launch != nil {
		if (launch.Codex || launch.Agy) && slot != "" {
			launch.NativeAccount, err = nativeSlot(slot)
			if err != nil {
				return err
			}
		}
		// bp open records its own launch; a bp run launch recorded nothing, so
		// the next bp open --resume dropped model, effort and permission mode
		// (#25). A fresh conversation keeps the id already on record.
		stored := fleet.Agents[name].Launch
		if launch.ResumeID == "" && stored != nil && !launch.Agy && (launch.Codex || launch.IsClaude()) &&
			launchHarnessName(*stored) == args[1] && max(1, stored.NativeAccount) == max(1, launch.NativeAccount) {
			launch.ResumeID, launch.Resume = stored.ResumeID, stored.Resume
		}
		reg.Launch = launch
	}
	if local != nil && local.Harness == "agy" {
		launch := reg.Launch
		if managed {
			launch = fleet.Agents[name].Launch
		}
		if launch != nil && launch.Agy && launch.ResumeID != "" {
			if _, err := pinAgyConversation(local.Path, launch.ResumeID); err != nil {
				return err
			}
		}
	}
	if err := book.SetStatus(a.config.Agentbooks, name, "open", cwd, reg); err != nil {
		return err
	}
	defer book.SetStatus(a.config.Agentbooks, name, "closed", "", book.Registration{}) // exec failure only
	if serverAgy {
		return execSession(name, args)
	}
	if err := a.configureLocalBar(name); err != nil {
		return err
	}
	if err := os.MkdirAll(a.config.StateDir, 0700); err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(a.config.StateDir, "local-delivery.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	self, err := os.Executable()
	if err != nil {
		return err
	}
	worker := exec.Command(self, "_local-worker", name, strconv.Itoa(os.Getpid()), args[1])
	worker.Stdout, worker.Stderr = log, log
	worker.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := worker.Start(); err != nil {
		return err
	}
	// The worker belongs to this process, whose PID exec preserves. It exits
	// when its parent dies, even if the terminal was detached in the meantime.
	_ = worker.Process.Release()
	// Retain the final frame until our worker records the native exit. Clean
	// exits are closed too; this never leaves an interactive shell underneath.
	if err := a.tmux.SetOption(a.ctx, "="+name+":", "remain-on-exit", "on"); err != nil {
		return err
	}
	return execSession(name, args)
}

func execSession(name string, args []string) error {
	// A tmux server started from inside a Claude Code command passes that
	// session's identity to every pane; the agent would inherit a foreign
	// session id and run with transcript saving off.
	env, _ := bptmux.ScrubClaudeSessionEnv(os.Environ())
	env = append(env, "BP_SESSION="+name, "AGENT="+name)
	return syscall.Exec(args[3], args[3:], env)
}

// localPlacement decides the parent and role a bp run registration writes;
// empty means "leave what is on record". Explicit --parent/--role win. A
// relaunch keeps the placement already on record — resetting it to the root
// silently moved agents out of their tree (#23). A new record starts under the
// root as a "local CLI".
func localPlacement(fleet book.Fleet, name, parent, role string) (string, string) {
	existing, known := fleet.Agents[name]
	if parent == "" && (!known || existing.Parent == "") && name != fleet.Root {
		parent = fleet.Root
	}
	if role == "" && (!known || existing.Role == "") {
		role = "local CLI"
	}
	return parent, role
}

// configureLocalBar changes only this bp-owned session's display. Explicit env
// keeps status jobs on the same installation even when a tmux server is older
// than the invoking terminal's PATH/BP_HOME. No global options or key bindings.
func (a *app) configureLocalBar(name string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	env := "env BP_HOME=" + quoteShell(a.config.Home)
	for _, key := range []string{"HOME", "PATH", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "AGENTBOOK"} {
		if value, ok := os.LookupEnv(key); ok {
			env += " " + key + "=" + quoteShell(value)
		}
	}
	command := func(sub string) string {
		text := env + " " + quoteShell(self) + " " + sub + " " + quoteShell(name)
		return "#(" + strings.ReplaceAll(text, "#", "##") + ")"
	}
	mouse := "off"
	if a.config.LocalMouse {
		mouse = "on"
	}
	options := [][2]string{{"mouse", mouse}}
	// The status line is the bar module's; mouse belongs to the session.
	if a.moduleEnabled(modules.Bar) {
		options = append(options, localBarOptions(command)...)
	}
	for _, option := range options {
		if err := a.tmux.SetOption(a.ctx, "="+name+":", option[0], option[1]); err != nil {
			return fmt.Errorf("configure bp bar for %s: %w", name, err)
		}
	}
	return nil
}

func localBarOptions(command func(string) string) [][2]string {
	return [][2]string{
		{"status", "on"}, {"status-style", "bg=" + barGap + ",fg=colour231"},
		{"status-left", localBarStatusFormat("name", command("name"))}, {"status-right", localBarStatusFormat("bar", command("bar"))},
		{"status-left-length", "48"}, {"status-right-length", "120"}, {"status-interval", "2"},
	}
}

// clearLocalBars removes the bar from bp's own sessions after bp disable bar;
// the sessions fall back to the user's global status line.
func (a *app) clearLocalBars() error {
	if a.tmux == nil {
		return nil
	}
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return err
	}
	names := []string{"@bp-name", "@bp-bar"}
	for _, option := range localBarOptions(func(string) string { return "" }) {
		names = append(names, option[0])
	}
	for name, agent := range fleet.Agents {
		if !a.tmux.HasSession(a.ctx, name) || (!a.config.Legacy && !a.ownsLocalSession(name, agent)) {
			continue
		}
		for _, option := range names {
			_ = a.tmux.UnsetOption(a.ctx, "="+name+":", option)
		}
	}
	return nil
}

func localBarStatusFormat(option, fallback string) string {
	return "#{?@bp-" + option + ",#{@bp-" + option + "}," + fallback + "}"
}

// ownsLocalSession is display/lifecycle provenance, never sender authority.
// A role describes the work and must not opt a session out of maintenance.
func (a *app) ownsLocalSession(name string, agent book.Agent) bool {
	if a.config.Legacy || a.tmux == nil {
		return false
	}
	if agent.Local != nil {
		rel, err := filepath.Rel(filepath.Join(a.config.StateDir, "local"), agent.Local.Path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return false
		}
		process, err := a.tmux.PaneProcess(a.ctx, name)
		return err == nil && process.PID == agent.Local.PID && process.PID > 0
	}
	// Older or observation-disabled bp run sessions carry their installation
	// on the tmux session even though they have no structured LocalBinding.
	out, err := exec.CommandContext(a.ctx, a.tmux.Bin, "show-environment", "-t", "="+name, "BP_HOME").Output()
	return err == nil && strings.TrimSpace(string(out)) == "BP_HOME="+a.config.Home
}

func (a *app) refreshLocalBars() error {
	if a.tmux == nil {
		return nil
	}
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return err
	}
	for name, agent := range fleet.Agents {
		if !a.tmux.HasSession(a.ctx, name) || !a.ownsLocalSession(name, agent) {
			continue
		}
		if err := a.configureLocalBar(name); err != nil {
			return err
		}
		if agent.Local == nil && a.config.LocalObservation {
			fmt.Fprintf(a.out, "%s: automatic model/context observation starts on its next CLI launch; the running session was preserved.\n", name)
		}
	}
	return nil
}

func (a *app) localWorker(args []string) error {
	if (len(args) != 2 && len(args) != 3) || !identity.ValidName(args[0]) {
		return fmt.Errorf("invalid local worker")
	}
	parent, err := strconv.Atoi(args[1])
	if err != nil || parent <= 1 {
		return fmt.Errorf("invalid worker parent")
	}
	if a.config.P2P != nil && a.config.P2P.Enabled {
		if err := a.ensureP2P(); err != nil {
			fmt.Fprintln(a.err, "p2p:", err)
		}
	}
	defer func() {
		harness := "CLI"
		if len(args) == 3 {
			harness = args[2]
		}
		name := a.localWorkerName(parent)
		if name == "" {
			return
		}
		a.finishLocalExit(name, parent, harness, os.Getenv("BP_EXIT_REPORT"))
		if err := book.SetStatus(a.config.Agentbooks, name, "closed", "", book.Registration{}); err != nil {
			fmt.Fprintln(a.err, "record closed session:", err)
		} else if a.config.Lifecycle.ArchiveOnClose {
			for _, result := range a.archiveClosedEphemerals() {
				fmt.Fprintln(a.err, result)
			}
		}
	}()
	ctx, cancel := context.WithCancel(a.ctx)
	defer cancel()
	a.ctx = ctx
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for os.Getppid() == parent {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
		cancel()
	}()
	defer func() { cancel(); <-done }()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			a.dispatchNow()
		}
	}
}

// The pane can be renamed while the native process keeps its PID. Resolve the
// current registration at exit, never recreate the launch-time name.
func (a *app) localWorkerName(parent int) string {
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return ""
	}
	// The inherited pane ID is only a locator; verify the native process PID.
	out, err := exec.Command(a.tmux.Bin, "display-message", "-p", "-t", os.Getenv("TMUX_PANE"), "#{pane_pid}\t#{session_name}").Output()
	if err == nil {
		fields := strings.Split(strings.TrimSpace(string(out)), "\t")
		if len(fields) == 2 && fields[0] == strconv.Itoa(parent) && identity.ValidName(fields[1]) {
			if _, ok := fleet.Agents[fields[1]]; ok {
				return fields[1]
			}
		}
	}
	found := ""
	for name, entry := range fleet.Agents {
		if entry.Local != nil && entry.Local.PID == parent {
			if found != "" {
				return ""
			}
			found = name
		}
	}
	if found != "" {
		return found
	}

	return ""
}

// claudeKeepsTitle reports whether bp must leave the Claude session title
// alone: the user named the session, or continues/resumes a conversation that
// already has its own title (the native picker included).
func claudeKeepsTitle(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		switch name, _, _ := strings.Cut(arg, "="); name {
		case "--name", "-n", "-c", "--continue", "-r", "--resume", "--fork-session", "--from-pr":
			return true
		}
	}
	return false
}
