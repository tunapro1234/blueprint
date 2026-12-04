package alias

import (
	"testing"
	"time"
)

func TestSetResolveExpireRemove(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	if err := Set(dir, Alias{Old: "server-x", New: "x-main", Until: now.Add(time.Hour), Created: now}, now); err != nil {
		t.Fatal(err)
	}
	if a, ok, err := Resolve(dir, "server-x", now); err != nil || !ok || a.New != "x-main" {
		t.Fatalf("resolve %+v %v %v", a, ok, err)
	}
	if _, ok, _ := Resolve(dir, "server-x", now.Add(time.Hour)); ok {
		t.Fatal("an ended alias resolved")
	}
	if err := Set(dir, Alias{Old: "x-main", New: "y", Until: now.Add(time.Hour)}, now); err == nil {
		t.Fatal("an alias of an alias target was accepted")
	}
	// Setting another alias after the first ended drops the ended one.
	later := now.Add(2 * time.Hour)
	if err := Set(dir, Alias{Old: "a", New: "b", Until: later.Add(time.Hour)}, later); err != nil {
		t.Fatal(err)
	}
	if list, _ := Load(dir); len(list) != 1 || list[0].Old != "a" {
		t.Fatalf("stored %+v", list)
	}
	if found, err := Remove(dir, "a"); err != nil || !found {
		t.Fatalf("remove %v %v", found, err)
	}
	if list, _ := Load(dir); len(list) != 0 {
		t.Fatalf("left %+v", list)
	}
}

func TestParseLife(t *testing.T) {
	for text, want := range map[string]time.Duration{"14d": 14 * 24 * time.Hour, "36h": 36 * time.Hour} {
		if got, err := ParseLife(text); err != nil || got != want {
			t.Fatalf("%s: %v %v", text, got, err)
		}
	}
	for _, text := range []string{"0d", "-1h", "91d", "soon"} {
		if _, err := ParseLife(text); err == nil {
			t.Fatalf("%s accepted", text)
		}
	}
}
