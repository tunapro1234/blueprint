package msgq

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"blueprint/internal/messagetext"
	bptmux "blueprint/internal/tmux"
)

// BatchInfo is carried by every record that went into a target as part of one
// combined paste (see Queue.Batch). Every member holds the same value. It is
// enough to rebuild the exact combined text after a restart or from another
// process: the member ids in paste order name the records, each member's wire
// is rendered the way dispatch renders it, and Hash proves the rebuild is the
// text that was pasted. A rebuild that does not match the hash is never used to
// press a key.
type BatchInfo struct {
	// ID names the combined paste. It is part of the pasted text (header and
	// every separator), so no two combined texts share a prefix.
	ID string `json:"id"`
	// Members are the record ids in paste order, the first one included.
	Members []string `json:"members"`
	// Hash is the hex SHA-256 of the combined text.
	Hash string `json:"hash"`
	// At is the unix time the combined text was about to be pasted. The
	// witness window of the members runs from here, so every member of one
	// paste settles in the same pass.
	At float64 `json:"at"`
	// Highlight is the header's suffix naming members from highlighted
	// senders ("; from whatsapp: message 2, 4"), or "" for none. It is fixed
	// when the paste is formed and every rebuild reads it from here, never
	// from the config of the process doing the rebuild. A record without it
	// rebuilds to the plain header, as written by bp before the field.
	Highlight string `json:"highlight,omitempty"`
}

// BatchConfig turns combined delivery on and bounds it. The zero value is off,
// and off is exactly the old behaviour: one record per paste, one paste per
// target per pass.
type BatchConfig struct {
	Enabled bool
	// MaxMessages bounds the members of one paste, the head included.
	MaxMessages int
	// MaxBytes bounds the combined text, header and separators included.
	MaxBytes int
	// Targets, when not empty, limits combined pastes to these agents (exact
	// names). Every other target gets one record per paste.
	Targets []string
	// Highlight lists the sender labels (exact) whose messages the header
	// names, so they stand out among agent traffic. Nil or empty: none. The
	// config supplies messagetext.HumanChannels when it does not say.
	Highlight []string
}

// covers reports whether combined pastes may go to target.
func (c BatchConfig) covers(target string) bool {
	if len(c.Targets) == 0 {
		return true
	}
	for _, name := range c.Targets {
		if name == target {
			return true
		}
	}
	return false
}

const (
	// DefaultBatchMaxMessages and DefaultBatchMaxBytes are used when the
	// config enables batching without saying how much.
	DefaultBatchMaxMessages = 10
	DefaultBatchMaxBytes    = 12000
)

// On disk, only the FIRST member of a batch carries noRepaste. The others are
// written as ordinary pending records that also carry the batch field, and
// read() turns the batch field back into noRepaste. A bp that knows batches
// therefore treats every member as never-to-be-pasted-again; a bp that does
// not (an older binary during an upgrade or after a rollback) ignores the
// batch field and sees the head as one unverified message and the rest as
// messages still to send. Its worst case is then a second copy of a member the
// transcript witness failed to find — with an ordinary pending record saying
// so — rather than members stranded as never-paste-again behind a combined
// text it cannot recognise, which would close them unconfirmed and never
// delivered.
func onDisk(message Message) Message {
	message.Fmt = recordFormat
	if message.Batch != nil && len(message.Batch.Members) > 0 && message.ID != message.Batch.Members[0] {
		message.NoRepaste = false
	}
	return message
}

// fromDisk is onDisk's inverse, applied by read().
func fromDisk(message Message) Message {
	if message.Batch != nil {
		message.NoRepaste = true
	}
	return message
}

// batchHeader and batchSeparator are bp's own words in a combined paste. Both
// carry the batch id, so two combined texts differ from their first line and a
// member's separator plus its text identifies that member inside THIS paste.
func batchHeader(id string, n int, highlight string) string {
	return fmt.Sprintf("[batch %s: %d messages delivered together%s]", id, n, highlight)
}

// highlightNote is the header suffix for members whose sender is in labels:
// "; from <label>: message 2, 4" per label, labels in order of first
// appearance, positions 1-based as in the separators. "" when none is.
func highlightNote(froms, labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	wanted := map[string]bool{}
	for _, label := range labels {
		wanted[label] = true
	}
	var order []string
	positions := map[string][]string{}
	for i, from := range froms {
		if !wanted[from] {
			continue
		}
		if _, seen := positions[from]; !seen {
			order = append(order, from)
		}
		positions[from] = append(positions[from], strconv.Itoa(i+1))
	}
	var b strings.Builder
	for _, label := range order {
		b.WriteString("; from " + label + ": message " + strings.Join(positions[label], ", "))
	}
	return b.String()
}

