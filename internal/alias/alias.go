// Package alias keeps transition names: after an agent is renamed, scripts and
// units that still name the old agent keep reaching the new one until they
// are converted. An alias answers only for a name that is no longer an agent,
// so it can never take a live agent's messages, and it ends on its own.
package alias

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// MaxLife bounds an alias: it is a migration aid, not a second name.
const MaxLife = 90 * 24 * time.Hour

// Alias makes Old resolve to New until Until.
type Alias struct {
	Old     string    `json:"old"`
	New     string    `json:"new"`
	Until   time.Time `json:"until"`
	Created time.Time `json:"created"`
	Reason  string    `json:"reason,omitempty"`
}

// Path is where an installation keeps its aliases.
func Path(stateDir string) string { return filepath.Join(stateDir, "aliases.json") }

// Load returns every stored alias, expired ones included, sorted by old name.
// A missing file is no aliases.
func Load(stateDir string) ([]Alias, error) {
	data, err := os.ReadFile(Path(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []Alias
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", Path(stateDir), err)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Old < list[j].Old })
	return list, nil
}

// Active returns the aliases that have not ended at now.
func Active(stateDir string, now time.Time) ([]Alias, error) {
	list, err := Load(stateDir)
	if err != nil {
		return nil, err
	}
	var active []Alias
	for _, a := range list {
		if now.Before(a.Until) {
			active = append(active, a)
		}
	}
	return active, nil
}

// Resolve returns the alias for name at now, if one is active. The caller
// decides whether name is still an agent; Resolve only reads the store.
func Resolve(stateDir, name string, now time.Time) (Alias, bool, error) {
	active, err := Active(stateDir, now)
	if err != nil {
		return Alias{}, false, err
	}
	for _, a := range active {
		if a.Old == name {
			return a, true, nil
		}
	}
	return Alias{}, false, nil
}

// Set adds or replaces the alias for a.Old and drops aliases that have ended.
// An alias may not point at another alias's old name nor be the target of
// one, so a lookup never chains.
func Set(stateDir string, a Alias, now time.Time) error {
	list, err := Load(stateDir)
	if err != nil {
		return err
	}
	kept := list[:0]
	for _, other := range list {
		if other.Old == a.Old || !now.Before(other.Until) {
			continue
		}
		if other.Old == a.New {
			return fmt.Errorf("%s is itself an alias (of %s); point %s at the agent instead", a.New, other.New, a.Old)
		}
		if other.New == a.Old {
			return fmt.Errorf("%s is the target of the alias %s; an alias cannot chain", a.Old, other.Old)
		}
		kept = append(kept, other)
	}
	return save(stateDir, append(kept, a))
}

// Remove drops the alias for old; it reports whether one was stored.
func Remove(stateDir, old string) (bool, error) {
	list, err := Load(stateDir)
	if err != nil {
		return false, err
	}
	kept := list[:0]
	found := false
	for _, a := range list {
		if a.Old == old {
			found = true
			continue
		}
		kept = append(kept, a)
	}
	if !found {
		return false, nil
	}
	return true, save(stateDir, kept)
}

func save(stateDir string, list []Alias) error {
	sort.Slice(list, func(i, j int) bool { return list[i].Old < list[j].Old })
	if list == nil {
		list = []Alias{}
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(stateDir, ".aliases-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o640); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), Path(stateDir))
}

// ParseLife reads an alias lifetime: whole days ("14d") or a Go duration
// ("36h"), positive and at most MaxLife.
func ParseLife(text string) (time.Duration, error) {
	var d time.Duration
	if days, ok := strings.CutSuffix(strings.TrimSpace(text), "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: expected e.g. 14d or 36h", text)
		}
		d = time.Duration(n) * 24 * time.Hour
	} else {
		parsed, err := time.ParseDuration(strings.TrimSpace(text))
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: expected e.g. 14d or 36h", text)
		}
		d = parsed
	}
	if d <= 0 || d > MaxLife {
		return 0, fmt.Errorf("duration %q must be positive and at most 90d", text)
	}
	return d, nil
}
