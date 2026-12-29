# bp configuration

The laptop setup creates a documented `~/.blueprint/config.yaml` file. If
`BP_HOME` is set, the file is stored in that directory. Existing files are left
untouched; running setup again preserves settings, the agentbook, and
conversation records. The file mode is `0600`.

```sh
bp config path
bp config check
```

The first command prints the path of the active file; the second reports whether
it is valid. Neither command prints token or password values. Defaults are used
when no file exists; `bp setup` creates the example file.

## Basic example

```yaml
# Relative paths are resolved from the configuration file's directory.
agentbooks: [agentbook.json]
msgqRoot: msgq
stateDir: state
localObservation: true
bar:
  context: used
  widgets: [ctx, temp, queue, model, quota]
waBridge: false
```

The list controls the order in the bottom bar. `ctx` is the context amount;
`temp` is the cache estimate or the age of the latest measurement; `queue` is
the number of waiting messages; `model` is the model/effort; and `quota` is the
quota used. `talk` adds the age of the latest user message and `clock` adds the
time. `widgets: []` hides all metric widgets. The activity symbol remains
separate.

The bar is installed automatically in local bp sessions. If an older install
still shows the default green tmux bar, rerun the current installer to repair
the bar in open bp sessions without closing the agents. `bp setup` with the
current binary performs the same repair. Other tmux sessions and global
key/mouse settings are unchanged.

## Local model and context observation

`localObservation: true` is the default for local launches. The agentbook does
not need to be prepared by hand: `bp run` creates it and records the session.
`stateDir/local/` stores only PID mappings, model/context measurements, and small
launch-specific settings files (in a private directory with mode 0600 files).
Conversations are not moved or copied: Claude uses its own `projects/` records
and Codex uses its own `sessions/` records. Custom `CLAUDE_CONFIG_DIR` and
`CODEX_HOME` values are preserved. Setting `stateDir: ~/.bp/state` puts bp's
small runtime records in that directory.

