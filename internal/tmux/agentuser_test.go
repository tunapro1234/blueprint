package tmux

import (
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Only a real, unprivileged member of the agent group is accepted, and each
// refusal says what is missing.
func TestLookupAgentUser(t *testing.T) {
	users := map[string]*user.User{
		"root":  {Uid: "0", Gid: "0", Username: "root", HomeDir: "/root"},
		"me":    {Uid: "1000", Gid: "1000", Username: "me", HomeDir: "/home/me"},
		"probe": {Uid: "1001", Gid: "1001", Username: "probe", HomeDir: "/home/probe"},
	}
	lookup := func(name string) (*user.User, error) {
		if u, ok := users[name]; ok {
			return u, nil
		}
		return nil, user.UnknownUserError(name)
	}
	group := func(name string) (*user.Group, error) {
		if name != AgentGroup {
			return nil, errors.New("no group")
		}
		return &user.Group{Gid: "976", Name: AgentGroup}, nil
	}
	members := map[string][]string{"probe": {"1001", "976"}, "me": {"1000", "976"}, "root": {"0", "976"}, "outsider": {"1002"}}
	ids := func(u *user.User) ([]string, error) { return members[u.Username], nil }
	users["outsider"] = &user.User{Uid: "1002", Gid: "1002", Username: "outsider", HomeDir: "/home/outsider"}
	check := func(name string) (AgentUser, error) { return lookupAgentUser(name, 1000, lookup, group, ids) }
	if u, err := check("probe"); err != nil || u != (AgentUser{Name: "probe", UID: 1001, GID: 1001, Home: "/home/probe"}) {
		t.Fatalf("probe: %+v %v", u, err)
	}
	for name, want := range map[string]string{
		"root":     "is root",
		"me":       "bp's own user",
		"nobody":   "no such user",
		"1001":     "not a login name",
		"outsider": "not in group bp-agents",
	} {
		if _, err := check(name); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v, want %q", name, err, want)
		}
	}
}

func TestAgentUserLaunchPrefix(t *testing.T) {
	t.Setenv("LANG", "C.UTF-8")
	t.Setenv("CLAUDE_CODE_CHILD_SESSION", "leak")
	u := AgentUser{Name: "probe", UID: 1001, GID: 1001, Home: "/home/probe"}
	got := u.LaunchPrefix()
	want := "setpriv --reuid=1001 --regid=1001 --init-groups --reset-env env PATH='/home/probe/.local/bin:/opt/claude/bin:/usr/local/bin:/usr/bin:/bin' LANG='C.UTF-8'"
	if !strings.HasPrefix(got, want) || strings.Contains(got, "CLAUDE_CODE_CHILD_SESSION") {
		t.Fatalf("prefix %q", got)
	}
}

func TestValidateUserOptions(t *testing.T) {
	for _, tc := range []struct {
		opts OpenOptions
		want string
	}{
		{OpenOptions{User: "probe", Codex: true}, "Claude agents only"},
		{OpenOptions{User: "probe", ClaudeConfigDir: "/p"}, "own Claude login"},
		{OpenOptions{User: "Bad Name"}, "not a login name"},
		{OpenOptions{User: "probe"}, ""},
	} {
		err := tc.opts.Validate()
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Fatalf("%+v: %v, want %q", tc.opts, err, tc.want)
		}
	}
}

