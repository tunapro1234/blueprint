package main

import (
	"strings"
	"testing"
	"time"

	"blueprint/internal/alias"
	"blueprint/internal/book"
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
