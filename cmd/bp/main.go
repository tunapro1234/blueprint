package main

import (
	"blueprint/internal/messagetext"
	"blueprint/internal/modules"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"blueprint/internal/api"
	"blueprint/internal/audit"
	"blueprint/internal/book"
	"blueprint/internal/buildinfo"
	bpcache "blueprint/internal/cache"
	"blueprint/internal/codexauth"
	"blueprint/internal/codexrpc"
	"blueprint/internal/compositor"
	bpconfig "blueprint/internal/config"
	"blueprint/internal/daemon"
	"blueprint/internal/dashboard"
	"blueprint/internal/delivery"
	"blueprint/internal/fed"
	"blueprint/internal/guard"
	"blueprint/internal/identity"
	"blueprint/internal/monitorcli"
	"blueprint/internal/msgq"
	"blueprint/internal/ntfy"
	"blueprint/internal/p2p"
	"blueprint/internal/pending"
	bptmux "blueprint/internal/tmux"
	"blueprint/internal/usagecli"
	"blueprint/internal/userhome"
	"blueprint/internal/wa"
	"blueprint/internal/windowmap"
	"blueprint/internal/worktree"
)

const usage = `blueprint (bp) — agent infrastructure CLI

bp version [--json] | bp update [--check] [--json] | bp doctor [--agent <name>] [--json]
bp update [--clis] [--models <from=to...>] [--all] [--agent <name>...] [--set-defaults] [--dry-run] [--yes] [--json]
bp archive <name> | bp archive --list [--json] | bp archive --stale [--dry-run] | bp restore <name>
bp status [--json] [--all] | bp tree [--all]
bp windows [--json] | bp windows watch
bp focus <agent>              # focus the agent's compositor window
bp color <agent> [--json|auto|color] # read HEX or set accent (blue, red, 0–255)
bp whoami                     # sender identity and authority evidence (JSON)
bp modules [--json]           # opt-in modules: sessions bar accounts wa ui monitor
bp enable <module> [--force] [--dry-run] | bp disable <module> [--dry-run]
                              # enable sessions [--shell bash|zsh] [--wrappers]
bp setup [--check|--disable]  # bp's own config and book; changes nothing else
bp uninstall [--purge [--yes]] [--dry-run] # remove what bp added; --purge also deletes its home
bp onboard [--cli <command>] [--prepare] [-- arguments...]
bp book [--json]              # configured books and coordinator
bp config path|check           # settings file location / validation
bp run [--name <name>] [--parent <name>] [--role <text>] [--ephemeral|--persistent] [--adopt] [--allow-codex] <codex|claude|opencode|hermes> [arguments...]
                              # bp open also accepts --opencode for managed sessions
bp open <name> <directory> [--ephemeral] [--worktree <topic>] [--parent <name>] [--role <text>] [--resume|--fresh] [--codex|--claude|--hermes|--opencode] [--allow-codex] [--remote unix://] [--thread <id>] [--rebind] [--adopt] [--no-sandbox] [--no-prompt] [--account <N|email|alias|default>] [--user <login>|--no-user] [-- <native flags>]
                             # --user: run a Claude agent as that Unix user (docs/non-root-agents.md); --no-user: back to bp's own
bp attach <agent> [--no-revive] # attach live or revive from its recorded launch
bp attach <agent>@<server>      # delegate the same command to a registered remote
bp schema export [<project-dir>] [--lead <agent>]
bp continue [<project-dir>] [--dry-run] [--yes]
bp history export [<project-dir>] [--agent <name>] [--keep N] [--stdout]
bp reparent <agent> <new-parent>
bp keep <name> | bp release <name>  # persistent / ephemeral lifetime
bp worktree add <repo-directory> <topic>
bp worktree list <repo-directory>
bp worktree rm <repo-directory> <topic> [--force]
bp close <name>
bp rename <old-name> <new-name> [--dry-run] [--no-retitle] [--archived]
                             # --no-retitle: skip Claude /rename and Codex native title;
                             # use for self-renames or an unavailable Codex thread binding.
                             # The Codex title stays old and bp warns after the rename.
                             # The Claude transcript keeps its old title until it types
                             # /rename <new>; CACHE and --resume depend on that title.
bp alias [<old> <new> [--for 14d] [--reason TEXT] | rm <old>]
                             # after a rename, bp msg <old> and BP_OWNER=<old> reach <new>
                             # until the alias ends (default 30d); listed by bp status
bp msg [--force|--force-busy] [--from <label>] <name> <message...>
                             # bp stamps a [sender] envelope; never write your own
                             # outside a pane: --from <label> shows as declared?:<label>
                             # (service:<unit>/<label> in a systemd unit); BP_OWNER=<agent>
                             # limits targets to that agent and the agents below it
                             # a /slash command goes bare, and only down the hierarchy
                             # --force-busy jumps the queue on a busy agent (root/bp/wa only)
bp announce [--now | --rate N] [--dry-run] [--] <message...>
                             # warm agents get it spread out, announce.ratePerMinute
                             # (default 6) per minute; --now reaches all of them at once,
                             # --rate N sets the rate for this one; cold or closed agents
                             # find it in their next digest. --now/--rate count only
                             # before the message; after it they are text
bp compact [--idle-hours N] [--min-ctx N] [--apply]   # policy: idle+full claude agents
bp compact --all [--min-age <minutes>] [--exclude <name,...>] [--apply]
                             # lists by default; nothing is sent without --apply
bp remote list [--json]
bp remote add <name> --host <host> [--port N] [--user <user>] [--identity <path>] [--transport mosh|ssh] [--mosh-ports <range>] [--elevate <command>]
bp remote rm <name>
bp remote [<agent>...]       # existing /remote-control action; list/add/rm are reserved
bp remote --off [--wait <duration>] [<agent>...]  # turn Remote Control off (all live Claude agents by default); waits for busy ones
bp shell <server> [agent]    # interactive remote shell, or remote bp attach
bp q [--retry] | bp qstat <channel-id> | bp qcancel <channel-id>...
bp qclear [--dry-run] <channel-id>  # erase bp's own unsent paste of that message from the composer
bp peek <name> [n]
bp answer <agent> [<option>]  # show the Claude selection blocking an agent, or pick an option (number or label)
bp wa send [--to <target>] [--reply <msgId>] [--from <label>] [--mention <jid|number>]... [--mention-all] <message...>
                             # --from states the sender outside tmux (cron, scripts);
                             # inside a pane the session name is the sender
bp wa edit [--from <label>] <msgId> <new text...>
                             # changes a message the bridge sent for you
bp wa read <target> [n] | bp wa chats
bp usage
bp tokens [--day YYYY-MM-DD | --since 7d] [--hours | --prompts] [--agent <name>] [--json]
bp tokens --fleet [--since 7d] [--per-seat-usd N [--seats M]] [--json]
bp tokens collect | bp tokens gc
bp monitor [usage|cost|agents|projects|services|radar]
bp policy status|override <hours>
bp account add [--slot N] [--alias A] | list [--json] [--refresh] | status [--json]
bp account switch [N|email|alias] [--strategy best|next-available] [--dry-run]
bp account remove N | alias N A|--unset | disable N | enable N
bp account auto [--once] [--dry-run] [--threshold P] [--weekly-threshold P] [--json]
bp account bind <agent> <N|email|alias|default> | unbind <agent> | bindings [--json]
bp account login <N|email|alias> | profile [N|email|alias] [--json]
bp service
bp workflow add <dir> [--replace] | list | show <name> | check <dir|name> [--workdir <dir>]
bp workflow start <name> --workdir <dir> --agent <a> [--agent <b> ...] [--limit N] [--dry-run]
bp workflow status [<run-id>] [--json] | stop <run-id> | resume <run-id> [--retry-failed]
bp workflow times <run-id|name> [--json]
bp wait <agent> --until idle|working [--confirm N] [--timeout D] [--json]
bp p2p id|start|stop|reload|status [--json]|channels [--json]|ping <peer>|lookup <agent> [--timeout <dur>] [--json]
bp p2p resume <peer> [agent] | pauses [--json]   # lift loop-cap pauses
bp hop <agent> --to <peer> [--no-files] [--copy] [--delete-source] [--raw] [--dry-run]  # move an agent to a peer
bp hop list [--json] | accept <id> [--dir <path>] [--yes] | reject <id>   # review incoming hops
bp messages reindex                               # add done/ history to messages.jsonl
bp audit [--since <dur>] [--kind <prefix>] [--severity info|warn|alert] [--peer <alias>] [-n N] [--json]
bp guard status                       # guard-hooks state, coverage, recent alerts
bp guard hook claude [--ask] [--canary <path>]...  # PreToolUse tripwire (stdin)
bp con [agent-name]
bp img [recv]
bp dash [--port N]
bp serve --api [--listen 127.0.0.1:PORT] [--no-socket]   # local HTTP API (A2A, MCP, REST)
bp mcp [--as <name>]          # MCP server on stdio for any agent harness
bp api token [--path] | bp api config <client> [--http]
bp room list|join|post|read|leave   # shared threads: a post reaches every member's queue
bp board list|get|put|history       # shared versioned key/value state for agents
bp fed status|ping|token|log [n]
bp daemon`

type app struct {
	// ownChannels holds the channels this command enqueued itself. When set,
	// the delivery pass reports only their lines: the pass drains the whole
	// queue, and other agents' "delivered: ... -> X" lines read to the caller
	// as their own message having gone to X.
	ownChannels   map[string]bool
	resolveSender func() identity.Identity
	// agentSocketPanes overrides the pane listing the agent socket uses to
	// name a caller (tests).
	agentSocketPanes func(context.Context) (map[int]string, error)
	// ancestors overrides the process chain used for uncertain sender labels.
	ancestors func() [][]string
	// cgroup and hostUnit override the systemd-unit evidence (see
	// identity.Options); nil uses cgroupProbe and the live check.
	cgroup   func() string
	hostUnit func(cgroup, unit string) bool
	// msgFrom is bp msg's --from label for this command, shown as a
	// declaration (identity.Options.FromMarked); empty when not given.
	msgFrom     string
	originProbe func(context.Context) identity.Origin
	ctx         context.Context
	config      bpconfig.Config
	tmux        *bptmux.Client
	queue       *msgq.Queue
	out         *os.File
	err         *os.File

	// guardWatchInst is the single taint tracker for this process, shared by
	// every api.Core (server, gateway, room, mcp) and, when co-hosted, the P2P
	// node, so untrusted input observed on one transport taints the agent for
	// the others. Built lazily on first use; see (a *app) guardWatch(). Callers
	// run sequentially during command startup, so no lock is needed (and app is
	// copied by value elsewhere, which forbids embedding a sync.Once/Mutex).
	guardWatchInst *guard.Watch

	loadFleet       func() (book.Fleet, map[string]book.State, error)
	loadCodex       func() []codexrpc.Thread
	deliverMessage  func(string, string, string) (bool, string, error)
	sessionExists   func(string) bool
	loadCache       func(map[string]string) map[string]bpcache.State
	loadCommands    func() (map[string]string, error)
	capturePane     func(string) (string, error)
	clearPane       func(string) error
	turnOpenProbe   func(string) bool
	execNative      func(string, []string, []string) error
	replaceProcess  func(commandSpec) error
	openForContinue func([]string) error
	interactive     func() bool
	fleetUpdater    fleetUpdateBackend
	confirmUpdate   func() (bool, error)
	releaseChecker  updateReleaseChecker
	releaseReplace  updateReplacer
	releaseCommand  updateCommandRunner

	detectCompositor        func() (compositor.Adapter, error)
	processLister           windowmap.ProcessLister
	listTmuxClients         func(context.Context) ([]bptmux.AttachedClient, error)
	windowPoll              time.Duration
	workflowObserveMeasured func(time.Duration)

	// paneLocks counts the pane locks this process is holding, per session. It
	// exists because the lock is an flock and flock is NOT reentrant even within one
	// process: a command that already holds a pane (compact clears the composer,
	// then delivers; rename does the same) would otherwise wait out the whole
	// acquire budget against itself and then report the pane as busy. bp is a
	// per-pane count preserves nested delivery locks; the mutex protects workers.
	paneLocks map[string]*heldPaneLock
}

var appPaneLocksMu sync.Mutex

// heldPaneLock is one flock this process owns, with the number of nested holders.
type heldPaneLock struct {
	release func()
	depth   int
}

// lockPane makes this process the only bp allowed to type into one pane, and
// returns the function that gives it back.
//
// Every path that captures a composer and then presses keys on it must hold this:
// `bp msg`'s delivery, `bp open`'s pending-digest flush, /rename and /compact. On
// 2026-08-17 an open-flush and a msg-paste hit one composer at the same moment and
// the agent read both as a single 590-character message from two senders.
//
// The lock file lives under the shared queue root, so the daemon's dispatch loop
// and every CLI process resolve the same file from the same config key. Without a
// queue there is nothing shared to coordinate through (tests, an app built without
// config), and the lock degrades to a no-op rather than to an error.
func (a *app) lockPane(name string) (func(), error) {
	root := ""
	if a.queue != nil {
		root = a.queue.Root
	}
	if root == "" || name == "" {
		return func() {}, nil
	}
	appPaneLocksMu.Lock()
	if a.paneLocks == nil {
		a.paneLocks = map[string]*heldPaneLock{}
	}
	if held, ok := a.paneLocks[name]; ok {
		held.depth++
		appPaneLocksMu.Unlock()
		return func() { a.releasePane(name) }, nil
	}
	appPaneLocksMu.Unlock()
	release, err := bptmux.AcquirePaneLock(root, name)
	if err != nil {
		return nil, err
	}
	appPaneLocksMu.Lock()
	a.paneLocks[name] = &heldPaneLock{release: release, depth: 1}
	appPaneLocksMu.Unlock()
	return func() { a.releasePane(name) }, nil
}

func (a *app) releasePane(name string) {
	appPaneLocksMu.Lock()
	defer appPaneLocksMu.Unlock()
	held, ok := a.paneLocks[name]
	if !ok {
		return
	}
	held.depth--
	if held.depth > 0 {
		return
	}
	delete(a.paneLocks, name)
	held.release()
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		if err := printVersion(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 2 && os.Args[1] == "guard" && os.Args[2] == "status" {
		os.Exit(guardStatusMain(os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "guard" {
		guardHookMain(os.Args[2:], os.Stdin, os.Stdout, os.Stderr)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_observe" {
		if err := observe(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "bp observation:", err)
			os.Exit(1)
		}
		return
	}
	ctx := context.Background()
	config, err := bpconfig.Load()
	if len(os.Args) > 1 && os.Args[1] == "doctor" {
		if err := doctor(config, err, os.Args[2:]); err != nil {
			if !errors.Is(err, errReported) {
				fmt.Fprintln(os.Stderr, err)
			}
			os.Exit(1)
		}
		return
	}
	if err != nil {
		args := os.Args[1:]
		retainSessionLaunchFailure(args, err)
		fmt.Fprintln(os.Stderr, "ERROR:", err)
		if holdFailedSessionPane(args) {
			fmt.Fprintln(os.Stderr, "bp run failed; press Enter to close this pane")
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		}
		os.Exit(1)
	}
	// Records the modules an install from before modules already uses.
	config = modules.Init(config)
	a := &app{ctx: ctx, config: config, tmux: bptmux.New(), queue: msgq.New(config.MsgqRoot), out: os.Stdout, err: os.Stderr}
	a.tmux.Choices = config.ClaudeChoices.Policy()
	args := os.Args[1:]
	if len(args) == 0 {
		args = []string{"status"}
	}
	if err := a.run(args); err != nil {
		var exitErr *commandExitError
		if errors.As(err, &exitErr) {
			if exitErr.message != "" {
				fmt.Fprintln(os.Stderr, "ERROR:", exitErr.message)
			}
			os.Exit(exitErr.code)
		}
		if !errors.Is(err, errReported) {
			retainSessionLaunchFailure(args, err)
			fmt.Fprintln(os.Stderr, "ERROR:", err)
			if holdFailedSessionPane(args) {
				fmt.Fprintln(os.Stderr, "bp run failed; press Enter to close this pane")
				_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
			}
		}
		os.Exit(1)
	}
}

// errReported marks a failure whose explanation the command already printed
// itself: bp still exits non-zero, but main adds no second, duplicate line.
var errReported = errors.New("reported above")

type commandExitError struct {
	code    int
	message string
}

func (e *commandExitError) Error() string { return e.message }

// deliveryReason unwraps a delivery sentinel so a user-visible line names the
// cause ("pane session ended …") instead of repeating the plumbing prefix.
func deliveryReason(err error, sentinel error) string {
	return strings.TrimPrefix(err.Error(), sentinel.Error()+": ")
}

// helpRequested reports whether -h/--help appears among a subcommand's own
// flags. Free-form message commands only honour help before the message starts,
// so "bp msg agent --help" still delivers the literal word. wa send scans its
// option region in the command handler because flag values can be positional.
func helpRequested(args []string) bool {
	rest := args[1:]
	switch args[0] {
	case "run", "_session", "_local-worker":
		return false // remaining flags belong to the wrapped CLI
	case "msg", "announce":
		for index, arg := range rest {
			if !strings.HasPrefix(arg, "-") {
				rest = rest[:index]
				break
			}
		}
	case "wa":
		if len(rest) > 0 && (rest[0] == "send" || rest[0] == "edit" || rest[0] == "read" || rest[0] == "chats") {
			rest = rest[1:]
		}
		for _, arg := range rest {
			if arg == "--" || !strings.HasPrefix(arg, "-") {
				return false
			}
			if arg == "-h" || arg == "--help" {
				return true
			}
		}
		return false
	}
	for _, arg := range rest {
		if arg == "-h" || arg == "--help" {
			return true
		}
	}
	return false
}

// rejectFlag guards commands whose first positional argument is an agent name.
// Without it a typo'd flag is taken for a session name — "bp status --help"
// once registered "--help" into the agentbook.
func rejectFlag(command, arg string) error {
	if strings.HasPrefix(arg, "-") {
		return fmt.Errorf("unknown %s option: %s", command, arg)
	}
	return nil
}

func (a *app) run(args []string) error {
	if len(args) == 0 {
		args = []string{"status"}
	}
	// Help is answered before command logic where possible; wa send handles help
	// alongside its flags so a flag value does not hide it.
	if helpRequested(args) {
		fmt.Fprintln(a.out, usage)
		return nil
	}
	if handled, err := a.agentClient(args); handled {
		return err
	}
	if args[0] == "fed" && a.config.InvalidConfig != "" {
		return fmt.Errorf("federation disabled because config.json is invalid: %s", a.config.InvalidConfig)
	}
	switch args[0] {
	case "config":
		if len(args) != 2 || (args[1] != "path" && args[1] != "check") {
			return fmt.Errorf("usage: bp config path|check")
		}
		if a.config.InvalidConfig != "" {
			return fmt.Errorf("invalid configuration: %s", a.config.InvalidConfig)
		}
		if a.config.Path == "" {
			fmt.Fprintf(a.out, "No config file; using defaults. bp setup creates %s\n", filepath.Join(a.config.Home, "config.yaml"))
		} else if args[1] == "path" {
			fmt.Fprintln(a.out, a.config.Path)
		} else {
			fmt.Fprintf(a.out, "OK: %s\n", a.config.Path)
		}
		if args[1] == "check" {
			// A valid file is not necessarily the one the P2P node runs: it
			// reads its section once at start. Exit status stays unchanged.
			a.warnStaleP2PConfig(p2p.CheckRunningConfig(a.ctx, a.config.StateDir, a.config.P2P))
		}
		return nil
	case "run":
		return a.localRun(args[1:])
	case "_session":
		return a.localSession(args[1:])
	case "_open-session":
		return a.managedSession(args[1:])
	case "_local-worker":
		return a.localWorker(args[1:])
	case "_workflow-run":
		return a.workflowRun(args[1:])
	case "_hook":
		return a.hookCommand(args[1:])
	case "whoami":
		if len(args) != 1 {
			return fmt.Errorf("usage: bp whoami")
		}
		who := a.senderIdentity()
		result := struct {
			identity.Identity
			Authority bool `json:"authority"`
			// Scope is the BP_OWNER owner limiting bp msg targets, when active.
			Scope      string `json:"scope,omitempty"`
			ScopeError string `json:"scope_error,omitempty"`
		}{Identity: who, Authority: who.Authoritative()}
		if owner, err := a.ownerScope(who); err != nil {
			result.ScopeError = err.Error()
		} else if owner != "" {
			result.Scope = "BP_OWNER=" + owner + ": bp msg may only reach " + owner + " or agents below it"
		}
		return json.NewEncoder(a.out).Encode(result)
	case "update":
		return a.update(args[1:])
	case "onboard":
		return a.onboard(args[1:])
	case "book":
		return a.showBook(args[1:])
	case "setup":
		return a.localSetup(args[1:])
	case "modules":
		return a.modulesCommand(args[1:])
	case "uninstall":
		return a.uninstall(args[1:])
	case "_install-record":
		return a.installRecord(args[1:])
	case "enable":
		return a.moduleSwitch(true, args[1:])
	case "disable":
		return a.moduleSwitch(false, args[1:])
	case "status":
		return a.status(args[1:])
	case "windows":
		return a.windows(args[1:])
	case "focus":
		return a.focus(args[1:])
	case "tree":
		return a.tree(args[1:])
	case "open":
		return a.open(args[1:])
	case "attach":
		return a.attach(args[1:])
	case "schema":
		return a.schemaCommand(args[1:])
	case "continue":
		return a.continueProject(args[1:])
	case "history":
		return a.historyCommand(args[1:])
	case "worktree":
		return a.worktree(args[1:])
	case "close":
		return a.close(args[1:])
	case "archive":
		return a.archive(args[1:], true)
	case "restore":
		return a.archive(args[1:], false)
	case "keep":
		return a.setLifetime(args[1:], book.LifetimePersistent)
	case "release":
		return a.setLifetime(args[1:], book.LifetimeEphemeral)
	case "rename":
		return a.rename(args[1:])
	case "alias":
		return a.aliasCommand(args[1:])
	case "reparent":
		return a.reparent(args[1:])
	case "msg":
		return a.message(args[1:])
	case "announce":
		return a.announce(args[1:])
	case "compact":
		return a.compact(args[1:])
	case "answer":
		return a.answer(args[1:])
	case "workflow":
		return a.workflow(args[1:])
	case "wait":
		return a.workflowWait(args[1:])
	case "remote":
		return a.remote(args[1:])
	case "shell":
		return a.shell(args[1:])
	case "q":
		if len(args) == 2 && args[1] == "--retry" {
			a.dispatchNow() // Existing queue only; normal runtime/composer gates apply.
		} else if len(args) != 1 {
			return fmt.Errorf("usage: bp q [--retry]")
		}
		return a.queueList(nil)
	case "qstat":
		return a.queueStatus(args[1:])
	case "qclear":
		return a.qclear(args[1:])
	case "qcancel":
		if len(args) < 2 {
			return fmt.Errorf("usage: bp qcancel <channel-id>...")
		}
		canceled, err := a.queue.Cancel(args[1:]...)
		for _, id := range canceled {
			fmt.Fprintf(a.out, "canceled: %s\n", id)
		}
		return err
	case "peek":
		return a.peek(args[1:])
	case "wa":
		return a.whatsapp(args[1:])
	case "usage":
		return a.usage()
	case "tokens":
		return a.tokens(args[1:])
	case "monitor":
		return a.monitor(args[1:])
	case "policy":
		return a.policy(args[1:])
	case "account":
		return a.account(args[1:])
	case "service":
		return a.service()
	case "con":
		return a.connect(args[1:])
	case "img":
		return a.image(args[1:])
	case "bar":
		return a.bar(args[1:])
	case "color":
		return a.color(args[1:])
	case "name":
		if len(args) != 2 {
			return fmt.Errorf("usage: bp name <agent>")
		}
		fmt.Fprintln(a.out, a.barName(args[1]))
		return nil
	case "dash":
		return a.dashboard(args[1:])
	case "p2p":
		return a.p2pCommand(args[1:])
	case "hop":
		return a.hopCommand(args[1:])
	case "serve":
		return a.serve(args[1:])
	case "mcp":
		return a.mcp(args[1:])
	case "api":
		return a.apiCommand(args[1:])
	case "room":
		return a.roomCommand(args[1:])
	case "board":
		return a.boardCommand(args[1:])
	case "audit":
		return a.auditCommand(args[1:])
	case "messages":
		return a.messagesCommand(args[1:])
	case "fed":
		return a.federation(args[1:])
	case "daemon":
		return a.daemon(args[1:])
	case "help", "-h", "--help":
		fmt.Fprintln(a.out, usage)
		return nil
	default:
		fmt.Fprintln(a.err, usage)
		return fmt.Errorf("unknown command: %s", args[0])
	}
}

type connectConfig struct {
	Remote string
	Method string
}

type commandSpec struct {
	Path string
	Args []string
}

var safeSessionName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func connectConfigPath() (string, error) {
	home, err := userhome.Dir()
	if err != nil {
		return "", fmt.Errorf("find home directory: %w", err)
	}
	return filepath.Join(home, ".config", "bp", "config"), nil
}

func loadConnectConfig(path string) (connectConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return connectConfig{}, fmt.Errorf("read %s: %w", path, err)
	}
	config := connectConfig{Method: "mosh"}
	for lineNumber, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return connectConfig{}, fmt.Errorf("%s:%d: expected KEY=VALUE", path, lineNumber+1)
		}
		key = strings.TrimSpace(key)
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		switch key {
		case "REMOTE":
			config.Remote = value
		case "REMOTE_METHOD":
			config.Method = strings.ToLower(value)
		}
	}
	if config.Remote == "" {
		return connectConfig{}, fmt.Errorf("%s: REMOTE is required", path)
	}
	if strings.HasPrefix(config.Remote, "-") || strings.ContainsAny(config.Remote, " \t\r\n") {
		return connectConfig{}, fmt.Errorf("%s: REMOTE must be a single user@host or SSH host", path)
	}
	if config.Method == "" {
		config.Method = "mosh"
	}
	if config.Method != "mosh" && config.Method != "ssh" {
		return connectConfig{}, fmt.Errorf("%s: REMOTE_METHOD must be mosh or ssh", path)
	}
	return config, nil
}

