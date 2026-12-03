package tmux

import (
	"context"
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

// The session listing (the daemon's bar renderer and status snapshots read
// it) resolves a boxed pane to its harness too, so a boxed agent's bar is not
// rendered from systemd-run.
func TestSessionListingResolvesBoxedPanes(t *testing.T) {
	boxFixture(t,
		map[int]int{100: 1, 200: 1},
		map[int]string{100: "systemd-run", 200: "claude"},
		200)
	client := &Client{exec: func(context.Context, []byte, ...string) ([]byte, error) {
		return []byte("area-w\t1\t$1\t1\t1\tsystemd-run\t100\t0\t0\nplain\t0\t$2\t1\t1\tclaude\t7\t0\t0\n"), nil
	}}
	sessions, err := client.SessionsWithAttachments(context.Background())
	if err != nil || len(sessions) != 2 {
		t.Fatalf("sessions %+v %v", sessions, err)
	}
	if got := sessions[0].Process; got.Command != "claude" || got.PID != 200 {
		t.Fatalf("boxed session process %+v, want claude 200", got)
	}
	if got := sessions[1].Process; got.Command != "claude" || got.PID != 7 {
		t.Fatalf("plain session process %+v", got)
	}
	snapshot, err := client.StatusSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := snapshot.PaneProcess(context.Background(), "area-w"); err != nil || got.PID != 200 {
		t.Fatalf("snapshot pane process %+v %v", got, err)
	}
}

// An orphaned background shell (reparented to init, so its parent is outside
// the unit too) with a lower pid than the harness does not hide it: the
// process started first is the unit's main process.
func TestBoxMainProcessIgnoresAnOrphanedToolWithALowerPid(t *testing.T) {
	boxFixture(t,
		map[int]int{100: 1, 150: 1, 300: 1, 310: 300},
		map[int]string{100: "systemd-run", 150: "bash", 300: "claude", 310: "bash"},
		150, 300, 310)
	stat := func(pid, start int) {
		line := strconv.Itoa(pid) + " (x y) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 " + strconv.Itoa(start) + " 0 0\n"
		os.WriteFile(filepath.Join(boxProcRoot, strconv.Itoa(pid), "stat"), []byte(line), 0o644)
	}
	stat(150, 9000)
	stat(300, 5000)
	if got, ok := BoxMainProcess("area-w"); !ok || got.PID != 300 || got.Command != "claude" {
		t.Fatalf("main process %+v %v, want claude 300", got, ok)
	}
}
