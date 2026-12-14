package book

import (
	"strings"
	"time"

	"blueprint/internal/cache"
	bptmux "blueprint/internal/tmux"
)

// AgyConversation also works after a clean exit. Never use the newest
// conversation in a directory, which might belong to another agent.
func AgyConversation(agent Agent) string {
	l := agent.Local
	if l == nil || l.Harness != "agy" {
		return ""
	}
	o, err := cache.ReadLocalObservation(l, l.PID)
	if err != nil || !sameFolder(o.CWD, l.CWD) || !sameFolder(l.CWD, FirstPath(agent.Folder)) {
		return ""
	}
	return o.SessionID
}

func agyRuntime(agent Agent, p bptmux.PaneProcess, pane string, a *cache.Activity) cache.State {
	s := cache.State{Runtime: "agy", LastHumanAge: -1}
	a.Source = "agy-status"
	if p.Command != "agy" {
		a.Reason = "Antigravity process changed"
		return s
	}
	if why := bptmux.AgyBlock(pane); why != "" {
		a.State, a.Reason = "blocked", why
		return s
	}
	l := agent.Local
	if l == nil || l.Harness != "agy" {
		a.Reason = "Antigravity observation unavailable"
		return s
	}
	o, err := cache.ReadLocalObservation(l, p.PID)
	if err != nil || !sameFolder(o.CWD, l.CWD) || !sameFolder(l.CWD, FirstPath(agent.Folder)) {
		a.Reason = "waiting for Antigravity conversation"
		return s
	}
	if o.Phase == "mismatch" || (agent.Launch != nil && (!agent.Launch.Agy || (agent.Launch.ResumeID != "" && !strings.EqualFold(agent.Launch.ResumeID, o.SessionID)))) {
		a.Reason = "Antigravity conversation differs from launch"
		return s
	}
	a.ThreadID, a.Binding, a.LastEventAt = o.SessionID, "agy-status", &o.ObservedAt
	s.Model, s.Effort, s.ThreadID, s.Window, s.ModelAt = o.Model, o.Effort, o.SessionID, o.Window, o.ObservedAt
	s.Age = max(0, time.Since(o.ObservedAt))
	if o.Context != nil {
		s.CtxTokens, s.Known = *o.Context, true
	}
	switch o.Phase {
	case "working":
		a.State = "working"
	case "idle":
		if !bptmux.AgyReady(pane) {
			a.Reason = "Antigravity composer unavailable"
			return s
		}
		if bptmux.Typing(pane) {
			a.State, a.Reason = "blocked", "Antigravity composer contains unsent input"
			return s
		}
		a.State = "idle"
	case "blocked":
		a.State, a.Reason = "blocked", "Antigravity is waiting for user input"
	default:
		a.Reason = "unknown Antigravity state"
	}
	return s
}