func loadDashboardURL(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return dashboard.DefaultURL, nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	for lineNumber, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return "", fmt.Errorf("%s:%d: expected KEY=VALUE", path, lineNumber+1)
		}
		if strings.TrimSpace(key) == "DASH_URL" {
			value = strings.Trim(strings.TrimSpace(value), `"'`)
			if value == "" {
				return "", fmt.Errorf("%s:%d: DASH_URL cannot be empty", path, lineNumber+1)
			}
			return value, nil
		}
	}
	return dashboard.DefaultURL, nil
}

func parseDashboardPort(args []string) (int, error) {
	port := dashboard.DefaultPort
	seen := false
	for index := 0; index < len(args); index++ {
		argument := args[index]
		value := ""
		switch {
		case argument == "--port":
			if index+1 >= len(args) {
				return 0, fmt.Errorf("usage: bp dash [--port N]")
			}
			value = args[index+1]
			index++
		case strings.HasPrefix(argument, "--port="):
			value = strings.TrimPrefix(argument, "--port=")
		default:
			return 0, fmt.Errorf("usage: bp dash [--port N]")
		}
		if seen {
			return 0, fmt.Errorf("--port may only be specified once")
		}
		seen = true
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > 65535 {
			return 0, fmt.Errorf("invalid dashboard port: %s", value)
		}
		port = parsed
	}
	return port, nil
}

func (a *app) dashboard(args []string) error {
	port, err := parseDashboardPort(args)
	if err != nil {
		return err
	}
	path, err := connectConfigPath()
	if err != nil {
		return err
	}
	dashboardURL, err := loadDashboardURL(path)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(a.ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return dashboard.Serve(ctx, dashboard.Options{Port: port, URL: dashboardURL, UsageBin: a.config.UsageBin, Out: a.out})
}

func findCommand(bin string, args ...string) (commandSpec, error) {
	path, err := exec.LookPath(bin)
	if err != nil {
		return commandSpec{}, fmt.Errorf("%s is not installed", bin)
	}
	return commandSpec{Path: path, Args: append([]string{bin}, args...)}, nil
}

func remoteAttachCommand(config connectConfig, name string) (commandSpec, error) {
	if config.Method == "mosh" {
		if spec, err := findCommand("mosh", config.Remote, "--", "tmux", "attach", "-t", "="+name); err == nil {
			return spec, nil
		}
	}
	return findCommand("ssh", "-t", config.Remote, "tmux", "attach", "-t", "="+name)
}

func replaceWith(spec commandSpec) error {
	return syscall.Exec(spec.Path, spec.Args, os.Environ())
}

func (a *app) connect(args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("usage: bp con [agent-name]")
	}
	if len(args) == 0 {
		return a.listConnections()
	}

	name := args[0]
	if !safeSessionName.MatchString(name) {
		return fmt.Errorf("invalid agent name: %s", name)
	}
	if a.tmux.HasSession(a.ctx, name) {
		operation := "attach"
		if os.Getenv("TMUX") != "" {
			operation = "switch-client"
		}
		spec, err := findCommand("tmux", operation, "-t", "="+name)
		if err != nil {
			return err
		}
		if err := a.markLooked(name, time.Now().UTC()); err != nil {
			return fmt.Errorf("record last looked: %w", err)
		}
		return replaceWith(spec)
	}

	path, err := connectConfigPath()
	if err != nil {
		return err
	}
	config, err := loadConnectConfig(path)
	if err != nil {
		return fmt.Errorf("no local session named %s and remote is not configured: %w", name, err)
	}
	spec, err := remoteAttachCommand(config, name)
	if err != nil {
		return err
	}
	return replaceWith(spec)
}

func (a *app) listConnections() error {
	sessions, err := a.tmux.Sessions(a.ctx)
	if err == nil && len(sessions) > 0 {
		for _, name := range sessions {
			fmt.Fprintln(a.out, name)
		}
		return nil
	}

	path, pathErr := connectConfigPath()
	if pathErr != nil {
		return pathErr
	}
	config, configErr := loadConnectConfig(path)
	if configErr != nil {
		if err != nil {
			return errors.Join(err, configErr)
		}
		return configErr
	}
	spec, specErr := findCommand("ssh", config.Remote, "tmux", "ls")
	if specErr != nil {
		return specErr
	}
	cmd := exec.CommandContext(a.ctx, spec.Path, spec.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, a.out, a.err
	return cmd.Run()
}

func (a *app) fleet() (book.Fleet, map[string]book.State, error) {
	if a.loadFleet != nil {
		return a.loadFleet()
	}
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return book.Fleet{}, nil, err
	}
	states, err := book.LiveStates(a.ctx, a.tmux, &fleet)
	return fleet, states, err
}

func (a *app) listingFleet(all bool) (book.Fleet, map[string]book.State, error) {
	if !all || a.loadFleet != nil {
		return a.fleet()
	}
	fleet, err := book.LoadFleetAll(book.Paths(a.config.Agentbooks))
	if err != nil {
		return book.Fleet{}, nil, err
	}
	states, err := book.LiveStates(a.ctx, a.tmux, &fleet)
	return fleet, states, err
}

func hiddenClosedEphemeral(agent book.Agent, states map[string]book.State) bool {
	_, alive := states[agent.Name]
	return agent.IsEphemeral() && agent.Status == "closed" && !alive
}

// staleClosedAge is how long a message may wait for a closed ephemeral agent
// before bp status lists it. Such an agent is rarely reopened, so the message
// would wait forever and block the agent's automatic archive.
const staleClosedAge = 72 * time.Hour

// renderStaleClosedChannels lists messages that have waited longer than
// staleClosedAge for a closed ephemeral agent. Nothing expires on its own: the
// operator reads the message (bp qstat) and decides whether to cancel it.
func (a *app) renderStaleClosedChannels(fleet book.Fleet, states map[string]book.State) {
	if a.queue == nil {
		return
	}
	messages, err := a.queue.List()
	if err != nil {
		return
	}
	now := time.Now()
	printed := false
	for _, m := range messages {
		agent, ok := fleet.Agents[m.To]
		if !ok || !hiddenClosedEphemeral(agent, states) {
			continue
		}
		age := now.Sub(time.Unix(0, int64(m.TS*float64(time.Second))))
		if age < staleClosedAge {
			continue
		}
		if !printed {
			fmt.Fprintln(a.out)
			printed = true
		}
		fmt.Fprintf(a.out, "stale -> closed agent: %s waits for %s for %s (bp qstat %s; bp qcancel %s)\n", m.ID, m.To, shortAge(age), m.ID, m.ID)
	}
}

// Mismatch kinds: the two ways tmux and the agentbook can contradict each other.
// Both are reported rather than silently reconciled — bp cannot know which side
// is stale, and a hidden disagreement is what let a running agent sit behind a
// "closed" entry for weeks.
const (
	mismatchTmuxOpenBookClosed = "tmux-open-book-closed"
	mismatchTmuxClosedBookOpen = "tmux-closed-book-open"
)

// bookMismatch names the disagreement between a live tmux session and the book
// entry, or "" when they agree. "opening" is never a mismatch: it is an honest
// intermediate state that already admits it does not know.
func bookMismatch(bookState string, alive bool) string {
	switch {
	case alive && bookState == "closed":
		return mismatchTmuxOpenBookClosed
	case !alive && bookState == "open":
		return mismatchTmuxClosedBookOpen
	}
	return ""
}

// mismatchMark is the operator-facing tail of the AGENTBOOK cell. It follows the
// padded status so the marks line up down the column, and the column is last, so
// a long one cannot push anything out of place.
func mismatchMark(mismatch string) string {
	switch mismatch {
	case mismatchTmuxOpenBookClosed:
		return " !TMUX OPEN"
	case mismatchTmuxClosedBookOpen:
		return " !TMUX MISSING"
	}
	return ""
}

// tmuxStateLabel names what tmux shows for an agent: the same four words the
// human table and the JSON output both report.
func tmuxStateLabel(state book.State, alive bool) string {
	if alive && state.Runtime != nil && state.Runtime.Activity != nil {
		return state.Runtime.Activity.State
	}
	switch {
	case !alive:
		return "closed"
	case state.Dead:
		return "dead"
	case state.Busy:
		return "working"
	default:
		return "idle"
	}
}

func statusTextStateLabel(state book.State, alive bool) string {
	label := tmuxStateLabel(state, alive)
	if label == "idle" && alive && state.Runtime != nil && state.Runtime.Activity != nil && state.Runtime.Activity.LastTurnError {
		return "idle!"
	}
	return label
}

func (a *app) status(args []string) error {
	asJSON, all := false, false
	for _, arg := range args {
		if arg != "--json" && arg != "--all" {
			return fmt.Errorf("unknown status option: %s", arg)
		}
		if arg == "--json" && asJSON {
			return fmt.Errorf("--json may only be specified once")
		}
		if arg == "--all" && all {
			return fmt.Errorf("--all may only be specified once")
		}
		asJSON = asJSON || arg == "--json"
		all = all || arg == "--all"
	}
	statusApp := a
	if a.tmux != nil && a.loadFleet == nil {
		snapshot, err := a.tmux.StatusSnapshot(a.ctx)
		if err != nil {
			return err
		}
		clone := *a
		clone.tmux = snapshot
		statusApp = &clone
	}
	if err := statusApp.reconcileDeadAgents(); err != nil {
		return err
	}
	fleet, states, err := statusApp.listingFleet(all)
	if err != nil {
		return err
	}
	cacheStates := statusApp.cacheStates(fleet, states)
	if asJSON {
		return statusApp.statusJSON(fleet, states, cacheStates, all)
	}
	fmt.Fprintf(statusApp.out, "%-24s %-10s %-20s %-10s %s\n", "AGENT", "TMUX", "CACHE", "LAST-TALK", "AGENTBOOK")
	for _, name := range fleet.SortedNames() {
		if !all && hiddenClosedEphemeral(fleet.Agents[name], states) {
			continue
		}
		state, alive := states[name]
		tmuxState := statusTextStateLabel(state, alive)
		bookState := fleet.Agents[name].Status
		if bookState == "" {
			bookState = "?"
		}
		mark := mismatchMark(bookMismatch(bookState, alive))
		cacheText, talkText := "-", "-"
		if state, ok := cacheStates[name]; ok {
			if state.Known {
				temperature, elapsed := state.CacheHint()
				cacheText = fmt.Sprintf("%s %s %s", temperature, shortAge(elapsed), humanTokens(state.CtxTokens))
			}
			if state.LastHumanAge >= 0 {
				talkText = shortAge(state.LastHumanAge)
			}
		}
		label := statusApp.nativeName(fleet.Agents[name], state.Runtime)
		if label != name {
			label += " (" + name + ")"
		}
		fmt.Fprintf(statusApp.out, "%-24s %-10s %-20s %-10s %-10s%s\n", label, tmuxState, cacheText, talkText, bookState, mark)
		if state.Runtime != nil && state.Runtime.Activity != nil && state.Runtime.Activity.RecoveryHint != "" {
			fmt.Fprintf(statusApp.out, "  recovery: %s\n", state.Runtime.Activity.RecoveryHint)
		}
	}
	statusApp.renderStaleClosedChannels(fleet, states)
	statusApp.renderInboxAgents()
	statusApp.renderAliases()
	statusApp.renderCodexStatus(statusApp.codexThreads())
	return nil
}

// reconcileDeadAgents lets bp status record agents whose session is gone, as
// an installation without the daemon has no other reconcile. It runs under
// book.ReconcileCLI: a listing from this command's environment proves absence
// only when it reached a server that hosts at least one open agent, so an
// unreachable or foreign server never closes the whole fleet (2026-11-19).
// When the listing proves nothing, closed ephemerals are not archived either.
func (a *app) reconcileDeadAgents() error {
	paths := book.Paths(a.config.Agentbooks)
	if len(paths) == 0 || a.tmux == nil || a.loadFleet != nil {
		return nil
	}
	listing, err := a.tmux.ListSessions(a.ctx)
	if err != nil {
		return err
	}
	_, skipped, err := book.ReconcileFromListing(paths, listing, book.ReconcileCLI, processIsLive, time.Now())
	if skipped != "" {
		fmt.Fprintf(a.err, "bp: agentbook not reconciled: %s\n", skipped)
		return nil
	}
	if err == nil && a.config.Lifecycle.ArchiveOnClose {
		for _, result := range a.archiveClosedEphemerals() {
			fmt.Fprintln(a.err, result)
		}
	}
	return err
}

// statusReport is the machine-readable shape of bp status. Numbers that are
// merely unknown are omitted rather than sent as zeros: a zero token count or a
// zero age would read as a measured fact.
type statusReport struct {
	Daemon             *buildinfo.Identity `json:"daemon,omitempty"`
	DaemonVerification string              `json:"daemon_verification"`
	SchemaVersion      int                 `json:"schema_version"`
	ObservedAt         time.Time           `json:"observed_at"`
	Producer           runtimeProducer     `json:"producer"`
	Agents             []statusAgent       `json:"agents"`
	Codex              []statusThread      `json:"codex,omitempty"`
	CodexUnloaded      int                 `json:"codex_unloaded,omitempty"`
	// Inbox lists API inbox agents (bp_register): not terminals, so they
	// have none of the agents[] fields.
	Inbox []api.InboxSummary `json:"inbox_agents,omitempty"`
}

type statusAgent struct {
	Activity     *bpcache.Activity `json:"activity,omitempty"`
	UsageAt      *time.Time        `json:"usage_observed_at,omitempty"`
	UsageScope   string            `json:"usage_scope,omitempty"`
	Name         string            `json:"name"`
	DisplayName  string            `json:"display_name,omitempty"`
	AwaitingUser bool              `json:"awaiting_user"`
	Unread       bool              `json:"unread"`
	Tmux         string            `json:"tmux"`
	// Mismatch is written only when tmux and the book disagree, so a consumer can
	// treat the field's presence as the alarm.
	Mismatch string `json:"mismatch,omitempty"`
	// BusyScreen and BusyTurnOpen decompose the busy verdict into its two gates
	// (the pane's spinner row and the transcript's open turn), present only for
	// live sessions. They exist so the next "has the screen signature drifted?"
	// question can be answered from outside with one `bp status --json` instead
	// of by measuring the composite and guessing which gate spoke (2026-08-18).
	BusyScreen          *bool    `json:"busy_screen,omitempty"`
	BusyTurnOpen        *bool    `json:"busy_turnopen,omitempty"`
	Status              string   `json:"status,omitempty"`
	Folder              string   `json:"folder,omitempty"`
	Parent              string   `json:"parent,omitempty"`
	AgentbookPaths      []string `json:"agentbook_paths,omitempty"`
	CtxTokens           *int     `json:"ctx_tokens,omitempty"`
	CacheAgeSeconds     *int64   `json:"cache_age_seconds,omitempty"`
	CacheTTLSeconds     int64    `json:"cache_ttl_seconds,omitempty"`
	CacheEstimate       string   `json:"cache_estimate,omitempty"`
	LastHumanAgeSeconds *int64   `json:"last_human_age_seconds,omitempty"`
	Model               string   `json:"model,omitempty"`
	Effort              string   `json:"effort,omitempty"`
	ServiceTier         string   `json:"service_tier,omitempty"`
	ThreadID            string   `json:"thread_id,omitempty"`
	Runtime             string   `json:"runtime,omitempty"`
	RuntimeError        string   `json:"runtime_error,omitempty"`
	ContextWindow       int      `json:"context_window,omitempty"`
}

type statusThread struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	CWD       string `json:"cwd,omitempty"`
	CtxTokens *int64 `json:"ctx_tokens,omitempty"`
	Window    *int64 `json:"context_window,omitempty"`
}

