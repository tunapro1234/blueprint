package msgq

import (
	"blueprint/internal/messagetext"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"blueprint/internal/safefile"
	bptmux "blueprint/internal/tmux"
)

type Message struct {
	ID   string  `json:"id"`
	To   string  `json:"to"`
	From string  `json:"from"`
	Msg  string  `json:"msg"`
	TS   float64 `json:"ts"`
	// Origin is receiver-authored provenance, distinct from display labels and
	// local hierarchy authority. Remote agent claims never establish authority.
	Origin *Origin         `json:"origin,omitempty"`
	Sender *SenderEvidence `json:"sender_evidence,omitempty"`
	// Reason says WHY the message is still waiting, in words the operator can act
	// on ("composer contains an unreadable paste (chip)"). It is refreshed on every
	// dispatch pass that has to skip the target, and cleared when the pane frees
	// up. Empty means the plain, uninformative-but-honest "still busy": either the
	// record predates this field, or nobody has looked at the pane yet. An empty
	// value therefore keeps the old output exactly as it was.
	//
	// It exists because the worst version of this queue is the SILENT one: a
	// message sat for four days behind bp's own hanging paste while `bp qstat`
	// reported "is still busy" at an idle agent. A reason turns that into a
	// one-glance fix.
	Reason string `json:"reason,omitempty"`
	// LastWaitReason preserves diagnostics after successful delivery without
	// presenting an obsolete wait as the message's current state.
	LastWaitReason string  `json:"last_wait_reason,omitempty"`
	Status         string  `json:"status,omitempty"`
	Finished       float64 `json:"finished,omitempty"`
	// Attempts counts the deliveries that came back as PROVEN failures
	// (bptmux.ErrNotReady). It exists to bound them: the same message was pasted
	// into the same pane every 30 seconds for as long as the screen kept
	// producing that verdict (q163159804, 2026-08-15). Three tries is where bp
	// stops trusting the screen and waits for the transcript instead.
	Attempts int `json:"attempts,omitempty"`
	// NoRepaste marks a record that must NEVER be pasted again, whatever the
	// pane looks like. It is set when the text may already be in the agent
	// (an unverified injection) or when repeated attempts could not be verified.
	// Such a record is not closed either: only the transcript witness may settle
	// it, or the timeout below. It is the single flag that separates "we do not
	// know" from "we know it failed".
	NoRepaste      bool   `json:"noRepaste,omitempty"`
	AttemptBinding string `json:"attempt_binding,omitempty"`
	// UnverifiedAt is when the last paste of this record ended unverified. A
	// screen read inside screenSettleGrace of it is not evidence either way:
	// a loaded TUI can show the submitted text in its composer for seconds.
	UnverifiedAt float64 `json:"unverified_at,omitempty"`
	// UnverifiedCause is the error the last unverified paste ended with, and
	// UnverifiedScreen the bottom rows of the target's screen at that moment.
	// Reason is rewritten as the record ages, so without these a record closed
	// fifteen minutes later no longer says which check failed or what the pane
	// showed; four forced WhatsApp deliveries were lost that way before anyone
	// could tell them apart (2026-11-30).
	UnverifiedCause  string `json:"unverifiedCause,omitempty"`
	UnverifiedScreen string `json:"unverifiedScreen,omitempty"`
	// TornClears counts the times bp erased a MUTILATED copy of this message from
	// the target's composer and allowed it to be sent again. Bounded by
	// tornClearMax: a paste that tears repeatedly is a pane problem, not
	// something a retry loop should keep feeding.
	TornClears int `json:"tornClears,omitempty"`
	// Notified records that the SENDER has been told this delivery could not be
	// verified, so the notice goes out exactly once.
	Notified bool `json:"notified,omitempty"`
	// NextTry is the unix time before which no further Send is attempted
	// (exponential backoff after a proven failure). The transcript witness still
	// runs on every pass — waiting to retry is not waiting to notice.
	NextTry float64 `json:"nextTry,omitempty"`
	// ComposerClearFailures and ComposerClearSignature throttle repeated failures
	// while repairing this record's own paste in the same target pane. They do not
	// change delivery evidence, record status, or the existing proven-failure
	// attempt budget.
	ComposerClearFailures  int    `json:"composerClearFailures,omitempty"`
	ComposerClearSignature string `json:"composerClearSignature,omitempty"`
	// Cleanup is legacy proof that the transcript already confirmed delivery.
	// Such pending records are finalized without touching any current composer.
	Cleanup bool `json:"cleanup,omitempty"`
	// ForceBusy marks a record whose sender KNOWS the target is busy and wants it
	// delivered anyway (bp msg --force-busy). It is a queue flag and nothing else:
	// the record is delivered by the ordinary dispatch pass, under the ordinary
	// pane lock, so the plumbing that needs to jump a busy agent — the WhatsApp
	// bridge carrying Tuna's own messages — no longer has to become a second
	// writer into the pane, which is what it was doing before.
	//
	// What the flag buys is exactly one gate: the busy refusal. Every other
	// protection still applies to it, because those protect what is in the
	// COMPOSER (somebody's half-written line, an unreadable paste chip, our own
	// hanging text) rather than the agent's concentration.
	ForceBusy bool `json:"forceBusy,omitempty"`
	// ForcedAt is the unix time a force record's text reached the pane. It exists
	// for the record BEHIND it: a second forced message must not be pasted into
	// the same TUI window while the first one may still be sitting there
	// unsubmitted, so a follower waits for the witness or, failing that, for
	// forceCooldown measured from this moment.
	ForcedAt float64 `json:"forcedAt,omitempty"`
	// Kind marks a record that is not ordinary traffic. KindAnnounce is one
	// target's copy of a spread announcement (bp announce): its NotBefore is a
	// slot, and when the slot comes the target is asked again whether it is
	// still warm (see Queue.DeferCold). Empty is an ordinary message.
	Kind string `json:"kind,omitempty"`
	// NotBefore is the unix time before which the record is HELD: no pass
	// touches it and it costs no attempt. A hold never delays other traffic:
	// when the same target has any record that is not held, the held ones are
	// released and the line runs in ordinary send order (see HeldUntil and
	// dispatch). Zero, and every record written before the field existed,
	// means not held. An older bp ignores the field and delivers at once.
	NotBefore float64 `json:"notBefore,omitempty"`
	// Batch is set on every record that went into its target as part of ONE
	// combined paste (Queue.Batch). Each member keeps its own id, status and
	// witness verdict; Batch is what lets recovery rebuild the exact text that
	// was pasted. Nil, and every record written before the field existed, means
	// the record was pasted on its own.
	Batch *BatchInfo `json:"batch,omitempty"`
	// Fmt is stamped on every record this bp writes (recordFormat). An older
	// bp drops it when it rewrites a record and never sets it on one it
	// creates, so a fresh record without it shows that an older bp is still
	// writing to this queue (see noteOlderWriters).
	Fmt int `json:"fmt,omitempty"`
	// wire is the body actually pasted into the pane: the raw Msg for a local
	// caller, or the guard-framed body for a record whose Origin crossed a trust
	// boundary. It is computed per dispatch pass by Queue.Render in
	// pendingRecords and is deliberately UNEXPORTED and unserialised, so
	// writePending, finish, done/ and messages.jsonl keep the raw Msg and replay
	// dedup is unchanged. Empty means "not rendered" (no Render set, or a
	// non-dispatch read); Wire() then falls back to Msg so display and status are
	// unaffected.
	wire string
}

// Wire returns the text to paste into the target pane and to look for when
// verifying delivery: the guard-framed body when Queue.Render produced one for
// this record's Origin, otherwise the raw Msg. Every delivery site — paste,
// witness, post-paste verification — uses Wire so they all agree on the exact
// bytes the agent received. Owner-facing notices, display and local-sender
// dedup keep Msg.
func (m Message) Wire() string {
	if m.wire != "" {
		return m.wire
	}
	return m.Msg
}

// frameExternal reports whether a record crossed a trust boundary, using the
// injected FrameExternal predicate. A queue with no guard wired (predicate nil)
// treats every record as local, so notices keep their old raw-head behaviour.
func (q *Queue) frameExternal(m Message) bool {
	if q.FrameExternal == nil {
		return false
	}
	return q.FrameExternal(m)
}

// SenderEvidence is captured by the local sending bp, separate from remote
// receiver-authored Origin. Context labels and thread claims confer no authority.
type SenderEvidence struct {
	Label     string `json:"label"`
	ThreadID  string `json:"thread_id,omitempty"`
	Parent    string `json:"parent,omitempty"`
	Source    string `json:"source"`
	Certain   bool   `json:"certain"`
	Authority bool   `json:"authority"`
	PID       int    `json:"pid"`
}

type Origin struct {
	Transport         string `json:"transport"`
	PeerID            string `json:"peer_id"`
	PeerAlias         string `json:"peer_alias"`
	ChannelID         string `json:"channel_id"`
	PeerAuthenticated bool   `json:"peer_authenticated"`
	AgentClaim        string `json:"agent_claim"`
	AgentVerified     bool   `json:"agent_verified"`
	ReportedThread    string `json:"reported_thread,omitempty"`
	ReportedSource    string `json:"reported_source,omitempty"`
	ReportedCertain   bool   `json:"reported_certain"`
}

type Queue struct {
	Root string
	// NoticeOwner is the configured coordinator/orchestrator session to use when
	// a sender label does not resolve to a live session.
	NoticeOwner string
	Sender      *SenderEvidence
	Now         func() time.Time
	// Witness, when set, reports whether a message has ALREADY reached the target
	// — read out of the agent's own transcript, not off the screen. Dispatch asks
	// it before pasting a queued message again, because a message can land
	// without the queue ever learning about it: the operator hand-delivered one
	// during the 2026-08 incident and the daemon pasted a second copy on top of
	// it. since is the moment the record was queued; only a later appearance in
	// the transcript counts, so an older, identical message cannot close a fresh
	// record.
	Witness func(to, text string, since time.Time) bool
	// CanWitness reports whether a text is one the Witness could ever recognise.
	// A message too short to identify (a "/compact") will never be closed by the
	// transcript, so keeping its record open "until the witness speaks" would
	// keep it open forever — those records must still take the old, immediate
	// outcome. The dependency runs this way round because msgq must not know what
	// a transcript is; the daemon binds book.CanWitness here.
	CanWitness func(text string) bool
	// WitnessAll, when set, is Witness for several texts to one target at
	// once, answered in order from one read of the transcript. Dispatch uses
	// it for the members of a combined paste; without it each text costs one
	// Witness call. It is used only alongside Witness.
	WitnessAll func(to string, texts []string, since time.Time) []bool
	// HasTranscript reports whether a TARGET has a transcript at all. A Hermes
	// pane keeps none, so its unverified records can never be confirmed — waiting
	// the witness window out on them is fifteen minutes of pure delay, and the
	// record sits in `bp q` looking like an open question that nobody can answer
	// (measured 2026-08-23: an operator hand-delivered five messages and the
	// records still read "pending", so the real ones could not be told apart).
	HasTranscript func(agent string) bool
	// TurnOpen is the second busy gate, and it exists because the first one has a
	// measured blind window: while a long answer is STREAMED the pane draws no
	// spinner, so bptmux.Busy reads idle for as long as the streaming lasts (147
	// seconds in the 2026-08-15 lab run). A message dispatched into that window is
	// pasted into a working agent. This one asks the target's own transcript
	// instead of the screen; the daemon binds book.TurnOpenProbe here. A queue
	// with no probe behaves exactly as before.
	// Binding identifies the verified runtime/thread/pane incarnation for recovery.
	Binding      func(to string) string
	RuntimeBlock func(to string, force bool) string
	TurnOpen     func(to string) bool
	// Render, when set, turns a stored record into the body that is actually
	// pasted into the pane. cmd/bp binds it to a guard framer so a record whose
	// Origin crossed a trust boundary is delivered wrapped in an untrusted-input
	// frame, while a local record is returned unchanged. It is called once per
	// record per dispatch pass in pendingRecords; a non-nil error is carried on
	// the record (renderErr) so dispatchRecord holds it and never pastes it raw,
	// while the dedup and display readers still see it. A nil Render leaves every
	// record's wire empty, so Wire() falls back to Msg and the queue behaves
	// exactly as before.
	Render func(Message) (string, error)
	// FrameExternal reports whether a record's Origin crossed a trust boundary,
	// i.e. the SAME decision Render makes, exposed as a plain predicate. It lets
	// owner-facing notices refuse to quote an external body raw (bp-guard D1)
	// without msgq importing guard. A nil predicate treats every record as local.
	FrameExternal func(Message) bool
	// DeferCold is asked about a spread announcement (KindAnnounce) whose slot
	// has come, before anything touches the pane. It answers true after it has
	// moved the message to the target's offline spool because the target is no
	// longer warm, or is closed: an announcement never wakes a cold agent, and a
	// cache can go cold while the record waits for its slot. The record is then
	// closed as StatusDeferredCold. An error holds the record for the next pass.
	// msgq does not know what a cache is; the daemon and the CLI bind
	// delivery.AnnounceDeferrer here. A nil hook pastes every due record.
	DeferCold func(Message) (bool, error)
	// PaneLock lets an in-process caller share its reentrant lock bookkeeping
	// with queue dispatch. Standalone daemon queues leave it unset and use flock.
	// Reentrancy is per process, so a caller that types from several goroutines
	// must serialize those call chains itself.
	PaneLock func(session string) (func(), error)
	// Batch turns combined delivery on (see BatchConfig and batch.go). The
	// zero value is off and keeps every pass exactly as it was.
	Batch BatchConfig
	// CanBatch reports whether a target whose delivery binding is binding has
	// a composer and a transcript witness that were verified for combined
	// pastes. A nil hook never batches. The daemon and the CLI bind
	// book.CanBatch, which accepts Claude Code panes only.
	CanBatch func(to, binding string) bool
	// BatchGate, when set, is asked before a combined paste starts. A
	// non-empty answer says why combined delivery must not start now (the
	// other bp process on this host may not understand batch records); the
	// pass then delivers one record per paste and reports the reason once.
	BatchGate       func() string
	batchGateLogged string
	// olderLog* cache the last read of the message log's tail
	// (olderLogLine).
	olderLogKey string
	olderLogAt  float64
	olderLogID  string
	// SlowPass, when positive, makes a dispatch pass that ran longer than it
	// report one line naming its slowest targets, at most once per
	// slowPassEvery. Only the daemon sets it; a CLI pass stays quiet.
	SlowPass       time.Duration
	slowPassLogged time.Time
	paneLockMu     sync.RWMutex
	prepareOnce    sync.Once
	mu             sync.Mutex
}

