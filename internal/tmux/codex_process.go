package tmux

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"blueprint/internal/userhome"
)

// CodexProcess contains connection hints only. A remote TUI's argv is not
// evidence of the model, token usage, or execution policy of its server.
type CodexProcess struct {
	Home, ThreadID, Remote string
	Observed               bool // native Codex argv was read; an empty Remote means embedded
}

var codexProcessValueFlags = map[string]bool{
	"-m": true, "--model": true,
	"-c": true, "--config": true,
	"-C": true, "--cd": true,
	"-p": true, "--profile": true,
	"-s": true, "--sandbox": true,
	"-a": true, "--ask-for-approval": true,
	"--remote": true, "--add-dir": true,
	"--enable": true, "--disable": true,
	"-i": true, "--image": true,
	"--local-provider": true,
}

func CodexProcessInfo(pid int) CodexProcess {
	return codexProcessInfo(pid, "/proc")
}

func codexProcessInfo(pid int, procRoot string) CodexProcess {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		// Unknown home leaves Home empty (callers treat that as no Codex
		// home) instead of a relative ".codex".
		if user, err := userhome.Dir(); err == nil {
			home = filepath.Join(user, ".codex")
		}
	}
	result := CodexProcess{Home: home}
	pids := []int{pid}
	for i := 0; i < len(pids) && i < 16; i++ {
		p := strconv.Itoa(pids[i])
		if pids[i] <= 0 {
			continue
		}
		env, _ := os.ReadFile(filepath.Join(procRoot, p, "environ"))
		for _, entry := range strings.Split(string(env), "\x00") {
			key, value, _ := strings.Cut(entry, "=")
			if key == "CODEX_HOME" && value != "" {
				result.Home = value
			}
		}
		data, commandErr := os.ReadFile(filepath.Join(procRoot, p, "cmdline"))
		executable, executableErr := os.Readlink(filepath.Join(procRoot, p, "exe"))
		native := executableErr == nil && filepath.Base(strings.TrimSuffix(executable, " (deleted)")) == "codex"
		if native && commandErr == nil && len(data) > 0 {
			// Wrapper/tool descendants cannot override the native CLI's mode.
			result.ThreadID, result.Remote, result.Observed = "", "", true
		}
		args := strings.Split(string(data), "\x00")
		inResume := false
		skipValue := false
		for j := 1; j < len(args); j++ {
			arg := args[j]
			if arg == "" {
				continue
			}
			if arg == "--remote" && j+1 < len(args) {
				result.Remote = args[j+1]
				j++
				continue
			}
			if strings.HasPrefix(arg, "--remote=") {
				result.Remote = strings.TrimPrefix(arg, "--remote=")
				continue
			}
			if skipValue {
				skipValue = false
				continue
			}
			if arg == "--" {
				if inResume && j+1 < len(args) && codexThreadID.MatchString(args[j+1]) && result.ThreadID == "" {
					result.ThreadID = args[j+1]
				}
				break
			}
			if strings.HasPrefix(arg, "-") {
				flag, _, inline := strings.Cut(arg, "=")
				if !inline && codexProcessValueFlags[flag] {
					skipValue = true
				}
				continue
			}
			if !inResume {
				if arg == "resume" {
					inResume = true
				}
				continue
			}
			if codexThreadID.MatchString(arg) && result.ThreadID == "" {
				result.ThreadID = arg
			}
			inResume = false
		}
		if native {
			return result
		}
		children, _ := os.ReadFile(filepath.Join(procRoot, p, "task", p, "children"))
		for _, child := range strings.Fields(string(children)) {
			n, _ := strconv.Atoi(child)
			if n > 0 {
				pids = append(pids, n)
			}
		}
	}
	return result
}

// CodexSocket resolves only local Unix endpoints; no server is started here.
func CodexSocket(home, endpoint string) string {
	if endpoint == "unix://" {
		return filepath.Join(home, "app-server-control", "app-server-control.sock")
	}
	if strings.HasPrefix(endpoint, "unix:///") {
		return strings.TrimPrefix(endpoint, "unix://")
	}
	return ""
}
