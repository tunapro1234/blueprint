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
	"blueprint/internal/identity"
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

// startAgentSocket serves the socket agents launched with --user talk to
// (docs/non-root-agents.md), when enabled in the config.
func (a *app) startAgentSocket(ctx context.Context, logger *log.Logger) {
	if a.config.AgentSocket == nil || !a.config.AgentSocket.Enabled {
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
	default:
		return agentsock.Response{Error: fmt.Sprintf("%q is not available to agents launched with --user", request.Op)}
	}
}

// agentSocketPanes, agentSocketProc and agentSocketUser are seams for tests.
var (
	agentSocketProc = "/proc"
	agentSocketUser = func(uid int) (string, error) {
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
	sub := *a
	sub.ctx = ctx
	sub.msgFrom = ""
	sub.ownChannels = nil
	sub.resolveSender = func() identity.Identity { return who }
	out, runErr := captureOutput(func(w *os.File) error {
		sub.out, sub.err = w, w
		return sub.message(rest)
	})
	response := agentsock.Response{Out: out}
	if runErr != nil {
		response.Error = runErr.Error()
	}
	return response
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
var agentSocketCommands = map[string]bool{"msg": true, "whoami": true}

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
	if !agentSocketCommands[args[0]] {
		return true, fmt.Errorf("bp %s needs bp's own user; an agent launched with --user can use: bp msg, bp whoami", args[0])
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

// writable reports whether this process may create files in dir, as the
// kernel decides it (access(2) with the real uid, which is the caller's).
func writable(dir string) bool {
	return syscall.Access(dir, 2 /* W_OK */) == nil
}
