package book

import "strings"

// CanBatch reports whether a combined paste (msgq delivery.batch) may go to an
// agent with this delivery binding. Only Claude Code is verified for it: its
// transcript stores the whole prompt as one user record, in which the witness
// finds every member's text (docs/message-delivery.md). The Codex witness
// compares whole messages, and Hermes and OpenCode have no transcript witness,
// so they keep single delivery.
func CanBatch(_ string, binding string) bool {
	return strings.HasPrefix(binding, "claude:")
}