func New(root string) *Queue {
	return &Queue{Root: root, Now: time.Now}
}

func (q *Queue) SetPaneLock(lock func(session string) (func(), error)) {
	q.paneLockMu.Lock()
	q.PaneLock = lock
	q.paneLockMu.Unlock()
}

func (q *Queue) PrepareDispatch(prepare func()) { q.prepareOnce.Do(prepare) }

func (q *Queue) pending() string { return filepath.Join(q.Root, "pending") }
func (q *Queue) done() string    { return filepath.Join(q.Root, "done") }

const (
	// StatusUnconfirmed records an injected message without claiming delivery.
	StatusUnconfirmed = "unconfirmed"
	// StatusDeferredCold closes a spread announcement whose target was no longer
	// warm when its slot came; the text went to the target's offline spool and
	// rides its next natural turn (see Queue.DeferCold).
	StatusDeferredCold = "deferred (target no longer warm; moved to the pending spool)"
	// StatusHangingComposer is positive evidence that the message never left the
	// composer. It must never be consumed as a successful delivery.
	StatusHangingComposer = "not delivered (hanging in composer)"
	// StatusMixedComposer is the same evidence with company: the composer holds
	// this message AND other text (typically a later paste appended to it), so
	// it was never submitted and no single Enter or qclear can finish it.
	StatusMixedComposer = "not delivered (in composer with other text)"

	// unverifiedReason is what a record says while the screen could not confirm
	// a delivery and the transcript has not yet spoken. It is a WAIT, not a
	// failure: the text may well be in the agent already, which is exactly why
	// nothing pastes it again.
	//
	// It says PASTED first, because this sentence is now read by a sender
	// that has just been refused a retry (bp msg's duplicate guard quotes the
	// record's status). "delivery uncertain" alone left the honest question — did the
	// text reach the pane at all? — unanswered, and a sender who cannot answer it
	// repeats itself somewhere bp cannot see.
	unverifiedReason = "pasted; the screen could not verify it; it will not be pasted again; waiting for the transcript witness"
	// pasteNotVisibleReason is unverifiedReason for a paste the composer never
	// showed during the send: no Enter was pressed. The text may still appear
	// late; if it does, the hanging-paste recovery finishes it after the grace.
	pasteNotVisibleReason = "pasted, but it never showed in the composer, so Enter was NOT pressed; it will not be pasted again; waiting for the transcript witness"
	// hangingPasteReason is the same record once the composer has been LOOKED at
	// and still holds the text: the message never went in, and bp could not press
	// Enter itself. This one names the action instead of the mechanism.
	hangingPasteReason = "message is HANGING in the composer (not sent); bp could not finish — one Enter is enough when the pane is idle"
	// enterPendingReason is a hanging record bp has just pressed Enter on, whose
	// composer had not cleared by the next look. One pass waits for the
	// transcript witness instead of judging the same lagging frames as "still
	// hanging"; a second unconfirmed Enter falls back to the hanging verdict.
	enterPendingReason = "Enter pressed on the hanging paste; waiting for the transcript witness"
	// damagedPasteReason is the OTHER thing a held composer can mean, and it
	// wants the opposite action. The text in the box is our message with
	// characters missing, so an Enter delivers a mutilated instruction and
	// closes the record as if it had arrived whole.
	//
	// It exists because the generic wording caused exactly that on 2026-08-25:
	// q952220088 sat torn in probot-outreach's composer, the record advised "one
	// Enter is enough", an operator pressed it, and 81 characters of a
	// 716-character instruction were delivered — cut mid-word, the remaining 635
	// in no transcript anywhere.
	damagedPasteReason = "a torn copy of this message remains in the composer; DO NOT PRESS ENTER because that would send only the fragment; bp did not clear or resend it"
	// tornClearedReason marks the recovery itself, so a reader who sees the
	// message pasted twice in one pane knows the first copy was torn and erased.
	tornClearedReason = "torn paste cleared; the message will be resent from the beginning"
	// unverifiedGoneReason is the same record after the text has LEFT the
	// composer. It may have been submitted by a human, cleared, or dropped by the
	// TUI; bp cannot tell which, and there is nothing left to press Enter on. The
	// wording exists because the previous one kept advising an Enter that landed
	// on an empty composer (probot-outreach, 2026-08-23).
	unverifiedGoneReason  = "delivery was unverified and the text is no longer in the composer; bp cannot act — resend it if it did not arrive"
	shortUnverifiedReason = "short injected message cannot be located by the transcript witness"
	// mixedComposerReason closes a record whose text is still in the composer
	// together with other text (see StatusMixedComposer).
	mixedComposerReason = "not sent: the text is still in the composer together with other text; bp pressed no key on it"
	// exhaustedReason is the other way into the same waiting state: the screen
	// kept claiming a proven failure and three pastes could not be verified.
	// Continuing would only produce more copies of a message that may already
	// have arrived (measured: three copies of one message, q163159804).
	exhaustedReason = "3 attempts were unverified; it will not be pasted again; waiting for the transcript witness"
	// notReadyAttemptMax bounds the proven-failure retries. Three is enough for a
	// transient cause (someone's line in the composer, a redraw) and few enough
	// that a wrong verdict cannot flood a pane.
	notReadyAttemptMax = 3
	// notReadyBackoff is the first pause after a proven failure; it doubles with
	// each further attempt. The old queue retried every dispatch tick (30s) no
	// matter how many times the same verdict came back.
	notReadyBackoff = 60 * time.Second
	// witnessWindow is how long a NoRepaste record is kept open for the
	// transcript witness. Long enough for an agent to finish a turn and for its
	// session file to be flushed; short enough that the operator hears about it
	// while the context is still alive.
	witnessWindow = 15 * time.Minute
	// screenSettleGrace is how long after an unverified paste the composer is
	// not read as proof of non-delivery (see Message.UnverifiedAt).
	screenSettleGrace = 30 * time.Second
	// noticeHeadRunes is how much of the message the sender's notice quotes —
	// enough to recognise WHICH message, not enough to re-deliver it by accident.
	noticeHeadRunes = 60
	// forceReason is what a --force-busy record says while it waits. It is written
	// at enqueue time so a force record is never the uninformative "still busy":
	// the whole point of the flag is that busy was expected.
	forceReason = "force: priority delivery to the busy pane is waiting"
	// forceCooldown bounds how long a forced message waits for the forced message
	// before it. Two WhatsApp messages pasted into one TUI window back to back is
	// the 2026-08-17 merge condition itself, so the normal answer is "wait for the
	// witness"; but the witness can stay silent forever (a text too short to
	// recognise, a session file that never flushes) and a forced message exists
	// because somebody is waiting for it. Ninety seconds is long enough for a
	// transcript to be written and short enough that a phone conversation does not
	// stall. It is a ceiling on the WAIT, not a licence to paste: the composer
	// gates below still refuse a window that still holds the earlier text.
	forceCooldown = 90 * time.Second
)

// headOfLineReason names the record a waiting message is queued BEHIND. It is the
// reason a young message does not overtake an old one any more, said in words the
// operator can act on (`bp qcancel` the blocker, or clear its pane).
func headOfLineReason(head string) string {
	return fmt.Sprintf("queued: %s is ahead", head)
}

// deliveredThisPassReason is the other half of the ordering rule: this target
// already took a message in this pass, so the next one waits for the pass after.
// Two pastes in one pass is how an agent received three messages inside a single
// second (op-main, 2026-08-17 13:03:37) — the second paste goes in before anything
// can witness the first one leaving the composer.
func deliveredThisPassReason(id string) string {
	return fmt.Sprintf("queued: %s"+drainingSuffix, id)
}

const drainingSuffix = " was delivered in this pass; waiting for the next pass"

// LineDraining reports whether reason is deliveredThisPassReason: the line
// took a message in the last pass, so it is moving, not stuck.
func LineDraining(reason string) bool {
	return strings.HasPrefix(reason, "queued: ") && strings.HasSuffix(reason, drainingSuffix)
}

// Enqueue records a message with no reason attached (the caller does not know why
// the target could not take it, or there is nothing to say).
func (q *Queue) Enqueue(to, from, text string) (string, error) {
	return q.EnqueueReason(to, from, text, "")
}

// EnqueueReason records a message together with the reason its target could not
// take it right now, so `bp q` and `bp qstat` can show WHY it is waiting instead
// of an unqualified "still busy".
func (q *Queue) EnqueueReason(to, from, text, reason string) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	releaseRecords, err := q.lockRecords()
	if err != nil {
		return "", err
	}
	defer releaseRecords()
	return q.enqueueLocked(to, from, text, enqueueOptions{reason: reason})
}

// EnqueueForce records a message that must go in FRONT of its target's line and
// may be delivered into a busy pane (bp msg --force-busy).
//
// It is deliberately an ordinary queue record: delivery still happens in the
// dispatch pass, holding the pane lock, one paste per pass, with every composer
// gate in force. The alternative — the caller typing into the pane itself — is
// what the WhatsApp bridge used to do, and a second writer in a composer is how
// two messages became one on 2026-08-17.
func (q *Queue) EnqueueForce(to, from, text string) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	releaseRecords, err := q.lockRecords()
	if err != nil {
		return "", err
	}
	defer releaseRecords()
	return q.enqueueLocked(to, from, text, enqueueOptions{reason: forceReason, force: true})
}

// EnqueueUnverified records a message that was ALREADY injected into the pane
// but could not be verified. The record exists only so the transcript witness
// can settle it: it is marked NoRepaste, so no pass will ever paste the text a
// second time. Without it an unverified send has no record at all — it is either
// silently lost or silently delivered, and nobody ever learns which.
//
// cause is the send error; it picks the reason the record shows in bp qstat.
func (q *Queue) EnqueueUnverified(to, from, text string, cause error) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	releaseRecords, err := q.lockRecords()
	if err != nil {
		return "", err
	}
	defer releaseRecords()
	return q.enqueueLocked(to, from, text, enqueueOptions{reason: unverifiedReasonFor(cause), noRepaste: true})
}

// unverifiedReasonFor names an unverified send in the record: a paste that
// never became visible says that no Enter was pressed.
func unverifiedReasonFor(err error) string {
	if errors.Is(err, bptmux.ErrPasteNotVisible) {
		return pasteNotVisibleReason
	}
	return unverifiedReason
}

// enqueueOptions are the bookkeeping bits an enqueue may put on the new record
// besides the message itself. A struct rather than a row of bare booleans,
// because at the call site "true, false" says nothing about which flag is which.
type enqueueOptions struct {
	reason    string
	noRepaste bool
	force     bool
	// kind and notBefore schedule a spread announcement (see EnqueueSpread).
	kind      string
	notBefore float64
}

// enqueueLocked is the body of every enqueue, WITHOUT taking q.mu. It exists
// because Dispatch already holds the mutex and must be able to queue a message
// of its own (the notice to a sender whose delivery could not be verified);
// calling the exported entry point from there would deadlock against itself.
func (q *Queue) enqueueLocked(to, from, text string, opts enqueueOptions) (string, error) {
	if err := messagetext.Validate(text); err != nil {
		return "", err
	}
	text = messagetext.NeutralizeForClaude(text)
	if err := messagetext.Sender(from); err != nil {
		return "", err
	}
	if err := os.MkdirAll(q.pending(), 0755); err != nil {
		return "", err
	}
	now := q.Now()
	base := fmt.Sprintf("q%09d", now.UnixNano()%1_000_000_000)
	tmp, err := os.CreateTemp(q.pending(), ".pending-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err = tmp.Chmod(0644); err != nil {
		_ = tmp.Close()
		return "", err
	}
	message := Message{ID: base, To: to, From: from, Msg: text, TS: float64(now.UnixNano()) / 1e9,
		Reason: opts.reason, NoRepaste: opts.noRepaste, ForceBusy: opts.force, Kind: opts.kind, NotBefore: opts.notBefore,
		Fmt: recordFormat}
	if q.Sender != nil && q.Sender.Label == from {
		evidence := *q.Sender
		message.Sender = &evidence
	}
	if err = json.NewEncoder(tmp).Encode(message); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	id := base
	for suffix := 1; ; suffix++ {
		path := filepath.Join(q.pending(), id+".json")
		if _, doneErr := os.Stat(filepath.Join(q.done(), id+".json")); doneErr == nil {
			err = os.ErrExist
		} else if !os.IsNotExist(doneErr) {
			return "", doneErr
		} else {
			err = safefile.PlaceNew(tmpName, path)
		}
		if errors.Is(err, os.ErrExist) {
			id = fmt.Sprintf("%s-%d", base, suffix)
			message.ID = id
			data, marshalErr := json.Marshal(message)
			if marshalErr != nil {
				return "", marshalErr
			}
			if writeErr := os.WriteFile(tmpName, append(data, '\n'), 0644); writeErr != nil {
				return "", writeErr
			}
			if tempFile, openErr := os.Open(tmpName); openErr == nil {
				_ = tempFile.Sync()
				_ = tempFile.Close()
			}
			continue
		}
		if err != nil {
			return "", err
		}
		if dir, openErr := os.Open(q.pending()); openErr == nil {
			_ = dir.Sync()
			_ = dir.Close()
		}
		return id, nil
	}
}

func (q *Queue) lockRecords() (func(), error) {
	if err := os.MkdirAll(q.Root, 0755); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(q.Root, ".records.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		file.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		_ = file.Close()
	}, nil
}

// PendingForTarget lists pending channels for rename preview. The records are
// copied in queue order; callers must not treat this read as a reservation.
func (q *Queue) PendingForTarget(to string) ([]Message, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	rows, bad, err := q.pendingRecords()
	if err != nil {
		return nil, err
	}
	if len(bad) != 0 {
		return nil, fmt.Errorf("%s: %w", bad[0].path, bad[0].err)
	}
	var messages []Message
	for _, row := range rows {
		if row.To == to {
			messages = append(messages, row.Message)
		}
	}
	return messages, nil
}

// RenameTarget migrates pending messages to a new agent name. It takes the
// dispatcher lock first (matching Dispatch's lock order) so no delivery pass
// can hold a stale target while the files are rewritten, then an enqueue lock
// so concurrent senders cannot add another old-name record mid-scan.
var renameLockWait = 30 * time.Second

