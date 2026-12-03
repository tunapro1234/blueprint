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
	// Several members can have a parent outside the unit: the harness, and
	// any background process it left that was reparented to init (measured:
	// an orphaned tool shell with a lower pid after pid wrap). The harness
	// is the unit's main process, so the one started first wins; pid order
	// breaks a tie or an unreadable start time.
	best, bestStart := PaneProcess{}, uint64(0)
	for _, pid := range pids {
		parent, ok := boxParent(pid)
		if !ok || members[parent] {
			continue
		}
		comm, err := os.ReadFile(filepath.Join(boxProcRoot, strconv.Itoa(pid), "comm"))
		if err != nil {
			continue
		}
		start, ok := boxStartTime(pid)
		if !ok {
			start = ^uint64(0)
		}
		if best.PID == 0 || start < bestStart {
			best, bestStart = PaneProcess{Command: strings.TrimSpace(string(comm)), PID: pid}, start
		}
	}
	return best, best.PID != 0
}

// boxStartTime reads a process's start time (clock ticks since boot, field
// 22 of /proc/<pid>/stat).
func boxStartTime(pid int) (uint64, bool) {
	data, err := os.ReadFile(filepath.Join(boxProcRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, false
	}
	text := string(data)
	end := strings.LastIndexByte(text, ')')
	if end < 0 {
		return 0, false
	}
	fields := strings.Fields(text[end+1:])
	// fields[0] is field 3 (state), so field 22 is fields[19].
	if len(fields) < 20 {
		return 0, false
	}
	start, err := strconv.ParseUint(fields[19], 10, 64)
	return start, err == nil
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
