package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/user"
	"strconv"
	"strings"
	"syscall"

	"blueprint/internal/agentsock"
	"blueprint/internal/book"
	bpconfig "blueprint/internal/config"
	"blueprint/internal/identity"
	bptmux "blueprint/internal/tmux"
)

// agentSocketPath and agentSocketGroup are the configured socket and group,
// with their defaults.
func (a *app) agentSocketPath() string {
	if c := a.config.AgentSocket; c != nil && c.Path != "" {
		return c.Path
	}
	return agentsock.DefaultPath
}

func (a *app) agentSocketGroup() string {
	if c := a.config.AgentSocket; c != nil && c.Group != "" {
		return c.Group
	}
	return agentsock.DefaultGroup
}

// agentSocketGroupExists is a seam for tests.
var agentSocketGroupExists = func(name string) bool {
	_, err := user.LookupGroup(name)
	return err == nil
}

// agentSocketOn reports whether the daemon serves the agent socket: as the
// config says, else whenever the agent group exists, since the system side
// makes that group only for agents launched with --user.
func agentSocketOn(cfg bpconfig.Config) bool {
	group := agentsock.DefaultGroup
	if c := cfg.AgentSocket; c != nil {
		if c.Enabled != nil {
			return *c.Enabled
		}
		if c.Group != "" {
			group = c.Group
		}
	}
	return agentSocketGroupExists(group)
}

// startAgentSocket serves the socket agents launched with --user talk to
// (docs/non-root-agents.md), when enabled in the config.
func (a *app) startAgentSocket(ctx context.Context, logger *log.Logger) {
	if !agentSocketOn(a.config) {
		return
	}
	listener, err := agentsock.Listen(a.agentSocketPath(), a.agentSocketGroup())
	if err != nil {
		logger.Printf("agent socket: not started: %v", err)
		return
	}
	logger.Printf("agent socket: listening on %s (group %s)", a.agentSocketPath(), a.agentSocketGroup())
	go agentsock.Serve(ctx, listener, a.agentSocketHandle, logger.Printf)
}

// agentSocketHandle answers one request. The caller is named from its peer
// credentials only; a caller that is not an agent launched with --user is
// refused.
func (a *app) agentSocketHandle(ctx context.Context, peer agentsock.Peer, request agentsock.Request) agentsock.Response {
	name, err := a.agentSocketCaller(ctx, peer)
	if err != nil {
		return agentsock.Response{Error: err.Error()}
	}
	switch request.Op {
	case "whoami":
		who := agentSocketIdentity(name)
		data, _ := json.Marshal(struct {
			identity.Identity
			Authority bool `json:"authority"`
		}{who, who.Authoritative()})
		return agentsock.Response{Out: string(data) + "\n"}
	case "msg":
		return a.agentSocketMessage(ctx, name, request.Args)
	case "wa":
		return a.agentSocketWA(ctx, name, request.Args)
	case "qstat", "qcancel", "qclear":
		return a.agentSocketQueue(ctx, name, request.Op, request.Args)
	case "status", "tree":
		// The plain views only: names, states and parents. Their flags add
		// folders, transcripts or other agents' details.
		if len(request.Args) != 0 {
			return agentsock.Response{Error: "bp " + request.Op + " takes no options over the agent socket"}
		}
		if request.Op == "tree" {
			return a.runAs(ctx, agentSocketIdentity(name), func(sub *app) error { return sub.tree(nil) })
		}
		return a.runAs(ctx, agentSocketIdentity(name), func(sub *app) error { return sub.status(nil) })
	case "peek":
		return a.agentSocketPeek(ctx, name, request.Args)
	case "_hook":
		return a.agentSocketHook(ctx, name, request.Args, request.Input)
	default:
		return agentsock.Response{Error: fmt.Sprintf("%q is not available to agents launched with --user", request.Op)}
	}
}

// agentSocketPanes, agentSocketProc and agentSocketUser are seams for tests.
var (
	agentSocketBoxProfile = bptmux.BoxProfileUser
	agentSocketProc       = "/proc"
	agentSocketUser       = func(uid int) (string, error) {
		u, err := user.LookupId(strconv.Itoa(uid))
		if err != nil {
			return "", err
		}
		return u.Username, nil
	}
)

