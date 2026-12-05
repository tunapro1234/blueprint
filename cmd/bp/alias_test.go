package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"blueprint/internal/alias"
	"blueprint/internal/book"
	"blueprint/internal/p2p"
)

// After a rename the old name keeps working: bp msg <old> reaches the new
// agent and BP_OWNER=<old> scopes to the new agent's subtree.
func TestAliasCarriesTheOldNameOfARenamedAgent(t *testing.T) {
	a, delivered := scopeApp(t)
	a.config.StateDir = t.TempDir()
	if err := a.aliasCommand([]string{"old-owner", "owner", "--for", "14d", "--reason", "renamed"}); err != nil {
		t.Fatal(err)
	}
	a.resolveSender = senderAs(unitSender)
	if err := a.message([]string{"old-owner", "nightly", "done"}); err != nil {
		t.Fatal(err)
	}
	if len(*delivered) != 1 || (*delivered)[0].to != "owner" {
		t.Fatalf("delivered=%+v, want one message to owner", *delivered)
	}
	t.Setenv("BP_OWNER", "old-owner")
	if err := a.message([]string{"child", "scoped"}); err != nil {
		t.Fatalf("BP_OWNER alias: %v", err)
	}
	if err := a.message([]string{"sibling", "outside"}); err == nil || !strings.Contains(err.Error(), "declared for owner") {
		t.Fatalf("BP_OWNER alias scope: %v", err)
	}
}

// An alias never takes a live agent's name, ends on its own, and does not
// chain.
func TestAliasLimits(t *testing.T) {
	a, delivered := scopeApp(t)
	a.config.StateDir = t.TempDir()
	a.resolveSender = senderAs(unitSender)
	// Made before the rename: "child" is still an agent and keeps its messages.
	if err := a.aliasCommand([]string{"child", "sibling"}); err != nil {
		t.Fatal(err)
	}
	if err := a.message([]string{"child", "hello"}); err != nil || len(*delivered) != 1 || (*delivered)[0].to != "child" {
		t.Fatalf("live agent overridden: %v %+v", err, *delivered)
	}
	if err := a.aliasCommand([]string{"ghost", "phantom"}); err == nil {
		t.Fatal("an alias between two unknown names was accepted")
	}
	if err := a.aliasCommand([]string{"old-sibling", "child"}); err == nil || !strings.Contains(err.Error(), "itself an alias") {
		t.Fatalf("chained alias: %v", err)
	}
	if err := a.aliasCommand([]string{"x", "owner", "--for", "91d"}); err == nil {
		t.Fatal("a 91-day alias was accepted")
	}
	now := time.Now()
	if err := alias.Set(a.config.StateDir, alias.Alias{Old: "gone", New: "owner", Until: now.Add(-time.Minute), Created: now.Add(-time.Hour)}, now.Add(-2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if target, ok := a.aliasTarget(fleetOf(t, a), "gone"); ok {
		t.Fatalf("an ended alias still resolves to %s", target)
	}
	if err := a.aliasCommand([]string{"rm", "child"}); err != nil {
		t.Fatal(err)
	}
	if err := a.aliasCommand([]string{"rm", "child"}); err == nil {
		t.Fatal("removing a missing alias succeeded")
	}
}

func fleetOf(t *testing.T, a *app) book.Fleet {
	t.Helper()
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		t.Fatal(err)
	}
	return fleet
}

// The P2P node sees an alias only once the old name is no longer an agent.
func TestP2PAliasesSkipLiveOldNames(t *testing.T) {
	a, _ := scopeApp(t)
	a.config.StateDir = t.TempDir()
	if err := a.aliasCommand([]string{"old-owner", "owner"}); err != nil {
		t.Fatal(err)
	}
	if err := a.aliasCommand([]string{"child", "sibling"}); err != nil {
		t.Fatal(err)
	}
	got := a.p2pAliases()
	if len(got) != 1 || got["old-owner"] != "owner" {
		t.Fatalf("aliases %v", got)
	}
}

// bp rename carries the agent over in the p2p expose lists of the config.
func TestRenameCarriesP2PExposeEntries(t *testing.T) {
	a, _ := scopeApp(t)
	a.config.StateDir = t.TempDir()
	a.config.Path = filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(a.config.Path, []byte(`{"p2p": {"peers": {"laptop": {"id": "x", "expose": ["worktrack", "blueprint"]}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var lines []string
	report := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	a.renameExposed("worktrack", "cfv-worktrack", true, report)
	if len(lines) != 1 || !strings.Contains(lines[0], "p2p.peers.laptop.expose: worktrack -> cfv-worktrack") {
		t.Fatalf("dry run report %q", lines)
	}
	a.renameExposed("worktrack", "cfv-worktrack", false, report)
	data, _ := os.ReadFile(a.config.Path)
	if !strings.Contains(string(data), `["cfv-worktrack", "blueprint"]`) {
		t.Fatalf("config after rename: %s", data)
	}
}

// bp msg agent@peer says at once when the peer refused the message.
func TestRemoteSendReportsARefusal(t *testing.T) {
	a := forceApp(t, testOutput(t))
	cfg := p2p.Config{Enabled: true, Peers: map[string]p2p.Peer{"server": {ID: "12D3KooWLRPJAA5o6Z6ATMLBjbQyd3Bw3FsnYv5F7XVcbXoQX1bC"}}}
	c, err := p2p.Enqueue(a.config.StateDir, cfg, "server", "cfv-worktrack", "main", "hi")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.config.StateDir, "p2p", "outbox", c.ID+".json")
	c.Attempts, c.LastError = 1, p2p.Refusal("server", "cfv-worktrack", "target is not exposed to this peer")
	data, _ := json.Marshal(c)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	a.reportFirstP2PAttempt(c.ID)
	got := readTestOutput(t, a.err)
	if !strings.Contains(got, "NOT DELIVERED YET: cfv-worktrack@server refused by server") || !strings.Contains(got, "server does not let this machine reach cfv-worktrack") {
		t.Fatalf("stderr %q", got)
	}
}
