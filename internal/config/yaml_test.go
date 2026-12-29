package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func yamlConfig(t *testing.T, name, data string) (Config, error) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("BP_HOME", home)
	if err := os.WriteFile(filepath.Join(home, name), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return Load()
}

func TestLocalObservationYAMLDefaultsAndOverrides(t *testing.T) {
	c, err := yamlConfig(t, "config.yaml", "{}")
	if err != nil || !c.LocalObservation || !c.LocalMouse || c.Bar.Context != "used" {
		t.Fatal(c, err)
	}
	c, err = yamlConfig(t, "config.yaml", "localObservation: false\nlocalMouse: false\nstateDir: custom-metrics\nbar:\n  context: used\n")
	if err != nil || c.LocalObservation || c.LocalMouse || c.Bar.Context != "used" || c.StateDir != filepath.Join(c.Home, "custom-metrics") {
		t.Fatal(c, err)
	}
	if _, err = yamlConfig(t, "config.yaml", "bar:\n  context: imaginary\n"); err == nil {
		t.Fatal("invalid context display accepted")
	}
	if defaults("/srv/blueprint", true).Bar.Context != "used" {
		t.Fatal("changed server bar default")
	}
}

func TestLifecycleYAMLDefaultsAndOptOut(t *testing.T) {
	c, err := yamlConfig(t, "config.yaml", "{}")
	if err != nil || !c.Lifecycle.EphemeralDefault || !c.Lifecycle.ArchiveOnClose {
		t.Fatalf("defaults=%+v err=%v", c.Lifecycle, err)
	}
	c, err = yamlConfig(t, "config.yaml", "lifecycle:\n  ephemeralDefault: false\n  archiveOnClose: false\n")
	if err != nil || c.Lifecycle.EphemeralDefault || c.Lifecycle.ArchiveOnClose {
		t.Fatalf("opt-out=%+v err=%v", c.Lifecycle, err)
	}
	if _, err := yamlConfig(t, "config.yaml", "lifecycle:\n  ephemeralDefalt: false\n"); err == nil {
		t.Fatal("unknown lifecycle key was accepted")
	}
}

func TestWindowsResetColorDefaultsAndValidatesOverrides(t *testing.T) {
	c, err := yamlConfig(t, "config.yaml", "{}")
	if err != nil || c.Windows.ResetColor != "white" {
		t.Fatalf("default reset color=%q err=%v", c.Windows.ResetColor, err)
	}
	c, err = yamlConfig(t, "config.yaml", "windows:\n  resetColor: 245\n")
	if err != nil || c.Windows.ResetColor != "245" {
		t.Fatalf("configured reset color=%q err=%v", c.Windows.ResetColor, err)
	}
	if _, err := yamlConfig(t, "config.yaml", "windows:\n  resetColor: not-a-color\n"); err == nil {
		t.Fatal("invalid reset color was accepted")
	}
}

func TestCLIUpdateCommandsDefaultAndOverride(t *testing.T) {
	c, err := yamlConfig(t, "config.yaml", "{}")
	if err != nil || !reflect.DeepEqual(c.CLIUpdates["codex"], []string{"npm", "install", "-g", "@openai/codex@latest"}) || !reflect.DeepEqual(c.CLIUpdates["claude"], []string{"claude", "update"}) {
		t.Fatalf("default CLI updates=%v, err=%v", c.CLIUpdates, err)
	}
	c, err = yamlConfig(t, "config.yaml", "cliUpdates:\n  codex: [/opt/npm, install, codex]\n")
	if err != nil || !reflect.DeepEqual(c.CLIUpdates["codex"], []string{"/opt/npm", "install", "codex"}) || !reflect.DeepEqual(c.CLIUpdates["claude"], []string{"claude", "update"}) {
		t.Fatalf("overridden CLI updates=%v, err=%v", c.CLIUpdates, err)
	}
	c, err = yamlConfig(t, "config.yaml", "cliUpdates:\n  codex: []\n")
	if err != nil || len(c.CLIUpdates["codex"]) != 0 || len(c.CLIUpdates["claude"]) == 0 {
		t.Fatalf("explicitly disabled CLI update=%v, err=%v", c.CLIUpdates, err)
	}
}