// agentSocketCaller names the agent behind peer: the pane its process runs
// in, whose agent must be recorded as launched with --user as exactly the
// peer's user. Root and bp's own user use the CLI directly.
func (a *app) agentSocketCaller(ctx context.Context, peer agentsock.Peer) (string, error) {
	if peer.UID == 0 || peer.UID == os.Getuid() {
		return "", fmt.Errorf("bp's own user uses the bp CLI directly, not the agent socket")
	}
	username, err := agentSocketUser(peer.UID)
	if err != nil {
		return "", fmt.Errorf("uid %d has no user name", peer.UID)
	}
	// A boxed agent runs in its own systemd unit, outside the pane's process
	// tree: the unit in its cgroup names it.
	if name, ok := agentsock.UnitAgentOf(agentSocketProc, peer.PID); ok {
		return a.agentSocketBoxedCaller(name, username)
	}
	var panes map[int]string
	if a.agentSocketPanes != nil {
		panes, err = a.agentSocketPanes(ctx)
	} else if a.tmux != nil {
		panes, err = a.tmux.PanePIDs(ctx)
	} else {
		err = fmt.Errorf("no tmux client")
	}
	if err != nil {
		return "", fmt.Errorf("cannot list panes: %v", err)
	}
	name, ok := agentsock.PaneOf(agentSocketProc, peer.PID, panes)
	if !ok {
		return "", fmt.Errorf("process %d is not running inside an agent's pane", peer.PID)
	}
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return "", fmt.Errorf("agentbook unreadable: %v", err)
	}
	agent, known := fleet.Agents[name]
	if !known || agent.Launch == nil || agent.Launch.User == "" {
		return "", fmt.Errorf("pane %s is not an agent launched with --user", name)
	}
	if agent.Launch.User != username {
		return "", fmt.Errorf("pane %s runs as user %s, but the caller is user %s", name, agent.Launch.User, username)
	}
	return name, nil
}

// agentSocketBoxedCaller accepts the agent of a box unit when the caller's
// user is the one it runs as: recorded in the agentbook (bp open --user), or
// named by the box profiles, which the system side owns.
func (a *app) agentSocketBoxedCaller(name, username string) (string, error) {
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return "", fmt.Errorf("agentbook unreadable: %v", err)
	}
	agent, known := fleet.Agents[name]
	if !known {
		return "", fmt.Errorf("box %s is not an agent in the agentbook", name)
	}
	recorded := ""
	if agent.Launch != nil {
		recorded = agent.Launch.User
	}
	profiled, _ := agentSocketBoxProfile(name)
	if recorded != username && profiled != username {
		return "", fmt.Errorf("box %s does not run as user %s", name, username)
	}
	return name, nil
}

// agentSocketMessage runs bp msg for agent name, with the sender fixed to
// name. A declared --from, --force-busy and slash commands are refused: the
// label is the daemon's to set, jumping a busy pane is reserved for
// infrastructure, and a command typed into another agent is more than a
// message.
func (a *app) agentSocketMessage(ctx context.Context, name string, args []string) agentsock.Response {
	rest, force, from, err := cutMsgOptions(args)
	switch {
	case err != nil:
		return agentsock.Response{Error: err.Error()}
	case from != "":
		return agentsock.Response{Error: "--from is not available over the agent socket: the sender is the calling agent"}
	case force:
		return agentsock.Response{Error: forceBusyFlag + " is not available over the agent socket"}
	case len(rest) >= 2 && strings.HasPrefix(strings.TrimSpace(strings.Join(rest[1:], " ")), "/"):
		// bp msg hands a leading slash to the target as a command (/compact,
		// /exit, /model ...); an agent of another user may only send text.
		return agentsock.Response{Error: "slash commands are not available over the agent socket; send text"}
	}
	who := agentSocketIdentity(name)
	return a.runAs(ctx, who, func(sub *app) error { return sub.message(rest) })
}