func batchSeparator(id string, i, n int) string {
	return fmt.Sprintf("[message %d of %d, batch %s]", i, n, id)
}

// combineWires is THE combined text. It must stay byte-for-byte stable: the
// transcript witness finds each member inside it, recovery recognises it in a
// composer, and BatchInfo.Hash was taken over it. Each member keeps its wire
// verbatim, sender prefix included, so every part stays attributable.
func combineWires(id, highlight string, wires []string) string {
	var b strings.Builder
	b.WriteString(batchHeader(id, len(wires), highlight))
	for i, wire := range wires {
		b.WriteString("\n\n")
		b.WriteString(batchSeparator(id, i+1, len(wires)))
		b.WriteString("\n")
		b.WriteString(wire)
	}
	return b.String()
}

// CombinedText is the text one combined paste puts into a pane, for readers
// outside the queue (tests of the transcript witness).
func CombinedText(id, highlight string, wires []string) string {
	return combineWires(id, highlight, wires)
}

func batchHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// newBatchID names a combined paste after its head, its size and a short hash
// of its members and paste time, so even a head that leads a second batch (its
// first one was refused before any keystroke) gets a different id.
func newBatchID(head string, ids []string, at time.Time) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d", strings.Join(ids, ","), at.UnixNano())))
	return fmt.Sprintf("b%s.%d.%s", strings.TrimPrefix(head, "q"), len(ids), hex.EncodeToString(sum[:3]))
}

// memberProbe is a member's separator followed by its text: a substring of the
// combined paste that only THIS member of THIS batch produces. The transcript
// holding it proves the member was in that prompt.
func memberProbe(info BatchInfo, id, wire string) (string, bool) {
	for i, member := range info.Members {
		if member == id {
			return MemberText(info.ID, i+1, len(info.Members), wire), true
		}
	}
	return "", false
}

// MemberText is member i (1-based) of n as it appears inside combined paste
// id: its separator line, then its text.
func MemberText(id string, i, n int, wire string) string {
	return batchSeparator(id, i, n) + "\n" + wire
}

// witnessed asks the transcript witness about one record. A single record is
// looked for by its own text. A member of a combined paste is looked for ONLY
// by its probe (its separator and its text), which nothing but this paste
// produces: its own text alone could come from another prompt that quotes or
// repeats it, and would then close it as delivered while the combined paste
// still sits in the composer.
func (q *Queue) witnessed(rec record) bool {
	if q.Witness == nil || rec.renderErr != nil {
		return false
	}
	if rec.Batch != nil {
		return q.witnessMembers(rec.To, *rec.Batch, []record{rec})[rec.ID]
	}
	return q.Witness(rec.To, rec.Wire(), time.Unix(0, int64(rec.TS*1e9)))
}

// witnessedIn is witnessed with this pass's answer for combined pastes: the
// members of one paste are asked about together, once per pass (see
// batchWitnessed).
func (q *Queue) witnessedIn(line *lineState, rec record) bool {
	if rec.Batch == nil || line == nil || q.Witness == nil || rec.renderErr != nil {
		return q.witnessed(rec)
	}
	return q.batchWitnessed(line, *rec.Batch, rec.To)[rec.ID]
}

// batchWitnessed asks the witness about every pending member of one combined
// paste in this line, once per pass, and remembers the answer for the pass.
// With Queue.WitnessAll that is one transcript read for the whole paste.
func (q *Queue) batchWitnessed(line *lineState, info BatchInfo, to string) map[string]bool {
	if seen, ok := line.batchSeen[info.ID]; ok {
		return seen
	}
	seen := q.witnessMembers(to, info, line.records)
	if line.batchSeen == nil {
		line.batchSeen = map[string]map[string]bool{}
	}
	line.batchSeen[info.ID] = seen
	return seen
}

// witnessMembers asks the witness, in one call where it can, which of recs
// (the members of combined paste info among them) the transcript has by their
// probes. The window runs from the paste.
func (q *Queue) witnessMembers(to string, info BatchInfo, recs []record) map[string]bool {
	seen := map[string]bool{}
	var ids, probes []string
	for _, rec := range recs {
		if rec.renderErr != nil || rec.Batch == nil || rec.Batch.ID != info.ID {
			continue
		}
		if probe, ok := memberProbe(info, rec.ID, rec.Wire()); ok {
			ids, probes = append(ids, rec.ID), append(probes, probe)
		}
	}
	found := q.witnessAll(to, probes, time.Unix(0, int64(info.At*1e9)))
	for i, id := range ids {
		seen[id] = found[i]
	}
	return seen
}

