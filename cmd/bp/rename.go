package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"blueprint/internal/book"
	"blueprint/internal/cache"
	bpconfig "blueprint/internal/config"
	"blueprint/internal/identity"
	"blueprint/internal/msgq"
	"blueprint/internal/p2p"
	bptmux "blueprint/internal/tmux"
	"blueprint/internal/userhome"
)

// rename renames an agent everywhere bp knows about it: the tmux session, the
// agentbooks, the usage state files, and the agent's native conversation title.
//
// Two things it deliberately does NOT do. It never rewrites conversation
// transcripts: Claude records its title through /rename in the pane, and
// Codex's session_index.jsonl is updated only by appending Codex's native name
// record. And it never edits the agent's source tree; a live reference like a
// hook's TARGET_AGENT is reported for a human to fix, because silently
// rewriting someone's code is not a rename's job.
//
// Historical records (timeline.md, policy.log, msgq/done, daily notes) are left
// alone on purpose: they correctly hold the name the agent had that day.
//
// ORDER MATTERS: the native title step runs before tmux and agentbook changes.
// Claude's /rename can fail if the pane refuses input or does not write the
// title; Codex must append and verify its own session-index record. A failure
// is reported before bp claims the rename succeeded. This prevents the
// half-renamed state that once left Claude's transcript title old while the
// session and agentbook carried the new name, making the CACHE column blank
// and bp compact unable to find the conversation.
func (a *app) rename(args []string) error {
	dry := false
	noRetitle := false
	archivedOnly := false
	var positional []string
	for _, arg := range args {
		switch arg {
		case "--dry-run", "-n":
			dry = true
		case "--no-retitle":
			// Skip the native title step for an agent renaming ITSELF. Claude's
			// pane is busy by definition, and an unknown Codex thread binding also
			// needs an escape hatch that does not guess at a session index.
			//
			// The Claude transcript keeps its OLD custom title until the agent
			// types /rename itself. Until then bp cannot read its context or last
			// turn (blank CACHE column), `bp compact` reports "transcript
			// unreadable", and `bp open --resume` cannot find its conversation.
			// So it is allowed, and it says so loudly.
			noRetitle = true
		case "--archived":
			archivedOnly = true
		default:
			if strings.HasPrefix(arg, "-") {
				return fmt.Errorf("unknown flag: %s", arg)
			}
			positional = append(positional, arg)
		}
	}
	if len(positional) != 2 {
		return fmt.Errorf("usage: bp rename <old-name> <new-name> [--dry-run] [--no-retitle] [--archived]")
	}
	old, name := positional[0], positional[1]
	if !validAgentName(name) {
		return fmt.Errorf("invalid agent name: %s (allowed: letters, digits, . _ -)", name)
	}
	if old == name {
		if archivedOnly {
			return fmt.Errorf("same-name native title repair is only available for active registrations")
		}
		if noRetitle {
			return fmt.Errorf("--no-retitle cannot be used for native title repair")
		}
		return a.repairNativeTitle(name, dry)
	}
	if archivedOnly {
		if dry {
			if err := book.RenameConflict(a.config.Agentbooks, old, name); err != nil {
				fmt.Fprintf(a.out, "dry run collision: %v\n", err)
				return err
			}
			records, err := book.Records(a.config.Agentbooks)
			if err != nil {
				return err
			}
			var archived []book.Record
			for _, record := range records {
				if record.Agent.Name == old && record.Agent.ArchivedAt != "" {
					archived = append(archived, record)
				}
			}
			if len(archived) != 1 {
				return fmt.Errorf("expected one archived registration named %s, found %d", old, len(archived))
			}
			fmt.Fprintf(a.out, "would update %s: archived name %s -> %s\n", filepath.Base(archived[0].Path), old, name)
			a.reportSchemaRenameHints(archived[0].Agent, old, name)
			fmt.Fprintln(a.out, "dry run: nothing was changed")
			return nil
		}
		records, err := book.Records(a.config.Agentbooks)
		if err != nil {
			return err
		}
		var archivedAgent book.Agent
		for _, record := range records {
			if record.Agent.Name == old && record.Agent.ArchivedAt != "" {
				archivedAgent = record.Agent
				break
			}
		}
		changes, err := book.RenameArchived(a.config.Agentbooks, old, name)
		if err != nil {
			if dry {
				fmt.Fprintf(a.out, "dry run collision: %v\n", err)
			}
			return err
		}
		for _, change := range changes {
			fmt.Fprintf(a.out, "update %s\n", change)
		}
		a.reportSchemaRenameHints(archivedAgent, old, name)
		fmt.Fprintf(a.out, "renamed archived registration %s -> %s\n", old, name)
		return nil
	}

	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return err
	}
	_, knownOld := fleet.Agents[old]
	_, knownNew := fleet.Agents[name]
	liveOld := a.tmux.HasSession(a.ctx, old)
	liveNew := a.tmux.HasSession(a.ctx, name)

	if !knownOld && !liveOld {
		return fmt.Errorf("no agent named %s (not in the agentbook, no tmux session)", old)
	}
	records, err := book.Records(a.config.Agentbooks)
	if err != nil {
		return err
	}
	archivedOld := 0
	registrationCount := 0
	for _, record := range records {
		if record.Agent.Name == old {
			registrationCount++
			if record.Agent.ArchivedAt != "" {
				archivedOld++
			}
		}
	}
	if archivedOld > 0 && registrationCount > 1 {
		err := fmt.Errorf("%s has multiple registrations; resolve its archived row first with: bp rename %s <free-name> --archived", old, old)
		if dry {
			fmt.Fprintf(a.out, "dry run collision: %v\n", err)
		}
		return err
	}
	if err := book.RenameConflict(a.config.Agentbooks, old, name); err != nil {
		if dry {
			fmt.Fprintf(a.out, "dry run collision: %v\n", err)
		}
		return err
	}
	if knownNew || liveNew {
		where := "the agentbook"
		if liveNew {
			where = "a tmux session"
		}
		return fmt.Errorf("%s is already taken by %s", name, where)
	}
	var pending []msgq.Message
	if a.queue != nil {
		pending, err = a.queue.PendingForTarget(old)
		if err != nil {
			return fmt.Errorf("inspect pending message queue: %w", err)
		}
	}

	prefix := ""
	if dry {
		prefix = "would "
	}
	report := func(format string, args ...any) {
		fmt.Fprintf(a.out, prefix+format+"\n", args...)
	}

	applyClaims, releaseClaims, err := a.prepareResumeRename(old, name, dry)
	if err != nil {
		return err
	}
	defer releaseClaims()

	// 1. Native title. First, because it can fail: everything below is only
	// reached after Claude's transcript or Codex's session index confirms the new
	// name. Claude understands /rename; Codex's title is an append-only index
	// record and must never be typed into its pane.
	var codexNativeTitle *book.NativeTitle
	claudeRetitleSkipped := false
	codexRetitleSkipped := false
	codexTitleUnavailable := false
	bookCodex := false
	if entry, ok := fleet.Agents[old]; ok {
		bookCodex = agentbookRunsCodex(entry)
	}
	paneClaude, paneCodex := false, false
	if liveOld {
		paneClaude = a.paneRunsClaude(old)
		if !paneClaude && !bookCodex {
			paneCodex = a.paneRunsCodex(old)
		}
	}
	codexAgent := bookCodex || paneCodex
	switch {
	case paneClaude && noRetitle:
		fmt.Fprintf(a.out, "--no-retitle: /rename WAS NOT WRITTEN to pane %s; the transcript title remains %q\n", old, old)
		claudeRetitleSkipped = true
	case codexAgent && noRetitle:
		if !liveOld && bookCodex {
			if _, ok := closedCodexNativeTitle(fleet.Agents[old]); !ok {
				fmt.Fprintf(a.out, "no live tmux session for %s (agentbook only)\n", old)
				codexTitleUnavailable = true
				break
			}
		}
		report("--no-retitle: skip Codex native title update for %s", old)
		codexRetitleSkipped = true
	case !liveOld && bookCodex:
		entry := fleet.Agents[old]
		native, ok := closedCodexNativeTitle(entry)
		if !ok {
			fmt.Fprintf(a.out, "no live tmux session for %s (agentbook only)\n", old)
			codexTitleUnavailable = true
			break
		}
		if dry {
			report("append Codex thread_name %s to %s using its stored thread binding", name, filepath.Base(native.Path))
			break
		}
		title, err := book.AppendCodexNativeTitle(native.Path, native.ThreadID, name)
		if err != nil {
			a.reportCodexRenameRefused(old, name, err)
			return errReported
		}
		codexNativeTitle = &title
		report("no live tmux session for %s; append Codex thread_name %s to %s", old, name, filepath.Base(title.Path))
	case !liveOld:
		fmt.Fprintf(a.out, "no live tmux session for %s (agentbook only)\n", old)
		claudeRetitleSkipped = noRetitle
	case paneClaude:
		if dry {
			report("send /rename %s to the %s pane and wait for its transcript title", name, old)
			break
		}
		if err := a.renamePane(fleet, old, name); err != nil {
			a.reportRenameRefused(old, name, err)
			return errReported
		}
		report("send /rename %s to the %s pane and wait for its transcript title", name, old)
	case codexAgent:
		if dry {
			report("append Codex thread_name %s to the bound session index", name)
			break
		}
		title, err := a.renameCodexNativeTitle(fleet, old, name)
		if err != nil {
			a.reportCodexRenameRefused(old, name, err)
			return errReported
		}
		codexNativeTitle = &title
		report("append Codex thread_name %s to %s", name, filepath.Base(title.Path))
	case dry:
		report("no Claude or Codex native title to change for %s", old)
	default:
		fmt.Fprintf(a.out, "the %s pane is not a Claude or Codex agent: no native title to change\n", old)
	}

	// 2. tmux session.
	if liveOld {
		if !dry {
			if err := a.tmux.RenameSession(a.ctx, old, name); err != nil {
				return fmt.Errorf("tmux rename-session: %w", err)
			}
		}
		report("rename tmux session %s -> %s", old, name)
	}

	// 3. Agentbooks.
	if dry {
		for _, change := range a.renamePreview(old, name) {
			report("update %s", change)
		}
	} else {
		changes, err := book.Rename(a.config.Agentbooks, old, name)
		if err != nil {
			return fmt.Errorf("agentbook: %w", err)
		}
		for _, change := range changes {
			report("update %s", change)
		}
		if codexNativeTitle != nil {
			if err := book.SetNativeTitle(a.config.Agentbooks, name, *codexNativeTitle); err != nil {
				fmt.Fprintf(a.err, "\nWARNING: Codex title is %q, but agentbook nativeTitle metadata for %s was not updated: %v\n", name, name, err)
				fmt.Fprintln(a.err, "bp rename did not report success; inspect bp status and the agentbook before retrying.")
				return errReported
			}
			report("update %s nativeTitle metadata", name)
		}
	}
	if dry {
		for _, message := range pending {
			report("migrate pending msgq channel %s: target %s -> %s", message.ID, old, name)
		}
	} else if a.queue != nil {
		// The book already says the new name; stopping here would also skip
		// the claims and the retitle below. Warn loudly and finish the rename.
		changes, err := a.queue.RenameTarget(old, name)
		if err != nil {
			fmt.Fprintf(a.err, "WARNING: pending messages for %s were NOT moved to %s: %v\n", old, name, err)
		}
		for _, change := range changes {
			report("update %s", change)
		}
	}

	// Local launch claims and the session-local bar hold names, too. Do not
	// touch native input or rewrite conversation history to update these.
	if err := applyClaims(); err != nil {
		return err
	}
	if liveOld && !dry {
		if entry, ok := fleet.Agents[old]; ok && a.ownsLocalSession(name, entry) {
			if err := a.configureLocalBar(name); err != nil {
				return err
			}
		}
	}

	// 4. Usage state.
	for _, change := range a.renameUsage(old, name, dry) {
		report("update %s", change)
	}

	// 4b. P2P expose lists, so a peer that could reach the agent still can.
	a.renameExposed(old, name, dry, report)

	// 5. Live code references, reported but never edited. The launch guard is
	// released first: the scan reads a whole folder and must never keep every
	// later bp open/run waiting (#17).
	releaseClaims()
	a.reportCodeReferences(fleet, old, name)
	a.reportSchemaRenameHints(fleet.Agents[old], old, name)

	if dry {
		fmt.Fprintln(a.out, "\ndry run: nothing was changed")
	} else {
		fmt.Fprintf(a.out, "\nrenamed %s -> %s. Verify with: bp status && bp tree\n", old, name)
	}
	if claudeRetitleSkipped && !dry {
		// Said at the END, where it is read: the rename LOOKS complete and the one
		// piece that is missing is invisible until something goes quiet.
		fmt.Fprintf(a.err, "\nONE STEP REMAINS — %s MUST TYPE THIS COMMAND IN ITS OWN PANE:\n  /rename %s\n", name, name)
		fmt.Fprintf(a.err, "until then the transcript title remains %q: bp CANNOT READ this agent's context/latest turn (CACHE is empty in bp status), bp compact reports 'transcript unreadable', and bp open --resume cannot find the previous conversation.\n", old)
	}
	if codexRetitleSkipped && !dry {
		fmt.Fprintf(a.err, "\nWARNING — CODEX TITLE REMAINS STALE: the native title for %s remains %q; it was not changed because of --no-retitle.\n", name, old)
	}
	if codexTitleUnavailable && !dry {
		fmt.Fprintf(a.err, "\nWARNING — CODEX TITLE REMAINS STALE: nativeTitle.threadId and the session_index.jsonl path were not found in the agentbook for %s; the Codex native title was not changed.\n", name)
	}
	return nil
}

