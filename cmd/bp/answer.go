package main

import (
	"errors"
	"fmt"

	"blueprint/internal/audit"
	"blueprint/internal/book"
	"blueprint/internal/identity"
	bptmux "blueprint/internal/tmux"
)

const answerUsage = "usage: bp answer <agent> [<option>]   # no option: show the selection; option: its number, label or the start of one label"

// answer reads the selection Claude Code shows at the bottom of an agent's
// pane (an account question, a confirmation, a settings notice) and, given an
// option, picks it. A selection stands where the composer would be, so no
// message reaches the agent until it is answered; typing keys into the pane
// by hand races the queue, which delivers the moment the selection closes.
// bp holds the pane lock from the first read until the selection is gone,
// checks the highlighted row before Enter, and only then lets the queue run.
func (a *app) answer(args []string) error {
	if len(args) < 1 || len(args) > 2 || args[0] == "-h" || args[0] == "--help" {
		return errors.New(answerUsage)
	}
	target := args[0]
	if a.tmux == nil || !a.tmux.HasSession(a.ctx, target) {
		return fmt.Errorf("%s has no pane on this machine", target)
	}
	if len(args) == 1 {
		pane, err := a.tmux.Capture(a.ctx, target)
		if err != nil {
			return err
		}
		choice, ok := bptmux.ParseClaudeModal(pane)
		if !ok {
			return fmt.Errorf("%s is not showing a selection bp can read; look with bp peek %s", target, target)
		}
		printChoice(a, target, choice)
		return nil
	}
	who := a.senderIdentity()
	if err := a.answerAuthority(who, target); err != nil {
		return err
	}
	release, err := a.lockPane(target)
	if err != nil {
		return fmt.Errorf("%s: a delivery holds the pane: %w", target, err)
	}
	choice, what, err := a.tmux.AnswerClaudeModal(a.ctx, target, args[1])
	release()
	if choice.Title == "" && len(choice.Options) == 0 && err == nil {
		return fmt.Errorf("%s is not showing a selection bp can read; look with bp peek %s", target, target)
	}
	if what != "" {
		event := audit.Event{Kind: "tmux.answer", Actor: who.Label, Target: target, Reason: what,
			Fields: map[string]string{"title": choice.Title}}
		if err != nil {
			event.Severity = audit.Warn
		}
		if auditErr := audit.Append(a.config.StateDir, event); auditErr != nil {
			fmt.Fprintf(a.err, "bp: could not record the answer in the audit log: %v\n", auditErr)
		}
	}
	if err != nil {
		printChoice(a, target, choice)
		return err
	}
	fmt.Fprintf(a.out, "%s: %q: %s\n", target, choice.Title, what)
	a.dispatchNow()
	return nil
}

func printChoice(a *app, target string, choice bptmux.ClaudeChoice) {
	title := choice.Title
	if title == "" {
		title = "(no title)"
	}
	fmt.Fprintf(a.out, "%s: %s\n", target, title)
	for i, label := range choice.Options {
		mark := " "
		if i == choice.Cursor {
			mark = ">"
		}
		fmt.Fprintf(a.out, "  %s %d. %s\n", mark, i+1, label)
	}
	if choice.Footer != "" {
		fmt.Fprintf(a.out, "  %s\n", choice.Footer)
	}
}

// answerAuthority lets the infrastructure identities (root, bp, the human
// channels) answer any agent's selection, and a verified agent answer the
// agents under it in the hierarchy.
func (a *app) answerAuthority(who identity.Identity, target string) error {
	if a.allowForceBusy(who) == nil {
		return nil
	}
	if who.Authoritative() && who.Label != "" {
		if fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks)); err == nil && fleet.IsDescendant(target, who.Label) {
			return nil
		}
	}
	return fmt.Errorf("only root/bp/wa or an agent above %s in the hierarchy may answer its selection (identity: %s, source: %s)", target, who.Label, who.Source)
}