// witnessAll answers for several texts to one target: through WitnessAll when
// the queue has it (one read of the transcript), otherwise one Witness call
// per text.
func (q *Queue) witnessAll(to string, texts []string, since time.Time) []bool {
	found := make([]bool, len(texts))
	if len(texts) == 0 || q.Witness == nil {
		return found
	}
	if q.WitnessAll != nil {
		if all := q.WitnessAll(to, texts, since); len(all) == len(texts) {
			return all
		}
	}
	for i, text := range texts {
		found[i] = q.Witness(to, text, since)
	}
	return found
}

// batchWithdrawnNote is added to a combined paste's reason once one of its
// members was canceled after the paste: the composer copy still carries that
// member's text, so bp presses no key on it any more.
const batchWithdrawnNote = "a message in this combined paste was canceled afterwards, so bp presses no key on it"

// batchSubmittedReason is what the remaining members of a combined paste say
// once the transcript has another member: the prompt was submitted, so no key
// may touch any copy of it again (a copy in the composer now could only be a
// recalled prompt, and Enter would deliver everything twice).
const batchSubmittedReason = "pasted as one prompt with other messages, and the transcript already has one of them, so the prompt was submitted; bp presses no key on it and will not paste it again; waiting for the transcript witness to find this one"

// batchHeldReason is what the members of a combined paste say while their
// records no longer match what was pasted and the composer is not empty.
const batchHeldReason = "pasted as one prompt with other messages, but the records no longer match what was pasted; bp presses no key on that paste; each message is sent again on its own once the composer is empty, or this closes when the witness window ends"

// batchUnreadReason is what they say while the target's screen cannot be
// read: bp knows nothing about the composer, so it neither presses a key nor
// releases the records, and they close when the witness window ends.
const batchUnreadReason = "pasted as one prompt with other messages, but the records no longer match what was pasted and the target's screen could not be read; bp presses no key on that paste; this closes when the witness window ends"

// batchUnmatchedNote is added to the hanging reason of such a paste.
const batchUnmatchedNote = "its records no longer match what was pasted, so bp pressed no key on it"

// batchReleasedReason is what a member says after its combined paste could no
// longer be verified (see releaseBatch).
func batchReleasedReason(id string) string {
	return fmt.Sprintf("released from combined paste %s: its records no longer match what was pasted, so bp presses no key on that paste; this message is sent again on its own unless the transcript already has it", id)
}

// unit is what one delivery put into a pane, seen from a later pass: a single
// record, or every still-pending member of one combined paste. Recovery acts
// on the unit as a whole — one composer text, one verdict, one status for all
// members — so a combined paste can never end with some members settled one way
// and the rest another by the same evidence.
type unit struct {
	// members are the pending records, paste order first; members[0] leads.
	members []record
	// wire is the exact text that went into the pane.
	wire string
	// known reports that wire is that text: always for a single record, and
	// for a combined paste when the member records named in BatchInfo rebuild
	// to BatchInfo.Hash, whether or not each still carries the batch.
	known bool
	// consistent reports that every member record still carries this batch.
	// A member that lost it was rewritten by something that does not know
	// combined pastes, so no key is pressed on the paste any more.
	consistent bool
	// act reports that keys may be pressed on wire. A combined paste one of
	// whose members was canceled afterwards may not be acted on.
	act bool
	// submitted reports that the transcript has a member of this combined
	// paste: the prompt went in, and no key may touch it again.
	submitted bool
	// alone reports that no other paste to this target is unresolved, which a
	// chip (it shows only a line count) needs before it can stand for wire.
	alone bool
}

func (u unit) lead() record { return u.members[0] }

func (u unit) batch() bool { return u.lead().Batch != nil }

func singleUnit(rec record) unit {
	return unit{members: []record{rec}, wire: rec.Wire(), known: true, consistent: true, act: true, alone: true}
}

// withReason returns the unit with every member carrying reason in memory.
func (u unit) withReason(reason string) unit {
	members := make([]record, len(u.members))
	for i, member := range u.members {
		member.Reason = reason
		members[i] = member
	}
	u.members = members
	return u
}

// rememberUnit is remember for every member.
func (q *Queue) rememberUnit(u unit, reason string, report func(string)) {
	for _, member := range u.members {
		q.remember(member.path, member.Message, reason, report)
	}
}

// updateUnit applies change to every member and writes it.
func (q *Queue) updateUnit(u unit, change func(*Message), report func(string)) {
	for _, member := range u.members {
		message := member.Message
		change(&message)
		q.update(member.path, message, report)
	}
}

