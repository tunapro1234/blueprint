package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"blueprint/internal/agentsock"
	"blueprint/internal/book"
	bpconfig "blueprint/internal/config"
	"blueprint/internal/pending"
	bptmux "blueprint/internal/tmux"
)

func agentSocketFixture(t *testing.T) (*app, string) {
	t.Helper()
	dir := t.TempDir()
	books := openTestBook(t, t.TempDir(), "closed")
	for name, user := range map[string]string{"area-w": "probe", "plain": ""} {
		reg := book.Registration{Parent: "server-main", Launch: &bptmux.OpenOptions{User: user}}
		if err := book.SetStatus([]string{books}, name, "open", dir, reg); err != nil {
			t.Fatal(err)
		}
	}
	proc := t.TempDir()
	for pid, parent := range map[int]int{500: 400, 400: 300, 300: 1, 700: 600, 600: 1, 800: 1} {
		p := filepath.Join(proc, strconv.Itoa(pid))
		os.MkdirAll(p, 0o755)
		os.WriteFile(filepath.Join(p, "status"), []byte("PPid:\t"+strconv.Itoa(parent)+"\n"), 0o644)
	}
	oldProc, oldUser := agentSocketProc, agentSocketUser
	t.Cleanup(func() { agentSocketProc, agentSocketUser = oldProc, oldUser })
	agentSocketProc = proc
	agentSocketUser = func(uid int) (string, error) {
		return map[int]string{1001: "probe", 1002: "other"}[uid], nil
	}
	a := &app{
		config: bpconfig.Config{Agentbooks: []string{books}, StateDir: t.TempDir()},
		agentSocketPanes: func(context.Context) (map[int]string, error) {
			return map[int]string{300: "area-w", 600: "plain"}, nil
		},
	}
	return a, dir
}

// Only a process inside the pane of an agent launched as exactly the
// caller's user is named; every other caller is refused with the reason.
func TestAgentSocketCaller(t *testing.T) {
	a, _ := agentSocketFixture(t)
	ctx := context.Background()
	if name, err := a.agentSocketCaller(ctx, agentsock.Peer{PID: 500, UID: 1001}); err != nil || name != "area-w" {
		t.Fatalf("tool call in area-w: %q %v", name, err)
	}
	for _, tc := range []struct {
		peer agentsock.Peer
		want string
	}{
		{agentsock.Peer{PID: 500, UID: 0}, "bp CLI directly"},
		{agentsock.Peer{PID: 500, UID: os.Getuid()}, "bp CLI directly"},
		{agentsock.Peer{PID: 500, UID: 1002}, "runs as user probe, but the caller is user other"},
		{agentsock.Peer{PID: 700, UID: 1001}, "not an agent launched with --user"},
		{agentsock.Peer{PID: 800, UID: 1001}, "not running inside an agent's pane"},
	} {
		if _, err := a.agentSocketCaller(ctx, tc.peer); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%+v: %v, want %q", tc.peer, err, tc.want)
		}
	}
}

// A message over the socket carries the calling agent as its sender; a
// declared --from and --force-busy are refused.
func TestAgentSocketMessageStampsTheCaller(t *testing.T) {
	a, _ := agentSocketFixture(t)
	a.sessionExists = func(string) bool { return false }
	t.Setenv("TMUX", "")
	response := a.agentSocketHandle(context.Background(), agentsock.Peer{PID: 500, UID: 1001}, agentsock.Request{Op: "msg", Args: []string{"alp", "[server-main] do it"}})
	if response.Error != "" || !strings.Contains(response.Out, "RESULT=queued") {
		t.Fatalf("msg: %+v", response)
	}
	snapshot, err := pending.Load(a.config.StateDir, "alp")
	if err != nil || len(snapshot.Entries) != 1 || snapshot.Entries[0].From != "area-w" || snapshot.Entries[0].Text != "[server-main] do it" {
		t.Fatalf("pending %+v %v", snapshot.Entries, err)
	}
	for _, args := range [][]string{{"--from", "server-main", "alp", "x"}, {forceBusyFlag, "alp", "x"}, {"alp", " /exit"}, {"alp", "/model", "opus"}} {
		response := a.agentSocketHandle(context.Background(), agentsock.Peer{PID: 500, UID: 1001}, agentsock.Request{Op: "msg", Args: args})
		if response.Error == "" {
			t.Fatalf("%v accepted: %+v", args, response)
		}
	}
	response = a.agentSocketHandle(context.Background(), agentsock.Peer{PID: 500, UID: 1001}, agentsock.Request{Op: "close", Args: []string{"alp"}})
	if !strings.Contains(response.Error, "not available") {
		t.Fatalf("close: %+v", response)
	}
	response = a.agentSocketHandle(context.Background(), agentsock.Peer{PID: 500, UID: 1001}, agentsock.Request{Op: "whoami"})
	if !strings.Contains(response.Out, `"Label":"area-w"`) || !strings.Contains(response.Out, `"authority":true`) {
		t.Fatalf("whoami: %+v", response)
	}
}