func (a *app) statusJSON(fleet book.Fleet, states map[string]book.State, cacheStates map[string]bpcache.State, showAll ...bool) error {
	all := len(showAll) > 0 && showAll[0]
	var producer runtimeProducer
	if a.config.StateDir != "" {
		producer = currentProducer(filepath.Join(a.config.StateDir, "status-executable-hash.json"))
	} else {
		producer = currentProducer()
	}
	report := statusReport{
		SchemaVersion: 3,
		ObservedAt:    time.Now().UTC(),
		Producer:      producer,
		Agents:        make([]statusAgent, 0, len(fleet.Agents)),
	}
	report.Daemon, report.DaemonVerification = buildinfo.Recorded(filepath.Join(a.config.StateDir, "daemon-runtime.json"))
	attention := a.attention(states)
	for _, name := range fleet.SortedNames() {
		if !all && hiddenClosedEphemeral(fleet.Agents[name], states) {
			continue
		}
		state, alive := states[name]
		agent := fleet.Agents[name]
		row := statusAgent{
			Name:           name,
			Tmux:           tmuxStateLabel(state, alive),
			Mismatch:       bookMismatch(agent.Status, alive),
			Status:         agent.Status,
			Folder:         agent.Folder,
			Parent:         fleet.Parents[name],
			AgentbookPaths: fleet.Sources[name],
			AwaitingUser:   attention[name].AwaitingUser,
			Unread:         attention[name].Unread,
		}
		if state.Runtime != nil {
			row.DisplayName = a.nativeName(agent, state.Runtime)
			row.Activity = state.Runtime.Activity
		}
		if alive {
			screen, turn := state.ScreenBusy, state.TurnBusy
			row.BusyScreen, row.BusyTurnOpen = &screen, &turn
			if row.Activity != nil {
				row.BusyScreen, row.BusyTurnOpen = row.Activity.ScreenBusy, row.Activity.TurnBusy
			}
		}
		if cacheState, ok := cacheStates[name]; ok {
			if !cacheState.UsageAt.IsZero() {
				stamp := cacheState.UsageAt
				row.UsageAt = &stamp
			}
			if cacheState.Known {
				row.UsageScope = "last_context_snapshot"
				if row.Activity != nil && len(row.Activity.BindingConflicts) > 0 {
					row.UsageScope = "shared_thread_snapshot"
				}
			}
			if cacheState.Known {
				tokens := cacheState.CtxTokens
				age := int64(cacheState.Age / time.Second)
				row.CtxTokens, row.CacheAgeSeconds = &tokens, &age
				if cacheState.CacheTTL > 0 {
					row.CacheTTLSeconds = int64(cacheState.CacheTTL / time.Second)
					row.CacheEstimate, _ = cacheState.CacheHint()
				}
			}
			if cacheState.LastHumanAge >= 0 {
				lastHuman := int64(cacheState.LastHumanAge / time.Second)
				row.LastHumanAgeSeconds = &lastHuman
			}
			row.Model, row.ServiceTier = cacheState.Model, cacheState.ServiceTier
			row.Effort, row.ThreadID, row.Runtime, row.RuntimeError, row.ContextWindow = cacheState.Effort, cacheState.ThreadID, cacheState.Runtime, cacheState.RuntimeError, cacheState.Window
		}
		report.Agents = append(report.Agents, row)
	}
	live, unloaded := liveCodexThreads(a.codexThreads())
	report.CodexUnloaded = unloaded
	for _, thread := range live {
		row := statusThread{Name: codexName(thread), State: codexState(thread.Status), CWD: thread.CWD}
		if usage := thread.TokenUsage; usage != nil {
			used := usage.Last.TotalTokens
			row.CtxTokens = &used
			if usage.ModelContextWindow != nil && *usage.ModelContextWindow > 0 {
				window := *usage.ModelContextWindow
				row.Window = &window
			}
		}
		report.Codex = append(report.Codex, row)
	}
	report.Inbox = a.inboxAgents()
	encoder := json.NewEncoder(a.out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(report)
}

func (a *app) cacheStates(fleet book.Fleet, observed map[string]book.State) map[string]bpcache.State {
	states := make(map[string]bpcache.State, len(fleet.Agents))
	folders := map[string]string{}
	for name, agent := range fleet.Agents {
		if runtime := observed[name].Runtime; runtime != nil {
			states[name] = *runtime
		} else {
			folders[name] = agent.Folder
		}
	}
	for name, state := range a.readCache(folders) {
		states[name] = state
	}
	return states
}

func (a *app) tree(args []string) error {
	all := false
	for _, arg := range args {
		if arg != "--all" {
			return fmt.Errorf("unknown tree option: %s", arg)
		}
		if all {
			return fmt.Errorf("usage: bp tree [--all]")
		}
		all = true
	}
	fleet, states, err := a.listingFleet(all)
	if err != nil {
		return err
	}
	worktreeLabels, err := a.worktreeLabels()
	if err != nil {
		return err
	}
	children := map[string][]string{}
	for _, name := range fleet.Order {
		if name == fleet.Root {
			continue
		}
		if !all && hiddenClosedEphemeral(fleet.Agents[name], states) {
			continue
		}
		parent := fleet.Parents[name]
		seenParents := map[string]bool{}
		for parent != "" && parent != fleet.Root {
			if seenParents[parent] {
				parent = fleet.Root
				break
			}
			seenParents[parent] = true
			ancestor, ok := fleet.Agents[parent]
			if !ok {
				parent = fleet.Root
				break
			}
			if all || !hiddenClosedEphemeral(ancestor, states) {
				break
			}
			parent = fleet.Parents[parent]
		}
		if parent == "" || parent == name {
			parent = fleet.Root
		}
		children[parent] = append(children[parent], name)
	}
	seen := map[string]bool{}
	var walk func(string, string, bool)
	walk = func(name, prefix string, last bool) {
		if seen[name] {
			return
		}
		seen[name] = true
		branch := ""
		if prefix != "" {
			if last {
				branch = "└── "
			} else {
				branch = "├── "
			}
		}
		agent := fleet.Agents[name]
		if !all && hiddenClosedEphemeral(agent, states) {
			return
		}
		live := "closed"
		if state, ok := states[name]; ok {
			switch {
			case state.Dead:
				live = "dead"
			case state.Busy:
				live = "working"
			default:
				live = "idle"
			}
		}
		label := name
		if agent.Nickname != "" {
			label += " (" + agent.Nickname + ")"
		}
		if worktreeLabel := worktreeLabels[name]; worktreeLabel != "" {
			label += " " + worktreeLabel
		}
		status := agent.Status
		if status == "" {
			status = "unregistered"
		}
		fmt.Fprintf(a.out, "%s%s%s [%s/%s]\n", prefix, branch, label, live, status)
		nextPrefix := prefix
		if prefix != "" {
			if last {
				nextPrefix += "    "
			} else {
				nextPrefix += "│   "
			}
		} else {
			nextPrefix = " "
		}
		rows := children[name]
		for i, child := range rows {
			walk(child, nextPrefix, i == len(rows)-1)
		}
	}
	walk(fleet.Root, "", true)
	// Preserve visibility if a malformed book contains a detached cycle.
	for _, name := range fleet.Order {
		if !seen[name] {
			walk(name, " ", true)
		}
	}
	a.renderCodexTree(a.codexThreads())
	return nil
}

func (a *app) codexThreads() []codexrpc.Thread {
	if a.config.Codex == nil || len(a.config.Codex.Sockets) == 0 {
		return nil
	}
	if a.loadCodex != nil {
		return a.loadCodex()
	}
	base := a.ctx
	if base == nil {
		base = context.Background()
	}
	var threads []codexrpc.Thread
	seen := map[string]bool{}
	for _, socket := range a.config.Codex.Sockets {
		if socket == "" {
			continue
		}
		ctx, cancel := context.WithTimeout(base, 2*time.Second)
		client, err := codexrpc.DialUnix(ctx, socket)
		if err == nil {
			listed, listErr := client.ThreadList(ctx)
			_ = client.Close()
			if listErr == nil {
				for _, thread := range listed {
					if thread.ID != "" && seen[thread.ID] {
						continue
					}
					seen[thread.ID] = true
					threads = append(threads, thread)
				}
			}
		}
		cancel()
	}
	return threads
}

// liveCodexThreads splits threads into the ones worth listing (loaded into the
// daemon) and a count of unloaded history, which would otherwise drown the
// fleet view: a long-lived app-server accumulates every past session.
func liveCodexThreads(threads []codexrpc.Thread) ([]codexrpc.Thread, int) {
	var live []codexrpc.Thread
	for _, thread := range threads {
		if thread.Status.Type != "notLoaded" {
			live = append(live, thread)
		}
	}
	return live, len(threads) - len(live)
}

func (a *app) renderCodexStatus(threads []codexrpc.Thread) {
	live, unloaded := liveCodexThreads(threads)
	if len(live) == 0 && unloaded == 0 {
		return
	}
	fmt.Fprintln(a.out, "\nCODEX THREADS")
	if len(live) > 0 {
		fmt.Fprintf(a.out, "%-28s %-10s %-16s %s\n", "THREAD", "STATE", "CONTEXT", "CWD")
	}
	for _, thread := range live {
		fmt.Fprintf(a.out, "%-28s %-10s %-16s %s\n", codexName(thread), codexState(thread.Status), codexContext(thread.TokenUsage), thread.CWD)
	}
	if unloaded > 0 {
		fmt.Fprintf(a.out, "+ %d unloaded thread(s)\n", unloaded)
	}
}

func (a *app) renderCodexTree(threads []codexrpc.Thread) {
	threads, unloaded := liveCodexThreads(threads)
	if len(threads) == 0 {
		if unloaded > 0 {
			fmt.Fprintf(a.out, "\nCodex: %d unloaded thread(s)\n", unloaded)
		}
		return
	}
	fmt.Fprintln(a.out, "\nCodex")
	for i, thread := range threads {
		branch := "├── "
		if i == len(threads)-1 {
			branch = "└── "
		}
		contextText := ""
		if usage := codexContext(thread.TokenUsage); usage != "-" {
			contextText = " (ctx " + usage + ")"
		}
		fmt.Fprintf(a.out, " %s%s [%s] %s%s\n", branch, codexName(thread), codexState(thread.Status), thread.CWD, contextText)
	}
	if unloaded > 0 {
		fmt.Fprintf(a.out, " + %d unloaded thread(s)\n", unloaded)
	}
}

func codexName(thread codexrpc.Thread) string {
	if thread.Name != "" {
		return thread.Name
	}
	if thread.AgentNickname != "" {
		return thread.AgentNickname
	}
	if thread.ID != "" {
		return thread.ID
	}
	return "unnamed"
}

func codexState(status codexrpc.ThreadStatus) string {
	switch status.Type {
	case "active":
		return "working"
	case "idle":
		return "idle"
	case "notLoaded":
		return "unloaded"
	case "systemError":
		return "error"
	case "":
		return "unknown"
	default:
		return status.Type
	}
}

func codexContext(usage *codexrpc.ThreadTokenUsage) string {
	if usage == nil {
		return "-"
	}
	used := usage.Last.TotalTokens
	if usage.ModelContextWindow != nil && *usage.ModelContextWindow > 0 {
		return humanTokens(int(used)) + "/" + humanTokens(int(*usage.ModelContextWindow))
	}
	return humanTokens(int(used))
}

// unverifiedCause pulls the named cause off an ErrUnverified, falling back to a
// plain description for an error that carries none.
func unverifiedCause(err error) string {
	if err == nil {
		return "unverified in pane"
	}
	if text := err.Error(); strings.Contains(text, ": ") {
		if _, cause, ok := strings.Cut(text, ": "); ok && cause != "" {
			return cause
		}
	}
	return "unverified in pane"
}

func (a *app) open(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: bp open <name> <directory> [--ephemeral] [--worktree <topic>] [--parent <name>] [--role <text>] [--resume|--fresh] [--codex|--claude|--hermes|--opencode] [--allow-codex] [--remote unix://] [--thread <id>] [--rebind] [--adopt] [--no-sandbox] [--no-prompt] [--account <N|email|alias|default>] [--user <login>|--no-user] [-- <native flags>]")
	}
	name, dir := args[0], args[1]
	if err := book.RequireUnarchived(a.config.Agentbooks, name); err != nil {
		return err
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	dir, err = filepath.EvalSymlinks(absolute)
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	for _, positional := range []string{name, dir} {
		if err := rejectFlag("open", positional); err != nil {
			return err
		}
	}
	opts := bptmux.OpenOptions{Legacy: a.config.Legacy, Codex: true}
	// Reopening preserves a registered launch; explicit flags can select a new one.
	stored, _ := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if launch := stored.Agents[name].Launch; launch != nil {
		opts = *launch
		opts.Legacy = a.config.Legacy
		opts.Resume = opts.ResumeID != ""
	}
	// The user the agent last ran as: a change moves its transcript (below).
	previousUser := opts.User
	userChosen := false
	harness := ""
	resumeRequested, threadExplicit, freshRequested := false, false, false
	rebind, adopt, allowCodex := false, false, false
	worktreeTopic, accountSelector := "", ""
	reg := book.Registration{Lifetime: book.LifetimePersistent}
	if stored.Agents[name].IsEphemeral() {
		reg.UpdateLifetime = true
	}
	for index := 2; index < len(args); index++ {
		arg := args[index]
		switch arg {
		case "--ephemeral":
			reg.Lifetime = book.LifetimeEphemeral
			reg.UpdateLifetime = true
		case "--resume":
			opts.Resume = true
			resumeRequested = true
		case "--fresh":
			opts.ResumeID = ""
			opts.Resume = false
			freshRequested = true
		case "--codex", "--claude", "--hermes", "--opencode":
			if harness != "" && harness != arg {
				return fmt.Errorf("choose one harness")
			}
			harness = arg
			changed := opts.Codex != (arg == "--codex") || opts.Hermes != (arg == "--hermes") || opts.OpenCode != (arg == "--opencode")
			if changed {
				if !threadExplicit {
					opts.ResumeID = ""
				}
				opts.Resume = resumeRequested
				opts.Remote, opts.NoSandbox, opts.Args = "", false, nil
			}
			opts.Codex, opts.Hermes, opts.OpenCode = arg == "--codex", arg == "--hermes", arg == "--opencode"
			if !opts.Codex {
				opts.Remote, opts.NoSandbox = "", false
			}
		case "--remote":
			if index+1 >= len(args) {
				return fmt.Errorf("--remote requires a unix:// endpoint")
			}
			index++
			opts.Remote = args[index]
		case "--thread":
			if index+1 >= len(args) {
				return fmt.Errorf("--thread requires a thread id")
			}
			index++
			opts.ResumeID = args[index]
			opts.Resume = true
			resumeRequested, threadExplicit = true, true
		case "--no-sandbox":
			// Codex only, and opt-in on purpose: it turns off BOTH sandboxes (our
			// bwrap wrapper and codex's own). The default stays as it is for every
			// other agent. See OpenOptions.NoSandbox for what it costs.
			opts.NoSandbox = true
		case "--no-prompt":
			opts.NoPrompt = true
		case "--rebind":
			rebind = true
		case "--adopt":
			adopt = true
		case "--allow-codex":
			allowCodex = true
		case "--worktree":
			if index+1 >= len(args) {
				return fmt.Errorf("--worktree requires a topic")
			}
			if worktreeTopic != "" {
				return fmt.Errorf("--worktree may only be specified once")
			}
			worktreeTopic = args[index+1]
			index++
		case "--parent":
			if index+1 >= len(args) {
				return fmt.Errorf("--parent requires an agent name")
			}
			reg.Parent = args[index+1]
			index++
		case "--account":
			if index+1 >= len(args) {
				return fmt.Errorf("--account requires a Claude account (slot number, email, alias or default)")
			}
			accountSelector = args[index+1]
			index++
		case "--user":
			// Run the agent as this Unix user (docs/non-root-agents.md). Kept in
			// the launch record, so later reopens and restarts keep it.
			if index+1 >= len(args) || args[index+1] == "" {
				return fmt.Errorf("--user requires a login name")
			}
			if userChosen {
				return fmt.Errorf("--user/--no-user may only be given once")
			}
			opts.User, userChosen = args[index+1], true
			index++
		case "--no-user":
			// Back to bp's own user.
			if userChosen {
				return fmt.Errorf("--user/--no-user may only be given once")
			}
			opts.User, userChosen = "", true
		case "--role":
			if index+1 >= len(args) {
				return fmt.Errorf("--role requires a role text")
			}
			reg.Role = args[index+1]
			index++
		case "--":
			// Native flags for the harness (model, effort, --search, …). They
			// replace the recorded ones and are reused on every later revive (#25).
			opts.Args = append([]string(nil), args[index+1:]...)
			index = len(args)
		default:
			return fmt.Errorf("unknown open option: %s", arg)
		}
	}
	if freshRequested && (resumeRequested || threadExplicit) {
		return fmt.Errorf("--fresh cannot be combined with --resume or --thread")
	}
	if a.config.CodexDisabled() {
		if harness == "" && stored.Agents[name].Launch == nil && opts.Remote == "" && !opts.NoSandbox {
			// Nothing asked for Codex: the built-in default follows the policy.
			opts.Codex = false
		} else if opts.Codex && !allowCodex {
			return codexDisabledError(fmt.Sprintf("bp open %s", name))
		}
	}
	if opts.Codex && !opts.Resume && opts.NoPrompt {
		return fmt.Errorf("--no-prompt cannot be used for a new Codex agent: Codex creates its thread only on the first prompt, so bp could not bind it and delivery would stay blocked; omit --no-prompt (bp sends the onboarding prompt; --role adds context)")
	}
	if storedAgent, ok := stored.Agents[name]; ok {
		if err := applyStoredFleetUpdate(storedAgent, &opts); err != nil {
			return err
		}
	}
	if err := opts.Validate(); err != nil {
		return err
	}
	accountBindingValue := ""
	if accountSelector != "" && opts.User != "" {
		return fmt.Errorf("--account does not apply to an agent launched with --user: it uses that user's own Claude login")
	}
	if accountSelector != "" {
		if launchHarnessName(opts) != "claude" {
			return fmt.Errorf("--account binds a Claude account; %s is opened as %s", name, launchHarnessName(opts))
		}
		if accountGOOS == "darwin" || a.config.StateDir == "" {
			return fmt.Errorf("--account needs bp account support (Linux and a bp state directory)")
		}
		value, _, err := accountBinding(newAccountManager(a.config), accountSelector)
		if err != nil {
			return err
		}
		accountBindingValue = value
	}
	if err := a.checkThreadBinding(name, opts.ResumeID, adopt); err != nil {
		return err
	}
	if err := book.CheckOpenBinding(a.config.Agentbooks, name, dir, opts.ResumeID, opts.Codex, !opts.Resume, rebind, adopt); err != nil {
		return err
	}
	// The fleet answers two questions below: is --parent a real agent, and does
	// this folder sit under the parent's. Only the first is worth failing over
	// — a typo'd parent would register the agent under a name nobody reads, so
	// it is checked before any session is started or any book written.
	fleet, _, fleetErr := a.fleet()
	if reg.Parent != "" {
		if fleetErr != nil {
			return fleetErr
		}
		if _, ok := fleet.Agents[reg.Parent]; !ok {
			return fmt.Errorf("unknown parent: %s", reg.Parent)
		}
	}
	if !a.config.Legacy && fleetErr == nil && reg.Parent == "" {
		if _, registered := fleet.Agents[name]; !registered {
			// Local users routinely share a cwd. It cannot select a parent:
			// an unrelated, closed record may have the exact same folder.
			reg.Parent = fleet.Root
			who := a.senderIdentity()
			if _, known := fleet.Agents[who.Label]; known && who.Authoritative() {
				reg.Parent = who.Label
			}
		}
	}
	if rebind && a.tmux.HasSession(a.ctx, name) {
		if err := book.CheckOpenBinding(a.config.Agentbooks, name, dir, opts.ResumeID, opts.Codex, !opts.Resume, false, adopt); err != nil {
			return fmt.Errorf("cannot rebind a live tmux session; close it before retrying: %w", err)
		}
	}
	if a.tmux.HasSession(a.ctx, name) {
		// "Session exists" is not "agent running": a crashed CLI leaves the
		// tmux session up as a bare shell. Only a live agent pane counts as
		// already open; a dead shell falls through to Open, which relaunches
		// the agent in place (or errors if the pane runs something else).
		process, perr := a.tmux.PaneProcess(a.ctx, name)
		// The screen is part of the answer: a live Hermes pane reports "python"
		// (measured 2026-08-22), and on the command alone `bp open` would decide the
		// agent had crashed and try to relaunch a CLI on top of a working one. An
		// unreadable pane leaves this exactly as it was.
		pane, _ := a.tmux.Capture(a.ctx, name)
		if perr != nil || bptmux.IsAgentPane(process.Command, pane) {
			a.applyOpenBar(name)
			if accountBindingValue != "" {
				if err := book.SetClaudeAccount(a.config.Agentbooks, name, accountBindingValue); err != nil {
					return err
				}
				fmt.Fprintf(a.out, "%s: Claude account binding recorded; the running agent keeps its account until it is reopened\n", name)
			}
			// An explicit --user/--no-user names who the running agent runs
			// as (it was started outside bp, e.g. in its box by the system
			// side); it is recorded so later reopens and restarts keep it, but
			// only when the running process really is that user.
			if userChosen {
				if perr != nil {
					return fmt.Errorf("%s: cannot read its pane's process, so --user is not recorded: %w", name, perr)
				}
				if err := checkRunningUser(process.PID, opts.User); err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
				launch := opts
				reg.Launch = &launch
			}
			// Nothing to launch — but explicit --parent/--role/--user is a
			// correction of the agentbook entry, so it still applies to a
			// running agent.
			if reg.Parent != "" || reg.Role != "" || reg.UpdateLifetime || reg.Launch != nil {
				reg.Sender = a.sender()
				if err := book.SetStatus(a.config.Agentbooks, name, "open", dir, reg); err != nil {
					return err
				}
				fmt.Fprintf(a.out, "%s is already open (agentbook updated)\n", name)
				return nil
			}
			// A record that says anything but open with a live agent behind
			// it is settled: "opening" is a half-finished open, "closed" an
			// agent closed by bp and relaunched outside it. Reopening is the
			// natural reflex and this is the one moment both facts are in
			// hand, so settle the entry rather than answering "already open"
			// and leaving the record wrong.
			if status := fleet.Agents[name].Status; fleetErr == nil && status != "" && status != "open" {
				reg.Sender = a.sender()
				if err := book.SetStatus(a.config.Agentbooks, name, "open", dir, reg); err != nil {
					return err
				}
				fmt.Fprintf(a.out, "%s is already open (agentbook: %s -> open)\n", name, status)
				return nil
			}
			fmt.Fprintf(a.out, "%s is already open\n", name)
			return nil
		}
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("directory does not exist: %s", dir)
	}
	if worktreeTopic != "" {
		entry, err := worktree.New().Ensure(a.ctx, dir, worktreeTopic)
		if err != nil {
			return err
		}
		dir = entry.Path
	}
	// The owner wants the hierarchy visible on disk. This is a nudge, not a
	// gate: it prints at most one line and never changes what happens next.
	if fleetErr == nil {
		parent := reg.Parent
		if parent == "" {
			parent = fleet.Parents[name]
		}
		if hint := book.FolderHint(name, dir, parent, fleet.Agents[parent].Folder, fleet.Root); hint != "" {
			fmt.Fprintln(a.out, hint)
		}
	}
	if !opts.Codex && !opts.Hermes && !opts.OpenCode && opts.Resume {
		path, err := bptmux.ResolveSessionPath(opts.ProjectsRoot(), dir, name, opts.ResumeID)
		if err != nil {
			return err
		}
		opts.ResumeID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
		opts.NoPrompt = true
	}
	if opts.Codex && opts.Resume {
		path, ok := bpcache.CodexPath(bptmux.CodexProcessInfo(0).Home, dir, opts.ResumeID)
		if !ok {
			return fmt.Errorf("no matching Codex thread for %s; refusing to open a different conversation", name)
		}
		opts.ResumeID = bpcache.CodexID(path)
		if opts.ResumeID == "" {
			return fmt.Errorf("Codex thread has no readable identity")
		}
		opts.NoPrompt = true
	}
	if err := opts.Validate(); err != nil {
		return err
	}
	if err := a.checkThreadBinding(name, opts.ResumeID, adopt); err != nil {
		return err
	}
	if err := book.CheckOpenBinding(a.config.Agentbooks, name, dir, opts.ResumeID, opts.Codex, !opts.Resume, rebind, adopt); err != nil {
		return err
	}
	if adopt {
		if opts.ResumeID == "" {
			return fmt.Errorf("--adopt requires a resolved --resume or --thread id")
		}
		if err := a.adoptThreadBinding(name, opts.ResumeID); err != nil {
			return err
		}
	}
	// The account comes from the agentbook binding (this agent's, or the
	// nearest bound ancestor's), checked before anything is started.
	if err := a.applyLaunchAccount(effectiveLaunchAccount(fleet, name, reg.Parent, accountBindingValue), &opts); err != nil {
		return err
	}
	reg.Launch = &opts
	// Reviving used to print nothing until it finished or timed out minutes
	// later; each step now reports with its elapsed time on stderr, and a wait
	// names what it is waiting on (#22).
	started := time.Now()
	opts.Progress = func(step string) {
		fmt.Fprintf(a.err, "bp open %s: %5.1fs %s\n", name, time.Since(started).Seconds(), step)
	}
	thread := opts.ResumeID
	if thread == "" {
		thread = "new conversation"
	}
	opts.Progress(fmt.Sprintf("record resolved (%s, %s, %s)", launchHarnessName(opts), thread, dir))
	if opts.ClaudeAccount != "" {
		opts.Progress("Claude account " + opts.ClaudeAccount)
	}
	// The session comes up before the book can record it, so the gap between the
	// two used to be a lie: a timeout or a Ctrl-C in between left the book saying
	// "closed" over an agent that was really running, and a reader of bp status
	// cannot tell that apart from an agent that was never started. "opening" is
	// written first so the crash window says "I don't know" instead — the entry is
	// settled to "open" below, or rolled back when tmux refuses.
	reg.Sender = a.sender()
	if err := book.SetStatus(a.config.Agentbooks, name, "opening", dir, reg); err != nil {
		return err
	}
	if accountBindingValue != "" {
		if err := book.SetClaudeAccount(a.config.Agentbooks, name, accountBindingValue); err != nil {
			return err
		}
	}
	previousRollout := ""
	if opts.Codex && !opts.Resume {
		previousRollout, _ = bpcache.CodexPath(bptmux.CodexProcessInfo(0).Home, dir, "")
	}
	// Claude and local Codex both start under the managed launcher bp run
	// uses: runtime observation, the exit report and the bp bar come with it
	// (#10, #13). Remote Codex cannot be observed locally; Hermes has its own
	// readiness contract and no observation layer.
	managedHarness := "claude"
	if opts.Codex {
		managedHarness = "codex"
	} else if opts.OpenCode {
		managedHarness = "opencode"
	}
	if !a.config.Legacy && !opts.Hermes && opts.Remote == "" {
		self, err := os.Executable()
		if err != nil {
			return err
		}
		opts.Launcher = managedLauncher(a.config.Home, self, name, managedHarness, opts.User)
	}
	opts.RemoteControl = a.config.RemoteControlOnOpen
	if opts.Resume && launchHarnessName(opts) == "claude" {
		if err := ensureSessionForUser(dir, name, opts.ResumeID, previousUser, opts.User, a.out); err != nil {
			return err
		}
	}
	if err := a.tmux.Open(a.ctx, name, dir, opts, func(text string) { fmt.Fprintln(a.out, text) }); err != nil {
		// Roll back only while tmux can still be believed. A cancelled or timed-out
		// open cannot ask it anything (HasSession reports "no" for an unreachable
		// tmux exactly as it does for a missing session), and writing "closed" over
		// a session that is actually up is the very lie this change removes.
		if a.ctx.Err() == nil && !a.tmux.HasSession(a.ctx, name) {
			if backErr := book.SetStatus(a.config.Agentbooks, name, "closed", dir, reg); backErr != nil {
				return errors.Join(err, backErr)
			}
		}
		return err
	}
	// Open returns early for a session that already runs the agent (a reopen,
	// or a helper reusing an orphaned session), so the managed launcher never
	// ran there. The bar is session display only; applying it again is harmless
	// and is the one place every bp open passes through (#13).
	a.applyOpenBar(name)
	if opts.Codex && !opts.Resume {
		if path, ok := bpcache.CodexPath(bptmux.CodexProcessInfo(0).Home, dir, ""); ok && path != previousRollout {
			opts.ResumeID = bpcache.CodexID(path)
		}
	}
	if !opts.Codex && !opts.Hermes && !opts.OpenCode && opts.ResumeID == "" {
		if process, err := a.tmux.PaneProcess(a.ctx, name); err == nil {
			if id, err := bptmux.ClaudeProcessSession(process.PID, dir); err == nil && id != "" {
				if _, err := bptmux.ResolveSessionPath(bptmux.ClaudeProjectsRootFor(process.PID), dir, name, id); err == nil {
					opts.ResumeID = id
				}
			}
		}
	}
	if opts.Launcher != "" {
		fresh, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
		if err != nil {
			return err
		}
		reg.Local = fresh.Agents[name].Local
	}
	if err := book.SetStatus(a.config.Agentbooks, name, "open", dir, reg); err != nil {
		return err
	}
	rc := ""
	if pane, err := a.tmux.Capture(a.ctx, name); err == nil {
		matches := regexp.MustCompile(`claude\.ai/code/session_[A-Za-z0-9]+`).FindAllString(pane, -1)
		if len(matches) > 0 {
			rc = "  rc:https://" + matches[len(matches)-1]
		}
	}
	if err := a.flushPending(name); err != nil {
		if errors.Is(err, bptmux.ErrUnverified) {
			fmt.Fprintf(a.err, "WARNING: pending digest for %s was sent but UNVERIFIED; check with bp peek %s\n", name, name)
		} else {
			fmt.Fprintf(a.err, "WARNING: pending messages for %s were not delivered: %v\n", name, err)
		}
	}
	opts.Progress("agent open")
	fmt.Fprintf(a.out, "%s opened%s\n", name, rc)
	return nil
}

func launchHarnessName(opts bptmux.OpenOptions) string {
	switch {
	case opts.Codex:
		return "codex"
	case opts.Hermes:
		return "hermes"
	case opts.OpenCode:
		return "opencode"
	}
	return "claude"
}

// applyOpenBar gives a session bp open touched the same bar bp run sets up.
// A fresh managed launch configures it already, but a reopen of a running
// agent, a respawned pane and a helper reusing an orphaned session never pass
// through that launcher (#13). It is session display only, so reapplying is
// harmless; a failure is reported and does not fail the open.
func (a *app) applyOpenBar(name string) {
	if a.config.Legacy {
		return
	}
	if err := a.configureLocalBar(name); err != nil {
		fmt.Fprintf(a.err, "WARNING: %v\n", err)
	}
}

func (a *app) worktree(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: bp worktree add|list|rm ...")
	}
	manager := worktree.New()
	switch args[0] {
	case "add":
		if len(args) != 3 {
			return fmt.Errorf("usage: bp worktree add <repo-directory> <topic>")
		}
		entry, err := manager.Ensure(a.ctx, args[1], args[2])
		if err != nil {
			return err
		}
		fmt.Fprintln(a.out, entry.Path)
		return nil
	case "list":
		if len(args) != 2 {
			return fmt.Errorf("usage: bp worktree list <repo-directory>")
		}
		entries, err := manager.List(a.ctx, args[1])
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			fmt.Fprintln(a.out, "(no worktrees)")
			return nil
		}
		locations, err := a.tmux.Locations(a.ctx)
		if err != nil {
			return err
		}
		agents := agentsByWorktree(entries, locations)
		fmt.Fprintln(a.out, "PATH\tBRANCH\tAGENT")
		for _, entry := range entries {
			names := agents[entry.Path]
			agent := "-"
			if len(names) > 0 {
				agent = strings.Join(names, ",")
			}
			fmt.Fprintf(a.out, "%s\t%s\t%s\n", entry.Path, entry.Branch, agent)
		}
		return nil
	case "rm":
		force := false
		positional := make([]string, 0, len(args)-1)
		for _, arg := range args[1:] {
			if arg == "--force" {
				force = true
				continue
			}
			if strings.HasPrefix(arg, "-") {
				return fmt.Errorf("unknown worktree rm option: %s", arg)
			}
			positional = append(positional, arg)
		}
		if len(positional) != 2 {
			return fmt.Errorf("usage: bp worktree rm <repo-directory> <topic> [--force]")
		}
		repo, err := manager.ResolveRepo(a.ctx, positional[0])
		if err != nil {
			return err
		}
		derived, err := worktree.Derive(repo, positional[1])
		if err != nil {
			return err
		}
		if err := manager.Remove(a.ctx, repo, positional[1], force); err != nil {
			return err
		}
		fmt.Fprintf(a.out, "%s removed\n", derived.Path)
		return nil
	default:
		return fmt.Errorf("unknown worktree command: %s", args[0])
	}
}

