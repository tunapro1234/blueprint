package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"blueprint/internal/identity"
)

func TestAnswerAuthorityIsInfrastructureOrAnAgentAbove(t *testing.T) {
	bookPath := filepath.Join(t.TempDir(), "agentbook.json")
	content := `{"agents":[{"name":"main","folder":"/w"},` +
		`{"name":"lead","folder":"/w/lead","parent":"main"},` +
		`{"name":"worker","folder":"/w/a","parent":"lead"},` +
		`{"name":"other","folder":"/w/b","parent":"main"}]}`
	if err := os.WriteFile(bookPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	a := forceApp(t, testOutput(t))
	a.config.Agentbooks = []string{bookPath}
	for _, tc := range []struct {
		name string
		who  identity.Identity
		ok   bool
	}{
		{"root", identity.Identity{Label: "main", Certain: true, Source: "tmux"}, true},
		{"parent", identity.Identity{Label: "lead", Certain: true, Source: "tmux"}, true},
		{"parent, not verified", identity.Identity{Label: "lead", Source: "declared"}, false},
		{"sibling branch", identity.Identity{Label: "other", Certain: true, Source: "tmux"}, false},
		{"the agent itself", identity.Identity{Label: "worker", Certain: true, Source: "tmux"}, false},
		{"bp daemon child", identity.Identity{Label: "bp", Certain: true, Source: "bp-daemon-child"}, true},
	} {
		err := a.answerAuthority(tc.who, "worker")
		if (err == nil) != tc.ok {
			t.Errorf("%s: err=%v, want allowed=%v", tc.name, err, tc.ok)
		}
	}
}

func TestAnswerUsage(t *testing.T) {
	a := forceApp(t, testOutput(t))
	for _, args := range [][]string{nil, {"--help"}, {"a", "b", "c"}} {
		if err := a.answer(args); err == nil || !strings.Contains(err.Error(), "usage: bp answer") {
			t.Errorf("answer %v: %v", args, err)
		}
	}
}
