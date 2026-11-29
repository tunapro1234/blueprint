package book

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"blueprint/internal/msgq"
)

func TestCanBatchOnlyClaude(t *testing.T) {
	for binding, want := range map[string]bool{
		"claude:fixture-thread:1": true,
		"codex:fixture-thread:1":  false,
		"hermes:fixture-thread:1": false,
		"opencode:x:1":            false,
		"":                        false,
	} {
		if got := CanBatch("agent", binding); got != want {
			t.Errorf("CanBatch(%q)=%v, want %v", binding, got, want)
		}
	}
}

// The real Claude delivery witness (deliveredIn: 400-rune probe, JSON escaping,
// the CR spelling of pasted line breaks) run against a synthetic transcript
// whose one user record holds a combined paste. Every member must be found by
// its own text and by its place in the batch (msgq.MemberText), wherever it
// sits, however long it is, and whatever it needs escaped.
func TestDeliveryWitnessFindsEveryMemberOfACombinedPaste(t *testing.T) {
	long := "[alpha] long synthetic member " + strings.Repeat("with many repeated words ", 30) + "and a distinct tail"
	escaped := "[gamma] synthetic member with \"quotes\", a back\\slash, a\ttab, <angle> & ampersand, and ✅ ü"
	members := []string{
		"[beta] first synthetic member of the combined paste",
		long,
		"[delta] middle synthetic member\nspread over\nthree lines",
		escaped,
		"[epsilon] last synthetic member of the combined paste",
	}
	if len([]rune(long)) <= 400 {
		t.Fatal("fixture: the long member must exceed the probe")
	}
	id := "b123.5.abcdef"
	combined := msgq.CombinedText(id, "", members)
	queued := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	for _, form := range []string{"lf", "cr"} {
		t.Run(form, func(t *testing.T) {
			content := "<pasted_content>\n" + combined + "\n</pasted_content>"
			if form == "cr" {
				content = strings.ReplaceAll(content, "\n", "\r")
			}
			record := map[string]any{
				"type":      "user",
				"timestamp": queued.Add(2 * time.Second).Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": content},
			}
			var buf strings.Builder
			encoder := json.NewEncoder(&buf)
			encoder.SetEscapeHTML(false)
			if err := encoder.Encode(record); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "session.jsonl")
			if err := os.WriteFile(path, []byte(buf.String()), 0o644); err != nil {
				t.Fatal(err)
			}
			for i, member := range members {
				if !deliveredIn(path, member, queued) {
					t.Errorf("member %d not found by its own text", i+1)
				}
				if !deliveredIn(path, msgq.MemberText(id, i+1, len(members), member), queued) {
					t.Errorf("member %d not found by its place in the batch", i+1)
				}
				if deliveredIn(path, msgq.MemberText("b123.5.fedcba", i+1, len(members), member), queued) {
					t.Errorf("member %d found under another batch id", i+1)
				}
				if deliveredIn(path, member, queued.Add(10*time.Minute)) {
					t.Errorf("member %d found in a record older than its queue time", i+1)
				}
			}
			if deliveredIn(path, "[zeta] synthetic note that was never part of this paste", queued) {
				t.Error("a message outside the paste was found")
			}
		})
	}
}