// The launch line drops to the user before the harness and its assignments,
// and a failed probe stops the launch before tmux is touched.
func TestOpenAsUserWrapsTheHarness(t *testing.T) {
	probe := AgentUser{Name: "probe", UID: 1001, GID: 1001, Home: "/home/probe"}
	oldLookup, oldCheck := lookupLaunchUser, checkLaunchUser
	t.Cleanup(func() { lookupLaunchUser, checkLaunchUser = oldLookup, oldCheck })
	lookupLaunchUser = func(name string) (AgentUser, error) { return probe, nil }
	checkLaunchUser = func(context.Context, AgentUser, string) error { return nil }
	noBoxProfiles(t)

	h := &launchHarness{capture: "bypass permissions on\n"}
	if err := h.client().Open(context.Background(), "area-w", "/work", OpenOptions{User: "probe", NoPrompt: true}, nil); err != nil {
		t.Fatal(err)
	}
	launch := ""
	for _, call := range h.calls {
		if strings.HasPrefix(call, "send-keys") && strings.Contains(call, "claude") {
			launch = call
		}
	}
	if !strings.Contains(launch, "command setpriv --reuid=1001 --regid=1001 --init-groups --reset-env env PATH=") ||
		!strings.Contains(launch, " CLAUDE_REMOTE_CONTROL_SESSION_NAME_PREFIX=area-w claude --dangerously-skip-permissions") ||
		strings.Contains(launch, "command claude") {
		t.Fatalf("launch %q", launch)
	}

	checkLaunchUser = func(context.Context, AgentUser, string) error { return errors.New("probe cannot write /work") }
	h = &launchHarness{capture: "bypass permissions on\n"}
	if err := h.client().Open(context.Background(), "area-w", "/work", OpenOptions{User: "probe", NoPrompt: true}, nil); err == nil || !strings.Contains(err.Error(), "cannot write") {
		t.Fatalf("failed probe: %v", err)
	}
	for _, call := range h.calls {
		if strings.HasPrefix(call, "new-session") || strings.HasPrefix(call, "send-keys") {
			t.Fatalf("tmux touched after a failed probe: %q", call)
		}
	}
}

