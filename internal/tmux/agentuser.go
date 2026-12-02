package tmux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// AgentGroup is the group every user an agent runs as must belong to: the
// daemon's agent socket is open to it (docs/non-root-agents.md).
const AgentGroup = "bp-agents"

// agentUserName is the accepted shape of a --user value: a plain login name,
// never a number, so a uid typo cannot select another account.
var agentUserName = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// AgentUser is a Unix user an agent is launched as.
type AgentUser struct {
	Name string
	UID  int
	GID  int
	Home string
}

// LookupAgentUser resolves name to a user an agent may run as: it exists, is
// not root nor bp's own user, has an absolute home and belongs to AgentGroup.
// bp never creates users or changes groups; a failure says what is missing.
func LookupAgentUser(name string) (AgentUser, error) {
	return lookupAgentUser(name, os.Getuid(), user.Lookup, user.LookupGroup, (*user.User).GroupIds)
}

func lookupAgentUser(name string, self int, lookup func(string) (*user.User, error), lookupGroup func(string) (*user.Group, error), groupIDs func(*user.User) ([]string, error)) (AgentUser, error) {
	if !agentUserName.MatchString(name) {
		return AgentUser{}, fmt.Errorf("--user %q is not a login name", name)
	}
	u, err := lookup(name)
	if err != nil {
		return AgentUser{}, fmt.Errorf("--user %s: no such user (the system side creates it; bp does not)", name)
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err1 != nil || err2 != nil {
		return AgentUser{}, fmt.Errorf("--user %s: unreadable uid/gid %q/%q", name, u.Uid, u.Gid)
	}
	switch {
	case uid == 0:
		return AgentUser{}, fmt.Errorf("--user %s is root; an agent launched with --user must not be", name)
	case uid == self:
		return AgentUser{}, fmt.Errorf("--user %s is bp's own user; omit --user", name)
	case !strings.HasPrefix(u.HomeDir, "/"):
		return AgentUser{}, fmt.Errorf("--user %s has no absolute home directory", name)
	}
	group, err := lookupGroup(AgentGroup)
	if err != nil {
		return AgentUser{}, fmt.Errorf("group %s does not exist (the system side creates it)", AgentGroup)
	}
	groups, err := groupIDs(u)
	if err != nil || !slices.Contains(groups, group.Gid) {
		return AgentUser{}, fmt.Errorf("--user %s is not in group %s", name, AgentGroup)
	}
	return AgentUser{Name: name, UID: uid, GID: gid, Home: u.HomeDir}, nil
}

// agentUserPath is the PATH an agent user's harness starts with: its own
// ~/.local/bin first, where Claude Code's native installer puts the binary
// and keeps it updated for that user.
func (u AgentUser) agentUserPath() string {
	return u.Home + "/.local/bin:" + sharedClaudeBin + ":/usr/local/bin:/usr/bin:/bin"
}

// sharedClaudeBin is where the system side may install one Claude Code for
// every agent user (a root-owned copy, updated by the system side), instead
// of an install per user.
const sharedClaudeBin = "/opt/claude/bin"

// The box launcher and its profiles, installed by the system side: an agent
// with a profile line runs in a systemd box (unit bp-agent-<name>.service)
// rather than under a bare setpriv. Seams for tests.
var (
	boxProfilesPath = "/etc/bp-kutu/ajanlar.conf"
	boxLauncherPath = "/usr/local/sbin/ajan-kutu"
)

// BoxProfileUser returns the user the box profile of agent runs it as; ok is
// false when there is no profile for it. A profile line is
// "<agent> <user> <docker 0|1> <writable paths> <hidden paths>"; blank lines
// and # comments are skipped.
func BoxProfileUser(agent string) (string, bool) {
	data, err := os.ReadFile(boxProfilesPath)
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && !strings.HasPrefix(fields[0], "#") && fields[0] == agent {
			return fields[1], true
		}
	}
	return "", false
}

// agentLauncher decides how agent, launched as u in dir, drops to its user:
// in its systemd box when the box profiles name it, else with setpriv. It
// returns the command prefix and its binary. The box launcher runs the
// harness under env so the harness is found on the box's own PATH, and a
// profile for another user is refused rather than silently overridden.
func agentLauncher(u AgentUser, agent, dir string) (prefix, bin string, err error) {
	profileUser, boxed := BoxProfileUser(agent)
	if !boxed {
		return u.LaunchPrefix(), "setpriv", nil
	}
	if profileUser != u.Name {
		return "", "", fmt.Errorf("--user %s: the box profile for %s (%s) runs it as %s", u.Name, agent, boxProfilesPath, profileUser)
	}
	if info, statErr := os.Stat(boxLauncherPath); statErr != nil || info.Mode()&0o111 == 0 {
		return "", "", fmt.Errorf("%s has a box profile but the box launcher %s is missing", agent, boxLauncherPath)
	}
	return shellQuote(boxLauncherPath) + " " + shellQuote(agent) + " " + shellQuote(dir) + " -- env", boxLauncherPath, nil
}

// passedEnv are the variables an agent user's harness receives from bp's
// environment. Everything else is dropped: the root tmux server's global
// environment must not reach the agent. TERM is kept by setpriv itself, and
// HOME, USER, LOGNAME and SHELL come from the user's passwd entry. Fleet-wide
// settings for every user belong in Claude Code's managed settings.
var passedEnv = []string{"LANG", "LC_ALL", "COLORTERM"}

