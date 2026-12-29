package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"blueprint/internal/book"
	bpconfig "blueprint/internal/config"
	bptmux "blueprint/internal/tmux"
)

func TestCodexPolicyDefaultsUnflaggedOpenToClaude(t *testing.T) {
	dir := t.TempDir()
	bookPath := openTestBook(t, dir, "closed")
	tmux, _, _ := openTestTmux(t, bookPath, "bypass permissions", false)
	a := openTestApp(t, bookPath, tmux)
	a.config.Codex = &bpconfig.CodexConfig{Disabled: true}

	// Without the policy this is the fresh-Codex --no-prompt refusal.
	if err := a.open([]string{"ghost", dir, "--no-prompt"}); err != nil {
		t.Fatalf("unflagged open under codex.disabled failed: %v", err)
	}
	fleet, err := book.LoadFleet([]string{bookPath})
	if err != nil {
		t.Fatal(err)
	}
	if launch := fleet.Agents["ghost"].Launch; launch == nil || launch.Codex || launch.Hermes || launch.OpenCode {
		t.Fatalf("launch = %+v, want a Claude launch", launch)
	}
}

func TestCodexPolicyRefusesExplicitCodexBeforeAnyTmuxCall(t *testing.T) {
	dir := t.TempDir()
	bookPath := openTestBook(t, dir, "closed")
	tmux, calls, marker := issueTmux(t, "› Ask Codex to do anything\n", false)
	a := issueApp(t, bookPath, filepath.Join(t.TempDir(), "state"), tmux)
	a.config.Codex = &bpconfig.CodexConfig{Disabled: true}

	for _, args := range [][]string{
		{"ghost", dir, "--codex"},
		{"ghost", dir, "--remote", "unix://"},
	} {
		err := a.open(args)
		if err == nil || !strings.Contains(err.Error(), "codex.disabled") || !strings.Contains(err.Error(), "--allow-codex") {
			t.Fatalf("open %v error=%v, want the codex.disabled refusal", args, err)
		}
	}
	if data, err := os.ReadFile(calls); err == nil && len(data) > 0 {
		t.Fatalf("refused open called tmux: %s", data)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("refused open created a tmux session: %v", err)
	}
	if got := bookStatus(t, bookPath, "ghost"); got != "closed" {
		t.Fatalf("refused open changed agentbook status to %q", got)
	}
}

