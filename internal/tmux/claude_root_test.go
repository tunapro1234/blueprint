package tmux

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"testing"
)

func fakeProc(t *testing.T, root string, pid int, comm string, uid int, environ string, children ...int) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	task := filepath.Join(dir, "task", strconv.Itoa(pid))
	if err := os.MkdirAll(task, 0o755); err != nil {
		t.Fatal(err)
	}
	kids := ""
	for _, c := range children {
		kids += strconv.Itoa(c) + " "
	}
	for name, data := range map[string]string{
		filepath.Join(dir, "comm"):      comm + "\n",
		filepath.Join(dir, "status"):    "Name:\t" + comm + "\nUid:\t" + strconv.Itoa(uid) + "\t" + strconv.Itoa(uid) + "\t0\t0\n",
		filepath.Join(dir, "environ"):   environ,
		filepath.Join(task, "children"): kids,
	} {
		if err := os.WriteFile(name, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// A Claude agent running as bp's own user keeps bp's projects root (account
// profiles link theirs into it); one running as another user is read in that
// user's config root.
func TestClaudeProjectsRootFollowsTheProcessUser(t *testing.T) {
	proc := t.TempDir()
	own := func() string { return "/own/.claude/projects" }
	home := func(uid int) string {
		if uid == 1001 {
			return "/home/area"
		}
		return ""
	}
	fakeProc(t, proc, 10, "claude", 0, "HOME=/root\x00CLAUDE_CONFIG_DIR=/profiles/slot2\x00")
	fakeProc(t, proc, 20, "claude", 1001, "HOME=/home/area\x00PATH=/usr/bin\x00")
	fakeProc(t, proc, 30, "claude", 1001, "HOME=/home/area\x00CLAUDE_CONFIG_DIR=/home/area/claude-cfg\x00")
	fakeProc(t, proc, 40, "zsh", 0, "", 41)
	fakeProc(t, proc, 41, "claude", 1001, "")
	fakeProc(t, proc, 50, "python3", 1001, "HOME=/home/area\x00")
	for pid, want := range map[int]string{
		10: "/own/.claude/projects",
		20: "/home/area/.claude/projects",
		30: "/home/area/claude-cfg/projects",
		41: "/home/area/.claude/projects",
		40: "/home/area/.claude/projects",
		50: "/own/.claude/projects",
		99: "/own/.claude/projects",
	} {
		if got := claudeProjectsRootFor(proc, pid, 0, own, home); got != want {
			t.Errorf("pid %d: %q, want %q", pid, got, want)
		}
	}
}

// A launch record's user picks where that agent's sessions live: bp's own
// root for no user or bp's own, the user's home for another, nothing for an
// unknown user.
func TestClaudeProjectsRootForUser(t *testing.T) {
	if got := (OpenOptions{}).ProjectsRoot(); got != ClaudeProjectsRoot() {
		t.Fatalf("no user: %q", got)
	}
	if self, err := user.Current(); err == nil {
		if got := ClaudeProjectsRootForUser(self.Username); got != ClaudeProjectsRoot() {
			t.Fatalf("own user: %q", got)
		}
	}
	if got := ClaudeProjectsRootForUser("bp-no-such-user-for-tests"); got != "" {
		t.Fatalf("unknown user: %q", got)
	}
	other, err := user.Lookup("nobody")
	if err != nil || other.Uid == strconv.Itoa(os.Getuid()) || !filepath.IsAbs(other.HomeDir) {
		t.Skip("no separate user named nobody here")
	}
	if got := (OpenOptions{User: "nobody"}).ProjectsRoot(); got != filepath.Join(other.HomeDir, ".claude", "projects") {
		t.Fatalf("other user: %q", got)
	}
}
