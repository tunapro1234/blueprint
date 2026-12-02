package tokens

import (
	"os"
	"os/user"
	"path/filepath"
	"testing"
	"time"
)

// Transcripts under the projects root of a user an agent is launched as
// (bp open --user) are counted with bp's own; such a root that cannot be
// read is skipped, not fatal.
func TestCollectCountsAgentUserRoots(t *testing.T) {
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, istanbul)
	config := testConfig(t, now)
	other := filepath.Join(t.TempDir(), "area", ".claude", "projects")
	config.ClaudeUserRoots = []string{other, filepath.Join(t.TempDir(), "missing")}
	ts := "2026-07-26T08:00:00Z"
	writeLines(t, filepath.Join(config.ClaudeRoot, "-srv-own", "own.jsonl"),
		claudeUser("u1", "", "p1", ts, "own prompt", false),
		claudeAssistant("a1", "u1", "request-own", ts, 11))
	writeLines(t, filepath.Join(other, "-srv-area", "area.jsonl"),
		claudeUser("u2", "", "p2", ts, "area prompt", false),
		claudeAssistant("a2", "u2", "request-area", ts, 12))
	stats, err := Collect(config)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Added != 2 || stats.Files != 2 {
		t.Fatalf("stats %+v, want both users' rows", stats)
	}
	if os.Geteuid() == 0 {
		return // root reads any mode
	}
	os.Chmod(filepath.Dir(other), 0)
	defer os.Chmod(filepath.Dir(other), 0o755)
	if _, err := Collect(config); err != nil {
		t.Fatalf("an unreadable user root failed the scan: %v", err)
	}
}

// The roots come from the agentbooks' --user launches, without bp's own and
// without repeats.
func TestClaudeUserRootsFromAgentbooks(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Skip("no current user")
	}
	path := filepath.Join(t.TempDir(), "agentbook.json")
	os.WriteFile(path, []byte(`{"agents":[
		{"name":"a","folder":"/w","launch":{"user":"`+me.Username+`"}},
		{"name":"b","folder":"/w","launch":{"user":"`+me.Username+`"}},
		{"name":"c","folder":"/w"}]}`), 0o644)
	if roots := claudeUserRoots([]string{path}, "/own/projects"); len(roots) != 1 || roots[0] == "" {
		t.Fatalf("roots %q", roots)
	}
	own := claudeUserRoots([]string{path}, "/own/projects")[0]
	if roots := claudeUserRoots([]string{path}, own); len(roots) != 0 {
		t.Fatalf("own root repeated: %q", roots)
	}
}
