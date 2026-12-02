package tmux

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func boxFixture(t *testing.T, procs map[int]int, comm map[int]string, members ...int) {
	t.Helper()
	cgroups, proc := t.TempDir(), t.TempDir()
	oldCgroup, oldProc := boxCgroupRoot, boxProcRoot
	t.Cleanup(func() { boxCgroupRoot, boxProcRoot = oldCgroup, oldProc })
	boxCgroupRoot, boxProcRoot = cgroups, proc
	for pid, parent := range procs {
		dir := filepath.Join(proc, strconv.Itoa(pid))
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "status"), []byte("Name:\tx\nPPid:\t"+strconv.Itoa(parent)+"\n"), 0o644)
		os.WriteFile(filepath.Join(dir, "comm"), []byte(comm[pid]+"\n"), 0o644)
	}
	unit := filepath.Join(cgroups, BoxUnit("area-w"))
	os.MkdirAll(unit, 0o755)
	var list string
	for _, pid := range members {
		list += strconv.Itoa(pid) + "\n"
	}
	os.WriteFile(filepath.Join(unit, "cgroup.procs"), []byte(list), 0o644)
}

// A pane whose process is systemd-run is read through its box unit: the
// main process of bp-agent-<session>.service (the one whose parent is
// outside the unit), not its tools.
func TestBoxedPaneResolvesToTheUnitsMainProcess(t *testing.T) {
	boxFixture(t,
		map[int]int{100: 1, 200: 1, 210: 200, 220: 210},
		map[int]string{100: "systemd-run", 200: "claude", 210: "bash", 220: "sleep"},
		220, 210, 200)
	pane := PaneProcess{Command: "systemd-run", PID: 100}
	if got := boxedProcess("area-w", pane); got.Command != "claude" || got.PID != 200 {
		t.Fatalf("boxed pane = %+v, want claude 200", got)
	}
	if got := boxedCommand("area-w", "systemd-run"); got != "claude" {
		t.Fatalf("boxed command = %q", got)
	}
	// Not a box launcher, another session, or an odd name: unchanged.
	if got := boxedProcess("area-w", PaneProcess{Command: "claude", PID: 7}); got.PID != 7 {
		t.Fatalf("plain pane changed: %+v", got)
	}
	if got := boxedProcess("other", pane); got != pane {
		t.Fatalf("pane without a unit changed: %+v", got)
	}
	if _, ok := BoxMainProcess("../area-w"); ok {
		t.Fatal("a path in the session name was followed")
	}
}

// BP_TEST_BOX_SESSION names a live boxed Claude agent: its process and its
// transcript root resolve to the box's user.
func TestBoxLive(t *testing.T) {
	session := os.Getenv("BP_TEST_BOX_SESSION")
	if session == "" {
		t.Skip("BP_TEST_BOX_SESSION not set")
	}
	main, ok := BoxMainProcess(session)
	if !ok || main.Command != "claude" {
		t.Fatalf("box main %+v %v", main, ok)
	}
	root := ClaudeProjectsRootFor(main.PID)
	cwd, _ := os.Readlink("/proc/" + strconv.Itoa(main.PID) + "/cwd")
	id, err := ClaudeProcessSession(main.PID, cwd)
	t.Logf("pid %d root %s session %s err %v", main.PID, root, id, err)
	if root == ClaudeProjectsRoot() || err != nil || id == "" {
		t.Fatalf("root %s session %q %v", root, id, err)
	}
}