func agentsByWorktree(entries []worktree.Info, locations []bptmux.Location) map[string][]string {
	sets := make(map[string]map[string]bool, len(entries))
	for _, entry := range entries {
		sets[entry.Path] = map[string]bool{}
	}
	for _, location := range locations {
		for _, dir := range []string{location.CurrentDir, location.StartDir} {
			if dir == "" {
				continue
			}
			for _, entry := range entries {
				if worktree.ContainsPath(entry.Path, dir) {
					sets[entry.Path][location.Session] = true
				}
			}
		}
	}
	agents := make(map[string][]string, len(entries))
	for _, entry := range entries {
		for name := range sets[entry.Path] {
			agents[entry.Path] = append(agents[entry.Path], name)
		}
		sort.Strings(agents[entry.Path])
	}
	return agents
}

func (a *app) worktreeLabels() (map[string]string, error) {
	locations, err := a.tmux.Locations(a.ctx)
	if err != nil {
		return nil, err
	}
	manager := worktree.New()
	labels := map[string]string{}
	inspected := map[string]worktree.Info{}
	failed := map[string]bool{}
	for _, location := range locations {
		if labels[location.Session] != "" {
			continue
		}
		for _, dir := range []string{location.CurrentDir, location.StartDir} {
			if dir == "" || failed[dir] {
				continue
			}
			entry, ok := inspected[dir]
			if !ok {
				entry, err = manager.Inspect(a.ctx, dir)
				if err != nil {
					failed[dir] = true
					continue
				}
				inspected[dir] = entry
			}
			if entry.Main {
				continue
			}
			labels[location.Session] = filepath.Base(entry.Repo) + "@" + entry.Branch
			break
		}
	}
	return labels, nil
}

func (a *app) close(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: bp close <name>")
	}
	name := args[0]
	if err := rejectFlag("close", name); err != nil {
		return err
	}
	before, registered, err := book.RecordStatus(a.config.Agentbooks, name)
	if err != nil {
		return err
	}
	hadSession := a.tmux.HasSession(a.ctx, name)
	if !hadSession && (!registered || before == "closed") {
		fmt.Fprintf(a.out, "%s: already closed, no change\n", name)
		return nil
	}
	if hadSession {
		if err := a.tmux.Close(a.ctx, name); err != nil {
			return err
		}
	}
	if err := book.SetStatus(a.config.Agentbooks, name, "closed", "", book.Registration{Sender: a.sender()}); err != nil {
		return err
	}
	if a.config.Lifecycle.ArchiveOnClose {
		for _, result := range a.archiveClosedEphemerals() {
			fmt.Fprintln(a.err, result)
		}
	}
	if !registered {
		before = "unregistered"
	} else if before == "" {
		before = "unset"
	}
	if hadSession && before == "closed" {
		fmt.Fprintf(a.out, "%s: tmux session closed; agentbook already closed\n", name)
	} else {
		fmt.Fprintf(a.out, "%s: %s -> closed\n", name, before)
	}
	return nil
}

// sender uses the same verified identity for envelopes and hierarchy gates.
func (a *app) sender() string { return a.senderIdentity().Label }

// cgroupProbe is the default for app.cgroup. Nil reads /proc/self/cgroup; the
// test binary replaces it so no case depends on the unit running the suite.
var cgroupProbe func() string

func (a *app) identityOptions() identity.Options {
	cgroup := a.cgroup
	if cgroup == nil {
		cgroup = cgroupProbe
	}
	// Inferred process ancestry supplies an explicitly uncertain script/cron label.
	opts := identity.Options{Infer: true, Ancestors: a.ancestors, Known: a.knownAgent, Origin: a.originProbe, Pane: func(ctx context.Context) (string, error) {
		if a.tmux == nil {
			return "", fmt.Errorf("tmux client unavailable")
		}
		return a.tmux.CallingSession(ctx)
	}, Thread: func(ctx context.Context, id string) identity.Identity {
		home := bptmux.CodexProcessInfo(0).Home
		who := book.ThreadIdentity(ctx, a.config.Agentbooks, home, id)
		if !who.Certain {
			if hint := book.LocalThreadHint(ctx, a.tmux, a.config.Agentbooks, home, id); hint.Label != "" {
				return hint
			}
		}
		return who
	}, DaemonChild: identity.DaemonChild}
	// bp msg --from is always shown as a declaration; wa send sets its own
	// unmarked From on the returned options.
	opts.From, opts.FromMarked = a.msgFrom, a.msgFrom != ""
	opts.Cgroup, opts.HostUnit = cgroup, a.hostUnit
	return opts
}

func (a *app) senderIdentity() identity.Identity {
	var who identity.Identity
	if a.resolveSender != nil {
		who = a.resolveSender()
	} else {
		who = identity.Resolve(a.ctx, a.session(), a.identityOptions())
	}
	// An unverified label must never read as an agent name (#9). The resolver
	// already marks its guesses; this is the one exit every caller passes.
	if !who.Certain && who.Label != identity.Unknown && identity.ValidName(who.Label) {
		who.Label += identity.InferMark
	}
	// A read-only book override must not redefine the hierarchy for a verified
	// sender. Use the installation's configured books for authority.
	if override := os.Getenv("AGENTBOOK"); override != "" {
		configured := false
		for _, path := range a.config.Agentbooks {
			if filepath.Clean(path) == filepath.Clean(override) {
				configured = true
			}
		}
		if !configured {
			who.Label = "scope?:" + who.Label
			who.Certain = false
			who.Source = "unverified-book-override"
		}
	}
	return who
}

// session hands the resolver a tmux client, or a genuinely nil interface when
// there is none: a nil *tmux.Client stored in an interface is not nil, and the
// resolver would call through it.
func (a *app) session() identity.Sessioner {
	if a.tmux == nil {
		return nil
	}
	return a.tmux
}

// knownAgent reports agentbook membership. Used to stop a login name that
// happens to match an agent's name from inheriting that agent's standing; an
// unreadable book means "unknown", never "known".
func (a *app) knownAgent(name string) bool {
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return false
	}
	_, ok := fleet.Agents[name]
	return ok
}

func (a *app) hasSession(name string) bool {
	if a.sessionExists != nil {
		return a.sessionExists(name)
	}
	return a.tmux.HasSession(a.ctx, name)
}

func (a *app) readCache(folders map[string]string) map[string]bpcache.State {
	if a.loadCache != nil {
		return a.loadCache(folders)
	}
	states := make(map[string]bpcache.State, len(folders))
	fleet, _ := book.LoadFleet(book.Paths(a.config.Agentbooks))
	for name, folder := range folders {
		agent := fleet.Agents[name]
		agent.Name = name
		agent.Folder = folder
		if a.tmux != nil {
			fleet.Agents[name] = agent
			state := book.RuntimeFor(a.ctx, a.tmux, fleet, name)
			states[name] = state
			continue
		}
		states[name] = bpcache.Read(book.ClaudeProjectsRootOf(agent), folder, name)
	}
	return states
}

// flushPending delivers the announcements that piled up while an agent was closed,
// as one digest, and clears the spool only for an outcome that could have put the
// text in the pane.
//
// It holds the pane lock for the whole Send. This is the OTHER half of the merge
// that cost a delivery on 2026-08-17: `bp open` was flushing this digest while
// another process pasted a message into the same composer, and one Enter submitted
// both. Send does not return until it has observed the composer clear again (or
// reported that it could not), so any bp waiting on this lock afterwards captures a
// pane that is genuinely past the digest — the handshake asked for in the incident
// review needs no extra probe of its own.
func (a *app) flushPending(name string) error {
	snapshot, err := pending.Load(a.config.StateDir, name)
	if errors.Is(err, pending.ErrReadOnly) {
		// This client cannot prune or clear the spool (a sandboxed agent with the
		// state tree mounted read-only — measured on probot-out-codex,
		// 2026-08-25). Delivering the digest anyway would repeat it on every
		// later message, since nothing could ever clear it; failing the whole
		// send would stop the agent talking at all, which is what happened.
		// So: the message goes through alone and the digest stays spooled for a
		// client that can write.
		fmt.Fprintf(a.err, "NOTE: pending announcements for %s were NOT ADDED — the spool is read-only in this environment (%v). The message is being sent alone; a client with write access will deliver the announcements.\n", name, err)
		return nil
	}
	if err != nil {
		return err
	}
	a.reportHeldPending(name, snapshot.Held)
	entries, dropped := snapshot.Entries, snapshot.Dropped
	if len(entries) == 0 {
		return nil
	}
	release, lockErr := a.lockPane(name)
	if lockErr != nil {
		// Somebody else is typing into this pane. The spool is deliberately left
		// alone: an undelivered digest must stay pending, and the next `bp open` or
		// message delivery carries it.
		return lockErr
	}
	defer release()
	digest := formatDigest(entries, dropped)
	if err := a.tmux.Send(a.ctx, name, digest); err != nil {
		if !errors.Is(err, bptmux.ErrUnverified) {
			return err
		}
		// Unconfirmed, but the digest may well be in the pane: keeping the
		// entries would repeat every announcement on the next flush. Clear them
		// and let the caller report the doubt.
		if clearErr := pending.Acknowledge(a.config.StateDir, name, entries); clearErr != nil {
			return clearErr
		}
		// And leave the queue something it can recognise. If that paste is HANGING
		// in the composer, clearing the spool has just destroyed the only proof the
		// text is bp's: every later message would queue behind what now reads as a
		// stranger's line, and only a human could unblock the pane. A
		// never-paste-again record keeps the identity alive instead — the transcript
		// witness closes it if the digest did arrive, and the same dispatch pass
		// erases the copy left behind. The sender is "bp", so nobody is notified
		// about a digest that has no author to tell.
		if a.queue != nil && book.CanWitness(digest) {
			if _, enqueueErr := a.queue.EnqueueUnverified(name, "bp", digest, err); enqueueErr != nil {
				fmt.Fprintf(a.err, "WARNING: unverified digest for %s could not be recorded in the queue: %v\n", name, enqueueErr)
			}
		}
		return err
	}
	return pending.Acknowledge(a.config.StateDir, name, entries)
}

var istanbul = time.FixedZone("Europe/Istanbul", 3*60*60)

var monthAbbreviations = [...]string{"", "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}

func formatDigest(entries []pending.Entry, dropped int) string {
	first := time.Unix(entries[0].TS, 0).In(istanbul)
	last := time.Unix(entries[len(entries)-1].TS, 0).In(istanbul)
	rangeText := fmt.Sprintf("%d %s", first.Day(), monthAbbreviations[first.Month()])
	if first.YearDay() != last.YearDay() || first.Year() != last.Year() {
		if first.Month() == last.Month() && first.Year() == last.Year() {
			rangeText = fmt.Sprintf("%d-%d %s", first.Day(), last.Day(), monthAbbreviations[first.Month()])
		} else {
			rangeText = fmt.Sprintf("%d %s-%d %s", first.Day(), monthAbbreviations[first.Month()], last.Day(), monthAbbreviations[last.Month()])
		}
	}
	var digest strings.Builder
	fmt.Fprintf(&digest, "[%d accumulated announcements — %s]", len(entries), rangeText)
	for index, entry := range entries {
		when := time.Unix(entry.TS, 0).In(istanbul)
		fmt.Fprintf(&digest, "\n%d) (%d %s %s", index+1, when.Day(), monthAbbreviations[when.Month()], when.Format("15:04"))
		if entry.Kind == "msg" {
			fmt.Fprintf(&digest, ", %s", entry.From)
		}
		fmt.Fprintf(&digest, ") %s", entry.Text)
	}
	if dropped > 0 {
		fmt.Fprintf(&digest, "\n(+%d old announcements dropped)", dropped)
	}
	return digest.String()
}

func (a *app) reportHeldPending(name string, held []pending.HeldRecord) {
	for _, record := range held {
		fmt.Fprintf(a.err, "NOTE: 1 pending record for %s held: %s; inspect %s line %d\n", name, record.Reason, filepath.Join(a.config.StateDir, "pending", name+".jsonl"), record.Line)
	}
}

func humanTokens(value int) string {
	switch {
	case value >= 1_000_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(value)/1_000_000), ".0") + "M"
	case value >= 1_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(value)/1_000), ".0") + "k"
	default:
		return strconv.Itoa(value)
	}
}

func shortAge(value time.Duration) string {
	if value < 0 {
		value = 0
	}
	switch {
	case value < 90*time.Minute:
		return fmt.Sprintf("%dm", int(value.Minutes()))
	case value < 48*time.Hour:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", value.Hours()), ".0") + "h"
	default:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", value.Hours()/24), ".0") + "d"
	}
}

// forceBusyFlag asks for a delivery that does not wait for the target to be
// free. It is spelled out rather than abbreviated because it is meant to be
// typed deliberately.
const forceBusyFlag = "--force-busy"

// cutMsgOptions takes msg's own options (--force/--force-busy, --from <label>)
// out of its arguments, wherever they stand BEFORE the message text begins.
//
// The window closes after the target name: the first non-flag argument is the
// name, the second is the first word of the message, and from there on nothing
// is read as an option. So `bp msg ada try this command: --force-busy` delivers
// those words verbatim instead of quietly forcing itself.
func cutMsgOptions(args []string) (rest []string, force bool, from string, err error) {
	rest = make([]string, 0, len(args))
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if len(rest) < 2 {
			switch {
			case arg == forceBusyFlag || arg == "--force":
				force = true
				continue
			case arg == "--from":
				if index+1 >= len(args) {
					return nil, false, "", fmt.Errorf("--from requires a label")
				}
				index++
				from = args[index]
				if err := identity.ValidFrom(from); err != nil {
					return nil, false, "", err
				}
				continue
			case strings.HasPrefix(arg, "--from="):
				from = strings.TrimPrefix(arg, "--from=")
				if err := identity.ValidFrom(from); err != nil {
					return nil, false, "", err
				}
				continue
			}
		}
		rest = append(rest, arg)
	}
	return rest, force, from, nil
}

func (a *app) neutralizeImagePaths(text string) string {
	neutralized, count := messagetext.NeutralizeImagePaths(text)
	if count > 0 && a.err != nil {
		fmt.Fprintf(a.err, "note: wrapped %d image path(s) in backticks so Claude Code keeps them as text\n", count)
	}
	return neutralized
}

const msgUsage = "usage: bp msg [--force|--force-busy] [--from <label>] <name> <message...>"