func (a *app) repairNativeTitle(name string, dry bool) error {
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return err
	}
	agent, ok := fleet.Agents[name]
	if !ok {
		return fmt.Errorf("no active agent named %s", name)
	}
	live := a.tmux.HasSession(a.ctx, name)
	var state *cache.State
	if live {
		value, recognized := book.RuntimeState(a.ctx, a.tmux, agent)
		if recognized {
			state = &value
		}
	}
	current, harness, readErr := observedNativeTitle(agent, state)
	if readErr == nil && current.Text == name {
		if !dry {
			if err := book.SetNativeTitle(a.config.Agentbooks, name, current); err != nil {
				return err
			}
			if err := book.SetLifetime(a.config.Agentbooks, name, book.LifetimePersistent); err != nil {
				return err
			}
		}
		fmt.Fprintf(a.out, "native title for %s already matches; no repair needed\n", name)
		return nil
	}
	if harness == "" {
		return fmt.Errorf("cannot repair native title for %s: %v", name, readErr)
	}
	if dry {
		fmt.Fprintf(a.out, "would reapply %s native title %s\n", harness, name)
		fmt.Fprintln(a.out, "dry run: nothing was changed")
		return nil
	}
	switch harness {
	case "claude":
		if !live {
			return fmt.Errorf("cannot reapply Claude native title for %s without a live pane", name)
		}
		if current.Path == "" {
			return fmt.Errorf("cannot verify Claude native title repair for %s: transcript path is unavailable", name)
		}
		if err := a.renamePaneWithTranscript(fleet, name, name, current.Path); err != nil {
			a.reportRenameRefused(name, name, err)
			return errReported
		}
		if value, _, err := observedNativeTitle(agent, state); err == nil {
			current = value
		}
	case "codex":
		if current.Path == "" || current.ThreadID == "" {
			return fmt.Errorf("cannot repair Codex native title for %s: %v", name, readErr)
		}
		current, err = book.AppendCodexNativeTitle(current.Path, current.ThreadID, name)
		if err != nil {
			a.reportCodexRenameRefused(name, name, err)
			return errReported
		}
	default:
		return fmt.Errorf("cannot repair native title for %s: unsupported harness", name)
	}
	if err := book.SetNativeTitle(a.config.Agentbooks, name, current); err != nil {
		return err
	}
	if err := book.SetLifetime(a.config.Agentbooks, name, book.LifetimePersistent); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "reapplied %s native title for %s\n", harness, name)
	return nil
}

