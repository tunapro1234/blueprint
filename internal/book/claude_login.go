package book

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"blueprint/internal/cache"
	"blueprint/internal/userhome"
)

// reasonLoginExpired is the queue reason of a Claude agent whose last request
// was refused for authentication. It is also the sentinel runtimeBlockReason
// keys on, so the two must agree.
const reasonLoginExpired = "target login expired; waiting for re-login"

// loginHoldCeiling bounds the login hold. The hold is released early by any
// evidence that the login works again (see applyClaudeLoginHold); the ceiling
// exists for the case none of that evidence reaches bp, for example a refusal
// that was transient and left the stored login untouched. After it, delivery
// behaves as it did before the hold existed, and the next refusal (if any)
// starts a new hold.
const loginHoldCeiling = time.Hour

// procRoot is where process information is read; tests point it elsewhere.
var procRoot = "/proc"

// applyClaudeLoginHold turns an idle Claude observation into a held one when
// the session's newest request was refused for authentication and nothing
// since says the login was renewed.
//
// Why: Claude Code 2.1.332 no longer draws an expired login in the status
// footer that bptmux.AuthExpired reads. It answers each prompt with a synthetic
// "Login expired · Please run /login" message, closes the turn and waits at an
// empty composer, which every screen gate reads as a healthy idle pane. On the
// night this was measured (28-29 Nov 2026, about 11 hours) bp delivered 18
// queued messages into such panes; each one was recorded as delivered and
// answered only by that error, so its sender had to resend it after the
// re-login. Held, the message arrives as a fresh prompt once the login works.
//
// The evidence comes from the transcript, not the screen: a main-chain
// assistant record with isApiErrorMessage and error "authentication_failed"
// that no real answer followed (scanTurn). The hold ends on the first of:
//   - a real answer in the transcript (the scan forgets the failure);
//   - the credentials file of the pane's Claude configuration directory
//     written after the failure (a /login, an account switch, a token refresh
//     by another session sharing the login);
//   - loginHoldCeiling after the failure.
//
// When the credentials file cannot be found (no Claude process in the pane, a
// platform that keeps the login elsewhere) there is no way to see the login
// come back, so nothing is held: that is the behaviour before this gate.
func applyClaudeLoginHold(a *cache.Activity, panePID int, now time.Time) bool {
	if a == nil || a.State != "idle" || a.Reason != "" || a.TranscriptPath == "" {
		return false
	}
	scan, err := readTurnScan(a.TranscriptPath)
	if err != nil || scan.authFailedAt.IsZero() || now.Sub(scan.authFailedAt) > loginHoldCeiling {
		return false
	}
	home, ok := claudeConfigHome(procRoot, panePID)
	if !ok {
		return false
	}
	info, err := os.Stat(filepath.Join(home, ".credentials.json"))
	if err != nil || info.ModTime().After(scan.authFailedAt) {
		return false
	}
	a.State, a.Source, a.Reason = "blocked", "transcript", reasonLoginExpired
	return true
}

// claudeConfigHome finds the Claude process under a pane's process and returns
// the configuration directory it runs with: its CLAUDE_CONFIG_DIR, else
// $HOME/.claude from its own environment, else this user's ~/.claude. Only
// launch wrappers are descended into, as in bptmux.ClaudeProcessSession.
func claudeConfigHome(root string, panePID int) (string, bool) {
	pids := []int{panePID}
	seen := map[int]bool{}
	for i := 0; i < len(pids) && i < 32; i++ {
		pid := pids[i]
		if pid <= 0 || seen[pid] {
			continue
		}
		seen[pid] = true
		base := filepath.Join(root, strconv.Itoa(pid))
		comm, err := os.ReadFile(filepath.Join(base, "comm"))
		if err != nil {
			continue
		}
		switch strings.TrimSpace(string(comm)) {
		case "claude":
			environ, err := os.ReadFile(filepath.Join(base, "environ"))
			if err != nil {
				return "", false
			}
			home := ""
			for _, entry := range bytes.Split(environ, []byte{0}) {
				name, value, ok := strings.Cut(string(entry), "=")
				if !ok || value == "" {
					continue
				}
				switch name {
				case "CLAUDE_CONFIG_DIR":
					return value, true
				case "HOME":
					home = filepath.Join(value, ".claude")
				}
			}
			if home == "" {
				dir, err := userhome.Dir()
				if err != nil {
					return "", false
				}
				home = filepath.Join(dir, ".claude")
			}
			return home, true
		case "sh", "bash", "zsh", "fish", "dash", "bwrap", "node":
			children, _ := os.ReadFile(filepath.Join(base, "task", strconv.Itoa(pid), "children"))
			for _, child := range strings.Fields(string(children)) {
				if n, err := strconv.Atoi(child); err == nil && n > 0 {
					pids = append(pids, n)
				}
			}
		}
	}
	return "", false
}

// turnInProgress is the detail a plain working reason carries: since when the
// open turn has been running, at minute resolution so that a held record's
// reason changes once per turn, not on every pass.
func turnInProgress(a *cache.Activity) string {
	if a == nil || a.TurnOpenSince == nil || a.TurnOpenSince.IsZero() {
		return " (turn in progress)"
	}
	since := a.TurnOpenSince.Local()
	observed := a.ObservedAt.Local()
	if observed.IsZero() {
		observed = time.Now()
	}
	layout := "15:04"
	if since.Year() != observed.Year() || since.YearDay() != observed.YearDay() {
		layout = "Jan 2 15:04"
	}
	stamp := since.Format(layout)
	if a.TurnOpenSinceLowerBound {
		return " (turn in progress since " + stamp + " or earlier)"
	}
	return " (turn in progress since " + stamp + ")"
}
