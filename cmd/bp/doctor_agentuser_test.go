package main

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"blueprint/internal/agentsock"
	"blueprint/internal/book"
	bpconfig "blueprint/internal/config"
	bptmux "blueprint/internal/tmux"
)

// Without the socket and without agents launched with --user, doctor says
// nothing about them; one such agent with the socket off fails.
func TestDoctorAgentUserChecksAppearOnlyWhenUsed(t *testing.T) {
	noAgentGroup(t)
	cfg := bpconfig.Config{StateDir: t.TempDir()}
	os.Chmod(cfg.StateDir, 0o700)
	fleet := book.Fleet{Agents: map[string]book.Agent{"plain": {Name: "plain"}}}
	if checks := doctorAgentUserChecks(cfg, fleet, ""); len(checks) != 0 {
		t.Fatalf("checks without users: %+v", checks)
	}
	fleet.Agents["area-w"] = book.Agent{Name: "area-w", Launch: &bptmux.OpenOptions{User: "nosuchuser-bp"}}
	checks := doctorAgentUserChecks(cfg, fleet, "")
	byName := map[string]doctorCheck{}
	for _, c := range checks {
		byName[c.Name] = c
	}
	if c := byName["agent_socket"]; c.OK || !strings.Contains(c.Detail, "area-w") || !strings.Contains(c.Next, "agentSocket") {
		t.Fatalf("socket off: %+v", c)
	}
	if c := byName["agent_user"]; c.OK || c.Agent != "area-w" || !strings.Contains(c.Detail, "no such user") {
		t.Fatalf("unknown user: %+v", c)
	}
	if c := byName["state_privacy"]; !c.OK {
		t.Fatalf("closed state dir: %+v", c)
	}
}

// State other users can read fails once agents run as other users, and
// warns before.
func TestDoctorStatePrivacy(t *testing.T) {
	state := t.TempDir()
	os.Chmod(state, 0o755)
	cfg := bpconfig.Config{StateDir: state}
	if c := doctorStatePrivacyCheck(cfg, true); c.OK || !strings.Contains(c.Detail, state+" (0755)") {
		t.Fatalf("open state with user agents: %+v", c)
	}
	if c := doctorStatePrivacyCheck(cfg, false); !c.OK || !c.Warning {
		t.Fatalf("open state without user agents: %+v", c)
	}
	os.Chmod(state, 0o700)
	if c := doctorStatePrivacyCheck(cfg, true); !c.OK || c.Warning {
		t.Fatalf("closed state: %+v", c)
	}
}

// The socket check accepts what the daemon's listener makes and names a
// wrong mode or a missing socket.
func TestDoctorAgentSocketCheck(t *testing.T) {
	group, err := user.LookupGroupId(strconv.Itoa(os.Getgid()))
	if err != nil {
		t.Skip("own group has no name")
	}
	path := filepath.Join(t.TempDir(), "agent.sock")
	if c := doctorAgentSocketCheck(path, group.Name); c.OK || !strings.Contains(c.Detail, "missing") {
		t.Fatalf("missing: %+v", c)
	}
	listener, err := agentsock.Listen(path, group.Name)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if c := doctorAgentSocketCheck(path, group.Name); !c.OK {
		t.Fatalf("fresh socket: %+v", c)
	}
	os.Chmod(path, 0o666)
	if c := doctorAgentSocketCheck(path, group.Name); c.OK || !strings.Contains(c.Detail, "0666") {
		t.Fatalf("wrong mode: %+v", c)
	}
}

func TestOthersCanExecute(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	os.Mkdir(dir, 0o755)
	path := filepath.Join(dir, "bp")
	os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755)
	os.Chmod(filepath.Dir(dir), 0o700)
	if othersCanExecute(path) {
		t.Fatal("a closed folder on the path was missed")
	}
	os.Chmod(filepath.Dir(dir), 0o755)
	os.Chmod(filepath.Dir(filepath.Dir(dir)), 0o755) // t.TempDir's own parent is 0700
	if !othersCanExecute(path) {
		t.Fatal("an open path was refused")
	}
	os.Chmod(path, 0o750)
	if othersCanExecute(path) {
		t.Fatal("a file without other-x was accepted")
	}
}

// noAgentGroup makes the agent group absent, so the socket is off by default.
func noAgentGroup(t *testing.T) {
	t.Helper()
	old := agentSocketGroupExists
	agentSocketGroupExists = func(string) bool { return false }
	t.Cleanup(func() { agentSocketGroupExists = old })
}

// The socket is on by default where the agent group exists, and the config
// turns it on or off explicitly either way.
func TestAgentSocketOnByDefaultWhereTheGroupExists(t *testing.T) {
	old := agentSocketGroupExists
	t.Cleanup(func() { agentSocketGroupExists = old })
	groups := map[string]bool{agentsock.DefaultGroup: true}
	agentSocketGroupExists = func(name string) bool { return groups[name] }
	on, off := true, false
	for _, tc := range []struct {
		name string
		cfg  *bpconfig.AgentSocketConfig
		want bool
	}{
		{"unset, group exists", nil, true},
		{"unset, other group missing", &bpconfig.AgentSocketConfig{Group: "nosuch-group"}, false},
		{"explicitly off", &bpconfig.AgentSocketConfig{Enabled: &off}, false},
		{"explicitly on, group missing", &bpconfig.AgentSocketConfig{Enabled: &on, Group: "nosuch-group"}, true},
	} {
		if got := agentSocketOn(bpconfig.Config{AgentSocket: tc.cfg}); got != tc.want {
			t.Errorf("%s: on=%v, want %v", tc.name, got, tc.want)
		}
	}
	delete(groups, agentsock.DefaultGroup)
	if agentSocketOn(bpconfig.Config{}) {
		t.Error("on without the agent group")
	}
}
