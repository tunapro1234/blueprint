# Non-root agents (design, 2026-12-02)

Goal: an agent can run as an unprivileged Unix user (one user per *area*,
which may be a whole branch of the hierarchy; groups for shared access) while keeping today's behaviour. The hierarchy
stays as it is, messaging works in both directions, and a non-root agent
cannot pose as another sender.

Status (branch `dev-users`, not released):
- Items 1 and 2 below are implemented; `bp tokens` also counts the
  `projects/` of every user an agentbook launches an agent as.
- Item 3 is implemented: `msg`, `wa send`, and `qstat`/`qcancel`/`qclear` on
  the caller's own queue channels (`qstat` also on channels sent to it).
- Item 4 is implemented: `whoami`, plain `status` and `tree` (no options),
  `peek` of the caller and its descendants, and the CLI switch. `q` is not
  offered.
- Item 6: unit tests, plus an E2E in `scripts/test_local_cli.py` that runs
  only as root with `BP_TEST_AGENT_USER=<a member of bp-agents>` (a real
  daemon, an isolated tmux server, a pane dropped to that user; checks the
  stamped sender and the refusals). A run with a real Claude as that user is
  still to do.
- The systemd box launch (rule 1) and the cgroup identity of a boxed
  caller (rule 2) are implemented; `/opt/claude/bin`, a shared install by
  the system side, is on the agent user's PATH after its own
  `~/.local/bin`.
- Item 5 is implemented: bp's turn-boundary hooks reach the daemon over the
  socket, and `bp doctor` checks the socket, the privacy of bp's state and
  each agent's user. The status line observation (the bar's model and
  context from Claude's status line) is not passed to such agents; the bar
  falls back to the transcript.

The socket is on wherever its group (`bp-agents`) exists: the system side
makes that group only for agents launched with `--user`. The config can set
it either way:

    "agentSocket": {"enabled": false}

`path` (default `/run/blueprint/agent.sock`) and `group` may be set too. A
daemon never takes over a socket another daemon is listening on, and
removes its own when it stops.

## Decisions

1. **One tmux server, owned by root (the daemon's user).** A non-root agent
   gets its own pane in that server, and its process drops privileges at
   exec:

       setpriv --reuid=<uid> --regid=<gid> --init-groups --reset-env \
         env PATH=<home>/.local/bin:/usr/local/bin:/usr/bin:/bin <allow-listed vars> claude ...

   **The systemd box.** When the system side installs a box launcher
   (`/usr/local/sbin/ajan-kutu`) and a profile line for the agent in
   `/etc/bp-kutu/ajanlar.conf` (`<agent> <user> <docker 0|1> <writable paths>
   <hidden paths>`), `bp open <name> <dir> --user <user>` runs

       <launcher> <name> <dir> -- env <assignments> claude ...

   instead of setpriv. The launcher starts the harness with
   `systemd-run --pty --uid=<user>` in the unit `bp-agent-<name>.service`
   with the profile's sandbox; `env` finds `claude` on the box's own PATH. A
   profile that names another user is refused, and so is a profile without
   the launcher. An agent with no profile keeps setpriv.
   Under `systemd-run --pty` the harness runs in its own transient unit, not
   as a child of the pane's process. bp recognises the unit by its name and
   reads the harness from the unit's cgroup (its main process), so binding,
   busy detection and delivery see the harness, not `systemd-run`. A
   caller's identity on the agent socket comes from the same cgroup (rule
   2). The cgroup is set by root and cannot be changed by the agent, so it
   is as strong a proof as the process ancestry.
   `setpriv` execs, so the pane's process is the harness itself, and
   `PaneProcess`, binding and busy detection stay unchanged. The tmux socket
   directory is 0700 root, so the agent cannot `send-keys`, `capture-pane` or
   kill another pane, its own included. Per-user tmux servers were rejected:
   every tmux call in bp would need a socket per session, and an agent that
   owns its server can type into its siblings' panes.
   `--reset-env` matters: the root tmux global environment must not leak into
   the agent. setpriv keeps TERM and sets HOME, USER, LOGNAME and SHELL from
   the user's passwd entry; bp adds PATH (the user's `~/.local/bin` first) and
   passes LANG, LC_ALL and COLORTERM from its own environment. Nothing else
   is passed: fleet-wide variables for every user go into the managed
   settings' `env` (rule 7). The user's Claude data stays in its default
   `~/.claude`.
   The claude binary must be on that PATH. Claude Code's native installer,
   run once as the user, puts it in `~/.local/bin` and keeps it updated for
   that user; root's own install under `/root` is not reachable.

