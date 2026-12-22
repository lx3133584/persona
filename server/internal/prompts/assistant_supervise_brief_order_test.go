package prompts

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Among equals the newest comes first, whichever signal brings it and wherever that one is in the letter.
func TestSuperviseLetterFillsUpFromTheNewest(t *testing.T) {
	entry := func(minute int, lines ...string) SuperviseEntry {
		return SuperviseEntry{ID: "t1", Title: "Fix", Kind: "report", Report: "progress", EvidenceAt: briefAt.Add(time.Duration(minute) * time.Minute), Evidence: lines}
	}
	got := evidenceOf(digest(entry(1, "one a", "one b"), entry(3, "three a", "three b"), entry(2, "two a", "two b")))
	if got != "+2 more\nthree a\nthree b\ntwo a\ntwo b" {
		t.Fatalf("evidence:\n%s", got)
	}
}

// Keeping links never costs more than the limit, whichever of them fit.
func TestClipProofStaysWithinItsLimit(t *testing.T) {
	const link = "https://example.com/o/r/actions/runs/9001"
	line := strings.Repeat("step ok, ", 11) + "https://example.com/o/r/pull/1 merged " + strings.Repeat(link+"/jobs/1 ", 9) + link + "/jobs/2"
	for n := superviseCriterionFloor; n <= 3*superviseEvidenceRunes; n++ {
		if cut := clipProof(line, n); utf8.RuneCountInString(cut) > n {
			t.Fatalf("%d characters, limit %d: %s", utf8.RuneCountInString(cut), n, cut)
		}
	}
}
