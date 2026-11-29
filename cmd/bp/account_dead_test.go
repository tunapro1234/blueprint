package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccountCLIShowsDeadActiveLogin(t *testing.T) {
	e := newAccountEnv(t)
	a := e.app(5)
	for _, n := range []int{1, 2} {
		e.login(n)
		if out, code := e.run(a, "add"); code != 0 {
			t.Fatalf("add %d: %s", n, out)
		}
		e.api.set(n, 10, 10)
	}
	if out, _ := e.run(a, "status"); strings.Contains(out, "ACTIVE ACCOUNT LOGIN IS DEAD") {
		t.Fatalf("healthy login shown dead:\n%s", out)
	}
	// Claude Code clears the live tokens after a rejected refresh.
	cleared := `{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0}}`
	if err := os.WriteFile(filepath.Join(e.configDir, ".credentials.json"), []byte(cleared), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"status", "list"} {
		out, code := e.run(a, command)
		if code != 0 || strings.Count(out, "ACTIVE ACCOUNT LOGIN IS DEAD: slot 2 user2@example.com") != 1 || !strings.Contains(out, "bp account add --slot 2") {
			t.Fatalf("%s (exit %d):\n%s", command, code, out)
		}
	}
	if check, ok := doctorClaudeAccountCheck(a.config); !ok || check.OK || !strings.HasPrefix(check.Detail, "ACTIVE ACCOUNT LOGIN IS DEAD") {
		t.Fatalf("doctor: %+v %v", check, ok)
	}
	out, code := e.run(a, "auto", "--once", "--dry-run")
	if code != 0 || !strings.Contains(out, "would switch from slot 2 (login dead: login-cleared) to slot 1") ||
		!strings.Contains(out, "would alert: slot 2 (active) login is dead (login-cleared)") {
		t.Fatalf("dry run (exit %d):\n%s", code, out)
	}
	if !strings.Contains(readFile(t, filepath.Join(e.configDir, ".credentials.json")), `"refreshToken":""`) {
		t.Fatal("dry run changed the live login")
	}
	out, code = e.run(a, "auto", "--once")
	if code != 0 || !strings.Contains(out, "slot 2 keeps its stored login") || !strings.Contains(out, "switched from slot 2 (login dead: login-cleared) to slot 1") {
		t.Fatalf("auto (exit %d):\n%s", code, out)
	}
	if !e.liveAccessIs(1) {
		t.Fatal("slot 1 not installed")
	}
	if check, ok := doctorClaudeAccountCheck(a.config); !ok || !check.OK || !strings.Contains(check.Detail, "slot 1 active") {
		t.Fatalf("doctor after the switch: %+v %v", check, ok)
	}
	if strings.Contains(e.transcript.String(), accountSecret) {
		t.Fatalf("token value in output:\n%s", e.transcript.String())
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