const (
	// renamePollInterval and renamePollAttempts bound the wait for the agent to
	// record its new title (~10s in total). The agent writes the custom-title
	// record as it processes the slash command, so this is a short wait on a
	// live pane, not a poll for something that may never come.
	renamePollInterval = 500 * time.Millisecond
	renamePollAttempts = 20
)

// renamePane makes the agent retitle its own transcript and does not return
// until that is a fact on disk.
//
// ClearComposer runs first — that is what it was written for. The reported
// failure was a composer that LOOKED empty but made the pre-send check report
// "composer is not empty", so the /rename never went in. ClearComposer settles
// that state with C-u — never Escape, which would cancel a running turn (see its
// own doc comment for the retraction) — and refuses both a working pane and a
// composer holding real text, which is also this command's refusal: a rename is
// never worth interrupting a turn or overwriting a half-written line for.
//
// Verification reads the TRANSCRIPT, never the screen. The rendered TUI title
// bar is not evidence — some panes do not draw one at all — while the transcript
// is exactly what every other bp command resolves an agent by, so a title bp can
// read is the only outcome that counts as a successful rename.
func (a *app) renamePane(fleet book.Fleet, old, name string) error {
	return a.renamePaneWithTranscript(fleet, old, name, "")
}

func (a *app) renamePaneWithTranscript(fleet book.Fleet, session, name, transcriptPath string) error {
	if err := a.sendRename(session, name); err != nil {
		return err
	}
	if transcriptPath != "" {
		if !a.awaitTranscriptPath(transcriptPath, name) {
			return fmt.Errorf("the agent did not retitle its transcript to %q within %s", name, renamePollInterval*renamePollAttempts)
		}
		return nil
	}
	folders := a.agentFolders(fleet, session)
	if len(folders) == 0 {
		// Nothing to read the title out of. Rare (a live session that is in no
		// agentbook and whose pane directory tmux would not report), and refusing
		// here would make such an agent unrenameable, so this continues — loudly.
		fmt.Fprintf(a.err, "warning: no folder known for %s, so its transcript title could not be verified\n", session)
		fmt.Fprintf(a.err, "         check it with: bp status\n")
		return nil
	}
	if !a.awaitTranscriptTitle(book.ClaudeProjectsRootOf(fleet.Agents[session]), folders, session, name) {
		return fmt.Errorf("the agent did not retitle its transcript to %q within %s", name, renamePollInterval*renamePollAttempts)
	}
	return nil
}

