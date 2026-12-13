package tmux

import (
	"fmt"
	"strings"
)

// AgyValueFlags is shared by batch detection and the launch record parser.
// In particular, "login" after --project or -i is data, not a subcommand.
var AgyValueFlags = map[string]bool{
	"--agent": true, "--effort": true, "--model": true, "--mode": true, "--add-dir": true,
	"--settings": true, "--log-file": true, "--project": true, "--conversation": true,
	"--resume": true, "-r": true, "-i": true, "--prompt-interactive": true,
	"--input-format": true, "--output-format": true, "--json-schema": true, "--print-timeout": true,
}

func AgyBatch(args []string) bool {
	for i := 0; i < len(args); i++ {
		flag, _, inline := strings.Cut(args[i], "=")
		switch flag {
		case "--":
			return false
		case "-h", "--help", "-v", "--version", "--print", "-p", "--prompt", "--input-format":
			return true
		case "acp", "agent", "agents", "changelog", "conversations", "help", "install", "login", "logout", "mcp", "mic-serve", "models", "plugin", "plugins", "remote-control", "update", "usage":
			return true
		}
		if !strings.HasPrefix(flag, "-") {
			return false
		}
		if AgyValueFlags[flag] && !inline {
			i++
		}
	}
	return false
}

func (o OpenOptions) validateAgy() error {
	if o.Resume && o.ResumeID == "" {
		return fmt.Errorf("agy resume requires a conversation id; use --thread <uuid>")
	}
	if AgyBatch(o.Args) {
		return fmt.Errorf("bp open requires interactive agy; use bp run agy for native commands")
	}
	for i := 0; i < len(o.Args); i++ {
		name, _, inline := strings.Cut(o.Args[i], "=")
		switch name {
		case "--continue", "-c", "--conversation", "--resume", "-r":
			return fmt.Errorf("use bp open --thread <uuid> to select an agy conversation")
		case "-i", "--prompt-interactive", "--":
			return fmt.Errorf("bp open supplies the agy startup prompt; use bp run agy for a custom prompt")
		}
		if !strings.HasPrefix(name, "-") {
			return fmt.Errorf("unexpected agy argument; use bp run agy for native commands")
		}
		if AgyValueFlags[name] && !inline {
			i++
			if i == len(o.Args) {
				return fmt.Errorf("agy %s requires a value", name)
			}
		}
	}
	return nil
}

// The login picker is a live process, but never a destination for input.
func AgyBlock(pane string) string {
	if strings.Contains(pane, "Select login method:") || strings.Contains(pane, "You are currently not signed in") {
		return "Antigravity needs sign-in"
	}
	return ""
}

// Only the last nonblank row can be bp's status line. A transcript quote
// above the editor never enables delivery.
func agyPhase(pane string) string {
	if !strings.Contains(pane, "bp agy") {
		return ""
	}
	lines := strings.Split(pane, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(ansiSeq.ReplaceAllString(lines[i], ""))
		if line == "" {
			continue
		}
		switch line {
		case "bp agy · idle":
			return "idle"
		case "bp agy · working":
			return "working"
		case "bp agy · blocked":
			return "blocked"
		}
		break
	}
	return ""
}

// The status callback knows about pending sends and permission requests,
// but not unsent keyboard input. Require a complete bounded editor too.
func agyComposerBox(pane string) (string, int, bool) {
	if agyPhase(pane) == "" || AgyBlock(pane) != "" {
		return "", -1, false
	}
	rows := strings.Split(strings.TrimRight(pane, " \r\t\n"), "\n")
	bottom := -1
	for i := len(rows) - 2; i >= 0 && i >= len(rows)-5; i-- {
		raw := strings.TrimSpace(ansiSeq.ReplaceAllString(rows[i], ""))
		if isComposerBorder(raw) && len([]rune(raw)) >= 12 {
			bottom = i
			break
		}
		if raw != "" && !strings.HasPrefix(raw, "? for shortcuts") && (!strings.Contains(raw, " · ") || strings.Contains(strings.ToLower(raw), "esc")) {
			return "", -1, false
		}
	}
	for top := bottom - 2; top >= 0 && bottom-top <= composerBoxMaxRows; top-- {
		if !isComposerBorder(strings.TrimSpace(ansiSeq.ReplaceAllString(rows[top], ""))) {
			continue
		}
		body := make([]string, 0, bottom-top)
		for i := top + 1; i < bottom; i++ {
			line := strings.TrimSpace(StripDim(rows[i]))
			if i == top+1 {
				if !strings.HasPrefix(line, ">") && !strings.HasPrefix(line, "❯") && !strings.HasPrefix(line, "›") {
					return "", -1, false
				}
				line = strings.TrimSpace(string([]rune(line)[1:]))
			}
			body = append(body, line)
		}
		return strings.TrimSpace(strings.Join(body, "\n")), top, true
	}
	return "", -1, false
}

func AgyReady(pane string) bool {
	if agyPhase(pane) != "idle" {
		return false
	}
	_, _, ok := agyComposerBox(pane)
	return ok
}
