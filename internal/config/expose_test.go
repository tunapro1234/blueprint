package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenameExposedEditsOnlyTheExposeEntries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	original := `{
  "note": "worktrack stays here",
  "delivery": {"batchTargets": ["worktrack"]},
  "p2p": {
    "enabled": true,
    "peers": {
      "laptop": {"id": "x", "expose": ["blueprint",   "worktrack"], "allowHop": true},
      "aws":    {"id": "y", "expose": ["server-main"]},
      "odd":    {"id": "z", "expose": null}
    }
  }
}
`
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	peers, err := RenameExposed(path, "worktrack", "cfv-worktrack", true)
	if err != nil || len(peers) != 1 || peers[0] != "laptop" {
		t.Fatalf("dry run %v %v", peers, err)
	}
	if data, _ := os.ReadFile(path); string(data) != original {
		t.Fatal("dry run wrote the file")
	}
	peers, err = RenameExposed(path, "worktrack", "cfv-worktrack", false)
	if err != nil || len(peers) != 1 {
		t.Fatalf("rename %v %v", peers, err)
	}
	data, _ := os.ReadFile(path)
	want := strings.Replace(original, `"blueprint",   "worktrack"`, `"blueprint",   "cfv-worktrack"`, 1)
	if string(data) != want {
		t.Fatalf("edited text:\n%s", data)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", info.Mode())
	}
	if peers, err := RenameExposed(path, "nobody", "x", false); err != nil || len(peers) != 0 {
		t.Fatalf("no match %v %v", peers, err)
	}
}

func TestRenameExposedLeavesAConfigWithoutP2PAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"p2p": null, "x": [1, {"p2p": 2}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if peers, err := RenameExposed(path, "a", "b", false); err != nil || len(peers) != 0 {
		t.Fatalf("%v %v", peers, err)
	}
	if err := os.WriteFile(path, []byte(`{"p2p": {"peers": {"l": {"expose": [["a"]]}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RenameExposed(path, "a", "b", false); err == nil {
		t.Fatal("a nested expose entry was accepted")
	}
}

func TestRenameExposedAsksForAHandEditOfYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("p2p:\n  peers:\n    laptop:\n      expose: [worktrack]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	peers, err := RenameExposed(path, "worktrack", "cfv-worktrack", false)
	if err == nil || len(peers) != 1 || !strings.Contains(err.Error(), "by hand") {
		t.Fatalf("%v %v", peers, err)
	}
}

func TestRenameExposedCarriesTreeEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"p2p": {"peers": {"l": {"expose": ["tree:server-cfv", "server-cfv-x", "cfv-*"]}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	peers, err := RenameExposed(path, "server-cfv", "cfv-main", false)
	if err != nil || len(peers) != 1 {
		t.Fatalf("%v %v", peers, err)
	}
	data, _ := os.ReadFile(path)
	if string(data) != `{"p2p": {"peers": {"l": {"expose": ["tree:cfv-main", "server-cfv-x", "cfv-*"]}}}}` {
		t.Fatalf("%s", data)
	}
}
