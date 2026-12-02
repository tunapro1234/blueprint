package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	bptmux "blueprint/internal/tmux"
)

// --user is refused, before any tmux call, when it cannot apply: with a
// Claude account, given twice, for Codex, or naming no usable user.
func TestOpenUserRefusals(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--claude", "--user", "probe", "--account", "1"}, "--account does not apply"},
		{[]string{"--claude", "--user", "probe", "--no-user"}, "only be given once"},
		{[]string{"--codex", "--user", "probe"}, "Claude agents only"},
		{[]string{"--claude", "--user"}, "requires a login name"},
		{[]string{"--claude", "--user", "bp-no-such-user-for-tests", "--no-prompt"}, "no such user"},
	} {
		dir := t.TempDir()
		bookPath := openTestBook(t, dir, "closed")
		tmux, calls, _ := issueTmux(t, "bypass permissions on\n", false)
		a := issueApp(t, bookPath, filepath.Join(t.TempDir(), "state"), tmux)
		err := a.open(append([]string{"ghost", dir}, tc.args...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%v: %v, want %q", tc.args, err, tc.want)
		}
		if data, _ := os.ReadFile(calls); strings.Contains(string(data), "new-session") || strings.Contains(string(data), "send-keys") {
			t.Fatalf("%v: refused open launched: %s", tc.args, data)
		}
	}
}

// A managed launch of a --user agent is marked so the session skips bp's own
// observation layer; any other launch is not.
func TestManagedLauncherMarksAgentUser(t *testing.T) {
	plain := managedLauncher("/bp", "/usr/bin/bp", "w", "claude", "")
	marked := managedLauncher("/bp", "/usr/bin/bp", "w", "claude", "probe")
	if strings.Contains(plain, "BP_AGENT_USER") || !strings.HasSuffix(plain, " '/usr/bin/bp' _open-session 'w' claude") {
		t.Fatalf("plain %q", plain)
	}
	if !strings.Contains(marked, " BP_AGENT_USER='probe' '/usr/bin/bp' _open-session 'w' claude") {
		t.Fatalf("marked %q", marked)
	}
}

// A conversation that is already under the user an agent is reopened as
// (the agent was started as that user outside bp) needs no copy; one found
// nowhere still fails.
func TestMoveSessionAcceptsConversationAlreadyWithTheNewUser(t *testing.T) {
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	dir := "/work/area-w"
	id := "6d9296de-a634-4059-8f1f-1bb4749086a0"
	var out bytes.Buffer
	if err := moveSessionForUser(dir, "area-w", id, "nosuchuser-zz", "", &out); err == nil {
		t.Fatal("a conversation found nowhere was accepted")
	}
	project := bptmux.ClaudeProjectDirIn(filepath.Join(config, "projects"), dir)
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, id+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := moveSessionForUser(dir, "area-w", id, "nosuchuser-zz", "", &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "conversation already with bp's own user") {
		t.Fatalf("output %q", out.String())
	}
}

// The record already names the user (an earlier attempt recorded the launch
// and then failed) but the conversation never reached that user: the copy
// still runs, even when its project folder exists already.
func TestEnsureSessionCopiesWhenTheRecordAlreadyNamesTheUser(t *testing.T) {
	own, other := t.TempDir(), t.TempDir()
	oldRoot, oldOwner := sessionRootForUser, sessionOwner
	t.Cleanup(func() { sessionRootForUser, sessionOwner = oldRoot, oldOwner })
	sessionRootForUser = func(user string) string {
		if user == "area-w" {
			return other
		}
		return own
	}
	sessionOwner = func(user string) (bptmux.AgentUser, error) {
		return bptmux.AgentUser{Name: user, UID: os.Getuid(), GID: os.Getgid(), Home: other}, nil
	}
	dir := "/work/area-w"
	id := "700de41c-d741-4264-888b-ea810e01cb18"
	src := bptmux.ClaudeProjectDirIn(own, dir)
	dst := bptmux.ClaudeProjectDirIn(other, dir)
	for _, d := range []string{src, filepath.Join(dst, "memory")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, id+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := ensureSessionForUser(dir, "area-w", id, "area-w", "area-w", &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, id+".jsonl")); err != nil {
		t.Fatalf("not copied: %v (%s)", err, out.String())
	}
	// Present at the user already: nothing more to do, and bp's own user
	// launching its own agent never copies.
	out.Reset()
	if err := ensureSessionForUser(dir, "area-w", id, "area-w", "area-w", &out); err != nil || out.Len() != 0 {
		t.Fatalf("second pass %v %q", err, out.String())
	}
	if err := ensureSessionForUser(dir, "area-w", id, "", "", &out); err != nil || out.Len() != 0 {
		t.Fatalf("own user %v %q", err, out.String())
	}
}
