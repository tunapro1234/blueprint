package tmux

import "testing"

// ExactText is the strict composer test for combined pastes: the whole text,
// character for character, in a complete view. ExactPaste keeps its leniency
// for single records; ExactText has none.
func TestExactTextHasNoLeniency(t *testing.T) {
	text := "[batch b1.2.abcdef: 2 messages delivered together] first synthetic note ✅ marks the end"
	exact := claudePane("❯ [batch b1.2.abcdef: 2 messages delivered together] first synthetic note ✅ marks the end")
	if !ExactText(exact, text) || !ExactPaste(exact, []string{text}) {
		t.Fatal("the exact text was not recognised")
	}
	// A lossy render after a wide glyph: lenient for a single record, never for
	// a combined paste.
	single := "single record synthetic note with a mark ✅ marks the end"
	if !ExactPaste(claudePane("❯ single record synthetic note with a mark ✅ marks the nd"), []string{single}) {
		t.Fatal("fixture: the single-record classifier should accept this render")
	}
	lossy := claudePane("❯ [batch b1.2.abcdef: 2 messages delivered together] first synthetic note ✅ marks the nd")
	if ExactText(lossy, text) {
		t.Fatal("ExactText accepted a lossy render")
	}
	// The classifier gives a combined paste no leniency either (the batch
	// guard); an older bp, without the guard, did.
	if ExactPaste(lossy, []string{text}) {
		t.Fatal("ExactPaste accepted a lossy render of a combined paste")
	}
	restore := WithoutBatchGuard()
	old := ExactPaste(lossy, []string{text})
	restore()
	if !old {
		t.Fatal("fixture: without the guard the classifier should accept this render")
	}
	// Another combined paste of the same shape: only the id differs.
	other := claudePane("❯ [batch b1.2.fedcba: 2 messages delivered together] first synthetic note ✅ marks the end")
	if ExactText(other, text) {
		t.Fatal("ExactText accepted another batch's text")
	}
	// A prefix of the text, or the text with more after it.
	if ExactText(claudePane("❯ [batch b1.2.abcdef: 2 messages delivered together] first synthetic"), text) ||
		ExactText(claudePane("❯ [batch b1.2.abcdef: 2 messages delivered together] first synthetic note ✅ marks the end and more"), text) {
		t.Fatal("ExactText accepted a related text")
	}
	if ExactText(claudePane("❯ [Pasted text #3 +2 lines]"), text) || ExactText(claudePane(emptyRow), text) || ExactText(claudePane(emptyRow), "") {
		t.Fatal("ExactText accepted a chip or an empty composer")
	}
}

// A combined paste is never completed or cleared by the single-record send
// path: whatever one of its members the composer contains, the classifier
// calls it foreign unless it is exactly one of the texts asked about.
func TestCombinedPasteIsForeignToTheSendPath(t *testing.T) {
	head := "[alpha] first synthetic note for the guard test"
	wide := "[alpha] first synthetic note ✅ for the guard test"
	// Batch ids of every shape msgq mints: plain head, a head with a
	// collision suffix, an idempotent (hex) head.
	for _, id := range []string{"b1.2.abcdef", "b123456789-1.2.abcdef", "b123456789-12.2.abcdef", "bp0a1b2c.2.abcdef"} {
		for _, mark := range []string{"[batch " + id + ": 2 messages delivered together]", "[message 2 of 2, batch " + id + "]"} {
			if !CombinedPasteMarked("x " + mark + " y") {
				t.Errorf("guard misses %q", mark)
			}
		}
		for kind, member := range map[string]string{"plain": head, "wide": wide} {
			name := kind + "/" + id
			combined := "[batch " + id + ": 2 messages delivered together] [message 1 of 2, batch " + id + "] " + member +
				" [message 2 of 2, batch " + id + "] [beta] second synthetic note for the guard test"
			pane := claudePane("❯ " + combined)
			texts := []string{member, "[beta] second synthetic note for the guard test"}
			if verdict, _ := PasteVerdict(pane, texts); verdict != "foreign" {
				t.Errorf("%s: verdict %q, want foreign", name, verdict)
			}
			if _, ours := StuckPaste(pane, texts); ours || ExactPaste(pane, texts) || DamagedPaste(pane, texts) {
				t.Errorf("%s: a member's text made the combined paste ours", name)
			}
			if _, ok := ClearOwned(pane, texts); ok {
				t.Errorf("%s: the clear would erase a combined paste", name)
			}
			// The whole combined text is still recognised exactly.
			if verdict, text := PasteVerdict(pane, []string{combined}); verdict != "exact" || text != combined {
				t.Errorf("%s: the exact combined text was not recognised: %q", name, verdict)
			}
			if !ComposerFilled(pane) {
				t.Errorf("%s: a filled composer read as empty", name)
			}
			// Without the guard (an older bp) a member's text makes it ours.
			restore := WithoutBatchGuard()
			verdict, _ := PasteVerdict(pane, texts)
			restore()
			if verdict == "foreign" {
				t.Errorf("%s: fixture: without the guard the classifier should claim it", name)
			}
		}
	}
	// Highlighted headers, every label shape a sender may have, header alone.
	for _, suffix := range []string{"; from whatsapp: message 2", "; from relay-agent: message 1, 3", "; from cron?:job.sh: message 2; from night shift: message 4, 5"} {
		for _, id := range []string{"b1.5.abcdef", "b123456789-1.5.abcdef"} {
			if header := "[batch " + id + ": 5 messages delivered together" + suffix + "]"; !CombinedPasteMarked(header) {
				t.Errorf("guard misses %q", header)
			}
		}
	}
	for _, text := range []string{
		"[batch b1.2.abcdef: 2 messages delivered together; from whatsapp]",
		"[batch b1.2.abcdef: 2 messages delivered together; from : message 2]",
		"[batch b1.2.abcdef: 2 messages delivered together; hello]",
		"[batch b1.2.abcdef: 2 messages delivered together; from whatsapp: message two]",
		"[batch b1.2.abcdef: 2 messages delivered together; from [x]: message 2]",
		"[batch b1.2.abcdef 2 messages]", "[message 1 of 2, batch q1.2.abcdef]", "[message 1 of 2, batch b1.2.abcde]"} {
		if CombinedPasteMarked(text) {
			t.Errorf("guard matched a malformed mark %q", text)
		}
	}
}

func TestComposerContains(t *testing.T) {
	text := "[whatsapp] first synthetic message about images"
	for _, c := range []struct {
		name string
		pane string
		want bool
	}{
		{"exact is not contains", claudePane("❯ " + text), false},
		{"followed by more", claudePane("❯ " + text + "[whatsapp] second synthetic message"), true},
		{"preceded by more", claudePane("❯ draft words " + text), true},
		{"other text only", claudePane("❯ something else entirely"), false},
		{"empty", claudePane("❯ "), false},
	} {
		if got := ComposerContains(c.pane, text); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
