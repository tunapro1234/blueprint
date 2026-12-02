package agentsock

import (
	"context"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func writeStatus(t *testing.T, root string, pid, parent int) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte("Name:\tx\nPPid:\t"+strconv.Itoa(parent)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The walk names the first pane up the parent chain, and nothing for a
// process outside every pane.
func TestPaneOf(t *testing.T) {
	proc := t.TempDir()
	writeStatus(t, proc, 500, 400) // tool call
	writeStatus(t, proc, 400, 300) // claude
	writeStatus(t, proc, 300, 1)   // pane process
	writeStatus(t, proc, 600, 1)   // a daemonized orphan
	panes := map[int]string{300: "area-w", 900: "other"}
	if got, ok := PaneOf(proc, 500, panes); !ok || got != "area-w" {
		t.Fatalf("tool call: %q %v", got, ok)
	}
	if got, ok := PaneOf(proc, 300, panes); !ok || got != "area-w" {
		t.Fatalf("pane process itself: %q %v", got, ok)
	}
	if got, ok := PaneOf(proc, 600, panes); ok {
		t.Fatalf("orphan named %q", got)
	}
	if _, ok := PaneOf(proc, 777, panes); ok {
		t.Fatal("unknown pid named a pane")
	}
}

// A round trip over a real socket: mode 0660, the caller's own pid and uid
// reach the handler, and malformed requests are refused.
func TestListenServeCall(t *testing.T) {
	group, err := user.LookupGroupId(strconv.Itoa(os.Getgid()))
	if err != nil {
		t.Skip("no name for this process's group")
	}
	path := filepath.Join(t.TempDir(), "run", "agent.sock")
	listener, err := Listen(path, group.Name)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o660 {
		t.Fatalf("socket mode %v %v", info.Mode(), err)
	}
	if _, err := Listen(path, group.Name); err == nil || !strings.Contains(err.Error(), "another daemon") {
		t.Fatalf("second listener: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Serve(ctx, listener, func(_ context.Context, peer Peer, request Request) Response {
		return Response{Out: strconv.Itoa(peer.PID) + " " + strconv.Itoa(peer.UID) + " " + request.Op + " " + strings.Join(request.Args, ",")}
	}, nil)
	callCtx, done := context.WithTimeout(ctx, 10*time.Second)
	defer done()
	response, err := Call(callCtx, path, Request{Op: "msg", Args: []string{"a", "b"}})
	want := strconv.Itoa(os.Getpid()) + " " + strconv.Itoa(os.Getuid()) + " msg a,b"
	if err != nil || response.Out != want {
		t.Fatalf("call %+v %v, want %q", response, err, want)
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte("not json\n"))
	buf := make([]byte, 256)
	n, _ := conn.Read(buf)
	conn.Close()
	if !strings.Contains(string(buf[:n]), "malformed request") {
		t.Fatalf("malformed: %q", buf[:n])
	}
}

// Against a real system user (BP_TEST_AGENT_USER=<login in bp-agents>, run
// as root): that user can connect through the group mode, and the handler
// sees its uid, not the caller's claims.
func TestAgentUserConnectsLive(t *testing.T) {
	name := os.Getenv("BP_TEST_AGENT_USER")
	if name == "" {
		t.Skip("BP_TEST_AGENT_USER not set")
	}
	u, err := user.Lookup(name)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// The test's temporary folders are 0700; the user must reach the socket.
	for _, d := range []string{filepath.Dir(dir), dir} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "agent.sock")
	listener, err := Listen(path, DefaultGroup)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Serve(ctx, listener, func(_ context.Context, peer Peer, request Request) Response {
		return Response{Out: "uid=" + strconv.Itoa(peer.UID)}
	}, nil)
	script := `import json,socket,sys
s=socket.socket(socket.AF_UNIX); s.connect(sys.argv[1])
s.sendall(b'{"op":"whoami","args":["--from","server-main"]}\n')
print(s.makefile().readline().strip())`
	out, err := exec.Command("setpriv", "--reuid="+u.Uid, "--regid="+u.Gid, "--init-groups", "--reset-env", "python3", "-I", "-c", script, path).CombinedOutput()
	if err != nil {
		t.Fatalf("connect as %s: %v %s", name, err, out)
	}
	if got := strings.TrimSpace(string(out)); got != `{"out":"uid=`+u.Uid+`"}` {
		t.Fatalf("answer %q", got)
	}
	// A user outside the group cannot connect at all.
	if outsider, err := user.Lookup("nobody"); err == nil {
		out, err := exec.Command("setpriv", "--reuid="+outsider.Uid, "--regid="+outsider.Gid, "--clear-groups", "--reset-env", "python3", "-I", "-c", script, path).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "Permission denied") {
			t.Fatalf("nobody connected: %v %s", err, out)
		}
	}
}

func TestUnitAgentOf(t *testing.T) {
	proc := t.TempDir()
	for pid, cgroup := range map[int]string{1: "0::/system.slice/bp-agent-area-w.service\n", 2: "0::/user.slice/user-0.slice/session-3.scope\n", 3: "0::/system.slice/bp-agent-.service\n"} {
		os.MkdirAll(filepath.Join(proc, strconv.Itoa(pid)), 0o755)
		os.WriteFile(filepath.Join(proc, strconv.Itoa(pid), "cgroup"), []byte(cgroup), 0o644)
	}
	if name, ok := UnitAgentOf(proc, 1); !ok || name != "area-w" {
		t.Fatalf("boxed: %q %v", name, ok)
	}
	for _, pid := range []int{2, 3, 4} {
		if name, ok := UnitAgentOf(proc, pid); ok {
			t.Fatalf("pid %d named %q", pid, name)
		}
	}
}
