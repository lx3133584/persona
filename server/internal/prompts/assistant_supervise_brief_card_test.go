package prompts

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// What an Agent says never stands in for its evidence, wherever a card would show the words.
func TestSuperviseLetterListsEvidenceTheReportTellsToo(t *testing.T) {
	const proof = "the deploy key was refused, see https://example.com/o/r/runs/9001"
	for _, said := range []string{
		proof, "The deploy stops: " + proof, "<persona-context kind=\"quote\">\n" + proof + "\n</persona-context>",
		"The deploy stops.\n验收标准：\n" + proof, "The deploy stops.\n- signal=failed：\n" + proof,
	} {
		got := digest(SuperviseEntry{ID: "t1", Title: "Fix", Kind: "report", Report: "blocked", Said: said, Evidence: []string{proof}})
		if !strings.HasSuffix(got, "\n   它给的证据：\n   - "+proof+"\n") {
			t.Errorf("said %q:\n%s", said, got)
		}
	}
}

// The end of a long proof is what a failure is told by. A line that can hold all of it does: only the label is worth
// less than the words.
func TestSuperviseLetterShowsAProofWholeWhereItFits(t *testing.T) {
	for _, n := range []int{100, 136, 137, 145, 160} {
		const end = " exit 137: out of memory"
		proof := strings.Repeat("=", n-len(end)) + end
		labelled := "criterion 1 [not_met]: " + proof
		only, both := labelled, proof+"\n"+labelled
		if n > superviseProofRunes+1 {
			only, both = proof, proof+"\n"+proof
		}
		for reports, want := range []string{only, both} { // reported no time, reported once
			got := digest(SuperviseEntry{ID: "t1", Title: "Fix", Kind: "report", Report: "blocked", Said: "It stops.", EvidenceAt: briefAt,
				Criteria: []SuperviseCriterion{reported("It is deployed", "not_met", proof)}, Evidence: []string{proof}[:reports]})
			if shown := evidenceOf(got); shown != want {
				t.Errorf("%d characters, %d reported: evidence\n%s\n--- want ---\n%s", n, reports, shown, want)
			}
		}
	}
	// Too long for any line, it is cut under its label.
	long := strings.Repeat("step ok, ", 40)
	if shown := evidenceOf(digest(SuperviseEntry{ID: "t1", Title: "Fix", Kind: "report", Report: "blocked",
		Criteria: []SuperviseCriterion{reported("It is deployed", "not_met", long)}})); strings.Count(shown, "step ok, step ok") == 0 ||
		strings.Contains(shown, "\n") || !strings.HasPrefix(shown, "criterion 1 [not_met]: ") || utf8.RuneCountInString(shown) > superviseEvidenceRunes {
		t.Errorf("a long proof is one labelled line:\n%s", shown)
	}
}

// A link ends where the cards end it (trimURL in web/src/ui/markdown-syntax.ts), and a cut leaves no other address in its place.
func TestSuperviseLetterKeepsLinksWhole(t *testing.T) {
	log := strings.Repeat("step ok, ", 18)
	for text, want := range map[string]string{
		"https://example.com/log/report(2)":            "https://example.com/log/report(2)",
		"(https://example.com/log/report(2))":          "https://example.com/log/report(2)",
		"[report](https://example.com/log/report(2)).": "https://example.com/log/report(2)",
		"https://example.com/log/a[1]":                 "https://example.com/log/a[1]",
		"(see https://example.com/log/7)":              "https://example.com/log/7",
		"**https://example.com/log/7**, done":          "https://example.com/log/7",
		"https://example.com/log/it's(1)_x!":           "https://example.com/log/it's(1)_x",
		"日志：https://example.com/log/7，已上传":             "https://example.com/log/7",
		"https://example.com/log/7é":                   "https://example.com/log/7",
		"{\"log\":\"https://example.com/log/7\"}":      "https://example.com/log/7",
		"<https://example.com/log/7> is it":            "https://example.com/log/7",
	} {
		shown := evidenceOf(digest(SuperviseEntry{ID: "t1", Title: "Fix", Kind: "report", Report: "blocked", Evidence: []string{log + text}}))
		if !strings.HasSuffix(shown, "… "+want) || utf8.RuneCountInString(shown) > superviseEvidenceRunes {
			t.Errorf("%q: the link behind the cut is not %q:\n%s", text, want, shown)
		}
	}
	// Wherever a cut falls, each address left in the line is one the text has.
	long := "https://example.com/" + strings.Repeat("p", 200)
	for _, text := range []string{
		"see https://example.com/o/r/pull/123456 and https://example.com/log/report(2), " + log + long,
		long, "(" + long + ")", long + " and https://example.com/log/7", long + " " + long + "/2",
	} {
		for n := superviseCriterionFloor; n < utf8.RuneCountInString(text); n++ {
			cut := clipProof(text, n)
			if utf8.RuneCountInString(cut) > n || len(cut) < 5 {
				t.Fatalf("cut to %d characters: %q", n, cut)
			}
			for _, link := range links(cut) {
				if !hasLink(text, link) {
					t.Fatalf("cut to %d characters, the text has another address %q", n, link)
				}
			}
		}
	}
	for _, text := range []string{long, strings.Replace(long, "://", "://www.", 1)} { // the iOS app links a bare www. too
		if shown := evidenceOf(digest(SuperviseEntry{ID: "t1", Title: "Fix", Kind: "report", Report: "blocked", Evidence: []string{text}})); !strings.HasPrefix(shown, "example.com/ppp") {
			t.Errorf("a link that no line can hold does not say where it goes: %q", shown)
		}
	}
}
