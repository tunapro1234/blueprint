package claudeacct

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// AccountBlock keeps automatic switching away from one account for a while
// (bp account block): neither auto switching, a dead-login switch, a strategy
// switch nor the weekly-active keepalive choice picks it until Until. An
// explicit bp account switch N still may. It is kept in auto-state.json,
// keyed by the account's UUID so a re-login into another slot keeps it.
type AccountBlock struct {
	// Slot is the account's slot when it was blocked, for display.
	Slot   int       `json:"slot"`
	Email  string    `json:"email,omitempty"`
	Until  time.Time `json:"until"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason,omitempty"`
}

// Active reports whether the block still holds at now.
func (b *AccountBlock) Active(now time.Time) bool {
	return b != nil && now.Before(b.Until)
}

// blockKey is the auto-state key of a slot's block: the account UUID, or
// the slot number for an account stored without one.
func blockKey(s Slot) string {
	if s.AccountUUID != "" {
		return s.AccountUUID
	}
	return "slot:" + strconv.Itoa(s.Number)
}

// BlockFor returns the slot's active block, or nil.
func (st AutoState) BlockFor(s Slot, now time.Time) *AccountBlock {
	b, ok := st.Blocks[blockKey(s)]
	if !ok || !b.Active(now) {
		return nil
	}
	return &b
}

// blockedSlots lists the slot numbers blocked at now.
func blockedSlots(accounts *Accounts, state AutoState, now time.Time) map[int]AccountBlock {
	out := map[int]AccountBlock{}
	for _, s := range accounts.Slots {
		if b := state.BlockFor(s, now); b != nil {
			out[s.Number] = *b
		}
	}
	return out
}

// withoutBlocked is a copy of accounts in which the blocked slots, except
// keep, are not usable, so every strategy passes them over. keep is the
// active account: a block keeps auto switching from moving TO an account,
// it does not by itself move away from it.
func withoutBlocked(accounts *Accounts, blocked map[int]AccountBlock, keep int) *Accounts {
	if len(blocked) == 0 {
		return accounts
	}
	view := &Accounts{Version: accounts.Version, Active: accounts.Active, Slots: append([]Slot(nil), accounts.Slots...)}
	for i := range view.Slots {
		if _, ok := blocked[view.Slots[i].Number]; ok && view.Slots[i].Number != keep {
			view.Slots[i].Disabled = true
		}
	}
	return view
}

// blockedNote is the decision-reason suffix naming the blocked accounts
// other than the active one, or "".
func blockedNote(blocked map[int]AccountBlock, active int) string {
	var numbers []int
	for n := range blocked {
		if n != active {
			numbers = append(numbers, n)
		}
	}
	if len(numbers) == 0 {
		return ""
	}
	sort.Ints(numbers)
	parts := make([]string, 0, len(numbers))
	for _, n := range numbers {
		parts = append(parts, fmt.Sprintf("slot %d until %s", n, blocked[n].Until.Local().Format("2006-01-02 15:04")))
	}
	return " (blocked from auto switching: " + strings.Join(parts, ", ") + ")"
}

// BlockAccount keeps automatic switching away from the selected account for
// d (at most MaxAutoPause). A new block on the same account replaces the old
// one; expired blocks are dropped on the way.
func (m *Manager) BlockAccount(ctx context.Context, selector string, d time.Duration, reason string) (Slot, AccountBlock, error) {
	if d <= 0 || d > MaxAutoPause {
		return Slot{}, AccountBlock{}, errors.New("block duration out of range")
	}
	unlock, err := m.lockStore(ctx)
	if err != nil {
		return Slot{}, AccountBlock{}, err
	}
	defer unlock()
	accounts, err := m.Store.Load()
	if err != nil {
		return Slot{}, AccountBlock{}, err
	}
	slot, err := resolveSelector(accounts, selector)
	if err != nil {
		return Slot{}, AccountBlock{}, err
	}
	state, err := m.Store.LoadAutoState()
	if err != nil {
		return Slot{}, AccountBlock{}, err
	}
	now := m.now()
	pruneBlocks(&state, now)
	if state.Blocks == nil {
		state.Blocks = map[string]AccountBlock{}
	}
	block := AccountBlock{Slot: slot.Number, Email: slot.Email, Until: now.Add(d), At: now, Reason: strings.TrimSpace(reason)}
	state.Blocks[blockKey(*slot)] = block
	return *slot, block, m.Store.SaveAutoState(state)
}

// UnblockAccount ends the selected account's block early. It returns the
// block it ended, or nil when the account had no active block.
func (m *Manager) UnblockAccount(ctx context.Context, selector string) (Slot, *AccountBlock, error) {
	unlock, err := m.lockStore(ctx)
	if err != nil {
		return Slot{}, nil, err
	}
	defer unlock()
	accounts, err := m.Store.Load()
	if err != nil {
		return Slot{}, nil, err
	}
	slot, err := resolveSelector(accounts, selector)
	if err != nil {
		return Slot{}, nil, err
	}
	state, err := m.Store.LoadAutoState()
	if err != nil {
		return Slot{}, nil, err
	}
	now := m.now()
	ended := state.BlockFor(*slot, now)
	_, had := state.Blocks[blockKey(*slot)]
	delete(state.Blocks, blockKey(*slot))
	if !pruneBlocks(&state, now) && !had {
		return *slot, nil, nil
	}
	return *slot, ended, m.Store.SaveAutoState(state)
}

// pruneBlocks drops expired blocks and reports whether it dropped any.
func pruneBlocks(state *AutoState, now time.Time) bool {
	dropped := false
	for key, b := range state.Blocks {
		if !b.Active(now) {
			delete(state.Blocks, key)
			dropped = true
		}
	}
	if len(state.Blocks) == 0 {
		state.Blocks = nil
	}
	return dropped
}

// BlockLines describes the active blocks, one line each, by slot number.
func BlockLines(accounts *Accounts, state AutoState, now time.Time) []string {
	blocked := blockedSlots(accounts, state, now)
	numbers := make([]int, 0, len(blocked))
	for n := range blocked {
		numbers = append(numbers, n)
	}
	sort.Ints(numbers)
	var lines []string
	for _, n := range numbers {
		b := blocked[n]
		left := b.Until.Sub(now).Round(time.Minute)
		if left < time.Minute {
			left = time.Minute
		}
		line := fmt.Sprintf("slot %d BLOCKED from auto switching until %s (%s left", n, b.Until.Local().Format("2006-01-02 15:04"), formatPauseLeft(left))
		if b.Reason != "" {
			line += "; " + b.Reason
		}
		lines = append(lines, line+fmt.Sprintf("); bp account unblock %d ends it", n))
	}
	return lines
}