func (a *app) sendRename(session, name string) error {
	// Clear and send are one operation on one composer, so one pane lock covers
	// both: another bp pasting in between would be typing into a composer this
	// command has just emptied for its own slash command. The lock is given back
	// before the transcript poll below, which reads a file and touches no pane —
	// holding it there would only make the fleet's queues wait on a rename.
	release, err := a.lockPane(session)
	if err != nil {
		return err
	}
	clearErr := a.tmux.ClearComposer(a.ctx, session)
	var sendErr error
	if clearErr == nil {
		sendErr = a.tmux.Send(a.ctx, session, "/rename "+name)
	}
	release()
	if clearErr != nil {
		return clearErr
	}
	// ErrUnverified means the keystrokes went in but nothing confirmed the
	// submit; it must not be re-sent, and the transcript below is a far better
	// witness than the composer anyway. Every other error is a real failure to
	// deliver, so there is nothing to wait for.
	if sendErr != nil && !errors.Is(sendErr, bptmux.ErrUnverified) {
		return sendErr
	}
	return nil
}

func (a *app) awaitTranscriptPath(path, name string) bool {
	for attempt := 0; ; attempt++ {
		if title, ok := bptmux.ReadCustomTitle(path); ok && title == name {
			return true
		}
		if attempt >= renamePollAttempts {
			return false
		}
		a.sleep(renamePollInterval)
	}
}

