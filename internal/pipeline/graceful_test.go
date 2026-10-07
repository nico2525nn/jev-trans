package pipeline_test

import (
	"strings"
	"testing"

	"github.com/nico2525nn/jev-trans/internal/lang"
	"github.com/nico2525nn/jev-trans/internal/pipeline"
)

// TestUnknownWordDoesNotVoidTheSentence is the graceful-degradation contract:
// one unknown word must not void the sentence. 雀 and 銀糸 are in neither
// dictionary, so the planner has no English surface for either argument; the
// sentence must still come out, carrying the source surfaces in brackets,
// graded LOSSY rather than EXACT.
//
// The EXACT variant of this bug is what the uncommitted diff fixes: both gap
// fillers re-parsed to the same inner surface on both sides, the identity keys
// agreed by construction, and a sentence that translated nothing reported
// EXACT with zero loss. The regression pins all three observable halves: the
// sentence survives, the gaps are marked, and the status says LOSSY.
func TestUnknownWordDoesNotVoidTheSentence(t *testing.T) {
	for _, text := range []string{
		"雀が銀糸を食べた。",
		"雀が来た。",
		"太郎が銀糸に本を渡した。",
	} {
		resp := translate(t, text, lang.JA, lang.EN, "auto")
		sel := resp.Result.Selected
		if sel == nil {
			t.Fatalf("%q: no candidate selected; want a bracketed partial translation", text)
		}
		if !strings.Contains(sel.Text, "[") || !strings.Contains(sel.Text, "]") {
			t.Errorf("%q: selected %q carries no bracketed gap; want the unknown surface carried", text, sel.Text)
		}
		if sel.Status != pipeline.StatusLossy {
			t.Errorf("%q: status = %s, want %s (a carried gap is open debt, never EXACT)",
				text, sel.Status, pipeline.StatusLossy)
		}
		if got := sel.Loss.Get("referential"); got <= 0 {
			t.Errorf("%q: referential loss = %v, want > 0 (the open gap must be charged)", text, got)
		}
		found := false
		for _, d := range sel.Diffs {
			if strings.Contains(d.Detail, "untranslated source surface") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%q: no diff names the untranslated surface; diffs = %+v", text, sel.Diffs)
		}
	}
}

// TestFullyKnownSentenceIsNotMarkedAsGap guards the other direction: the gap
// machinery must not fire when every word is known. 太郎/花子/本 are all in the
// dictionaries, so no bracket may appear and no gap diff may be charged.
func TestFullyKnownSentenceIsNotMarkedAsGap(t *testing.T) {
	resp := translate(t, "太郎が花子に本を渡した。", lang.JA, lang.EN, "auto")
	sel := resp.Result.Selected
	if sel == nil {
		t.Fatal("no candidate selected")
	}
	if strings.Contains(sel.Text, "[") {
		t.Errorf("fully known sentence carries a gap marker: %q", sel.Text)
	}
	for _, d := range sel.Diffs {
		if strings.Contains(d.Detail, "untranslated source surface") {
			t.Errorf("fully known sentence charged a gap diff: %+v", d)
		}
	}
}