func (q *Queue) RenameTarget(old, name string) ([]string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := os.MkdirAll(q.Root, 0755); err != nil {
		return nil, err
	}
	// Wait out a running delivery pass instead of failing fast: by the time
	// this runs the agentbook already carries the new name, so a refusal here
	// would strand the pending channels on a name nothing resolves any more.
	release, err := q.lockDispatchForOperator(renameLockWait)
	if err != nil {
		return nil, err
	}
	defer release()
	releaseRecords, err := q.lockRecords()
	if err != nil {
		return nil, err
	}
	defer releaseRecords()
	rows, bad, err := q.pendingRecords()
	if err != nil {
		return nil, err
	}
	if len(bad) != 0 {
		return nil, fmt.Errorf("%s: %w", bad[0].path, bad[0].err)
	}
	var changed []record
	for _, row := range rows {
		if row.To != old {
			continue
		}
		row.To = name
		if !row.NoRepaste && !row.ForceBusy && row.Reason != "" {
			row.LastWaitReason = row.Reason
			row.Reason = ""
		}
		if err := writePending(row.path, row.Message); err != nil {
			var rollbackErr error
			for index := len(changed) - 1; index >= 0; index-- {
				changed[index].To = old
				rollbackErr = errors.Join(rollbackErr, writePending(changed[index].path, changed[index].Message))
			}
			return nil, errors.Join(fmt.Errorf("rename pending channel %s: %w", row.ID, err), rollbackErr)
		}
		changed = append(changed, row)
	}
	changes := make([]string, 0, len(changed))
	for _, row := range changed {
		changes = append(changes, fmt.Sprintf("msgq channel %s: target %s -> %s", row.ID, old, name))
	}
	return changes, nil
}

func read(path string) (Message, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Message{}, err
	}
	var message Message
	err = json.Unmarshal(data, &message)
	if err == nil && (message.Status == "" || message.Finished == 0) {
		// Read legacy queue records written before the storage keys became English.
		var legacy struct {
			Status   string  `json:"durum"`
			Finished float64 `json:"bitis"`
		}
		if json.Unmarshal(data, &legacy) == nil {
			if message.Status == "" {
				message.Status = legacy.Status
			}
			if message.Finished == 0 {
				message.Finished = legacy.Finished
			}
		}
	}
	message.Status = englishStatus(message.Status)
	message.clearDeliveredWait()
	return fromDisk(message), err
}

func (message *Message) clearDeliveredWait() {
	if !IsVerifiedDelivery(message.Status) {
		return
	}
	if message.Reason != "" {
		message.LastWaitReason = message.Reason
		message.Reason = ""
	}
	message.NextTry = 0
}

// IsVerifiedDelivery reports whether a stored queue status is allowed to mean
// success. The historical "delivered (unverified)" value is deliberately
// excluded even though it shares the delivered prefix.
func IsVerifiedDelivery(status string) bool {
	if status == "delivered (unverified)" || status == StatusUnconfirmed || strings.HasPrefix(status, "not delivered") {
		return false
	}
	return status == "delivered" || strings.HasPrefix(status, "delivered (")
}

// IsUnverifiedDelivery recognises the new and historical labels for an
// unconfirmed injection so every status consumer keeps old records non-success.
func IsUnverifiedDelivery(status string) bool {
	return status == StatusUnconfirmed || status == "delivered (unverified)"
}

// IsTerminalDelivery reports statuses that cannot become delivered by another
// queue pass. Verified and unverified outcomes are terminal too, but callers
// should check them first when they need to distinguish those results.
func IsTerminalDelivery(status string) bool {
	if IsVerifiedDelivery(status) || IsUnverifiedDelivery(status) || strings.HasPrefix(status, "not delivered") {
		return true
	}
	for _, prefix := range []string{"failed", "canceled", "cancelled", "expired", "deferred"} {
		if strings.HasPrefix(status, prefix) {
			return true
		}
	}
	return false
}

func englishStatus(status string) string {
	switch status {
	// Older peers and persisted queue records may still use these Turkish tokens.
	case "iletildi":
		return "delivered"
	case "iptal (hedef kapali)":
		return "canceled (target closed)"
	case "delivered (unverified)":
		// Keep the historic on-disk label readable, but never expose it through
		// queue APIs as a successful delivery status.
		return StatusUnconfirmed
	default:
		return status
	}
}

// record is one pending queue file together with the message inside it.
type record struct {
	path string
	Message
	// renderErr holds a delivery-body render failure (framing could not run).
	// The record still travels out of pendingRecords so the dedup and display
	// readers see it — they read the raw Msg — and only dispatchRecord treats it
	// as a reason to hold and never paste. Dropping it to a badRecord instead
	// would hide it from the replay and local-duplicate scans (idempotent.go),
	// which could then admit a second copy of a message that is really still
	// pending. (bp-guard review D3.)
	renderErr error
}

// badRecord is a pending file that could not be read. It is carried out of
// pendingRecords rather than swallowed, because the callers disagree about it:
// List refuses to show a half-known queue, while Dispatch reports the file and
// keeps delivering everything else.
type badRecord struct {
	path string
	err  error
}

// pendingRecords reads every pending record and returns them in DELIVERY ORDER:
// oldest send time first, the channel id breaking a tie.
//
// The file NAME is deliberately not the sort key any more, and dropping it fixed
// a delivery bug rather than a style problem. Ids are minted as
// q<nanoseconds-WITHIN-the-second> (see enqueueLocked), so "q950734611" is a
// fraction of a second, not a moment in time: sorted as strings, a message sent at
// 12:55 came out of the queue BEFORE two sent at 10:43 (probot-outreach,
// 2026-08-17), which delivered a "STOP/CANCEL" correction after the instruction it
// was cancelling. TS is the moment the message was queued and is what ordering
// must follow; the id decides only ties — the same nanosecond, or a legacy record
// with no usable TS, where the id at least keeps the order stable between passes.
func (q *Queue) pendingRecords() ([]record, []badRecord, error) {
	paths, err := filepath.Glob(filepath.Join(q.pending(), "*.json"))
	if err != nil {
		return nil, nil, err
	}
	records := make([]record, 0, len(paths))
	var bad []badRecord
	for _, path := range paths {
		// A crash can leave both halves of finish on disk. The durable terminal
		// receipt wins; a transport retry must never resurrect that message.
		if strings.HasPrefix(filepath.Base(path), "qp") {
			if _, err := read(filepath.Join(q.done(), filepath.Base(path))); err == nil {
				continue
			} else if !os.IsNotExist(err) {
				bad = append(bad, badRecord{path: path, err: err})
				continue
			}
		}
		message, readErr := read(path)
		if readErr != nil {
			bad = append(bad, badRecord{path: path, err: readErr})
			continue
		}
		records = append(records, q.rendered(path, message))
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].TS != records[j].TS {
			return records[i].TS < records[j].TS
		}
		return records[i].ID < records[j].ID
	})
	return records, bad, nil
}

// rendered pairs a stored message with the body dispatch pastes for it. It is
// the one place that body is computed, so a pending record, a closed batch
// member being rebuilt for recovery and a restarted process all arrive at the
// same bytes.
func (q *Queue) rendered(path string, message Message) record {
	// Render the delivery body once, here, the single place dispatch reads
	// records. A render failure is carried on the record (not dropped to a
	// badRecord) so it stays visible to the dedup and display readers that
	// also call pendingRecords; only dispatchRecord holds it and never
	// pastes it raw. Dispatch keeps delivering the rest. (D3.)
	rec := record{path: path, Message: message}
	if q.Render != nil {
		wire, rerr := q.Render(message)
		if rerr != nil {
			rec.renderErr = fmt.Errorf("render delivery body: %w", rerr)
		} else {
			rec.wire = wire
		}
	}
	// The trailing-mention rule is applied to the delivery body as well as at
	// intake, so a record queued before the rule existed (q915605609 sat
	// pending across the deploy that introduced it) is pasted in the same safe
	// form as a new one. The rewrite only appends a space, which neither the
	// composer checks (whitespace stripped) nor the transcript witness
	// (trimmed) can see, so the old record still recognises its own earlier
	// paste and its own transcript entry.
	if rec.renderErr == nil {
		if wire, changed := messagetext.NeutralizeTrailingMention(rec.Wire()); changed {
			rec.wire = wire
		}
	}
	return rec
}

func (q *Queue) List() ([]Message, error) {
	records, bad, err := q.pendingRecords()
	if err != nil {
		return nil, err
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%s: %w", bad[0].path, bad[0].err)
	}
	messages := make([]Message, 0, len(records))
	for _, rec := range records {
		messages = append(messages, rec.Message)
	}
	return messages, nil
}

func (q *Queue) Status(id string) (string, error) {
	if message, err := read(filepath.Join(q.pending(), id+".json")); err == nil {
		seconds := int(q.Now().Sub(time.Unix(0, int64(message.TS*1e9))).Seconds())
		if seconds < 0 {
			seconds = 0
		}
		// Legacy cleanup or failed finalization: delivery itself is already proven.
		if message.Cleanup {
			return fmt.Sprintf("DELIVERED (transcript), queue record will be closed: %s (%d seconds queued)", message.To, seconds), nil
		}
		// A held announcement is waiting for its slot, not for the pane: say
		// when, and that other traffic to the same agent releases it earlier.
		if until, held := message.HeldUntil(q.Now()); held {
			wait := int(until.Sub(q.Now()).Seconds()) + 1
			return fmt.Sprintf("PENDING (SCHEDULED): %s — announcement held until %s (in ~%ds) to spread the wake-ups; it goes earlier if another message to %s is queued (%d seconds queued)",
				message.To, until.Local().Format("15:04:05"), wait, message.To, seconds), nil
		}
		// A record nobody will paste again must SAY so. Reporting it as an
		// ordinary "PENDING" would suggest the queue is still trying, and the
		// operator would keep waiting for a delivery that is now in the
		// transcript's hands.
		if message.NoRepaste {
			why := message.Reason
			if note := batchNote(message); note != "" {
				why += "; " + note
			}
			return fmt.Sprintf("PENDING (will not be pasted again): %s — %s (%d seconds queued); inspect: bp peek %s",
				message.To, why, seconds, message.To), nil
		}
		// A forced record says that it is forced. Plain "PENDING" would read as an
		// ordinary wait, and this one is deliberately out of order: somebody asked
		// for it to jump a busy pane and is waiting to hear whether it did.
		if message.ForceBusy {
			why := message.Reason
			if why == "" {
				why = forceReason
			}
			return fmt.Sprintf("PENDING (FORCE): %s — %s (%d seconds queued); inspect: bp peek %s",
				message.To, why, seconds, message.To), nil
		}
		if wait := int(time.Unix(0, int64(message.NextTry*1e9)).Sub(q.Now()).Seconds()); message.NextTry > 0 && wait > 0 {
			return fmt.Sprintf("PENDING: %s — %s (%d seconds queued; attempt %d, next attempt in ~%ds); inspect: bp peek %s",
				message.To, message.Reason, seconds, message.Attempts+1, wait, message.To), nil
		}
		// With a known reason, say it and say what to do about it. "is still busy"
		// is kept ONLY for records nobody has a reason for, because that sentence
		// is what made a four-day-old message look like an ordinary wait.
		if message.Reason != "" {
			return fmt.Sprintf("PENDING: %s — %s (%d seconds queued); inspect: bp peek %s",
				message.To, message.Reason, seconds, message.To), nil
		}
		// No reason at all means bp has not TOUCHED this record yet — it was
		// enqueued and no dispatch pass has reached a verdict on it. Saying "is
		// still busy" there states a fact about the PANE that nobody measured,
		// and on 2026-08-24 that cost an hour: eight records sat with an empty
		// reason for seven minutes while `bp qstat` told probot-outreach the
		// agents were busy. They were idle; the delivery layer had fallen out
		// through a silent path. An untouched record must say so.
		return fmt.Sprintf("PENDING: %s — bp has not acted on this record yet (%d seconds queued); PANE STATE IS UNKNOWN; inspect: bp peek %s",
			message.To, seconds, message.To), nil
	}
	if message, err := read(filepath.Join(q.done(), id+".json")); err == nil {
		when := time.Unix(0, int64(message.Finished*1e9)).Local().Format("15:04")
		if note := batchNote(message); note != "" {
			return fmt.Sprintf("%s: %s (at %s; %s)", strings.ToUpper(message.Status), message.To, when, note), nil
		}
		return fmt.Sprintf("%s: %s (at %s)", strings.ToUpper(message.Status), message.To, when), nil
	}
	return fmt.Sprintf("UNKNOWN: %s is not in the records (records older than 2 days are removed)", id), nil
}

type Target interface {
	HasSession(context.Context, string) bool
	Capture(context.Context, string) (string, error)
	CaptureAnsi(context.Context, string) (string, error)
	Send(context.Context, string, string) error
	// SendForce is Send into a pane that is MID-TURN. It is used for exactly one
	// kind of record — a --force-busy one — and it drops exactly one refusal, the
	// busy pane's. Composer safety is unchanged, and so is the verification: a
	// redrawing screen cannot confirm a paste, so this normally answers
	// ErrUnverified and the record goes to the transcript witness rather than
	// being reported as sent.
	SendForce(context.Context, string, string) error
	// ClearDelivered is used only for unconfirmed torn-paste recovery under
	// the pane/turn guards. Confirmed delivery never authorizes composer edits.
	ClearDelivered(context.Context, string, []string) (bool, error)
	// SubmitStuck presses Enter on a composer holding one of texts EXACTLY, and
	// reports whether it cleared. Dispatch uses it for the one case the witness
	// cannot reach: an unverified send still sitting unsubmitted in the box.
	SubmitStuck(context.Context, string, []string) (bool, error)
}

// agySurveyDismisser is an optional Target capability implemented by tmux.Client
// to skip Antigravity's inline CLI experience survey ([0] Skip) before delivery.
type agySurveyDismisser interface {
	DismissAgyFeedbackSurvey(context.Context, string) (bool, error)
}

// PendingFor returns the queued message texts for one target, oldest first.
//
// They exist for a single purpose: handing them to the delivery step so it can
// recognise its OWN unsubmitted paste hanging in a composer instead of reading it
// as "the agent is busy" and queueing behind itself — the deadlock that held one
// message for four days.
func (q *Queue) PendingFor(to string) []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	records, _, err := q.pendingRecords()
	if err != nil {
		return nil
	}
	var texts []string
	for _, rec := range records {
		if rec.To != to {
			continue
		}
		// A delivered-but-uncleared record is deliberately NOT offered here. The
		// caller uses these texts to decide what it may press ENTER on, and this
		// one has already been delivered: submitting the copy hanging in the
		// composer would produce the duplicate the Cleanup state exists to prevent.
		// Dispatch finalizes legacy cleanup records without touching the composer.
		if rec.Cleanup || messagetext.Validate(rec.Wire()) != nil || messagetext.Label(rec.From) != nil {
			continue
		}
		texts = append(texts, rec.Wire())
	}
	return texts
}

