# Message delivery and reliability

`queued` means bp stored work for delivery, not that the recipient read it.
`delivered` means the harness observed a verified submit, or a transcript witness
confirmed an inbound user message. Neither means the agent completed the request.
`unverified` must never be treated as success or permission to send another copy.

## Sending and recovery

Online `bp msg`, including immediate delivery, now enters the durable queue.
The first attempt and later dispatches use the same runtime, draft and modal gates.
Every online send has a channel ID. Inspect that channel again before reporting its
state: a previous `queued` result can already have become `delivered`.

Before sending input, bp syncs a no-repaste intent to disk. If the dispatcher dies
between CLI input and its receipt, the next process cannot blindly paste again.
This is conservative: a crash before any input may also leave an uncertain message.
The filesystem and a third-party TUI do not share an atomic transaction, so bp does
not claim unconditional exactly-once delivery.

Automatic hanging-paste recovery requires the same verified runtime, native thread
and pane process as the original attempt. Unknown runtime and legacy attempts
without that binding cannot authorize Enter or clearing. Transcript confirmation
is terminal; it never schedules cleanup against a later user draft. A remaining
copy is protected as input, and subsequent deliveries wait.

A Claude paste that collapsed into a chip (`[Pasted text #N +K lines]`) is
recovered the same way when the chip is all the composer holds and its line
count is the one Claude gives the message (K line breaks; no count for a
single-line paste), with the same session binding and an idle pane. bp presses
Enter once and waits for the transcript, because the chip's content cannot be
read; a second Enter the pane does not take closes the message as hanging.
Codex and OpenCode chips are not submitted this way.

