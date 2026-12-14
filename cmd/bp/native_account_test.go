package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	bpconfig "blueprint/internal/config"
)

func TestNativeAccountCLI(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home ' special")
	code := filepath.Join(home, "custom-code")
	if err := os.MkdirAll(code, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", code)
	t.Setenv("BP_CODEX_BASE_HOME", "")
	t.Setenv("BP_AGY_BASE_HOME", "")
	t.Setenv("PATH", home+":"+os.Getenv("PATH"))
	for _, cli := range []string{"agy", "codex"} {
		script := `#!/bin/sh
set -eu
test "$1" = login
case "$0" in
  */agy) dir=$HOME; status=--status; flow=--no-browser ;;
  */codex) dir=$CODEX_HOME; status=status; flow=--device-auth ;;
esac
if [ "${2:-}" = "$status" ]; then
    echo SECRETTOKEN
    echo SECRETTOKEN >&2
    test -f "$dir/ok"
    exit
fi
test "$2" = "$flow"
touch "$dir/ok"
`
		if err := os.WriteFile(filepath.Join(home, cli), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	e := &accountEnv{t: t}
	a := &app{ctx: context.Background(), config: bpconfig.Config{StateDir: filepath.Join(home, "state")}}
	run := func(want int, args ...string) string {
		t.Helper()
		out, code := e.run(a, args...)
		if strings.Contains(out, "SECRETTOKEN") {
			t.Fatal("native status leaked into bp output")
		}
		if code != want {
			t.Fatalf("%v exit=%d: %s", args, code, out)
		}
		return out
	}
	for _, cli := range []string{"agy", "codex"} {
		p, err := a.nativeProfiles(cli)
		if err != nil {
			t.Fatal(err)
		}
		if cli == "agy" && p.base != home || cli == "codex" && p.base != code {
			t.Fatal("wrong native home")
		}
		want := func(n int) {
			t.Helper()
			got, err := p.current()
			if err != nil || got != n {
				t.Fatalf("current=%d want %d err=%v", got, n, err)
			}
		}
		want(1)
		run(0, cli, "add", "2")
		run(1, cli, "switch", "2")
		want(1)
		flow := "--no-browser"
		if cli == "codex" {
			flow = "--device-auth"
		}
		run(0, cli, "login", "2", flow)
		run(0, cli, "switch", "2", "--dry-run")
		want(1)
		run(0, cli, "switch", "2")
		want(2)
		run(1, cli, "switch", "default")
		want(2)
		var rows []nativeAccountRow
		if err := json.Unmarshal([]byte(run(0, cli, "list", "--json")), &rows); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].Status != "signed-out" || rows[1] != (nativeAccountRow{2, true, "signed-in"}) {
			t.Fatalf("unexpected list %+v", rows)
		}
		if n, err := p.resolve("", 1, false); err != nil || n != 1 {
			t.Fatal("lost resume pin")
		}
		if _, err := p.resolve("2", 1, false); err == nil {
			t.Fatal("cross-profile resume")
		}
		if _, err := p.resolve("", 0, true); err == nil {
			t.Fatal("local profile applied to remote")
		}
		restore, err := p.enter(2, "/tmp/test")
		if err != nil {
			t.Fatal(err)
		}
		nested, err := a.nativeProfiles(cli)
		restore()
		if err != nil || nested.base != p.base {
			t.Fatal("nested bp lost slot 1")
		}
		for _, bad := range []string{"-1", "0", "02", "../2", "3", "+2"} {
			run(1, cli, "switch", bad)
		}
		if err := os.Symlink(p.home(2), p.home(3)); err != nil {
			t.Fatal(err)
		}
		run(1, cli, "login", "3", flow)
		run(1, cli, "switch", "3")
		want(2)
		run(0, cli, "login", "1", flow)
		run(0, cli, "switch", "default")
		want(1)
		if err := os.WriteFile(filepath.Join(p.dir, "current"), []byte("oops"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := p.resolve("", 0, false); err == nil {
			t.Fatal("corrupt selection silently used default")
		}
		run(0, cli, "switch", "1")
		want(1)
	}
}