// finishUnit closes every member with status.
func (q *Queue) finishUnit(u unit, status string, report func(string)) {
	for _, member := range u.members {
		if err := q.finish(member.path, member.Message, status); err != nil && report != nil {
			report(fmt.Sprintf("msgq: could not finish %s: %v", member.ID, err))
		}
	}
}

// witnessedUnit reports whether the transcript has EVERY member, asked afresh
// (it follows a keystroke, so this pass's earlier answer is stale). A single
// record asks exactly the question it always asked.
func (q *Queue) witnessedUnit(u unit) bool {
	if q.Witness == nil {
		return false
	}
	if !u.batch() {
		return q.witnessed(u.lead())
	}
	seen := q.witnessMembers(u.lead().To, *u.lead().Batch, u.members)
	for _, member := range u.members {
		if !seen[member.ID] {
			return false
		}
	}
	return true
}

// holdsExact is the composer test recovery may act on. A single record keeps
// the classifier's verdict (with its wide-character leniency); a combined
// paste needs its whole text, character for character, in a complete view.
func (u unit) holdsExact(pane string) bool {
	if u.batch() {
		return bptmux.ExactText(pane, u.wire)
	}
	return bptmux.ExactPaste(pane, []string{u.wire})
}

// holdsChip reports a Claude chip that may stand for wire. A chip shows only a
// line count, so for a combined paste it counts only while no other paste to
// this target is unresolved.
func (u unit) holdsChip(pane string) bool {
	if u.batch() && !u.alone {
		return false
	}
	return bptmux.ClaudeChipFor(pane, u.wire)
}

// unitOf forms the unit a NoRepaste record belongs to. For a combined paste it
// first lets the witness close every other pending member it can confirm,
// then takes the rest of them out of this pass (they are decided together,
// here) and rebuilds the pasted text.
func (q *Queue) unitOf(rec record, line *lineState, report func(string)) unit {
	if rec.Batch == nil {
		return singleUnit(rec)
	}
	info := *rec.Batch
	members := []record{rec}
	submitted := false
	for _, other := range line.records {
		if other.ID == rec.ID || other.Batch == nil || other.Batch.ID != info.ID || line.consumed[other.ID] {
			continue
		}
		line.consume(other)
		if other.renderErr == nil && (other.Cleanup || q.witnessedIn(line, other)) {
			q.settleDelivered(other, line, report)
			submitted = true
			continue
		}
		members = append(members, other)
	}
	line.consume(rec)
	text, known, consistent, act, delivered := q.batchText(info, line)
	return unit{
		members:    members,
		wire:       text,
		known:      known,
		consistent: consistent,
		act:        act,
		submitted:  submitted || delivered,
		alone:      !q.otherUnresolved(line, info.ID, members),
	}
}

// batchText rebuilds a combined paste from the records BatchInfo names:
// pending ones from this pass's line, closed ones from done/, each rendered
// the way dispatch renders it, whether or not it still carries the batch.
// known is true when every named record exists and the rebuild hashes to what
// was pasted; consistent when every one of them also still carries this
// batch; act is false when a member has been canceled since; delivered is
// true when a member closed as delivered.
func (q *Queue) batchText(info BatchInfo, line *lineState) (text string, known, consistent, act, delivered bool) {
	act, consistent = true, true
	if len(info.Members) < 2 {
		return "", false, false, false, false
	}
	same := func(m Message) bool {
		return m.Batch != nil && m.Batch.ID == info.ID && m.Batch.Hash == info.Hash && m.Batch.Highlight == info.Highlight
	}
	wires := make([]string, 0, len(info.Members))
	for _, id := range info.Members {
		var member record
		found := false
		for _, candidate := range line.records {
			if candidate.ID == id {
				member, found = candidate, true
				break
			}
		}
		if !found {
			if id == "" || filepath.Base(id) != id {
				return "", false, false, false, delivered
			}
			closed, err := read(filepath.Join(q.done(), id+".json"))
			if err != nil {
				return "", false, false, false, delivered
			}
			switch {
			case strings.HasPrefix(closed.Status, "canceled"):
				act = false
			case strings.HasPrefix(closed.Status, "delivered"):
				delivered = true
			}
			member = q.rendered("", closed)
		}
		if member.renderErr != nil {
			return "", false, false, false, delivered
		}
		if !same(member.Message) {
			consistent = false
		}
		wires = append(wires, member.Wire())
	}
	text = combineWires(info.ID, info.Highlight, wires)
	if batchHash(text) != info.Hash {
		return "", false, false, false, delivered
	}
	return text, true, consistent, act, delivered
}

