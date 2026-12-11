package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type fakeFileInfo struct{ os.FileInfo }

func (fakeFileInfo) IsDir() bool { return true }

func TestLegacyModeSelection(t *testing.T) {
	config, err := loadWith(
		func(string) string { return "" },
		func(path string) (os.FileInfo, error) {
			if path != LegacyHome {
				t.Fatalf("stat path=%q, want %q", path, LegacyHome)
			}
			return fakeFileInfo{}, nil
		},
		func() (string, error) { return "", errors.New("must not be called") },
		func(path string) ([]byte, error) {
			if path == "/etc/blueprint/home" {
				return []byte(LegacyHome + "\n"), nil
			}
			return nil, os.ErrNotExist
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !config.Legacy || config.Home != LegacyHome {
		t.Fatalf("legacy config = %#v", config)
	}
	if config.MsgqRoot != "/srv/server-main/msgq" || config.StateDir != "/srv/blueprint/state" || !config.WABridge {
		t.Fatalf("legacy defaults = %#v", config)
	}
	wantBooks := []string{"/srv/server-main/agentbook.json"}
	if !reflect.DeepEqual(config.Agentbooks, wantBooks) {
		t.Fatalf("agentbooks=%q, want %q", config.Agentbooks, wantBooks)
	}
	if !reflect.DeepEqual(config.TokenAgentbooks, wantBooks) {
		t.Fatalf("tokenAgentbooks=%q, want %q", config.TokenAgentbooks, wantBooks)
	}
}

func TestConfigOverridesLegacyDefaults(t *testing.T) {
	data := []byte(`{
		"msgqRoot":"/q", "agentbooks":["/a.json"], "stateDir":"/state",
		"waOutbox":"", "waStore":"/wa.jsonl", "usageBin":"/bin",
		"usageHistory":"/history.jsonl", "clipboardDir":"/clips",
		"waBridge":false,
		"bar":{"widgets":["clock","queue","unknown"]},
		"ntfy":{"url":"https://ntfy.example","topic":"alerts","token":"secret"},
		"codex":{"sockets":["/run/codex.sock"]},
		"fed":{"mode":"client","hub":"https://hub.example","peerName":"portable",
		       "token":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	}`)
	config, err := loadWith(
		func(key string) string {
			if key == "BP_HOME" {
				return LegacyHome
			}
			return ""
		},
		os.Stat,
		os.UserHomeDir,
		func(path string) ([]byte, error) {
			if !strings.HasSuffix(path, "config.json") {
				return nil, os.ErrNotExist
			}
			if path != LegacyHome+"/config.json" {
				t.Fatalf("read path=%q", path)
			}
			return data, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if config.MsgqRoot != "/q" || config.StateDir != "/state" || config.WAOutbox != "" || config.WAStore != "/wa.jsonl" || config.UsageBin != "/bin" || config.UsageHistory != "/history.jsonl" || config.ClipboardDir != "/clips" || config.WABridge {
		t.Fatalf("overridden config = %#v", config)
	}
	if !reflect.DeepEqual(config.Agentbooks, []string{"/a.json"}) || config.Fed == nil || config.Fed.Mode != "client" || config.Fed.PeerName != "portable" {
		t.Fatalf("agentbooks/fed = %q / %#v", config.Agentbooks, config.Fed)
	}
	if config.Ntfy == nil || config.Ntfy.URL != "https://ntfy.example" || config.Ntfy.Topic != "alerts" || config.Ntfy.Token != "secret" {
		t.Fatalf("ntfy = %#v", config.Ntfy)
	}
	if config.Codex == nil || !reflect.DeepEqual(config.Codex.Sockets, []string{"/run/codex.sock"}) {
		t.Fatalf("codex = %#v", config.Codex)
	}
	if !reflect.DeepEqual(config.Bar.Widgets, []string{"clock", "queue", "unknown"}) {
		t.Fatalf("bar widgets=%q", config.Bar.Widgets)
	}
	if !reflect.DeepEqual(config.TokenAgentbooks, []string{"/srv/server-main/agentbook.json"}) {
		t.Fatalf("legacy tokenAgentbooks=%q", config.TokenAgentbooks)
	}
}

func TestNonLegacyDefaults(t *testing.T) {
	config, err := loadWith(
		func(string) string { return "" },
		func(string) (os.FileInfo, error) { return fakeFileInfo{}, nil },
		func() (string, error) { return "/Users/example", nil },
		func(string) ([]byte, error) { return nil, os.ErrNotExist },
	)
	if err != nil {
		t.Fatal(err)
	}
	if config.Legacy || config.MsgqRoot != "/Users/example/.blueprint/msgq" || config.StateDir != "/Users/example/.blueprint/state" {
		t.Fatalf("portable defaults = %#v", config)
	}
	if !reflect.DeepEqual(config.Agentbooks, []string{"/Users/example/.blueprint/agentbook.json"}) {
		t.Fatalf("agentbooks=%q", config.Agentbooks)
	}
	if !reflect.DeepEqual(config.TokenAgentbooks, config.Agentbooks) {
		t.Fatalf("tokenAgentbooks=%q, agentbooks=%q", config.TokenAgentbooks, config.Agentbooks)
	}
	if config.WAOutbox != "" || config.WAStore != "" || config.UsageBin != "" || config.UsageHistory != "" || config.ClipboardDir != "" || config.WABridge {
		t.Fatalf("optional integrations should be disabled: %#v", config)
	}
	if config.Fed != nil {
		t.Fatalf("federation should be disabled: %#v", config.Fed)
	}
	if config.Ntfy != nil {
		t.Fatalf("ntfy should be disabled: %#v", config.Ntfy)
	}
	if config.Codex != nil {
		t.Fatalf("codex should be disabled: %#v", config.Codex)
	}
	wantWidgets := []string{"ctx", "temp", "queue", "model", "quota"}
	if !reflect.DeepEqual(config.Bar.Widgets, wantWidgets) {
		t.Fatalf("bar widgets=%q, want %q", config.Bar.Widgets, wantWidgets)
	}
	if strings.Contains(strings.Join(config.Bar.Widgets, ","), "talk") ||
		strings.Contains(strings.Join(config.Bar.Widgets, ","), "clock") {
		t.Fatalf("default bar widgets unexpectedly contain talk or clock: %q", config.Bar.Widgets)
	}
}

func TestInvalidConfigFallsBackToDefaultsWithWarning(t *testing.T) {
	var warning bytes.Buffer
	config, err := loadWithWarning(
		func(key string) string {
			if key == "BP_HOME" {
				return "/tmp/bp-invalid-config-test"
			}
			return ""
		},
		os.Stat,
		os.UserHomeDir,
		func(path string) ([]byte, error) {
			if !strings.HasSuffix(path, "config.json") {
				return nil, os.ErrNotExist
			}
			return []byte(`{"fed":`), nil
		},
		&warning,
	)
	if err != nil {
		t.Fatal(err)
	}
	if config.Home != "/tmp/bp-invalid-config-test" || config.StateDir != "/tmp/bp-invalid-config-test/state" {
		t.Fatalf("did not return portable defaults: %#v", config)
	}
	if config.InvalidConfig == "" {
		t.Fatal("invalid config marker is empty")
	}
	if !strings.Contains(warning.String(), "config.json is invalid, falling back to defaults:") {
		t.Fatalf("warning=%q", warning.String())
	}
}

func TestFederationConfigRequiresLoopbackHubListener(t *testing.T) {
	data := []byte(`{"fed":{"mode":"hub","listen":"0.0.0.0:7877","peerName":"tuna"}}`)
	_, err := loadWith(
		func(key string) string {
			if key == "BP_HOME" {
				return "/tmp/bp-test"
			}
			return ""
		},
		os.Stat,
		os.UserHomeDir,
		func(path string) ([]byte, error) {
			if !strings.HasSuffix(path, "config.json") {
				return nil, os.ErrNotExist
			}
			return data, nil
		},
	)
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("error=%v, want loopback validation error", err)
	}
}

func TestMachineSelectorIsExplicitAndBPHomeWins(t *testing.T) {
	for _, tc := range []struct {
		name, override, selector string
		bad                      bool
	}{
		{"local override", "/home/user/personal-bp", LegacyHome, false},
		{"relative selector", "", "relative/path", true},
		{"empty selector", "", "", true},
		{"multiline selector", "", "/first\n/second", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadWith(func(k string) string {
				if k == "BP_HOME" {
					return tc.override
				}
				return ""
			}, os.Stat,
				func() (string, error) { return "/home/user", nil },
				func(path string) ([]byte, error) {
					if path == "/etc/blueprint/home" {
						return []byte(tc.selector), nil
					}
					return nil, os.ErrNotExist
				})
			if tc.bad {
				if err == nil {
					t.Fatalf("invalid selector accepted: %+v", cfg)
				}
				return
			}
			if err != nil || cfg.Home != tc.override || cfg.Legacy || cfg.WABridge {
				t.Fatalf("%+v %v", cfg, err)
			}
		})
	}
}

func TestGuardHooksConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BP_HOME", home)
	write := func(text string) (Config, error) {
		if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load()
	}
	cfg, err := write("guardHooks:\n  mode: ask\n  canaries: [\"~/canary/token.txt\"]\n")
	if err != nil || cfg.GuardHooks == nil || cfg.GuardHooks.Mode != "ask" || len(cfg.GuardHooks.Canaries) != 1 {
		t.Fatalf("cfg = %+v, %v", cfg.GuardHooks, err)
	}
	if cfg, err := write("updateCheck: false\n"); err != nil || cfg.GuardHooks != nil {
		t.Fatalf("absent guardHooks = %+v, %v", cfg.GuardHooks, err)
	}
	for _, bad := range []string{"guardHooks:\n  mode: deny\n", "guardHooks:\n  canaries: [\"  \"]\n"} {
		if _, err := write(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestAnnounceRateConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BP_HOME", home)
	write := func(name, text string) (Config, error) {
		for _, other := range []string{"config.yaml", "config.json"} {
			_ = os.Remove(filepath.Join(home, other))
		}
		if err := os.WriteFile(filepath.Join(home, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load()
	}
	if cfg, err := write("config.yaml", "updateCheck: false\n"); err != nil || cfg.Announce.RatePerMinute != DefaultAnnounceRate || DefaultAnnounceRate != 6 {
		t.Fatalf("absent announce = %+v, %v", cfg.Announce, err)
	}
	if cfg, err := write("config.yaml", "announce:\n  ratePerMinute: 0\n"); err != nil || cfg.Announce.RatePerMinute != 0 {
		t.Fatalf("explicit 0 = %+v, %v", cfg.Announce, err)
	}
	if cfg, err := write("config.json", `{"announce":{"ratePerMinute":12}}`); err != nil || cfg.Announce.RatePerMinute != 12 {
		t.Fatalf("json 12 = %+v, %v", cfg.Announce, err)
	}
	for name, bad := range map[string]string{"config.yaml": "announce:\n  ratePerMinute: -1\n", "config.json": `{"announce":{"ratePerMinute":-3}}`} {
		if _, err := write(name, bad); err == nil || !strings.Contains(err.Error(), "ratePerMinute") {
			t.Errorf("%s %q: err=%v, want a ratePerMinute error", name, bad, err)
		}
	}
}

func TestDeliveryBatchConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BP_HOME", home)
	write := func(name, text string) (Config, error) {
		for _, other := range []string{"config.yaml", "config.json"} {
			_ = os.Remove(filepath.Join(home, other))
		}
		if err := os.WriteFile(filepath.Join(home, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load()
	}
	// An existing config without the section keeps single delivery.
	if cfg, err := write("config.yaml", "updateCheck: false\n"); err != nil || cfg.Delivery.Batch ||
		cfg.Delivery.BatchMaxMessages != DefaultBatchMaxMessages || cfg.Delivery.BatchMaxBytes != DefaultBatchMaxBytes {
		t.Fatalf("absent delivery = %+v, %v", cfg.Delivery, err)
	}
	if cfg, err := write("config.yaml", "delivery:\n  batch: true\n"); err != nil || !cfg.Delivery.Batch || cfg.Delivery.BatchMaxMessages != DefaultBatchMaxMessages {
		t.Fatalf("batch only = %+v, %v", cfg.Delivery, err)
	}
	if cfg, err := write("config.json", `{"delivery":{"batch":true,"batchMaxMessages":3,"batchMaxBytes":4000}}`); err != nil ||
		!cfg.Delivery.Batch || cfg.Delivery.BatchMaxMessages != 3 || cfg.Delivery.BatchMaxBytes != 4000 {
		t.Fatalf("json = %+v, %v", cfg.Delivery, err)
	}
	if cfg, err := write("config.yaml", "delivery:\n  batch: true\n  batchTargets: [agent-one, agent-two]\n"); err != nil ||
		!reflect.DeepEqual(cfg.Delivery.BatchTargets, []string{"agent-one", "agent-two"}) {
		t.Fatalf("batchTargets = %+v, %v", cfg.Delivery, err)
	}
	if cfg, err := write("config.json", `{"delivery":{"batch":true,"batchTargets":[]}}`); err != nil || len(cfg.Delivery.BatchTargets) != 0 {
		t.Fatalf("empty batchTargets = %+v, %v", cfg.Delivery, err)
	}
	// batchHighlight: absent means the human channels; present replaces them,
	// an empty list turns highlighting off; labels are kept exactly.
	if cfg, err := write("config.yaml", "updateCheck: false\n"); err != nil || !reflect.DeepEqual(cfg.Delivery.BatchHighlight, []string{"wa", "whatsapp"}) {
		t.Fatalf("default batchHighlight = %q, %v", cfg.Delivery.BatchHighlight, err)
	}
	if cfg, err := write("config.yaml", "delivery:\n  batchHighlight: [whatsapp, relay-agent, \"cron?:job.sh\", night shift]\n"); err != nil ||
		!reflect.DeepEqual(cfg.Delivery.BatchHighlight, []string{"whatsapp", "relay-agent", "cron?:job.sh", "night shift"}) {
		t.Fatalf("batchHighlight = %q, %v", cfg.Delivery.BatchHighlight, err)
	}
	if cfg, err := write("config.json", `{"delivery":{"batchHighlight":[]}}`); err != nil || cfg.Delivery.BatchHighlight == nil || len(cfg.Delivery.BatchHighlight) != 0 {
		t.Fatalf("empty batchHighlight = %q, %v", cfg.Delivery.BatchHighlight, err)
	}
	for _, bad := range []struct{ name, text string }{
		{"config.yaml", "delivery:\n  batchHighlight: [\"\"]\n"},
		{"config.json", `{"delivery":{"batchHighlight":["whatsapp "]}}`},
		{"config.json", `{"delivery":{"batchHighlight":["a[b]"]}}`},
		{"config.yaml", "delivery:\n  batchMaxMessages: -1\n"},
		{"config.json", `{"delivery":{"batchMaxBytes":-5}}`},
		{"config.yaml", "delivery:\n  batchTargets: [\"\"]\n"},
		{"config.json", `{"delivery":{"batchTargets":[" padded"]}}`},
	} {
		name, bad := bad.name, bad.text
		if _, err := write(name, bad); err == nil || !strings.Contains(err.Error(), "delivery") {
			t.Errorf("%s %q: err=%v, want a delivery error", name, bad, err)
		}
	}
	// The shipped example leaves it off.
	if cfg, err := write("config.yaml", string(ExampleYAML)); err != nil || cfg.Delivery.Batch {
		t.Fatalf("example config = %+v, %v", cfg.Delivery, err)
	}
}

// A fresh install must stay readable by an older bp, which refuses unknown
// YAML keys: the example ships the delivery block commented out, and that
// block, uncommented, is the documented defaults.
func TestExampleShipsDeliveryCommentedOut(t *testing.T) {
	var block []string
	in := false
	for _, line := range strings.Split(string(ExampleYAML), "\n") {
		if strings.HasPrefix(line, "delivery:") {
			t.Fatal("example.yaml has an active delivery key")
		}
		switch {
		case line == "# delivery:":
			in = true
		case in && !strings.HasPrefix(line, "#"):
			in = false
		}
		if in {
			block = append(block, strings.TrimPrefix(strings.TrimPrefix(line, "#"), " "))
		}
	}
	if len(block) == 0 {
		t.Fatal("example.yaml lost the commented delivery block")
	}
	home := t.TempDir()
	t.Setenv("BP_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(strings.Join(block, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadHome(home)
	if err != nil || cfg.Delivery.Batch || cfg.Delivery.BatchMaxMessages != DefaultBatchMaxMessages || cfg.Delivery.BatchMaxBytes != DefaultBatchMaxBytes || len(cfg.Delivery.BatchTargets) != 0 ||
		!reflect.DeepEqual(cfg.Delivery.BatchHighlight, []string{"wa", "whatsapp"}) {
		t.Fatalf("uncommented block = %+v, %v\n%s", cfg.Delivery, err, strings.Join(block, "\n"))
	}
}

// claudeChoices and watchRadar were declared on Config but missing from the
// file overrides, so a config file never reached them.
func TestClaudeChoicesAndWatchRadarComeFromTheFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BP_HOME", home)
	body := `{"claudeChoices":{"answers":[{"title":"This session belongs to another account","option":"Continue, and"}],"leaveUnknown":true},"watchRadar":false}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadHome(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ClaudeChoices.Answers) != 1 || cfg.ClaudeChoices.Answers[0].Option != "Continue, and" || !cfg.ClaudeChoices.LeaveUnknown {
		t.Fatalf("claudeChoices = %+v", cfg.ClaudeChoices)
	}
	if policy := cfg.ClaudeChoices.Policy(); policy == nil || len(policy.Answers) < 2 || policy.Answers[0].Title != "This session belongs to another account" {
		t.Fatalf("policy = %+v", policy)
	}
	if cfg.WatchRadar == nil || *cfg.WatchRadar {
		t.Fatalf("watchRadar = %v", cfg.WatchRadar)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"claudeChoices":{"answers":[{"title":"x"}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadHome(home); err == nil {
		t.Fatal("an answer without an option was accepted")
	}
}