func TestCodexPolicyRefusesRecordedCodexLaunchUnlessAllowed(t *testing.T) {
	const id = "01a0715e-a5c0-7171-adf3-c95343ce6d5b"
	dir := t.TempDir()
	writeCodexNoPromptResume(t, dir, id)
	bookPath := filepath.Join(dir, "agentbook.json")
	t.Setenv("AGENTBOOK", "")
	content := fmt.Sprintf("{\"agents\":[{\"name\":\"server-main\",\"folder\":\"%s\"},"+
		"{\"name\":\"ghost\",\"folder\":\"%s\",\"parent\":\"server-main\",\"status\":\"closed\","+
		"\"launch\":{\"codex\":true,\"resume\":true,\"resumeId\":\"%s\"}}]}\n", dir, dir, id)
	if err := os.WriteFile(bookPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	tmux, _, _ := openTestTmux(t, bookPath, "› Ask Codex to do anything", false)
	a := openTestApp(t, bookPath, tmux)
	a.config.Codex = &bpconfig.CodexConfig{Disabled: true}

	if err := a.open([]string{"ghost", dir, "--no-prompt"}); err == nil || !strings.Contains(err.Error(), "codex.disabled") {
		t.Fatalf("reopen of a recorded Codex launch error=%v, want the codex.disabled refusal", err)
	}
	if err := a.open([]string{"ghost", dir, "--no-prompt", "--allow-codex"}); err != nil {
		t.Fatalf("reopen with --allow-codex failed: %v", err)
	}
}

func TestCodexPolicyRefusesBpRunCodex(t *testing.T) {
	a := &app{config: bpconfig.Config{Codex: &bpconfig.CodexConfig{Disabled: true}}, out: testOutput(t), err: testOutput(t)}
	err := a.localRun([]string{"--name", "work", "codex"})
	if err == nil || !strings.Contains(err.Error(), "bp run codex") || !strings.Contains(err.Error(), "--allow-codex") {
		t.Fatalf("bp run codex error=%v, want the codex.disabled refusal", err)
	}
}

func TestDoctorListsRecordedCodexLaunchesUnderPolicy(t *testing.T) {
	fleet := book.Fleet{Agents: map[string]book.Agent{
		"old":    {Name: "old", Launch: &bptmux.OpenOptions{Codex: true}},
		"worker": {Name: "worker", Launch: &bptmux.OpenOptions{}},
	}}
	if _, ok := doctorCodexPolicyCheck(bpconfig.Config{}, fleet, ""); ok {
		t.Fatal("check reported without codex.disabled")
	}
	cfg := bpconfig.Config{Codex: &bpconfig.CodexConfig{Disabled: true}}
	check, ok := doctorCodexPolicyCheck(cfg, fleet, "")
	if !ok || !check.Warning || len(check.Related) != 1 || check.Related[0] != "old" {
		t.Fatalf("check = %+v, %v; want a warning naming only old", check, ok)
	}
	if _, ok := doctorCodexPolicyCheck(cfg, fleet, "worker"); ok {
		t.Fatal("check reported for a selected Claude agent")
	}
}

func TestDefaultHarnessOpensConfiguredHarnessWhenUnflagged(t *testing.T) {
	t.Setenv("BP_AGY_BASE_HOME", "")
	t.Setenv("HOME", t.TempDir())
	cases := []struct {
		harness string
		pane    string
		paneCmd string
		check   func(*bptmux.OpenOptions) bool
	}{
		{
			harness: "agy",
			pane:    "Antigravity\n> \nauto · Gemini Neon",
			paneCmd: "agy",
			check:   func(l *bptmux.OpenOptions) bool { return l != nil && l.Agy && !l.Codex && !l.Hermes && !l.OpenCode },
		},
		{
			harness: "claude",
			pane:    "bypass permissions",
			paneCmd: "claude",
			check:   func(l *bptmux.OpenOptions) bool { return l != nil && l.IsClaude() },
		},
		{
			harness: "opencode",
			pane:    "Ask anything...  OpenCode\ntab agents  ctrl+p commands",
			paneCmd: "opencode",
			check:   func(l *bptmux.OpenOptions) bool { return l != nil && l.OpenCode && !l.Codex && !l.Agy && !l.Hermes },
		},
		{
			harness: "hermes",
			pane:    "Hermes Agent\n❯ Ask anything, or type / for commands…",
			paneCmd: "python",
			check:   func(l *bptmux.OpenOptions) bool { return l != nil && l.Hermes && !l.Codex && !l.Agy && !l.OpenCode },
		},
	}
	for _, tc := range cases {
		t.Run(tc.harness, func(t *testing.T) {
			dir := t.TempDir()
			bookPath := openTestBook(t, dir, "closed")
			tmux := openTestTmuxWithCmd(t, tc.pane, tc.paneCmd)
			a := openTestApp(t, bookPath, tmux)
			a.config.DefaultHarness = tc.harness

			if err := a.open([]string{"ghost", dir, "--no-prompt"}); err != nil {
				t.Fatalf("unflagged open with defaultHarness=%s failed: %v", tc.harness, err)
			}
			fleet, err := book.LoadFleet([]string{bookPath})
			if err != nil {
				t.Fatal(err)
			}
			if !tc.check(fleet.Agents["ghost"].Launch) {
				t.Fatalf("launch = %+v, want harness %s", fleet.Agents["ghost"].Launch, tc.harness)
			}
		})
	}
}

func TestDefaultHarnessRespectsExplicitFlagStoredLaunchAndCodexPolicy(t *testing.T) {
	t.Setenv("BP_AGY_BASE_HOME", "")
	t.Setenv("HOME", t.TempDir())

	// 1. Explicit --claude overrides defaultHarness: agy.
	dir := t.TempDir()
	bookPath := openTestBook(t, dir, "closed")
	tmux, _, _ := openTestTmux(t, bookPath, "bypass permissions", false)
	a := openTestApp(t, bookPath, tmux)
	a.config.DefaultHarness = "agy"
	if err := a.open([]string{"ghost", dir, "--claude", "--no-prompt"}); err != nil {
		t.Fatalf("explicit --claude failed: %v", err)
	}
	fleet, err := book.LoadFleet([]string{bookPath})
	if err != nil {
		t.Fatal(err)
	}
	if launch := fleet.Agents["ghost"].Launch; launch == nil || !launch.IsClaude() {
		t.Fatalf("explicit --claude launch = %+v, want Claude", launch)
	}

	// 2. Reopening a registered agent with a stored Claude launch keeps Claude even when defaultHarness: agy.
	if err := a.open([]string{"ghost", dir, "--no-prompt"}); err != nil {
		t.Fatalf("reopen stored Claude launch failed: %v", err)
	}
	fleet, err = book.LoadFleet([]string{bookPath})
	if err != nil {
		t.Fatal(err)
	}
	if launch := fleet.Agents["ghost"].Launch; launch == nil || !launch.IsClaude() {
		t.Fatalf("reopened launch = %+v, want preserved Claude", launch)
	}

	// 3. defaultHarness: agy works when codex.disabled is also set.
	dir2 := t.TempDir()
	bookPath2 := openTestBook(t, dir2, "closed")
	a2 := openTestApp(t, bookPath2, openTestTmuxWithCmd(t, "Antigravity\n> \nauto · Gemini Neon", "agy"))
	a2.config.DefaultHarness = "agy"
	a2.config.Codex = &bpconfig.CodexConfig{Disabled: true}
	if err := a2.open([]string{"ghost", dir2, "--no-prompt"}); err != nil {
		t.Fatalf("defaultHarness=agy under codex.disabled failed: %v", err)
	}
	fleet2, err := book.LoadFleet([]string{bookPath2})
	if err != nil {
		t.Fatal(err)
	}
	if launch := fleet2.Agents["ghost"].Launch; launch == nil || !launch.Agy {
		t.Fatalf("launch = %+v, want agy", launch)
	}

	// 4. Explicit defaultHarness: codex under codex.disabled is refused without --allow-codex.
	dir3 := t.TempDir()
	bookPath3 := openTestBook(t, dir3, "closed")
	a3 := openTestApp(t, bookPath3, tmux)
	a3.config.DefaultHarness = "codex"
	a3.config.Codex = &bpconfig.CodexConfig{Disabled: true}
	if err := a3.open([]string{"ghost", dir3}); err == nil || !strings.Contains(err.Error(), "codex.disabled") {
		t.Fatalf("defaultHarness=codex under codex.disabled error = %v, want refusal", err)
	}
}

func openTestTmuxWithCmd(t *testing.T, captureText, paneCmd string) *bptmux.Client {
	t.Helper()
	captureFile := filepath.Join(t.TempDir(), "capture.txt")
	if err := os.WriteFile(captureFile, []byte(captureText+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "tmux")
	body := fmt.Sprintf(`#!/bin/sh
case "$1" in
  has-session) exit 1 ;;
  new-session) exit 0 ;;
  set-option|set-hook|bind-key|select-pane|send-keys|load-buffer|paste-buffer|delete-buffer|kill-session) exit 0 ;;
  display-message)
    case "$*" in
      *pane_current_command*) printf '%%s\n' %q ;;
      *pane_pid*) printf '999999\n' ;;
      *) printf '1\n' ;;
    esac
    exit 0 ;;
  list-panes) printf '%%s 999999\n' %q; exit 0 ;;
  capture-pane) cat %q; exit 0 ;;
esac
exit 0
`, paneCmd, paneCmd, captureFile)
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return &bptmux.Client{Bin: script, Sleep: func(time.Duration) {}, Now: time.Now}
}