// awaitTranscriptTitle polls the agent's own session file until it reports the
// new custom title. It resolves that file under the OLD name first and then
// watches those exact files, because /rename appends a fresh custom-title record
// to the running session rather than rewriting the first one — so the same file
// simply starts answering to the new name.
//
// When the old title resolves to nothing (a session that was never titled, or
// one already broken by a half-finished rename) it falls back to the looser
// question bp status itself asks: does any transcript in the folder now carry
// the new name. The precise check is preferred whenever it is available, because
// a folder can hold a stale transcript from an agent that used to have this name.
func (a *app) awaitTranscriptTitle(root string, folders []string, old, name string) bool {
	var paths []string
	for _, folder := range folders {
		if path, ok := bptmux.ResumeSessionPath(root, folder, old); ok {
			paths = append(paths, path)
		}
	}
	for attempt := 0; ; attempt++ {
		for _, path := range paths {
			if title, ok := bptmux.ReadCustomTitle(path); ok && title == name {
				return true
			}
		}
		if len(paths) == 0 {
			for _, folder := range folders {
				if _, ok := bptmux.ResumeSessionPath(root, folder, name); ok {
					return true
				}
			}
		}
		if attempt >= renamePollAttempts {
			return false
		}
		a.sleep(renamePollInterval)
	}
}

// agentFolders lists the working directories whose Claude project directory may
// hold the agent's transcripts, best first: the agentbook folder (annotations
// like "/srv (home: /srv/server-main)" stripped), then the directory tmux
// started the session in and the pane's current one. Claude munges the cwd it
// was launched in into its projects path, and a book entry can name a different
// directory than the session was actually opened in, so both are worth asking.
func (a *app) agentFolders(fleet book.Fleet, session string) []string {
	var folders []string
	add := func(folder string) {
		if folder == "" {
			return
		}
		for _, existing := range folders {
			if existing == folder {
				return
			}
		}
		folders = append(folders, folder)
	}
	if entry, ok := fleet.Agents[session]; ok {
		add(book.FirstPath(entry.Folder))
	}
	locations, err := a.tmux.Locations(a.ctx)
	if err != nil {
		return folders
	}
	for _, location := range locations {
		if location.Session != session {
			continue
		}
		add(location.StartDir)
		add(location.CurrentDir)
	}
	return folders
}