// otherUnresolved reports whether this target has a pending record bp pasted
// and has not settled, other than the given batch: a no-repaste record whose
// file is still pending.
func (q *Queue) otherUnresolved(line *lineState, batchID string, members []record) bool {
	in := map[string]bool{}
	for _, member := range members {
		in[member.ID] = true
	}
	for _, rec := range line.records {
		if in[rec.ID] || !rec.NoRepaste || (batchID != "" && rec.Batch != nil && rec.Batch.ID == batchID) {
			continue
		}
		if _, err := os.Stat(rec.path); err == nil {
			return true
		}
	}
	return false
}

// releaseBatch turns the members of a combined paste that can no longer be
// verified (a member record lost its batch field, a member is gone, or the
// rebuild does not match the hash) back into ordinary pending records. It is
// called only once the composer is seen complete and empty with no chip, so
// nothing of that paste is left for a key to land on. Each member is pasted
// again on its own unless the transcript witness finds it first, and an older
// bp would treat the records the same way. A duplicate after a missed witness
// is possible; a member silently stranded is not.
func (q *Queue) releaseBatch(u unit, report func(string)) {
	id := u.lead().Batch.ID
	for _, member := range u.members {
		message := member.Message
		message.Batch, message.NoRepaste, message.UnverifiedAt, message.NextTry = nil, false, 0, 0
		message.Reason = batchReleasedReason(id)
		q.update(member.path, message, report)
	}
	if report != nil {
		report(fmt.Sprintf("msgq: combined paste %s can no longer be verified; released %d message(s) to be sent on their own unless the transcript has them", id, len(u.members)))
	}
}

// batchable reports whether a record may go into a combined paste at all.
// Everything that is not plain local traffic waiting its first turn goes
// alone, as it always did: forced and scheduled records, records bp already
// pasted or tried (NoRepaste, torn clears, attempts, backoff), records from
// outside this machine (whatever the framing wiring), commands, and texts the
// transcript witness could not find inside the combined prompt.
func (q *Queue) batchable(rec record) bool {
	if rec.renderErr != nil || rec.ForceBusy || rec.Kind != "" || rec.NotBefore != 0 || rec.NoRepaste ||
		rec.TornClears != 0 || rec.Attempts != 0 || rec.NextTry != 0 || rec.Cleanup || rec.Batch != nil || rec.Origin != nil {
		return false
	}
	if q.frameExternal(rec.Message) {
		return false
	}
	wire := rec.Wire()
	if messagetext.Validate(wire) != nil || messagetext.Label(rec.From) != nil || messagetext.Sender(rec.From) != nil {
		return false
	}
	if trimmed := strings.TrimSpace(wire); strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "!") {
		return false
	}
	return q.CanWitness != nil && q.CanWitness(wire)
}

// batchAllowed asks Queue.BatchGate and reports a refusal once per reason.
func (q *Queue) batchAllowed(report func(string)) bool {
	if q.BatchGate == nil {
		return true
	}
	reason := q.BatchGate()
	if reason == "" {
		q.batchGateLogged = ""
		return true
	}
	if reason != q.batchGateLogged && report != nil {
		report("msgq: combined delivery is on but suspended, messages go one per paste: " + reason)
	}
	q.batchGateLogged = reason
	return false
}

// collectBatch returns the records to paste together with head, head first,
// or nil when head goes alone. Only the records directly behind head in its
// line are considered, in line order, and the first one that may not join
// ends the batch. Everything the pass already established for head — the
// pane, the runtime, the binding — holds for them too, because they go into
// the same pane in the same paste. No batch starts while another paste to the
// target is unresolved: a later paste must never be mistaken for it.
func (q *Queue) collectBatch(head record, line *lineState, paneAnsi, binding string, report func(string)) []record {
	if !q.Batch.Enabled || !q.Batch.covers(head.To) || q.CanBatch == nil || q.Witness == nil || q.CanWitness == nil || binding == "" {
		return nil
	}
	if !q.batchable(head) || !bptmux.ComposerEmpty(paneAnsi) || !q.CanBatch(head.To, binding) {
		return nil
	}
	at := -1
	for i, rec := range line.records {
		if rec.ID == head.ID {
			at = i
			break
		}
	}
	if at < 0 || at+1 >= len(line.records) || q.otherUnresolved(line, "", []record{head}) {
		return nil
	}
	maxMessages, maxBytes := q.Batch.MaxMessages, q.Batch.MaxBytes
	if maxMessages <= 0 {
		maxMessages = DefaultBatchMaxMessages
	}
	if maxBytes <= 0 {
		maxBytes = DefaultBatchMaxBytes
	}
	members := []record{head}
	ids := []string{head.ID}
	wires := []string{head.Wire()}
	froms := []string{head.From}
	for _, follower := range line.records[at+1:] {
		if len(members) >= maxMessages || line.consumed[follower.ID] || !q.batchable(follower) {
			break
		}
		// A follower the transcript already has is delivered; its own turn in
		// this pass closes it. Pasting it again here would duplicate it.
		if q.witnessed(follower) {
			break
		}
		next := append(append([]string(nil), wires...), follower.Wire())
		nextIDs := append(append([]string(nil), ids...), follower.ID)
		nextFroms := append(append([]string(nil), froms...), follower.From)
		// The id deliverBatch mints later differs only in its hash, never in
		// its length, and the header's highlight depends only on the member
		// set, so the size test is exact.
		if len(combineWires(newBatchID(head.ID, nextIDs, q.Now()), highlightNote(nextFroms, q.Batch.Highlight), next)) > maxBytes {
			break
		}
		members, ids, wires, froms = append(members, follower), nextIDs, next, nextFroms
	}
	if len(members) < 2 || !q.batchAllowed(report) {
		return nil
	}
	return members
}