func (a *app) message(args []string) error {
	args, force, from, err := cutMsgOptions(args)
	if err != nil {
		return fmt.Errorf("%w\n%s", err, msgUsage)
	}
	if len(args) < 2 {
		return fmt.Errorf("%s", msgUsage)
	}
	// Every identity read below, including the federated and P2P paths, sees
	// the same declared label.
	a.msgFrom = from
	name, raw := args[0], strings.Join(args[1:], " ")
	if err := messagetext.Validate(raw); err != nil {
		return err
	}
	message := strings.TrimSpace(raw)
	if err := rejectFlag("msg", name); err != nil {
		return err
	}
	if message == "" {
		return fmt.Errorf("empty message")
	}
	if strings.Contains(name, "@") {
		message = a.neutralizeImagePaths(message)
		if force {
			// A federated target is a pane on somebody else's machine: its busy
			// state is not visible from here and its queue is not this queue, so
			// there is nothing here that could jump it.
			return fmt.Errorf("%s is unavailable for a federated address: the remote pane's busy state is not visible here", forceBusyFlag)
		}
		target, peer, _, err := fed.ParseAddress(name)
		if err != nil {
			return err
		}
		return a.federatedMessage(target, peer, message)
	}
	resolved, err := a.resolveNativeTarget(name)
	if err != nil {
		return err
	}
	name = resolved
	who := a.senderIdentity()
	a.noteIgnoredFrom(who)
	sender := who.Label
	if err := messagetext.Label(sender); err != nil {
		return err
	}
	if force {
		if err := a.allowForceBusy(who); err != nil {
			return err
		}
	}
	if sender == "" || sender == identity.Unknown {
		return fmt.Errorf("sender identity unavailable (%s: %s); message not sent or queued; inspect bp whoami", who.Source, who.Reason)
	}
	if err := a.checkOwnerScope(who, name); err != nil {
		return err
	}
	if a.inboxTarget(name) {
		return a.inboxMessage(who, name, message, force)
	}
	if a.queue != nil {
		a.queue.Sender = &msgq.SenderEvidence{Label: who.Label, ThreadID: who.ThreadID, Parent: who.Parent, Source: who.Source, Certain: who.Certain, Authority: who.Authoritative(), PID: os.Getpid()}
	}
	if strings.HasPrefix(message, "/") {
		if !who.Authoritative() {
			return fmt.Errorf("slash command refused: sender identity is not verified (%s)", who.Source)
		}
		// A bare slash command executes in the target CLI with no envelope and
		// no visible origin (a prefix would break the command). The only
		// authority for that is the hierarchy: root and ancestors may drive
		// their own agents' CLIs — nobody else, and never sideways. The same
		// gate will guard bp goal (roadmap §7).
		fleet, _, err := a.fleet()
		if err != nil {
			return err
		}
		root := fleet.Root
		if root == "" {
			root = "server-main"
		}
		if sender != root && !fleet.IsDescendant(name, sender) {
			return fmt.Errorf("slash command refused: %s is not above %s in the hierarchy", sender, name)
		}
		if rest, ok := strings.CutPrefix(message, "/goal"); ok {
			// The identity rides inside the payload so the target records who
			// set the goal. A bare /goal queries or clears it UI-side, so it is
			// left alone: an envelope there would become the goal text.
			if payload := strings.TrimSpace(rest); payload != "" && payload != rest {
				message = "/goal [" + sender + "] " + payload
			}
		}
	}
	// Preserve the slash-command authority decision before a leading absolute
	// image path can be wrapped and cease to look like a slash command.
	message = a.neutralizeImagePaths(message)
	if !a.hasSession(name) {
		if err := pending.Append(a.config.StateDir, name, pending.Entry{TS: time.Now().Unix(), From: sender, Kind: "msg", Text: message}); err != nil {
			if errors.Is(err, pending.ErrReadOnly) {
				// Honest refusal beats a silent drop: the target is closed, the
				// only store for it is unwritable here, so the message CANNOT be
				// kept and the sender has to know that now.
				return fmt.Errorf("%s is closed and the message cannot be stored: the spool is read-only in this environment (%w). Send through an agent/client with write access", name, err)
			}
			return err
		}
		fmt.Fprintf(a.out, "queued for %s (offline; delivered when it opens)\n", name)
		// No channel: the spool has no per-message id and bp qstat cannot see
		// it. ROUTE=offline tells a caller where the text went instead.
		fmt.Fprintln(a.out, "RESULT=queued ROUTE=offline")
		return nil
	}
	attachPending := !strings.HasPrefix(message, "/")
	var entries []pending.Entry
	if attachPending {
		// Only attach pending entries to messages that carry a digest. Slash
		// commands carry no digest, so they leave the pending spool alone.
		loaded, err := pending.Load(a.config.StateDir, name)
		if err != nil {
			return err
		}
		a.reportHeldPending(name, loaded.Held)
		entries = loaded.Entries
		message = "[" + sender + "] " + message
		if len(entries) > 0 {
			message = formatDigest(entries, loaded.Dropped) + "\n\n" + message
		}
	}
	// Nothing goes into the pane while an identical message is still in flight. This
	// is the only guard that can stop the measured duplicate: an agent whose first
	// send came back "DELIVERY UNCERTAIN" re-sent the same text twice within 33
	// seconds, all three pastes went into a streaming pane, and the recipient read
	// the same 441 characters three times. Neither the screen nor the transcript can
	// see that while it happens — the copies sit in the CLI's own input queue — so
	// the duplicate has to be refused at the source.
	if existing, ok := a.identicalInFlight(name, message); ok {
		a.reportInFlight(existing)
		return nil
	}
	if force {
		return a.forceMessage(name, sender, message, entries)
	}
	queued, channelID, err := a.deliver(name, sender, message)
	notReady, unverified := errors.Is(err, bptmux.ErrNotReady), errors.Is(err, bptmux.ErrUnverified)
	if err != nil && !notReady && !unverified {
		if errors.Is(err, bptmux.ErrNotAgent) {
			// The pane is a shell, not an agent CLI: surface a clear error
			// rather than dropping the message into a root prompt.
			if cmd, cmdErr := a.tmux.PaneCommand(a.ctx, name); cmdErr == nil && cmd != "" {
				return fmt.Errorf("target %s is not an agent CLI (%s)", name, cmd)
			}
			return fmt.Errorf("target %s is not an agent CLI", name)
		}
		return err
	}
	// The digest travelled inside the message, whether that message reached the
	// pane or the queue, so pending is cleared in every one of those cases —
	// leaving it would repeat the whole digest on the next delivery.
	if attachPending && len(entries) > 0 {
		if err := pending.Acknowledge(a.config.StateDir, name, entries); err != nil {
			return err
		}
	}
	switch {
	case unverified:
		if channelID != "" {
			fmt.Fprintf(a.out, "DELIVERY UNCERTAIN: %s; waiting for the transcript witness; status: bp qstat %s\n", name, channelID)
			a.resultLine("unverified", channelID)
			return errReported
		}

		// Not a failure and not a delivery: the keystrokes went in and nothing
		// confirmed them. Never silently "sent" again (2026-08-01 incident).
		//
		// Where the message is long enough for the transcript witness to identify,
		// the doubt is handed to something that can actually resolve it: a queue
		// record marked never-paste-again. It can only be closed by the witness
		// (or, after a wait, by an honest "could not verify" back to the sender) —
		// and it can never produce a second copy, which the ordinary queue path
		// could.
		if book.CanWitness(message) {
			// One unresolved record per message, never two. A second unverified
			// record for the same text would double every later notice and would
			// make the duplicate guard above point at whichever copy it read first.
			if existing, ok := a.identicalInFlight(name, message); ok {
				a.reportInFlight(existing)
				return errReported
			}
			if channelID, enqueueErr := a.queue.EnqueueUnverified(name, sender, message, err); enqueueErr == nil {
				// The cause travels with the message: "Enter was never pressed"
				// and "Enter went in but nothing confirmed it" need different
				// things from a human, and until 2026-08-23 both printed the same
				// sentence (six hanging pastes in one salvo, no way to tell which).
				fmt.Fprintf(a.out, "DELIVERY UNCERTAIN: %s — %s; it will not be sent again; the transcript witness will check it IF AVAILABLE (channel: %s). Status: bp qstat %s\n", name, unverifiedCause(err), channelID, channelID)
				a.resultLine("unverified", channelID)
				return errReported
			}
		}
		fmt.Fprintf(a.out, "sent but UNVERIFIED: %s — the message was not visible in the pane; inspect with bp peek %s before sending again\n", name, name)
		a.resultLine("unverified", "")
		return errReported
	case notReady:
		fmt.Fprintf(a.out, "NOT DELIVERED: %s — %s; message queued (channel: %s). Status: bp qstat %s\n", name, deliveryReason(err, bptmux.ErrNotReady), channelID, channelID)
		a.resultLine("queued", channelID)
		return nil
	case !queued:
		fmt.Fprintln(a.out, "sent")
		a.resultLine("delivered", channelID)
		return nil
	}
	fmt.Fprintf(a.out, "QUEUED (channel: %s). Check: bp qstat %s\n", channelID, channelID)
	// A queued message is not evidence the agent is working; print the cause.
	if why := a.queue.Reason(channelID); strings.Contains(why, bptmux.ErrClaudeHomeUnknown.Error()) {
		// Nothing is wrong with the target: this process (typically a systemd
		// unit without HOME, on a host whose user database has no home for its
		// uid) cannot read Claude transcripts, and the daemon delivers instead.
		fmt.Fprintln(a.out, "WAITING FOR THE DAEMON: this bp process cannot locate Claude transcripts (no CLAUDE_CONFIG_DIR, HOME is not set and the user database has no home for this uid); the message is queued and the bp daemon will deliver it")
	} else if why != "" {
		fmt.Fprintf(a.out, "WAITING REASON: %s — inspect with bp peek %s\n", why, name)
	}
	a.resultLine("queued", channelID)
	return nil
}

// allowForceBusy decides who may put a message in front of a busy agent.
//
// It accepts a verified main-agent identity or a child CLI directly supervised
// by the bp daemon. The bridge earns this narrow force exception from its
// verified process ancestry, not from AGENT=whatsapp; this does not change
// Authoritative or grant hierarchy and slash-command authority. Same-UID/root
// processes still require OS isolation for an adversarial boundary.
//
// What it protects is the property that makes the flag safe at all: forced
// messages are RARE. The plumbing that carries Tuna's own words (the WhatsApp
// bridge, root, bp itself) may interrupt a working agent; ordinary agent-to-agent
// traffic queues like everything else, or the queue's ordering guarantees mean
// nothing.
func (a *app) allowForceBusy(who identity.Identity) error {
	// Only the agentbook is read here, never the live fleet: the gate needs the
	// root's NAME, and asking tmux for states would make a refusal depend on which
	// panes happen to be open.
	root := "server-main"
	if fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks)); err == nil && fleet.Root != "" {
		root = fleet.Root
	}
	forceIdentity := who.Authoritative() || (who.Source == "bp-daemon-child" && who.Certain)
	if forceIdentity {
		// The daemon-child source is verified by process ancestry; the bridge's
		// AGENT value alone no longer establishes one of these identities.
		for _, allowed := range append([]string{root, "bp"}, messagetext.HumanChannels()...) {
			if who.Label == allowed {
				return nil
			}
		}
	}
	return fmt.Errorf("force-busy is reserved for infrastructure (root/bp/wa/whatsapp); send the reason to server-main (identity: %s, source: %s)",
		who.Label, who.Source)
}

// forceMessage queues a forced message and then makes the queue look at it at
// once, instead of waiting up to 30 seconds for the daemon's next pass.
//
// It goes through the QUEUE on purpose. Everything that keeps two writers out of
// one composer — the pane lock, the duplicate guard, one paste per pass, the
// transcript witness — lives in the dispatch path, and the bridge that used to
// paste into busy panes by hand had none of it. Forcing is therefore a flag on a
// record, never a shortcut around the delivery.
func (a *app) forceMessage(name, sender, message string, entries []pending.Entry) error {
	waiting := 0
	if rows, err := a.queue.List(); err == nil {
		for _, row := range rows {
			// Forced records already in the line are not "in the way": the new one
			// falls in behind them, in send order.
			if row.To == name && !row.ForceBusy {
				waiting++
			}
		}
	}
	channelID, err := a.queue.EnqueueUnique(name, sender, message, true, dedupWindow)
	if err != nil {
		return err
	}
	// The digest travelled inside this message, so the spool is cleared exactly as
	// on the ordinary path — leaving it would repeat every announcement.
	if len(entries) > 0 {
		if err := pending.Acknowledge(a.config.StateDir, name, entries); err != nil {
			return err
		}
	}
	if waiting > 0 {
		fmt.Fprintf(a.out, "warning: the target has %d waiting messages; the forced message will be delivered out of order\n", waiting)
	}
	fmt.Fprintf(a.out, "FORCE queued: %s (channel: %s). Status: bp qstat %s\n", name, channelID, channelID)
	a.dispatchNow()
	// The verdict is read back from the record itself, not from the pass's report
	// lines: the pass may have been a no-op (daemon held the dispatch lock) and
	// the record then delivers within the daemon's next tick. "queued" therefore
	// means "in flight", never "failed".
	if status, done := a.queue.Finished(channelID); done {
		if msgq.IsUnverifiedDelivery(status) {
			a.resultLine("unverified", channelID)
			return errReported
		}
		if msgq.IsVerifiedDelivery(status) {
			a.resultLine("delivered", channelID)
			return nil
		}
		if strings.HasPrefix(status, "not delivered") {
			fmt.Fprintf(a.out, "FORCE NOT DELIVERED: %s — %s. Status: bp qstat %s\n", name, status, channelID)
			a.resultLine("unverified", channelID)
			return errReported
		}
	}
	a.resultLine("queued", channelID)
	return nil
}

// dispatchNow runs one dispatch pass from the CLI so a forced message does not
// wait for the daemon's tick.
//
// The pass is the daemon's own, probes included: without the transcript witness
// and the turn probe this pass would be a WEAKER writer than the daemon — it
// would paste into a streaming agent and re-paste a message the transcript has
// already seen. The dispatch lock is non-blocking, so if the daemon happens to be
// mid-pass this call does nothing at all and the daemon delivers within its
// tick; that race needs no coordination beyond the lock itself.
func (a *app) dispatchNow() {
	a.prepareDispatch()
	if a.queue == nil || a.tmux == nil {
		return
	}
	if err := a.queue.Dispatch(a.ctx, a.tmux, a.reportDispatchLine); err != nil {
		fmt.Fprintf(a.err, "WARNING: delivery pass could not run: %v\n", err)
	}
}

// dispatchChannelID matches the queue channel ids that dispatch report lines
// name: local "q" + digits, P2P "p" + hex.
var dispatchChannelID = regexp.MustCompile(`\b(q[0-9]{6,}|p[0-9a-f]{24,})\b`)

// reportDispatchLine prints a delivery-pass line, dropping lines about other
// agents' records when the command enqueued its own (see app.ownChannels).
// Those records are unaffected; bp qstat and the daemon still report them.
func (a *app) reportDispatchLine(line string) {
	if len(a.ownChannels) > 0 {
		ids := dispatchChannelID.FindAllString(line, -1)
		own := len(ids) == 0
		for _, id := range ids {
			own = own || a.ownChannels[id]
		}
		if !own {
			return
		}
	}
	fmt.Fprintln(a.err, line)
}

func (a *app) prepareDispatch() {
	if a.queue == nil || a.tmux == nil {
		return
	}
	a.queue.PrepareDispatch(func() {
		a.queue.SetPaneLock(a.lockPane)
		if fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks)); err == nil && fleet.Root != "" {
			a.queue.NoticeOwner = fleet.Root
		}
		a.queue.CanWitness = book.CanWitness
		a.wireFraming()
		if len(a.config.Agentbooks) > 0 {
			projects := bptmux.ClaudeProjectsRoot()
			a.queue.Witness = book.DeliveryWitness(a.config.Agentbooks, projects)
			a.queue.WitnessAll = book.DeliveryWitnessAll(a.config.Agentbooks, projects)
			a.queue.CanWitness = book.CanWitness
			a.queue.HasTranscript = book.TranscriptExists(a.config.Agentbooks, projects)
			a.queue.TurnOpen = book.TurnOpenProbe(a.config.Agentbooks, projects)
			a.queue.RuntimeBlock = book.RuntimeBlockProbe(a.config.Agentbooks)
			a.queue.Binding = book.DeliveryBindingProbe(a.config.Agentbooks)
			a.queue.Batch = msgq.BatchConfig{Enabled: a.config.Delivery.Batch, MaxMessages: a.config.Delivery.BatchMaxMessages, MaxBytes: a.config.Delivery.BatchMaxBytes, Targets: a.config.Delivery.BatchTargets, Highlight: a.config.Delivery.BatchHighlight}
			a.queue.CanBatch = book.CanBatch
			a.queue.BatchGate = a.queue.CLIBatchCheck()
			if a.config.StateDir != "" {
				a.queue.DeferCold = delivery.AnnounceDeferrer(a.config.StateDir, book.AnnounceWarmProbe(a.config.Agentbooks))
			}
		}
	})
}

// wireFraming installs the untrusted-input framer on a.queue so a record from
// outside this machine is delivered wrapped in a guard frame, while a local
// record is delivered unchanged. The same framer key (under StateDir) backs the
// daemon, so a record the daemon, a synchronous bp msg and the hook path all
// touch frames to identical bytes. It needs only StateDir — no tmux — so the
// Claude hook delivery path (an agent outside any pane) frames exactly as
// terminal dispatch does. On a framer-load error it fails CLOSED: external
// records are HELD, not pasted raw, and the gap is written to the audit log the
// owner reads. (bp-guard D2.) Safe to call repeatedly.
func (a *app) wireFraming() {
	if a.queue == nil || a.config.StateDir == "" {
		return
	}
	a.queue.FrameExternal = delivery.External
	if render, err := delivery.Renderer(a.config.StateDir); err != nil {
		a.queue.Render = delivery.FailClosedRenderer()
		fmt.Fprintf(a.err, "bp: inbound framing unavailable: %v; external messages are HELD, not delivered unframed\n", err)
		if a.frameUnavailableAlertDue() {
			if auditErr := audit.Append(a.config.StateDir, audit.Event{Kind: "guard.frame.unavailable", Severity: audit.Alert, Reason: err.Error()}); auditErr != nil {
				fmt.Fprintf(a.err, "bp: could not record guard.frame.unavailable: %v\n", auditErr)
			}
		}
	} else {
		a.queue.Render = render
	}
}

// frameUnavailableAlertDue rate-limits the guard.frame.unavailable audit alert to
// at most once per hour. wireFraming runs on every dispatching bp command (via
// prepareDispatch), so a persistently broken framer would otherwise append one
// Alert per bp invocation and bury the audit log the owner reads. The marker
// file's mtime under <state>/guard/ is the clock. A broken framer still prints
// the per-call stderr warning every time; only the durable audit record is
// throttled. On any marker error the call fails toward alerting, since a silently
// dropped framing alert is worse than a duplicate line.
func (a *app) frameUnavailableAlertDue() bool {
	marker := filepath.Join(a.config.StateDir, "guard", "frame-unavailable.alerted")
	if info, err := os.Stat(marker); err == nil && time.Since(info.ModTime()) < time.Hour {
		return false
	}
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		return true
	}
	if f, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		_ = f.Close()
	}
	now := time.Now()
	_ = os.Chtimes(marker, now, now)
	return true
}

// dedupWindow is how long an identical message to the same target counts as still
// on the way. It is sized on the measured retry burst — three sends of the same 441
// characters inside 33 seconds — with room for the slower version of the same
// mistake: an agent that re-sends after a minute or two of silence. Ten minutes is
// also the horizon inside which a queued message is normally either delivered or
// settled, so a legitimate "say it again, it never arrived" after that still goes
// through untouched.
const dedupWindow = 10 * time.Minute

// identicalInFlight reports an existing queue record for this target carrying
// exactly this text, queued within dedupWindow. Records that will never be pasted
// again count too: their text may already be in the agent, which is the strongest
// possible reason not to send a second copy.
func (a *app) identicalInFlight(name, message string) (msgq.Message, bool) {
	if a.queue == nil {
		return msgq.Message{}, false
	}
	return a.queue.RecentIdentical(name, message, dedupWindow)
}

// reportInFlight refuses a duplicate OUT LOUD, and with the existing record's live
// status in the same breath.
//
// That second half is the point, and it is what keeps this guard from backfiring.
// The sender did not repeat itself out of stubbornness — it repeated itself because
// it could not SEE that the message had landed. Forbidding the retry without
// showing the state would push the same sender onto a channel bp cannot see at all
// (WhatsApp, a file, keys typed into tmux by hand), and the duplicate would simply
// become invisible. So the record's status is quoted verbatim, together with the
// one command that overrides the refusal: a silent success is worse than a loud
// failure.
func (a *app) reportInFlight(existing msgq.Message) {
	status, err := a.queue.Status(existing.ID)
	if err != nil || status == "" {
		status = existing.Reason
	}
	fmt.Fprintf(a.out, "IDENTICAL TEXT ALREADY IN FLIGHT — channel %s. Status: %s\n", existing.ID, status)
	fmt.Fprintf(a.out, "Wait, or override with: bp qcancel %s && bp msg ...\n", existing.ID)
	a.resultLine("duplicate", existing.ID)
}

// resultLine is the STABLE machine-readable outcome of a `bp msg` run, printed
// as the LAST line of output. It exists under a contract (server-whatsapp,
// 2026-08-21): the bridge used to branch on the Turkish prose above it with
// regexes, and a rewording would have silently sent it down the wrong path.
//
// The contract: the final line is `RESULT=<verdict>` with an optional
// ` CHANNEL=<id>` (an offline target gets ` ROUTE=offline` and no channel), verdict is one of delivered|queued|unverified|duplicate, and
// neither the keys nor the verdict words ever change — new information arrives
// as NEW keys appended to the line, never by renaming these. Failures that
// return an error (unknown target, refused flag) keep signalling through the
// exit code, as they always have.
func (a *app) resultLine(verdict, channel string) {
	if channel != "" {
		fmt.Fprintf(a.out, "RESULT=%s CHANNEL=%s\n", verdict, channel)
		return
	}
	fmt.Fprintf(a.out, "RESULT=%s\n", verdict)
}