// RecentIdentical returns the newest pending record for `to` whose text matches
// text after intake neutralization (messagetext.NeutralizeForClaude) and which
// was queued within `within`.
//
// It is the sender-side duplicate guard, and it exists because the two other
// guards cannot see the case that produced measured duplicates: an agent whose
// first `bp msg` came back "DELIVERY UNCERTAIN" simply sent the same text twice
// more within 33 seconds (probot-business -> op-main, 2026-08-17). All three
// pastes went into a pane that was streaming, so the screen could not confirm
// them and the transcript had not recorded them yet — every copy landed in Claude
// Code's own input queue and the recipient read the same 441 characters three
// times. Nothing downstream can undo that; only refusing to produce the second
// copy can.
func (q *Queue) RecentIdentical(to, text string, within time.Duration) (Message, bool) {
	text = messagetext.NeutralizeForClaude(text)
	q.mu.Lock()
	defer q.mu.Unlock()
	records, _, err := q.pendingRecords()
	if err != nil {
		return Message{}, false
	}
	cutoff := q.Now().Add(-within)
	var newest Message
	found := false
	for _, rec := range records {
		recorded := messagetext.NeutralizeForClaude(rec.Msg)
		if rec.To != to || recorded != text {
			continue
		}
		if time.Unix(0, int64(rec.TS*1e9)).Before(cutoff) {
			continue
		}
		newest, found = rec.Message, true
	}
	return newest, found
}

// Reason returns the recorded reason a pending message is still waiting, or ""
// when there is none (an unknown id, a closed record, or a record nobody has
// looked at a pane for yet).
func (q *Queue) Reason(id string) string {
	message, err := read(filepath.Join(q.pending(), id+".json"))
	if err != nil {
		return ""
	}
	return message.Reason
}

// CloseDelivered closes the oldest pending record for `to` whose text matches
// text after intake neutralization (messagetext.NeutralizeForClaude), with the
// given status. It is how a caller reports that a queued message left the
// composer some other way than through Dispatch — for instance because the
// delivery step found it hanging there and pressed Enter on it. Leaving such a record open is what makes the queue paste
// an already-delivered message a second time.
func (q *Queue) CloseDelivered(to, text, status string) (string, bool) {
	text = messagetext.NeutralizeForClaude(text)
	q.mu.Lock()
	defer q.mu.Unlock()
	records, _, err := q.pendingRecords()
	if err != nil {
		return "", false
	}
	// "Oldest" now really means oldest: the records arrive in send-time order, not
	// in the order of a file name that carries a fraction of a second.
	for _, rec := range records {
		recorded := messagetext.NeutralizeForClaude(rec.Wire())
		if rec.To != to || recorded != text {
			continue
		}
		if err := q.finish(rec.path, rec.Message, status); err != nil {
			return "", false
		}
		return rec.ID, true
	}
	return "", false
}

// Finished reports whether a record has been closed, and with what status. It
// exists for the CLI's machine-readable outcome line: after a forced message's
// immediate dispatch pass, "did it actually go?" is answered by the record, not
// by parsing the pass's report text.
func (q *Queue) Finished(id string) (string, bool) {
	message, err := read(filepath.Join(q.done(), id+".json"))
	if err != nil {
		return "", false
	}
	return message.Status, true
}

// cancelLockWait bounds how long Cancel waits for a running delivery pass.
// A pass holds the dispatch lock for its whole run (pastes plus their
// verification) and the daemon starts the next one seconds later, so a
// fail-fast attempt almost never finds the lock free on a busy queue.
var cancelLockWait = 3 * time.Minute

// Cancel archives pending messages by channel id as canceled. It waits for a
// running delivery pass to finish, then takes the dispatch lock once for all
// ids, so a message is either delivered by that pass or canceled, never both.
// It returns the ids it canceled; ids that are no longer pending are reported
// in the joined error and do not stop the others.
func (q *Queue) Cancel(ids ...string) ([]string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := os.MkdirAll(q.Root, 0755); err != nil {
		return nil, err
	}
	release, err := q.lockDispatchForOperator(cancelLockWait)
	if err != nil {
		return nil, fmt.Errorf("%w; nothing canceled, check bp qstat and retry", err)
	}
	defer release()
	var canceled []string
	var errs error
	for _, id := range ids {
		path := filepath.Join(q.pending(), id+".json")
		message, err := read(path)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("no pending message %s: %w", id, err))
			continue
		}
		if err := q.finish(path, message, "canceled (by operator)"); err != nil {
			errs = errors.Join(errs, fmt.Errorf("cancel %s: %w", id, err))
			continue
		}
		canceled = append(canceled, id)
	}
	return canceled, errs
}