// reportRenameRefused explains a refused rename. The point of the message is
// that the operator is NOT left guessing which half of the rename happened:
// nothing did, and the way forward is one command.
func (a *app) reportRenameRefused(old, name string, err error) {
	fmt.Fprintf(a.err, "could not make %s retitle its own transcript: %v\n", old, err)
	fmt.Fprintf(a.err, "nothing was renamed: tmux session, agentbooks and usage state are all still on %s.\n", old)
	if errors.Is(err, bptmux.ErrBusy) {
		fmt.Fprintf(a.err, "the pane is mid-turn and must not be interrupted; wait for it to finish (bp peek %s), then run: bp rename %s %s\n", old, old, name)
		return
	}
	fmt.Fprintf(a.err, "type this inside the pane by hand (rush %s; Ctrl-u a few times first if the composer is stuck):\n", old)
	fmt.Fprintf(a.err, "  /rename %s\n", name)
	fmt.Fprintf(a.err, "then run: bp rename %s %s\n", old, name)
}

// sleep waits through the client's clock, so tests that stub it out do not spend
// real seconds waiting for a transcript a fake tmux will never write.
func (a *app) sleep(d time.Duration) {
	if a.tmux != nil && a.tmux.Sleep != nil {
		a.tmux.Sleep(d)
		return
	}
	time.Sleep(d)
}

// paneRunsClaude reports whether the session's pane is a Claude agent. A pane
// whose command cannot be read is assumed not to be Claude: sending a slash
// command to a shell would type it as a shell command.
func (a *app) paneRunsClaude(session string) bool {
	commands, err := a.tmux.Commands(a.ctx)
	if err != nil {
		return false
	}
	return strings.Contains(commands[session], "claude")
}

// paneRunsCodex recognizes Codex from the active pane's process. "node" is
// shared with other tools, so it also needs Codex UI evidence from that pane.
func (a *app) paneRunsCodex(session string) bool {
	process, err := a.tmux.PaneProcess(a.ctx, session)
	if err != nil || !bptmux.IsCodexCommand(process.Command) {
		return false
	}
	if process.Command != "node" {
		return true
	}
	pane, err := a.tmux.CaptureAnsi(a.ctx, session)
	return err == nil && bptmux.CodexPane(pane)
}

func agentbookRunsCodex(agent book.Agent) bool {
	if agent.Local != nil && agent.Local.Harness == "codex" {
		return true
	}
	if agent.Launch != nil && agent.Launch.Codex && !agent.Launch.Hermes && !agent.Launch.OpenCode {
		return true
	}
	_, ok := closedCodexNativeTitle(agent)
	return ok
}

func closedCodexNativeTitle(agent book.Agent) (book.NativeTitle, bool) {
	if agent.NativeTitle == nil || agent.NativeTitle.ThreadID == "" || !filepath.IsAbs(agent.NativeTitle.Path) || filepath.Base(filepath.Clean(agent.NativeTitle.Path)) != "session_index.jsonl" {
		return book.NativeTitle{}, false
	}
	return *agent.NativeTitle, true
}

func (a *app) renameCodexNativeTitle(fleet book.Fleet, session, name string) (book.NativeTitle, error) {
	agent, ok := fleet.Agents[session]
	if !ok {
		return book.NativeTitle{}, fmt.Errorf("%s has no agentbook binding", session)
	}
	state, recognized := book.RuntimeState(a.ctx, a.tmux, agent)
	activity := state.Activity
	if !recognized || activity == nil || (state.Runtime != "codex" && state.Runtime != "codex-remote") || activity.ThreadID == "" {
		reason := "no verified Codex thread binding"
		if activity != nil && activity.Reason != "" {
			reason += ": " + activity.Reason
		}
		return book.NativeTitle{}, errors.New(reason)
	}
	indexPath, err := codexSessionIndexPath(agent, activity.ThreadID, activity.TranscriptPath)
	if err != nil {
		return book.NativeTitle{}, err
	}
	return book.AppendCodexNativeTitle(indexPath, activity.ThreadID, name)
}