2. **Every write a non-root agent makes goes through the daemon.**
   - The daemon listens on a second Unix socket, `/run/blueprint/agent.sock`,
     owned `root:bp-agents` with mode 0660. The existing owner-only API socket
     is unchanged.
   - For each connection the daemon reads the peer's pid and uid with
     `SO_PEERCRED`. It walks that pid's ancestry up to a pane in its own tmux
     server, the same walk the CLI uses today. That pane's agent is the
     sender, and only if the pane process runs as the peer's uid. A boxed
     caller is named by its cgroup instead: a process in
     `bp-agent-<name>.service` is agent `<name>`, which must be in the
     agentbook and launched as (or box-profiled for) the peer's user. A
     sender resolved any other way is refused, never guessed.
   - The daemon prints the `[sender]` envelope itself. Text that comes in is
     data: a leading `[server-main]` in the body is framed like any other
     untrusted line.
   - Requests (JSON lines; the reply is the same `RESULT=` lines the CLI
     prints today):
     - `msg` (to, text, force),
     - `wa` (WhatsApp outbox; the outbox stays writable only by root),
     - `qcancel` / `qclear` on the caller's own channels.
   - Slash commands to other agents are refused from this socket, and so are
     `--from` and `--force-busy`.
   - Reserved labels (the owner, the bridge) are never produced here: they
     belong to root or owner-uid callers only.

3. **Reads are scoped by hierarchy.** Over the same socket a non-root agent
   gets:
   - `whoami`,
   - `status` and `tree` (names, states and parents only; no paths, no
     transcripts),
   - `q` and `qstat` for its own channels,
   - `peek` of itself and its descendants,
   - `doctor --agent <self>`.

   It gets nothing else. Root and the owner keep the direct CLI path, so
   `peek`, `status` and `doctor` keep working for them on every agent, of
   any user.

4. **The CLI switches mode by itself.** When the bp state directory is not
   writable (a non-root caller), `bp msg`, `bp wa`, `bp q`, `bp whoami`,
   `bp status` and `bp peek` speak to `agent.sock`. Every other command says
   it needs the owner. There is no flag to choose, and nothing changes for
   root callers.