func (a *app) federatedMessage(target, peer, message string) error {
	who := a.senderIdentity()
	a.noteIgnoredFrom(who)
	if who.Label == "" || who.Label == identity.Unknown {
		return fmt.Errorf("sender identity unavailable (%s: %s); message not sent or queued; inspect bp whoami", who.Source, who.Reason)
	}
	// A remote agent is not in the local tree, so a declared owner's scope
	// can never contain it.
	if owner, err := a.ownerScope(who); err != nil {
		return err
	} else if owner != "" {
		return fmt.Errorf("refused: %s is declared for %s (BP_OWNER) and may only message %s or agents below it; %s@%s is on another machine", who.Label, owner, owner, target, peer)
	}
	if a.config.P2P != nil && a.config.P2P.Enabled {
		return a.p2pMessage(target, peer, message)
	}
	if a.config.Fed == nil {
		return fmt.Errorf("federation is not configured on this machine")
	}
	sender := a.sender()
	switch a.config.Fed.Mode {
	case "hub":
		peers, err := fed.LoadPeers(a.config.StateDir)
		if err != nil {
			return err
		}
		id, err := fed.QueueOutbound(a.config.StateDir, peers, peer, target, sender+"@"+a.config.Fed.PeerName, message)
		if err != nil {
			return err
		}
		fmt.Fprintf(a.out, "queued for peer %s (channel: %s)\n", peer, id)
		return nil
	case "client":
		client := fed.NewClient(a.config.Fed.Hub, a.config.Fed.Token)
		id, err := client.Send(a.ctx, peer, target, sender, message)
		if err != nil {
			return err
		}
		_ = fed.Journal(a.config.StateDir, "out", id, sender+"@"+a.config.Fed.PeerName, target+"@"+peer, message)
		fmt.Fprintln(a.out, "sent via hub")
		return nil
	default:
		return fmt.Errorf("unsupported federation mode: %s", a.config.Fed.Mode)
	}
}

func (a *app) deliver(name, sender, message string) (queued bool, channelID string, err error) {
	if err := messagetext.Validate(message); err != nil {
		return false, "", err
	}
	if err := messagetext.Label(sender); err != nil {
		return false, "", err
	}
	if a.deliverMessage != nil {
		return a.deliverMessage(name, sender, message)
	}
	if !a.tmux.HasSession(a.ctx, name) {
		return false, "", fmt.Errorf("no open session named %s", name)
	}
	channelID, err = a.queue.EnqueueUnique(name, sender, message, false, dedupWindow)
	if err != nil {
		return false, "", err
	}
	if a.ownChannels == nil {
		a.ownChannels = map[string]bool{}
	}
	a.ownChannels[channelID] = true
	a.dispatchNow()
	record, readErr := a.queue.Record(channelID)
	if readErr != nil {
		return true, channelID, readErr
	}
	if msgq.IsUnverifiedDelivery(record.Status) || (record.Status == "" && record.NoRepaste) {
		return true, channelID, bptmux.ErrUnverified
	}
	if msgq.IsVerifiedDelivery(record.Status) {
		return false, channelID, nil
	}
	if strings.HasPrefix(record.Status, "not delivered") {
		return false, channelID, fmt.Errorf("message was not delivered: %s (channel %s)", record.Status, channelID)
	}
	if record.Attempts > 0 {
		return true, channelID, fmt.Errorf("%w: %s", bptmux.ErrNotReady, record.Reason)
	}
	return true, channelID, nil
}

// deliveryTally accumulates per-target deliver() outcomes for the batch commands
// (announce, compact). A non-agent target (ErrNotAgent) is recorded as a SKIP
// with no hard error, so a single session that dropped to a shell neither fails
// the whole batch nor has the message injected into its shell prompt. An
// UNVERIFIED delivery gets its own bucket: it must never be tallied as sent, and
// it is not an error either — nobody may retry it.
type deliveryTally struct {
	sent       int
	channels   []string
	skipped    int
	unverified []string
	errs       []error
}

// record buckets one deliver() result and reports whether it counted as a real
// delivery (queued or sent), so callers can update per-target bookkeeping only
// on success. A provable non-delivery (ErrNotReady) arrives already queued, so
// it counts like any other queued message — the message is not lost and the
// queue will retry it.
func (t *deliveryTally) record(target string, queued bool, channelID string, err error) bool {
	switch {
	case errors.Is(err, bptmux.ErrUnverified):
		t.unverified = append(t.unverified, target)
		return false
	case errors.Is(err, bptmux.ErrNotAgent):
		t.skipped++
		return false
	case errors.Is(err, bptmux.ErrNotReady) && queued:
		t.channels = append(t.channels, channelID)
		return true
	case err != nil:
		t.errs = append(t.errs, fmt.Errorf("%s: %w", target, err))
		return false
	}
	if queued {
		t.channels = append(t.channels, channelID)
	} else {
		t.sent++
	}
	return true
}

// report prints the unverified bucket, if any. It is a separate line so the
// existing summaries stay byte-identical whenever every delivery was clean.
func (t *deliveryTally) report(out *os.File) {
	if len(t.unverified) > 0 {
		fmt.Fprintf(out, "unverified: %d (%s) — inspect with bp peek\n", len(t.unverified), strings.Join(t.unverified, ", "))
	}
}

const announceUsage = "usage: bp announce [--now | --rate N] [--dry-run] [--] <message...>"

// announceOptions are bp announce's flags. rate is the spread rate in agents
// per minute; 0 delivers to every warm agent at once.
type announceOptions struct {
	dryRun bool
	rate   int
	words  []string
}

// parseAnnounceArgs reads bp announce's flags. --now and --rate are flags only
// before the first message word, and a literal -- ends them, so an
// announcement whose text mentions them keeps its words and its delivery
// mode. --dry-run is recognised anywhere, as it always was. Without --now or
// --rate the rate comes from announce.ratePerMinute.
func parseAnnounceArgs(args []string, configured int) (announceOptions, error) {
	options := announceOptions{rate: configured, words: make([]string, 0, len(args))}
	now, rateSet, flags := false, false, true
	for index := 0; index < len(args); index++ {
		arg := args[index]
		switch {
		case arg == "--dry-run":
			options.dryRun = true
		case !flags:
			options.words = append(options.words, arg)
		case arg == "--":
			flags = false
		case arg == "--now":
			now = true
		case arg == "--rate" || strings.HasPrefix(arg, "--rate="):
			value, inline := strings.CutPrefix(arg, "--rate=")
			if !inline {
				if index+1 >= len(args) {
					return announceOptions{}, fmt.Errorf("--rate needs a number of agents per minute (1 or more); %s", announceUsage)
				}
				index++
				value = args[index]
			}
			rate, err := strconv.Atoi(value)
			if err != nil || rate < 1 {
				return announceOptions{}, fmt.Errorf("--rate must be a whole number of agents per minute, 1 or more (got %q); use --now to deliver to every warm agent at once; %s", value, announceUsage)
			}
			options.rate, rateSet = rate, true
		default:
			flags = false
			options.words = append(options.words, arg)
		}
	}
	if now && rateSet {
		return announceOptions{}, fmt.Errorf("--now and --rate cannot be combined; %s", announceUsage)
	}
	if now {
		options.rate = 0
	}
	if options.rate < 0 {
		return announceOptions{}, fmt.Errorf("announce.ratePerMinute must be 0 or more (bp config check)")
	}
	if len(options.words) == 0 {
		return announceOptions{}, fmt.Errorf("%s", announceUsage)
	}
	return options, nil
}

// announceInterval is the gap between two spread deliveries at rate per minute.
func announceInterval(rate int) time.Duration {
	return time.Minute / time.Duration(rate)
}

func (a *app) announce(args []string) error {
	options, err := parseAnnounceArgs(args, a.config.Announce.RatePerMinute)
	if err != nil {
		return err
	}
	dryRun, words := options.dryRun, options.words
	if err := messagetext.Validate(strings.Join(words, " ")); err != nil {
		return err
	}
	who := a.senderIdentity()
	if !who.Authoritative() {
		return fmt.Errorf("sender identity is not verified (%s)", who.Source)
	}
	sender := who.Label
	if err := messagetext.Label(sender); err != nil {
		return err
	}
	fleet, states, err := a.fleet()
	if err != nil {
		return err
	}
	if _, ok := fleet.Agents[sender]; !ok && sender != "server-main" {
		return fmt.Errorf("sender %s is not in the agentbook hierarchy", sender)
	}
	targets := announcementCandidates(fleet, sender)
	cacheStates := a.cacheStates(fleet, states)
	messageText := strings.Join(words, " ")
	if !dryRun {
		messageText = a.neutralizeImagePaths(messageText)
	}
	message := delivery.AnnouncePrefix(sender) + messageText
	var tally deliveryTally
	deferred, coldCost, warm := 0, 0, 0
	var spread []string
	for _, target := range targets {
		cacheState := cacheStates[target]
		live := states[target].Alive
		hint, _ := cacheState.CacheHint()
		if !live || hint != "warm~" {
			deferred++
			coldCost += cacheState.CtxTokens
			if !dryRun {
				if appendErr := pending.Append(a.config.StateDir, target, pending.Entry{TS: time.Now().Unix(), From: sender, Kind: "announce", Text: messageText}); appendErr != nil {
					tally.errs = append(tally.errs, fmt.Errorf("%s: %w", target, appendErr))
				}
			}
			continue
		}
		warm++
		if dryRun {
			continue
		}
		if options.rate > 0 {
			spread = append(spread, target)
			continue
		}
		queued, channelID, deliveryErr := a.deliver(target, sender, message)
		tally.record(target, queued, channelID, deliveryErr)
	}
	if dryRun {
		fmt.Fprintf(a.out, "would send: %d, would defer: %d\n", warm, deferred)
		fmt.Fprintf(a.out, "deferred context: ~%s tokens (%d targets: %d estimated warm, %d cold/unknown)\n", humanTokens(coldCost), len(targets), warm, deferred)
		fmt.Fprintln(a.out, a.announceSchedulePreview(warm, options.rate))
		return nil
	}
	if options.rate == 0 {
		fmt.Fprintf(a.out, "sent: %d, deferred: %d\n", tally.sent+len(tally.channels), deferred)
		tally.report(a.out)
		return errors.Join(tally.errs...)
	}
	queued, spooled, last := a.spreadAnnouncement(spread, sender, message, announceInterval(options.rate), &tally)
	deferred += spooled
	fmt.Fprintf(a.out, "queued: %s, deferred: %d\n", spreadSummary(queued, options.rate, last.Sub(time.Now())), deferred)
	tally.report(a.out)
	return errors.Join(tally.errs...)
}

// spreadAnnouncement queues the announcement for each warm target at its own
// slot (msgq.Queue.EnqueueSpread) and runs one delivery pass, which takes the
// slots that are already due; the daemon releases the rest as their slots
// come. It returns how many stay queued or went out, how many the pass moved
// to the offline spool because the target was no longer warm, and the last
// slot handed out.
func (a *app) spreadAnnouncement(targets []string, sender, message string, interval time.Duration, tally *deliveryTally) (queued, spooled int, last time.Time) {
	if len(targets) == 0 {
		return 0, 0, last
	}
	if err := messagetext.Validate(message); err != nil {
		tally.errs = append(tally.errs, err)
		return 0, 0, last
	}
	if a.queue == nil {
		tally.errs = append(tally.errs, fmt.Errorf("message queue unavailable"))
		return 0, 0, last
	}
	type queuedTarget struct{ name, channel string }
	var enqueued []queuedTarget
	for _, target := range targets {
		if !a.hasSession(target) {
			tally.errs = append(tally.errs, fmt.Errorf("%s: no open session named %s", target, target))
			continue
		}
		channelID, slot, err := a.queue.EnqueueSpread(target, sender, message, interval, dedupWindow)
		if err != nil {
			tally.errs = append(tally.errs, fmt.Errorf("%s: %w", target, err))
			continue
		}
		if a.ownChannels == nil {
			a.ownChannels = map[string]bool{}
		}
		a.ownChannels[channelID] = true
		enqueued = append(enqueued, queuedTarget{target, channelID})
		if slot.After(last) {
			last = slot
		}
	}
	if len(enqueued) > 0 {
		a.dispatchNow()
	}
	for _, entry := range enqueued {
		record, err := a.queue.Record(entry.channel)
		switch {
		case err != nil:
			tally.errs = append(tally.errs, fmt.Errorf("%s: %w", entry.name, err))
		case record.Status == msgq.StatusDeferredCold:
			spooled++
		case msgq.IsUnverifiedDelivery(record.Status) || (record.Status == "" && record.NoRepaste):
			tally.unverified = append(tally.unverified, entry.name)
		case strings.HasPrefix(record.Status, "not delivered"):
			tally.errs = append(tally.errs, fmt.Errorf("%s: message was not delivered: %s (channel %s)", entry.name, record.Status, entry.channel))
		default:
			queued++
		}
	}
	return queued, spooled, last
}

// spreadSummary is the "queued:" part of bp announce's summary line.
func spreadSummary(queued, rate int, untilLast time.Duration) string {
	switch {
	case queued == 0:
		return "0"
	case untilLast < time.Second:
		return fmt.Sprintf("%d (%d/min, now)", queued, rate)
	}
	return fmt.Sprintf("%d (%d/min, last in ~%s)", queued, rate, untilLast.Round(time.Second))
}

// announceSchedulePreview is the schedule line of bp announce --dry-run. It
// reads the queue's current schedule and changes nothing.
func (a *app) announceSchedulePreview(warm, rate int) string {
	switch {
	case rate == 0:
		return fmt.Sprintf("schedule: all %d at once (--now)", warm)
	case warm == 0:
		return fmt.Sprintf("schedule: %d/min, nothing to send", rate)
	}
	now := time.Now()
	first := now
	if a.queue != nil {
		first = a.queue.NextSlot(announceInterval(rate))
	}
	last := first.Add(time.Duration(warm-1) * announceInterval(rate))
	if last.Sub(now) < time.Second {
		return fmt.Sprintf("schedule: %d/min, all now", rate)
	}
	return fmt.Sprintf("schedule: %d/min, last at ~%s (in ~%s)", rate, last.Local().Format("15:04:05"), last.Sub(now).Round(time.Second))
}

func announcementCandidates(fleet book.Fleet, sender string) []string {
	targets := make([]string, 0)
	for _, name := range fleet.Order {
		if name == sender || strings.HasPrefix(name, "lab-") {
			continue
		}
		if sender == "server-main" || sender == fleet.Root || fleet.IsDescendant(name, sender) {
			targets = append(targets, name)
		}
	}
	return targets
}

func announcementTargets(fleet book.Fleet, states map[string]book.State, sender string) []string {
	targets := make([]string, 0)
	for _, name := range fleet.Order {
		state, open := states[name]
		if name == sender || strings.HasPrefix(name, "lab-") || !open || !state.Alive {
			continue
		}
		if sender == "server-main" || sender == fleet.Root || fleet.IsDescendant(name, sender) {
			targets = append(targets, name)
		}
	}
	return targets
}

type compactOptions struct {
	minAge  time.Duration
	exclude []string
	// apply sends. Listing is the default so a mistyped compact can never
	// interrupt an agent; --dry-run is kept as a no-op synonym of the default.
	apply bool
	// all selects every descendant of the sender instead of the policy set.
	// The policy selection is the default; --policy is a no-op synonym of it.
	all    bool
	idle   time.Duration
	minCtx int
}

func defaultCompactOptions() compactOptions {
	return compactOptions{minAge: 30 * time.Minute, idle: 24 * time.Hour, minCtx: 200_000}
}

type compactSkip struct {
	Name string
	Age  time.Duration
}

type compactPlan struct {
	Send            []string
	SkippedRecent   []compactSkip
	Excluded        []string
	UnknownExcludes []string
}

// compactValue reads the value of a "--flag value" or "--flag=value" pair and
// reports the index of the last argument it consumed.
func compactValue(args []string, index int, name, want string) (string, int, error) {
	if args[index] == name {
		if index+1 >= len(args) {
			return "", index, fmt.Errorf("%s requires %s", name, want)
		}
		return args[index+1], index + 1, nil
	}
	return strings.TrimPrefix(args[index], name+"="), index, nil
}

func parseCompactArgs(args []string) (compactOptions, error) {
	opts := defaultCompactOptions()
	seen := map[string]bool{}
	// The two back-compat no-ops name the defaults that --apply and --all
	// override. Asking for both halves of such a pair is self-contradictory,
	// and letting the explicit flag win silently resolves it the dangerous
	// way: --apply --dry-run would send, --all --policy would sweep wider
	// than asked. Refuse instead, here in parsing, before anything is read
	// or delivered.
	dryRun, policy := false, false
	for index := 0; index < len(args); index++ {
		arg := args[index]
		name, _, hasValue := strings.Cut(arg, "=")
		once := func() error {
			if seen[name] {
				return fmt.Errorf("%s may only be specified once", name)
			}
			seen[name] = true
			return nil
		}
		if hasValue {
			switch name {
			case "--apply", "--all", "--dry-run", "--policy":
				return opts, fmt.Errorf("%s takes no value", name)
			}
		}
		switch name {
		case "--apply":
			opts.apply = true
		case "--all":
			opts.all = true
		case "--dry-run":
			// Back-compat no-op: listing is already the default.
			dryRun = true
		case "--policy":
			// Back-compat no-op: the policy selection is already the default.
			policy = true
		case "--min-age":
			value, next, err := compactValue(args, index, name, "a value in minutes")
			if err != nil {
				return opts, err
			}
			index = next
			if err := once(); err != nil {
				return opts, err
			}
			minutes, err := strconv.Atoi(value)
			if err != nil || minutes < 0 {
				return opts, fmt.Errorf("invalid --min-age minutes: %s", value)
			}
			opts.minAge = time.Duration(minutes) * time.Minute
		case "--idle-hours":
			value, next, err := compactValue(args, index, name, "a value in hours")
			if err != nil {
				return opts, err
			}
			index = next
			if err := once(); err != nil {
				return opts, err
			}
			hours, err := strconv.Atoi(value)
			if err != nil || hours < 0 {
				return opts, fmt.Errorf("invalid --idle-hours: %s", value)
			}
			opts.idle = time.Duration(hours) * time.Hour
		case "--min-ctx":
			value, next, err := compactValue(args, index, name, "a token count")
			if err != nil {
				return opts, err
			}
			index = next
			if err := once(); err != nil {
				return opts, err
			}
			tokens, err := strconv.Atoi(value)
			if err != nil || tokens < 0 {
				return opts, fmt.Errorf("invalid --min-ctx tokens: %s", value)
			}
			opts.minCtx = tokens
		case "--exclude":
			value, next, err := compactValue(args, index, name, "a comma-separated list")
			if err != nil {
				return opts, err
			}
			index = next
			for _, part := range strings.Split(value, ",") {
				if part = strings.TrimSpace(part); part != "" {
					opts.exclude = append(opts.exclude, part)
				}
			}
		default:
			return opts, fmt.Errorf("unknown compact option: %s", arg)
		}
	}
	if opts.apply && dryRun {
		return opts, fmt.Errorf("--apply and --dry-run contradict each other: bp compact alone already lists without sending")
	}
	if opts.all && policy {
		return opts, fmt.Errorf("--all and --policy contradict each other: --all sweeps the whole subtree, --policy is the default selector")
	}
	return opts, nil
}

// selectCompactTargets computes the compact plan from the announce-style target
// set. server-main and the sender are hard-excluded regardless of flags; user
// --exclude names and min-age recency further trim the set.
func selectCompactTargets(fleet book.Fleet, states map[string]book.State, sender string, exclude []string, lastCompact map[string]time.Time, minAge time.Duration, now time.Time) compactPlan {
	excludeSet := map[string]bool{}
	for _, name := range exclude {
		if name = strings.TrimSpace(name); name != "" {
			excludeSet[name] = true
		}
	}
	base := announcementTargets(fleet, states, sender)
	baseSet := map[string]bool{}
	for _, name := range base {
		baseSet[name] = true
	}
	plan := compactPlan{}
	for _, name := range base {
		if name == "server-main" || name == sender {
			continue // hard safety exclusions, always applied
		}
		if excludeSet[name] {
			plan.Excluded = append(plan.Excluded, name)
			continue
		}
		if last, ok := lastCompact[name]; ok {
			if age := now.Sub(last); age < minAge {
				plan.SkippedRecent = append(plan.SkippedRecent, compactSkip{Name: name, Age: age})
				continue
			}
		}
		plan.Send = append(plan.Send, name)
	}
	for name := range excludeSet {
		if !baseSet[name] {
			plan.UnknownExcludes = append(plan.UnknownExcludes, name)
		}
	}
	sort.Strings(plan.UnknownExcludes)
	return plan
}

// Decision reasons used by compact/announce output.
const (
	compactPending  = "will send"
	compactSent     = "sent"
	compactBusy     = "BUSY, skipped"
	compactClosed   = "closed"
	compactSmallCtx = "context too small"
	compactExcluded = "excluded"
	compactNoCache  = "transcript unreadable"
	compactNotAgent = "not an agent CLI, skipped"
	// Enter was pressed but nothing confirmed the composer cleared. Never
	// counted as "sent": the operator has to look at the pane.
	compactUnverified = "sent but UNVERIFIED (bp peek)"
)

// compactDecision is one row of the decision table: what bp measured about an
// agent and what it did — or would do — about it.
type compactDecision struct {
	Name string
	// Age of the last real human turn; negative when unknown.
	Age time.Duration
	// Context tokens; negative when unknown.
	Tokens int
	// Send marks a row that passed every filter, i.e. a target.
	Send   bool
	Reason string
}

func decisionRow(name string, state bpcache.State) compactDecision {
	row := compactDecision{Name: name, Age: -1, Tokens: -1}
	if state.LastHumanAge >= 0 {
		row.Age = state.LastHumanAge
	}
	if state.Known {
		row.Tokens = state.CtxTokens
	}
	return row
}