// A move copies the conversation, keeps the original, keeps a newer copy at
// the destination and replaces an older one.
func TestCopySessionForLaunch(t *testing.T) {
	src := filepath.Join(t.TempDir(), "projects", "-work", "abc.jsonl")
	if err := os.MkdirAll(filepath.Dir(src), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dstRoot := filepath.Join(t.TempDir(), "home", ".claude", "projects")
	me := AgentUser{UID: os.Getuid(), GID: os.Getgid()}
	dst, err := CopySessionForLaunch(src, dstRoot, "/work", &me)
	if err != nil || dst != filepath.Join(dstRoot, "-work", "abc.jsonl") {
		t.Fatalf("copy %q %v", dst, err)
	}
	if data, _ := os.ReadFile(dst); string(data) != "v2\n" {
		t.Fatalf("copied %q", data)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatal("original gone")
	}
	// Newer at the destination: kept.
	future := time.Now().Add(time.Hour)
	os.WriteFile(dst, []byte("v3\n"), 0o600)
	os.Chtimes(dst, future, future)
	if _, err := CopySessionForLaunch(src, dstRoot, "/work", nil); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(dst); string(data) != "v3\n" {
		t.Fatalf("newer destination overwritten: %q", data)
	}
	// Older at the destination: replaced.
	past := time.Now().Add(-time.Hour)
	os.Chtimes(dst, past, past)
	if _, err := CopySessionForLaunch(src, dstRoot, "/work", nil); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(dst); string(data) != "v2\n" {
		t.Fatalf("older destination kept: %q", data)
	}
	if _, err := CopySessionForLaunch(src, "", "/work", nil); err == nil {
		t.Fatal("unknown root accepted")
	}
}

// Against a real system user, when one is named: BP_TEST_AGENT_USER=<login>
// (a member of bp-agents, run as root). The probe must accept a folder the
// user can write and refuse one it cannot, by running as that user.
func TestCheckAgentUserLive(t *testing.T) {
	name := os.Getenv("BP_TEST_AGENT_USER")
	if name == "" {
		t.Skip("BP_TEST_AGENT_USER not set")
	}
	u, err := LookupAgentUser(name)
	if err != nil {
		t.Fatal(err)
	}
	private := t.TempDir() // 0700, bp's own user
	if err := os.Chmod(private, 0o700); err != nil {
		t.Fatal(err)
	}
	err = CheckAgentUser(context.Background(), u, private)
	if err == nil || !strings.Contains(err.Error(), "cannot write "+private) {
		t.Fatalf("%s and a private folder of bp's own user: %v", name, err)
	}
	t.Logf("private folder: %v", err)
	err = CheckAgentUser(context.Background(), u, "/tmp")
	t.Logf("/tmp: %v", err)
	if err != nil && (!strings.Contains(err.Error(), "claude is not on that user's PATH") || strings.Contains(err.Error(), "cannot write")) {
		t.Fatalf("/tmp: %v", err)
	}
}

func noBoxProfiles(t *testing.T) {
	t.Helper()
	oldProfiles, oldLauncher := boxProfilesPath, boxLauncherPath
	t.Cleanup(func() { boxProfilesPath, boxLauncherPath = oldProfiles, oldLauncher })
	boxProfilesPath = filepath.Join(t.TempDir(), "none.conf")
}

// An agent the box profiles name is launched in its systemd box: the box
// launcher with the agent's name and folder, then env, so the harness is
// found on the box's own PATH. A profile for another user, or a profile
// without the launcher, is refused before tmux is touched.
func TestOpenAsUserUsesTheBoxWhenProfiled(t *testing.T) {
	probe := AgentUser{Name: "probe", UID: 1001, GID: 1001, Home: "/home/probe"}
	oldLookup, oldCheck := lookupLaunchUser, checkLaunchUser
	t.Cleanup(func() { lookupLaunchUser, checkLaunchUser = oldLookup, oldCheck })
	lookupLaunchUser = func(name string) (AgentUser, error) { return probe, nil }
	checkLaunchUser = func(context.Context, AgentUser, string) error { return nil }
	noBoxProfiles(t)
	dir := t.TempDir()
	boxProfilesPath = filepath.Join(dir, "agents.conf")
	boxLauncherPath = filepath.Join(dir, "box")
	os.WriteFile(boxProfilesPath, []byte("# agent user docker rw hidden\narea-w  probe 0 /work -\narea-x other 0 /x -\n"), 0o644)
	os.WriteFile(boxLauncherPath, []byte("#!/bin/sh\n"), 0o755)

	h := &launchHarness{capture: "bypass permissions on\n"}
	if err := h.client().Open(context.Background(), "area-w", "/work", OpenOptions{User: "probe", NoPrompt: true}, nil); err != nil {
		t.Fatal(err)
	}
	launch := ""
	for _, call := range h.calls {
		if strings.HasPrefix(call, "send-keys") && strings.Contains(call, "claude") {
			launch = call
		}
	}
	if !strings.Contains(launch, "'"+boxLauncherPath+"' 'area-w' '/work' -- env CLAUDE_REMOTE_CONTROL_SESSION_NAME_PREFIX=area-w claude --dangerously-skip-permissions") || strings.Contains(launch, "setpriv") {
		t.Fatalf("launch %q", launch)
	}
	for _, tc := range []struct{ agent, want string }{
		{"area-x", "runs it as other"},
	} {
		h := &launchHarness{capture: "bypass permissions on\n"}
		if err := h.client().Open(context.Background(), tc.agent, "/x", OpenOptions{User: "probe", NoPrompt: true}, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %v", tc.agent, err)
		}
	}
	os.Remove(boxLauncherPath)
	h = &launchHarness{capture: "bypass permissions on\n"}
	if err := h.client().Open(context.Background(), "area-w", "/work", OpenOptions{User: "probe", NoPrompt: true}, nil); err == nil || !strings.Contains(err.Error(), "box launcher") {
		t.Fatalf("missing launcher: %v", err)
	}
	for _, call := range h.calls {
		if strings.HasPrefix(call, "new-session") || strings.HasPrefix(call, "send-keys") {
			t.Fatalf("tmux touched after a refused box: %q", call)
		}
	}
}
