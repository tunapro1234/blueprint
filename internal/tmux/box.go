package tmux

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// An agent can run in a systemd box: the pane runs
//
//	systemd-run --pty --unit=bp-agent-<session> --uid=<user> ... -- claude ...
//
// and the harness is not a child of the pane's process but the main process
// of that transient unit. The pane's foreground command is then systemd-run,
// which says nothing about the agent; bp reads the harness from the unit's
// cgroup instead. The cgroup is set by root and the agent cannot leave it, so
// it names the harness as surely as the pane's process tree does.

// boxUnitPrefix names the unit of a boxed agent: bp-agent-<session>.service.
const boxUnitPrefix = "bp-agent-"

// boxLauncher is the pane command of a boxed agent.
const boxLauncher = "systemd-run"

// Seams for tests.
var (
	boxCgroupRoot = "/sys/fs/cgroup/system.slice"
	boxProcRoot   = "/proc"
)

// BoxUnit is the systemd unit a boxed agent named session runs in.
func BoxUnit(session string) string {
	return boxUnitPrefix + session + ".service"
}

// boxedProcess returns the harness of session's box when the pane's process
// p is the box launcher, and p itself otherwise.
func boxedProcess(session string, p PaneProcess) PaneProcess {
	if p.Command != boxLauncher {
		return p
	}
	if main, ok := BoxMainProcess(session); ok {
		return main
	}
	return p
}

// boxedCommand is boxedProcess for a bare pane command.
func boxedCommand(session, command string) string {
	if command != boxLauncher {
		return command
	}
	if main, ok := BoxMainProcess(session); ok {
		return main.Command
	}
	return command
}

// BoxMainProcess finds the main process of session's box unit: the process
// in the unit's cgroup whose parent is outside it (the lowest pid if there is
// more than one). ok is false when there is no such unit or it is empty.
func BoxMainProcess(session string) (PaneProcess, bool) {
	if session == "" || strings.ContainsAny(session, "/\x00") || session == "." || session == ".." {
		return PaneProcess{}, false
	}
	data, err := os.ReadFile(filepath.Join(boxCgroupRoot, BoxUnit(session), "cgroup.procs"))
	if err != nil {
		return PaneProcess{}, false
	}
	members := map[int]bool{}
	var pids []int
	for _, field := range strings.Fields(string(data)) {
		if pid, err := strconv.Atoi(field); err == nil && pid > 0 {
			members[pid] = true
			pids = append(pids, pid)
		}
	}
	sort.Ints(pids)
	for _, pid := range pids {
		parent, ok := boxParent(pid)
		if !ok || members[parent] {
			continue
		}
		comm, err := os.ReadFile(filepath.Join(boxProcRoot, strconv.Itoa(pid), "comm"))
		if err != nil {
			continue
		}
		return PaneProcess{Command: strings.TrimSpace(string(comm)), PID: pid}, true
	}
	return PaneProcess{}, false
}

func boxParent(pid int) (int, bool) {
	data, err := os.ReadFile(filepath.Join(boxProcRoot, strconv.Itoa(pid), "status"))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "PPid:"); ok {
			parent, err := strconv.Atoi(strings.TrimSpace(rest))
			return parent, err == nil
		}
	}
	return 0, false
}