// lockDispatchForOperator takes the dispatch lock for a short operator action
// (cancel, rename). A delivery pass holds that lock for its whole run, and on a
// busy queue the daemon starts the next pass the moment one ends, so polling
// alone can wait forever. Holding .operator.lock while waiting asks the next
// pass to yield (see operatorWaiting); the kernel drops it if we die.
func (q *Queue) lockDispatchForOperator(wait time.Duration) (func(), error) {
	operator, err := os.OpenFile(filepath.Join(q.Root, ".operator.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	dispatch, err := os.OpenFile(filepath.Join(q.Root, ".dispatch.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		operator.Close()
		return nil, err
	}
	fail := func(err error) (func(), error) {
		dispatch.Close()
		operator.Close()
		return nil, err
	}
	deadline := time.Now().Add(wait)
	operatorHeld := false
	for {
		if !operatorHeld {
			// Another operator may be waiting too; queue behind it rather than
			// failing, the dispatch lock below is what serialises the work.
			operatorHeld = syscall.Flock(int(operator.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
		}
		if operatorHeld {
			err = syscall.Flock(int(dispatch.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if err == nil {
				break
			}
			if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
				return fail(err)
			}
		}
		if time.Now().After(deadline) {
			return fail(fmt.Errorf("queue delivery pass still running after %s: %w", wait, syscall.EWOULDBLOCK))
		}
		time.Sleep(50 * time.Millisecond)
	}
	return func() {
		syscall.Flock(int(dispatch.Fd()), syscall.LOCK_UN) //nolint:errcheck
		dispatch.Close()
		syscall.Flock(int(operator.Fd()), syscall.LOCK_UN) //nolint:errcheck
		operator.Close()
	}, nil
}

// operatorWaiting reports whether a cancel or rename is waiting for the
// dispatch lock. The next delivery pass then skips its turn so the operator
// gets the lock within one pass instead of never.
func (q *Queue) operatorWaiting() bool {
	operator, err := os.OpenFile(filepath.Join(q.Root, ".operator.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return false
	}
	defer operator.Close()
	if err := syscall.Flock(int(operator.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
	}
	syscall.Flock(int(operator.Fd()), syscall.LOCK_UN) //nolint:errcheck
	return false
}

// remember refreshes the reason recorded on a pending message so `bp q` and
// `bp qstat` can name why it is still waiting. It writes only when the reason
// actually changed, so a target that stays busy for an hour is rewritten once,
// not every five seconds. A failure to write is reported but never fatal: the
// message itself is untouched and delivery is unaffected.
func (q *Queue) remember(path string, message Message, reason string, report func(string)) {
	if message.Reason == reason {
		return
	}
	message.Reason = reason
	if err := writePending(path, message); err != nil && report != nil {
		report(fmt.Sprintf("msgq: could not record the reason for %s: %v", message.ID, err))
	}
}

// update writes a pending record whose bookkeeping fields changed (attempts,
// backoff, the never-paste-again flag). Unlike remember it always writes: the
// caller has already decided something must be remembered across passes, and a
// lost write here would restart a retry count that exists to be bounded.
func (q *Queue) update(path string, message Message, report func(string)) {
	if err := writePending(path, message); err != nil && report != nil {
		report(fmt.Sprintf("msgq: could not record the state of %s: %v", message.ID, err))
	}
}

// retryLater records a PROVEN non-delivery and decides when — or whether — the
// message may be pasted again.
//
// The old code simply left the record pending, so the next tick pasted the same
// text into the same pane 30 seconds later, forever. That is survivable when the
// verdict is true (an expired login) and catastrophic when it is not: on
// q163159804 a redrawing pane produced the verdict over and over for a message
// the agent had already taken, and every retry added a copy. Hence both bounds:
// a growing pause between attempts, and a hard stop after notReadyAttemptMax
// where bp stops believing the screen and waits for the transcript instead.
func (q *Queue) retryLater(path string, message Message, cause error, report func(string)) {
	message.Attempts++
	if message.Attempts >= notReadyAttemptMax {
		message.NoRepaste, message.Reason, message.NextTry = true, exhaustedReason, 0
		q.update(path, message, report)
		if report != nil {
			report(fmt.Sprintf("msgq: %s -> %s unverified after %d attempts (%s); it will not be pasted again; waiting for the transcript witness",
				message.ID, message.To, message.Attempts, whyNotDelivered(cause)))
		}
		return
	}
	delay := notReadyBackoff << (message.Attempts - 1)
	message.Reason = whyNotDelivered(cause)
	message.NextTry = float64(q.Now().Add(delay).UnixNano()) / 1e9
	q.update(path, message, report)
	if report != nil {
		report(fmt.Sprintf("msgq: %s -> %s not delivered (%v); still queued, attempt %d in %s",
			message.ID, message.To, cause, message.Attempts+1, delay))
	}
}

const usageLimitRetryCadence = time.Minute

func (q *Queue) waitForUsageLimit(path string, message Message, reason string, report func(string)) {
	now := q.Now()
	changed := message.Reason != reason
	due := message.NextTry == 0 || !now.Before(time.Unix(0, int64(message.NextTry*1e9)))
	if !changed && !due {
		return
	}
	message.Reason = reason
	message.NextTry = float64(now.Add(usageLimitRetryCadence).UnixNano()) / 1e9
	q.update(path, message, report)
	if changed && report != nil {
		report(fmt.Sprintf("msgq: %s -> %s waiting: %s; retrying in %s", message.ID, message.To, reason, usageLimitRetryCadence))
	}
}

func isUsageLimitWait(reason string) bool {
	return strings.HasPrefix(reason, bptmux.ErrUsageLimited.Error())
}

const (
	composerClearRetryBase  = 30 * time.Second
	composerClearRetryMax   = 10 * time.Minute
	composerClearRetrySteps = 6
)

func (q *Queue) retryComposerClear(path string, message Message, cause error, report func(string)) {
	signature := composerClearFailureSignature(message)
	if signature != message.ComposerClearSignature || message.ComposerClearFailures < 1 {
		message.ComposerClearFailures = 1
	} else if message.ComposerClearFailures < composerClearRetrySteps {
		message.ComposerClearFailures++
	}
	message.ComposerClearSignature = signature
	message.Reason = cause.Error()
	delay := composerClearRetryBase
	for step := 1; step < message.ComposerClearFailures && delay < composerClearRetryMax; step++ {
		delay *= 2
		if delay > composerClearRetryMax {
			delay = composerClearRetryMax
		}
	}
	message.NextTry = float64(q.Now().Add(delay).UnixNano()) / 1e9
	q.update(path, message, report)
	if report != nil {
		report(fmt.Sprintf("msgq: %s -> %s composer repair stopped (%v); still pending, retry in %s",
			message.ID, message.To, cause, delay))
	}
}

// composerClearFailureSignature identifies the record's target pane runtime.
// The cause text is left out on purpose: it carries the visible remainder,
// which shifts with every partial clear, and the stuck loop this throttles
// (q696812417) alternated between two such remainders.
func composerClearFailureSignature(message Message) string {
	identity := message.To + "\x00" + message.AttemptBinding
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:])
}

func isOwnedComposerRepairStop(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	return strings.Contains(text, "mangled-paste repair stopped") && strings.Contains(text, "composer clear stopped")
}

// whyNotDelivered strips the sentinel off a wrapped delivery error so the queue
// record carries the CAUSE in the operator's own words ("the composer contains
// other text...") rather than the sentinel in front of it.
func whyNotDelivered(err error) string {
	reason := strings.TrimPrefix(err.Error(), bptmux.ErrNotReady.Error()+": ")
	if reason == "" {
		return bptmux.ErrNotReady.Error()
	}
	return reason
}

// stillHolds reports whether a composer is STILL showing this record's text —
// exact or damaged, both mean the message never went in.
func stillHolds(pane, message string) bool {
	_, ours := bptmux.StuckPaste(pane, []string{message})
	return ours
}

// holdsTorn is stillHolds' sharper twin: the composer holds our text with
// characters MISSING. Both answers mean "not delivered", and they want opposite
// handling — see damagedPasteReason.
func holdsTorn(pane, message string) bool {
	return bptmux.DamagedPaste(pane, []string{message})
}

// tornClearMax bounds the clear-and-resend recovery. A paste that tears twice in
// a row is not an accident this loop can fix, and an unbounded retry would paste
// into the same pane forever — the failure this queue already paid for once
// (q163159804, 2026-08-15).
const tornClearMax = 2

// finishHangingPaste presses Enter on this record's own unsubmitted paste, when
// the composer provably still holds it. Returns false for anything it may not
// touch — a forced record (see the interlock note at the call site), a pane that
// refuses, or a composer holding something else.
func (q *Queue) finishHangingPaste(ctx context.Context, target Target, rec record) (bool, error) {
	return q.finishHangingUnit(ctx, target, singleUnit(rec))
}

// finishHangingUnit is finishHangingPaste for what one delivery pasted: the
// composer must hold that whole text, and for a combined paste the witness must
// then confirm every member. A unit that may not be acted on gets no key.
func (q *Queue) finishHangingUnit(ctx context.Context, target Target, u unit) (bool, error) {
	rec := u.lead()
	if rec.ForceBusy {
		return false, nil
	}
	if !u.act || !u.known || u.submitted {
		return false, errors.New(batchWithdrawnNote)
	}
	release, err := q.lockPane(rec.To)
	if err != nil {
		return false, err
	}
	defer release()
	if q.TurnOpen != nil && q.TurnOpen(rec.To) {
		return false, nil
	}
	if reason := q.recoveryBlock(rec); reason != "" {
		return false, fmt.Errorf("%s", reason)
	}
	var submitted bool
	if u.batch() {
		// A combined paste is acted on only when the composer holds exactly
		// its text, or a chip that can stand for nothing else (unit.holdsChip).
		pane, captureErr := target.CaptureAnsi(ctx, rec.To)
		switch {
		case captureErr != nil:
			return false, captureErr
		case bptmux.ExactText(pane, u.wire):
			submitted, err = target.SubmitStuck(ctx, rec.To, []string{u.wire})
		case u.holdsChip(pane):
			err = q.submitChip(ctx, target, rec, u.wire)
		default:
			return false, nil
		}
	} else {
		submitted, err = target.SubmitStuck(ctx, rec.To, []string{u.wire})
		if err == nil && !submitted {
			// No key went in: the box does not hold the text verbatim. It may
			// hold our paste collapsed into a chip (see submitChip).
			err = q.submitChip(ctx, target, rec, u.wire)
		}
	}
	if err != nil && !errors.Is(err, bptmux.ErrSubmitUnconfirmed) {
		return false, err
	}
	if q.witnessedUnit(u) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !submitted {
		return false, nil
	}
	pane, err := target.CaptureAnsi(ctx, rec.To)
	if err != nil {
		return false, fmt.Errorf("verify hanging-paste submit: %w", err)
	}
	if !bptmux.ComposerEmpty(pane) {
		return false, nil
	}
	return true, nil
}

// chipSubmitter is the optional Target method that finishes a paste Claude
// collapsed into a chip (tmux.Client.SubmitStuckChip).
type chipSubmitter interface {
	SubmitStuckChip(context.Context, string, string) (bool, error)
}

// submitChip presses Enter once on a chip that stands for this record's own
// paste. finishHangingPaste has already required the same session as the paste
// (recoveryBlock), no open turn and a record bp pasted itself (NoRepaste); the
// chip must hold nothing else and carry this text's line count. A chip hides
// its content, so the screen can never confirm it: any Enter is reported as
// ErrSubmitUnconfirmed and only the transcript witness can close the record.
// A text the witness cannot recognise is never submitted this way.
func (q *Queue) submitChip(ctx context.Context, target Target, rec record, wire string) error {
	chipper, ok := target.(chipSubmitter)
	if !ok || !rec.NoRepaste || (q.CanWitness != nil && !q.CanWitness(wire)) {
		return nil
	}
	submitted, err := chipper.SubmitStuckChip(ctx, rec.To, wire)
	if err == nil && !submitted {
		return nil
	}
	if err != nil && !errors.Is(err, bptmux.ErrSubmitUnconfirmed) {
		return err
	}
	return bptmux.ErrSubmitUnconfirmed
}

func (q *Queue) clearTornPaste(ctx context.Context, target Target, rec record) (bool, error) {
	return q.clearTornUnit(ctx, target, singleUnit(rec))
}

// clearTornUnit erases a torn copy of what one delivery pasted. A combined
// paste is never cleared this way: a torn copy of it cannot be told apart from
// a torn copy of another paste closely enough to erase it (recoverBatch).
func (q *Queue) clearTornUnit(ctx context.Context, target Target, u unit) (bool, error) {
	rec := u.lead()
	if u.batch() {
		return false, errors.New("bp does not clear a torn combined paste")
	}
	release, err := q.lockPane(rec.To)
	if err != nil {
		return false, err
	}
	defer release()
	if q.TurnOpen != nil && q.TurnOpen(rec.To) {
		return false, nil
	}
	if reason := q.recoveryBlock(rec); reason != "" {
		return false, fmt.Errorf("%s", reason)
	}
	return target.ClearDelivered(ctx, rec.To, []string{u.wire})
}

func (q *Queue) recoveryBlock(rec record) string {
	if q.RuntimeBlock != nil {
		if reason := q.RuntimeBlock(rec.To, false); reason != "" {
			return reason
		}
	}
	if q.Binding == nil || rec.AttemptBinding == "" {
		return "recovery blocked: no verified original delivery binding"
	}
	if current := q.Binding(rec.To); current == "" || current != rec.AttemptBinding {
		return "recovery blocked: target runtime/thread/pane changed or is unknown"
	}
	return ""
}

// settleUnrepasted handles a record that may never be pasted again: it waits for
// the transcript witness (which runs before this on every pass) and, when that
// wait runs out, closes the record honestly and tells the SENDER once.
//
// Telling the sender is the point. Both roads into this state end in "we do not
// know", and an unknown that nobody hears about is how a message goes missing in
// silence — the failure mode this queue keeps rediscovering.
//
// It reports whether the record was CLOSED, because a record still waiting keeps
// its target's line shut: nothing younger may overtake a message whose fate is
// undecided.
// noticeHomes maps a PLUMBING identity to the tmux session its notices can
// actually reach. The identities the force-busy allowlist accepts are labels,
// not sessions: the WhatsApp bridge signs as "whatsapp" (bridge.js pins
// AGENT=whatsapp) while its agent's session is "server-whatsapp" — so a notice
// queued to "whatsapp" targets a session that does not exist and is silently
// cancelled on the next pass as "target closed". An undeliverable notification
// is not a notification (server-whatsapp, 2026-08-21, who found this before the
// first notice was ever lost). The set is closed and small on purpose: it
// mirrors the allowlist, and ordinary agents sign with their session name and
// need no mapping.
var noticeHomes = map[string]string{
	"whatsapp": "server-whatsapp",
	"bp":       "server-main",
}

// noticeHome resolves where a sender's notices should go.
func noticeHome(from string) string {
	if home, ok := noticeHomes[from]; ok {
		return home
	}
	return from
}

func (q *Queue) resolveNoticeHome(ctx context.Context, target Target, from, id string, report func(string)) string {
	primary := noticeHome(from)
	if target == nil || target.HasSession(ctx, primary) {
		return primary
	}
	if strings.HasSuffix(from, "?") {
		stripped := strings.TrimSuffix(from, "?")
		if stripped != "" && target.HasSession(ctx, stripped) {
			if report != nil {
				report(fmt.Sprintf("msgq: sender label %q has no session; routing notice for %s to verified session %q", from, id, stripped))
			}
			return stripped
		}
	}
	owner := q.NoticeOwner
	if owner != "" && owner != primary && target.HasSession(ctx, owner) {
		if report != nil {
			report(fmt.Sprintf("msgq: sender %q has no session; routing notice for %s to configured coordinator %q", from, id, owner))
		}
		return owner
	}
	if report != nil {
		report(fmt.Sprintf("msgq: SENDER NOTICE FOR %s CANNOT BE DELIVERED — %q has no session (from=%q, configured coordinator=%q); the delivery result appears only in this log",
			id, primary, from, owner))
	}
	return ""
}

func (q *Queue) settleUnrepasted(ctx context.Context, target Target, path string, message Message, report func(string)) bool {
	return q.settleUnit(ctx, target, singleUnit(record{path: path, Message: message}), report)
}

// settleUnit is settleUnrepasted for what one delivery pasted. The members of
// a combined paste are judged once, on the combined text, from one window that
// runs from the paste, and all close with the same status in the same pass;
// each sender hears about its own message.
func (q *Queue) settleUnit(ctx context.Context, target Target, u unit, report func(string)) bool {
	message := u.lead().Message
	// The window exists to give the transcript witness time. A target that keeps
	// no transcript has no witness to wait for, so it is settled at once.
	witnessCanFindText := q.CanWitness == nil || q.CanWitness(message.Wire())
	witnessPossible := witnessCanFindText && (q.HasTranscript == nil || q.HasTranscript(message.To))
	knownNotDelivered := strings.HasPrefix(message.Reason, hangingPasteReason) || message.Reason == shortUnverifiedReason || strings.HasPrefix(message.Reason, damagedPasteReason)
	// The window runs from the send time. A spread announcement may have been
	// held for its slot long after it was queued, so its window runs from the
	// paste instead; otherwise a long hold would settle it on the next pass.
	windowStart := message.TS
	if message.NotBefore > 0 && message.UnverifiedAt > windowStart {
		windowStart = message.UnverifiedAt
	}
	// A combined paste waits from the moment it was pasted: its younger
	// members were queued later than its head, and all of them settle together.
	if message.Batch != nil && message.Batch.At > windowStart {
		windowStart = message.Batch.At
	}
	if !knownNotDelivered && witnessPossible && q.Now().Sub(time.Unix(0, int64(windowStart*1e9))) < witnessWindow {
		return false
	}
	// Ask the pane what is true NOW. A notice written from the failure's own
	// memory describes a moment that has usually passed.
	// A combined paste gets a verdict only from its exact text (or a chip that
	// can stand for nothing else), never a torn one, and none at all once a
	// member was witnessed or its text cannot be rebuilt.
	hanging, torn, mixed := false, false, false
	if target != nil && u.known && !u.submitted {
		if pane, err := target.CaptureAnsi(ctx, message.To); err == nil {
			if u.batch() {
				hanging = u.holdsExact(pane) || (strings.HasPrefix(message.Reason, hangingPasteReason) && u.holdsChip(pane))
			} else {
				hanging = bptmux.ExactPaste(pane, []string{u.wire}) ||
					(strings.HasPrefix(message.Reason, hangingPasteReason) && bptmux.ChipFor(pane, u.wire))
				torn = bptmux.DamagedPaste(pane, []string{u.wire})
				// Our text whole, with more text around it: an exact-match test
				// calls this "no longer in the composer", which on 2026-11-30 told
				// a sender that a message sitting unsent in compec-site's box
				// might have arrived.
				mixed = !hanging && !torn && bptmux.ComposerContains(pane, u.wire)
			}
		}
	}
	// Neither an unknown injection nor a torn composer may be labelled delivered.
	status := StatusUnconfirmed
	switch {
	case hanging:
		status = StatusHangingComposer
	case mixed:
		status = StatusMixedComposer
	case torn || strings.HasPrefix(message.Reason, damagedPasteReason):
		status = "not delivered (torn paste)"
	case message.Reason == exhaustedReason:
		status = "not delivered (verification failed)"
	}
	closed := true
	for _, member := range u.members {
		path, message := member.path, member.Message
		if mixed {
			message.Reason = mixedComposerReason
		}
		if q.shouldNotify(message) {
			// Notified is persisted BEFORE the notice is queued. A crash in between
			// costs one missing notice; the other order would risk sending the same
			// notice on every later pass, and duplicated messages are the very bug
			// this change exists to end.
			message.Notified = true
			q.update(path, message, report)
			home := q.resolveNoticeHome(ctx, target, message.From, message.ID, report)
			if home != "" {
				text := noticeText(message, hanging, torn, q.frameExternal(message))
				if _, err := q.enqueueLocked(home, "bp", text, enqueueOptions{}); err != nil {
					if report != nil {
						report(fmt.Sprintf("msgq: sender notice for %s could not be delivered: %v", message.ID, err))
					}
				} else if report != nil {
					report(fmt.Sprintf("msgq: delivery of %s was unverified; sender %s was notified (%s)", message.ID, message.From, home))
				}
			}
		}
		if err := q.finish(path, message, status); err != nil {
			if report != nil {
				report(fmt.Sprintf("msgq: could not finish %s: %v", message.ID, err))
			}
			closed = false
			continue
		}
		if report != nil {
			report(fmt.Sprintf("%s: %s -> %s (transcript witness did not find it within %s); inspect: bp peek %s",
				strings.ToUpper(status), message.ID, message.To, witnessWindow, message.To))
		}
	}
	return closed
}

// shouldNotify keeps the notice from becoming noise or a loop: it goes out once
// (Notified), only to a real sender, never from bp to itself, and never to a
// target that is its own sender — an agent that messaged itself would otherwise
// be told about its own message.
func (q *Queue) shouldNotify(message Message) bool {
	return !message.Notified && message.From != "" && message.From != "bp" && message.From != message.To
}

// noticeText is what the sender reads: which message, to whom, how to look, and
// enough of the opening to recognise it. It quotes the head only — a notice that
// repeated the whole message would be indistinguishable from a re-delivery.
// unverifiedSnapshotRows is how much of the screen goes into the log when a
// delivery cannot be verified. Enough to hold the status row, both composer
// rules and a few rows above them; small enough that a bad night cannot fill a
// disk.
const unverifiedSnapshotRows = 12

// paneTail returns the last rows of a capture, blank tail trimmed.
func paneTail(pane string, rows int) string {
	lines := strings.Split(strings.TrimRight(pane, "\n \t"), "\n")
	if len(lines) > rows {
		lines = lines[len(lines)-rows:]
	}
	return strings.Join(lines, "\n")
}

// noticeText says what is true AT THE MOMENT THE NOTICE IS WRITTEN, not what was
// true when the delivery failed — the two are usually different, because the
// notice waits out the witness window first.
//
// stillHanging is the distinction probot-outreach asked for after receiving five
// notices in one evening, four of which described situations they had already
// fixed by hand (2026-08-23): "a signal that says something HAPPENED but not
// whether it is still happening". Four stale notices hide the fifth real one, so
// the state goes in the FIRST WORDS, where a glance finds it.
func noticeText(message Message, stillHanging, stillTorn, external bool) string {
	head := []rune(strings.TrimSpace(message.Msg))
	if len(head) > noticeHeadRunes {
		head = head[:noticeHeadRunes]
	}
	state := "MAY HAVE RESOLVED LATER: the text is no longer in the composer — no action is needed if it arrived; resend if it did not"
	if stillHanging {
		state = "STILL HANGING: the exact message is in the composer RIGHT NOW and has not been sent — verify the pane is idle before one Enter"
	} else if stillTorn {
		state = "TORN COPY STILL PRESENT: DO NOT PRESS ENTER because the composer contains only a fragment; bp did not clear or resend it"
	} else if strings.HasPrefix(message.Reason, damagedPasteReason) {
		state = "A TORN COPY WAS NOT SENT and no composer text remains; bp did not clear or resend it — resend only if it did not arrive"
	}
	if !stillHanging && message.Reason == mixedComposerReason {
		state = "NOT SENT, STILL IN THE COMPOSER WITH OTHER TEXT: the box holds this message together with other text (often a later message pasted onto it), so it was never submitted; bp pressed no key on it — look at the pane, then submit or clean the box there, or resend"
	}
	if !stillHanging && message.Reason == batchHeldReason {
		state = "UNCONFIRMED, AND THE COMPOSER WAS NOT EMPTY: the combined paste may still be there, as text or as a paste chip; bp pressed no key on it — inspect the pane, and if it is still there remove it with bp qclear " + message.ID + " or submit it yourself"
	}
	if !stillHanging && message.Reason == batchUnreadReason {
		state = "UNCONFIRMED, AND bp COULD NOT READ THE TARGET'S SCREEN: the combined paste may or may not still be in the composer; bp pressed no key on it — inspect the pane, and if it is still there remove it with bp qclear " + message.ID + " or submit it yourself"
	}
	if blockedAt := strings.Index(message.Reason, "; recovery blocked: "); stillHanging && blockedAt >= 0 {
		blocker := strings.TrimSpace(message.Reason[blockedAt+len("; recovery blocked: "):])
		state = fmt.Sprintf("STILL HANGING: the exact message is in the composer RIGHT NOW and has not been sent — bp left it untouched because ownership is unverified (%s); do not press Enter until the target binding is verified", blocker)
	}
	// A combined paste's members share one outcome; the clause stands as its
	// own sentence between the state and the advice, never run into the
	// quoted text.
	together := ""
	if note := batchNote(message); note != "" {
		together = "It was " + note + "; they share this outcome. "
	}
	result := "delivery was unverified"
	if stillHanging || stillTorn || strings.HasPrefix(message.Reason, damagedPasteReason) || message.Reason == exhaustedReason || message.Reason == mixedComposerReason {
		result = "message was not delivered"
	}
	// An external record's body is attacker-controlled text that would otherwise
	// reach the coordinator raw, unframed, under the trusted "bp:" label — the one
	// place framing is bypassed. Withhold it: name only the peer (alias and Ed25519
	// id are operator/crypto identifiers, never the remote's free text, and the
	// claimed agent name is deliberately omitted) and point at bp qstat. (D1.)
	if external {
		src := "an outside peer"
		if message.Origin != nil {
			if message.Origin.PeerAlias != "" {
				src = message.Origin.PeerAlias
			}
			if message.Origin.PeerID != "" {
				src = strings.TrimSpace(src + " " + message.Origin.PeerID)
			}
		}
		return fmt.Sprintf("bp: %s (message %s to %s, from %s — external, body withheld). %s. %sInspect with bp peek %s; check delivery with bp qstat %s.",
			result, message.ID, message.To, src, state, together, message.To, message.ID)
	}
	return fmt.Sprintf("bp: %s (message %s to %s). %s. %sInspect with bp peek %s. Start: %s",
		result, message.ID, message.To, state, together, message.To, string(head))
}

// writeFault, when set (tests only), is asked before a pending record is
// rewritten or closed and fails the write with the error it returns.
var writeFault func(path string) error

// writePending rewrites a pending record in place, atomically. The temp file is
// created without a .json suffix so a concurrent List/Dispatch glob cannot pick
// it up half-written.
func writePending(path string, message Message) error {
	if writeFault != nil {
		if err := writeFault(path); err != nil {
			return err
		}
	}
	message = onDisk(message)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".reason-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err = tmp.Chmod(0644); err != nil {
		_ = tmp.Close()
		return err
	}
	err = json.NewEncoder(tmp).Encode(message)
	if syncErr := tmp.Sync(); err == nil {
		err = syncErr
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return syncQueueDir(filepath.Dir(path))
}

func (q *Queue) finish(path string, message Message, status string) error {
	if err := os.MkdirAll(q.done(), 0755); err != nil {
		return err
	}
	if writeFault != nil {
		if err := writeFault(path); err != nil {
			return err
		}
	}
	message.Status = status
	message.clearDeliveredWait()
	message.Finished = float64(q.Now().UnixNano()) / 1e9
	message = onDisk(message)
	target := filepath.Join(q.done(), message.ID+".json")
	tmp, err := os.CreateTemp(q.done(), ".done-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	err = json.NewEncoder(tmp).Encode(message)
	if syncErr := tmp.Sync(); err == nil {
		err = syncErr
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(name, target); err != nil {
		return err
	}
	if err = syncQueueDir(q.done()); err != nil {
		return err
	}
	_ = q.appendMessageLog(message)
	if err = os.Remove(path); err != nil {
		return err
	}
	return syncQueueDir(q.pending())
}

func syncQueueDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// lineState is what one pass remembers about ONE target: its queue is a LINE, not
// a set, and both fields exist to keep it that way.
type lineState struct {
	// blockedBy is the id of the oldest record for this target that the pass could
	// not finish. While it is set, nothing younger for the same target is acted on
	// — that is the head-of-line rule.
	blockedBy string
	// delivered is the id of the record pasted into this target during THIS pass.
	// At most one paste per target per pass: the next record waits for a pass whose
	// own capture and witness can see the previous message leave the composer.
	delivered string
	// forceHeld is the id of a FORCE record whose paste reached the pane and could
	// not be verified, and forceHeldFrom the moment it did (Message.ForcedAt). They
	// are the only hold a later record may ever step over, and only a FORCE record
	// may do it, and only after forceCooldown — see forceReleased.
	forceHeld     string
	forceHeldFrom float64
	// waitingHead is the first record that holds this line for ORDINARY records,
	// whether its hold is hard (block) or soft (softBlock). A soft hold comes from
	// an in-flight record (see inFlight) whose text is provably not in the
	// composer and which is only waiting — for the transcript witness, or for a
	// working pane to finish before its resend. Ordinary records keep their send
	// order behind it; a force record may proceed, as it did before in-flight
	// records were sorted in front of it, because there is nothing of the
	// earlier message in the composer for it to collide with.
	waitingHead string
	// records is the whole line in delivery order and consumed the ids this
	// pass has already decided for as members of a combined paste (batch.go).
	// A consumed record is not looked at again in the same pass: its file
	// may already be closed, and its state was written with the batch.
	records  []record
	consumed map[string]bool
	// batchSeen is this pass's witness answer per combined paste: batch id,
	// then member id (see batchWitnessed).
	batchSeen map[string]map[string]bool
}

// consume marks records decided for as part of a combined paste.
func (l *lineState) consume(recs ...record) {
	if l.consumed == nil {
		l.consumed = map[string]bool{}
	}
	for _, rec := range recs {
		l.consumed[rec.ID] = true
	}
}

// block records that this record is holding the line. The FIRST blocker wins, so
// every message behind it names the head rather than its immediate neighbour: the
// head is the one an operator has to do something about.
func (l *lineState) block(id string) {
	if l.blockedBy == "" {
		l.blockedBy = id
	}
	if l.waitingHead == "" {
		l.waitingHead = id
	}
}

// softBlock holds the line for ordinary records only; see waitingHead. It never
// sets blockedBy, so the force interlock (forceReleased) reads exactly the holds
// it read before.
func (l *lineState) softBlock(id string) {
	if l.waitingHead == "" {
		l.waitingHead = id
	}
}

// holdForce remembers that the record now holding this line is a FORCE record
// whose text may be sitting in the composer unsubmitted. Like block, the first
// one wins: the ceiling below is measured from the earliest such record, not from
// whichever one the walk saw last.
func (l *lineState) holdForce(id string, forcedAt float64) {
	if l.forceHeld == "" {
		l.forceHeld, l.forceHeldFrom = id, forcedAt
	}
}

// hold reports why this record may not be acted on yet, or "" when it is the head
// of a line that has not moved in this pass. A force record is held by hard
// blocks only; an ordinary record also by the soft hold of an in-flight record.
func (l *lineState) hold(rec record) string {
	if l.delivered != "" {
		return deliveredThisPassReason(l.delivered)
	}
	if rec.ForceBusy {
		if l.blockedBy != "" {
			return headOfLineReason(l.blockedBy)
		}
		return ""
	}
	if l.waitingHead != "" {
		return headOfLineReason(l.waitingHead)
	}
	return ""
}

// forceReleased reports whether this FORCE record may stop waiting behind the
// forced message in front of it.
//
// The wait is the safety, not an accident: a follower normally waits until the
// transcript confirms that the message before it actually reached the agent,
// because two forced messages pasted into one TUI window back to back is the
// merge condition of 2026-08-17 itself. But the witness can stay silent, and a
// forced message is by definition one somebody is waiting for — so the wait has
// a ceiling of forceCooldown from the moment the earlier text reached the pane.
// The earlier record is not abandoned when the ceiling passes: it stays in the
// witness channel and closes on its own witnessWindow.
//
// Three things it deliberately does NOT release: a normal record (it is behind
// every force record by construction and stays there), a line that has already
// taken a paste in THIS pass, and a hold that comes from anything other than a
// force record's unverified paste — a pane lock, a foreign composer or a backoff
// means nothing went into the pane, so overtaking would only reorder messages.
func (q *Queue) forceReleased(rec record, line *lineState) bool {
	if !rec.ForceBusy || line.delivered != "" {
		return false
	}
	if line.forceHeld == "" || line.forceHeld != line.blockedBy || line.forceHeldFrom == 0 {
		return false
	}
	return !q.Now().Before(time.Unix(0, int64(line.forceHeldFrom*1e9)).Add(forceCooldown))
}

// paneLockReason turns a failed lock acquisition into the words a queue record
// carries. A contended lock is the ordinary case and has its own sentence; a
// broken one (the directory could not be created) is reported verbatim, because
// then bp is not waiting for anything — it is misconfigured.
func paneLockReason(err error) string {
	if errors.Is(err, bptmux.ErrPaneLocked) {
		return bptmux.BlockedByPaneLock
	}
	return err.Error()
}

// lockPane takes the cross-process pane lock for a target. The lock file lives
// under the queue root, which is the same directory the CLI resolves it from, so
// `bp msg`, `bp open`'s digest flush and this loop cannot type into one composer
// at the same time.
func (q *Queue) lockPane(session string) (func(), error) {
	q.paneLockMu.RLock()
	lock := q.PaneLock
	q.paneLockMu.RUnlock()
	if lock != nil {
		return lock(session)
	}
	return bptmux.AcquirePaneLock(q.Root, session)
}

// Dispatch makes one pass in send-time order. Busy or typed composers remain
// pending, and a target's queue is drained strictly in order: see dispatchRecord.
func (q *Queue) Dispatch(ctx context.Context, target Target, report func(string)) error {
	return q.dispatch(ctx, target, nil, report)
}

// DispatchTargets runs the ordinary guarded dispatcher for only the named
// target lines. Records earlier in each selected target's line are retained, so
// a transport-specific wakeup cannot jump the local FIFO. Unrelated agents are
// never captured or probed.
func (q *Queue) DispatchTargets(ctx context.Context, target Target, targets []string, report func(string)) error {
	selected := make(map[string]struct{}, len(targets))
	for _, name := range targets {
		selected[name] = struct{}{}
	}
	return q.dispatch(ctx, target, selected, report)
}

func (q *Queue) dispatch(ctx context.Context, target Target, selected map[string]struct{}, report func(string)) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	_, err := q.dispatchPass(ctx, target, selected, report)
	return err
}

// dispatchPass is dispatch that also reports whether the pass ran. It did not
// when another pass held the dispatch lock or an operator action was waiting;
// the release timer (RunReleases) uses that to try again shortly instead of
// leaving a slot to the next periodic pass. The caller holds q.mu.
func (q *Queue) dispatchPass(ctx context.Context, target Target, selected map[string]struct{}, report func(string)) (bool, error) {
	if err := os.MkdirAll(q.Root, 0755); err != nil {
		return false, err
	}
	if q.operatorWaiting() {
		return false, nil
	}
	lock, err := os.OpenFile(filepath.Join(q.Root, ".dispatch.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return false, nil
		}
		return false, err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) //nolint:errcheck
	records, bad, err := q.pendingRecords()
	if err != nil {
		return true, err
	}
	for _, broken := range bad {
		if report != nil {
			report(fmt.Sprintf("msgq: could not read %s: %v", broken.path, broken.err))
		}
	}
	// With combined delivery on, every pass looks for writes by an older bp
	// first: it would not understand a combined paste (see batchcap.go).
	if q.Batch.Enabled {
		q.noteOlderWriters(records, report)
	}
	// One line per target, walked target by target: a line is a queue and the
	// records in it are only comparable with each other.
	targets, byTarget := lines(records)
	now := q.Now()
	timing := passTiming{started: time.Now()}
	for _, to := range targets {
		if selected != nil {
			if _, ok := selected[to]; !ok {
				continue
			}
		}
		// A line made only of held records waits for its first slot: nothing
		// is probed, captured or counted. Any record that is not held releases
		// the whole line (see releasedLine).
		ordinary, released := releasedLine(byTarget[to], now)
		if !released {
			continue
		}
		started := time.Now()
		line := &lineState{records: byTarget[to]}
		for _, rec := range byTarget[to] {
			if line.consumed[rec.ID] {
				continue
			}
			if !ordinary && q.deferCold(rec, line, report) {
				continue
			}
			q.dispatchRecord(ctx, target, rec, line, report)
		}
		timing.add(to, len(byTarget[to]), time.Since(started))
	}
	q.reportSlowPass(timing, report)
	return true, q.Cleanup()
}

// lines groups a pass's records into one line per target — the targets in the
// order their oldest message was sent, so the pass keeps walking the fleet in
// send-time order — and puts each line in DELIVERY order.
//
// Delivery order inside a line is (force, send time, id). The force part is the
// only new thing and it is what --force-busy buys: a message someone deliberately
// put in front of the queue is delivered before the ordinary traffic waiting for
// the same agent, and forced messages keep send order among themselves, because
// two of them are usually one conversation.
//
// One kind of ordinary record goes in front of the force records: one already in
// flight (inFlight). Its text has reached the pane, so it is no longer ordinary
// traffic waiting its turn but a delivery in progress, and only its own pass can
// finish it: recognise and clear its copy in the composer, resend it, or settle
// it. Sorted behind a later force record it never got that pass. Measured
// 2026-11-21: q915605609 was pasted, its trailing "@pr" was completed to
// "@probot-egitim" in the composer, and 14 minutes later a forced record took the
// head, was refused for "composer contains foreign text" (the completed copy),
// and held the line for 15 hours with the pasted record behind it.
func lines(records []record) ([]string, map[string][]record) {
	order := make([]string, 0, len(records))
	byTarget := make(map[string][]record, len(records))
	for _, rec := range records {
		if _, seen := byTarget[rec.To]; !seen {
			order = append(order, rec.To)
		}
		byTarget[rec.To] = append(byTarget[rec.To], rec)
	}
	group := func(rec record) int {
		switch {
		case inFlight(rec):
			return 0
		case rec.ForceBusy:
			return 1
		}
		return 2
	}
	for _, to := range order {
		line := byTarget[to]
		// A STABLE partition: the records arrive in (TS, id) order already, so
		// moving the groups to the front is the whole of the reordering and send
		// order survives inside each group.
		sort.SliceStable(line, func(i, j int) bool { return group(line[i]) < group(line[j]) })
	}
	return order, byTarget
}

// inFlight reports whether an ORDINARY record's text has already reached its
// pane and the delivery is not settled: it was pasted and could not be verified
// (NoRepaste with UnverifiedAt), or a torn or completed copy of it was cleared
// from the composer and it waits to be sent again (TornClears). A member of a
// combined paste is in flight from the moment its intent is written, and
// stays in front of every other record until the whole paste settles: no
// other text may go into the pane before that (see recoverBatch). A forced record
// is never in flight in this sense; it keeps its place among the force records
// and the follower interlock (forceReleased) governs it as before.
func inFlight(rec record) bool {
	return !rec.ForceBusy && (rec.Batch != nil || (rec.NoRepaste && rec.UnverifiedAt > 0) || rec.TornClears > 0)
}

// recoverUnit is the whole road of a record that may never be pasted again
// (NoRepaste), taken for the unit it belongs to: the record alone, or every
// still-pending member of its combined paste. Every step below reads, presses
// or clears the one text that delivery put into the pane, and every member
// gets the same outcome.
func (q *Queue) recoverUnit(ctx context.Context, target Target, u unit, line *lineState, report func(string)) {
	if u.batch() {
		q.recoverBatch(ctx, target, u, line, report)
		return
	}
	rec := u.lead()
	// Right after an unverified submit the composer may still show the text
	// that was already sent: under load (31-36 on 2026-10-08) Claude wrote
	// two health-watch messages to its transcript, yet the next pass read
	// them as hanging 1.5s later and closed both as "not delivered". Until
	// the screen has had time to settle, only the witness above may decide.
	if rec.UnverifiedAt > 0 && q.Now().Sub(time.Unix(0, int64(rec.UnverifiedAt*1e9))) < screenSettleGrace {
		line.block(rec.ID)
		return
	}
	if reason := q.recoveryBlock(rec); !rec.ForceBusy && reason != "" {
		q.rememberUnit(u, reason, report)
		// Unknown ownership cannot authorize keys. A readable exact/torn copy
		// is already proof of non-delivery, so close it with a loud notice now.
		seen := false
		if pane, err := target.CaptureAnsi(ctx, rec.To); err == nil {
			seen = true
			settled := rec.Message
			switch {
			case bptmux.ExactPaste(pane, []string{u.wire}):
				settled.Reason = hangingPasteReason + "; recovery blocked: " + reason
			case bptmux.DamagedPaste(pane, []string{u.wire}):
				settled.Reason = damagedPasteReason + "; recovery blocked: " + reason
			default:
				settled = Message{}
			}
			if settled.ID != "" {
				if !q.settleUnit(ctx, target, u.withReason(settled.Reason), report) {
					line.block(rec.ID)
				}
				return
			}
		}
		if !q.settleUnit(ctx, target, u, report) {
			if seen {
				// The composer was read and holds no copy of this text: the
				// record only waits for the witness. Ordinary records stay
				// behind it; a force record may pass (lineState.waitingHead).
				line.softBlock(rec.ID)
			} else {
				line.block(rec.ID)
			}
		}
		return
	}
	// Before waiting the window out: is the text simply sitting in the
	// composer, never submitted? The witness above already said it is not in
	// the transcript, so if the box holds it EXACTLY then the delivery never
	// completed and pressing Enter finishes it — no second paste, same
	// message. Measured 2026-08-23: without this the paste hangs until a
	// human presses Enter (probot-outreach did, on ig-kuanta) or until
	// another message to the same target happens to resolve it.
	// FORCED records are excluded, deliberately. The follower-force interlock
	// (designed with ada, field-verified 2026-08-21) holds a second forced
	// message while the first one still sits in the composer; finishing that
	// first paste here would dissolve the state the interlock waits on. The
	// case measured today was an ordinary record, so the fix is scoped to
	// ordinary records — an interlock nobody has reported a problem with is
	// not something to redesign as a side effect.
	if submitted, err := q.finishHangingUnit(ctx, target, u); err == nil && submitted {
		q.finishUnit(u, "delivered (hanging paste completed)", report)
		return
	} else if errors.Is(err, bptmux.ErrSubmitUnconfirmed) && rec.Reason != enterPendingReason {
		// Our Enter went in but the screen has not caught up. The frames read
		// right now still show the text, so judging them would close a
		// message that is being submitted as "hanging" and tell its sender it
		// failed. Restart the screen-settle grace from this Enter instead and
		// let the witness decide.
		unverifiedAt := float64(q.Now().UnixNano()) / 1e9
		q.updateUnit(u, func(message *Message) {
			message.Reason = enterPendingReason
			message.UnverifiedAt = unverifiedAt
		}, report)
		if report != nil {
			report(fmt.Sprintf("msgq: %s -> %s: Enter pressed on its hanging paste; waiting for the transcript witness", rec.ID, rec.To))
		}
		line.block(rec.ID)
		return
	} else if pane, err := target.CaptureAnsi(ctx, rec.To); err == nil && !rec.ForceBusy && holdsTorn(pane, u.wire) {
		// A TORN copy of our message is sitting in the box. This is the one
		// state in which "never paste again" may be lifted: the witness has
		// already said the text is not in the transcript, and the mutilated
		// copy on screen is positive evidence that this delivery never
		// completed — so a fresh paste cannot be a duplicate. Erase it and
		// let the ordinary path send the message whole.
		//
		// The alternative is what happened on 2026-08-25: the record sat
		// telling a human to press Enter, and Enter delivered 81 characters
		// of a 716-character instruction.
		clearReason := damagedPasteReason
		if rec.TornClears < tornClearMax {
			if cleared, clearErr := q.clearTornUnit(ctx, target, u); clearErr == nil && cleared {
				q.updateUnit(u, func(message *Message) {
					message.NoRepaste = false
					message.TornClears++
					message.Attempts = 0
					message.Reason = tornClearedReason
				}, report)
				if report != nil {
					for _, member := range u.members {
						report(fmt.Sprintf("msgq: %s had a torn copy in the composer; cleared and will be resent (%d/%d)", member.ID, member.TornClears+1, tornClearMax))
					}
				}
				line.block(rec.ID)
				return
			} else if clearErr != nil {
				clearReason += "; " + clearErr.Error()
			}
		}
		// Could not erase it (busy pane, refusal, or the bound is spent):
		// say plainly that Enter is the wrong key here.
		q.rememberUnit(u, clearReason, report)
		// With the budget spent this record can never be delivered by bp, so
		// it must be CLOSED rather than held. Held is what happened to
		// q379943625: the bound was reached on 25 Aug and the record sat
		// pending until 31 Aug, blocking its target's line, until a human
		// happened to clear the composer. A record bp cannot finish belongs
		// in the sender's hands, with the reason attached.
		if rec.TornClears >= tornClearMax {
			// The reason travels with the records: settleUnit reads it to
			// choose the closing status, and q.remember above only wrote it to
			// disk.
			if q.settleUnit(ctx, target, u.withReason(clearReason), report) {
				return
			}
		}
		line.block(rec.ID)
		return
	} else if err == nil && !rec.ForceBusy && (stillHolds(pane, u.wire) || (rec.Reason == enterPendingReason && bptmux.ChipFor(pane, u.wire))) {
		// bp could not finish it (a damaged box, a busy or asking pane, a
		// forced record) but the text IS still sitting there — so the record
		// must say what a PERSON should do. The old wording named the
		// mechanism ("waiting for the transcript witness"), which is true and
		// useless: the witness cannot settle a message that was never
		// submitted, and probot-outreach found three of these by looking at
		// panes rather than at bp (2026-08-23). A reason that suggests no
		// action is the silent kind of stuck.
		//
		// A Claude chip counts here only after bp's own Enter on it was not
		// taken (enterPendingReason): before that it is not known to be stuck.
		//
		// Forced records skip this too: their held composer is the interlock
		// doing its job, and it has its own ceiling below (holdForce). Two
		// tests caught me changing that path tonight; the interlock stays
		// exactly as ada and I built it.
		reason := hangingPasteReason
		if bptmux.DamagedPaste(pane, []string{u.wire}) {
			reason = damagedPasteReason
		}
		unsettled := u.withReason(reason)
		q.rememberUnit(unsettled, reason, report)
		if !q.settleUnit(ctx, target, unsettled, report) {
			line.block(rec.ID)
		}
		return
	}
	// The text is NOT in the composer any more (it was submitted, cleared, or
	// the TUI dropped it). Two consequences, both measured 2026-08-23 when a
	// record like this held probot-outreach's queue for 200 seconds and its
	// advice sent them to press Enter on an empty composer:
	//
	//  - The reason must stop saying "one Enter finishes it". Nothing is
	//    there to finish; the record is only aging toward its close.
	//  - It must stop blocking the LINE. Head-of-line exists so a later
	//    message cannot overtake one that is about to be delivered — but this
	//    record will never be pasted again, and the pane it guards is free.
	//    Holding the queue behind it buys nothing and costs every message
	//    after it. A forced record still holds, because its interlock is a
	//    different promise (see holdForce).
	// Only the two "text was hanging" wordings are replaced. A record that got
	// here through exhausted attempts keeps ITS reason, because
	// settleUnit reads it to choose the closing status — overwriting it
	// would report a proven failure as a probable delivery. (Caught by
	// TestProvenFailureBacksOffAndStopsAtThreeAttempts, which is exactly the
	// kind of thing a blanket assignment breaks quietly.)
	if rec.Reason == unverifiedReason || rec.Reason == pasteNotVisibleReason || rec.Reason == hangingPasteReason || rec.Reason == enterPendingReason || strings.HasPrefix(rec.Reason, damagedPasteReason) {
		q.rememberUnit(u, unverifiedGoneReason, report)
	}
	if !q.settleUnit(ctx, target, u, report) && rec.ForceBusy {
		line.block(rec.ID)
		if rec.ForceBusy {
			// A forced message whose paste could not be confirmed holds the line
			// like any other, but with a ceiling: see forceReleased.
			line.holdForce(rec.ID, rec.ForcedAt)
		}
	}
}

// dispatchRecord decides what happens to ONE pending record in this pass.
//
// The head-of-line rule lives here, and it is what makes the queue a queue. Every
// record for one target sits in a line ordered by send time. The transcript
// WITNESS still runs for each of them — a witness is proof of a past delivery, not
// a new one, so letting it close a young record cannot reorder anything — but every
// ACTION that touches the pane (Send, the never-paste-again settlement, a backoff
// retry, torn-paste recovery) is applied only to the record at the HEAD. While
// the head stays pending, the records behind it are skipped with a reason that
// names it.
//
// The cost is bounded and deliberate: a NoRepaste head can hold its line for up to
// witnessWindow (15 minutes) while the transcript is given its chance. In
// instruction traffic ORDER beats latency — the 2026-08-17 incident delivered a
// "STOP/CANCEL" correction after the instruction it cancelled, and fifteen minutes of
// silence would have been the cheaper failure by far.
func (q *Queue) dispatchRecord(ctx context.Context, target Target, rec record, line *lineState, report func(string)) {
	// A record whose delivery body could not be rendered (framing failed) is
	// held here, never pasted raw, and left visible in the queue with a reason.
	// It travelled this far only so the dedup readers could still see it. (D3.)
	if rec.renderErr != nil {
		if report != nil {
			report(fmt.Sprintf("msgq: %s held: %v", rec.ID, rec.renderErr))
		}
		q.remember(rec.path, rec.Message, "held: "+rec.renderErr.Error(), report)
		line.block(rec.ID)
		return
	}
	// Legacy records must not authorize Enter, cleanup, or a fresh paste.
	err := messagetext.Validate(rec.Wire())
	if err == nil {
		err = messagetext.Label(rec.From)
	}
	if err != nil {
		q.remember(rec.path, rec.Message, "blocked: "+err.Error(), report)
		line.block(rec.ID)
		return
	}
	// Delivery is a past fact, independent of the current pane, runtime or turn.
	// Legacy cleanup records already contain this proof, even after a restart.
	if rec.Cleanup || q.witnessedIn(line, rec) {
		q.settleDelivered(rec, line, report)
		return
	}
	if err := messagetext.Sender(rec.From); err != nil {
		q.remember(rec.path, rec.Message, "blocked: "+err.Error(), report)
		line.block(rec.ID)
		return
	}
	if !target.HasSession(ctx, rec.To) {
		q.remember(rec.path, rec.Message, "target closed; waiting for it to reopen", report)
		return
	}
	if held := line.hold(rec); held != "" && !q.forceReleased(rec, line) {
		q.remember(rec.path, rec.Message, held, report)
		return
	}
	// A record that may never be pasted again gets no further than this. The witness
	// above is its only way to a "delivered" close; everything below exists to put
	// text into a pane, and for this record that is precisely what must not happen.
	if rec.NoRepaste {
		q.recoverUnit(ctx, target, q.unitOf(rec, line, report), line, report)
		return
	}
	// From here on the pane is touched, so the pane belongs to this process alone:
	// capture, verify, paste, submit and verify are one critical section. Without it
	// another bp pasting into the same composer turns two messages into one (the
	// digest/instruction merge of 2026-08-17).
	release, err := q.lockPane(rec.To)
	if err != nil {
		q.remember(rec.path, rec.Message, paneLockReason(err), report)
		line.block(rec.ID)
		return
	}
	defer release()
	pane, captureErr := target.Capture(ctx, rec.To)
	paneAnsi, ansiErr := target.CaptureAnsi(ctx, rec.To)
	if captureErr != nil || ansiErr != nil {
		// Nothing is known about this pane, so nothing younger may pass it either.
		line.block(rec.ID)
		return
	}
	// If Antigravity's inline CLI feedback survey is covering the prompt, skip
	// it with [0] Skip under the pane lock we already hold, then re-read the
	// pane so delivery proceeds without waiting for a periodic sweep.
	if bptmux.AgyFeedbackSurvey(pane) {
		if dismisser, ok := target.(agySurveyDismisser); ok {
			if dismissed, derr := dismisser.DismissAgyFeedbackSurvey(ctx, rec.To); derr == nil && dismissed {
				if report != nil {
					report("msgq: dismissed Antigravity feedback survey on " + rec.To + " with [0] Skip")
				}
				pane, captureErr = target.Capture(ctx, rec.To)
				paneAnsi, ansiErr = target.CaptureAnsi(ctx, rec.To)
				if captureErr != nil || ansiErr != nil {
					line.block(rec.ID)
					return
				}
			}
		}
	}
	// Two gates, one verdict. The screen is asked first because it is free and
	// answers for every pane type; the transcript is asked only when the screen says
	// idle, and it is the one that sees a streaming turn. Both produce the SAME
	// record reason: from the queue's side there is no difference between the two
	// kinds of busy, and the reason a human reads should not depend on which gate
	// happened to catch it.
	//
	// A forced record is the one thing that walks past this, in BOTH its forms: the
	// spinner on the screen and the open turn only the transcript can see. That is
	// what the flag is for — a message from Tuna's phone must not sit out a tool
	// phase, which is most of a busy agent's time. It goes in through SendForce
	// below, so the delivery keeps the pane lock, the composer refusals and the
	// verification; what it gives up is the screen's ability to CONFIRM it, which
	// is why such a record usually ends up in the transcript witness's hands.
	// ...with ONE pane type excepted from the exception (2026-08-22): a busy
	// HERMES pane. There, submitting text mid-turn INTERRUPTS the turn instead of
	// queueing behind it — the pane says so itself, drawing
	// "⚕ ❯ msg=interrupt · /queue · …" while it works (measured in
	// blueprint-hermes-test). A forced record would therefore not jump the queue,
	// it would cancel the work the sender wanted to reach. Client.SendForce
	// refuses this too and is the real guarantee; the check is repeated here so the
	// record gets the honest "pane is working" reason a human can read in `bp q`
	// instead of a delivery error.
	//
	// An in-flight record (one whose torn copy was cleared and which waits to be
	// resent) facing a merely WORKING pane holds the line softly: its composer
	// copy is gone, so a force record may go in first, exactly as it did before
	// in-flight records were sorted in front of it. Making Tuna's forced message
	// wait out a whole turn would turn the ordering fix into a latency bug.
	if q.RuntimeBlock != nil {
		if reason := q.RuntimeBlock(rec.To, rec.ForceBusy); reason != "" {
			q.remember(rec.path, rec.Message, reason, report)
			if inFlight(rec) && q.RuntimeBlock(rec.To, true) == "" {
				line.softBlock(rec.ID)
			} else {
				line.block(rec.ID)
			}
			return
		}
	}
	if (!rec.ForceBusy || bptmux.HermesPane(pane)) && (bptmux.Busy(pane) || (q.RuntimeBlock == nil && q.TurnOpen != nil && q.TurnOpen(rec.To))) {
		q.remember(rec.path, rec.Message, bptmux.BlockedByBusyPane, report)
		if inFlight(rec) {
			line.softBlock(rec.ID)
		} else {
			line.block(rec.ID)
		}
		return
	}
	// A non-empty composer used to end the attempt right here, and that is how the
	// queue blocked itself: our OWN unsubmitted paste of this very message looked
	// exactly like a busy human. Now the pane is asked WHY it cannot take the
	// message, and an empty answer means Send may proceed — including when the
	// composer holds text provably ours, which Send knows how to finish. Every other
	// answer is recorded on the queue record, so a message that waits does not wait
	// silently.
	// A forced record asks the composer-only question: it overrides the working
	// agent, never the contents of the box. Everything the ordinary gate refuses
	// for — a paste chip, somebody's half-written line — refuses it too.
	blocked := bptmux.ComposerBlockReason
	if rec.ForceBusy {
		blocked = bptmux.ComposerContentBlockReason
	}
	if reason := blocked(paneAnsi, []string{rec.Wire()}); reason != "" {
		q.remember(rec.path, rec.Message, reason, report)
		line.block(rec.ID)
		return
	}
	if reason := bptmux.UsageLimitReason(paneAnsi); reason != "" {
		q.waitForUsageLimit(rec.path, rec.Message, reason, report)
		line.block(rec.ID)
		return
	}
	if isUsageLimitWait(rec.Reason) {
		resumed := rec.Message
		resumed.Reason, resumed.NextTry = "", 0
		q.update(rec.path, resumed, report)
		if report != nil {
			report(fmt.Sprintf("msgq: %s -> %s usage limit cleared; retrying delivery", rec.ID, rec.To))
		}
		rec.Message = resumed
	}
	// Backing off after a proven failure. The witness above already ran, so a
	// message that did arrive still closes on time; only the PASTE waits.
	if rec.NextTry > 0 && q.Now().Before(time.Unix(0, int64(rec.NextTry*1e9))) {
		line.block(rec.ID)
		return
	}
	// The pane is free: drop any stale reason before handing over to Send.
	q.remember(rec.path, rec.Message, "", report)
	message := rec.Message
	// Forced records go in through the door that may type into a working pane.
	// Everything else about the delivery is identical — same lock, same
	// verification, same error contract.
	deliver := target.Send
	if message.ForceBusy {
		deliver = target.SendForce
	}
	intent := message
	intent.NoRepaste, intent.Reason = true, unverifiedReason
	if q.Binding != nil {
		intent.AttemptBinding = q.Binding(rec.To)
		if intent.AttemptBinding == "" {
			q.remember(rec.path, message, "runtime unknown: delivery binding unavailable", report)
			line.block(rec.ID)
			return
		}
	}
	// With combined delivery on, the records waiting right behind this one may
	// go into the same prompt (batch.go). Everything above was decided for the
	// head and holds for them too: same pane, same lock, same runtime and
	// binding. Forced records never combine.
	if !message.ForceBusy {
		if members := q.collectBatch(rec, line, paneAnsi, intent.AttemptBinding, report); len(members) > 1 {
			q.deliverBatch(ctx, target, members, intent.AttemptBinding, line, report)
			return
		}
	}
	if err := writePending(rec.path, intent); err != nil {
		line.block(rec.ID)
		if report != nil {
			report(fmt.Sprintf("msgq: send intent not durable for %s; no input sent: %v", rec.ID, err))
		}
		return
	}
	message.AttemptBinding = intent.AttemptBinding
	err = deliver(ctx, rec.To, message.Wire())
	// The moment a forced text reached the pane, recorded whatever the verdict on it
	// was: delivered, unconfirmed, or provably broken all mean keystrokes went in,
	// and it is the keystrokes the record behind this one has to wait out. The
	// refusals (a working pane, someone typing, a shell) injected nothing and start
	// no clock — a zero ForcedAt is what stops forceReleased from ever letting a
	// follower through on a record that never touched the composer.
	if message.ForceBusy && (err == nil || errors.Is(err, bptmux.ErrUnverified) || errors.Is(err, bptmux.ErrNotReady)) {
		message.ForcedAt = float64(q.Now().UnixNano()) / 1e9
	}
	if err != nil {
		q.sendFailed(ctx, target, rec, message, intent.AttemptBinding, err, line, report)
		return
	}
	// Delivered. The line is closed for the rest of this pass even though this
	// record is gone: the next message must be pasted by a pass whose own capture
	// and witness have seen this one leave the composer. Two pastes in one pass is
	// how one agent was handed three messages inside a single second.
	line.delivered = message.ID
	if err := q.finish(rec.path, message, "delivered"); err != nil {
		if report != nil {
			report(fmt.Sprintf("msgq: could not finish %s: %v", message.ID, err))
		}
		return
	}
	if report != nil {
		report(fmt.Sprintf("delivered: %s -> %s", message.ID, message.To))
	}
}

// sendFailed is what a delivery does with a send error: the single record's
// rules, shared with a combined paste that was proven not to have gone in (its
// head takes this road; see deliverBatch). message is the record as it stood
// before its send intent was written.
func (q *Queue) sendFailed(ctx context.Context, target Target, rec record, message Message, binding string, err error, line *lineState, report func(string)) {
	line.block(rec.ID)
	message.AttemptBinding = binding
	if isOwnedComposerRepairStop(err) {
		q.retryComposerClear(rec.path, message, err, report)
		return
	}
	if errors.Is(err, bptmux.ErrNotAgent) || errors.Is(err, bptmux.ErrTyping) || errors.Is(err, bptmux.ErrBusy) || errors.Is(err, bptmux.ErrDialog) {
		message.Reason = err.Error()
		q.update(rec.path, message, report)
	}
	if errors.Is(err, bptmux.ErrNotAgent) {
		// The target dropped to a shell: leave the message PENDING (never lose
		// it, never type into the shell) and report the skip. A later pass
		// delivers it if the target becomes an agent again.
		if report != nil {
			report(fmt.Sprintf("msgq: %s -> %s skipped: target not an agent", message.ID, message.To))
		}
		return
	}
	if errors.Is(err, bptmux.ErrTyping) {
		if report != nil {
			report(fmt.Sprintf("msgq: %s -> %s was not sent; composer clear stopped with the visible remainder recorded: %v", message.ID, message.To, err))
		}
		return
	}
	if errors.Is(err, bptmux.ErrBusy) {
		// The pane started a turn between the capture above and the paste.
		// Nothing was injected — this is the ordinary busy wait, recorded under
		// the same reason the capture would have given.
		reason := bptmux.BlockedByBusyPane
		if strings.Contains(err.Error(), "composer clear stopped") {
			reason = err.Error()
		}
		q.remember(rec.path, message, reason, report)
		return
	}
	if errors.Is(err, bptmux.ErrUsageLimited) {
		q.waitForUsageLimit(rec.path, message, err.Error(), report)
		return
	}
	if errors.Is(err, bptmux.ErrNotReady) {
		// PROVEN non-delivery (expired login, foreign composer): the message
		// stays PENDING, but not unconditionally and not forever.
		q.retryLater(rec.path, message, err, report)
		return
	}
	if errors.Is(err, bptmux.ErrUnverified) {
		// The frame at the moment of failure, into the log. This class has
		// resisted reproduction: probot-outreach sees it on roughly half of
		// every seven-pane batch, while 25 controlled deliveries here (long,
		// short, concurrent up to seven, busy, queued) all succeeded — the
		// difference lives in their long-running, high-context panes and
		// cannot be staged cheaply. So instead of reproducing it, bp records
		// what the screen looked like when it happened; the next real
		// occurrence carries its own evidence.
		// The same frame and cause also go on the record: a CLI sender's log
		// (the WhatsApp bridge's, for one) does not keep this report.
		message.UnverifiedCause = err.Error()
		if pane, capErr := target.Capture(ctx, rec.To); capErr == nil {
			message.UnverifiedScreen = paneTail(pane, unverifiedSnapshotRows)
			if report != nil {
				report(fmt.Sprintf("msgq: %s -> %s UNVERIFIED (%v); final screen rows:\n%s",
					message.ID, message.To, err, message.UnverifiedScreen))
			}
		}
		// Injected and submitted, but nothing confirmed it either way. Closing
		// the record here — the old behavior — is honest only when nobody could
		// ever settle it: if the text never landed the message is silently LOST,
		// and if it did land the transcript witness would have closed the record
		// by itself. So whenever the witness could recognise this text, the
		// record is KEPT OPEN and marked never-paste-again: no copy can come out
		// of it, and the only remaining source of truth gets its chance.
		//
		// It also counts as a DELIVERY for this pass: something went into that
		// composer, and nothing else may follow it until a later pass has seen
		// the composer clear.
		line.delivered = message.ID
		if q.CanWitness != nil && q.CanWitness(message.Wire()) {
			message.NoRepaste, message.Reason, message.NextTry = true, unverifiedReasonFor(err), 0
			message.UnverifiedAt = float64(q.Now().UnixNano()) / 1e9
			q.update(rec.path, message, report)
			if report != nil {
				report(fmt.Sprintf("delivery UNVERIFIED: %s -> %s; it will not be pasted again; waiting for the transcript witness", message.ID, message.To))
			}
			return
		}
		// Short commands cannot be found by the transcript witness. Never close
		// them as delivered without a witness. An exact idle composer gets the
		// same guarded one-Enter recovery as a witnessable hanging paste.
		message.NoRepaste = true
		message.Reason = shortUnverifiedReason
		shortRec := rec
		shortRec.Message = message
		if submitted, submitErr := q.finishHangingPaste(ctx, target, shortRec); submitErr == nil && submitted {
			if err := q.finish(rec.path, message, "delivered (hanging paste completed)"); err != nil && report != nil {
				report(fmt.Sprintf("msgq: could not finish %s: %v", message.ID, err))
			}
			return
		}
		if pane, capErr := target.CaptureAnsi(ctx, rec.To); capErr == nil {
			switch {
			case bptmux.ExactPaste(pane, []string{message.Wire()}):
				message.Reason = hangingPasteReason
			case bptmux.DamagedPaste(pane, []string{message.Wire()}):
				message.Reason = damagedPasteReason
			}
		}
		q.settleUnrepasted(ctx, target, rec.path, message, report)
		return
	}
	if report != nil {
		report(fmt.Sprintf("msgq: could not send %s: %v", message.ID, err))
	}
}

// A transcript witness proves delivery, not ownership of today's composer.
// Close delivery immediately. Never schedule C-u/Enter against a later turn or
// runtime: even identical text could now be a user's draft in another session.
func (q *Queue) settleDelivered(rec record, line *lineState, report func(string)) {
	message := rec.Message
	message.Cleanup, message.NextTry = false, 0
	if err := q.finish(rec.path, message, "delivered (found in transcript)"); err != nil {
		// Preserve proof if the terminal write failed and the witness disappears
		// after a session switch. Cleanup remains a read-compatible no-repaste flag.
		message.Cleanup = true
		q.update(rec.path, message, report)
		line.block(rec.ID)
		if report != nil {
			report(fmt.Sprintf("msgq: could not finish confirmed delivery %s: %v", rec.ID, err))
		}
		return
	}
	if report != nil {
		report(fmt.Sprintf("delivered earlier: %s -> %s (found in transcript; composer untouched)", rec.ID, rec.To))
	}
}

// Delivery records are evidence. Retention is explicit, never a dispatch side effect.
func (q *Queue) Cleanup() error { return nil }

func (q *Queue) Run(ctx context.Context, interval time.Duration, target Target, report func(string)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	work := make(chan struct{}, 1)
	work <- struct{}{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			select {
			case work <- struct{}{}:
			default:
			}
		case <-work:
			if err := q.Dispatch(ctx, target, report); err != nil && report != nil {
				report("msgq: " + err.Error())
			}
		}
	}
}

// Delivery states reported to remote senders (P2P, the HTTP API, A2A).
const (
	DeliveryAccepted   = "accepted"
	DeliveryUnverified = "unverified"
	DeliveryDelivered  = "delivered"
	DeliveryFailed     = "failed"
)

// DeliveryState maps a queue record to the state every transport reports:
// accepted while it waits, unverified when it was typed but not confirmed,
// delivered, or failed (with the final status as the reason). One mapping
// keeps P2P and HTTP statuses from diverging.
func DeliveryState(m Message) (state, reason string) {
	switch {
	case m.Cleanup:
		return DeliveryDelivered, m.Reason
	case IsUnverifiedDelivery(m.Status):
		return DeliveryUnverified, m.Reason
	case IsVerifiedDelivery(m.Status):
		return DeliveryDelivered, m.Reason
	case m.Status != "":
		return DeliveryFailed, m.Status
	}
	return DeliveryAccepted, m.Reason
}