5. **Claude data is located per process.** Today bp reads the
   `sessions/` and `projects/` of its own Claude home, and account profiles
   symlink theirs into it. A non-root agent writes into its user's home,
   which root can read but must not symlink across. bp therefore resolves
   the config root of each Claude process (`CLAUDE_CONFIG_DIR`, else that
   user's `~/.claude`, from `/proc/<pid>/environ`), as the login check
   already does. This feeds:
   - binding (`ClaudeProcessSession`),
   - transcript paths,
   - the bar's model,
   - `bp tokens` (which also scans the configured users' `projects/`).

6. **Launch is recorded, so resume and repair keep the user.**
   - `bp open <name> <dir> --user <user>` stores `launch.user` in the
     agentbook (later `launch.box` for the systemd form).
   - `bp open --resume`, `bp attach` revival and `bp update` restarts all
     reuse it.
   - `bp open <name> <dir> --no-user` moves it back to bp's own user.
   - Before launching, bp checks that:
     - the user exists,
     - the user is in `bp-agents`,
     - the user is neither root nor bp's own user,
     - running as that user, `claude` is on its PATH and the working
       directory is writable (a probe run under setpriv, so ACLs and group
       modes count as they really apply).

     If any check fails, bp refuses with the reason. bp never runs `useradd`,
     `chown` or `chmod`; the OS side prepares all of that.
   Moving an existing agent (`--resume --user`, or back with `--no-user`)
   needs its conversation where the new user's Claude looks for it. bp copies
   the session's transcript (and its continuation chain) into the target
   config root's `projects/`, owned by the target user, and keeps the
   original. A newer copy already at the destination is kept, an older one
   (left by an earlier move) is replaced. That copy, and any folders it
   needs under the user's `~/.claude`, are the only files bp writes for
   another user.
   - The managed launcher normally adds bp's observation layer (a
     `--settings` file plus hooks that write into bp's state directory).
     Neither is reachable by another user, so a `--user` launch skips it and
     the agent is bound through its process. Its turn-boundary hooks
     (`UserPromptSubmit`, `Stop`, `SessionStart`) are passed inline instead
     (`--settings '<json>'`, with `BP_HOME` set in the hook command), and
     `bp _hook claude` run as that user asks the daemon over `agent.sock`. The
     daemon answers for the agent it named from the peer credentials, so a
     hook can only collect its own agent's messages.

7. **Fleet-wide settings and hooks** come from Claude Code's managed
   settings (`/etc/claude-code/managed-settings.json`, plus
   `/etc/claude-code/CLAUDE.md` for fleet-wide instructions). They apply to
   every user and cannot be overridden by one. Hook scripts must be
   executable by the agents' users. A hook that appends to a root-owned log
   needs either a group-writable target or a request to the daemon. bp's own
   hooks are not among them: they are passed per launch (rule 6) and follow
   rule 4.

8. **bp's state stays closed to other users.** Queued messages, delivery
   records and the agentbook's folders and launch lines live in bp's state
   directory and agentbooks. An agent launched with `--user` needs none of
   them (it has the socket), so they must not be readable by others:
   `bp doctor` fails `state_privacy` while agents run as other users and
   the state directory or an agentbook is open to others, and warns when
   only the socket is on. It also checks:
   - `agent_socket`: present, a socket, the agent group, mode 0660;
   - `agent_user`, per agent: the user as a launch would check it, and that
     the user can execute bp itself (its hooks and commands run it).
   The bp config is read by those agents' bp to find the socket, so it
   stays readable; it must hold no secrets.

## Not in the first step

- **Account switching for non-root users.**
  - Each user needs its own Claude login (`/login` once as that user).
  - A login must never be copied from another home: OAuth refresh tokens
    rotate, so two copies kill each other.
  - `bp account` keeps managing root's logins only, and says so for non-root
    agents.
- **`bp hop` of a non-root agent**: refused with a reason.
- **Codex, Hermes and OpenCode as non-root**: refused. Claude only at first.
- **A boundary inside one area.** Agents of one user can still read each
  other's files and transcripts and signal each other's processes. Because
  bp stamps the sender by pane, they still cannot send as one another
  through bp.

## Work and estimate

| # | Item | Days |
|---|---|---|
| 1 | `--user` launch (setpriv line, env allow-list, checks, agentbook field, resume/attach/update, transcript copy on move) | 1.5 |
| 2 | Per-process Claude config root (binding, transcripts, bar, tokens, login) | 1.5 |
| 3 | `agent.sock`: listener, peer-cred to pane to agent, `msg`/`wa`/qcancel, envelope stamping, reserved labels | 2 |
| 4 | Scoped reads over the socket (whoami, status, tree, q, qstat, peek, doctor) and CLI mode switch | 1 |
| 5 | bp's own hooks under a non-root user; doctor checks (socket mode, group, managed settings present) | 0.5 |
| 6 | Tests: unit plus a full E2E under a real throwaway non-root user and isolated tmux; release | 1.5 |

About 8 working days in all. Steps 1 and 2 must ship together: an agent
launched as another user is invisible to binding until 2 lands. Step 3
before any pilot: without it the agent cannot reply.

## Pilot sequence

1. The OS side creates the area user and group, adds the user to
   `bp-agents`, chowns the area's folders, installs Claude Code as that
   user (native installer, so it lands in `~/.local/bin`) and does the
   Claude login as that user. If the area's agents run with
   `--dangerously-skip-permissions`, it also starts `claude` once with that
   flag as the user and accepts the consent screen: bp never answers it,
   and `bp open` fails with the pane shown until it is accepted.
2. Close bp's state to other users (`chmod o-rwx` on the state directory
   and the agentbooks; `bp doctor` names them). Release with 1 to 6; run
   `bp doctor` on the new checks.
3. Move one leaf agent of the area (`bp close`, then
   `bp open --resume --user <area>`). Check:
   - a message in both directions;
   - `bp status`, `peek` and `whoami` from the agent;
   - a forged `[parent]` body arrives framed;
   - one restart.
4. Then the rest of the area, then the next area.

Rollback: reopen with `--resume --no-user`. bp copies the transcript
back, so the conversation continues. The files stay chowned until the OS
side reverts them.
