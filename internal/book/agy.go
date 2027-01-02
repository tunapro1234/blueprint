package book

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"blueprint/internal/cache"
	bptmux "blueprint/internal/tmux"
	"blueprint/internal/userhome"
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

// agyTranscriptPath resolves the conversation's own transcript_full.jsonl
// (falling back to transcript.jsonl) under the launch home. Never guesses by
// cwd or modification time.
func agyTranscriptPath(agent Agent, sessionID string) string {
	if !threadUUID.MatchString(sessionID) {
		return ""
	}
	home := ""
	if agent.Local != nil && agent.Local.Home != "" {
		home = agent.Local.Home
	} else if agent.Launch == nil || agent.Launch.NativeAccount <= 1 {
		home, _ = userhome.Dir()
	}
	if home == "" || !filepath.IsAbs(home) {
		return ""
	}
	logs := filepath.Join(home, ".gemini", "antigravity-cli", "brain", strings.ToLower(sessionID), ".system_generated", "logs")
	full := filepath.Join(logs, "transcript_full.jsonl")
	if _, err := os.Stat(full); err == nil {
		return full
	}
	compact := filepath.Join(logs, "transcript.jsonl")
	if _, err := os.Stat(compact); err == nil {
		return compact
	}
	return full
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
	transcriptPath := agyTranscriptPath(agent, o.SessionID)
	a.ThreadID, a.Binding, a.TranscriptPath, a.LastEventAt = o.SessionID, "agy-status", transcriptPath, &o.ObservedAt
	s.Model, s.Effort, s.ThreadID, s.Path, s.Window, s.ModelAt = o.Model, o.Effort, o.SessionID, transcriptPath, o.Window, o.ObservedAt
	s.Age = max(0, time.Since(o.ObservedAt))
	if o.Context != nil {
		s.CtxTokens, s.Known = *o.Context, true
	}
	switch o.Phase {
	case "working":
		a.State = "working"
	case "idle":
		if !bptmux.AgyReady(pane) {
			if bptmux.AgyFeedbackSurvey(pane) {
				a.Reason = "Antigravity feedback survey is open"
			} else {
				a.Reason = "Antigravity composer unavailable"
			}
			return s
		}
		// Match Claude/Codex: an idle agent with unsent composer text still has
		// State="idle" (observedRuntimeState sets DeliveryBlocked=true via
		// bptmux.Typing), so verified hanging/torn-paste recovery and bp qclear
		// can inspect and resolve bp's own paste while fresh sends remain blocked.
		a.State = "idle"
	case "blocked":
		a.State, a.Reason = "blocked", "Antigravity is waiting for user input"
	default:
		a.Reason = "unknown Antigravity state"
	}
	return s
}
