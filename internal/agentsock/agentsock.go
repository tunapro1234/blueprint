// Package agentsock is the daemon's socket for agents that run as another
// Unix user (docs/non-root-agents.md). Such an agent cannot write bp's state,
// so it asks the daemon, and the daemon decides who is asking from the
// kernel's peer credentials, never from anything the caller says.
//
// One request per connection: a JSON line {"op": ..., "args": [...]}, answered
// by one JSON line {"out": ..., "error": ...}. "out" is what the same command
// prints when run by bp's own user.
package agentsock

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultPath is where the daemon listens unless configured otherwise.
	DefaultPath = "/run/blueprint/agent.sock"
	// DefaultGroup may connect: the socket is owned by it with mode 0660.
	DefaultGroup = "bp-agents"
	// maxRequest bounds one request line; a message body is far smaller.
	maxRequest = 1 << 20
	// maxConcurrent bounds requests served at once, so a looping agent cannot
	// tie the daemon up.
	maxConcurrent = 8
	// requestTimeout bounds reading the request and writing the answer.
	requestTimeout = 2 * time.Minute
)

// Request is one call.
type Request struct {
	Op   string   `json:"op"`
	Args []string `json:"args,omitempty"`
	// Input is what the command would read on stdin (a hook's payload).
	Input string `json:"input,omitempty"`
}

// Response is its answer.
type Response struct {
	Out   string `json:"out,omitempty"`
	Error string `json:"error,omitempty"`
}

// Peer is who connected, as the kernel reports it at connect time.
type Peer struct {
	PID int
	UID int
}

// Handler answers one request from peer.
type Handler func(context.Context, Peer, Request) Response

// Listen opens the agent socket at path, owned by bp's user and group, mode
// 0660. A stale socket from a dead daemon is replaced; a live one is an error.
func Listen(path, group string) (net.Listener, error) {
	if err := peerCredSupported(); err != nil {
		return nil, err
	}
	g, err := user.LookupGroup(group)
	if err != nil {
		return nil, fmt.Errorf("agent socket: group %s: %w", group, err)
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		return nil, fmt.Errorf("agent socket: group %s has gid %q", group, g.Gid)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		if conn, err := net.Dial("unix", path); err == nil {
			conn.Close()
			return nil, fmt.Errorf("another daemon is listening on %s", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	// Until these two succeed the socket keeps the umask's mode, which gives
	// other users no write bit and so no connect.
	if err := os.Chown(path, os.Geteuid(), gid); err != nil {
		listener.Close()
		return nil, err
	}
	if err := os.Chmod(path, 0o660); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

// Serve answers connections until ctx ends. logf may be nil.
func Serve(ctx context.Context, listener net.Listener, handle Handler, logf func(string, ...any)) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	go func() {
		<-ctx.Done()
		listener.Close()
	}()
	slots := make(chan struct{}, maxConcurrent)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			logf("agent socket: accept: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			answer(conn, Response{Error: "the daemon is busy with other agent requests; retry shortly"})
			conn.Close()
			continue
		}
		go func() {
			defer func() { <-slots }()
			serveConn(ctx, conn, handle, logf)
		}()
	}
}

func serveConn(ctx context.Context, conn net.Conn, handle Handler, logf func(string, ...any)) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(requestTimeout))
	// Credentials first: nothing the caller sends is read before bp knows who
	// it is.
	peer, err := PeerOf(conn)
	if err != nil {
		answer(conn, Response{Error: "peer credentials unavailable: " + err.Error()})
		return
	}
	line, err := bufio.NewReader(io.LimitReader(conn, maxRequest+1)).ReadBytes('\n')
	if err != nil || len(line) > maxRequest {
		answer(conn, Response{Error: "unreadable or oversized request"})
		return
	}
	var request Request
	if err := json.Unmarshal(line, &request); err != nil || request.Op == "" {
		answer(conn, Response{Error: "malformed request"})
		return
	}
	response := handle(ctx, peer, request)
	logf("agent socket: pid %d uid %d %s: %s", peer.PID, peer.UID, request.Op, outcome(response))
	answer(conn, response)
}

func outcome(response Response) string {
	if response.Error != "" {
		return "refused: " + response.Error
	}
	return "ok"
}

func answer(conn net.Conn, response Response) {
	data, _ := json.Marshal(response)
	_, _ = conn.Write(append(data, '\n'))
}

// PaneOf walks pid's parents (read under procRoot) to the first pid that is
// a tmux pane's process and returns that pane's session. A process cannot
// choose its parent, and an orphan is adopted by init, never by another pane,
// so the walk names the pane the caller really runs in, or none.
func PaneOf(procRoot string, pid int, panes map[int]string) (string, bool) {
	seen := map[int]bool{}
	for hops := 0; pid > 1 && hops < 64 && !seen[pid]; hops++ {
		if session, ok := panes[pid]; ok {
			return session, true
		}
		seen[pid] = true
		parent, ok := procParent(procRoot, pid)
		if !ok {
			return "", false
		}
		pid = parent
	}
	return "", false
}

func procParent(procRoot string, pid int) (int, bool) {
	data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "status"))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "PPid:"); ok {
			parent, err := strconv.Atoi(strings.TrimSpace(rest))
			return parent, err == nil
		}
	}
	return 0, false
}

// Call sends one request to the socket at path and returns the answer.
func Call(ctx context.Context, path string, request Request) (Response, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return Response{}, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(requestTimeout))
	}
	data, err := json.Marshal(request)
	if err != nil {
		return Response{}, err
	}
	if _, err := conn.Write(append(data, '\n')); err != nil {
		return Response{}, err
	}
	var response Response
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&response); err != nil {
		return Response{}, fmt.Errorf("read the daemon's answer: %w", err)
	}
	return response, nil
}

// UnitAgentOf names the boxed agent pid runs in: the agent of the systemd
// unit bp-agent-<name>.service in pid's cgroup path (read under procRoot).
// The cgroup is set by root when the box starts and a process cannot leave
// it, so like the pane ancestry it names the caller's agent for certain.
func UnitAgentOf(procRoot string, pid int) (string, bool) {
	data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(data), "\n") {
		_, path, ok := strings.Cut(line, "::")
		if !ok {
			continue
		}
		for _, part := range strings.Split(path, "/") {
			if name, ok := strings.CutPrefix(part, "bp-agent-"); ok {
				if name, ok = strings.CutSuffix(name, ".service"); ok && name != "" {
					return name, true
				}
			}
		}
	}
	return "", false
}