// LaunchPrefix is the command prefix that drops to u before the harness:
//
//	setpriv --reuid=U --regid=G --init-groups --reset-env env PATH=... LANG=...
//
// setpriv and env both exec, so the harness keeps the pid the pane or the
// managed launcher gave it. The command that follows may start with NAME=VALUE
// assignments; env applies them. The launcher is one function so a later
// systemd-run box can replace it.
func (u AgentUser) LaunchPrefix() string {
	prefix := fmt.Sprintf("setpriv --reuid=%d --regid=%d --init-groups --reset-env env PATH=%s", u.UID, u.GID, shellQuote(u.agentUserPath()))
	for _, key := range passedEnv {
		if value, ok := os.LookupEnv(key); ok {
			prefix += " " + key + "=" + shellQuote(value)
		}
	}
	return prefix
}

// The probe exits with probeFailed plus these bits, so one run reports
// every missing piece.
const (
	probeFailed   = 16
	probeNoClaude = 1
	probeNoDir    = 2
)

// CheckAgentUser runs a short probe AS u, so the answer is what u can really
// do rather than what bp guesses from modes and ACLs: the claude binary must
// be on u's PATH and dir must be a directory u can write.
func CheckAgentUser(ctx context.Context, u AgentUser, dir string) error {
	script := `rc=0; command -v claude >/dev/null 2>&1 || rc=$((rc|` + strconv.Itoa(probeNoClaude) + `)); ` +
		`{ [ -d "$1" ] && [ -w "$1" ] && [ -x "$1" ]; } || rc=$((rc|` + strconv.Itoa(probeNoDir) + `)); ` +
		`[ "$rc" = 0 ] || exit $((rc+` + strconv.Itoa(probeFailed) + `))`
	args := []string{"--reuid=" + strconv.Itoa(u.UID), "--regid=" + strconv.Itoa(u.GID), "--init-groups", "--reset-env",
		"env", "PATH=" + u.agentUserPath(), "/bin/sh", "-c", script, "sh", dir}
	cmd := exec.CommandContext(ctx, "setpriv", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	code := 0
	if errors.As(err, &exit) {
		code = exit.ExitCode() - probeFailed
	}
	if code <= 0 || code > probeNoClaude|probeNoDir {
		return fmt.Errorf("--user %s: launch check failed: %v %s", u.Name, err, strings.TrimSpace(stderr.String()))
	}
	var missing []string
	if code&probeNoClaude != 0 {
		missing = append(missing, "claude is not on that user's PATH ("+u.agentUserPath()+"); install Claude Code as that user")
	}
	if code&probeNoDir != 0 {
		missing = append(missing, "that user cannot write "+dir+"; the system side must give it the folder")
	}
	return fmt.Errorf("--user %s: %s", u.Name, strings.Join(missing, "; "))
}

// CopySessionForLaunch puts the conversation transcript at src where an agent
// launched in dir with dstRoot as its Claude projects root looks for it, so a
// move between users (bp open --resume --user, or back) keeps the
// conversation. The original stays. A newer copy already at the destination
// is kept; an older one (left by an earlier move) is replaced. owner, when
// set, owns everything this creates; nil leaves it to bp's own user. It
// returns the destination path.
func CopySessionForLaunch(src, dstRoot, dir string, owner *AgentUser) (string, error) {
	if dstRoot == "" {
		return "", fmt.Errorf("unknown Claude projects root for the new user")
	}
	info, err := os.Stat(src)
	if err != nil {
		return "", err
	}
	projectDir := ClaudeProjectDirIn(dstRoot, dir)
	dst := filepath.Join(projectDir, filepath.Base(src))
	if src == dst {
		return dst, nil
	}
	if have, err := os.Stat(dst); err == nil && !have.ModTime().Before(info.ModTime()) {
		return dst, nil
	}
	if err := mkdirOwned(projectDir, owner); err != nil {
		return "", err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(projectDir, ".bp-move-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return "", err
	}
	if owner != nil {
		if err := os.Chown(tmp.Name(), owner.UID, owner.GID); err != nil {
			return "", err
		}
	}
	if err := os.Chtimes(tmp.Name(), info.ModTime(), info.ModTime()); err != nil {
		return "", err
	}
	return dst, os.Rename(tmp.Name(), dst)
}

// mkdirOwned creates dir and its missing parents (mode 0700); each one it
// creates goes to owner when owner is set.
func mkdirOwned(dir string, owner *AgentUser) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	if parent := filepath.Dir(dir); parent != dir {
		if err := mkdirOwned(parent, owner); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return err
	}
	if owner != nil {
		return os.Chown(dir, owner.UID, owner.GID)
	}
	return nil
}

// PanePIDs maps each live pane's process id to its session, for naming the
// pane a process runs in (agentsock.PaneOf).
func (c *Client) PanePIDs(ctx context.Context) (map[int]string, error) {
	out, err := c.run(ctx, nil, "list-panes", "-a", "-F", "#{session_name}\t#{pane_pid}\t#{pane_dead}")
	if err != nil {
		return nil, err
	}
	panes := map[int]string{}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 || fields[2] != "0" {
			continue
		}
		if pid, err := strconv.Atoi(fields[1]); err == nil && pid > 0 {
			panes[pid] = fields[0]
		}
	}
	return panes, nil
}