// runAs runs fn on a copy of the app whose sender is fixed to who, and
// returns what it printed and its error as the socket's answer.
func (a *app) runAs(ctx context.Context, who identity.Identity, fn func(*app) error) agentsock.Response {
	sub := *a
	sub.ctx = ctx
	sub.msgFrom = ""
	sub.ownChannels = nil
	sub.resolveSender = func() identity.Identity { return who }
	out, runErr := captureOutput(func(w *os.File) error {
		sub.out, sub.err = w, w
		return fn(&sub)
	})
	response := agentsock.Response{Out: out}
	if runErr != nil {
		response.Error = runErr.Error()
	}
	return response
}

// agentSocketWA runs bp wa send for agent name; reading chats is not
// offered, and --from is refused.
func (a *app) agentSocketWA(ctx context.Context, name string, args []string) agentsock.Response {
	if len(args) == 0 || args[0] != "send" {
		return agentsock.Response{Error: "only bp wa send is available to agents launched with --user"}
	}
	for _, arg := range args[1:] {
		if arg == "--" {
			break
		}
		if arg == "--from" || strings.HasPrefix(arg, "--from=") {
			return agentsock.Response{Error: "--from is not available over the agent socket: the sender is the calling agent"}
		}
	}
	return a.runAs(ctx, agentSocketIdentity(name), func(sub *app) error { return sub.whatsapp(args) })
}

// agentSocketQueue answers qstat, qcancel and qclear for agent name, on
// queue channels it sent (or, for qstat, received) only.
func (a *app) agentSocketQueue(ctx context.Context, name, op string, args []string) agentsock.Response {
	if a.queue == nil {
		return agentsock.Response{Error: "no local queue"}
	}
	var ids []string
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			ids = append(ids, arg)
		}
	}
	if len(ids) == 0 {
		return agentsock.Response{Error: "usage: bp " + op + " <channel-id>"}
	}
	for _, id := range ids {
		if !strings.HasPrefix(id, "q") {
			return agentsock.Response{Error: id + ": only queue channels (q...) are available over the agent socket"}
		}
		record, err := a.queue.Record(id)
		if err != nil {
			return agentsock.Response{Error: id + ": " + err.Error()}
		}
		if record.From != name && !(op == "qstat" && record.To == name) {
			return agentsock.Response{Error: id + " is not a message of " + name}
		}
	}
	who := agentSocketIdentity(name)
	switch op {
	case "qstat":
		return a.runAs(ctx, who, func(sub *app) error { return sub.queueStatus(args) })
	case "qclear":
		return a.runAs(ctx, who, func(sub *app) error { return sub.qclear(args) })
	default:
		return a.runAs(ctx, who, func(sub *app) error {
			canceled, err := sub.queue.Cancel(ids...)
			for _, id := range canceled {
				fmt.Fprintf(sub.out, "canceled: %s\n", id)
			}
			return err
		})
	}
}

// captureOutput runs fn with a pipe as its output and returns what it wrote.
func captureOutput(fn func(*os.File) error) (string, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	done := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(r)
		r.Close()
		done <- string(data)
	}()
	runErr := fn(w)
	w.Close()
	return strings.TrimRight(<-done, "\n") + "\n", runErr
}

// agentSocketIdentity is the sender identity of a caller the daemon named
// from its peer credentials: as certain as a pane found in the CLI's own
// ancestry, which is what it is.
func agentSocketIdentity(name string) identity.Identity {
	return identity.Identity{Label: name, Certain: true, Source: "tmux", Reason: "agent socket peer credentials"}
}

// agentSocketCommands are the commands a caller that cannot write bp's state
// sends to the agent socket instead.
var agentSocketCommands = map[string]bool{"msg": true, "whoami": true, "wa": true, "qstat": true, "qcancel": true, "qclear": true, "status": true, "tree": true, "peek": true}

// agentClientMode reports whether this bp runs as a user that cannot write
// the installation's state (an agent launched with --user) while the agent
// socket is there to ask. bp's own user never switches.
func (a *app) agentClientMode() bool {
	if os.Geteuid() == 0 || a.config.StateDir == "" {
		return false
	}
	if writable(a.config.StateDir) {
		return false
	}
	info, err := os.Stat(a.agentSocketPath())
	return err == nil && info.Mode()&os.ModeSocket != 0
}