// policyDecisions is the standing compaction policy: a live claude agent whose
// last human turn is older than --idle-hours and whose context is above
// --min-ctx gets /compact. server-main is never a target, and an agent compacted
// inside the --min-age window is left alone so a repeated run cannot double-send
// while the transcript still reports the pre-compact token count.
func policyDecisions(fleet book.Fleet, states map[string]book.State, cacheStates map[string]bpcache.State, commands map[string]string, lastCompact map[string]time.Time, opts compactOptions, now time.Time) []compactDecision {
	rows := make([]compactDecision, 0, len(fleet.Order))
	for _, name := range fleet.Order {
		if name == "server-main" || name == fleet.Root {
			continue // never compact the orchestrator
		}
		state := cacheStates[name]
		row := decisionRow(name, state)
		switch {
		case !states[name].Alive:
			row.Reason = compactClosed
		case states[name].Busy:
			row.Reason = compactBusy
		case commands[name] != "claude":
			command := commands[name]
			if command == "" {
				command = "?"
			}
			row.Reason = fmt.Sprintf("not Claude (%s)", command)
		case !state.Known:
			row.Reason = compactNoCache
		case state.LastHumanAge <= opts.idle:
			row.Reason = fmt.Sprintf("recent conversation (<%dh)", int(opts.idle.Hours()))
		case state.CtxTokens <= opts.minCtx:
			row.Reason = compactSmallCtx
		default:
			if last, ok := lastCompact[name]; ok && now.Sub(last) < opts.minAge {
				row.Reason = fmt.Sprintf("recently compacted (%s ago)", formatAge(now.Sub(last)))
				break
			}
			row.Send = true
			row.Reason = compactPending
		}
		rows = append(rows, row)
	}
	return rows
}

// allDecisions renders the --all sweep (every descendant of the sender) as the
// same table. The selection itself stays in selectCompactTargets so --all keeps
// behaving exactly as it did before listing became the default.
func allDecisions(fleet book.Fleet, states map[string]book.State, cacheStates map[string]bpcache.State, plan compactPlan, sender string) []compactDecision {
	send := map[string]bool{}
	for _, name := range plan.Send {
		send[name] = true
	}
	recent := map[string]time.Duration{}
	for _, skip := range plan.SkippedRecent {
		recent[skip.Name] = skip.Age
	}
	excluded := map[string]bool{}
	for _, name := range plan.Excluded {
		excluded[name] = true
	}
	candidates := announcementCandidates(fleet, sender)
	rows := make([]compactDecision, 0, len(candidates))
	for _, name := range candidates {
		if name == "server-main" {
			continue // hard safety exclusion, always applied
		}
		row := decisionRow(name, cacheStates[name])
		switch {
		case send[name]:
			row.Send, row.Reason = true, compactPending
		case excluded[name]:
			row.Reason = compactExcluded
		default:
			if age, ok := recent[name]; ok {
				row.Reason = fmt.Sprintf("recently compacted (%s ago)", formatAge(age))
				break
			}
			if !states[name].Alive {
				row.Reason = compactClosed
				break
			}
			row.Reason = "skipped"
		}
		rows = append(rows, row)
	}
	return rows
}

func formatAge(d time.Duration) string {
	minutes := int(d.Minutes())
	if minutes < 0 {
		minutes = 0
	}
	return fmt.Sprintf("%dm", minutes)
}

func loadCompactState(path string) map[string]time.Time {
	result := map[string]time.Time{}
	data, err := os.ReadFile(path)
	if err != nil {
		return result
	}
	raw := map[string]string{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return map[string]time.Time{}
	}
	for name, value := range raw {
		if parsed, err := time.Parse(time.RFC3339, value); err == nil {
			result[name] = parsed.UTC()
		}
	}
	return result
}

func saveCompactState(path string, state map[string]time.Time) error {
	raw := make(map[string]string, len(state))
	for name, when := range state {
		raw[name] = when.UTC().Format(time.RFC3339)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".compact-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	encoder := json.NewEncoder(tmp)
	encoder.SetIndent("", "  ")
	err = encoder.Encode(raw)
	if syncErr := tmp.Sync(); err == nil {
		err = syncErr
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(name, path)
}

// paneBusy reports whether an agent is mid-turn or has someone typing into its
// composer. A capture failure counts as busy: a pane bp cannot see is never
// interrupted.
//
// The transcript gate is part of the answer because the frame alone misses a
// streaming turn entirely, and this predicate guards /compact — a slash command
// typed into a pane that is mid-answer, which is the worst interruption bp can
// deliver.
func (a *app) paneBusy(name string) bool {
	pane, err := a.capture(name)
	if err != nil {
		return true
	}
	return bptmux.Typing(pane) || bptmux.Busy(pane) || a.turnOpen(name)
}

// turnOpen asks the target's own transcript whether a turn is running. The probe
// is built on first use rather than in main, so the commands that never ask
// never load an agentbook, and so a test can stub it. A missing probe (nothing
// resolvable, an app assembled without config) answers false and leaves the
// screen's verdict standing.
func (a *app) deliveryRuntimeReason(name string) string {
	if a.turnOpenProbe != nil || len(a.config.Agentbooks) == 0 {
		if a.turnOpen(name) {
			return "runtime blocked"
		}
		return ""
	}
	return book.RuntimeBlockProbe(a.config.Agentbooks)(name, false)
}

func (a *app) turnOpen(name string) bool {
	if a.turnOpenProbe == nil {
		if len(a.config.Agentbooks) == 0 {
			return false
		}
		a.turnOpenProbe = book.TurnOpenProbe(a.config.Agentbooks, bptmux.ClaudeProjectsRoot())
	}
	return a.turnOpenProbe(name)
}

func (a *app) capture(name string) (string, error) {
	if a.capturePane != nil {
		return a.capturePane(name)
	}
	return a.tmux.CaptureAnsi(a.ctx, name)
}

// clearComposer settles a pane's composer before bp types a SLASH COMMAND into
// it. It is deliberately not part of deliver/Send, which also carry ordinary
// messages: clearing there would eventually wipe a half-typed line out of
// someone's composer. Only the two commands bp types itself (/rename, /compact)
// go through it, and for both the alternative is worse than a lost keystroke —
// a /compact that never lands leaves the fleet's biggest transcript unpruned.
func (a *app) clearComposer(name string) error {
	if a.clearPane != nil {
		return a.clearPane(name)
	}
	return a.tmux.ClearComposer(a.ctx, name)
}

func (a *app) paneCommands() (map[string]string, error) {
	if a.loadCommands != nil {
		return a.loadCommands()
	}
	return a.tmux.Commands(a.ctx)
}

func (a *app) printCompactTable(rows []compactDecision) {
	fmt.Fprintf(a.out, "%-24s %-10s %-10s %s\n", "AGENT", "CONVERSATION", "CONTEXT", "DECISION")
	for _, row := range rows {
		age, tokens := "-", "-"
		if row.Age >= 0 {
			age = shortAge(row.Age)
		}
		if row.Tokens >= 0 {
			tokens = humanTokens(row.Tokens)
		}
		fmt.Fprintf(a.out, "%-24s %-10s %-10s %s\n", row.Name, age, tokens, row.Reason)
	}
}

func (a *app) compactDeliver(target, sender string) (bool, string, error) {
	if a.paneBusy(target) {
		return false, "", bptmux.ErrBusy
	}
	release, err := a.lockPane(target)
	if err != nil {
		return false, "", err
	}
	defer release()
	if a.paneBusy(target) {
		return false, "", bptmux.ErrBusy
	}
	if err := a.clearComposer(target); err != nil {
		return false, "", err
	}
	return a.deliver(target, sender, "/compact")
}

func (a *app) compact(args []string) error {
	opts, err := parseCompactArgs(args)
	if err != nil {
		return err
	}
	who := a.senderIdentity()
	if !who.Authoritative() {
		return fmt.Errorf("sender identity is not verified (%s)", who.Source)
	}
	sender := who.Label
	if err := messagetext.Label(sender); err != nil {
		return err
	}
	fleet, states, err := a.fleet()
	if err != nil {
		return err
	}
	if _, ok := fleet.Agents[sender]; !ok && sender != "server-main" {
		return fmt.Errorf("sender %s is not in the agentbook hierarchy", sender)
	}
	compactStatePath := filepath.Join(a.config.StateDir, "compact.json")
	lastCompact := loadCompactState(compactStatePath)
	folders := make(map[string]string, len(fleet.Agents))
	for name, agent := range fleet.Agents {
		folders[name] = agent.Folder
	}
	cacheStates := a.readCache(folders)

	var rows []compactDecision
	var unknownExcludes []string
	if opts.all {
		plan := selectCompactTargets(fleet, states, sender, opts.exclude, lastCompact, opts.minAge, time.Now())
		rows = allDecisions(fleet, states, cacheStates, plan, sender)
		unknownExcludes = plan.UnknownExcludes
	} else {
		commands, err := a.paneCommands()
		if err != nil {
			return err
		}
		rows = policyDecisions(fleet, states, cacheStates, commands, lastCompact, opts, time.Now())
		for index := range rows {
			if sender != fleet.Root && !fleet.IsDescendant(rows[index].Name, sender) {
				rows[index].Send, rows[index].Reason = false, "outside hierarchy"
			}
		}
	}
	// The pane is the last word on "is this agent working": book state is a
	// snapshot taken before the fleet was walked, and someone may be typing.
	for index := range rows {
		if rows[index].Send && a.paneBusy(rows[index].Name) {
			rows[index].Send, rows[index].Reason = false, compactBusy
		}
	}

	if !opts.apply {
		pending := 0
		for _, row := range rows {
			if row.Send {
				pending++
			}
		}
		a.printCompactTable(rows)
		if len(unknownExcludes) > 0 {
			fmt.Fprintf(a.out, "unknown exclusions: %s\n", strings.Join(unknownExcludes, ", "))
		}
		fmt.Fprintf(a.out, "will send: %d, skipped: %d (to send: bp compact --apply)\n", pending, len(rows)-pending)
		return nil
	}

	var tally deliveryTally
	now := time.Now().UTC()
	updated := false
	for index := range rows {
		if !rows[index].Send {
			continue
		}
		target := rows[index].Name
		// Re-checked immediately before the send, not only during selection:
		// an agent that started working in between must not be interrupted,
		// and a busy target is skipped rather than queued — a /compact that
		// lands after the next turn compacts the wrong conversation.
		if a.paneBusy(target) {
			rows[index].Send, rows[index].Reason = false, compactBusy
			continue
		}
		queued, channelID, deliveryErr := a.compactDeliver(target, sender)
		if errors.Is(deliveryErr, bptmux.ErrBusy) || errors.Is(deliveryErr, bptmux.ErrTyping) || errors.Is(deliveryErr, bptmux.ErrPaneLocked) {
			rows[index].Send = false
			rows[index].Reason = compactBusy
			continue
		}
		if deliveryErr != nil && !queued && errors.Is(deliveryErr, bptmux.ErrNotAgent) {
			rows[index].Send, rows[index].Reason = false, compactNotAgent
			continue
		}
		counted := tally.record(target, queued, channelID, deliveryErr)
		if errors.Is(deliveryErr, bptmux.ErrUnverified) {
			// The keystrokes went in unconfirmed. Re-sending could compact the
			// same conversation twice, so the attempt is recorded like a send —
			// but the row says plainly that nobody verified it.
			lastCompact[target] = now
			updated = true
			rows[index].Send = false
			rows[index].Reason = compactUnverified
			continue
		}
		if counted {
			lastCompact[target] = now
			updated = true
			rows[index].Reason = compactSent
			if queued {
				rows[index].Reason = fmt.Sprintf("%s (queue: %s)", compactSent, channelID)
			}
			if errors.Is(deliveryErr, bptmux.ErrNotReady) {
				// Queued because the pane provably could not take it.
				rows[index].Reason = fmt.Sprintf("NOT DELIVERED: %s, queued (%s)", deliveryReason(deliveryErr, bptmux.ErrNotReady), channelID)
			}
			continue
		}
		rows[index].Send = false
		if deliveryErr != nil && errors.Is(deliveryErr, bptmux.ErrNotAgent) {
			rows[index].Reason = compactNotAgent
			continue
		}
		rows[index].Reason = fmt.Sprintf("not delivered: %v", deliveryErr)
	}
	if updated {
		if err := saveCompactState(compactStatePath, lastCompact); err != nil {
			tally.errs = append(tally.errs, fmt.Errorf("save compact state: %w", err))
		}
	}

	sent := tally.sent + len(tally.channels)
	a.printCompactTable(rows)
	if len(unknownExcludes) > 0 {
		fmt.Fprintf(a.out, "unknown exclusions: %s\n", strings.Join(unknownExcludes, ", "))
	}
	fmt.Fprintf(a.out, "sent: %d, skipped: %d\n", sent, len(rows)-sent)
	tally.report(a.out)
	return errors.Join(tally.errs...)
}

func (a *app) queueList(args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("usage: bp q")
	}
	rows, err := a.queue.List()
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		fmt.Fprintln(a.out, "(message queue empty)")
	} else {
		now := time.Now()
		for _, row := range rows {
			text := []rune(row.Msg)
			if len(text) > 60 {
				text = text[:60]
			}
			fmt.Fprintf(a.out, "%s %s -> %s : %s\n", row.ID, row.From, row.To, string(text))
			// A held announcement waits for its slot, not for the pane; any
			// reason it carries is from a pass that released it earlier.
			if until, held := row.HeldUntil(now); held {
				fmt.Fprintf(a.out, "    ~ held until %s (spread announcement; a message to %s releases it earlier)\n", until.Local().Format("15:04:05"), row.To)
				continue
			}
			// A waiting message says why it waits. Without this line a target
			// blocked by an unreadable paste (or a fragment too short to identify)
			// looks exactly like an agent that is merely working.
			if row.Reason != "" {
				fmt.Fprintf(a.out, "    ! %s — inspect: bp peek %s\n", row.Reason, row.To)
			}
		}
	}
	summary, countErr := pending.Counts(a.config.StateDir)
	if summary.Agents > 0 || countErr != nil {
		fmt.Fprintf(a.out, "pending: %d agents, %d deliverable items, %d held, %d dropped\n", summary.Agents, summary.Items, summary.Held, summary.Dropped)
	}
	for _, spool := range summary.Spools {
		if spool.Err != nil {
			fmt.Fprintf(a.out, "pending %s: ERROR %s\n", spool.Agent, spool.Err)
			continue
		}
		if spool.Items == 0 && spool.Dropped == 0 && len(spool.Held) == 0 {
			continue
		}
		fmt.Fprintf(a.out, "pending %s: %d deliverable, %d held, %d dropped — %s\n", spool.Agent, spool.Items, len(spool.Held), spool.Dropped, spool.Path)
		for _, held := range spool.Held {
			fmt.Fprintf(a.out, "    line %d: %s\n", held.Line, held.Reason)
		}
	}
	return countErr
}

func (a *app) queueStatus(args []string) error {
	if len(args) > 0 && strings.HasPrefix(args[0], "p") {
		return a.p2pChannelStatus(args)
	}
	if len(args) > 0 && strings.HasPrefix(args[0], "ib") {
		// Inbox message ids (bp msg to an inbox agent, bp_send, the HTTP API).
		if len(args) == 2 && args[1] == "--json" {
			result, err := a.apiCore().Status(args[0])
			if err != nil {
				return err
			}
			return json.NewEncoder(a.out).Encode(result)
		}
		if len(args) != 1 {
			return fmt.Errorf("usage: bp qstat <channel-id> [--json]")
		}
		return a.inboxStatus(args[0])
	}
	if len(args) == 2 && args[1] == "--json" {
		m, err := a.queue.Record(args[0])
		if err != nil {
			return err
		}
		return json.NewEncoder(a.out).Encode(m)
	}
	if len(args) != 1 {
		return fmt.Errorf("usage: bp qstat <channel-id>")
	}
	message, recordErr := a.queue.Record(args[0])
	if recordErr == nil && message.Status == "" {
		records, err := book.Records(a.config.Agentbooks)
		if err != nil {
			return err
		}
		active, archived := false, false
		for _, record := range records {
			if record.Agent.Name != message.To {
				continue
			}
			if record.Agent.ArchivedAt != "" {
				archived = true
			} else {
				active = true
			}
		}
		if !active {
			if archived {
				fmt.Fprintf(a.out, "PENDING: target %s is archived in the agentbook; it cannot reopen until restored\n", message.To)
			} else {
				fmt.Fprintf(a.out, "PENDING: target %s has no agentbook registration; it cannot reopen under this name\n", message.To)
			}
		}
	}
	status, err := a.queue.Status(args[0])
	if err == nil {
		fmt.Fprintln(a.out, status)
	}
	return err
}

func (a *app) peek(args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return fmt.Errorf("usage: bp peek <name> [n]")
	}
	if err := rejectFlag("peek", args[0]); err != nil {
		return err
	}
	count := 8
	var err error
	if len(args) == 2 {
		count, err = strconv.Atoi(args[1])
		if err != nil || count < 1 {
			return fmt.Errorf("invalid line count: %s", args[1])
		}
	}
	name, err := a.resolveNativeTarget(args[0])
	if err != nil {
		return err
	}
	pane, err := a.tmux.Capture(a.ctx, name)
	if err != nil {
		return err
	}
	var lines []string
	for _, line := range strings.Split(pane, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	if count < len(lines) {
		lines = lines[len(lines)-count:]
	}
	for _, line := range lines {
		fmt.Fprintln(a.out, line)
	}
	return nil
}

// whatsappEdit queues an edit of a message the bridge sent earlier. The
// sender is resolved exactly as for wa send, and the bridge only edits a
// message that sender sent, so the label is the authority here too.
func (a *app) whatsappEdit(args []string) error {
	const editUsage = "usage: bp wa edit [--from <label>] <msgId> <new text...>"
	from, index := "", 0
	for index < len(args) {
		switch args[index] {
		case "-h", "--help":
			fmt.Fprintln(a.out, usage)
			return nil
		case "--":
			index++
			goto message
		case "--from":
			if index+1 >= len(args) {
				return fmt.Errorf("--from requires a label")
			}
			from = args[index+1]
			index += 2
		default:
			if looksLikeOption(args[index]) {
				return fmt.Errorf("unknown wa edit option: %s (put -- before a message id or text that starts with -)", args[index])
			}
			goto message
		}
	}
message:
	if len(args)-index < 2 {
		return fmt.Errorf(editUsage)
	}
	id, text := args[index], strings.Join(args[index+1:], " ")
	if strings.TrimSpace(id) == "" || strings.TrimSpace(text) == "" {
		return fmt.Errorf(editUsage)
	}
	if from != "" {
		if os.Getenv("TMUX") != "" {
			return fmt.Errorf("--from is not accepted inside tmux: the pane's own session is the sender")
		}
		if err := identity.ValidFrom(from); err != nil {
			return err
		}
	}
	identityOpts := a.identityOptions()
	identityOpts.From = from
	who := wa.Agent(a.ctx, a.session(), identityOpts)
	if !who.Certain {
		fmt.Fprintf(a.err, "WARNING: sender not established (%s); editing as [%s]. Use --from <label> to state who is editing.\n", who.Source, who.Label)
	}
	if err := wa.Edit(a.config.WAOutbox, who.Label, id, text); err != nil {
		return err
	}
	// The bridge refuses an edit of another sender's message and WhatsApp may
	// ignore one older than about 15 minutes; neither is known here.
	fmt.Fprintf(a.out, "queued edit of %s as [%s]\n", id, who.Label)
	return nil
}

func (a *app) whatsapp(args []string) error {
	if !a.moduleEnabled(modules.WA) {
		return fmt.Errorf("WhatsApp is the wa module: run bp enable wa first")
	}
	if a.config.WAOutbox == "" {
		return fmt.Errorf("wa is not configured on this machine")
	}
	if len(args) == 0 {
		return fmt.Errorf("usage: bp wa send|edit|read|chats ...")
	}
	switch args[0] {
	case "send":
		to, reply, from, index := "", "", "", 1
		var rawMentions []string
		mentionAll, literal := false, false
		for index < len(args) {
			switch args[index] {
			case "-h", "--help":
				fmt.Fprintln(a.out, usage)
				return nil
			case "--":
				index++
				literal = true
				goto message
			case "--to":
				if index+1 >= len(args) {
					return fmt.Errorf("--to requires a target")
				}
				to = args[index+1]
				index += 2
			case "--reply":
				if index+1 >= len(args) {
					return fmt.Errorf("--reply requires a msgId")
				}
				reply = args[index+1]
				index += 2
			case "--from":
				if index+1 >= len(args) {
					return fmt.Errorf("--from requires a label")
				}
				from = args[index+1]
				index += 2
			case "--mention":
				if index+1 >= len(args) || args[index+1] == "" || strings.HasPrefix(args[index+1], "--") {
					return fmt.Errorf("--mention requires a JID or number")
				}
				rawMentions = append(rawMentions, args[index+1])
				index += 2
			case "--mention-all":
				mentionAll = true
				index++
			default:
				if looksLikeOption(args[index]) {
					return fmt.Errorf("unknown wa send option: %s (put -- before a message that starts with -)", args[index])
				}
				goto message
			}
		}
	message:
		text := strings.Join(args[index:], " ")
		if text == "" {
			return fmt.Errorf("usage: bp wa send [--to <target>] [--reply <msgId>] [--from <label>] [--mention <jid|number>]... [--mention-all] <message...>")
		}
		mentions := make([]string, 0, len(rawMentions))
		seenMentions := make(map[string]struct{}, len(rawMentions))
		for _, raw := range rawMentions {
			mention, err := wa.NormalizeMention(raw)
			if err != nil {
				return err
			}
			if _, seen := seenMentions[mention]; seen {
				continue
			}
			seenMentions[mention] = struct{}{}
			mentions = append(mentions, mention)
		}
		if from != "" {
			// Inside a pane the tmux session is the sender and it wins, so a
			// --from here could only be an attempt to sign as somebody else —
			// refuse it out loud instead of silently ignoring it.
			if os.Getenv("TMUX") != "" {
				return fmt.Errorf("--from is not accepted inside tmux: the pane's own session is the sender")
			}
			if err := identity.ValidFrom(from); err != nil {
				return err
			}
		}
		var who identity.Identity
		if a.resolveSender != nil {
			// A sender fixed by the caller of this code (the agent socket names
			// it from peer credentials) is the sender; nothing is resolved.
			who = a.resolveSender()
		} else {
			identityOpts := a.identityOptions()
			identityOpts.From = from
			who = wa.Agent(a.ctx, a.session(), identityOpts)
		}
		agent := who.Label
		// "wa send probot-main <text>" reads the name as the first word of the
		// message, and the phone gets "[probot-main] probot-main ...". A
		// declared or guessed label carries a marker around the name.
		name := strings.TrimSuffix(agent[strings.LastIndex(agent, ":")+1:], identity.InferMark)
		if !literal && index+1 < len(args) && args[index] == name {
			return fmt.Errorf("the message starts with your own name %q as a separate word; to choose the chat use --to %s, to send it as text put -- before it", name, name)
		}
		if !who.Certain {
			// The label is all the attribution a phone gets. Say so on stderr
			// rather than let a guess pass for a signature.
			fmt.Fprintf(a.err, "WARNING: sender not established (%s); sending as [%s]. Use --from <label> to state who is sending.\n", who.Source, agent)
		}
		for _, mention := range mentions {
			user, _, _ := strings.Cut(mention, "@")
			token := "@" + user
			if !strings.Contains(text, token) {
				fmt.Fprintf(a.err, "note: text has no %s token; the mention may not be highlighted\n", token)
			}
		}
		waErr := wa.Send(a.config.WAOutbox, agent, text, wa.SendOptions{
			To: to, Reply: reply, Mentions: mentions, MentionAll: mentionAll,
		})
		if err := ntfy.Send(a.ctx, a.config.Ntfy, wa.Format(agent, text)); err != nil {
			fmt.Fprintf(a.err, "WARNING: ntfy notification failed: %v\n", err)
		}
		if waErr != nil {
			return waErr
		}
		destination := to
		if destination == "" {
			destination = "<default channel>"
		}
		suffix := ""
		if reply != "" {
			suffix = " (reply: " + reply + ")"
		}
		if len(mentions) > 0 {
			suffix += fmt.Sprintf(" (mentions: %d)", len(mentions))
		}
		if mentionAll {
			suffix += " (mention all)"
		}
		// The label is echoed because it is what the recipient will read.
		fmt.Fprintf(a.out, "queued -> %s as [%s]%s\n", destination, agent, suffix)
		return nil
	case "edit":
		return a.whatsappEdit(args[1:])
	case "read":
		if len(args) > 1 && (args[1] == "-h" || args[1] == "--help") {
			fmt.Fprintln(a.out, usage)
			return nil
		}
		if len(args) < 2 || len(args) > 3 {
			return fmt.Errorf("usage: bp wa read <group/person/chat JID> [n]")
		}
		count := 15
		var err error
		if len(args) == 3 {
			count, err = strconv.Atoi(args[2])
			if err != nil || count < 1 {
				return fmt.Errorf("invalid message count: %s", args[2])
			}
		}
		lines, err := wa.Read(a.config.WAStore, args[1], count)
		if err != nil {
			return err
		}
		if len(lines) == 0 {
			fmt.Fprintln(a.out, "(no records)")
		} else {
			for _, line := range lines {
				fmt.Fprintln(a.out, line)
			}
		}
		return nil
	case "chats":
		if len(args) > 1 && (args[1] == "-h" || args[1] == "--help") {
			fmt.Fprintln(a.out, usage)
			return nil
		}
		if len(args) != 1 {
			return fmt.Errorf("usage: bp wa chats")
		}
		lines, err := wa.Chats(a.config.WAStore)
		if err != nil {
			return err
		}
		if len(lines) == 0 {
			fmt.Fprintln(a.out, "(no records)")
		} else {
			for _, line := range lines {
				fmt.Fprintln(a.out, line)
			}
		}
		return nil
	default:
		return fmt.Errorf("usage: bp wa send|edit|read|chats ...")
	}
}

