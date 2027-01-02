package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"blueprint/internal/book"
	"blueprint/internal/config"
	"blueprint/internal/modules"
	bptmux "blueprint/internal/tmux"
)

func writeFakeKeepaliveTmux(t *testing.T, dir, callsPath, paneCmd, paneCapture string) string {
	t.Helper()
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + bptmux.ShellQuote(callsPath) + "\n" +
		"case \"$1\" in\n" +
		"has-session) exit 1;;\n" +
		"new-session|resize-window|send-keys|set-option|set-environment) exit 0;;\n" +
		"display-message|list-panes) printf '%s\\n' " + bptmux.ShellQuote(paneCmd) + "; exit 0;;\n" +
		"capture-pane) printf '%s\\n' " + bptmux.ShellQuote(paneCapture) + "; exit 0;;\n" +
		"*) exit 0;;\n" +
		"esac\n"
	bin := filepath.Join(dir, "tmux")
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestKeepaliveUsesManagedLauncherAndBarForAgy(t *testing.T) {
	const convID = "11111111-2222-3333-4444-555555555555"

	t.Run("non_legacy_laptop_bar_enabled", func(t *testing.T) {
		dir := t.TempDir()
		work := filepath.Join(dir, "work")
		if err := os.MkdirAll(work, 0700); err != nil {
			t.Fatal(err)
		}
		bpHome := filepath.Join(dir, "bp-home")
		bookPath := filepath.Join(dir, "agentbook.json")
		callsPath := filepath.Join(dir, "calls")
		data := `{"orchestrator":"main-agy","agents":[{"name":"main-agy","folder":` + strconv.Quote(work) + `,"status":"closed","launch":{"agy":true,"resume":true,"resumeId":"` + convID + `"}}]}`
		if err := os.WriteFile(bookPath, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		cfg := config.Config{
			Home:       bpHome,
			Legacy:     false,
			LocalMouse: true,
			Agentbooks: []string{bookPath},
			StateDir:   filepath.Join(dir, "state"),
			MsgqRoot:   filepath.Join(dir, "msgq"),
			Modules:    map[string]bool{modules.Bar: true},
			ModulesSet: true,
		}
		s := New(log.New(&logs, "", 0), cfg)
		s.tmux.Bin = writeFakeKeepaliveTmux(t, dir, callsPath, "agy", "> Type your message\n-- INSERT -- · Gemini 4 Neon (High)")
		s.tmux.Sleep = func(time.Duration) {}
		s.executable = func() (string, error) { return "/opt/bp/bin/bp", nil }

		if err := s.keepalive(context.Background()); err != nil {
			t.Fatalf("keepalive failed: %v (logs: %s)", err, logs.String())
		}
		rawCalls, err := os.ReadFile(callsPath)
		if err != nil {
			t.Fatal(err)
		}
		calls := string(rawCalls)
		if !strings.Contains(calls, "exec env ") || !strings.Contains(calls, "BP_HOME="+bptmux.ShellQuote(bpHome)) {
			t.Fatalf("expected managed launcher env with BP_HOME, got:\n%s", calls)
		}
		if !strings.Contains(calls, "'/opt/bp/bin/bp' _open-session 'main-agy' agy ") {
			t.Fatalf("expected _open-session launcher for agy, got:\n%s", calls)
		}
		if !strings.Contains(calls, "--conversation '\\''"+convID+"'\\''") {
			t.Fatalf("expected resumed conversation id inside managed command, got:\n%s", calls)
		}
		for _, want := range []string{
			"set-option -t =main-agy: mouse on",
			"set-option -t =main-agy: allow-passthrough on",
			"set-option -t =main-agy: status on",
			"set-option -t =main-agy: status-style bg=colour236,fg=colour231",
			"set-option -t =main-agy: status-left #{?@bp-name,#{@bp-name},#(",
			"set-option -t =main-agy: status-right #{?@bp-bar,#{@bp-bar},#(",
			"set-option -t =main-agy: status-interval 2",
		} {
			if !strings.Contains(calls, want) {
				t.Fatalf("missing local bar option %q in:\n%s", want, calls)
			}
		}
		fleet, err := book.LoadFleet([]string{bookPath})
		if err != nil {
			t.Fatal(err)
		}
		if fleet.Agents["main-agy"].Status != "open" {
			t.Fatalf("status = %q, want open", fleet.Agents["main-agy"].Status)
		}
	})

	t.Run("legacy_server_agy_uses_launcher_without_local_bar", func(t *testing.T) {
		dir := t.TempDir()
		work := filepath.Join(dir, "work")
		if err := os.MkdirAll(work, 0700); err != nil {
			t.Fatal(err)
		}
		bookPath := filepath.Join(dir, "agentbook.json")
		callsPath := filepath.Join(dir, "calls")
		data := `{"orchestrator":"server-main-agy","agents":[{"name":"server-main-agy","folder":` + strconv.Quote(work) + `,"status":"closed","launch":{"agy":true,"resume":true,"resumeId":"` + convID + `"}}]}`
		if err := os.WriteFile(bookPath, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := config.Config{
			Home:       "/srv/blueprint",
			Legacy:     true,
			Agentbooks: []string{bookPath},
			StateDir:   filepath.Join(dir, "state"),
			MsgqRoot:   filepath.Join(dir, "msgq"),
			Modules:    map[string]bool{modules.Bar: true},
			ModulesSet: true,
		}
		s := New(log.New(&bytes.Buffer{}, "", 0), cfg)
		s.tmux.Bin = writeFakeKeepaliveTmux(t, dir, callsPath, "agy", "> Type your message")
		s.tmux.Sleep = func(time.Duration) {}
		s.executable = func() (string, error) { return "/usr/local/bin/bp", nil }

		if err := s.keepalive(context.Background()); err != nil {
			t.Fatalf("keepalive failed: %v", err)
		}
		rawCalls, _ := os.ReadFile(callsPath)
		calls := string(rawCalls)
		if !strings.Contains(calls, "'/usr/local/bin/bp' _open-session 'server-main-agy' agy ") {
			t.Fatalf("expected _open-session launcher for legacy server agy, got:\n%s", calls)
		}
		if strings.Contains(calls, "set-option -t =server-main-agy: status-right") {
			t.Fatalf("legacy keepalive should not configure local bar, got:\n%s", calls)
		}
	})

	t.Run("non_legacy_bar_module_disabled_sets_mouse_only", func(t *testing.T) {
		dir := t.TempDir()
		work := filepath.Join(dir, "work")
		if err := os.MkdirAll(work, 0700); err != nil {
			t.Fatal(err)
		}
		bookPath := filepath.Join(dir, "agentbook.json")
		callsPath := filepath.Join(dir, "calls")
		data := `{"orchestrator":"main-agy","agents":[{"name":"main-agy","folder":` + strconv.Quote(work) + `,"status":"closed","launch":{"agy":true,"resume":true,"resumeId":"` + convID + `"}}]}`
		if err := os.WriteFile(bookPath, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := config.Config{
			Home:       filepath.Join(dir, "bp"),
			Legacy:     false,
			LocalMouse: false,
			Agentbooks: []string{bookPath},
			StateDir:   filepath.Join(dir, "state"),
			MsgqRoot:   filepath.Join(dir, "msgq"),
			Modules:    map[string]bool{modules.Bar: false},
			ModulesSet: true,
		}
		s := New(log.New(&bytes.Buffer{}, "", 0), cfg)
		s.tmux.Bin = writeFakeKeepaliveTmux(t, dir, callsPath, "agy", "> Type your message")
		s.tmux.Sleep = func(time.Duration) {}
		s.executable = func() (string, error) { return "/opt/bp/bin/bp", nil }

		if err := s.keepalive(context.Background()); err != nil {
			t.Fatalf("keepalive failed: %v", err)
		}
		rawCalls, _ := os.ReadFile(callsPath)
		calls := string(rawCalls)
		if !strings.Contains(calls, "set-option -t =main-agy: mouse off") {
			t.Fatalf("expected mouse off, got:\n%s", calls)
		}
		if strings.Contains(calls, "status-right") {
			t.Fatalf("bar module disabled should not set status-right, got:\n%s", calls)
		}
	})
}

func TestKeepaliveAgyFallbackConversationAndNativeAccount(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	stateDir := filepath.Join(dir, "state")
	slot2 := filepath.Join(stateDir, "native-accounts", strconv.Itoa(os.Getuid()), "agy", "2")
	for _, p := range []string{work, slot2} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(slot2, 0700); err != nil {
		t.Fatal(err)
	}
	obsPath := filepath.Join(dir, "obs-state.json")
	const convID = "aabbccdd-1122-3344-5566-778899aabbcc"
	obsJSON, _ := json.Marshal(map[string]any{
		"session_id":  convID,
		"cwd":         work,
		"observed_at": time.Now().UTC().Format(time.RFC3339),
	})
	if err := os.WriteFile(obsPath, obsJSON, 0600); err != nil {
		t.Fatal(err)
	}

	bookPath := filepath.Join(dir, "agentbook.json")
	callsPath := filepath.Join(dir, "calls")
	data := `{"orchestrator":"main-agy","agents":[{"name":"main-agy","folder":` + strconv.Quote(work) + `,"status":"closed","launch":{"agy":true,"nativeAccount":2},"localRuntime":{"path":` + strconv.Quote(obsPath) + `,"pid":999999,"harness":"agy","cwd":` + strconv.Quote(work) + `}}]}`
	if err := os.WriteFile(bookPath, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Home:       filepath.Join(dir, "bp"),
		Legacy:     false,
		Agentbooks: []string{bookPath},
		StateDir:   stateDir,
		MsgqRoot:   filepath.Join(dir, "msgq"),
		Modules:    map[string]bool{modules.Bar: true},
		ModulesSet: true,
	}
	s := New(log.New(&bytes.Buffer{}, "", 0), cfg)
	s.tmux.Bin = writeFakeKeepaliveTmux(t, dir, callsPath, "agy", "> Type your message")
	s.tmux.Sleep = func(time.Duration) {}
	s.executable = func() (string, error) { return "/opt/bp/bin/bp", nil }

	if err := s.keepalive(context.Background()); err != nil {
		t.Fatalf("keepalive failed: %v", err)
	}
	rawCalls, _ := os.ReadFile(callsPath)
	calls := string(rawCalls)
	if !strings.Contains(calls, "HOME="+bptmux.ShellQuote(slot2)) {
		t.Fatalf("expected slot 2 HOME in launcher, got:\n%s", calls)
	}
	if !strings.Contains(calls, "AGY_CLI_FORCE_FILE_TOKEN_STORAGE='true'") {
		t.Fatalf("expected file token storage forced for slot 2, got:\n%s", calls)
	}
	if !strings.Contains(calls, "--conversation '\\''"+convID+"'\\''") {
		t.Fatalf("expected fallback conversation id, got:\n%s", calls)
	}
	fleet, err := book.LoadFleet([]string{bookPath})
	if err != nil {
		t.Fatal(err)
	}
	if fleet.Agents["main-agy"].Launch == nil || fleet.Agents["main-agy"].Launch.ResumeID != convID {
		t.Fatalf("persisted launch = %+v, want resumeId %s", fleet.Agents["main-agy"].Launch, convID)
	}

	// Refuses agy with no conversation id at all.
	noConvBook := filepath.Join(dir, "noconv.json")
	if err := os.WriteFile(noConvBook, []byte(`{"orchestrator":"main-agy","agents":[{"name":"main-agy","folder":`+strconv.Quote(work)+`,"launch":{"agy":true}}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	s.config.Agentbooks = []string{noConvBook}
	if err := s.keepalive(context.Background()); err == nil || !strings.Contains(err.Error(), "no recorded Antigravity conversation") {
		t.Fatalf("expected missing conversation error, got %v", err)
	}

	// Refuses unsafe permissions on slot 2 directory.
	if err := os.Chmod(slot2, 0755); err != nil {
		t.Fatal(err)
	}
	s.config.Agentbooks = []string{bookPath}
	if err := s.keepalive(context.Background()); err == nil || !strings.Contains(err.Error(), "unsafe agy account 2 directory") {
		t.Fatalf("expected unsafe account dir error, got %v", err)
	}
}

func TestKeepaliveManagedLauncherMatrix(t *testing.T) {
	const threadID = "22222222-3333-4444-5555-666666666666"

	cases := []struct {
		name         string
		legacy       bool
		launchJSON   string
		paneCmd      string
		paneCapture  string
		wantLauncher string
		wantNoLaunch bool
		wantBar      bool
		needCodex2   bool
		needClaude   bool
	}{
		{
			name:         "non_legacy_claude",
			legacy:       false,
			launchJSON:   `{"resume":true,"resumeId":"` + threadID + `"}`,
			paneCmd:      "claude",
			paneCapture:  "❯ \nbypass permissions on\n",
			wantLauncher: "'/opt/bp/bin/bp' _open-session 'root-agent' claude ",
			wantBar:      true,
			needClaude:   true,
		},
		{
			name:         "non_legacy_codex_slot2",
			legacy:       false,
			launchJSON:   `{"codex":true,"resume":true,"resumeId":"` + threadID + `","nativeAccount":2}`,
			paneCmd:      "codex",
			paneCapture:  "› \n",
			wantLauncher: "'/opt/bp/bin/bp' _open-session 'root-agent' codex ",
			wantBar:      true,
			needCodex2:   true,
		},
		{
			name:         "non_legacy_hermes",
			legacy:       false,
			launchJSON:   `{"hermes":true}`,
			paneCmd:      "python",
			paneCapture:  "❯ Ask anything, or type / for commands…\n",
			wantNoLaunch: true,
			wantBar:      true,
		},
		{
			name:         "legacy_claude",
			legacy:       true,
			launchJSON:   `{"resume":true,"resumeId":"` + threadID + `"}`,
			paneCmd:      "claude",
			paneCapture:  "❯ \nbypass permissions on\n",
			wantNoLaunch: true,
			wantBar:      false,
			needClaude:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			work := filepath.Join(dir, "work")
			stateDir := filepath.Join(dir, "state")
			if err := os.MkdirAll(work, 0700); err != nil {
				t.Fatal(err)
			}
			var codexSlot2 string
			if tc.needCodex2 {
				codexSlot2 = filepath.Join(stateDir, "native-accounts", strconv.Itoa(os.Getuid()), "codex", "2")
				if err := os.MkdirAll(codexSlot2, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(codexSlot2, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if tc.needClaude {
				claudeDir := filepath.Join(dir, "claude")
				t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
				projDir := filepath.Join(claudeDir, "projects", strings.Map(func(r rune) rune {
					if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
						return r
					}
					return '-'
				}, work))
				if err := os.MkdirAll(projDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(projDir, threadID+".jsonl"), []byte("{}\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			bookPath := filepath.Join(dir, "agentbook.json")
			callsPath := filepath.Join(dir, "calls")
			data := `{"orchestrator":"root-agent","agents":[{"name":"root-agent","folder":` + strconv.Quote(work) + `,"status":"closed","launch":` + tc.launchJSON + `}]}`
			if err := os.WriteFile(bookPath, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			cfg := config.Config{
				Home:       filepath.Join(dir, "bp"),
				Legacy:     tc.legacy,
				Agentbooks: []string{bookPath},
				StateDir:   stateDir,
				MsgqRoot:   filepath.Join(dir, "msgq"),
				Modules:    map[string]bool{modules.Bar: true},
				ModulesSet: true,
			}
			s := New(log.New(&bytes.Buffer{}, "", 0), cfg)
			s.tmux.Bin = writeFakeKeepaliveTmux(t, dir, callsPath, tc.paneCmd, tc.paneCapture)
			s.tmux.Sleep = func(time.Duration) {}
			s.executable = func() (string, error) { return "/opt/bp/bin/bp", nil }

			if err := s.keepalive(context.Background()); err != nil {
				t.Fatalf("keepalive failed: %v", err)
			}
			rawCalls, _ := os.ReadFile(callsPath)
			calls := string(rawCalls)
			if tc.wantLauncher != "" && !strings.Contains(calls, tc.wantLauncher) {
				t.Fatalf("expected launcher %q in:\n%s", tc.wantLauncher, calls)
			}
			if tc.wantNoLaunch && strings.Contains(calls, "_open-session") {
				t.Fatalf("did not expect _open-session in:\n%s", calls)
			}
			if tc.needCodex2 && !strings.Contains(calls, "CODEX_HOME="+bptmux.ShellQuote(codexSlot2)) {
				t.Fatalf("expected CODEX_HOME slot 2 in:\n%s", calls)
			}
			hasBar := strings.Contains(calls, "set-option -t =root-agent: status-right")
			if hasBar != tc.wantBar {
				t.Fatalf("bar configured = %v, want %v; calls:\n%s", hasBar, tc.wantBar, calls)
			}
		})
	}
}

func TestKeepaliveAgyEndToEndRealTmux(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	// Short temp directory so the tmux Unix socket path fits within macOS/Linux limits.
	root, err := os.MkdirTemp("/tmp", "bpka-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	tmuxTmp := filepath.Join(root, "tm")
	bpHome := filepath.Join(root, "bp")
	stateDir := filepath.Join(bpHome, "state")
	fakeBin := filepath.Join(root, "bin")
	work := filepath.Join(root, "work")
	fakeHome := filepath.Join(root, "home")
	for _, p := range []string{tmuxTmp, bpHome, stateDir, fakeBin, work, fakeHome} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}

	// Build the real bp binary so keepalive invokes real `bp _open-session`.
	bpBin := filepath.Join(fakeBin, "bp")
	buildCmd := exec.Command("go", "build", "-o", bpBin, "../../cmd/bp")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build bp: %v\n%s", err, out)
	}

	// Compiled fake agy binary so tmux reports #{pane_current_command} == "agy" on Linux and macOS.
	argvFile := filepath.Join(root, "agy-argv.txt")
	fakeAgySrc := filepath.Join(root, "fake_agy.go")
	agyCode := `package main
import (
	"fmt"
	"os"
	"strings"
	"time"
)
func main() {
	_ = os.WriteFile(` + strconv.Quote(argvFile) + `, []byte(strings.Join(os.Args[1:], "\n")+"\n"), 0600)
	fmt.Println("╭──────────────────────────────╮")
	fmt.Println("│ > Type your message          │")
	fmt.Println("╰──────────────────────────────╯")
	fmt.Println("-- INSERT -- · Gemini 4 Neon (High)")
	time.Sleep(30 * time.Second)
}
`
	if err := os.WriteFile(fakeAgySrc, []byte(agyCode), 0600); err != nil {
		t.Fatal(err)
	}
	fakeAgy := filepath.Join(fakeBin, "agy")
	if out, err := exec.Command("go", "build", "-o", fakeAgy, fakeAgySrc).CombinedOutput(); err != nil {
		t.Fatalf("build fake agy: %v\n%s", err, out)
	}

	// Isolated tmux wrapper so we never touch any host tmux server even if go test runs in tmux.
	tmuxWrap := filepath.Join(fakeBin, "tmux-wrap")
	wrapScript := "#!/bin/sh\n" +
		"exec env -u TMUX -u TMUX_PANE TMUX_TMPDIR=" + bptmux.ShellQuote(tmuxTmp) + " " + bptmux.ShellQuote(tmuxPath) + " -u \"$@\"\n"
	if err := os.WriteFile(tmuxWrap, []byte(wrapScript), 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec.Command(tmuxWrap, "kill-session", "-t", "=main-agy").Run()
	})

	const convID = "33333333-4444-5555-6666-777777777777"
	bookPath := filepath.Join(bpHome, "agentbook.json")
	bookData := `{"orchestrator":"main-agy","agents":[{"name":"main-agy","folder":` + strconv.Quote(work) + `,"status":"closed","launch":{"agy":true,"resume":true,"resumeId":"` + convID + `"}}]}`
	if err := os.WriteFile(bookPath, []byte(bookData), 0600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(bpHome, "config.json")
	cfgJSON := map[string]any{
		"agentbooks":       []string{bookPath},
		"stateDir":         stateDir,
		"msgqRoot":         filepath.Join(bpHome, "msgq"),
		"localMouse":       true,
		"localObservation": true,
		"modules":          map[string]bool{modules.Bar: true, modules.Sessions: true},
	}
	cfgBytes, _ := json.Marshal(cfgJSON)
	if err := os.WriteFile(cfgPath, cfgBytes, 0600); err != nil {
		t.Fatal(err)
	}

	// Isolate environment for ManagedLauncherEnv and bp _open-session.
	t.Setenv("HOME", fakeHome)
	t.Setenv("BP_HOME", bpHome)
	t.Setenv("TMUX_TMPDIR", tmuxTmp)
	t.Setenv("BP_NO_UPDATE_CHECK", "1")
	t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))
	if origTMUX, had := os.LookupEnv("TMUX"); had {
		_ = os.Unsetenv("TMUX")
		t.Cleanup(func() { _ = os.Setenv("TMUX", origTMUX) })
	}
	if origPane, had := os.LookupEnv("TMUX_PANE"); had {
		_ = os.Unsetenv("TMUX_PANE")
		t.Cleanup(func() { _ = os.Setenv("TMUX_PANE", origPane) })
	}

	cfg := config.Config{
		Home:             bpHome,
		Legacy:           false,
		LocalMouse:       true,
		LocalObservation: true,
		Agentbooks:       []string{bookPath},
		StateDir:         stateDir,
		MsgqRoot:         filepath.Join(bpHome, "msgq"),
		Modules:          map[string]bool{modules.Bar: true, modules.Sessions: true},
		ModulesSet:       true,
	}
	var logs bytes.Buffer
	s := New(log.New(&logs, "", 0), cfg)
	s.tmux.Bin = tmuxWrap
	s.executable = func() (string, error) { return bpBin, nil }

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := s.keepalive(ctx); err != nil {
		t.Fatalf("keepalive real-tmux failed: %v\nlogs:\n%s", err, logs.String())
	}

	// 1. Verify agy received --conversation and --settings (bp _observe hooks).
	argvBytes, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("read agy argv: %v", err)
	}
	argv := string(argvBytes)
	if !strings.Contains(argv, "--conversation\n"+convID) {
		t.Fatalf("agy did not receive --conversation %s:\n%s", convID, argv)
	}
	if !strings.Contains(argv, "--settings\n") || !strings.Contains(argv, "settings.json") {
		t.Fatalf("agy did not receive --settings from _open-session:\n%s", argv)
	}

	// 2. Verify agentbook has open status + localRuntime + pinned conversation.
	fleet, err := book.LoadFleet([]string{bookPath})
	if err != nil {
		t.Fatal(err)
	}
	agent := fleet.Agents["main-agy"]
	if agent.Status != "open" {
		t.Fatalf("agent status = %q, want open", agent.Status)
	}
	if agent.Local == nil || agent.Local.Harness != "agy" || agent.Local.PID <= 0 || agent.Local.Path == "" {
		t.Fatalf("expected populated localRuntime, got %+v", agent.Local)
	}
	pinBytes, err := os.ReadFile(filepath.Join(filepath.Dir(agent.Local.Path), "agy-conversation"))
	if err != nil || strings.TrimSpace(string(pinBytes)) != convID {
		t.Fatalf("agy-conversation pin = %q (err %v), want %q", strings.TrimSpace(string(pinBytes)), err, convID)
	}
	settingsBytes, err := os.ReadFile(filepath.Join(filepath.Dir(agent.Local.Path), "settings.json"))
	if err != nil || !strings.Contains(string(settingsBytes), "_observe") {
		t.Fatalf("expected _observe hooks in settings.json, err=%v content=%s", err, settingsBytes)
	}

	// 3. Verify tmux session carries BP_HOME, remain-on-exit, and local bar options.
	bpHomeOut, err := exec.Command(tmuxWrap, "show-environment", "-t", "=main-agy", "BP_HOME").Output()
	if err != nil || strings.TrimSpace(string(bpHomeOut)) != "BP_HOME="+bpHome {
		t.Fatalf("session BP_HOME = %q (err %v), want BP_HOME=%s", strings.TrimSpace(string(bpHomeOut)), err, bpHome)
	}
	for option, wantSub := range map[string]string{
		"mouse":          "on",
		"remain-on-exit": "on",
		"status":         "on",
		"status-left":    "@bp-name",
		"status-right":   "@bp-bar",
	} {
		out, err := exec.Command(tmuxWrap, "show-options", "-v", "-t", "=main-agy:", option).Output()
		if err != nil || !strings.Contains(string(out), wantSub) {
			t.Fatalf("tmux option %s = %q (err %v), want substring %q", option, strings.TrimSpace(string(out)), err, wantSub)
		}
	}
}