// deliverBatch pastes members as ONE prompt and gives every member the same
// outcome. Before the paste, every member is written as an intent (the binding
// and BatchInfo; see onDisk for how never-paste-again is stored), so a crash
// after the keystrokes can never lead to a second paste by this bp. After it:
//
//   - verified: every member is delivered;
//   - unverified: every member waits for the transcript witness, never to be
//     pasted again, and recovery treats them as one unit (unitOf);
//   - proven not delivered (a refusal before the paste, or a proof after it):
//     the followers get their records back unchanged and the head takes the
//     single-record path for that error, so the line runs as it did before;
//   - anything else: every member keeps its intent, as a single record does.
func (q *Queue) deliverBatch(ctx context.Context, target Target, members []record, binding string, line *lineState, report func(string)) {
	head := members[0]
	ids := make([]string, len(members))
	wires := make([]string, len(members))
	froms := make([]string, len(members))
	for i, member := range members {
		ids[i], wires[i], froms[i] = member.ID, member.Wire(), member.From
	}
	now := q.Now()
	id := newBatchID(head.ID, ids, now)
	highlight := highlightNote(froms, q.Batch.Highlight)
	wire := combineWires(id, highlight, wires)
	info := BatchInfo{ID: id, Members: ids, Hash: batchHash(wire), At: float64(now.UnixNano()) / 1e9, Highlight: highlight}
	withBatch := func(m Message) Message {
		batch := info
		batch.Members = append([]string(nil), ids...)
		m.Batch = &batch
		return m
	}
	for i, member := range members {
		intent := withBatch(member.Message)
		intent.NoRepaste, intent.Reason, intent.AttemptBinding = true, unverifiedReason, binding
		if err := writePending(member.path, intent); err != nil {
			// Nothing was pasted: put back what was already rewritten.
			for _, written := range members[:i] {
				if restoreErr := writePending(written.path, written.Message); restoreErr != nil && report != nil {
					report(fmt.Sprintf("msgq: could not restore %s after a failed batch intent: %v", written.ID, restoreErr))
				}
			}
			line.block(head.ID)
			if report != nil {
				report(fmt.Sprintf("msgq: send intent not durable for %s; no input sent: %v", member.ID, err))
			}
			return
		}
	}
	line.consume(members...)
	err := target.Send(ctx, head.To, wire)
	switch {
	case err == nil:
		line.delivered = head.ID
		for _, member := range members {
			message := withBatch(member.Message)
			message.AttemptBinding = binding
			if err := q.finish(member.path, message, "delivered"); err != nil {
				if report != nil {
					report(fmt.Sprintf("msgq: could not finish %s: %v", member.ID, err))
				}
				continue
			}
			if report != nil {
				report(fmt.Sprintf("delivered: %s -> %s (one prompt of %d, batch %s)", member.ID, member.To, len(members), id))
			}
		}
	case errors.Is(err, bptmux.ErrUnverified):
		line.delivered = head.ID
		if report != nil {
			if pane, capErr := target.Capture(ctx, head.To); capErr == nil {
				report(fmt.Sprintf("msgq: batch %s (%s) -> %s UNVERIFIED (%v); final screen rows:\n%s",
					id, strings.Join(ids, ", "), head.To, err, paneTail(pane, unverifiedSnapshotRows)))
			}
		}
		unverifiedAt := float64(q.Now().UnixNano()) / 1e9
		for _, member := range members {
			message := withBatch(member.Message)
			message.NoRepaste, message.Reason, message.NextTry = true, unverifiedReasonFor(err), 0
			message.UnverifiedAt, message.AttemptBinding = unverifiedAt, binding
			q.update(member.path, message, report)
			if report != nil {
				report(fmt.Sprintf("delivery UNVERIFIED: %s -> %s (one prompt of %d, batch %s); it will not be pasted again; waiting for the transcript witness",
					member.ID, member.To, len(members), id))
			}
		}
	case provenUndelivered(err):
		for _, follower := range members[1:] {
			if restoreErr := writePending(follower.path, follower.Message); restoreErr != nil && report != nil {
				// The follower keeps the batch while the head goes on alone: its
				// unit no longer matches (see batchText) and is released, never
				// acted on.
				report(fmt.Sprintf("msgq: could not restore %s after a refused batch: %v", follower.ID, restoreErr))
			}
		}
		message := head.Message
		message.AttemptBinding = binding
		q.sendFailed(ctx, target, head, message, binding, err, line, report)
	default:
		line.block(head.ID)
		if report != nil {
			report(fmt.Sprintf("msgq: could not send batch %s (%s): %v; every member keeps its never-paste-again intent", id, strings.Join(ids, ", "), err))
		}
	}
}

