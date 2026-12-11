package safefile

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestPlaceNewLinksAndRefusesExisting(t *testing.T) {
	dir := t.TempDir()
	tmp, path := filepath.Join(dir, ".tmp"), filepath.Join(dir, "key")
	if err := os.WriteFile(tmp, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := PlaceNew(tmp, path); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "one" {
		t.Fatalf("got %q", b)
	}
	if err := os.WriteFile(tmp, []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := PlaceNew(tmp, path); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing path: %v", err)
	}
}

// The Android fallback: rename without replace places a new file and
// refuses an existing one, leaving tmp in place.
func TestRenameNoReplace(t *testing.T) {
	dir := t.TempDir()
	tmp, path := filepath.Join(dir, ".tmp"), filepath.Join(dir, "key")
	if err := os.WriteFile(tmp, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplace(tmp, path); err != nil {
		t.Skipf("no RENAME_NOREPLACE on this filesystem: %v", err)
	}
	if err := os.WriteFile(tmp, []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	err := renameNoReplace(tmp, path)
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing path: %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != "one" {
		t.Fatalf("replaced: %q", b)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("tmp moved on refusal: %v", err)
	}
}

// On Android link() is refused with EACCES; PlaceNew then renames without
// replacing, and still refuses an existing file.
func TestPlaceNewFallsBackWhenLinkIsRefused(t *testing.T) {
	linkFile = func(string, string) error { return &os.LinkError{Op: "link", Err: syscall.EACCES} }
	defer func() { linkFile = os.Link }()
	dir := t.TempDir()
	tmp, path := filepath.Join(dir, ".tmp"), filepath.Join(dir, "key")
	if err := os.WriteFile(tmp, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := PlaceNew(tmp, path); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "one" {
		t.Fatalf("got %q", b)
	}
	if err := os.WriteFile(tmp, []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := PlaceNew(tmp, path); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing path: %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != "one" {
		t.Fatalf("replaced: %q", b)
	}
}
