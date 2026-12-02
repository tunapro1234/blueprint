package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"blueprint/internal/agentsock"
	"blueprint/internal/book"
	bpconfig "blueprint/internal/config"
	"blueprint/internal/msgq"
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

// Queue commands reach only the caller's own channels; qstat also its
// incoming ones. wa offers send only, without --from.
func TestAgentSocketQueueAndWAScope(t *testing.T) {
	a, _ := agentSocketFixture(t)
	a.queue = msgq.New(filepath.Join(t.TempDir(), "msgq"))
	own, err := a.queue.EnqueueUnique("alp", "area-w", "mine", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := a.queue.EnqueueUnique("alp", "server-main", "theirs", false, 0)
	incoming, _ := a.queue.EnqueueUnique("area-w", "server-main", "for you", false, 0)
	peer := agentsock.Peer{PID: 500, UID: 1001}
	call := func(op string, args ...string) agentsock.Response {
		return a.agentSocketHandle(context.Background(), peer, agentsock.Request{Op: op, Args: args})
	}
	if r := call("qcancel", other); !strings.Contains(r.Error, "is not a message of area-w") {
		t.Fatalf("qcancel of another's: %+v", r)
	}
	if r := call("qstat", other); !strings.Contains(r.Error, "is not a message of area-w") {
		t.Fatalf("qstat of another's: %+v", r)
	}
	if r := call("qstat", incoming); r.Error != "" {
		t.Fatalf("qstat of incoming: %+v", r)
	}
	if r := call("qcancel", own); r.Error != "" || !strings.Contains(r.Out, "canceled: "+own) {
		t.Fatalf("qcancel own: %+v", r)
	}
	if r := call("qstat", "p123"); !strings.Contains(r.Error, "only queue channels") {
		t.Fatalf("p2p id: %+v", r)
	}
	if r := call("wa", "read"); !strings.Contains(r.Error, "only bp wa send") {
		t.Fatalf("wa read: %+v", r)
	}
	if r := call("wa", "send", "--from", "server-main", "hi"); !strings.Contains(r.Error, "--from is not available") {
		t.Fatalf("wa --from: %+v", r)
	}
}

// wa send over the socket signs with the calling agent.
func TestAgentSocketWASignsAsCaller(t *testing.T) {
	a, _ := agentSocketFixture(t)
	outbox := t.TempDir()
	a.config.WAOutbox = outbox
	r := a.agentSocketHandle(context.Background(), agentsock.Peer{PID: 500, UID: 1001}, agentsock.Request{Op: "wa", Args: []string{"send", "hello", "there"}})
	if r.Error != "" {
		t.Fatalf("wa send: %+v", r)
	}
	entries, _ := os.ReadDir(outbox)
	if len(entries) != 1 {
		t.Fatalf("outbox %v", entries)
	}
	data, _ := os.ReadFile(filepath.Join(outbox, entries[0].Name()))
	if !strings.Contains(string(data), `"agent":"area-w"`) {
		t.Fatalf("outgoing %s", data)
	}
}

// peek over the socket is limited to the caller's own subtree, and the
// status views take no options.
func TestAgentSocketReadScope(t *testing.T) {
	a, _ := agentSocketFixture(t)
	peer := agentsock.Peer{PID: 500, UID: 1001}
	call := func(op string, args ...string) agentsock.Response {
		return a.agentSocketHandle(context.Background(), peer, agentsock.Request{Op: op, Args: args})
	}
	if r := call("peek", "plain"); !strings.Contains(r.Error, "shows area-w and the agents below it only") {
		t.Fatalf("peek of a sibling: %+v", r)
	}
	if r := call("peek", "server-main"); !strings.Contains(r.Error, "below it only") {
		t.Fatalf("peek of the parent: %+v", r)
	}
	if r := call("status", "--json"); !strings.Contains(r.Error, "takes no options") {
		t.Fatalf("status --json: %+v", r)
	}
	if r := call("tree", "--all"); !strings.Contains(r.Error, "takes no options") {
		t.Fatalf("tree --all: %+v", r)
	}
}

// bp _hook claude over the socket hands the caller its own queued messages
// at a turn boundary, and its identity after /compact; another harness and
// another agent's queue are out of reach.
func TestAgentSocketHookDeliversTheCallersMessages(t *testing.T) {
	a, _ := agentSocketFixture(t)
	a.queue = msgq.New(filepath.Join(t.TempDir(), "msgq"))
	if _, err := a.queue.EnqueueUnique("area-w", "server-main", "for area-w", false, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := a.queue.EnqueueUnique("plain", "server-main", "for plain", false, 0); err != nil {
		t.Fatal(err)
	}
	peer := agentsock.Peer{PID: 500, UID: 1001}
	hook := func(harness, input string) agentsock.Response {
		return a.agentSocketHandle(context.Background(), peer, agentsock.Request{Op: "_hook", Args: []string{harness}, Input: input})
	}
	r := hook("claude", `{"session_id":"s1","hook_event_name":"UserPromptSubmit"}`)
	if r.Error != "" || !strings.Contains(r.Out, "for area-w") || strings.Contains(r.Out, "for plain") || !strings.Contains(r.Out, `"hookEventName":"UserPromptSubmit"`) {
		t.Fatalf("prompt hook: %+v", r)
	}
	if r := hook("claude", `{"session_id":"s1","hook_event_name":"Stop"}`); r.Out != "" || r.Error != "" {
		t.Fatalf("nothing left to deliver: %+v", r)
	}
	r = hook("claude", `{"session_id":"s1","hook_event_name":"SessionStart","source":"compact"}`)
	if r.Error != "" || !strings.Contains(r.Out, "area-w") || !strings.Contains(r.Out, `"hookEventName":"SessionStart"`) {
		t.Fatalf("compact hook: %+v", r)
	}
	if r := hook("opencode", ""); !strings.Contains(r.Error, "only bp _hook claude") {
		t.Fatalf("opencode hook: %+v", r)
	}
	if left, _ := a.queue.Claim("plain", msgq.StatusDeliveredHook, 10); len(left) != 1 {
		t.Fatalf("plain's message was taken: %+v", left)
	}
}

// A launch as another user passes bp's hooks inline, pointing at this
// installation.
func TestAgentUserHookSettings(t *testing.T) {
	a := &app{config: bpconfig.Config{Home: "/opt/bp home"}}
	args, err := a.agentUserHookSettings()
	if err != nil || len(args) != 2 || args[0] != "--settings" {
		t.Fatalf("%q %v", args, err)
	}
	var settings struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string } `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(args[1]), &settings); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"UserPromptSubmit", "Stop", "SessionStart"} {
		groups := settings.Hooks[event]
		if len(groups) != 1 || len(groups[0].Hooks) != 1 || !strings.HasPrefix(groups[0].Hooks[0].Command, "BP_HOME='/opt/bp home' ") || !strings.HasSuffix(groups[0].Hooks[0].Command, " _hook claude") {
			t.Fatalf("%s: %+v", event, groups)
		}
	}
}

// A boxed caller is named by the bp-agent-<name>.service unit in its cgroup,
// not by a pane in its ancestry; its user must be the one the agentbook
// records or the box profile names.
func TestAgentSocketBoxedCaller(t *testing.T) {
	a, _ := agentSocketFixture(t)
	for pid, unit := range map[int]string{900: "area-w", 901: "plain", 902: "nosuchbox-zz"} {
		p := filepath.Join(agentSocketProc, strconv.Itoa(pid))
		os.MkdirAll(p, 0o755)
		os.WriteFile(filepath.Join(p, "status"), []byte("PPid:\t1\n"), 0o644)
		os.WriteFile(filepath.Join(p, "cgroup"), []byte("0::/system.slice/bp-agent-"+unit+".service\n"), 0o644)
	}
	old := agentSocketBoxProfile
	t.Cleanup(func() { agentSocketBoxProfile = old })
	profiles := map[string]string{}
	agentSocketBoxProfile = func(name string) (string, bool) { u, ok := profiles[name]; return u, ok }
	ctx := context.Background()
	if name, err := a.agentSocketCaller(ctx, agentsock.Peer{PID: 900, UID: 1001}); err != nil || name != "area-w" {
		t.Fatalf("boxed area-w: %q %v", name, err)
	}
	if _, err := a.agentSocketCaller(ctx, agentsock.Peer{PID: 900, UID: 1002}); err == nil || !strings.Contains(err.Error(), "does not run as user other") {
		t.Fatalf("other user in area-w's box: %v", err)
	}
	if _, err := a.agentSocketCaller(ctx, agentsock.Peer{PID: 901, UID: 1001}); err == nil {
		t.Fatal("box of an agent without a user accepted")
	}
	profiles["plain"] = "probe"
	if name, err := a.agentSocketCaller(ctx, agentsock.Peer{PID: 901, UID: 1001}); err != nil || name != "plain" {
		t.Fatalf("profiled box: %q %v", name, err)
	}
	if _, err := a.agentSocketCaller(ctx, agentsock.Peer{PID: 902, UID: 1001}); err == nil || !strings.Contains(err.Error(), "not an agent") {
		t.Fatalf("unknown box: %v", err)
	}
}
