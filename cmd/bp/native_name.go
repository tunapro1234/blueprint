package main

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"blueprint/internal/book"
	"blueprint/internal/cache"
	bptmux "blueprint/internal/tmux"
)

// nativeName uses an already-bound runtime, never title/cwd to discover a thread.
func (a *app) nativeName(agent book.Agent, state *cache.State) string {
	if state == nil || state.Activity == nil || state.Activity.ThreadID == "" || state.Activity.TranscriptPath == "" {
		return agent.Name
	}
	value, _, err := observedNativeTitle(agent, state)
	if err != nil {
		return agent.Name
	}
	return a.nativeNameWithValue(agent, value, nil)
}

func (a *app) nativeNameWithFleet(agent book.Agent, state *cache.State, fleet book.Fleet) string {
	if state == nil || state.Activity == nil || state.Activity.ThreadID == "" || state.Activity.TranscriptPath == "" {
		return agent.Name
	}
	value, _, err := observedNativeTitle(agent, state)
	if err != nil {
		return agent.Name
	}
	return a.nativeNameWithValue(agent, value, &fleet)
}

func (a *app) nativeNameWithValue(agent book.Agent, value book.NativeTitle, fleet *book.Fleet) string {
	if agent.NativeTitle == nil || agent.NativeTitle.ThreadID != value.ThreadID || agent.NativeTitle.Path != value.Path || agent.NativeTitle.Text != value.Text || value.Offset < agent.NativeTitle.Offset || value.Offset-agent.NativeTitle.Offset >= 512*1024 {
		_ = book.SetNativeTitle(a.config.Agentbooks, agent.Name, value)
	}
	if !validAgentName(value.Text) {
		return agent.Name
	}
	if fleet == nil {
		loaded, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
		if err != nil {
			return agent.Name
		}
		fleet = &loaded
	}
	if value.Text != agent.Name {
		if _, taken := fleet.Agents[value.Text]; taken || value.Text == fleet.Root || value.Text == "server-main" {
			return agent.Name
		}
		if agent.IsEphemeral() {
			_ = book.SetLifetime(a.config.Agentbooks, agent.Name, book.LifetimePersistent)
		}
	}
	return value.Text
}

// observedNativeTitle reads the native source without changing the agentbook.
// A live runtime binding is preferred; a stored binding keeps closed Codex
// repair and doctor diagnostics available.
func observedNativeTitle(agent book.Agent, state *cache.State) (book.NativeTitle, string, error) {
	if state != nil && state.Activity != nil && state.Activity.ThreadID != "" && state.Activity.TranscriptPath != "" {
		switch state.Runtime {
		case "claude":
			value, err := book.ReadNativeTitle(state.Activity.TranscriptPath, state.Activity.ThreadID, agent.NativeTitle)
			return value, "claude", err
		case "codex", "codex-remote":
			path, err := codexSessionIndexPath(agent, state.Activity.ThreadID, state.Activity.TranscriptPath)
			if err != nil {
				return book.NativeTitle{}, "codex", err
			}
			value, err := book.ReadCodexNativeTitle(path, state.Activity.ThreadID, agent.NativeTitle)
			return value, "codex", err
		}
	}
	if agent.NativeTitle == nil || agent.NativeTitle.Path == "" || agent.NativeTitle.ThreadID == "" {
		return book.NativeTitle{}, "", fmt.Errorf("no native title binding")
	}
	if filepath.Base(filepath.Clean(agent.NativeTitle.Path)) == "session_index.jsonl" {
		value, err := book.ReadCodexNativeTitle(agent.NativeTitle.Path, agent.NativeTitle.ThreadID, agent.NativeTitle)
		return value, "codex", err
	}
	value, err := book.ReadNativeTitle(agent.NativeTitle.Path, agent.NativeTitle.ThreadID, agent.NativeTitle)
	return value, "claude", err
}

func (a *app) liveName(name string) string {
	if a.tmux == nil {
		return name
	}
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return name
	}
	agent, ok := fleet.Agents[name]
	if !ok {
		return name
	}
	process, err := a.tmux.PaneProcess(a.ctx, name)
	if err != nil {
		return name
	}
	if agent.Local != nil {
		if agent.Local.Harness != "claude" && agent.Local.Harness != "codex" {
			return name
		}
	} else if process.Command != "claude" && !bptmux.IsCodexCommand(process.Command) {
		return name
	}
	state, _ := book.RuntimeState(a.ctx, a.tmux, agent)
	return a.liveNameWithState(agent, &state, fleet, process)
}

func (a *app) liveNameWithState(agent book.Agent, state *cache.State, fleet book.Fleet, process bptmux.PaneProcess) string {
	if a.tmux == nil {
		return agent.Name
	}
	if agent.Local != nil {
		if agent.Local.Harness != "claude" && agent.Local.Harness != "codex" {
			return agent.Name
		}
	} else if process.Command != "claude" && !bptmux.IsCodexCommand(process.Command) {
		return agent.Name
	}
	return a.nativeNameWithFleet(agent, state, fleet)
}

// Canonical names always win. A unique live title is a convenience address;
// resolve it before hierarchy and delivery gates, keeping the canonical identity.
func (a *app) resolveNativeTarget(name string) (string, error) {
	if err := book.RequireUnarchived(a.config.Agentbooks, name); err != nil {
		return "", err
	}
	if a.tmux != nil && a.hasSession(name) {
		return name, nil
	}
	fleet, err := book.LoadFleet(book.Paths(a.config.Agentbooks))
	if err != nil {
		return "", err
	}
	if _, ok := fleet.Agents[name]; ok {
		return name, nil
	}
	// A renamed agent's old name, kept for a transition (bp alias).
	if target, ok := a.aliasTarget(fleet, name); ok {
		a.noteAlias(name, target, "target")
		return target, nil
	}
	if a.tmux == nil {
		return name, nil
	}
	var matches []string
	for canonical := range fleet.Agents {
		if a.liveName(canonical) == name {
			matches = append(matches, canonical)
		}
	}
	if len(matches) > 1 {
		sort.Strings(matches)
		return "", fmt.Errorf("ambiguous agent title %q: %s; use the session name", name, strings.Join(matches, ", "))
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	return name, nil
}
