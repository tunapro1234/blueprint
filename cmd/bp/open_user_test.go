package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