A composer that is still empty right after the paste is waited for like a paste
still arriving, within the same bound and without pressing a key. If the text or
a chip appears, the send continues as usual. If nothing appears, the delivery is
unverified with its own cause ("the paste never became visible ... Enter WAS NOT
PRESSED") and the record says Enter was not pressed; a paste that shows up later
is finished by the recovery above once the screen-settle grace has passed.

A leftover the operator no longer wants delivered is erased with `bp qclear`,
under the same ownership evidence (session binding, exact text or this
message's chip, idle pane, no open turn, transcript witness negative). The key
is Ctrl-u: on Claude Code 2.1.332 one press removes a whole paste chip, in the
vim editor mode's INSERT and NORMAL states alike, and a verbatim paste takes
one press per row with the usual stall guard. The composer must read empty
afterwards; otherwise nothing more is pressed. A closed record is rewritten in
`done/` and its new final state is appended to `messages.jsonl`, whose readers
take the last line for an id.

Concurrent local retries of identical in-flight text share a channel. Repeating
text after a completed delivery is treated as a new instruction. P2P retries use
an explicit peer/channel idempotency key that survives completed delivery.
Cancellation takes the dispatcher lock. If a send is in progress, cancellation
reports refusal rather than claiming the recipient can no longer receive it.

## Waiting for the target

A message waits while its target cannot take it, and the queue record names
why (`bp q`, `bp qstat`):

- `runtime working (turn in progress since HH:MM)`: the transcript shows a turn
  that started then and has not ended. `or earlier` means the turn began before
  the part of the transcript bp reads. The time changes only when a new turn
  starts, so a reason that keeps the same time while the pane is idle points at
  a stuck turn, not a busy agent. A turn whose last record is older than 15
  minutes no longer counts as working when the pane shows no spinner.
- `target login expired; waiting for re-login`: the newest request of a Claude
  session was refused for authentication. Claude Code records this as a
  synthetic assistant message (`isApiErrorMessage`, `error:
  "authentication_failed"`, text such as "Login expired · Please run /login")
  and closes the turn, so the pane looks idle; a message pasted there is only
  answered by the same error. The hold ends when the transcript shows a real
  answer, when the credentials file of the pane's Claude configuration
  directory (`CLAUDE_CONFIG_DIR`, else `~/.claude`) is written after the
  failure, or one hour after it. bp holds nothing when it cannot find that file.
  `--force-busy` passes the hold.
- `queued: <id> is ahead` and `queued: <id> was delivered in this pass`: the
  line waits for its head, and at most one message per target is pasted per
  dispatch pass (every 30 seconds); look at the head's reason.

The daemon logs one line when a dispatch pass takes longer than a minute
(`msgq: slow delivery pass: ...`, naming the slowest lines), at most once per
ten minutes.

## Combined delivery

Off by default (`delivery.batch`, see [configuration](configuration.md);
`delivery.batchTargets` limits it to named agents, `delivery.batchHighlight`
picks the senders the header names). When it is on and a Claude
agent frees up, the plain local messages waiting next in
its line go in as ONE prompt instead of one message per dispatch pass:

```
[batch b123.3.4f0c2a: 3 messages delivered together]

[message 1 of 3, batch b123.3.4f0c2a]
[sender-a] first message, verbatim

[message 2 of 3, batch b123.3.4f0c2a]
[sender-b] second message, verbatim
...
```

When members come from highlighted senders (by default the human channels
`wa` and `whatsapp`), the header names them, and the order stays the line
order:

```
[batch b123.5.4f0c2a: 5 messages delivered together; from whatsapp: message 2, 4; from relay-agent: message 5]
```

Each part is the message exactly as it would have been pasted alone, sender
prefix included. The batch id (head id, member count, a short hash of the
member ids and paste time) is in the header and in every separator, so no two
combined texts share a prefix, and a separator plus a member's text names that
member inside that one paste. Only messages directly behind the head of the
line, in line order, join; the first one that may not join ends the prompt and
goes on a later pass as before. Messages that always go alone: forced
(`--force-busy`) and scheduled (announcement) records, records from outside
this machine (any record with an origin, whether or not framing is wired;
their untrusted-input frame stays a paste of its own), records bp already
pasted or tried (unverified, torn, retried, backing off), slash and `!`
commands, and texts too short for the transcript witness. Only Claude Code
targets are eligible, only with an empty composer, and only while no other
paste to that target is unresolved: its transcript stores the whole prompt as
one user record, in which the witness finds each member (verified on Claude
Code 2.1.332 with a three-message, multi-line prompt, both submitted directly
and recovered from a `[Pasted text #N +K lines]` chip). The Codex witness
compares whole messages, and Hermes and OpenCode have no transcript witness,
so they keep single delivery.

Every message keeps its own record, id and status. Before the paste each one
is written with the no-repaste intent and a `batch` field (batch id, member
ids in paste order, SHA-256 of the combined text, paste time); `bp q`/`bp
qstat` and `messages.jsonl` name the batch. After the paste all members share
one outcome:

- verified: all are delivered;
- unverified: all wait for the transcript witness, never to be pasted again,
  from one window that starts at the paste; each sender is told that the
  outcome is shared (a sentence of its own in the notice);
- refused before any keystroke, or proven not delivered (`ErrNotReady`, a
  usage limit): the members get their records back unchanged and the head
  takes the single-message path;
- any other error: all keep the intent, like a single message.

Recovery of an unverified combined paste is stricter than for one message:

- It holds the target's line until every member has settled (at most the
  15-minute witness window), so no later paste can be mistaken for it. A
  forced message passes it under the same condition as it passes an
  unresolved single message, and only when the composer was just seen
  complete and empty: never in the first seconds after the paste, after a key
  was pressed on it, or while anything is in the box. The forced text can
  never match the combined one (exact match only), and a chip is acted on
  only while no other paste to the target is unresolved, so the two pastes
  cannot be confused.
- It acts only on the exact combined text in a complete composer view (no
  wide-character leniency, no related or torn copies), or on a chip whose line
  count matches while no other paste to the target is unresolved. A torn copy
  is never cleared or resent; it waits for the witness and closes
  `unconfirmed`.
- Once the transcript has any member, no key touches that paste again. The
  member found closes `delivered (found in transcript)`; the others wait for
  their own witness and otherwise close `unconfirmed` (nothing is assumed
  delivered by association).
- A member canceled after the paste stops all keys on it (the box would still
  carry its text).
- A restart or a CLI pass rebuilds the combined text from the member records.
  If a member no longer carries the batch (an older bp rewrote it), is
  missing, or the rebuild does not hash to what was pasted, no key is pressed
  on that paste, ever. After one minute, if the composer is seen complete,
  empty and without a chip, the members are released to ordinary pending
  records (`released from combined paste ...`) and sent again alone unless the
  witness finds them first. While anything is in the box they stay held; an
  exact copy of the rebuilt text closes them `not delivered (hanging in
  composer)` at once, anything else closes them `unconfirmed` when the window
  ends, and the senders are told to remove the leftover with `bp qclear <id>`
  or submit it. If the target's screen cannot be read, they are held the
  same way, without keys or release, and close `unconfirmed` when the window
  ends, with a notice that says bp could not read the screen. A missed
  witness can mean a duplicate; it never means a silent loss.
- The single-message paths never act on a combined paste: a composer that
  shows a batch header or separator and is not exactly the text being checked
  counts as someone else's text (no Enter, no Ctrl-u), even for records that
  lost their `batch` field.

Known limits of that guard:

- A message that itself quotes a well-formed batch header or separator loses
  the lenient (wide-character) recovery and may close `not delivered
  (verification failed)`, even with batching off.
- A combined paste shown as scrolled plain text (not a chip) can scroll its
  markers out of view, and then the guard does not see them.

The witness finds a member only inside its own paste: its separator (which
names the batch id) followed by its text, from the paste time. The same text
sent in another prompt never closes it. One dispatch pass reads the target's
transcript once per combined paste for all members (plus one fresh read after
a key, to confirm it), instead of two reads per member.

`bp qclear` on any member clears the whole combined paste, with every check
applied to every member and the same strict composer match, and closes the
members that were not canceled. This includes a member an older bp rewrote
without its `batch` field: qclear finds the batch through the other members'
records. It refuses when the combined text cannot be rebuilt (a member record
was edited or is gone); clear that box by hand.

On disk only the head of a combined paste stores `noRepaste`; the other
members store `batch` and bp reads them as never to be pasted again. A bp
without combined delivery ignores the `batch` field, so it sees one unverified
message and messages still to deliver, never members stranded behind a text it
cannot recognise. See [configuration](configuration.md#combined-delivery) for
running mixed versions.

## Sender evidence

Normal messages cannot leave with a bare unknown sender. `bp whoami` reports the
available evidence and failure reason. A unique pane found in the actual caller's
process ancestry can provide an explicitly uncertain parent context, such as
`writer?`; it does not establish a particular CLI subagent or hierarchy authority.
Cwd, AGENT and inherited shared-daemon tmux state are not identity proofs.

New local message records retain `sender_evidence` (label, source, thread, parent,
confidence, authority and sending PID). `attempt_binding` identifies the delivery
target, not the sender. Remote `origin` remains receiver-authored provenance:
authenticated peer identity and claimed agent identity are separate facts.
Historical records are retained unchanged; absent evidence is not reconstructed
from a message's subject.
Legacy pending records with a bare unknown sender cannot submit or recover input;
they remain stored with an explicit block reason. Existing transcript proof can
still settle a past delivery. An offline digest containing an anonymous legacy
entry is refused without changing the spool.

## Scenario coverage

The terminal suite uses private real tmux servers and deterministic fake CLIs.
It exercises the actual bp executable without spending model quota. Go tests also
cover adapters, queue transitions, process evidence and transport retries.

| Scenario | Required result | Evidence / limitation |
| --- | --- | --- |
| Ready recipient, immediate send | Durable channel; one submit | Real tmux + fake Claude; queue audit fields checked |
| Recipient working or streaming | Normal message waits | Runtime/turn tests and real tmux busy-to-idle delivery |
| Unknown/stale/conflicting runtime | No ordinary or recovery input | Normal/force gate and unknown-recovery regressions |
| Fresh Claude, only local commands | First task allowed only with binding and empty native composer | Metadata-only bootstrap; busy/draft protection |
| Compact without another user turn | Use native compact evidence, not the old open turn | Real tmux Claude compact regression |
| Native resume, same pane | Old attempt cannot touch the new conversation | Changed-thread/runtime/PID tests; local Claude observation-switch fixture |
| Native Claude continuation | Follow only current-process handoffs | Current/historical/conflicting/cyclic/wrong-cwd fixtures |
| User draft, modal, search, paste chip | Preserve input and wait | Adapter fixtures; real tmux draft checks |
| Vim normal/insert, control-byte payload | Safe literal paste or refusal; no forged envelope | Real tmux Claude/Codex Vim matrix and hostile text tests |
| Delayed transcript after submit | No automatic duplicate | Witness tests; child-process crash before receipt |
| Confirmed delivery while working | Terminal receipt; no deferred cleanup | Both harnesses: fails on 1.7.3, passes after 1.7.4 |
| Parallel identical retries | One in-flight channel and one delivery | 24 queue instances; 8 concurrent CLI processes in real tmux |
| Queued head plus new message | New message cannot use a faster delivery path | CLI FIFO regression; one delivery per target/pass |
| Cancel races with dispatcher | Refuse an in-progress cancel; no false success | Two independent queue instances sharing the OS lock |
| Runtime/identity environment absent | No guessed authority or anonymous send | Missing-TMUX real process ancestry; unknown sender refusal |
| Legacy anonymous queue/spool record | Preserve evidence, block input; past witness may settle | Empty/unknown sender with first-send and recovery fixtures; fails on 1.7.5 |
| Remote retry/lost ACK/restart | Same remote channel, same local receipt | libp2p tests; public relay path separately tested in 1.7.1 |
| Offline local target | Retain existing offline spool until opening | Existing spool tests; this legacy path still lacks per-message channel IDs |
| Upgrade with open sessions | Compare running executable, not only installed version | Host service SHA checks; old laptop workers do not auto-upgrade |

## Remaining boundaries

- Fake CLIs cover explicit transitions, not every redraw of every future Claude,
  Codex, OpenCode or Hermes version. Native version changes need new captured
  fixtures. Linux tmux integration tests do not prove macOS terminal behavior.
- A human or external tool writing to the same pane does not participate in bp's
  file locks. Input checks reduce races; they are not a transaction with the TUI.
- Missing receipts and uncertain thread ownership can deliberately leave a
  message waiting or unresolved. Forcing it through would trade a visible wait
  for possible interruption, corruption or duplicate delivery.
- Old local workers keep their running code after the binary is replaced. A new
  native bp session starts the new worker; upgrading the host Blueprint services
  does not update another laptop or restart its agents.
- Same-UID/root processes are not an adversarial security boundary. Peer
  authentication also does not make the contents of a message trustworthy.