func TestYAMLConfigPathsAndDisabledValues(t *testing.T) {
	c, err := yamlConfig(t, "config.yaml", `# portable paths
agentbooks: [agents/book.json]
stateDir: state-custom
msgqRoot: queues
usageHistory: ~/usage.jsonl
waBridge: false
bar:
  widgets: []
codex:
  sockets: [sockets/codex.sock]
  disabled: true
ntfy:
  url: https://example.com
  topic: bp
  token: "test-only"
`)
	if err != nil {
		t.Fatal(err)
	}
	user, _ := os.UserHomeDir()
	if c.StateDir != filepath.Join(c.Home, "state-custom") || c.MsgqRoot != filepath.Join(c.Home, "queues") || c.UsageHistory != filepath.Join(user, "usage.jsonl") || c.WABridge || len(c.Bar.Widgets) != 0 {
		t.Fatal("paths or explicit empty/false lost")
	}
	if !reflect.DeepEqual(c.Agentbooks, []string{filepath.Join(c.Home, "agents/book.json")}) || !reflect.DeepEqual(c.Agentbooks, c.TokenAgentbooks) {
		t.Fatal(c.Agentbooks, c.TokenAgentbooks)
	}
	if c.Codex.Sockets[0] != filepath.Join(c.Home, "sockets/codex.sock") || c.Ntfy.Topic != "bp" || c.Ntfy.Token != "test-only" {
		t.Fatal("nested configuration lost")
	}
	if !c.CodexDisabled() {
		t.Fatal("codex.disabled lost")
	}
}

func TestInvalidYAMLNeverFallsBackToDefaults(t *testing.T) {
	for _, data := range []string{
		"bar: [", "stateDri: state", "bar: {widgtes: [ctx]}", "waBridge: definitely-not-a-bool",
		"stateDir: first\nstateDir: second\n", "bar: {widgets: [typo]}", "bar: {}\n---\nbar: {}\n",
		"fed: {mode: hub, listen: '0.0.0.0:7877', peerName: laptop}",
	} {
		if _, err := yamlConfig(t, "config.yaml", data); err == nil {
			t.Fatalf("invalid config accepted: %q", data)
		}
	}
}