// provenUndelivered is the set of send errors that mean the text is not in the
// agent: refusals before any keystroke, and the proven failures after one.
func provenUndelivered(err error) bool {
	return isOwnedComposerRepairStop(err) || errors.Is(err, bptmux.ErrNotAgent) || errors.Is(err, bptmux.ErrTyping) ||
		errors.Is(err, bptmux.ErrBusy) || errors.Is(err, bptmux.ErrUsageLimited) || errors.Is(err, bptmux.ErrNotReady)
}

// batchNote is the clause a status or a notice adds for a combined paste.
func batchNote(m Message) string {
	if m.Batch == nil || len(m.Batch.Members) < 2 {
		return ""
	}
	return fmt.Sprintf("pasted as one prompt with %d other message(s): %s (batch %s)",
		len(m.Batch.Members)-1, strings.Join(otherMembers(m), ", "), m.Batch.ID)
}

func otherMembers(m Message) []string {
	var others []string
	for _, id := range m.Batch.Members {
		if id != m.ID {
			others = append(others, id)
		}
	}
	return others
}

// batchReleaseGrace is how long a combined paste whose records no longer
// match is left alone before its members are released (releaseBatch). It
// gives the transcript witness, which runs for every member on every pass,
// time to find a prompt that did go in.
const batchReleaseGrace = time.Minute

// batchLineHold is how a combined paste that is still pending holds its line
// after recoverBatch.
type batchLineHold int

const (
	// holdNone: every member closed; the paste holds nothing any more.
	holdNone batchLineHold = iota
	// holdHard: nothing else goes into the pane, a forced record included.
	holdHard
	// holdByComposer: no key will be pressed on this paste in this pass and it
	// is only waiting. If the composer is seen complete and empty, ordinary
	// records keep waiting behind it but a forced record may go in, as it may
	// past a single record in the same state; otherwise the hold is hard.
	holdByComposer
)

// recoverBatch is recoverUnit for a combined paste. It follows the single
// road with these differences, each of which exists because a combined text
// is long and holds other messages:
//
//   - nothing else goes into the pane while the paste may still be in the
//     composer; a forced record may pass only a paste that is only waiting
//     and whose composer is seen empty (holdByComposer);
//   - its composer tests are strict (unit.holdsExact, unit.holdsChip): no
//     wide-character leniency, no torn or related copies, and therefore no
//     torn-copy clear-and-resend;
//   - it presses no key on a paste that is not provably this one and still
//     open: once a member is in the transcript (submitted), when the member
//     records no longer match what was pasted (held, then released or
//     closed), and after a member was canceled (withdrawn).
func (q *Queue) recoverBatch(ctx context.Context, target Target, u unit, line *lineState, report func(string)) {
	rec := u.lead()
	switch q.recoverBatchUnit(ctx, target, u, report) {
	case holdHard:
		line.block(rec.ID)
	case holdByComposer:
		if pane, err := target.CaptureAnsi(ctx, rec.To); err == nil && bptmux.ComposerComplete(pane) && bptmux.ComposerEmpty(pane) {
			line.softBlock(rec.ID)
		} else {
			line.block(rec.ID)
		}
	}
}

