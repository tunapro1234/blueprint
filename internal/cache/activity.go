package cache

import "time"

// Activity is a live observation, independent of historical usage. Unknown
// blocks unattended delivery but must never be displayed as working or idle.
type Activity struct {
	BindingConflicts   []string   `json:"binding_conflicts,omitempty"`
	HistoricalBindings []string   `json:"historical_bindings,omitempty"`
	State              string     `json:"state"`
	Source             string     `json:"source"`
	Reason             string     `json:"reason,omitempty"`
	RecoveryHint       string     `json:"recovery_hint,omitempty"`
	ObservedAt         time.Time  `json:"observed_at"`
	LastEventAt        *time.Time `json:"last_event_at,omitempty"`
	ThreadID           string     `json:"thread_id,omitempty"`
	TranscriptPath     string     `json:"transcript_path,omitempty"`
	Binding            string     `json:"binding,omitempty"`
	LastTurnError      bool       `json:"last_turn_error,omitempty"`
	ScreenBusy         *bool      `json:"screen_busy,omitempty"`
	TurnBusy           *bool      `json:"turn_busy,omitempty"`
	// TurnOpenSince is when the turn still open in the transcript began (the
	// prompt or first record of it). TurnOpenSinceLowerBound marks a value read
	// from a tail window that began inside the turn: the turn is at least that
	// old.
	TurnOpenSince           *time.Time `json:"turn_open_since,omitempty"`
	TurnOpenSinceLowerBound bool       `json:"turn_open_since_lower_bound,omitempty"`
	DeliveryBlocked         bool       `json:"delivery_blocked"`
}