func TestYMLAndJSONCompatibilityAndConflict(t *testing.T) {
	for _, name := range []string{"config.yml", "config.json"} {
		c, err := yamlConfig(t, name, `{"bar":{"widgets":["model","quota"]}}`)
		if err != nil || !reflect.DeepEqual(c.Bar.Widgets, []string{"model", "quota"}) {
			t.Fatal(name, err)
		}
		if filepath.Base(c.Path) != name {
			t.Fatal(c.Path)
		}
		if err := os.WriteFile(filepath.Join(c.Home, "config.yaml"), []byte("bar: {}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "multiple bp configs") {
			t.Fatal(err)
		}
	}
}

func TestInitYAMLCreatesValidPrivateConfigAndPreservesEdits(t *testing.T) {
	home := filepath.Join(t.TempDir(), "bp")
	t.Setenv("BP_HOME", home)
	path, err := InitYAML(home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode())
	}
	edited := []byte("bar:\n  widgets: [model]\n")
	if err := os.WriteFile(path, edited, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := InitYAML(home); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != string(edited) {
		t.Fatal("setup overwrote user settings")
	}
	for _, name := range []string{"config.json", "config.yml"} {
		dir := t.TempDir()
		existing := filepath.Join(dir, name)
		if err := os.WriteFile(existing, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := InitYAML(dir); err != nil || got != existing {
			t.Fatal(got, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "config.yaml")); !os.IsNotExist(err) {
			t.Fatal("existing format shadowed")
		}
	}
}

func TestServerAndLaptopBarDefaultsMatch(t *testing.T) {
	server, laptop := defaults("/srv/blueprint", true), defaults("/tmp/laptop", false)
	if server.Bar.Context != laptop.Bar.Context {
		t.Fatal(server.Bar, laptop.Bar)
	}
	if strings.Join(server.Bar.Widgets, ",") != strings.Join(laptop.Bar.Widgets, ",") {
		t.Fatal(server.Bar, laptop.Bar)
	}
	c, err := yamlConfig(t, "config.yaml", "bar:\n  context: remaining\n")
	if err != nil || c.Bar.Context != "remaining" {
		t.Fatal(c, err)
	}
}

func TestDefaultColorConfig(t *testing.T) {
	for _, value := range []string{"purple", "33", "''"} {
		if _, err := yamlConfig(t, "config.yaml", "bar:\n  defaultColor: "+value+"\n"); err != nil {
			t.Fatal(value, err)
		}
	}
	for _, value := range []string{"256", "blurple", "-1"} {
		if _, err := yamlConfig(t, "config.yaml", "bar:\n  defaultColor: "+value+"\n"); err == nil {
			t.Fatal("accepted", value)
		}
	}
}

func TestClaudeAccountsKeepAliveScopeAndWeekly(t *testing.T) {
	if d := DefaultClaudeAccounts(); d.KeepAliveScope != "all" || d.KeepAliveWeekly {
		t.Fatalf("defaults scope=%q weekly=%t", d.KeepAliveScope, d.KeepAliveWeekly)
	}
	c, err := yamlConfig(t, "config.yaml", "claudeAccounts:\n  keepAlive: true\n")
	if err != nil || c.ClaudeAccounts.KeepAliveScope != "all" || c.ClaudeAccounts.KeepAliveWeekly {
		t.Fatalf("unset=%+v err=%v", c.ClaudeAccounts, err)
	}
	c, err = yamlConfig(t, "config.yaml", "claudeAccounts:\n  keepAliveScope: weekly-active\n  keepAliveWeekly: true\n")
	if err != nil || c.ClaudeAccounts.KeepAliveScope != "weekly-active" || !c.ClaudeAccounts.KeepAliveWeekly || c.ClaudeAccounts.KeepAliveModel != "haiku" {
		t.Fatalf("override=%+v err=%v", c.ClaudeAccounts, err)
	}
	for _, bad := range []string{"weekly", "\"\"", "Weekly-Active", "none"} {
		if _, err := yamlConfig(t, "config.yaml", "claudeAccounts:\n  keepAliveScope: "+bad+"\n"); err == nil || !strings.Contains(err.Error(), "keepAliveScope") {
			t.Fatalf("accepted keepAliveScope %s: %v", bad, err)
		}
	}
	home := t.TempDir()
	t.Setenv("BP_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"claudeAccounts":{"keepAlive":true,"keepAliveScope":"weekly-active","keepAliveWeekly":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	c, err = Load()
	if err != nil || c.ClaudeAccounts.KeepAliveScope != "weekly-active" || !c.ClaudeAccounts.KeepAliveWeekly || c.ClaudeAccounts.Threshold != 90 {
		t.Fatalf("json=%+v err=%v", c.ClaudeAccounts, err)
	}
}

func TestDefaultHarnessYAMLAndJSONValidation(t *testing.T) {
	c, err := yamlConfig(t, "config.yaml", "{}")
	if err != nil || c.DefaultHarness != "" {
		t.Fatalf("default=%q err=%v", c.DefaultHarness, err)
	}
	for _, h := range []string{"agy", "claude", "codex", "opencode", "hermes"} {
		c, err := yamlConfig(t, "config.yaml", "defaultHarness: "+h+"\n")
		if err != nil || c.DefaultHarness != h {
			t.Fatalf("yaml defaultHarness=%q want %q, err=%v", c.DefaultHarness, h, err)
		}
		c, err = yamlConfig(t, "config.json", fmt.Sprintf(`{"defaultHarness":%q}`, h))
		if err != nil || c.DefaultHarness != h {
			t.Fatalf("json defaultHarness=%q want %q, err=%v", c.DefaultHarness, h, err)
		}
	}
	for _, bad := range []string{"Agy", "gemini", "none", "auto"} {
		if _, err := yamlConfig(t, "config.yaml", "defaultHarness: "+bad+"\n"); err == nil || !strings.Contains(err.Error(), "defaultHarness") {
			t.Fatalf("yaml accepted invalid defaultHarness %q: %v", bad, err)
		}
		if _, err := yamlConfig(t, "config.json", fmt.Sprintf(`{"defaultHarness":%q}`, bad)); err == nil || !strings.Contains(err.Error(), "defaultHarness") {
			t.Fatalf("json accepted invalid defaultHarness %q: %v", bad, err)
		}
	}
}

func TestClaudeAccountsDefaultsOverridesAndValidation(t *testing.T) {
	c, err := yamlConfig(t, "config.yaml", "{}")
	if err != nil || !reflect.DeepEqual(c.ClaudeAccounts, DefaultClaudeAccounts()) || c.ClaudeAccounts.AutoSwitch || c.ClaudeAccounts.Threshold != 90 || c.ClaudeAccounts.KeepAlive || c.ClaudeAccounts.KeepAliveModel != "haiku" {
		t.Fatalf("defaults=%+v err=%v", c.ClaudeAccounts, err)
	}
	if !reflect.DeepEqual(defaults("/srv/blueprint", true).ClaudeAccounts, DefaultClaudeAccounts()) {
		t.Fatal("legacy default differs")
	}
	c, err = yamlConfig(t, "config.yaml", "claudeAccounts:\n  autoSwitch: true\n  threshold: 80\n")
	if err != nil || !c.ClaudeAccounts.AutoSwitch || c.ClaudeAccounts.Threshold != 80 || c.ClaudeAccounts.CooldownMinutes != 5 || c.ClaudeAccounts.PollMinutes != 5 {
		t.Fatalf("override=%+v err=%v", c.ClaudeAccounts, err)
	}
	for _, bad := range []string{
		"claudeAccounts:\n  threshold: 0\n",
		"claudeAccounts:\n  threshold: 101\n",
		"claudeAccounts:\n  cooldownMinutes: 0\n",
		"claudeAccounts:\n  pollMinutes: -1\n",
		"claudeAccounts:\n  autoswitch: true\n",
		"claudeAccounts:\n  limits:\n    huseyin: 0\n",
		"claudeAccounts:\n  limits:\n    \"3\": 101\n",
		"claudeAccounts:\n  limits:\n    \" \": 40\n",
		"claudeAccounts:\n  keepAliveModel: \"\"\n",
		"claudeAccounts:\n  keepAliveModel: --bare\n",
		"claudeAccounts:\n  switchPrefer: sooner\n",
		"claudeAccounts:\n  backup:\n    stagger: zigzag\n",
		"claudeAccounts:\n  backup:\n    switchOrder: first\n",
	} {
		if _, err := yamlConfig(t, "config.yaml", bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if c, err := yamlConfig(t, "config.yaml", "claudeAccounts:\n  switchPrefer: room\n"); err != nil || c.ClaudeAccounts.SwitchPrefer != "room" {
		t.Fatalf("switchPrefer override=%+v err=%v", c.ClaudeAccounts, err)
	}
	if b := DefaultClaudeAccounts().Backup; !b.KeepAliveBackups || b.Stagger != "interleave" || b.SwitchOrder != "after-normals" {
		t.Fatalf("default backup=%+v", b)
	}
	if c, err := yamlConfig(t, "config.yaml", "claudeAccounts:\n  backup:\n    switchOrder: interleave\n    keepAliveBackups: false\n"); err != nil ||
		c.ClaudeAccounts.Backup != (ClaudeAccountsBackup{KeepAliveBackups: false, Stagger: "interleave", SwitchOrder: "interleave"}) {
		t.Fatalf("backup override=%+v err=%v", c.ClaudeAccounts.Backup, err)
	}
	if DefaultClaudeAccounts().SwitchPrefer != "soonest-reset" {
		t.Fatalf("default switchPrefer=%q", DefaultClaudeAccounts().SwitchPrefer)
	}
	c, err = yamlConfig(t, "config.yaml", "claudeAccounts:\n  keepAlive: true\n  keepAliveModel: sonnet\n  limits:\n    huseyin: 40\n    \"4\": 35\n")
	if err != nil || !c.ClaudeAccounts.KeepAlive || c.ClaudeAccounts.KeepAliveModel != "sonnet" || !reflect.DeepEqual(c.ClaudeAccounts.Limits, map[string]int{"huseyin": 40, "4": 35}) || c.ClaudeAccounts.AutoSwitch {
		t.Fatalf("keepalive=%+v err=%v", c.ClaudeAccounts, err)
	}
	home := t.TempDir()
	t.Setenv("BP_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"claudeAccounts":{"autoSwitch":true,"pollMinutes":3,"limits":{"cerci":40}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	c, err = Load()
	if err != nil || !c.ClaudeAccounts.AutoSwitch || c.ClaudeAccounts.PollMinutes != 3 || c.ClaudeAccounts.Threshold != 90 || c.ClaudeAccounts.Limits["cerci"] != 40 {
		t.Fatalf("json=%+v err=%v", c.ClaudeAccounts, err)
	}
}

func TestClaudeAccountsWeeklyThreshold(t *testing.T) {
	if d := DefaultClaudeAccounts(); d.WeeklyThreshold != 0 || d.WeeklyThresholdPercent() != 90 {
		t.Fatalf("default weeklyThreshold=%d effective=%d", d.WeeklyThreshold, d.WeeklyThresholdPercent())
	}
	c, err := yamlConfig(t, "config.yaml", "claudeAccounts:\n  threshold: 80\n")
	if err != nil || c.ClaudeAccounts.WeeklyThreshold != 0 || c.ClaudeAccounts.WeeklyThresholdPercent() != 80 {
		t.Fatalf("unset follows threshold: %+v err=%v", c.ClaudeAccounts, err)
	}
	// 0 is unset; 1-100 is accepted, below the threshold too (a stricter
	// seven-day window).
	for _, value := range []int{0, 1, 70, 95, 100} {
		c, err := yamlConfig(t, "config.yaml", fmt.Sprintf("claudeAccounts:\n  weeklyThreshold: %d\n", value))
		if err != nil || c.ClaudeAccounts.WeeklyThreshold != value || c.ClaudeAccounts.Threshold != 90 {
			t.Fatalf("weeklyThreshold %d: %+v err=%v", value, c.ClaudeAccounts, err)
		}
	}
	for _, value := range []string{"-1", "101", "150"} {
		if _, err := yamlConfig(t, "config.yaml", "claudeAccounts:\n  weeklyThreshold: "+value+"\n"); err == nil || !strings.Contains(err.Error(), "weeklyThreshold") {
			t.Fatalf("accepted weeklyThreshold %s: %v", value, err)
		}
	}
	home := t.TempDir()
	t.Setenv("BP_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"claudeAccounts":{"autoSwitch":true,"weeklyThreshold":95}}`), 0600); err != nil {
		t.Fatal(err)
	}
	c, err = Load()
	if err != nil || c.ClaudeAccounts.WeeklyThreshold != 95 || c.ClaudeAccounts.WeeklyThresholdPercent() != 95 || c.ClaudeAccounts.Threshold != 90 || !c.ClaudeAccounts.AutoSwitch {
		t.Fatalf("json=%+v err=%v", c.ClaudeAccounts, err)
	}
}

func TestClaudeAccountsPreferredYieldHours(t *testing.T) {
	if d := DefaultClaudeAccounts(); d.PreferredYieldHours != 0 || d.PreferredYield() != 0 {
		t.Fatalf("default preferredYieldHours=%d", d.PreferredYieldHours)
	}
	for _, value := range []int{0, 1, 9, 168} {
		c, err := yamlConfig(t, "config.yaml", fmt.Sprintf("claudeAccounts:\n  preferredYieldHours: %d\n", value))
		if err != nil || c.ClaudeAccounts.PreferredYieldHours != value || c.ClaudeAccounts.PreferredYield() != time.Duration(value)*time.Hour {
			t.Fatalf("preferredYieldHours %d: %+v err=%v", value, c.ClaudeAccounts, err)
		}
	}
	for _, value := range []string{"-1", "169", "1000"} {
		if _, err := yamlConfig(t, "config.yaml", "claudeAccounts:\n  preferredYieldHours: "+value+"\n"); err == nil || !strings.Contains(err.Error(), "preferredYieldHours") {
			t.Fatalf("accepted preferredYieldHours %s: %v", value, err)
		}
	}
	home := t.TempDir()
	t.Setenv("BP_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"claudeAccounts":{"autoSwitch":true,"preferredYieldHours":9}}`), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load()
	if err != nil || c.ClaudeAccounts.PreferredYieldHours != 9 || c.ClaudeAccounts.PreferredYield() != 9*time.Hour || c.ClaudeAccounts.Threshold != 90 {
		t.Fatalf("json=%+v err=%v", c.ClaudeAccounts, err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"claudeAccounts":{"preferredYieldHours":200}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "preferredYieldHours") {
		t.Fatalf("json accepted preferredYieldHours 200: %v", err)
	}
}