Claude receives a launch-scoped SessionStart observer and status-line reader.
Existing `--settings`, hooks, and status-line command input/output are
preserved; global Claude settings files are not changed. The status line's real
`context_window` input supplies capacity: [Claude status data](https://code.claude.com/docs/en/statusline#available-data).
For Codex, the writer lock actually held by the pane process selects the thread;
the existing JSONL record supplies the model, effort, and tokens. There is no
newest-file/cwd guess and no bypass of Codex hook trust. Linux uses `/proc`, and
macOS uses `ps`/`lsof`. This method requires Codex versions that create
`thread-writer-locks`; read-only live verification was performed with server
version 0.153.4. Codex launched explicitly with `--remote` stays on the existing
remote observation path; no new remote daemon is installed.

`bar.context: used` is the default on both server and laptop. The optional
`remaining` setting reports the amount left in the reported window, for example
`170k left`; the automatic compact threshold may differ. `used` reports the
amount consumed. Before a measurement arrives the bar shows `ctx —`; when only
the used amount is known but the window is not, it shows `30k/?`. Capacity is
never invented, and the first Codex model/token measurement may arrive after
the first turn. A compact/resume notice does not refresh a stale context
measurement. The quota indicator is separate and shows the percentage used; no
fake limit is shown when the laptop has no quota source.

New CLI launch settings are not injected into a session left open by an older
version. The installer repairs the bar and, when needed, provides instructions
for the next launch. Reopening through the native `claude --resume` or
`codex resume` selector preserves the conversation and enables automatic
mapping. `localObservation: false` disables observation for future launches.
This mapping grants neither sender authority nor hierarchy authority.

## Ephemeral agent lifetime

`bp run` registrations are ephemeral by default. Named `bp open` registrations
remain persistent unless `--ephemeral` is passed. Existing agentbook records with
no `lifetime` field are treated as persistent. `bp run --persistent` opts out of
the run default; `bp keep <name>` and `bp release <name>` change an active
registration explicitly.

The defaults can be changed independently:

```yaml
lifecycle:
  ephemeralDefault: true
  archiveOnClose: true
```

Set `ephemeralDefault: false` to make new `bp run` registrations persistent, or
`archiveOnClose: false` to leave closed ephemeral registrations available for
manual archival. When enabled, bp uses the normal archive mutation and preserves
the record and native transcript. Parents with children remain registered until
their children are archived or reparented.

`bp status` and `bp tree` hide closed ephemeral records by default; `--all`
includes them. `bp archive --stale --dry-run` previews closed registrations with
a missing bound transcript unless they are explicitly persistent.

## Native CLI update commands

Fleet updates use argument arrays rather than shell strings. The defaults are
equivalent to `claude update`, `npm install -g @openai/codex@latest`,
`opencode upgrade`, and `hermes update`. Override only the harnesses that need a
different package-manager path:

```yaml
cliUpdates:
  claude: [/opt/claude/bin/claude, update]
  codex: [/opt/node/bin/npm, install, -g, "@openai/codex@latest"]
```

An explicitly empty command skips that harness; omitted keys retain their
defaults. `bp update --clis` also skips a harness whose native executable is not
installed. Commands are executed directly; shell expansion and command
substitution are not applied.


## Claude accounts

`bp account` stores Claude Code logins and switches between them on demand.
Automatic switching and keepalive by the daemon are opt-in:

```yaml
claudeAccounts:
  autoSwitch: false     # run the claude-account-auto daemon job
  threshold: 90         # switch away when the active 5h or 7d usage reaches this percent
  weeklyThreshold: 95   # optional: the 7d window's own threshold (unset = threshold)
  cooldownMinutes: 5    # minimum time between switches, manual ones included
  pollMinutes: 5        # how old cached usage of an account may be before it is fetched again
  limits:               # optional per-account caps below threshold (slot number, alias or email)
    shared: 40
  keepAlive: false      # keep every account's five-hour window running
  keepAliveModel: haiku # model of the minimal keepalive prompt
  keepAliveScope: all   # or weekly-active: five-hour pings for the weekly-active account only
  keepAliveWeekly: false # also start every account's seven-day window when it is not running
  preferredYieldHours: 0 # preferred accounts yield to a normal account whose week resets within this many hours (0 = off)
  backup:               # accounts marked with bp account role N backup
    switchOrder: after-normals # or interleave
    stagger: interleave        # or flat
    keepAliveBackups: true     # keepalive pings backup accounts too
```

When enabled, the daemon runs one pass a minute and fetches usage for at most
one account per pass. It switches only to an enabled account whose usage is
below `threshold` and at least 10 points below the active account, and never
within `cooldownMinutes` of the previous switch.

`weeklyThreshold` gives the seven-day window its own threshold; `threshold`
then governs the five-hour window alone. With `threshold: 90` and
`weeklyThreshold: 95` an account counts as used up when its five-hour usage
reaches 90% or its seven-day usage reaches 95%, and its room is the smaller of
the two distances to those limits (a target needs 10 more points of that room
than the active account). Unset, or equal to `threshold`, both windows use
`threshold` as before. A value below `threshold` is allowed and makes the
seven-day window the stricter one. When the two limits differ, decision
reasons name the window that decided, for example `active account at seven-day
92%, below weekly threshold 95%`. `bp account status` shows both thresholds
when they differ. Each switch writes one daemon
log line and sends one notification through the configured `ntfy` settings (none
when `ntfy` is unset). When every account is exhausted the daemon stays on the
active account and logs that at most once an hour. `bp account auto --once`
runs the same decision by hand; it exits 0 after a switch, 2 when nothing is to
be done, 3 when no account is viable and 1 on error. The job and the command
are not available on macOS.

`bp account auto pause DURATION [--reason TEXT]` stops usage-based switching
for a while without touching the config, for example to stay on one account:
`30m`, `2h`, `1h30m` or `2d`, at most `7d`. The daemon and `bp account auto`
both respect it; a new pause replaces the old one, `bp account auto resume`
ends it early, and it ends by itself at its end time. A dead active login (see
below) still switches during a pause. `bp account status` shows the pause and
its end time, and the daemon logs it once when it starts and once when it ends.

`bp account block N DURATION [--reason TEXT]` keeps automatic switching away
from one account for a while (same durations, at most `7d`): auto switching,
a dead-login switch, `bp account switch` with a strategy and the
weekly-active keepalive choice all pass it over, and the decision names the
block. It does not move away from the account when it is already active, and
`bp account switch N` still switches to it by hand. A new block on the same
account replaces the old one; `bp account unblock N` ends it early.
`bp account status` lists the blocks. Blocks live in `auto-state.json`, keyed
by the account's UUID.

`limits` lowers the thresholds for single accounts: an account with `40` counts
as used up at 40% of its 5h or 7d window (an entry caps both windows, below
`threshold` and `weeklyThreshold` alike), so switching (manual `best` and
`next-available` included) leaves it once it gets there and never picks it as a
target above that. A slot number key wins over an alias, an alias over an
email. Limits govern switching only; an agent bound to an account's profile
keeps using it.

Accounts are normal unless marked `bp account role N backup` or `bp account
role N preferred`; `bp account priority N P` orders backups (lower first) and
`bp account list` shows the role and, for backups, the priority.
While the active normal account has room, auto switching ignores backups. When
it is used up, `switchOrder: after-normals` moves to another normal account and
takes a backup, by priority, only when every normal account is used up (A1 A2
A3 B1 B2 B3); `interleave` takes the next backup first (A1 B1 A2 B2 A3 B3). On a
backup it returns to a normal account as soon as one whose window was used up
has reset (with `after-normals`, any normal account with room), after
`cooldownMinutes`; when the backup is used up it moves to the next normal
account with room, else the next backup. Manual `bp account switch` may pick
any account.

Preferred accounts come before normal ones. While a preferred account has
room (both windows under their limits), auto switching moves to it from any
other account, even one that still has room, after `cooldownMinutes`, and it
returns to it the moment its window resets. Among several preferred accounts
`switchPrefer` orders them as it orders normal accounts. On a preferred
account with room auto switching stays among the preferred accounts; once it
is used up it takes the next preferred account with room, else a normal
account by `switchPrefer`, else a backup by priority (normal accounts before
backups with either `switchOrder`). A preferred account that is used up,
disabled or whose usage is unknown is ignored, and the other accounts are
switched as if it did not exist. For keepalive a preferred account counts as a
normal one, except that the `weekly-active` account is a preferred account
while one has seven-day room (see below). Without a preferred account nothing
changes.

`preferredYieldHours` (0 to 168; 0, the default, is off) makes preferred
accounts yield to an allowance that is about to reset and would otherwise be
lost. With it set, an enabled normal account (not preferred, not a backup)
that has room and whose seven-day window resets within that many hours is
used before the preferred accounts, whatever `switchPrefer` is. From any other
account, a preferred one with room included, auto switching moves to the one
whose seven-day window resets soonest, after `cooldownMinutes`. On such an
account it stays while it has room: `switchPrefer` runs among those accounts
only, so neither a preferred account nor an account whose week resets later
pulls it away. Once its five-hour window is used up it no longer counts, and
auto switching goes to another such account, else to a preferred account as
usual; it returns when that window resets, if its week still resets within
the yield. After its weekly
reset the next reset is a week away and the preferred accounts come first
again. With `keepAliveScope: weekly-active` such an account is the
weekly-active account. The setting changes nothing while no account is
preferred.

A Claude five-hour window starts with the first request after the previous one
ran out. With `keepAlive` on, each pass also sends a one-word prompt
(`claude -p` with `keepAliveModel`, no tools, no session saved, in a private
config directory under the accounts state) to every enabled account whose
window has run out and whose planned start has come. Starts are planned on a
grid of 5h/N for N accounts (1h15m for four), choosing the order that leaves
the windows idle the least, so under heavy use another account resets within
5h/N. Accounts whose usage was never fetched are planned once it is known. A
failed prompt is retried after 2 minutes, backing off to 30. The live account
is prompted with the live token and is never refreshed by bp; stored accounts
are refreshed like a switch would. `bp account keepalive` shows the plan and
`--once` runs one pass by hand. With backup accounts and `backup.stagger:
interleave` the plan alternates normal and backup windows around the cycle, so a
used-up normal account always has a backup with a fresh window close by;
`backup.keepAliveBackups: false` leaves backups out of keepalive. Keepalive runs
whether or not `autoSwitch` is
on.

`keepAliveScope: weekly-active` gives five-hour pings to one account only:
the weekly-active account, the one `switchPrefer: soonest-weekly-reset`
drains. It is chosen the way that strategy orders accounts, on the seven-day
window alone: with a preferred account and `preferredYieldHours` set, an
enabled normal account below its seven-day limit whose seven-day window resets
within the yield (the soonest); then among enabled preferred accounts below their seven-day limit
(`weeklyThreshold`, else `threshold`, or the account's lower `limits` entry), the one whose
seven-day window resets soonest; when no preferred account qualifies, the same
among the normal accounts; a backup, by priority, only when no normal
account qualifies either and `backup.keepAliveBackups` is on. An account whose
seven-day usage is unknown is not a candidate. Its five-hour windows run back
to back: it is prompted as soon as a window has run out, without the grid. The
other accounts get no five-hour pings and `bp account keepalive` lists each
with the reason. When no account qualifies no five-hour ping is sent. The scope
applies whatever `switchPrefer` is set to. Usage of the other accounts is
fetched only while their seven-day window is unknown or past its reset, at most
every 5 minutes.

`keepAliveWeekly: true` (with `keepAlive` on) adds weekly pings, in either
scope: every enabled account whose seven-day window is not running (its usage
shows no reset in the future) is prompted once to start it, so its weekly
windows run back to back and each weekly reset comes as early as possible. The
prompt also starts a five-hour window. An account whose seven-day usage is
unknown (never fetched, or no seven-day window reported) is fetched first and
never prompted while it stays unknown. A prompt counts as confirmed when usage
shows a seven-day window ending about a week after it; until usage has caught
up (10 minutes) the account is held. A prompt that was answered but whose
seven-day window still does not show is retried after an hour, doubling up to
24 hours, so it never turns into five-hour keepalive for that account; this
hold covers weekly prompts only, and a due five-hour prompt (the weekly-active
account's) still goes. A prompt that could not be sent is retried after 2
minutes, backing off to 30, as five-hour prompts are. A running seven-day
window ends the hourly backoff. Backups follow `backup.keepAliveBackups`. In the `all` scope the five-hour
pings already start weekly windows, so this adds prompts only for accounts
that five-hour keepalive is not prompting now.

`bp account keepalive --scope all|weekly-active` and `--weekly` /
`--no-weekly` override the settings for one run; `--once --dry-run` shows what
a pass would do without fetching usage or prompting. `bp account keepalive`
shows, per account, why it is due (`five-hour window not running` or `weekly
window not running`) and, with weekly pings or the weekly-active scope, when
its seven-day window resets.

### Dead logins

A Claude login dies when its refresh token is rejected. Claude Code then
empties the tokens in its credentials file, and every agent on that login
answers "Login expired · Please run /login" until someone logs in again. With
`autoSwitch` on, the daemon handles a dead login on its own; there is no
setting.

- **Dead active account.** The active account counts as dead when its live
  credentials file has no refresh token (Claude Code cleared it), when the
  file is gone, when bp already recorded the slot dead, or when the usage
  endpoint refused the live access token (HTTP 401) on two fetches in a row
  while it answered another account. Network errors, timeouts, 429 and 5xx
  never count. The next pass switches at once to the best usable account in
  the usual order, ignoring `threshold` and `cooldownMinutes`; when every
  usable account is at its limit it takes the one with the most room. When no
  other account is usable it says so in the log every 10 minutes and tries
  again on every pass.
- **One alert per death.** When any stored account dies, the daemon sends one
  message to the coordinator (the first agentbook's orchestrator, as other
  watchdogs do) and an ntfy notification, naming the slot, the reason,
  whether bp switched away from it, and how to bring it back: `claude /login`
  as that account, then `bp account add --slot N`. The record is kept in
  `auto-state.json`, so a restart does not repeat it; an account that comes
  back and dies again is reported again. Accounts that were already dead when
  the daemon first ran this check are logged once and not alarmed about.
- **Agents that say "Login expired".** Every 5 minutes the daemon reads the
  Claude panes that run on the default login (panes bound to an account with
  `bp account bind` run on their own profile and are left out). When two or
  more of them show "Login expired · Please run /login" as their newest reply
  on two sweeps in a row, it checks the active login at once: a dead login is
  switched away from now; a login that still works (or that bp cannot check)
  is reported once, until the panes recover. Replies left on screen from
  before the last switch or login do not count.
- **Stored logins are kept.** bp never overwrites a stored login that has a
  refresh token with one that has none (a cleared live login captured at
  switch time); the switch then says the stored login was kept. bp also never
  refreshes a stored copy that holds the live login's refresh token: that
  token belongs to Claude Code.
- **The live login is the source of truth.** For the active account the live
  login is the single source of truth: bp never refreshes it, and copies it
  back into the slot on every pass and before every switch, even over a stored
  copy that expires later. While the live login has a refresh token but its
  account identity cannot be read, bp refreshes no stored login at all and
  matches the live login to its slot by refresh token at switch time. Every
  token refresh bp makes (and its caller: usage, keepalive or switch), every
  copy-back that brings in another refresh token, and every change in
  attribution is logged as a daemon account line, so a dead login can be
  traced to what spent its refresh token.

`bp account status`, `bp account list` and `bp doctor` (check
`claude_account`) show a dead active account on one line starting with
`ACTIVE ACCOUNT LOGIN IS DEAD`. `bp account auto --once --dry-run` shows the
decision and which dead accounts the daemon would alert about, and changes
nothing.

## Claude choice screens

Claude Code sometimes draws a choice screen in place of the composer, for
example "Autocompact now defaults to 400k tokens" (asked once per account, so
an account switch brings it to every Claude agent). No message reaches an
agent while it is open. bp answers it:

- at `bp open`, before the startup commands, and
- from the daemon every two minutes (job `claude-choice`), for agents that
  were already running.

Built-in answers keep the current setting ("Keep 300k" on the autocompact
notice). A notice no answer names, with the footer "Esc to close", is closed
with Esc. Anything else stays for a person, and the daemon alarms once.

```json
"claudeChoices": {
  "answers": [{ "title": "Autocompact now defaults to", "option": "Apply (all" }],
  "leaveUnknown": false,
  "off": false
}
```

`answers` are tried before the built-in ones; `title` and `option` compare
the start of the screen title and of the option label, case ignored.
`leaveUnknown` stops the Esc on unnamed notices; `off` leaves every choice
screen to a person. bp moves the cursor one row at a time, checks the
highlighted label before Enter, and stops if it is not the one it meant.

A screen an answer opens (an account selection's "Continue, and don't ask
again" asks "Continue this session as <account>?") is answered at once when
an answer names it too, for example:

```json
"answers": [
  { "title": "This session belongs to another account", "option": "Continue, and don't ask again" },
  { "title": "Continue this session as", "option": "Continue" }
]
```

Footers are compared in lower case, and a screen drawn in a box reads the
same as one under a rule.

To answer one by hand, safely, use `bp answer <agent> [<option>]` (see
usage.md).

## Owner radar chain

With the monitor module on, the daemon runs the owner server's radar chain
(`/srv/monitor/watch/model_watch.py`, then `reactions.py`) every 30 minutes
(job `watch-radar-chain`). `"watchRadar": false` in the config, or
`BP_WATCH_RADAR=0` in the daemon's environment (which wins over the config),
turns it off when another service runs the radar. Both are read when the
daemon starts, so restart it after changing them.

## Turning off new Codex sessions

An installation that has moved its agents off Codex can say so once:

```yaml
codex:
  disabled: true
```

With this set, `bp open` without a harness flag starts Claude instead of the
built-in Codex default, and an explicit Codex launch (`--codex`, `--remote`,
`--no-sandbox`, or reopening an agent whose recorded launch is Codex) and
`bp run codex` are refused with a message naming the policy. `--allow-codex`
starts Codex anyway for that one command. Agents that are already running are
left alone, and the daemon's keepalive still relaunches a recorded Codex launch
(stopping it could take a live agent down) but logs that it did. `bp doctor`
reports every agent whose recorded launch is still Codex, with the commands
that move it: `bp close <name>`, then
`bp open <name> <directory> --claude --fresh --rebind`.

The setting covers bp's own launch paths only; it does not wrap the `codex`
binary itself. `codex.sockets` and `codex.disabled` live in the same block, so
set both in the file that sets either.

## Window border reset

`bp windows watch` uses an explicit reset color when a window no longer maps to
an agent. The default is white; set `windows.resetColor` to a named accent or
xterm color index such as `245`.

```yaml
windows:
  resetColor: white
```

## Announcement rate

`bp announce` delivers to warm agents at a limited rate so that they do not
all start a turn in the same minute. The default is 6 agents per minute:

```yaml
announce:
  ratePerMinute: 6
```

`0` delivers to every warm agent at once (the same as `bp announce --now`); a
negative value is a configuration error. `bp announce --rate N` overrides the
rate for one announcement.

## Combined delivery

When a Claude agent frees up, its waiting plain local messages can go in as
one prompt instead of one per dispatch pass. Off by default; with it off,
delivery is unchanged:

```yaml
delivery:
  batch: false
  batchMaxMessages: 10   # members per prompt, head included
  batchMaxBytes: 12000   # combined text, header and separators included
  batchTargets: []       # exact agent names; empty or absent means every agent
  batchHighlight: [wa, whatsapp]  # exact sender labels the header names
```

`0` (or an absent key) means the default shown; a negative value is a
configuration error, and so is an empty or space-padded name in
`batchTargets` or `batchHighlight`.

`batchHighlight` lists sender labels, matched exactly against a message's
stored sender (`wa`, `relay-agent`, `cron?:job.sh` and labels with spaces are
all fine; brackets and line breaks are not). Messages from these senders keep
their place in the prompt, and the header names them:
`[batch <id>: 5 messages delivered together; from whatsapp: message 2, 4; from relay-agent: message 5]`.
Absent, it is the human-channel identities (`wa`, `whatsapp`); present, it
replaces them, and `[]` turns highlighting off. The header is fixed when the
paste is formed and stored with every member, so a CLI and the daemon with
different settings still rebuild the same text. The daemon reads the setting at start. What may join, what
always goes alone and how each message keeps its own record are in
[message delivery](message-delivery.md#combined-delivery).

Add the `delivery` key to `config.yaml` only after every bp binary on the
host is replaced, and remove it before a downgrade: an older bp reads YAML
strictly and refuses to start on a key it does not know (`bp setup` writes it
commented out). A `config.json` is read tolerantly, so an older bp ignores the
key there.

Release rule: replace every bp binary on the host together (the daemon's, any
other copy on `PATH`, a separately run P2P node) and restart the daemon before
turning `delivery.batch` on. Before a downgrade, turn it off and wait until
`bp q` shows no pending record naming a batch, then install the older binary.
bp guards what it can see:

- The daemon writes `.batch-capable.json` (format version, its pid, process
  start time and start time) into the queue directory when it starts. A CLI
  pass starts a combined paste only while that daemon is still running and
  wrote the version the CLI knows; otherwise it delivers one message per
  paste.
- The daemon starts combined pastes only while the executable it was started
  from is unchanged on disk; after an upgrade or downgrade of that file it
  delivers one message per paste until it is restarted.
- Every queue record and `messages.jsonl` line a current bp writes carries
  `"fmt": 2`; an older bp writes them without it or with a lower number (1:
  a bp from before `batchHighlight`, which would drop the stored header
  highlight when it rewrites a record). With batching on, each
  dispatch pass looks for such writes made after the daemon started (pending
  records by modification time, the last 64 KiB of the message log by finish
  time). The latest one goes into `.older-writer.json`, and no process starts
  a combined paste until an hour after it. This is how a second, older binary
  elsewhere on the host is noticed, but only after its first write.
- Each refusal is logged once, with its reason.

What happens with mixed versions (each case is covered by a test that runs
the older decoding and recovery against the real composer classifier):

- Older binary, combined paste still in the composer: it does not know the
  `batch` field and sees the head as one unverified message and the other
  members as ordinary pending ones. It does not clear the box (the text is
  more than its own message) and does not resend while the box is full, so
  the head waits pending and the members wait behind it. If its lenient
  wide-character check takes the box for the head's own text, it presses
  Enter once and the whole prompt is submitted; its witness then closes the
  other members delivered. A chip is someone else's text to it.
- Older binary, box empty: it delivers each member alone unless its witness
  finds it first. Worst case: a member is delivered twice, with an ordinary
  record saying so. Nothing is lost or stranded, and no record claims a
  delivery that did not happen.
- Older binary rewrote a member record, then a current one runs again: that
  member has lost the `batch` field, so the combined paste no longer matches
  its records and the current bp presses no key on it (see message delivery).
- Current CLI, older daemon: the CLI finds no live marker and delivers one
  message per paste.
- Current daemon, older CLI installed after the daemon started: the daemon
  sees its executable change, or the older CLI's first write, and stops
  starting combined pastes.

## Other available settings

| Key | Purpose |
| --- | --- |
| `agentbooks` | Authoritative agentbook files |
| `tokenAgentbooks` | Agentbooks used for token reports; defaults to `agentbooks` on laptops |
| `msgqRoot`, `stateDir` | Message queue and local runtime records |
| `usageHistory`, `usageBin` | Existing quota data and helper-program directory |
| `clipboardDir` | Clipboard files |
| `waBridge`, `waOutbox`, `waStore` | Existing WhatsApp integration |
| `codex.sockets` | Read-only Codex app-server observation sockets |
| `codex.disabled` | Installation policy: bp starts no new Codex sessions (see below) |
| `defaultHarness` | Default harness for unflagged `bp open <name> <dir>` when an agent has no recorded launch (`agy`, `claude`, `codex`, `opencode`, `hermes`) |
| `ntfy.url`, `ntfy.topic`, `ntfy.token` | Existing notification integration |
| `claudeAccounts.autoSwitch`, `.threshold`, `.weeklyThreshold`, `.cooldownMinutes`, `.pollMinutes`, `.limits`, `.keepAlive`, `.keepAliveModel`, `.keepAliveScope`, `.keepAliveWeekly`, `.preferredYieldHours`, `.backup.switchOrder`, `.backup.stagger`, `.backup.keepAliveBackups` | Claude account auto-switching, per-account caps, preferred and backup accounts and keepalive (see above) |
| `fed.mode`, `fed.listen`, `fed.hub`, `fed.peerName`, `fed.token`, `fed.expose` | Existing federation settings |

Optional integrations are disabled on laptops by default. Fields use the same
names as the existing JSON settings; YAML alone does not start a new service or
connection. `~/` expands to the home directory. There is no `$VAR` expansion,
command execution, or secret configuration merge. Federation's loopback, TLS,
and token checks also apply to YAML.

## Interactive remote servers

The `remotes` mapping configures terminal transports, independently of P2P
messaging peers. Use `bp remote add`, `bp remote list [--json]`, and
`bp remote rm` so updates are locked and written atomically. Each entry accepts
`host`, `port`, `user`, `identity`, `transport` (`mosh` or `ssh`), `moshPorts`,
and optional `elevate` (for example `sudo -i`). No password, token, or private
key content is stored; `identity` is only a file path.

`bp attach agent@server` runs `bp attach agent` on that server. `bp shell server`
opens an interactive shell, and `bp shell server agent` delegates to the same
remote attach command, so a typo cannot create an empty tmux session. The words
`list`, `add`, and `rm` are reserved after `bp remote`; every other argument
keeps the existing Claude `/remote-control` behavior.

```yaml
remotes:
  server:
    host: server.example
    port: 22
    user: tuna
    identity: ~/.ssh/server
    transport: mosh
    moshPorts: 60000:61000
    elevate: sudo -i
```

## Portable project schemas and history

`bp schema export [<project-dir>] [--lead <agent>]` writes the version 1 agent
tree to `<project>/.blueprint/schema.yaml`. It includes registered agents whose
folders are inside the project and only preserves parent links to agents in
that exported set. Paths are relative to the project root. The schema accepts
`history: none|file|remote`; each agent records its name, folder, runtime, role
and color, with optional model, effort and launch mode.

`bp open ... --fresh` ignores a stored conversation binding and starts a new
conversation. It cannot be combined with `--resume` or `--thread`. OpenCode
agents can be launched in managed sessions with `bp open ... --opencode`.

`bp continue [<project-dir>] [--dry-run] [--yes]` validates folders, checks for
name collisions and prints the complete plan before opening agents parent
first. Live agents remain open. Closed agents with `history: none` start fresh;
file or remote history is imported before a closed agent resumes. A name already
registered for a different folder is an error; there is no prefix override.
The first run in each project folder and every change to the schema content
requires confirmation. Non-interactive use must pass `--yes`; that approval is
stored under the local bp state directory by project path and schema hash.

`bp history export [<project-dir>] [--agent <name>] [--keep N]` copies Claude
transcripts and Codex rollout files plus their session-index rows into
`.blueprint/history`. It keeps one session per agent by default. Existing files
with different contents are never overwritten. `bp history export --stdout
--agent <name>` writes the same layout as a tar stream for remote transfer.
Portable history currently supports Claude and Codex; use `history: none` for
Hermes or OpenCode schemas.
`history: remote` accepts `ssh://user@host[:port]` or a server name from the
local `remotes:` block; it uses SSH and does not put credentials in the project
schema.

History is ignored by default because it can contain private conversation data.
Schema export creates or updates `.blueprint/.gitignore` with `history/` while
preserving existing rules. To commit conversations intentionally, add them
explicitly with `git add -f .blueprint/history`. `history: none` does not move
conversation files. `bp rename` prints a manual-update hint when a schema still
declares the old agent name; it never edits the project schema.

## Compatibility and applying changes

`config.yaml`, `config.yml`, and legacy `config.json` are supported. bp reports
an error if more than one exists in the same directory. Rerunning setup does not
create YAML over a JSON installation. When migrating from JSON, first make a
copy or backup and leave exactly one active file. Existing server JSON is
preserved in this release.

YAML with unknown keys, duplicate keys, wrong types, or multiple documents is
rejected. bp never falls back to defaults and proceeds when YAML is malformed.
Legacy JSON loading behavior is preserved; `bp config check` also rejects
malformed JSON.

New CLI invocations and bottom-bar updates reread the file. Long-running daemons
and local workers that are already open keep their own configuration copy; their
settings change on the next natural launch or an appropriate service refresh.
This feature does not change an agent's model/effort or tmux scroll settings.

Mosh wake checks and automatic summary messages to Claude are not yet
implemented.

## Local mouse and colors for external applications

`localMouse: true` (the default) enables tmux mouse scrolling and selection only
in `bp run` sessions. `false` disables it. `bp setup --shell bash` or
`bp setup --shell zsh` also applies the setting to open local sessions under the
same `BP_HOME`; it does not restart the agent. Global tmux settings, the prefix,
and user key bindings are preserved. Copying to the system clipboard depends on
terminal clipboard support.

`bp color <agent>` prints the agent's bottom-bar color as `#rrggbb`.
`bp color <agent> --json` returns the agent, index (0–255), and hex fields. bp
reads the live Claude color badge, then the stored color, then its default. The
HEX values for the first 16 ANSI colors are the xterm defaults; custom terminal
palettes may display them differently. The command does not change the window
border: a window manager must map windows to agents and apply the color. A color
is not evidence of identity or authority.

`bp color <agent> blue` selects a persistent bp color for any harness and takes
precedence over the current Claude color. `auto` removes that selection and
returns to the native/stored color. Available names are red, orange, yellow,
green, cyan, blue, purple, pink, gray, and white; xterm indexes 0–255 are also
accepted. Open sessions update on the next bar refresh. The selection belongs to
the agent name; use `bp run --name work codex` for a stable local name.

## Default agent color for this computer

```yaml
bar:
  context: used
  defaultColor: purple
```

Add this to the existing `bar` section; do not create a second `bar` section.
Precedence is: per-agent `bp color` → `bar.defaultColor` → native/stored color →
bp default. Removing the field or setting it to an empty string restores the
legacy automatic behavior. Color names and xterm indexes 0–255 are supported.
Open sessions apply the change on the next bar refresh; it does not change the
agent's model or native TUI theme.

## Delivery after compact

After a manual compact completes, the `compact_boundary` (`trigger=manual`),
compact summary, and native `Compacted` command output together confirm that the
turn has closed. Automatic compact is not a closure. A real new turn, an
incomplete record, or uncertain state continues to block delivery. No extra
observer hook is required; existing local sessions can read these records with
the new bp message/worker version.

`bp q --retry` processes the existing queue once with the current binary without
creating a new message. It does not bypass busy, draft, or identity checks. Use
this path without closing the agent when a local worker left over from before an
update is still running the old binary.

## Native /rename and live identity display

Claude's `/rename orch` is observed through the verified transcript. The Codex
`/rename` title is read from native `session_index.jsonl` using the bound thread
UUID; cwd or screen text is not identity evidence. `bp name` shows the new name
in the bottom bar, and `bp status --json` returns `display_name` next to the
stable `name`. `bp msg orch`, `bp peek orch`, and `bp color orch` accept the
display name when it matches exactly one live session. Duplicate titles produce
an error. Canonical agent names take precedence over titles; display metadata
cannot impersonate the protected coordinator or another registered agent.

The tmux session name, queue target, parent, and authority identity remain
stable. Title observation is saved in the small `nativeTitle` metadata; bp does
not revert to an old title after the rename record falls out of the transcript
tail. Names mentioned in user/tool text and sidechain records are not treated as
titles. Updating does not require a new prompt or hook.

When Embedded Codex has a live writer lock, or Claude has a verified process
session ID, telemetry is read independently of the old launch pin. This
observation does not change the `identityThreadId` authority pin. Remote Codex
mapping and pin checks are preserved.

## Claude session title

`bp open` and a new `bp run claude` session start Claude with
`--name <bp name>`, so the session title (and the Claude app's Remote Control
listing) shows the agent name instead of a random default. `bp run claude`
leaves the title alone when it continues or resumes a conversation, and a
`--name`/`-n` given to it wins and is not recorded for later resumes. A resumed session's Remote Control
bridge reattaches without adopting the title, so `bp open` also sends
`/rename <bp name>` after `/remote-control`, while the bridge is attached.

## Local Claude continue/resume ownership

`claude -c` / `--continue` resolves the latest local conversation UUID once and
starts Claude with the explicit UUID. If that UUID is already bound to a live bp
pane, bp attaches to that pane; it does not create a process, message, or agent
record. In that case, model, permission, and prompt arguments from the new
command do not apply to the existing process. A closed conversation reuses its
previous agent name. Symlinked working directories are normalized to physical
paths, while the old logical-path transcript directory is also searched for
continue.

The `stateDir/local-resume/` lock serializes the ownership check with tmux
creation. A persistent claim closes the gap until the `_session` record appears;
a live observation verified by PID takes precedence. If a UUID has multiple
live legacy owners, bp prints their names and stops without closing a pane or
choosing a winner. Equally recent but different conversations are not selected
silently either.

This protection covers `bp run claude -c` and UUID-bearing `--resume` on the
same `BP_HOME` and tmux server. UUID-less `claude --resume` / `-r`,
`codex resume`, and title queries pass unchanged to the native CLI. The CLI draws
its own resume screen; bp neither generates a numbered list nor reads selection
keys. Until a conversation is selected, bp knows the temporary pane but does not
invent a thread/model or deliver messages. Existing native callback/writer-lock
observation binds the conversation after selection.

Selecting an open conversation in the native picker does not pass through the
pre-launch attach protection above; the native CLI owns the active-writer check
and warning. bp does not close the existing writer or remove its lock.
`--fork-session` intentionally creates a new conversation and therefore does not
reattach. This protection does not lock Claude processes outside bp or later
`/resume` transitions from inside the TUI. Old records and transcripts are not
deleted, and existing multiple writers are not merged automatically.

## Update notification

`updateCheck: true` enables at most one background check per day on local
interactive launches. If a new release is present in the ready cache, the
terminal shows a short notice; this does not create an agent message or model
turn. `false` disables the check. `bp update --check --json` provides a manual,
machine-readable check.

Machine mode is explicit: `BP_HOME` selects a configuration directory. Without
it, bp reads an optional `/etc/blueprint/home` selector written by
`install.sh --server`; otherwise it uses `~/.blueprint`. A checkout at
`/srv/blueprint` alone does not activate server integrations. Local installs are
the default; `--client` and `--server` must be selected explicitly. On a
configured server, set `BP_HOME` to your personal configuration directory to use
a separate local installation.

## Changing the working directory while preserving a conversation

This section records research results; BP does not yet provide a `move` command
or automatically move directories or transcripts.

- Codex accepts `resume` with a specific UUID and `--cd`. `tui.resume_cwd` can
  select `current` or `session`; without the setting, the native selector is
  shown when the directories differ. Do not use `fork` to continue the same
  conversation. See the [CLI reference](https://developers.openai.com/codex/cli/reference/)
  and [configuration reference](https://developers.openai.com/codex/config-reference/).
- When Claude resumes by UUID, current versions also search other project
  records (documented threshold: 2.1.223). If the old project directory no
  longer exists, the native picker can continue in the current directory;
  selecting from another existing project may instead offer a `cd`/resume
  command. Finding the UUID alone therefore does not prove that the new cwd was
  applied. See [Claude resume](https://code.claude.com/docs/en/cli-reference)
  and [session behavior](https://code.claude.com/docs/en/sessions).

The recommended BP integration flow is: preview the old and new physical paths
and full thread identity; after a natural CLI exit, resume natively with the same
UUID; prove the new cwd and same thread through the callback or app-server; only
then update the agentbook/local runtime record. Preserve the model, effort,
service tier, and isolation. On failure, leave the old records and files in
place.

More code work is required: `bp open --resume` and local-observation validation
match cwd against the existing record. A transition to a new cwd must not bypass
that validation by changing metadata directly. For Remote Codex, the executor
is the app-server rather than the TUI, so the loaded thread and writer ownership
must also be verified. Moving project files must be a separate, explicit action
from changing the conversation's working directory. No move test has yet been
run with a real user conversation.

## Local Codex launch and sandbox diagnostics

For new local `bp open` registrations, an explicit `--parent` wins; otherwise
BP uses the verified registered caller, or the local coordinator when the caller
is unverified. Sharing a folder with another agent never selects the parent.
Reopening an existing registration preserves its parent unless explicitly
changed.

`role` is descriptive text. Custom roles do not disable local bar maintenance,
rename refreshes or doctor checks. BP identifies its sessions from the matching
local runtime PID/state path, or the session installation marker when
observation is disabled. Changing a role does not clear runtime observations.

Local `bp open --codex` (including explicit resume) uses the same session worker
and bar setup as `bp run codex`. The managed role and parent stay intact. Codex
observations come from the native writer lock and transcript; an observation
path in the book does not imply that Codex writes a Claude-style
`observation.json`. Existing running panes are not replaced by an update. Remote
and legacy server launches retain their existing execution boundaries.

If `bp doctor` reports `tmux_access`, run it from the outer terminal as well. A
denied socket is not evidence that the agent exited. Codex's command sandbox can
deny tmux access while the worker outside that sandbox still updates the bar. BP
does not automatically disable the sandbox or allow the raw tmux socket: that
socket can execute host commands, so it is broader than a status/message
interface. See [Codex Unix socket permissions](https://learn.chatgpt.com/docs/permissions#unix-sockets).
A readable agent label or running worker alone also does not grant sender
authority; missing per-execution thread evidence remains explicitly unverified.
