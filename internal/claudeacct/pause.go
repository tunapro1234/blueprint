package claudeacct

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// MaxAutoPause bounds one pause of auto switching, so a forgotten pause
// cannot leave the fleet on one account for good.
const MaxAutoPause = 7 * 24 * time.Hour

// AutoPause is a pause of usage-based auto switching, kept in auto-state.json.
type AutoPause struct {
	Until  time.Time `json:"until"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason,omitempty"`
}

// Active reports whether the pause still holds at now.
func (p *AutoPause) Active(now time.Time) bool {
	return p != nil && now.Before(p.Until)
}

// ParsePauseDuration reads a pause length: a Go duration ("90m", "2h30m")
// or a whole number of days ("1d", "3d"). It must be positive and at most
// MaxAutoPause.
func ParsePauseDuration(text string) (time.Duration, error) {
	text = strings.TrimSpace(text)
	var d time.Duration
	if days, ok := strings.CutSuffix(text, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: expected e.g. 30m, 2h, 1h30m or 2d", text)
		}
		d = time.Duration(n) * 24 * time.Hour
	} else {
		parsed, err := time.ParseDuration(text)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: expected e.g. 30m, 2h, 1h30m or 2d", text)
		}
		d = parsed
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid duration %q: it must be positive", text)
	}
	if d > MaxAutoPause {
		return 0, fmt.Errorf("duration %q is longer than the %s limit; set claudeAccounts.autoSwitch to false to turn auto switching off for good", text, "7d")
	}
	return d, nil
}

// PauseAuto stops usage-based auto switching for d. A dead active login
// still switches (see AutoOnce). A new pause replaces an earlier one.
func (m *Manager) PauseAuto(ctx context.Context, d time.Duration, reason string) (AutoPause, error) {
	if d <= 0 || d > MaxAutoPause {
		return AutoPause{}, errors.New("pause duration out of range")
	}
	unlock, err := m.lockStore(ctx)
	if err != nil {
		return AutoPause{}, err
	}
	defer unlock()
	state, err := m.Store.LoadAutoState()
	if err != nil {
		return AutoPause{}, err
	}
	now := m.now()
	pause := AutoPause{Until: now.Add(d), At: now, Reason: strings.TrimSpace(reason)}
	state.Pause = &pause
	return pause, m.Store.SaveAutoState(state)
}

// ResumeAuto ends a pause early. It returns the pause it ended, or nil
// when none was active.
func (m *Manager) ResumeAuto(ctx context.Context) (*AutoPause, error) {
	unlock, err := m.lockStore(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	state, err := m.Store.LoadAutoState()
	if err != nil {
		return nil, err
	}
	ended := state.Pause
	if ended == nil {
		return nil, nil
	}
	state.Pause = nil
	if err := m.Store.SaveAutoState(state); err != nil {
		return nil, err
	}
	if !ended.Active(m.now()) {
		return nil, nil
	}
	return ended, nil
}

// PauseLine is the one-line description of an active pause, or "".
func PauseLine(state AutoState, now time.Time) string {
	if !state.Pause.Active(now) {
		return ""
	}
	p := state.Pause
	left := p.Until.Sub(now).Round(time.Minute)
	if left < time.Minute {
		left = time.Minute
	}
	line := fmt.Sprintf("auto switching PAUSED until %s (%s left", p.Until.Local().Format("2006-01-02 15:04"), formatPauseLeft(left))
	if p.Reason != "" {
		line += "; " + p.Reason
	}
	return line + "); a dead active login still switches; bp account auto resume ends it"
}

func formatPauseLeft(d time.Duration) string {
	if d >= 24*time.Hour {
		days := d / (24 * time.Hour)
		rest := (d % (24 * time.Hour)).Round(time.Hour)
		if rest == 24*time.Hour {
			days, rest = days+1, 0
		}
		if rest == 0 {
			return fmt.Sprintf("%dd", days)
		}
		return fmt.Sprintf("%dd%dh", days, rest/time.Hour)
	}
	h, m := d/time.Hour, (d%time.Hour)/time.Minute
	switch {
	case h == 0:
		return fmt.Sprintf("%dm", m)
	case m == 0:
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh%dm", h, m)
}
