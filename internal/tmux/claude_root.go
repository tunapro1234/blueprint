package tmux

import (
	"bytes"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

// ClaudeProjectsRootFor is the projects directory of the Claude process in a
// pane: ClaudeProjectsRoot for a process running as bp's own user, which is
// every agent bp launched before non-root agents existed, and otherwise the
// config root that process itself runs with (its CLAUDE_CONFIG_DIR, else its
// HOME's .claude, else its user's home from the user database). An agent
// launched as another user writes its sessions and transcripts in that user's
// home; reading bp's own would leave it unbound. Empty when nothing is known.
func ClaudeProjectsRootFor(panePID int) string {
	return claudeProjectsRootFor("/proc", panePID, os.Getuid(), ClaudeProjectsRoot, lookupHome)
}

func lookupHome(uid int) string {
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return ""
	}
	return u.HomeDir
}

func claudeProjectsRootFor(procRoot string, panePID, self int, own func() string, home func(int) string) string {
	pid := claudeProcessUnder(procRoot, panePID)
	if pid <= 0 {
		return own()
	}
	uid, ok := processUID(procRoot, pid)
	if !ok || uid == self {
		return own()
	}
	env := processEnviron(procRoot, pid)
	if dir := env["CLAUDE_CONFIG_DIR"]; filepath.IsAbs(dir) {
		return filepath.Join(dir, "projects")
	}
	dir := env["HOME"]
	if !filepath.IsAbs(dir) {
		dir = home(uid)
	}
	if !filepath.IsAbs(dir) {
		return ""
	}
	return filepath.Join(dir, ".claude", "projects")
}

// claudeProcessUnder finds the claude process at or below a pane's process,
// the same short walk claudeProcessSession makes: the pane's own process,
// then the children of a shell or wrapper.
func claudeProcessUnder(procRoot string, panePID int) int {
	pids := []int{panePID}
	seen := map[int]bool{}
	for i := 0; i < len(pids) && i < 32; i++ {
		pid := pids[i]
		if pid <= 0 || seen[pid] {
			continue
		}
		seen[pid] = true
		p := strconv.Itoa(pid)
		comm, err := os.ReadFile(filepath.Join(procRoot, p, "comm"))
		if err != nil {
			continue
		}
		switch strings.TrimSpace(string(comm)) {
		case "claude":
			return pid
		case "sh", "bash", "zsh", "fish", "dash", "bwrap", "node", "setpriv", "env":
			children, _ := os.ReadFile(filepath.Join(procRoot, p, "task", p, "children"))
			for _, field := range strings.Fields(string(children)) {
				if child, err := strconv.Atoi(field); err == nil {
					pids = append(pids, child)
				}
			}
		}
	}
	return 0
}

// processUID is the real uid of a process, from /proc/<pid>/status.
func processUID(procRoot string, pid int) (int, bool) {
	data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "status"))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "Uid:"); ok {
			fields := strings.Fields(rest)
			if len(fields) == 0 {
				return 0, false
			}
			uid, err := strconv.Atoi(fields[0])
			return uid, err == nil
		}
	}
	return 0, false
}

// processEnviron reads the environment a process started with. Only the
// variables this file asks for are kept.
func processEnviron(procRoot string, pid int) map[string]string {
	data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "environ"))
	env := map[string]string{}
	if err != nil {
		return env
	}
	for _, entry := range bytes.Split(data, []byte{0}) {
		key, value, ok := strings.Cut(string(entry), "=")
		if ok && (key == "CLAUDE_CONFIG_DIR" || key == "HOME") {
			env[key] = value
		}
	}
	return env
}

// ClaudeProjectDirIn is ClaudeProjectDir under a given projects root.
func ClaudeProjectDirIn(root, dir string) string {
	if root == "" {
		return ""
	}
	return filepath.Join(root, mungeProjectPath(dir))
}

// ClaudeProjectsRootForUser is the Claude projects directory of an agent
// launched as user: that user's ~/.claude/projects, ClaudeProjectsRoot for ""
// or bp's own user, and "" when the user is unknown.
func ClaudeProjectsRootForUser(name string) string {
	if name == "" {
		return ClaudeProjectsRoot()
	}
	u, err := user.Lookup(name)
	if err != nil || !filepath.IsAbs(u.HomeDir) {
		return ""
	}
	if u.Uid == strconv.Itoa(os.Getuid()) {
		return ClaudeProjectsRoot()
	}
	return filepath.Join(u.HomeDir, ".claude", "projects")
}

// ProjectsRoot is where the Claude agent these options launch keeps its
// sessions.
func (o OpenOptions) ProjectsRoot() string { return ClaudeProjectsRootForUser(o.User) }