func looksLikeOption(arg string) bool {
	if !strings.HasPrefix(arg, "-") {
		return false
	}
	name := strings.TrimLeft(arg, "-")
	if name == "" {
		return false
	}
	first, _ := utf8.DecodeRuneInString(name)
	return unicode.IsLetter(first)
}

func (a *app) usage() error {
	if a.config.UsageHistory == "" {
		return fmt.Errorf("usage is not configured on this machine")
	}
	sample, err := usagecli.Latest(a.config.UsageHistory)
	if err != nil {
		return err
	}
	// The collector writes a null both when codex was idle and when its OAuth
	// session is dead, so the local session file is what lets the renderer name
	// which one happened. Reading it is offline and cheap.
	opts := usagecli.Options{Now: time.Now(), Auth: codexauth.Check()}
	for _, line := range usagecli.Lines(sample, opts) {
		fmt.Fprintln(a.out, line)
	}
	return nil
}

func (a *app) monitor(args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("usage: bp monitor [usage|cost|agents|projects|services|radar]")
	}
	view := "overview"
	if len(args) == 1 {
		view = args[0]
	}
	valid := map[string]bool{"overview": true, "usage": true, "cost": true, "agents": true, "projects": true, "services": true, "radar": true}
	if !valid[view] {
		return fmt.Errorf("usage: bp monitor [usage|cost|agents|projects|services|radar]")
	}
	configPath, err := connectConfigPath()
	if err != nil {
		return err
	}
	dashboardURL, err := loadDashboardURL(configPath)
	if err != nil {
		return err
	}
	options := monitorcli.SourceOptions{BaseURL: dashboardURL}
	doc, source, err := monitorcli.Load(a.ctx, options)
	if err != nil {
		return err
	}
	renderOptions := monitorcli.RenderOptions{Now: time.Now(), CodexAuth: codexauth.Check()}
	var trailingNote string
	if view == "services" {
		jobs, jobsErr := monitorcli.LoadJobs(filepath.Join(a.config.StateDir, "jobs.json"))
		if jobsErr == nil {
			renderOptions.Jobs = jobs
		} else if !os.IsNotExist(jobsErr) {
			renderOptions.JobsNote = "daemon jobs state unavailable: " + jobsErr.Error()
		} else {
			renderOptions.JobsNote = "daemon jobs state not present"
		}
	}
	if view == "radar" {
		radar, radarSource, radarErr := monitorcli.LoadRadar(a.ctx, doc, options)
		if radarErr == nil {
			renderOptions.Radar = radar
			source = radarSource
		} else {
			trailingNote = "radar feed unavailable: " + radarErr.Error()
		}
	}
	if err := monitorcli.Render(a.out, doc, view, renderOptions); err != nil {
		return err
	}
	if trailingNote != "" {
		fmt.Fprintln(a.out, "Note:", trailingNote)
	}
	fmt.Fprintln(a.out, "Source:", source)
	return nil
}

func (a *app) policy(args []string) error {
	if !(len(args) == 1 && args[0] == "status") && !(len(args) == 2 && args[0] == "override") {
		return fmt.Errorf("usage: bp policy status|override <hours>")
	}
	if a.config.UsageBin == "" {
		return fmt.Errorf("usage policy is not configured on this machine")
	}
	cmd := exec.CommandContext(a.ctx, filepath.Join(a.config.UsageBin, "usage-policy"), args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr, cmd.Stdin = &stdout, &stderr, os.Stdin
	err := cmd.Run()
	fmt.Fprint(a.out, translatePolicyOutput(stdout.String()))
	fmt.Fprint(a.err, translatePolicyOutput(stderr.String()))
	return err
}

var policyResetHours = regexp.MustCompile(`reset ([^,]+)s,`)

func translatePolicyOutput(output string) string {
	// Older usage-policy helpers may still emit Turkish usage lines; translate
	// those exact legacy forms while current helpers already emit English.
	output = strings.ReplaceAll(output, "kullanim: usage-policy override <saat>  (0 = kaldir)", "usage: bp policy override <hours> (0 = clear)")
	output = strings.ReplaceAll(output, "kullanim: usage-policy [status | override <saat>]", "usage: bp policy status | override <hours>")
	output = strings.ReplaceAll(output, "override kaldirildi", "override cleared")
	output = strings.ReplaceAll(output, "usage: 7g %", "usage: 7d %")
	output = strings.ReplaceAll(output, ", 5s %", ", 5h %")
	return policyResetHours.ReplaceAllString(output, "reset ${1}h,")
}

func (a *app) service() error {
	jobs, err := daemon.LoadState(filepath.Join(a.config.StateDir, "jobs.json"))
	if os.IsNotExist(err) {
		fmt.Fprintln(a.out, "(no daemon state)")
		return nil
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "%-18s %-9s %-25s %-25s %s\n", "JOB", "STATUS", "LAST", "NEXT", "ERROR")
	for _, name := range daemon.StateNames(jobs) {
		job := jobs[name]
		fmt.Fprintf(a.out, "%-18s %-9s %-25s %-25s %s\n", name, job.Status, job.LastRun, job.NextRun, job.Error)
	}
	return nil
}

func (a *app) federation(args []string) error {
	if len(args) == 0 || len(args) > 2 || (len(args) == 2 && args[0] != "log") {
		return fmt.Errorf("usage: bp fed status|ping|token|log [n]")
	}
	switch args[0] {
	case "status":
		return a.federationStatus()
	case "ping":
		return a.federationPing()
	case "log":
		return a.federationLog(args[1:])
	case "token":
		if a.config.Fed == nil || a.config.Fed.Mode != "hub" {
			return fmt.Errorf("bp fed token is only available in hub mode")
		}
		token, err := fed.GenerateToken()
		if err != nil {
			return err
		}
		fmt.Fprintln(a.out, token)
		return nil
	default:
		return fmt.Errorf("usage: bp fed status|ping|token|log [n]")
	}
}

// federationLog prints the message journal: every federation message that
// crossed this machine, content included, for after-the-fact inspection.
// Both fleets run bp, so each side can read its own traffic the same way.
func (a *app) federationLog(args []string) error {
	limit := 20
	if len(args) == 1 {
		parsed, err := strconv.Atoi(args[0])
		if err != nil || parsed < 1 {
			return fmt.Errorf("usage: bp fed log [n]")
		}
		limit = parsed
	}
	entries, err := fed.ReadJournal(a.config.StateDir, limit)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		fmt.Fprintln(a.out, "no federation messages recorded")
		return nil
	}
	for _, entry := range entries {
		arrow := "->"
		if entry.Dir == "in" {
			arrow = "<-"
		}
		ts := entry.TS
		if parsed, err := time.Parse(time.RFC3339Nano, entry.TS); err == nil {
			ts = parsed.In(istanbul).Format("02 Jan 15:04")
		}
		fmt.Fprintf(a.out, "%s %s %s %s %s: %s\n", ts, entry.Dir, entry.From, arrow, entry.To, entry.Msg)
	}
	fmt.Fprintf(a.out, "\nfull journal: %s\n", fed.JournalPath(a.config.StateDir))
	return nil
}

func (a *app) federationStatus() error {
	if a.config.Fed == nil {
		fmt.Fprintln(a.out, "mode: disabled")
		return nil
	}
	fmt.Fprintf(a.out, "mode: %s\n", a.config.Fed.Mode)
	fmt.Fprintf(a.out, "peer name: %s\n", a.config.Fed.PeerName)
	switch a.config.Fed.Mode {
	case "hub":
		fmt.Fprintf(a.out, "listen: %s\n", a.config.Fed.Listen)
		peers, err := fed.LoadPeers(a.config.StateDir)
		if err != nil {
			return err
		}
		rates, err := fed.RecentRateCounts(a.config.StateDir, time.Now())
		if err != nil {
			return err
		}
		outbox := fed.NewOutbox(a.config.StateDir)
		names := fed.PeerNames(peers)
		if len(names) == 0 {
			fmt.Fprintln(a.out, "peers: (none)")
			return nil
		}
		fmt.Fprintln(a.out, "peers:")
		for _, name := range names {
			depth, err := outbox.Depth(name)
			if err != nil {
				return err
			}
			fmt.Fprintf(a.out, "  %s: outbox=%d rate=%d/%d (last hour)\n", name, depth, rates[name], fed.DefaultRate)
		}
	case "client":
		fmt.Fprintf(a.out, "hub: %s\n", a.config.Fed.Hub)
		data, err := os.ReadFile(fed.LastPollPath(a.config.StateDir))
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(a.out, "last poll: never")
			return nil
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(a.out, "last poll: %s\n", strings.TrimSpace(string(data)))
	}
	return nil
}

func (a *app) federationPing() error {
	if a.config.Fed == nil {
		return fmt.Errorf("federation is not configured on this machine")
	}
	started := time.Now()
	if a.config.Fed.Mode == "hub" {
		connection, err := net.DialTimeout("tcp", a.config.Fed.Listen, 3*time.Second)
		if err != nil {
			return fmt.Errorf("hub listener is down: %w", err)
		}
		_ = connection.Close()
		fmt.Fprintf(a.out, "hub listener is up (%s)\n", time.Since(started).Round(time.Millisecond))
		return nil
	}
	client := fed.NewClient(a.config.Fed.Hub, a.config.Fed.Token)
	peer, latency, err := client.Ping(a.ctx)
	if err != nil {
		return fmt.Errorf("hub ping failed: %w", err)
	}
	fmt.Fprintf(a.out, "hub %s is reachable (%s)\n", peer, latency.Round(time.Millisecond))
	return nil
}

func (a *app) daemon(args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("usage: bp daemon")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := log.New(a.err, "blueprint: ", log.LstdFlags)
	service := daemon.New(logger, a.config)
	a.startDaemonAPI(ctx, logger)
	a.startAgentSocket(ctx, logger)
	rendererDone := make(chan struct{})
	if a.moduleEnabled(modules.Bar) {
		renderer := newBarRenderer(a, logger)
		go func() {
			defer close(rendererDone)
			renderer.run(ctx)
		}()
	} else {
		close(rendererDone)
	}
	service.Run(ctx)
	<-rendererDone
	return nil
}

// remote sends /remote-control to Claude sessions so each one gets (or re-prints)
// its claude.ai/code URL. Idempotent: an already-connected session just reports
// "is active" with the same URL. Codex sessions are skipped (no such command).
func (a *app) remote(args []string) error {
	for i, arg := range args {
		if arg == "--off" {
			return a.remoteOff(append(append([]string(nil), args[:i]...), args[i+1:]...))
		}
	}
	if handled, err := a.remoteRegistry(args); handled {
		return err
	}
	sender := a.sender()
	var targets []string
	if len(args) > 0 {
		targets = args
	} else {
		fleet, states, err := a.fleet()
		if err != nil {
			return err
		}
		for name := range fleet.Agents {
			if state, ok := states[name]; ok && state.Alive {
				targets = append(targets, name)
			}
		}
		sort.Strings(targets)
	}
	commands, err := a.tmux.Commands(a.ctx)
	if err != nil {
		return err
	}
	type pending struct {
		name       string
		unverified bool
	}
	// watch holds sent and unverified targets alike: an unverified send may
	// still have landed, and in a session where remote control was already
	// active it opens the Continue menu, which blocks the composer until it is
	// dismissed.
	var watch []pending
	queuedCount, skipped := 0, 0
	for _, name := range targets {
		if !a.tmux.HasSession(a.ctx, name) {
			fmt.Fprintf(a.out, "  skip   %-28s no session\n", name)
			skipped++
			continue
		}
		// Send only to Claude panes: Codex does not know this command, and typing it
		// into a shell (zsh/bash) would put text at a root prompt.
		if cmd := commands[name]; cmd != "claude" {
			fmt.Fprintf(a.out, "  skip   %-28s not a Claude session (%s)\n", name, cmd)
			skipped++
			continue
		}
		// A remote-control menu left over from the previous turn makes the pane look
		// busy and queues delivery, so close it first.
		if pane, err := a.tmux.Capture(a.ctx, name); err == nil && bptmux.RemoteControlMenu(pane) {
			_ = a.tmux.PressEnter(a.ctx, name)
			time.Sleep(time.Second)
		}
		queued, channelID, err := a.deliver(name, sender, "/remote-control")
		if errors.Is(err, bptmux.ErrUnverified) {
			// Keystrokes went in, nothing confirmed them: not a send, not a
			// failure. It is never counted as sent, but it is watched.
			watch = append(watch, pending{name: name, unverified: true})
			continue
		}
		if errors.Is(err, bptmux.ErrNotReady) && queued {
			fmt.Fprintf(a.out, "  queue  %-28s NOT DELIVERED: %s (%s)\n", name, deliveryReason(err, bptmux.ErrNotReady), channelID)
			queuedCount++
			continue
		}
		if err != nil {
			fmt.Fprintf(a.out, "  error  %-28s %v\n", name, err)
			skipped++
			continue
		}
		if queued {
			fmt.Fprintf(a.out, "  queue  %-28s busy; will send when available (%s)\n", name, channelID)
			queuedCount++
			continue
		}
		watch = append(watch, pending{name: name})
	}
	sentCount, active, unverified := 0, 0, 0
	if len(watch) > 0 {
		urls := map[string]string{}
		deadline := time.Now().Add(25 * time.Second) // establishing the connection can be slow
		for time.Now().Before(deadline) && len(urls) < len(watch) {
			time.Sleep(4 * time.Second)
			for _, p := range watch {
				if urls[p.name] != "" {
					continue
				}
				pane, err := a.tmux.Capture(a.ctx, p.name)
				if err != nil {
					continue
				}
				if _, url, _ := bptmux.RemoteControlStatus(pane); url != "" {
					urls[p.name] = url
				}
			}
		}
		// In sessions where remote control is already active, the command opens a
		// menu (Disconnect/QR/Continue, cursor on Continue) and waits for Enter.
		// The menu can render later than the URL, so dismissal is a separate sweep:
		// press Enter for every visible menu, then check again. A second consecutive
		// submit can also open the menu late, so sweep until two clean passes (at
		// most about 24 seconds). Enter is pressed only while the menu is on
		// screen, so an unverified target whose command never landed is left alone.
		clean := 0
		for tries := 0; tries < 12 && clean < 2; tries++ {
			dismissed := false
			for _, p := range watch {
				pane, err := a.tmux.Capture(a.ctx, p.name)
				if err != nil {
					continue
				}
				if bptmux.RemoteControlMenu(pane) {
					_ = a.tmux.PressEnter(a.ctx, p.name)
					dismissed = true
				}
			}
			if dismissed {
				clean = 0
			} else {
				clean++
			}
			time.Sleep(2 * time.Second)
		}
		for _, p := range watch {
			url := urls[p.name]
			switch {
			case url != "":
				// A link printed after the last disconnect means the session is
				// reachable, whatever the delivery check said.
				fmt.Fprintf(a.out, "  active %-28s %s\n", p.name, url)
				active++
				if !p.unverified {
					sentCount++
				}
			case p.unverified:
				fmt.Fprintf(a.out, "  ??     %-28s sent but UNVERIFIED (bp peek %s)\n", p.name, p.name)
				unverified++
			default:
				fmt.Fprintf(a.out, "  send   %-28s URL not visible (inspect with bp peek %s)\n", p.name, p.name)
				sentCount++
			}
		}
	}
	fmt.Fprintf(a.out, "remote: %d active, %d sent, %d queued, %d skipped\n", active, sentCount, queuedCount, skipped)
	if unverified > 0 {
		fmt.Fprintf(a.out, "        %d unverified (inspect with bp peek)\n", unverified)
	}
	return nil
}

// sessionRootForUser and sessionOwner are seams for tests.
var (
	sessionRootForUser = bptmux.ClaudeProjectsRootForUser
	sessionOwner       = bptmux.LookupAgentUser
)

// ensureSessionForUser makes sure a resumed Claude agent finds its
// conversation under the user it is launched as. A change of user moves it
// (moveSessionForUser). Without a change, a conversation missing there is
// copied from bp's own user: the record may already name the new user while
// the copy never happened (an earlier attempt recorded the launch and then
// failed, or the agent was registered while running outside bp). Whether the
// folder exists does not matter, only the session file.
func ensureSessionForUser(dir, name, resumeID, from, to string, out io.Writer) error {
	if from != to {
		return moveSessionForUser(dir, name, resumeID, from, to, out)
	}
	if to == "" {
		return nil
	}
	if _, err := bptmux.ResolveSessionPath(sessionRootForUser(to), dir, name, resumeID); err == nil {
		return nil
	}
	if _, err := bptmux.ResolveSessionPath(sessionRootForUser(""), dir, name, resumeID); err != nil {
		// Found nowhere: the launch reports it as it always has.
		return nil
	}
	return moveSessionForUser(dir, name, resumeID, "", to, out)
}

// moveSessionForUser copies an agent's conversation into the Claude projects
// root of the user it is reopened as, so --resume finds it there. The
// original stays where it was; only this copy is written for another user.
// A conversation that is only under the new user already (an agent started
// as that user outside bp, so its launch was never recorded) needs no copy.
func moveSessionForUser(dir, name, resumeID, from, to string, out io.Writer) error {
	src, err := bptmux.ResolveSessionPath(sessionRootForUser(from), dir, name, resumeID)
	if err != nil {
		if have, haveErr := bptmux.ResolveSessionPath(sessionRootForUser(to), dir, name, resumeID); haveErr == nil {
			fmt.Fprintf(out, "%s: conversation already with %s: %s\n", name, userLabel(to), have)
			return nil
		}
		return fmt.Errorf("move %s to %s: find its conversation: %w", name, userLabel(to), err)
	}
	var owner *bptmux.AgentUser
	if to != "" {
		u, err := sessionOwner(to)
		if err != nil {
			return err
		}
		owner = &u
	}
	dst, err := bptmux.CopySessionForLaunch(src, sessionRootForUser(to), dir, owner)
	if err != nil {
		return fmt.Errorf("move %s to %s: copy its conversation: %w", name, userLabel(to), err)
	}
	fmt.Fprintf(out, "%s: conversation copied for %s: %s (the original stays at %s)\n", name, userLabel(to), dst, src)
	return nil
}

// checkRunningUser confirms that the process pid runs as user (bp's own
// user when user is empty).
func checkRunningUser(pid int, user string) error {
	uid, err := processUID(agentSocketProc, pid)
	if err != nil {
		return fmt.Errorf("cannot read the user of its process %d: %w", pid, err)
	}
	want := os.Getuid()
	if user != "" {
		u, err := bptmux.LookupAgentUser(user)
		if err != nil {
			return err
		}
		want = u.UID
	}
	if uid != want {
		return fmt.Errorf("its running process %d is uid %d, not %s; close it and open it with --user instead", pid, uid, userLabel(user))
	}
	return nil
}

// processUID reads the real uid of pid from procRoot.
func processUID(procRoot string, pid int) (int, error) {
	data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "status"))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "Uid:"); ok {
			if fields := strings.Fields(rest); len(fields) > 0 {
				return strconv.Atoi(fields[0])
			}
		}
	}
	return 0, fmt.Errorf("no Uid line")
}

// userLabel names a launch user for messages.
func userLabel(user string) string {
	if user == "" {
		return "bp's own user"
	}
	return "user " + user
}
