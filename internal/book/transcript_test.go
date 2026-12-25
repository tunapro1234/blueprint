package book

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeTranscript lays out a Claude projects directory the way ResumeSessionPath
// expects it: <projectsRoot>/<munged cwd>/<session>.jsonl, titled with the agent
// name so it resolves to that agent.
func writeTranscript(t *testing.T, agent, folder string, records ...string) string {
	t.Helper()
	root := t.TempDir()
	munged := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		}
		return '-'
	}, folder)
	dir := filepath.Join(root, munged)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{fmt.Sprintf(`{"type":"custom-title","customTitle":%q,"sessionId":"sess-1"}`, agent)}
	lines = append(lines, records...)
	if err := os.WriteFile(filepath.Join(dir, "sess-1.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func userRecord(when time.Time, text string) string {
	return fmt.Sprintf(`{"type":"user","timestamp":%q,"message":{"role":"user","content":%q}}`,
		when.UTC().Format(time.RFC3339), text)
}

func TestTranscriptDeliveredFindsAnArrivedMessage(t *testing.T) {
	folder := "/srv/kavram-main"
	queued := time.Now().Add(-2 * time.Minute)
	message := "[server-main] roadmap review: finish the goal-system section today\nthere is a second line too"
	root := writeTranscript(t, "kavram-main", folder,
		userRecord(queued.Add(-time.Hour), "a much older unrelated message"),
		userRecord(queued.Add(30*time.Second), message),
	)
	if !TranscriptDelivered(root, folder, "kavram-main", message, queued) {
		t.Fatal("a message that reached the transcript was not found")
	}
	// A multi-line message is stored with escaped newlines: the probe must handle
	// that, which the case above proves. Now the negative side.
	if TranscriptDelivered(root, folder, "kavram-main", "[server-main] this message was never sent and is absent from the transcript", queued) {
		t.Fatal("a message that never arrived was reported as delivered")
	}
}

func TestTranscriptDeliveredIgnoresOlderCopies(t *testing.T) {
	// The same message really was sent before. A repeat must NOT be closed by its
	// own earlier copy, or the operator's second send is silently dropped.
	folder := "/srv/kavram-main"
	message := "[server-main] I am deliberately sending the same message again; the first was lost"
	queued := time.Now()
	root := writeTranscript(t, "kavram-main", folder, userRecord(queued.Add(-2*time.Hour), message))
	if TranscriptDelivered(root, folder, "kavram-main", message, queued) {
		t.Fatal("an older copy closed a freshly queued record")
	}
}

func TestTranscriptDeliveredMatchesPastedCarriageReturns(t *testing.T) {
	// The regression that made this witness useless in practice (q163159804,
	// 2026-08-15): a message pasted through tmux arrives in the transcript with
	// its line breaks stored as \r, not \n, so EVERY multi-line message failed to
	// match its own record and the queue kept pasting it again. The record below
	// is written exactly as the live transcript wrote it — CR where the message
	// has LF.
	folder := "/srv/server-main"
	queued := time.Now().Add(-time.Minute)
	message := "[lesson-main] one message was delivered three times; I wrote this.\n\nThis record contains \\r in the transcript."
	stored := strings.ReplaceAll(message, "\n", "\r")
	root := writeTranscript(t, "server-main", folder, userRecord(queued.Add(10*time.Second), stored))
	if !TranscriptDelivered(root, folder, "server-main", message, queued) {
		t.Fatal("a delivered multi-line message stored with \\r was not recognised")
	}
	// The \n form must keep matching: a message typed/queued without going through
	// a bracketed paste is still recorded with escaped newlines.
	newlines := writeTranscript(t, "server-main", folder, userRecord(queued.Add(10*time.Second), message))
	if !TranscriptDelivered(newlines, folder, "server-main", message, queued) {
		t.Fatal("the escaped-newline form stopped matching")
	}
	// The variant must not make the witness careless: an unrelated message is
	// still not found.
	if TranscriptDelivered(root, folder, "server-main", "a completely different message that does not and should not appear anywhere", queued) {
		t.Fatal("a message that never arrived was reported as delivered")
	}
}

func TestTranscriptDeliveredMatchesClaudeImageTransform(t *testing.T) {
	folder := "/srv/probot/egitim"
	queued := time.Now().Add(-time.Minute)
	message := "[probot-egitim] Kanıt dosyası: /srv/probot/lms/kanıt.png\nEk not: öğrenci ekranı tam görünüyor"
	transformed := "[probot-egitim] Kanıt dosyası:\nEk not: öğrenci ekranı tam görünüyor"
	if !TranscriptDelivered(writeTranscript(t, "probot-egitim", folder,
		userRecord(queued.Add(time.Second), transformed)), folder, "probot-egitim", message, queued) {
		t.Fatal("the Claude image-extracted text form was not witnessed")
	}
	withCarriageReturns := strings.ReplaceAll(transformed, "\n", "\r")
	if !TranscriptDelivered(writeTranscript(t, "probot-egitim", folder,
		userRecord(queued.Add(time.Second), withCarriageReturns)), folder, "probot-egitim", message, queued) {
		t.Fatal("the Claude image-extracted text with pasted carriage returns was not witnessed")
	}
}

func TestTranscriptDeliveredMatchesTrailingMentionSafeForm(t *testing.T) {
	// The queue pastes "... @pr " so Claude Code's mention picker stays closed;
	// Claude stores the submitted text without the trailing space (measured on
	// 2.1.330). Both the safe form and a legacy record's bare form must match.
	folder := "/srv/necati/gruplar/vbaipr"
	queued := time.Now().Add(-time.Minute)
	stored := "[server-whatsapp] [kopru] message for the group: [WA:VBAI/PR 26-27|Utku#ACBD] @pr"
	path := writeTranscript(t, "server-necati-vbaipr", folder, userRecord(queued.Add(time.Second), stored))
	for _, message := range []string{stored + " ", stored} {
		if !TranscriptDelivered(path, folder, "server-necati-vbaipr", message, queued) {
			t.Fatalf("%q was not witnessed", message)
		}
	}
}

func TestTranscriptDeliveredRefusesWhatItCannotProve(t *testing.T) {
	folder := "/srv/kavram-main"
	queued := time.Now().Add(-time.Minute)
	short := "/compact"
	root := writeTranscript(t, "kavram-main", folder,
		userRecord(queued.Add(time.Second), short),
		userRecord(queued.Add(time.Second), "records may also lack timestamps"),
	)
	if TranscriptDelivered(root, folder, "kavram-main", short, queued) {
		t.Fatal("a message too short to identify was reported as delivered")
	}
	// No folder, unknown agent, and a record without a timestamp all read as "not
	// found", which falls back to delivering rather than dropping.
	if TranscriptDelivered(root, "", "kavram-main", "a sufficiently long message appears here", queued) {
		t.Fatal("a missing folder was reported as delivered")
	}
	if TranscriptDelivered(root, folder, "other-agent", "a sufficiently long message appears here", queued) {
		t.Fatal("an unresolvable transcript was reported as delivered")
	}
	stampless := writeTranscript(t, "kavram-main", folder,
		`{"type":"user","message":{"role":"user","content":"a sufficiently long record without a timestamp"}}`)
	if TranscriptDelivered(stampless, folder, "kavram-main", "a sufficiently long record without a timestamp", queued) {
		t.Fatal("a record without a timestamp was accepted as proof")
	}
}

func TestRecentUserTextsReadsWhatTheAgentWasHanded(t *testing.T) {
	// The delivery-integrity view of a transcript: what arrived, and when. It must
	// return real deliveries only — a Task subagent's own prompts, the session-open
	// reminder, an interrupt marker and a tool result are not messages somebody sent
	// to this agent.
	folder := "/srv/probot/outreach"
	now := time.Now()
	root := writeTranscript(t, "probot-outreach", folder,
		userRecord(now.Add(-40*time.Hour), "[server-main] too old; outside the window"),
		userRecord(now.Add(-2*time.Hour), "[probot-business] BUSINESS → OUTREACH — first instruction"),
		`{"type":"user","isMeta":true,"timestamp":"`+now.UTC().Format(time.RFC3339)+`","message":{"role":"user","content":"<system-reminder> The user named this session"}}`,
		`{"type":"user","isSidechain":true,"timestamp":"`+now.UTC().Format(time.RFC3339)+`","message":{"role":"user","content":"subagent's own prompt"}}`,
		`{"type":"user","timestamp":"`+now.UTC().Format(time.RFC3339)+`","message":{"role":"user","content":"[Request interrupted by user]"}}`,
		`{"type":"user","timestamp":"`+now.UTC().Format(time.RFC3339)+`","message":{"role":"user","content":[{"type":"tool_result","content":"grep output"}]}}`,
		`{"type":"assistant","timestamp":"`+now.UTC().Format(time.RFC3339)+`","message":{"role":"assistant","stop_reason":"end_turn","content":"answer"}}`,
		userRecord(now.Add(-time.Minute), "[server-main] second instruction"),
	)
	records := RecentUserTexts(root, folder, "probot-outreach", now.Add(-24*time.Hour))
	if len(records) != 2 {
		t.Fatalf("read %d deliveries, want 2: %+v", len(records), records)
	}
	if records[0].Text != "[probot-business] BUSINESS → OUTREACH — first instruction" || records[1].Text != "[server-main] second instruction" {
		t.Fatalf("records=%+v", records)
	}
	if !records[0].Timestamp.Before(records[1].Timestamp) {
		t.Fatalf("records are not oldest first: %+v", records)
	}
	// Nothing resolvable (a Codex pane has no transcript at all) reads as nothing,
	// never as an error the caller has to handle.
	if got := RecentUserTexts(root, "", "probot-outreach", now.Add(-24*time.Hour)); got != nil {
		t.Fatalf("an unresolvable agent returned %+v", got)
	}
}

// The codex witness, against the shape a live rollout actually writes:
// {"timestamp":…,"type":"response_item","payload":{"type":"message","role":
// "user","content":[{"type":"input_text","text":…}]}}. Measured on
// probot-out-codex, 2026-08-25.
func TestCodexDeliveredReadsRollout(t *testing.T) {
	home := t.TempDir()
	folder := "/srv/probot/out-codex"
	day := filepath.Join(home, "sessions", "2026", "08", "25")
	if err := os.MkdirAll(day, 0o755); err != nil {
		t.Fatal(err)
	}
	message := "[blueprint] bp: INCIDENT bp-msg-enter-2026-08-25 — urgent first part; resend your message."
	sent := time.Now().Add(-10 * time.Minute)
	lines := []string{
		`{"timestamp":"` + sent.Add(-time.Hour).UTC().Format(time.RFC3339Nano) + `","type":"session_meta","payload":{"cwd":"` + folder + `"}}`,
		`{"timestamp":"` + sent.Add(time.Minute).UTC().Format(time.RFC3339Nano) + `","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":` + jsonString(message) + `}]}}`,
	}
	if err := os.WriteFile(filepath.Join(day, "rollout-2026-08-25T07-18-01-abc.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if !CodexTranscriptExists(home, folder) {
		t.Fatal("a codex agent with a rollout was reported as having no record to wait for")
	}
	if !CodexDelivered(home, folder, message, sent) {
		t.Fatal("a message present in the rollout was not witnessed")
	}
	// A record written BEFORE the message was queued cannot settle it: that is
	// what keeps a deliberate re-send from finding its own earlier copy. The
	// margin clears transcriptClockSkew, which is deliberately tolerant.
	if CodexDelivered(home, folder, message, sent.Add(5*time.Minute)) {
		t.Fatal("an older rollout record settled a newer send")
	}
	if CodexDelivered(home, folder, "a completely different message, made long enough", sent) {
		t.Fatal("a message that never arrived was witnessed")
	}
	// Another agent's folder must not borrow this rollout.
	if CodexDelivered(home, "/srv/probot/egitim-cx", message, sent) {
		t.Fatal("the witness read a rollout belonging to a different folder")
	}
}

func jsonString(s string) string {
	data, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func TestCodexWitnessRejectsQuotedAndTruncatedMessages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	msg := "[bp] " + strings.Repeat("important instruction ", 30)
	now := time.Now()
	write := func(role, text string) {
		row := map[string]any{"type": "response_item", "timestamp": now.Format(time.RFC3339Nano), "payload": map[string]any{"type": "message", "role": role, "content": []any{map[string]string{"type": "input_text", "text": text}}}}
		data, _ := json.Marshal(row)
		if err := os.WriteFile(path, append(data, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ role, text string }{{"assistant", msg}, {"user", msg[:420]}, {"tool", msg}} {
		write(tc.role, tc.text)
		if codexDeliveredIn(path, msg, now) {
			t.Fatalf("false witness for %s / %d chars", tc.role, len(tc.text))
		}
	}
	write("user", msg)
	if !codexDeliveredIn(path, msg, now) {
		t.Fatal("full inbound message not witnessed")
	}
}

func TestAgyWitnessReadsUserInputAndRejectsModelQuotes(t *testing.T) {
	dir := t.TempDir()
	full := filepath.Join(dir, "transcript_full.jsonl")
	msg := "[server-main] please inspect server-necati-agy composer delivery\nsecond line of the note"
	now := time.Now().UTC()
	write := func(path string, rows ...map[string]any) {
		var lines []string
		for _, row := range rows {
			data, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			lines = append(lines, string(data))
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	wrapped := "<USER_REQUEST>\n" + msg + "\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-25T13:00:00+03:00.\n</ADDITIONAL_METADATA>"
	// Model response, tool output, truncated text, or older copy must never witness delivery.
	write(full,
		map[string]any{"step_index": 0, "source": "MODEL", "type": "PLANNER_RESPONSE", "created_at": now.Format(time.RFC3339), "content": wrapped},
		map[string]any{"step_index": 1, "source": "MODEL", "type": "GENERIC", "created_at": now.Format(time.RFC3339), "content": wrapped},
		map[string]any{"step_index": 2, "source": "USER_EXPLICIT", "type": "USER_INPUT", "created_at": now.Add(-10 * time.Minute).Format(time.RFC3339), "content": wrapped},
		map[string]any{"step_index": 3, "source": "USER_EXPLICIT", "type": "USER_INPUT", "created_at": now.Format(time.RFC3339), "content": "<USER_REQUEST>\n" + msg[:30] + "\n</USER_REQUEST>"},
	)
	if agyDeliveredIn(full, msg, now) {
		t.Fatal("false witness for model/old/truncated agy records")
	}
	// Real explicit USER_INPUT after since witnesses delivery (including trailing space from NeutralizeTrailingMention).
	write(full,
		map[string]any{"step_index": 4, "source": "USER_EXPLICIT", "type": "USER_INPUT", "created_at": now.Add(5 * time.Second).Format(time.RFC3339), "content": wrapped},
	)
	if !agyDeliveredIn(full, msg, now) || !agyDeliveredIn(full, msg+" ", now) {
		t.Fatal("real agy USER_INPUT was not witnessed")
	}
	// Fallback to sibling transcript.jsonl when transcript_full.jsonl is absent.
	compactDir := t.TempDir()
	missingFull := filepath.Join(compactDir, "transcript_full.jsonl")
	compact := filepath.Join(compactDir, "transcript.jsonl")
	write(compact,
		map[string]any{"step_index": 0, "source": "USER_EXPLICIT", "type": "USER_INPUT", "created_at": now.Add(5 * time.Second).Format(time.RFC3339), "content": wrapped},
	)
	if !agyDeliveredIn(missingFull, msg, now) {
		t.Fatal("fallback to agy transcript.jsonl failed")
	}
}