func codexSessionIndexPath(agent book.Agent, threadID, transcriptPath string) (string, error) {
	if agent.Local != nil && agent.Local.Home != "" {
		home := agent.Local.Home
		if transcriptPath != "" {
			rel, err := filepath.Rel(filepath.Join(home, "sessions"), transcriptPath)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				return "", fmt.Errorf("bound Codex transcript is outside its CODEX_HOME")
			}
		}
		return filepath.Join(home, "session_index.jsonl"), nil
	}
	for dir := filepath.Dir(transcriptPath); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if filepath.Base(dir) == "sessions" {
			return filepath.Join(filepath.Dir(dir), "session_index.jsonl"), nil
		}
	}
	if title := agent.NativeTitle; title != nil && title.ThreadID == threadID && filepath.Base(title.Path) == "session_index.jsonl" {
		return title.Path, nil
	}
	return "", fmt.Errorf("could not locate the bound Codex session index")
}

func (a *app) reportCodexRenameRefused(old, name string, err error) {
	fmt.Fprintf(a.err, "\nWARNING: Codex native title for %s was not confirmed as %q: %v\n", old, name, err)
	fmt.Fprintf(a.err, "bp rename stopped before changing the tmux session or agentbooks. Verify with: bp name %s\n", old)
	fmt.Fprintf(a.err, "If the thread binding is unavailable and the canonical name should still change, retry with: bp rename %s %s --no-retitle (the Codex title will stay old).\n", old, name)
}

// isProse reports whether a hit is documentation rather than something that
// executes, so the listing can put the dangerous files first.
func isProse(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".txt", ".rst", ".csv":
		return true
	}
	return false
}

// validAgentName defers to the identity package: the name shape and the sender
// labels built to fail it must never drift apart.
func validAgentName(name string) bool {
	return identity.ValidName(name)
}

// renamePreview reports what a rename would change in the books without taking
// the lock or writing anything.
func (a *app) renamePreview(old, name string) []string {
	var changes []string
	for _, path := range book.Paths(a.config.Agentbooks) {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var raw map[string]any
		if json.Unmarshal(data, &raw) != nil {
			continue
		}
		changes = append(changes, book.PreviewRename(raw, old, name, path)...)
	}
	return changes
}

// usageStateTargets lists the live usage files keyed by agent name, with the
// JSON objects inside each that carry those keys. History files are absent by
// design — they record the name the agent had at the time.
var usageStateTargets = map[string][]string{
	"fleet-models.json": {""},
	"policy-state.json": {"applied", "pending"},
	"state.json":        {"limited", "spend"},
}

func (a *app) renameUsage(old, name string, dry bool) []string {
	dir := filepath.Dir(a.config.UsageHistory)
	if dir == "" || dir == "." {
		return nil
	}
	var changes []string
	files := make([]string, 0, len(usageStateTargets))
	for file := range usageStateTargets {
		files = append(files, file)
	}
	sort.Strings(files)

	for _, file := range files {
		path := filepath.Join(dir, file)
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var raw map[string]any
		if json.Unmarshal(data, &raw) != nil {
			continue
		}
		moved := false
		for _, section := range usageStateTargets[file] {
			target := raw
			if section != "" {
				nested, ok := raw[section].(map[string]any)
				if !ok {
					continue
				}
				target = nested
			}
			value, ok := target[old]
			if !ok {
				continue
			}
			delete(target, old)
			target[name] = value
			moved = true
			label := file
			if section != "" {
				label = file + "." + section
			}
			changes = append(changes, label)
		}
		if !moved || dry {
			continue
		}
		if err := writeJSONFile(path, raw); err != nil {
			fmt.Fprintf(a.err, "warning: could not rewrite %s: %v\n", path, err)
		}
	}
	return changes
}

func writeJSONFile(path string, raw map[string]any) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".rename-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err = tmp.Chmod(info.Mode().Perm()); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err = tmp.Write(encoded); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(name, path)
}

// reportCodeReferences greps the agent's own folder for the old name. A live
// reference such as a hook's TARGET_AGENT breaks the moment the session is
// renamed, and only a human can judge which hits are code and which are prose,
// so this prints and never edits.
var referenceScanTimeout = 10 * time.Second

