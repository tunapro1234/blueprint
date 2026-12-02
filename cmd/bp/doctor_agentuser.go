package main

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"blueprint/internal/agentsock"
	"blueprint/internal/book"
	bpconfig "blueprint/internal/config"
	bptmux "blueprint/internal/tmux"
)

// doctorAgentUserChecks covers agents launched with --user
// (docs/non-root-agents.md): the agent socket they talk through, whether
// other users can read bp's state, and each such agent's user. Nothing is
// reported when the socket is off and no agent has a user.
func doctorAgentUserChecks(cfg bpconfig.Config, fleet book.Fleet, selected string) []doctorCheck {
	var names []string
	for name, agent := range fleet.Agents {
		if agent.Launch != nil && agent.Launch.User != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	enabled := agentSocketOn(cfg)
	if !enabled && len(names) == 0 {
		return nil
	}
	path, group := agentsock.DefaultPath, agentsock.DefaultGroup
	if c := cfg.AgentSocket; c != nil {
		if c.Path != "" {
			path = c.Path
		}
		if c.Group != "" {
			group = c.Group
		}
	}
	var checks []doctorCheck
	if !enabled {
		checks = append(checks, doctorCheck{Name: "agent_socket", Related: names,
			Detail: "agents launched with --user (" + strings.Join(names, ", ") + ") cannot send or receive hook deliveries: the agent socket is off",
			Next:   `remove "agentSocket": {"enabled": false} from the config (or create the agent group) and restart the daemon`})
	} else {
		checks = append(checks, doctorAgentSocketCheck(path, group))
	}
	checks = append(checks, doctorStatePrivacyCheck(cfg, len(names) > 0))
	self, _ := os.Executable()
	for _, name := range names {
		if selected != "" && name != selected {
			continue
		}
		checks = append(checks, doctorAgentUserCheck(name, fleet.Agents[name].Launch.User, self))
	}
	return checks
}

// doctorAgentSocketCheck verifies the listening socket: a socket, owned by
// the agent group, mode 0660, so its members can connect and nobody else.
func doctorAgentSocketCheck(path, group string) doctorCheck {
	check := doctorCheck{Name: "agent_socket"}
	info, err := os.Stat(path)
	switch {
	case err != nil:
		check.Detail = path + " is missing: the daemon is not listening"
		check.Next = "restart the daemon and read its log for 'agent socket'"
		return check
	case info.Mode()&os.ModeSocket == 0:
		check.Detail = path + " is not a socket"
		return check
	}
	g, err := user.LookupGroup(group)
	if err != nil {
		check.Detail = "group " + group + " does not exist"
		return check
	}
	gid, _ := strconv.Atoi(g.Gid)
	st, _ := info.Sys().(*syscall.Stat_t)
	if st == nil || int(st.Gid) != gid {
		check.Detail = path + " is not owned by group " + group
		check.Next = "restart the daemon; it sets the group when it starts listening"
		return check
	}
	if perm := info.Mode().Perm(); perm != 0o660 {
		check.Detail = fmt.Sprintf("%s has mode %04o, want 0660", path, perm)
		check.Next = "restart the daemon; it sets the mode when it starts listening"
		return check
	}
	check.OK, check.Detail = true, path+" group "+group+" mode 0660"
	return check
}

// doctorStatePrivacyCheck reports bp files other users can read: queued
// messages, delivery records and the agentbook's folders and launch lines.
// With agents running as other users that is a leak between areas, so it
// fails; with the socket merely on it warns.
func doctorStatePrivacyCheck(cfg bpconfig.Config, userAgents bool) doctorCheck {
	var open []string
	if info, err := os.Stat(cfg.StateDir); err == nil && info.Mode().Perm()&0o005 != 0 {
		open = append(open, fmt.Sprintf("%s (%04o)", cfg.StateDir, info.Mode().Perm()))
	}
	for _, path := range book.Paths(cfg.Agentbooks) {
		if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0o004 != 0 {
			open = append(open, fmt.Sprintf("%s (%04o)", path, info.Mode().Perm()))
		}
	}
	check := doctorCheck{Name: "state_privacy", OK: true}
	if len(open) == 0 {
		check.Detail = "bp's state and agentbooks are closed to other users"
		return check
	}
	check.Detail = "other users can read: " + strings.Join(open, ", ")
	check.Next = "chmod o-rwx on each (agents launched with --user need only the agent socket)"
	if userAgents {
		check.OK = false
	} else {
		check.Warning = true
	}
	return check
}

// doctorAgentUserCheck verifies one agent's user as a launch would, and that
// it can run bp itself: its hooks and its bp commands do.
func doctorAgentUserCheck(name, username, self string) doctorCheck {
	check := doctorCheck{Name: "agent_user", Agent: name}
	u, err := bptmux.LookupAgentUser(username)
	if err != nil {
		check.Detail = err.Error()
		return check
	}
	if self != "" && !othersCanExecute(self) {
		check.Detail = "user " + u.Name + " cannot run " + self + " (its hooks and bp commands need it)"
		check.Next = "install bp where other users can execute it, or open the folders on its path"
		return check
	}
	check.OK, check.Detail = true, fmt.Sprintf("runs as %s (uid %d)", u.Name, u.UID)
	return check
}

// othersCanExecute reports whether a user outside the file's owner and group
// can run path: the file and every folder above it have the other-x bit.
func othersCanExecute(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0o001 == 0 {
		return false
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err != nil || info.Mode().Perm()&0o001 == 0 {
			return false
		}
		if parent := filepath.Dir(dir); parent == dir {
			return true
		}
	}
}