func (q *Queue) recoverBatchUnit(ctx context.Context, target Target, u unit, report func(string)) batchLineHold {
	rec := u.lead()
	settled := func(closed bool, otherwise batchLineHold) batchLineHold {
		if closed {
			return holdNone
		}
		return otherwise
	}
	if u.submitted {
		q.rememberUnit(u, batchSubmittedReason, report)
		return settled(q.settleUnit(ctx, target, u.withReason(batchSubmittedReason), report), holdByComposer)
	}
	since := rec.UnverifiedAt
	if rec.Batch.At > since {
		since = rec.Batch.At
	}
	age := q.Now().Sub(time.Unix(0, int64(since*1e9)))
	if age < screenSettleGrace {
		return holdHard
	}
	if !u.known || !u.consistent {
		return q.holdUnmatchedBatch(ctx, target, u, age, report)
	}
	if reason := q.recoveryBlock(rec); reason != "" {
		q.rememberUnit(u, reason, report)
		settle := u
		if pane, err := target.CaptureAnsi(ctx, rec.To); err == nil && u.holdsExact(pane) {
			settle = u.withReason(hangingPasteReason + "; recovery blocked: " + reason)
		}
		return settled(q.settleUnit(ctx, target, settle, report), holdByComposer)
	}
	if u.act {
		submitted, err := q.finishHangingUnit(ctx, target, u)
		if err == nil && submitted {
			q.finishUnit(u, "delivered (hanging paste completed)", report)
			return holdNone
		}
		if errors.Is(err, bptmux.ErrSubmitUnconfirmed) && rec.Reason != enterPendingReason {
			unverifiedAt := float64(q.Now().UnixNano()) / 1e9
			q.updateUnit(u, func(message *Message) {
				message.Reason = enterPendingReason
				message.UnverifiedAt = unverifiedAt
			}, report)
			if report != nil {
				report(fmt.Sprintf("msgq: batch %s -> %s: Enter pressed on its hanging paste; waiting for the transcript witness", rec.Batch.ID, rec.To))
			}
			return holdHard
		}
	}
	if pane, err := target.CaptureAnsi(ctx, rec.To); err == nil && (u.holdsExact(pane) || (rec.Reason == enterPendingReason && u.holdsChip(pane))) {
		reason := hangingPasteReason
		if !u.act {
			reason += "; " + batchWithdrawnNote
		}
		q.rememberUnit(u, reason, report)
		return settled(q.settleUnit(ctx, target, u.withReason(reason), report), holdHard)
	}
	if rec.Reason == unverifiedReason || rec.Reason == pasteNotVisibleReason || rec.Reason == hangingPasteReason || rec.Reason == enterPendingReason {
		q.rememberUnit(u, unverifiedGoneReason, report)
		u = u.withReason(unverifiedGoneReason)
	}
	return settled(q.settleUnit(ctx, target, u, report), holdByComposer)
}

// holdUnmatchedBatch decides for a combined paste whose records no longer
// match what was pasted (a member lost the batch, a member is gone, or the
// rebuild no longer hashes to the paste). No key is ever pressed on it:
//
//   - for batchReleaseGrace the members only wait, so the witness can find a
//     prompt that did go in;
//   - after that, once the composer is seen complete and empty with no chip,
//     the members are released to be sent on their own (releaseBatch);
//   - while the composer still holds the whole paste verbatim, the members
//     close as hanging at once, with a notice to every sender;
//   - otherwise they keep waiting and close when the witness window ends,
//     as unconfirmed, leaving whatever is in the composer to bp qclear.
func (q *Queue) holdUnmatchedBatch(ctx context.Context, target Target, u unit, age time.Duration, report func(string)) batchLineHold {
	if age < batchReleaseGrace {
		q.rememberUnit(u, batchHeldReason, report)
		return holdHard
	}
	pane, err := target.CaptureAnsi(ctx, u.lead().To)
	if err != nil {
		// Nothing is known about the composer: no key, no release, and the
		// hold ends with the witness window like any unresolved paste.
		q.rememberUnit(u, batchUnreadReason, report)
		if q.settleUnit(ctx, target, u.withReason(batchUnreadReason), report) {
			return holdNone
		}
		return holdHard
	}
	if bptmux.ComposerComplete(pane) && bptmux.ComposerEmpty(pane) && !bptmux.Busy(pane) {
		q.releaseBatch(u, report)
		// The released records go in on a later pass, from a fresh capture.
		return holdHard
	}
	if u.known && u.holdsExact(pane) {
		reason := hangingPasteReason + "; " + batchUnmatchedNote
		q.rememberUnit(u, reason, report)
		if q.settleUnit(ctx, target, u.withReason(reason), report) {
			return holdNone
		}
		return holdHard
	}
	q.rememberUnit(u, batchHeldReason, report)
	if q.settleUnit(ctx, target, u.withReason(batchHeldReason), report) {
		return holdNone
	}
	return holdHard
}