// agentClient runs args through the agent socket when agentClientMode holds:
// msg and whoami are answered by the daemon, every other command says it
// needs bp's own user. handled is false when bp should run args itself.
func (a *app) agentClient(args []string) (handled bool, err error) {
	if len(args) == 0 || !a.agentClientMode() {
		return false, nil
	}
	if args[0] == "_hook" {
		a.agentClientHook(args[1:])
		return true, nil
	}
	if !agentSocketCommands[args[0]] {
		return true, fmt.Errorf("bp %s needs bp's own user; an agent launched with --user can use: bp msg, bp whoami, bp wa send, bp qstat, bp qcancel, bp qclear, bp status, bp tree, bp peek (own subtree)", args[0])
	}
	response, err := agentsock.Call(a.ctx, a.agentSocketPath(), agentsock.Request{Op: args[0], Args: args[1:]})
	if err != nil {
		return true, fmt.Errorf("agent socket %s: %w", a.agentSocketPath(), err)
	}
	if response.Out != "" {
		fmt.Fprint(a.out, response.Out)
	}
	if response.Error != "" {
		return true, errors.New(response.Error)
	}
	return true, nil
}

// agentClientHook forwards a Claude Code hook to the daemon and prints its
// answer. Like bp _hook itself it never fails the agent: a problem goes to
// stderr, which Claude Code shows without stopping.
func (a *app) agentClientHook(args []string) {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, agentHookInputLimit+1))
	if err != nil || len(data) > agentHookInputLimit {
		return
	}
	response, err := agentsock.Call(a.ctx, a.agentSocketPath(), agentsock.Request{Op: "_hook", Args: args, Input: string(data)})
	if err != nil {
		fmt.Fprintln(a.err, "bp hook: agent socket:", err)
		return
	}
	if response.Error != "" {
		fmt.Fprintln(a.err, "bp hook:", response.Error)
	}
	fmt.Fprint(a.out, response.Out)
}

// agentHookInputLimit keeps a forwarded hook payload well inside the socket's
// request limit. Claude Code's hook payloads are a few hundred bytes.
const agentHookInputLimit = 512 << 10

// writable reports whether this process may create files in dir, as the
// kernel decides it (access(2) with the real uid, which is the caller's).
func writable(dir string) bool {
	return syscall.Access(dir, 2 /* W_OK */) == nil
}

// agentSocketHook answers a Claude Code hook of agent name (bp _hook claude,
// docs/non-root-agents.md item 5): the messages queued for it at a turn
// boundary, and its identity after /compact. Only the answer goes back: the
// harness reads stdout as the hook's result, so errors stay in the daemon's
// log.
func (a *app) agentSocketHook(ctx context.Context, name string, args []string, input string) agentsock.Response {
	if len(args) != 1 || args[0] != "claude" {
		return agentsock.Response{Error: "only bp _hook claude is available to agents launched with --user"}
	}
	sub := *a
	sub.ctx = ctx
	sub.msgFrom = ""
	sub.ownChannels = nil
	sub.resolveSender = func() identity.Identity { return agentSocketIdentity(name) }
	var out string
	problems, _ := captureOutput(func(e *os.File) error {
		out, _ = captureOutput(func(w *os.File) error {
			sub.out, sub.err = w, e
			sub.runHook("claude", name, []byte(input))
			return nil
		})
		return nil
	})
	if strings.TrimSpace(out) == "" {
		out = ""
	}
	return agentsock.Response{Out: out, Error: strings.TrimSpace(problems)}
}

// agentSocketPeek shows a pane to agent name only when it is its own or a
// descendant's.
func (a *app) agentSocketPeek(ctx context.Context, name string, args []string) agentsock.Response {
	if len(args) < 1 || len(args) > 2 {
		return agentsock.Response{Error: "usage: bp peek <name> [n]"}
	}
	target, err := a.resolveNativeTarget(args[0])
	if err != nil {
		return agentsock.Response{Error: err.Error()}
	}
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return agentsock.Response{Error: "agentbook unreadable: " + err.Error()}
	}
	if target != name && !fleet.IsDescendant(target, name) {
		return agentsock.Response{Error: "bp peek over the agent socket shows " + name + " and the agents below it only"}
	}
	args = append([]string{target}, args[1:]...)
	return a.runAs(ctx, agentSocketIdentity(name), func(sub *app) error { return sub.peek(args) })
}
