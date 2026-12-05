package p2p

import (
	"context"
	"strings"
	"testing"
	"time"
)

// After a rename, the alias bp alias keeps works on both sides: an expose
// entry still naming the old agent covers the new name, and a peer still
// writing the old name reaches the new agent.
func TestExposeFollowsRenameAlias(t *testing.T) {
	a, b := pair(t)
	b.Config.Peers["a"] = Peer{ID: a.Host.ID().String(), Expose: []string{"worktrack"}}
	call := func(id, to string) response {
		t.Helper()
		r, err := a.call(context.Background(), b.Host.ID(), MessageProtocol, request{ID: id, To: to, From: "sender?", Text: "hi"})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := call("p00000000000000000000000000000001", "cfv-worktrack"); r.Error != notExposedError {
		t.Fatalf("without an alias the new name is not exposed: %+v", r)
	}
	b.Aliases = func() map[string]string { return map[string]string{"worktrack": "cfv-worktrack"} }
	if r := call("p00000000000000000000000000000002", "cfv-worktrack"); r.Error != "" || r.State != "accepted" {
		t.Fatalf("new name through an old expose entry: %+v", r)
	}
	if r := call("p00000000000000000000000000000003", "worktrack"); r.Error != "" || r.State != "accepted" {
		t.Fatalf("old name: %+v", r)
	}
	if r := call("p00000000000000000000000000000004", "other"); r.Error != notExposedError {
		t.Fatalf("an alias must not open other agents: %+v", r)
	}
	records, err := b.Queue.List()
	if err != nil || len(records) != 2 {
		t.Fatalf("records %v %v", records, err)
	}
	for _, m := range records {
		if m.To != "cfv-worktrack" {
			t.Fatalf("queued for %q, want the renamed agent", m.To)
		}
	}
	// The other direction: the list names the new agent, the peer the old.
	b.Config.Peers["a"] = Peer{ID: a.Host.ID().String(), Expose: []string{"cfv-worktrack"}}
	if r := call("p00000000000000000000000000000005", "worktrack"); r.Error != "" {
		t.Fatalf("old name with the new one exposed: %+v", r)
	}
}

// The sender keeps a refusal apart from a failed connection and says what
// the other side's owner must do.
func TestSenderSeesRefusalByThePeer(t *testing.T) {
	a, b := pair(t)
	c, err := Enqueue(a.Root, a.Config, "b", "hidden", "alice", "one")
	if err != nil {
		t.Fatal(err)
	}
	if err = a.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	c, _ = ReadChannel(a.Root, c.ID)
	if c.State != "outgoing" || !Refused(c.LastError) || !strings.Contains(c.LastError, "refused by b: target is not exposed") ||
		!strings.Contains(c.LastError, "add hidden to the expose list") {
		t.Fatalf("refusal: %+v", c)
	}
	// Exposing it on the other side lets the retry through.
	b.Config.Peers["a"] = Peer{ID: a.Host.ID().String(), Expose: []string{"hidden"}}
	c.NextTry = time.Time{}
	if err = atomicJSON(channelPath(a.Root, c.ID), c); err != nil {
		t.Fatal(err)
	}
	if err = a.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c, _ = ReadChannel(a.Root, c.ID); c.State != "accepted" || c.LastError != "" {
		t.Fatalf("after exposing: %+v", c)
	}
	if Refused("dial backoff") {
		t.Fatal("a connection error is not a refusal")
	}
}

func TestReloadAppliesPeersAndRefusesTheRest(t *testing.T) {
	a, b := pair(t)
	next := a.cfg()
	next.Peers = map[string]Peer{"b": {ID: b.Host.ID().String(), Expose: []string{"x"}}}
	if err := a.Reload(next); err != nil {
		t.Fatal(err)
	}
	if got := a.cfg().Peers["b"].Expose; len(got) != 1 || got[0] != "x" {
		t.Fatalf("expose after reload %v", got)
	}
	record, err := ReadRunningConfig(a.Root)
	if err != nil || record.Fingerprint != ConfigFingerprint(&next) {
		t.Fatalf("running record not updated: %+v %v", record, err)
	}
	moved := next
	moved.Listen = []string{"/ip4/127.0.0.1/tcp/1"}
	moved.Relay = true
	err = a.Reload(moved)
	if err == nil || !strings.Contains(err.Error(), "p2p.listen, p2p.relay changed") {
		t.Fatalf("listen change: %v", err)
	}
	if a.cfg().Relay {
		t.Fatal("a refused reload changed the config")
	}
	bad := next
	bad.Peers = map[string]Peer{"b": {ID: "nope"}}
	if err := a.Reload(bad); err == nil {
		t.Fatal("an invalid config was applied")
	}
}