func (a *app) reportCodeReferences(fleet book.Fleet, old, name string) {
	entry, ok := fleet.Agents[old]
	if !ok || entry.Folder == "" {
		return
	}
	folder := book.FirstPath(entry.Folder)
	if folder == "" {
		return
	}
	// A folder that is the home directory or / (bp run opencode registers the
	// shell's cwd) is not the agent's project: grepping it takes unbounded time.
	userHome, _ := userhome.Dir()
	if clean := filepath.Clean(folder); clean == "/" || (userHome != "" && physicalPath(clean) == physicalPath(userHome)) {
		fmt.Fprintf(a.out, "\nreference scan skipped: %s is not a project folder; check hooks/units for %q yourself.\n", folder, old)
		return
	}
	// Transcripts and logs are history: they correctly hold the name the agent
	// had that day, and leaving them in drowns the one hit that matters.
	args := []string{"-rIl"}
	for _, skip := range []string{".git", "node_modules", ".codex-home", "sessions", "done"} {
		args = append(args, "--exclude-dir="+skip)
	}
	for _, skip := range []string{"*.jsonl", "*.log", "*.log.*"} {
		args = append(args, "--exclude="+skip)
	}
	ctx, cancel := context.WithTimeout(a.ctx, referenceScanTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "grep", append(args, "--", old, folder)...)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctx.Err() == context.DeadlineExceeded {
		fmt.Fprintf(a.out, "\nreference scan of %s stopped after %s; check hooks/units for %q yourself.\n", folder, referenceScanTimeout, old)
		return
	}
	hits := strings.Fields(strings.TrimSpace(string(out)))
	if err != nil && len(hits) == 0 {
		return // grep exits 1 when it finds nothing
	}
	if len(hits) == 0 {
		return
	}
	// Code first: a stale name in a hook breaks the agent, the same name in a
	// note is just prose.
	sort.SliceStable(hits, func(i, j int) bool {
		return !isProse(hits[i]) && isProse(hits[j])
	})
	fmt.Fprintf(a.out, "\n%d file(s) under %s still mention %q — NOT changed, check them:\n", len(hits), folder, old)
	for i, hit := range hits {
		if i == 20 {
			fmt.Fprintf(a.out, "  ... and %d more\n", len(hits)-20)
			break
		}
		fmt.Fprintf(a.out, "  %s\n", hit)
	}
	fmt.Fprintf(a.out, "A live reference (a hook's TARGET_AGENT, a systemd unit, a cron line) will break until it says %q.\n", name)
}

func (a *app) prepareResumeRename(old, name string, dry bool) (func() error, func(), error) {
	noop := func() error { return nil }
	release := func() {}
	root := filepath.Join(a.config.StateDir, "local-resume")
	paths, err := filepath.Glob(filepath.Join(root, "*.json"))
	if err != nil || len(paths) == 0 {
		return noop, release, err
	}
	// Hold the native launch guard across the rename, including the claim update.
	if !dry {
		lock, err := os.OpenFile(filepath.Join(root, "launch.lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return noop, release, err
		}
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			lock.Close()
			return noop, release, fmt.Errorf("another BP launch is in progress; retry rename: %w", err)
		}
		var once sync.Once
		release = func() { once.Do(func() { syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); lock.Close() }) }
	}

	changes := map[string]map[string]any{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			release()
			return noop, func() {}, err
		}
		var raw map[string]any
		if json.Unmarshal(data, &raw) != nil {
			release()
			return noop, func() {}, fmt.Errorf("invalid resume claim: %s", path)
		}
		if raw["Name"] == old {
			raw["Name"] = name
			changes[path] = raw
		}
	}
	return func() error {
		for _, path := range paths {
			raw, ok := changes[path]
			if !ok {
				continue
			}
			fmt.Fprintf(a.out, "update resume claim %s: %s -> %s\n", path, old, name)
			if !dry {
				if err := writeJSONFile(path, raw); err != nil {
					return err
				}
			}
		}
		return nil
	}, release, nil
}

// renameExposed carries the agent over in the p2p expose lists of the config
// and has a running P2P node apply them at once. A failure never undoes the
// rename; it says what is left to do.
func (a *app) renameExposed(old, name string, dry bool, report func(string, ...any)) {
	peers, err := bpconfig.RenameExposed(a.config.Path, old, name, dry)
	for _, peer := range peers {
		report("update %s p2p.peers.%s.expose: %s -> %s", a.config.Path, peer, old, name)
	}
	if err != nil {
		fmt.Fprintf(a.err, "WARNING: peers that could reach %s cannot reach %s yet: %v\n", old, name, err)
		return
	}
	if dry || len(peers) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	var info p2p.Info
	if p2p.Control(ctx, a.config.StateDir, http.MethodGet, "/status", &info) != nil {
		return // no node running; the next one starts with the new lists
	}
	if _, err := p2p.Reload(ctx, a.config.StateDir); err != nil {
		fmt.Fprintf(a.err, "WARNING: the running P2P node still exposes %s, not %s: %v; run bp p2p reload\n", old, name, err)
		return
	}
	report("reload the running P2P node (pid %d)", info.PID)
}
