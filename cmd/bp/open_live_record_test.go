package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"blueprint/internal/book"
)

// fakeProcUID makes pid 4242 (the fake pane's process) run as uid.
func fakeProcUID(t *testing.T, uid int) {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "4242"), 0o700); err != nil {
		t.Fatal(err)
	}
	status := fmt.Sprintf("Name:\tclaude\nUid:\t%d\t%d\t%d\t%d\n", uid, uid, uid, uid)
	if err := os.WriteFile(filepath.Join(root, "4242", "status"), []byte(status), 0o600); err != nil {
		t.Fatal(err)
	}
	old := agentSocketProc
	agentSocketProc = root
	t.Cleanup(func() { agentSocketProc = old })
}

// An agent bp closed and someone relaunched outside bp is live while its
// record says closed: bp open settles the record without touching the pane.
func TestOpenSettlesAClosedRecordOfALiveAgent(t *testing.T) {
	dir := t.TempDir()
	bookPath := openTestBook(t, dir, "closed")
	client, calls := launchLogTmux(t, true, "bypass permissions on")
	a := openTestApp(t, bookPath, client)
	if err := a.open([]string{"ghost", dir, "--claude", "--no-prompt"}); err != nil {
		t.Fatal(err)
	}
	if got := bookStatus(t, bookPath, "ghost"); got != "open" {
		t.Fatalf("status %q, want open", got)
	}
	if log := calls(); strings.Contains(log, "send-keys") || strings.Contains(log, "new-session") {
		t.Fatalf("the live pane was touched:\n%s", log)
	}
}

// --user/--no-user on a live agent records who it runs as, once the running
// process is checked to be that user; a mismatch is refused and nothing is
// recorded.
func TestOpenRecordsTheUserOfALiveAgentOnlyWhenItMatches(t *testing.T) {
	dir := t.TempDir()
	bookPath := openTestBook(t, dir, "closed")
	client, calls := launchLogTmux(t, true, "bypass permissions on")
	a := openTestApp(t, bookPath, client)

	fakeProcUID(t, os.Getuid()+12345)
	err := a.open([]string{"ghost", dir, "--no-user", "--claude", "--no-prompt"})
	if err == nil || !strings.Contains(err.Error(), "close it and open it with --user") {
		t.Fatalf("a mismatched user was accepted: %v", err)
	}
	if got := bookStatus(t, bookPath, "ghost"); got != "closed" {
		t.Fatalf("status %q after a refusal", got)
	}

	fakeProcUID(t, os.Getuid())
	if err := a.open([]string{"ghost", dir, "--no-user", "--claude", "--no-prompt"}); err != nil {
		t.Fatal(err)
	}
	fleet, err := book.LoadFleet([]string{bookPath})
	if err != nil {
		t.Fatal(err)
	}
	agent := fleet.Agents["ghost"]
	if agent.Status != "open" || agent.Launch == nil || agent.Launch.User != "" {
		t.Fatalf("record %+v launch %+v", agent, agent.Launch)
	}
	if log := calls(); strings.Contains(log, "send-keys") || strings.Contains(log, "new-session") {
		t.Fatalf("the live pane was touched:\n%s", log)
	}
}
