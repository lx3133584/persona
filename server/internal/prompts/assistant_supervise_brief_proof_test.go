package prompts

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// A link behind a proof is shown wherever a line can hold it.
func TestSuperviseLetterHidesNoLinkBehindItsCopy(t *testing.T) {
	run := func(n int) string { // a link of n characters
		return "https://example.com/o/r/" + strings.Repeat("a", n-24)
	}
	words := strings.TrimSpace(strings.Repeat("deploy refused, ", 9))
	letter := func(state, proof, said string, evidence ...string) string {
		return digest(SuperviseEntry{ID: "t1", Title: "Fix", Kind: "report", Report: "done", Said: said,
			Criteria: []SuperviseCriterion{reported("It is deployed", state, proof)}, Evidence: evidence})
	}

	// The criterion's label takes the room the link needs; the report's own line has it.
	for _, state := range []string{"not_met", "met"} {
		proof := words + " " + run(125)
		if got := letter(state, proof, "", proof); !hasLink(evidenceOf(got), run(125)) {
			t.Errorf("[%s] the line that can show the link was taken for a copy:\n%s", state, got)
		}
	}
	// No line can show it: both parts keep the words before it.
	proof := words + " " + run(170)
	if got := letter("not_met", proof, ""); strings.Count(got, "deploy refused, deploy refused") < 2 {
		t.Errorf("the words are gone with the link:\n%s", got)
	}
	// Both parts have room for it.
	proof = words + " " + run(60)
	if got := letter("not_met", proof, ""); strings.Count(got, run(60)) != 2 || !hasLink(evidenceOf(got), run(60)) {
		t.Errorf("the link is not in both parts:\n%s", got)
	}
	// Another link that only begins like this one does not show it.
	const pull = "merged in https://example.com/o/r/pull/1"
	if got := letter("pending", "", "It was "+pull+",2 today", pull); !strings.Contains(evidenceOf(got), pull) {
		t.Errorf("a longer link hid the evidence:\n%s", got)
	}
}

// The links a cut keeps stay in the order the text has them.
func TestSuperviseLetterKeepsLinksInTheirOrder(t *testing.T) {
	pull, job, log := "https://example.com/o/r/pull/1", "https://example.com/o/r/runs/9001", "https://example.com/l/7"
	fill := strings.Repeat("step ok, ", 9)
	for name, text := range map[string]string{
		"all behind the cut":      fill + fill + pull + " " + job + " " + log,
		"the cut goes through":    fill + pull + " merged, " + fill + job + " and " + log,
		"the first stays in line": pull + " merged, " + fill + fill + job + " and " + log,
		"two stay in line":        pull + " merged, " + job + " passed, " + fill + fill + log,
		"one told twice":          fill + pull + " " + fill + job + " " + pull + " " + log,
	} {
		shown := evidenceOf(digest(SuperviseEntry{ID: "t1", Title: "Fix", Kind: "report", Report: "done", Evidence: []string{text}}))
		if got := links(shown); !slices.Equal(got, []string{pull, job, log}) || utf8.RuneCountInString(shown) > superviseEvidenceRunes {
			t.Errorf("%s: links %q in\n%s", name, got, shown)
		}
	}
}
