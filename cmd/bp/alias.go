package main

import (
	"fmt"
	"strings"
	"time"

	"blueprint/internal/alias"
	"blueprint/internal/book"
	"blueprint/internal/identity"
)

const aliasUsage = `usage:
  bp alias                                 list transition aliases
  bp alias <old> <new> [--for 14d] [--reason TEXT]
                                           old name keeps reaching new (default 30d, at most 90d)
  bp alias rm <old>`

// defaultAliasLife is how long an alias lasts when --for is not given.
const defaultAliasLife = 30 * 24 * time.Hour

// aliasCommand manages transition names for renamed agents: bp msg <old> and
// BP_OWNER=<old> reach <new> while <old> is not an agent in the agentbook.
func (a *app) aliasCommand(args []string) error {
	now := time.Now()
	if len(args) == 0 {
		return a.listAliases(now)
	}
	switch args[0] {
	case "-h", "--help":
		fmt.Fprintln(a.out, aliasUsage)
		return nil
	case "list":
		if len(args) != 1 {
			return fmt.Errorf("%s", aliasUsage)
		}
		return a.listAliases(now)
	case "rm", "remove":
		if len(args) != 2 {
			return fmt.Errorf("%s", aliasUsage)
		}
		found, err := alias.Remove(a.config.StateDir, args[1])
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("no alias named %s", args[1])
		}
		fmt.Fprintf(a.out, "removed alias %s\n", args[1])
		return nil
	}
	var positional []string
	life, reason := defaultAliasLife, ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--for":
			if i+1 >= len(args) {
				return fmt.Errorf("--for requires a duration")
			}
			d, err := alias.ParseLife(args[i+1])
			if err != nil {
				return err
			}
			life = d
			i++
		case "--reason":
			if i+1 >= len(args) {
				return fmt.Errorf("--reason requires a text")
			}
			reason = args[i+1]
			i++
		default:
			if strings.HasPrefix(args[i], "-") {
				return fmt.Errorf("unknown alias option: %s\n%s", args[i], aliasUsage)
			}
			positional = append(positional, args[i])
		}
	}
	if len(positional) != 2 {
		return fmt.Errorf("%s", aliasUsage)
	}
	old, target := positional[0], positional[1]
	for _, name := range []string{old, target} {
		if !identity.ValidName(name) {
			return fmt.Errorf("%q is not an agent name", name)
		}
	}
	if old == target {
		return fmt.Errorf("an alias needs two different names")
	}
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return err
	}
	_, oldIsAgent := fleet.Agents[old]
	_, targetIsAgent := fleet.Agents[target]
	// Made before a rename (old is still the agent, new is free) or after it
	// (new is the agent, old is free): one of the two names must be an agent.
	if !oldIsAgent && !targetIsAgent {
		return fmt.Errorf("neither %s nor %s is an agent in the agentbook", old, target)
	}
	until := now.Add(life)
	if err := alias.Set(a.config.StateDir, alias.Alias{Old: old, New: target, Until: until, Created: now, Reason: reason}, now); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "alias %s -> %s until %s\n", old, target, until.Local().Format("2006-01-02 15:04"))
	if oldIsAgent {
		fmt.Fprintf(a.out, "note: %s is still an agent, so the alias waits: it applies once %s is renamed (bp rename %s %s)\n", old, old, old, target)
	}
	return nil
}

func (a *app) listAliases(now time.Time) error {
	list, err := alias.Active(a.config.StateDir, now)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Fprintln(a.out, "no aliases")
		return nil
	}
	for _, line := range aliasLines(list, now) {
		fmt.Fprintln(a.out, line)
	}
	return nil
}

func aliasLines(list []alias.Alias, now time.Time) []string {
	lines := make([]string, 0, len(list))
	for _, a := range list {
		line := fmt.Sprintf("%s -> %s until %s (%s left)", a.Old, a.New, a.Until.Local().Format("2006-01-02 15:04"), shortAge(a.Until.Sub(now)))
		if a.Reason != "" {
			line += "; " + a.Reason
		}
		lines = append(lines, line)
	}
	return lines
}

// renderAliases lists active aliases under bp status, so a transition is
// seen while it lasts.
func (a *app) renderAliases() {
	list, err := alias.Active(a.config.StateDir, time.Now())
	if err != nil || len(list) == 0 {
		return
	}
	fmt.Fprintln(a.out, "")
	for _, line := range aliasLines(list, time.Now()) {
		fmt.Fprintln(a.out, "alias: "+line)
	}
}

// aliasTarget returns the agent name stands for when name is not an agent in
// fleet but an active alias. A live agent's name is never taken over.
func (a *app) aliasTarget(fleet book.Fleet, name string) (string, bool) {
	if _, isAgent := fleet.Agents[name]; isAgent || a.config.StateDir == "" {
		return "", false
	}
	found, ok, err := alias.Resolve(a.config.StateDir, name, time.Now())
	if err != nil || !ok {
		return "", false
	}
	if _, isAgent := fleet.Agents[found.New]; !isAgent {
		return "", false
	}
	return found.New, true
}

// noteAlias tells a caller still using an old name which name to use; it
// lands in the unit's journal, where its owner will see it.
func (a *app) noteAlias(old, target, what string) {
	if a.err != nil {
		fmt.Fprintf(a.err, "note: %s %s is an alias of %s (transition); use %s\n", what, old, target, target)
	}
}
