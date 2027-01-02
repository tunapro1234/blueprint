# Changelog

All notable changes to bp are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and bp uses
[semantic versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

Changes on `dev` since the 1.9.34 release.

### Added

- Antigravity (`agy`) feedback survey protection and tmux clipboard passthrough: bp's managed `agy` launch settings layer now defaults `showFeedbackSurvey: false` (preventing the inline CLI experience survey banner from covering the composer and stalling delivery, while preserving explicit user settings in `~/.gemini/antigravity-cli/settings.json`). For already-running or external `agy` sessions where the survey still appears, bp detects it (`AgyFeedbackSurvey`) and automatically skips it with `[0] Skip` both immediately before queue delivery and in the daemon sweep. Managed tmux sessions with `localMouse: true` also enable session-local `allow-passthrough on` (best-effort on tmux 3.3+) so `agy`'s native alt-screen drag-scroll selection copies cleanly via OSC 52 through tmux.
- `defaultHarness` (`agy`, `claude`, `codex`, `opencode`, or `hermes`) in `config.yaml` / `config.json`: sets the default harness used by `bp open <name> <dir>` when no explicit harness flag is given and the agent has no recorded launch yet. Explicit harness flags (`--agy`, `--claude`, `--codex`, `--opencode`, `--hermes`) and an existing agent's recorded launch always take precedence; when unset, existing defaults (`codex`, or `claude` under `codex.disabled`) are unchanged.
- Antigravity (`agy`) conversation portability: `bp hop` (single-agent, `--no-files`, and `--recursive` subtrees), `bp history export`, `bp continue` (with `history: file` or `history: remote`), and `bp archive --stale` now handle Antigravity conversations. Conversations are snapshotted consistently via SQLite `VACUUM INTO` (capturing uncheckpointed WAL data, failing closed if a WAL journal is active without `sqlite3`), alongside `brain/<id>/`, `annotations/<id>.pbtxt`, and a schema-adaptive, injection-safe JSON export of the `conversation_summaries.db` row. `bp hop accept` supports `--account <N|default>` (defaulting to the active `agy` slot), allows non-empty `--dir` targets when a bundle carries no working files (`--no-files`), clears stale `-wal`/`-shm` sidecars on restore, and resumes via `--agy --resume --thread <id>`.
- `bp tokens collect` counts opencode usage as a third source (`src` `opencode`), so a laptop or phone running opencode reports it locally and in `bp tokens --fleet`. bp reads opencode's database directly with `sqlite3 -readonly -json` when `sqlite3` is on `PATH`, else through the opencode CLI (`opencode db --format json`), with a query that returns token counts, model and session ids only; nothing runs unless opencode's data folder exists. It keeps a creation-time watermark per database and counts each completed assistant message once. Reasoning tokens count as output, as for Codex; a subagent session counts as `subagent` usage of the agent whose folder it ran in. No opencode on `PATH` or no database skips the source silently; a failing or slow (over 30 s) command is skipped with a log line and the collect still succeeds.
- `bp account block N|email|alias DURATION [--reason TEXT]` keeps automatic switching away from one account for a while (`30m` to `7d`): auto switching (the dead-login switch included), `bp account switch` with a strategy and the weekly-active keepalive choice pass it over, and the decision reason names the block. It does not move away from an account that is already active, and `bp account switch N` still switches to it by hand. `bp account unblock N` ends it early; `bp account status` lists the blocks, which live in `auto-state.json`.
- A message whose unverified paste is still in the target's composer together with other text (typically a later message pasted onto it) now closes as `not delivered (in composer with other text)`, and its notice says it was never sent and is still in the box. Before, an exact-text check called it "no longer in the composer", which read as possibly delivered. bp presses no key on such a composer, and the torn-paste recovery no longer erases a box that holds the whole message plus other text (the extra is someone else's). `bp qclear` accepts the new status. Records also keep the error of their last unverified paste (`unverifiedCause`) and the bottom screen rows at that moment (`unverifiedScreen`), so a record closed later still says which check failed and what the pane showed.
- `bp account auto pause DURATION [--reason TEXT]` stops usage-based auto switching for a while (`30m`, `2h`, `1h30m`, `2d`; at most `7d`) without editing the config, and `bp account auto resume` ends the pause early. The daemon and `bp account auto` both hold back during the pause (the decision says what they would have done); a dead active login still switches. `bp account status` shows the pause and its end; the daemon logs its start and end once each. The pause lives in `auto-state.json`.
- `bp msg` to a closed agent now ends with `RESULT=queued ROUTE=offline` after the existing `queued for <name> (offline; delivered when it opens)` line, so callers that read the machine-readable result line no longer see no result for a spooled message.
- Claude accounts: the daemon (with `autoSwitch` on) sends one alert per dead login, to the coordinator and through ntfy, naming the slot, the reason, whether bp switched away from it, and the steps to bring it back (`claude /login`, then `bp account add --slot N`). The record survives restarts; accounts already dead when the check first runs are logged once without an alert. Every 5 minutes it also reads the Claude panes on the default login: when two or more show "Login expired · Please run /login" as their newest reply on two sweeps in a row, it checks the active login at once and switches away if it is dead, or alerts once if it still works. `bp account status`, `bp account list` and `bp doctor` (new `claude_account` check) show a dead active account on one line, and `bp account auto --once --dry-run` lists the alerts the daemon would send. No configuration change is needed.
- `delivery.batch` (off by default): when a Claude agent frees up, the plain local messages waiting next in its line go in as one prompt (`[batch <id>: N messages delivered together]`, each message verbatim; at most `batchMaxMessages`/`batchMaxBytes`); each keeps its own record, recovery acts only on the exact combined text and holds the line until every member settles, `delivery.batchTargets` limits it to named agents, the header names members from highlighted senders without reordering them (`; from whatsapp: message 2, 4`; `delivery.batchHighlight`, default the human channels `wa`/`whatsapp`), and combined pastes start only while every bp process on the host understands them (records now carry `fmt`; see docs/configuration.md for the release rule). The daemon also logs slow dispatch passes (over a minute, once per ten minutes).
- `bp qclear [--dry-run] <channel-id>` erases bp's own unsent paste of one message from its target's composer, for a message that should no longer be delivered; before, a leftover from a closed record blocked every later message to that agent until a human cleared it. It applies to a record pending and never to be pasted again, or closed within 24 hours as `unconfirmed`, `not delivered (hanging in composer)` or `not delivered (verification failed)`, and only for the message's verified sender or the identities `--force-busy` accepts. It presses Ctrl-u (never Escape) only when the target is still the session bp pasted into, the transcript does not have the message, no turn is open, the pane is an idle agent pane without a dialog, and the whole composer box holds exactly this message, verbatim or as the one Claude paste chip with its line count; otherwise it names the failed check and presses nothing. It reads the box back and says so if it is not empty, without pressing again. On success `bp qstat` shows `CANCELED (LEFTOVER PASTE CLEARED BY OPERATOR)` (a pending record is closed so it is never delivered later; a closed record is rewritten and its new final state appended to `messages.jsonl`), and the action goes to the audit log. `--dry-run` prints each check and presses nothing.
- `bp announce` spreads its deliveries: warm agents get the announcement one slot apart, 6 per minute by default (`announce.ratePerMinute`; `0` delivers at once, a negative value is a config error), instead of all starting a turn within the same minute. The first slot is now; the command returns after queueing and one delivery pass and prints `queued: N (R/min, last in ~<duration>), deferred: K`, and the daemon delivers the rest at their slots. A second announcement continues after the last slot of one still in progress. A held announcement never delays other traffic (a message for the same agent releases it into ordinary send order), and if the agent's cache went cold or it closed before its slot, the announcement goes to its digest instead of waking it. `bp q` and `bp qstat` show a held announcement and until when; `bp qcancel` works on it unchanged. `bp announce --now` keeps the previous behaviour and output, `--rate N` sets the rate for one announcement (both are flags only before the first message word or a `--`; after it they are text), and `--dry-run` also prints the schedule. Queue records gain two optional fields (`kind`, `notBefore`); records without them behave as before, and an older bp delivers a held record at once.
- Claude accounts: a third account role, `preferred` (`bp account role N preferred`). Auto switching uses a preferred account first whenever it has room, even while the active account still has room and even when another account's window resets sooner, and returns to it as soon as its window resets (after `cooldownMinutes`, as every switch). Several preferred accounts are ordered among themselves by `switchPrefer`. When the active preferred account is used up, auto switching takes the next preferred account with room, else a normal account by `switchPrefer`, else a backup by priority. With `keepAliveScope: weekly-active` the account that gets five-hour pings is the preferred account while one has seven-day room. `bp account list` and its JSON show the role. Setups without a preferred account switch exactly as before; no config change is needed (the role is stored on the account). `claudeAccounts.preferredYieldHours` (0 to 168, default 0 = off) makes preferred accounts yield to a normal account whose seven-day window resets within that many hours and that has room, so an allowance about to reset is spent before the preferred account's: auto switching moves to it from any account, stays on it while it has room, and the weekly-active keepalive account is that account. `bp account status` shows the yield when it is set.
- `bp msg` from a systemd system service signs as the unit (`[service:<unit>]`, source `systemd-unit` in `bp whoami`), read from the process's cgroup. Before, a `bp msg` started directly by systemd (`ExecStart=`, `systemd-run`) had no process tree to guess from and was refused with "sender identity unavailable", while the same command behind a shell script went out as `bash?:script`. The label carries no authority: slash commands, `--force-busy` and hierarchy rights stay refused. Units that host other people's processes (cron, at, ssh, the bp daemon's unit and any unit holding the tmux server) are skipped, so agents' background jobs and cron scripts keep their current labels. A `systemd-run` unit without `--unit` uses its generated name only when there is no script to name. `bp wa send` from a named unit is signed the same way instead of with the script guess.
- `bp msg --from <label>`: outside an agent's terminal the message reads `[declared?:<label>]`, or `[service:<unit>/<label>]` inside a system service. Inside a terminal, a Codex thread or the bp daemon it is ignored with a note on stderr.
- `BP_OWNER=<agent>` scopes `bp msg` for a sender without a verified agent identity (a service, a script, `--from`): only that agent and the agents below it can be reached, federated addresses are refused, and an agent not in the agentbook is refused. It changes neither the label nor any authority; agents' own terminals ignore it. `bp whoami` reports an active scope.
- `bp update --clis`: Claude Code now asks before `/exit` when the session has background work (shells, scheduled tasks). bp answers that prompt with "Stay" and reports the agent as `deferred (background work is running (...); chose Stay, nothing was stopped)`; it never confirms "Exit and stop tasks". Before, the update reported an unverified submission and left the agent in the prompt, unable to take a message. A later run also repairs panes an earlier update left behind: an open exit prompt is answered with "Stay", and bp's own unsent `/exit` is removed from the composer.
- Bar: the model segment of a Claude agent now follows the session as it changes. A `/model` or `/effort` shows on the next refresh, and a request shows its model when it leaves; before, the label changed only with the first reply after the switch. A restarted agent shows what its new process was started with (launch flags, then the folder pin, then the user default) instead of the model of the previous process, and an agent that has not sent a request yet shows that same starting model instead of nothing.
- `bp close`: an agent registered in more than one agentbook, open in one and closed in a stale copy, now closes normally. Before, the command stopped with "multiple registrations with different statuses".
- `bp update --clis`: a pane that returns to its shell after `/exit` now counts as an exited CLI and the agent is reopened in place. Before, only a dead pane counted, so an agent launched through a shell was left at the prompt and reported as a failed restart. The wait for the exit is 20 seconds instead of 10.
- Delivery: a fresh Claude pane whose session has no transcript file yet (nothing typed, no /rename) is now deliverable when its composer is empty. Before, bp reported the runtime as unknown because the file was missing, and the first message, which is what creates the file, never went out.
- Claude accounts: the daemon now copies the active account's login into its slot whenever Claude Code has refreshed it. Refresh tokens rotate, so a slot copy written only at switch time went stale; replacing the live login (a `/login` for another account) then lost the only valid token and the slot died with invalid_grant.
- `claudeAccounts.weeklyThreshold` (default unset = `threshold`, unchanged):
  the seven-day window's own auto-switch threshold, so the weekly allowance
  can be used up to e.g. 95% while the five-hour window still switches at
  `threshold`. Per-account `limits` cap both windows. Auto switching,
  backup ordering, the weekly-active keepalive target and `bp account
  keepalive` measure each window against its own limit; decision reasons
  name the deciding window when the limits differ. `bp account auto
  --weekly-threshold P` overrides it for one run, and `bp account status`
  shows both thresholds when they differ.
- `claudeAccounts.switchPrefer: "soonest-weekly-reset"`: auto switching uses
  the account whose seven-day window resets soonest, steps off it while its
  five-hour window is used up and returns once that window resets.
- `claudeAccounts.keepAliveScope: "weekly-active"` (default `"all"`,
  unchanged): five-hour keepalive pings go only to the weekly-active
  account, the one `soonest-weekly-reset` drains (chosen on its seven-day
  window alone, normal accounts before backups), as soon as each five-hour
  window runs out, so its windows run back to back. The other accounts get
  no five-hour pings, and their usage is fetched only while their seven-day
  window is unknown. `bp account keepalive` marks the target
  `[weekly-active]` and gives each other account the reason it is left
  alone.
- `claudeAccounts.keepAliveWeekly` (default `false`, needs `keepAlive`):
  every account whose seven-day window is not running gets one keepalive
  ping to start it, in either scope, so weekly windows run back to back. A
  ping is confirmed by a seven-day window ending about a week later; until
  then the account is held (10 minutes). A ping that was answered but
  started no seven-day window is retried after 1h, 2h, 4h, 8h, 16h, then
  every 24h (state `weeklyFailures` / `weeklyHoldUntil`), which holds weekly
  pings only, never the weekly-active account's five-hour ping; a ping that
  could not be sent keeps the 2 to 30 minute retry. Unknown seven-day usage
  is fetched first and never pinged on. `bp account keepalive` shows why each due
  account is due (`five-hour window not running` / `weekly window not
  running`) and the seven-day reset.
- `bp account keepalive`: `--scope all|weekly-active` and `--weekly` /
  `--no-weekly` override the settings for one run, and the new `--dry-run`
  plans a `--once` pass without fetching usage or pinging.
- `bp status` lists messages that have waited more than three days for a
  closed ephemeral agent (`stale -> closed agent: <id> ... (bp qstat <id>;
  bp qcancel <id>)`). They block the agent's automatic archive; nothing expires
  them, the operator decides.
- An agent can hop itself: `bp hop <self> --to <peer>` run inside its own turn
  now detaches, waits for the turn to end, then moves the agent (log in
  `state/hop/self-<agent>.log`; a failure comes back to the agent as a message).
- `bp account add --login EMAIL [--alias A] [--slot N]` signs a new Claude
  account in through Claude Code's browser login in a throwaway config home
  and stores it in a slot, without touching the live login or the active
  account.
- Backup Claude accounts: `bp account role N normal|backup` and
  `bp account priority N P` (lower first); `bp account list` and the
  keepalive plan show the role. Auto switching ignores backups while the
  active normal account has room. `claudeAccounts.backup.switchOrder`
  picks when a backup is used: `after-normals` (default; only when every
  normal account is used up) or `interleave` (A1 B1 A2 B2 ...). On a
  backup, auto switching returns to a normal account once a used-up one
  has reset. `backup.stagger: interleave` (default) alternates normal and
  backup keepalive windows; `backup.keepAliveBackups: false` leaves backups
  out of keepalive.
- `bp remote --off [--wait <duration>] [<agent>...]` turns Remote Control off
  in Claude sessions (every live one when no name is given). It opens the
  /remote-control menu, selects "Disconnect this session" and confirms the
  "Remote Control disconnected." line. A session that was not connected is
  connected by the command itself, so bp sends it a second time and
  disconnects it again. A working agent or a composer holding text is never
  touched: it is retried every 20 seconds until `--wait` (default 10m) runs
  out and is then reported as still busy.
- Config `remoteControlOnOpen` (default `false`).
- `bp config check` and `bp p2p status` warn on stderr when the running P2P
  node loaded an older `p2p` section than the config on disk, for example
  before a changed `peers.<name>.expose` list takes effect. The node reads its
  config only when it starts; `bp p2p serve` now records a SHA-256 fingerprint
  of that section (no config text) with its pid in
  `state/p2p/running-config.json`. A node that is not answering on its control
  socket, or one started by an older bp, is never reported. Exit status and
  message handling are unchanged.

### Changed

- Daemon watchdogs: pane-sanity and blocked-queue now send each sweep's due
  findings to the coordinator as one message (`pane-sanity: N findings in this
  sweep`, then one finding per line in session order; at most 40 lines and
  16 KiB, then `... and K more, see the daemon log`). A single finding is sent
  exactly as before. The daemon log still gets one line per finding, and each
  finding keeps its own cooldown. Before, a sweep with many findings queued one
  message per finding.
- `bp open`, resume and daemon relaunches no longer connect Claude sessions to
  Remote Control. A resumed session that reconnects on its own (its banner
  reads `· /rc`) is disconnected. Set `remoteControlOnOpen: true` for the old
  behaviour (/remote-control and /rename at startup). `bp doctor` reports a
  dropped Remote Control only when that setting is on or the agent is named.
- The Claude account auto switch polls the active account every minute while
  its burn rate would carry it past its limit before the next regular poll.

### Fixed
- Antigravity (`agy`) composer detection now tolerates `agy 1.6`'s unfocused active-items tray (running subagents `● Agent(...)`, background tasks `● [HH:MM:SS] ... running`, swarms `● Swarm(...)`, with or without its extra `───` separator border between the composer and footer). Before, an active subagent or background task caused `agyComposerBox` to fail, dropping the agent to `unknown; Antigravity composer unavailable` (`?` in `bp bar`) and blocking delivery; focused trays and modal dialogs remain rejected fail-closed.
- Antigravity (`agy`) context token reporting in `bp bar` and `bp status` no longer inflates `ctx_tokens` (~2x–2.6x) when `agy`'s `used_percentage` is calculated against an auto-compaction ceiling (`AGY_CLI_AUTO_COMPACT_OVERRIDE` or server-default ceiling) while `context_window_size` stays at raw capacity (1M). `bp _observe` now reads exact `context_window.current_usage` (`input_tokens + cache_read_input_tokens + cache_creation_input_tokens`, matching Claude Code), falling back to the conversation's own `transcript.jsonl` latest `PLANNER_RESPONSE` (stopping at `CHECKPOINT`) and finally `used_percentage` scaled by `AGY_CLI_AUTO_COMPACT_OVERRIDE` when set.
- Antigravity (`agy`) empty-composer detection no longer misclassifies agy's muted-gray (`\x1b[90m`) or plain cycle-mode placeholders (`Plan mode: ... (shift+tab to cycle)`, `Accept-edits mode: ...`, `Auto mode: ...`, `Press shift+tab to cycle modes ...`) as `"composer contains foreign text"`, while keeping scroll indicators (`↑ N more lines`), paste chips, and real drafts protected. Also handles `bp agy · idle` status-line lag when agy's footer already shows `-- INSERT -- esc to cancel` (treating it as busy for new sends while still letting post-submit verification see the cleared composer), rejects Vim `-- VISUAL --` / `-- V-LINE --` / `-- REPLACE --` footers, and reports `UnverifiedClientActive` honestly when attached keyboard activity interrupts pre-Enter verification.
- Daemon `keepalive` now revives the root coordinator through the same managed `_open-session` launcher, native account environment (`agy`/`codex` slots), and local tmux bar setup as `bp open`, instead of launching a bare CLI inside the shell. Before, a reboot or crash revived an `agy` (or non-legacy Claude/Codex/OpenCode) root session without `--settings` (`bp _observe`), `bp _local-worker`, `localRuntime` or `BP_HOME`/bar options, leaving `bp bar` at `? | ctx —`, `bp doctor` at `runtime unknown` and `bp msg` delivery blocked.
- Antigravity (`agy`) delivery now matches Claude Code's composer verification, recovery and transcript-witness reliability instead of leaving pastes hanging unsubmitted in the editor:
  - recognises agy 1.6 single-line char-count paste chips (`[Pasted text #N K chars]`) alongside multi-line chips (`+K lines`), scrolled composer viewports (`> ↑ N more lines`, preventing false `NOT DELIVERED (TORN PASTE)` verdicts on intact scrolled pastes), lossy emoji/variation-selector renders (such as `✍️` and `‼️`), tab/NBSP expansion, and minimal `-- INSERT --` footers without a model suffix;
  - waits for partial/staged pastes to settle, repairs a provably torn paste once with `C-u` before pressing Enter, retries Enter on an unchanged idle composer (with `BSpace` recovery for paste-folded trailing blank lines) and watches up to the full settle window for late redraws;
  - wires agy's per-conversation `transcript_full.jsonl` / `transcript.jsonl` (`USER_INPUT` / `USER_EXPLICIT`) into `DeliveryWitness` and `TranscriptExists`, unblocks verified hanging-paste submit (`SubmitStuck` / `SubmitStuckChip`), torn-paste clear (`ClearDelivered`), and `bp qclear` for agy panes (including 2x `C-u` per logical line on multi-line agy editors) while keeping pre-existing user drafts protected.
- The daemon's merged-delivery watchdog no longer reports bp's own combined paste (`[batch …: N messages delivered together]`, one `[message i of N, batch …]` separator and one sender envelope per member) as `two [sender] envelopes in one record`. A member holding two envelopes, a message glued after the batch, or a broken batch structure still alarm. The watchdog now also reads through Claude Code's `<pasted_content id=…>` tags around a pasted prompt, which hid a torn envelope on the record's first line.
- Claude Code 2.1.334 draws a choice screen at start-up (`Autocompact now defaults to 400k tokens`, with Apply / Keep options) where the composer would be. bp did not know it: messages waited as `runtime unknown: no Claude transcript yet`. bp now recognises Claude choice screens (a `❯` option list under a rule, ending in `Enter to confirm · Esc to …`) as a block only a human may answer. It presses no key on them. `bp status` and the queue say `Claude is showing a choice screen; bp does not answer it — answer it in the pane (<title>)`, and `bp open` warns and does not send its startup commands or onboarding prompt into the screen.
- `bp update --models` no longer reports `failed (verification mismatch)` for a Claude agent it has just restarted onto the new model. The restarted session has not replied on the new model yet, so its session record still names the old one. Verification and planning now take the model and effort from the running process's launch line unless the record is newer than the process, so a second run no longer restarts an agent that is already on the new model.
- A Claude agent closed mid-turn and reopened with `--resume` no longer reads as working until the 15-minute turn ceiling runs out. A turn whose last transcript record is older than the running Claude process cannot be running in it, so bp now treats it as stale at once and the screen decides; a busy screen still counts as working.
- Delivery to a Claude agent in a short window (a phone-sized client, about 13 rows): once the composer holds two rows Claude Code stops drawing its status line, and bp no longer took that box for an empty composer. Before, bp pasted a message, pressed no Enter, and pasted the next messages onto it, so they sat unsent in one box. On an even shorter window (about 10 rows) the box loses its bottom border and cannot be read at all; bp now waits (`composer is cut off by a short pane and cannot be read; make the window taller`) instead of pasting onto it. An unverified delivery where bp pressed no Enter now says so instead of `submission from composer was unverified`.
- Delivery into a short Claude pane on Claude Code 2.1.33x: when a pasted message is taller than the composer view, Claude now marks the border with `↑ N more` and drops the `❯` from the first visible row. bp could not read that box, took a `❯` line from the transcript for the composer, reported its own paste as `composer contains other text: paste never entered`, queued the message and left it in the box, where every later pass refused the pane as `composer contains foreign text`. The marked box is now read as a clipped view: our tail delivers with one Enter, and a partial view that is not our tail is never taken as proof that the paste did not enter (nor as damage to clear).
- Claude accounts: the live login is now the single source of truth for the active account. While the live login's account identity cannot be read, bp refreshes no stored login (usage polls and keepalive wait a pass) and a switch matches the live login to its slot by refresh token instead of only keeping a displaced copy; the copy-back replaces a stored copy that expires later under another refresh token, with a warning. The daemon now logs every token refresh bp makes with its caller, every copy-back that brings in another refresh token, and every change in attribution, so a dead login can be traced to what spent its token.
- `bp wa read <chat JID>` printed `(no records)`: it matched only chat and sender names. It now also takes the chat's JID, which stays the same when a group is renamed or two chats share a name.
- Delivery: a Claude agent whose last request was refused with "Login expired · Please run /login" is no longer treated as idle. Claude Code 2.1.332 shows that error in the conversation rather than in the status footer bp read, so queued messages were pasted into the dead session, recorded as delivered and answered only by the same error. They now wait with the reason `target login expired; waiting for re-login` until the transcript shows a real answer, the pane's Claude credentials file is written after the failure (a `/login` or an account switch), or one hour passes; `--force-busy` still goes through. A plain working reason now says since when the turn runs (`runtime working (turn in progress since 10:34)`), so `bp q` tells a long turn from a stuck one.
- Claude accounts: auto switching no longer stays on an active account whose login is dead. Before, a live login that Claude Code had cleared (refresh token rejected) was skipped silently: its usage was never fetched again, the stale usage kept the decision at "nothing to do", nothing was logged, and every agent on the default login answered "Login expired" until someone switched by hand. Now a cleared or missing live login, a slot already recorded dead, or two consecutive HTTP 401 answers to the active token (while the usage endpoint answers other accounts) switch at once to the best usable account, ignoring the threshold and the cooldown; network errors, timeouts, 429 and 5xx never do. Without a usable account the daemon logs it every 10 minutes and retries on every pass.
- Claude accounts: a switch away from a cleared live login no longer copies the empty login over the account's stored one (which turned the account's refresh error into `no_refresh_token`); stored credentials with a refresh token are never replaced by credentials without one. bp also never refreshes a stored copy that holds the live login's refresh token. `bp account status` shows a cleared live login as `login cleared (no refresh token)` instead of `missing`.
- Delivery: when the composer was still empty right after the paste, bp gave up at once without pressing Enter, and a paste that a loaded or long-idle agent drew a moment later then hung unsubmitted. bp now waits for an empty composer the way it waits for a paste still arriving (up to about 1.6 seconds, no key pressed) and submits once the text or its chip shows; a paste visible at once is not slowed down. A paste that never shows is still reported as unverified, now with its own cause (`the paste never became visible in the composer — Enter WAS NOT PRESSED ...`) instead of "submission from composer was unverified", and its queue record in `bp qstat` says Enter was not pressed; if the text or chip appears later, the hanging-paste recovery finishes it after the screen-settle grace.
- Delivery: bp now finishes its own unsubmitted paste when Claude shows it as a paste chip (`[Pasted text #N +K lines]`). Before, recovery only recognised the text shown verbatim, so the record closed as unconfirmed and the chip stayed in the composer, blocking later messages to that agent as foreign text. The chip must be all the composer holds, its line count must be the message's (no count for a single-line paste), and the session must be the one bp pasted into, on an idle pane. bp presses Enter once and the transcript decides; a chip still there after a second Enter closes the message as hanging. Claude only.
- Delivery: when bp pressed Enter on its own hanging paste and the screen had not caught up yet, the same pass read the lagging frames as "still hanging", closed the message as `not delivered (hanging in composer)` and told the sender it failed, although the Enter had submitted it. bp now waits for the transcript witness after such an Enter (one more screen-settle period); a second Enter the screen does not confirm still ends as hanging.
- Delivery: a multi-line message whose short first line scrolled out of a short
  pane's Claude composer is now delivered. Claude shows only the last rows of a
  tall composer, and when the hidden part was a first line shorter than half a
  row, bp judged its own intact paste mangled, cleared it, pasted it once more,
  cleared it again and never delivered it ("paste entered the composer
  incorrectly"). A view that hides whole lines is now accepted when the
  visible rows are exactly the rest of the message; a paste that lost part of
  a line is still refused.
- WhatsApp bridge: the daemon never runs a second bridge. Before every start
  and restart it looks for another live process of its user whose argv is
  exactly `node <bridge.js>`, such as a bridge left running by a daemon that was
  SIGKILLed or crashed (the unit uses `KillMode=process`). Each one is logged by
  pid and stopped with SIGTERM, then SIGKILL after 10 seconds, before the new
  bridge starts. If one cannot be removed, the bridge is not started: the
  `wa-bridge` job is marked failed with the reason, the coordinator is alarmed
  once, and the check repeats every 5 seconds. Before, a restarted daemon
  started a second bridge beside the orphan: two connections on one WhatsApp
  session.
- Bar: the daemon now renders the bar of every attached session whose agent is
  registered, whatever its recorded status. Before, it pushed `@bp-bar` and
  `@bp-name` only for agents recorded `open`, so an agent recorded `closed`
  while its session was still alive (`closed  !TMUX OPEN` in `bp status`) fell
  back to the `#(bp bar ...)` and `#(bp name ...)` jobs, which tmux reruns on
  nearly every status redraw: about 35 process starts per minute for each such
  attached session. The bar shows the same text as before; only the daemon
  computes it now. An attached session that is no longer registered (or is
  archived) and still carries `@bp-bar` or `@bp-name` from an earlier render
  has them unset, so its status line uses the command fallback instead of
  frozen text. Detached sessions are not touched; the leftovers are found in
  the daemon's existing session listing, at no extra tmux request per session.
- `bp status` no longer closes agents whose tmux sessions are alive. Run
  from an environment without `TMUX` or a UTF-8 locale (`env -i`, cron, a bare
  service), tmux 3.4 replaced every tab in `list-panes` output with `_`; bp
  parsed that as zero sessions and wrote `closed` over every open agent (103
  records on 2026-11-19). bp now passes `-u` to tmux when the caller's locale
  would not select UTF-8, and a listing row it cannot parse fails the command
  instead of being skipped. `bp status` closes vanished agents only when the
  tmux server it reached lists at least one open agent's session; when no
  server answers, or the server lists none of them, it changes nothing and
  says `agentbook not reconciled: ...` on stderr. Closing every agent at once
  (a reboot, a crashed tmux server) is left to the daemon, which runs in the
  environment agents are opened in. When no server answers at its socket,
  the daemon closes the open agents only if no tmux server process of its
  user is running (a reboot, a crashed or exited server); this now includes
  tmux 3.4's `error connecting to <socket> (No such file or directory)`, the
  shape after a reboot clears `/tmp`, which used to fail the pass. If a
  `tmux: server` process is alive, the socket file was removed under it (a
  `/tmp` cleaner, a manual cleanup) and every session still runs: the daemon
  closes and archives nothing and logs one `agentbook-reconcile: held` line
  until the socket answers again (SIGUSR1 to the server recreates it).
- Delivery: a message ending in an `@` token (`... @pr`) no longer opens Claude
  Code's mention picker. Claude Code 2.1.330 suggests files and other Claude
  sessions on the machine for such a token, and bp's Enter accepted the first
  suggestion instead of sending: the composer was left holding
  `... @probot-egitim`, unsent. The queue now stores and pastes such a message
  with one trailing space, which keeps the picker closed; records queued before
  this change are pasted the same way. The transcript witness and the composer
  checks ignore the space, so old and new records still match their own pastes.
- Delivery: a copy whose trailing `@` token was completed by the picker is now
  recognised as the message's own undelivered paste. It is cleared with C-u and
  sent again in the safe form, never submitted (Enter would send a mention the
  sender did not write). Before, the composer clear refused it as "text appended
  to our message" without pressing a key, so the copy stayed for good.
- Queue order: a message whose text already reached the pane (pasted but not
  verified, or cleared and waiting to be resent) now stays ahead of forced
  messages that arrive later, so its recovery and settlement run first. Before,
  a later `--force-busy` message became the head, was refused because the
  composer held the earlier copy, and held the line: one target had over a
  hundred records stuck behind it. A forced message may still go ahead while
  the earlier message only waits for the transcript witness or for a working
  pane, with nothing of it in the composer; ordinary messages keep their order.
- `scripts/bp-attach` (the shared core of `rush`/`lush`) wrote the session bar
  as plain `#(bp name ...)` and `#(bp bar ...)` jobs, which tmux 3.4 reruns on
  every status redraw: each attached session launched two bp processes about
  every 1.5 seconds even though the daemon already pushes the rendered text
  into `@bp-name` and `@bp-bar`. It now writes the same conditional form as
  bp's own local bar (`#{?@bp-name,#{@bp-name},#(...)}`), so the job runs only
  where no daemon renders the bar, and upgrades a session that still carries
  the old form for the same agent. When HOME, PATH, BP_HOME or the bp path
  contains `,`, `}` or `#`, which tmux would misparse inside the conditional,
  the plain job form is kept. Values are now shell-quoted, and an unset HOME
  no longer aborts the script.
- `bp msg` run without HOME (systemd units) resolved the Claude transcript
  directory as the relative `.claude/projects` and stopped with "runtime
  unknown: Claude transcript directory unavailable"; the daemon delivered the
  message a few seconds later. Every per-user path bp derives from the home
  directory (`~/.claude`, `~/.codex`, `~/.blueprint`, `~/.config/bp`, token
  roots, account paths) now falls back to the user database entry of the
  current uid when HOME is unset or empty, and is never relative.
  `CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `BP_HOME` and configured paths still take
  precedence. Such a `bp msg` now delivers in-process. A process with no home
  at all leaves the message queued and says the daemon will deliver it.

- A Claude Code permission prompt ("Do you want to proceed? 1. Yes ... 3. No",
  shown for some Bash commands even in bypass-permissions mode) is no longer
  reported as "composer contains foreign text": the queue reason now says
  "permission prompt is waiting" with the prompt heading and the command's
  first line, and the pane counts as a dialog nobody may type into.
- An open Remote Control menu (Disconnect / Show QR / Continue) is reported as
  "Remote Control menu is open" instead of "composer contains foreign text".
- When the foreign text in a composer is only one to three characters, the
  queue reason names it ("only \"n\" — likely a stray keypress") so the
  operator knows how little there is to clear. bp still never erases it.
- A Claude agent no longer reads as "working" when the last prompt in its
  transcript was never sent: after a resume Claude Code can write a
  `<task-notification>` prompt on its own and wait at an empty composer. A
  prompt with no API request after it counts as a turn starting for two
  minutes, then as idle (only for transcripts that record API requests).
- A message pasted into a Claude pane is submitted again when Claude shows
  "paste again to expand" under the composer instead of its usual status row.
  bp did not recognise that footer, could not read the composer, and left the
  message unsubmitted without pressing Enter.

- `bp hop` reports a refusal (for example a peer without `allowHop`) at once.
  It used to hang until the timeout when the bundle was larger than the
  stream window, because the sender read the answer only after writing the
  whole body.

## [1.9.34] - 2026-10-15

### Fixed

- `bp hop` no longer refuses a working directory that contains a file whose
  name merely includes `..` as a substring (for example the `do..ts.txt`
  fixture shipped inside some npm packages). The bundle path check rejected any
  path containing `..` anywhere; it now rejects only a real `..` path
  component, so genuine traversal is still refused while ordinary filenames
  pack and extract unchanged. This affected both the single-agent and
  recursive bundle paths and could block hopping a whole `node_modules` tree.

## [1.9.33] - 2026-10-15

### Added

- `bp hop <agent> --to <peer>` moves an agent to another machine over P2P: its
  conversation transcript and, by default, its working-directory files travel in
  a single gzip-tar bundle streamed over the existing authenticated libp2p
  connection. The default is a move — the bundle is delivered for the peer
  owner's review, then the source agent is stopped and archived with its files
  kept (never deleted). Flags cover the other cases: `--copy` leaves the source
  running, `--no-files` carries only the conversation, `--delete-source` removes
  the source files (explicit opt-in), `--raw` includes `.git/` and gitignored
  files, and `--dry-run` shows the bundle without sending it. Moving an agent in
  the middle of a turn is refused. The transfer is a new ingress: a peer may
  hop an agent onto a machine only when that machine opts it in with `allowHop`
  on the peer (off by default; connectivity and exposure never grant it), each
  bundle is capped (`hopMaxBytes`, default 2 GiB), and an incoming bundle is
  quarantined with a pending record — nothing is materialized or launched until
  the owner reviews it with `bp hop list` and runs `bp hop accept <id>`
  (`bp hop reject <id>` discards it). Accept re-validates every bundle entry
  (fail-closed extraction, path-traversal and symlink guards, size cap), places
  the files and transcript, and resumes the agent. See [p2p.md](docs/p2p.md).

- `bp hop <root> --to <peer> --recursive` moves a whole hierarchy — an agent and
  every descendant under it — as one bundle that preserves the parent/child
  structure, so an entire fleet migrates to another machine in a single
  transfer. One recursive bundle carries at most a thousand agents
  (`MaxHopAgents`), a bound checked on both ends. On accept, every agent's files
  and transcript are rebuilt and the agents are registered in the agentbook as
  closed, revivable entries — **nothing is launched**, so accepting a migrated
  fleet never starts dozens of sessions at once; revive one later with
  `bp open <name> <dir> --resume`. `bp hop accept <id> --parent <name>` attaches
  the subtree's root under a local agent, and `--resume` opts into launching the
  whole subtree parent-first right after accept. A single-agent hop still
  auto-resumes on accept as before.

- `bp tokens --fleet` aggregates token usage across the machines connected over
  P2P, so a subscription spread over several machines can be priced from one
  place. It fans out to each connected, opted-in peer over a new read-only
  `/bp/tokens/1.0.0` protocol, merges each machine's per-(agent, model) totals
  locally, and prices them at Claude API-equivalent rates (the same per-model
  table the monitor uses, with Anthropic's cache multipliers). A non-Claude
  model contributes its token counts but no dollar figure. `--per-seat-usd N`
  (optionally with `--seats M`) adds a subscription-seat basis: the combined
  API-equivalent spend as a percentage of the seat cost. The report is
  machine-labelled and lists an unreachable or un-opted-in peer with its error
  rather than dropping it silently. A peer answers only when granted
  `allowTokens` in its entry under `p2p.peers` — off by default, since the
  answer reveals local agent names and activity volume; connectivity and the
  expose list never grant it. The response carries token counts only: no prompt
  text, no transcripts, no machine metadata.
- The token counter now includes subagent and workflow transcripts. Usage from
  `<session>/subagents/*.jsonl` and `<session>/subagents/workflows/wf_*/agent-*.jsonl`
  was never read, so a busy day's subagent work — often larger than the main
  agents' own — went uncounted. Each record is attributed to the main agent that
  owns the session and tagged with a `kind` (`subagent` or `workflow`, with the
  workflow id), so `bp tokens` shows a main agent's own usage and the work it
  farmed out to subagents separately. Records are deduped by request id (then
  message id), so a subagent turn that also appears in the main transcript as a
  sidechain is counted once. `bp tokens backfill` runs the one-time full scan of
  the previously-unseen transcripts and refuses to run during the 20:00–22:59
  Europe/Istanbul heat window unless given `--force`. The scan counts only
  transcripts within the 14-day raw-retention window, so a day whose raw tier
  has already aged out is never recomputed from subagent-only records and its
  retained daily and hourly totals stay intact.

## [1.9.32] - 2026-10-11

### Changed

- Automatic account switching with `claudeAccounts.switchPrefer: "soonest-reset"`
  (the default) now keeps the active account on whichever usable account resets
  soonest, switching proactively as the order changes rather than only when the
  active account hits its threshold. Usage lands on the five-hour window that is
  about to refresh, and the active account rotates roughly every (5h / number of
  accounts). A short reset-time hysteresis and the existing cooldown keep two
  near-simultaneous resets from flapping. `switchPrefer: "room"` is unchanged.

### Fixed

- A Claude agent whose turn was left structurally open — its close never
  recorded because the session was interrupted, Remote Control dropped, or the
  signed-in account changed mid-turn — no longer has its message queue blocked
  indefinitely. Once the open turn is older than the 15-minute ceiling the live
  pane decides: if it shows no spinner, no dialog and no half-typed draft, the
  agent is idle and deliverable. This matches what the `TurnOpen` gate already
  concluded for the same case; a turn genuinely in progress still shows a
  spinner and is never treated as idle.

## [1.9.31] - 2026-10-10

### Changed

- Installing bp no longer changes how your tools behave. The installer puts
  the binary in `~/.local/bin`, writes bp's own config under `~/.blueprint`
  and a short skill note for Claude Code and Codex, and stops there: no tmux
  install, no shell rc or tmux edits, no onboarding. Ask for more with
  `--enable <modules>` or `--onboard` (`BP_ENABLE`, `BP_ONBOARD=yes`).
- Every feature that changes your environment is now an opt-in module:
  shell wrappers (`sessions`), the tmux status bar (`bar`), Claude account
  switching (`accounts`), the WhatsApp bridge (`wa`), the dashboard (`ui`) and
  server jobs (`monitor`). `bp setup` no longer edits anything outside bp's
  home unless a module is on.
- Upgrading keeps an existing install's behavior: the modules it already used
  are detected and recorded on first run.
- Guided onboarding enables no module by itself; the coordinator explains the
  modules and enables only the ones you choose.
- Message states are the same everywhere: accepted, unverified, delivered or
  failed, over the API, MCP and P2P. A canceled message is failed with a
  `canceled` reason.
- Automatic account switching (`accounts` module) prefers the account whose
  five-hour window resets soonest; `claudeAccounts.switchPrefer: room` keeps
  the previous most-room order.
- bp is built with Go 1.27.2, and its dependencies are updated (go-libp2p
  0.50.0 and others). Release binaries now require macOS 13 or later; Linux
  support is unchanged.

### Added

- `bp modules`, `bp enable <module>` and `bp disable <module>`, with
  `--dry-run`, conflict checks and a journal of every change, so disabling
  undoes exactly what enabling did.
- `bp uninstall [--dry-run] [--purge [--yes]]` removes what bp and its
  installer added and keeps your data unless you ask.
- A local HTTP API (`bp serve --api`): REST under `/v1`, A2A v1.0 and v0.3
  endpoints with agent cards, and MCP over streamable HTTP. Loopback only,
  with a bearer token on TCP or the caller's uid on the unix socket.
- An MCP server on stdio (`bp mcp`) and ready client snippets for Claude Code,
  Codex, Gemini CLI, Antigravity, Grok CLI, OpenCode, Cursor and Hermes
  (`bp api config <client>`).
- Inbox agents, for scripts and tools without a bp terminal: register over the
  HTTP API (`POST /v1/agents`) and read messages with `GET /v1/inbox`.
- Rooms, where every post reaches each member's queue, and a shared versioned
  board, over the API, MCP and the new `bp room` and `bp board` commands.
- Hook delivery for Claude Code: sessions bp starts receive queued messages
  through their own `UserPromptSubmit`, `Stop` and `SessionStart` hooks at
  turn boundaries, and get their bp identity restated after compaction.
- A remote MCP gateway for Claude.ai and ChatGPT connectors, off by default:
  OAuth 2.1 with owner pairing codes, static tokens for header-capable
  clients, per-client expose lists, rate limits and outbound redaction.
- An audit log of API, P2P, module and uninstall decisions
  (`<state>/audit.jsonl`, read with `bp audit`) and a log of final message
  states (`<msgq>/messages.jsonl`, backfilled with `bp messages reindex`).
- P2P protections: per-peer rate limits, a loop cap per agent pair
  (`bp p2p pauses`, `bp p2p resume`), and lookups that answer only for
  agents exposed to the asking peer.
- The `guard-hooks` module: a `PreToolUse` tripwire for Claude agents that
  alerts when an agent that recently received outside text touches secrets or
  canary files (`bp guard hook claude`, `bp audit --kind guard.reach`).
- The `compaction-hooks` module (off by default, needs `sessions`): OpenCode
  and Hermes agents keep their bp identity and queued messages after a context
  compaction, as Claude Code sessions already do. Hermes's in-place
  compression is not covered yet.
- A short note installed as a skill for Claude Code and Codex, so agents learn
  that bp exists and how to use it; installs with `sessions` keep the longer
  operational skill.
- A per-harness capability matrix, `docs/harnesses.json`.
- The `monitor` module's sanity checks alarm the coordinator when an idle
  agent's queue has waited behind text in its prompt for 20 minutes.
- A command reference (`docs/usage.md`), a contributor guide and issue
  templates.

### Fixed

- The `monitor` module no longer raises a false "cannot find its session file"
  alarm for a live Claude agent whose large transcript is momentarily
  unreadable (compaction, a concurrent write, fd pressure under load). The
  session-file check is debounced across two consecutive hourly sweeps, so a
  genuine misconfiguration still alarms one beat later while a transient read
  blip is ignored.
- `bp disable` and `bp uninstall` remove only lines and files bp added, never a
  matching line of yours, and edits to your files no longer race with your own
  writes or change their owner.
- bp builds on macOS again: the API's unix-socket check reads the caller's uid
  with `LOCAL_PEERCRED` on macOS (it used Linux-only calls), and on any other
  platform the API socket refuses to start rather than serve unverified
  callers.
- `bp wa read` shows a renamed group's older messages, and `bp wa chats` lists
  each chat once.
- The account keepalive plan no longer flips between two near-equal schedules,
  and old ping failures are no longer shown as current.
- `bp msg` reaches inbox agents (agents connected through bp's MCP tools or
  the HTTP API). It used to hold their messages in the offline spool, where
  they never arrived. The receipt now says the message is accepted into the
  inbox (`RESULT=queued ... ROUTE=inbox`), `bp qstat` shows when the agent
  has read it, and `bp status` lists inbox agents with their unread counts.

### Security

- Text that crosses a trust boundary (P2P peers, the legacy HTTP federation,
  remote gateway clients) reaches an agent inside a frame that names its source
  and marks it as untrusted data, not instructions from the owner. Owner
  notices about such messages no longer quote their text.
- The local API refuses non-loopback peers and requests carrying proxy
  headers, and checks `Host` and `Origin` against DNS rebinding and cross-site
  requests.
- Guard alerts follow outside text across bp processes: the P2P service, the
  API and the tool-call tripwire read the message log, so an agent that
  received outside text in one process and later relays it, or touches
  secrets, raises an alert even when that happens in another process.
- The installer's record command accepts only the changes the installer makes,
  and `bp uninstall --purge` refuses a directory without bp's marker file.
- Moving from Go 1.25.7, which no longer gets security fixes, to Go 1.27.2
  takes govulncheck from 34 reachable vulnerabilities (measured with Go 1.25.7)
  to none. CI now runs govulncheck and cross-compiles bp for macOS on pushes
  to `dev` and on pull requests.

## Earlier releases

Releases up to 1.9.30 predate this file. Every signed release has a manifest
with its version, source revision and artifact hashes at
`https://bp.tunapro.xyz/releases/v<version>/manifest.json`; the same manifests
are kept in [`site/releases/`](site/releases/) in this repository, from 1.6.0
on. Git tags and GitHub Releases exist for v1.6.0 through v1.8.7, and the
commit history (`git log`) has the details of every change.

[Unreleased]: https://github.com/tunapro1234/blueprint/compare/7c404da...dev
[1.9.31]: https://github.com/tunapro1234/blueprint/compare/7c404da...dev
