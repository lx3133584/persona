package deliveryverify

import (
	"slices"
	"strings"
	"testing"
	"time"

	wire "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

func TestMainlineDeliveryNeedsCommitAndRunningCheck(t *testing.T) {
	sha, other := strings.Repeat("47", 20), strings.Repeat("11", 20)
	const page = "https://git.example.test:8000/owner/notes/commit/"
	commit := wire.CriterionArtifact{Kind: wire.CriterionArtifactKindURL, URL: page + sha}
	running := wire.CriterionArtifact{Kind: wire.CriterionArtifactKindDeploy, Build: "bridge.service"}
	check := func(met bool, evidence string, artifacts ...wire.CriterionArtifact) []wire.ReviewCheck {
		return []wire.ReviewCheck{{Criterion: "Done", Met: met, Evidence: evidence, Artifacts: artifacts}}
	}
	deployed := func(head string) wire.CriterionArtifact { a := running; a.HeadOid = head; return a }
	recorded := []db.TodoCriterion{{Criterion: "Done", State: "met", Evidence: "active", Artifacts: []wire.CriterionArtifact{{Kind: commit.Kind, URL: page + other}, running}}}
	const needsPR, needsRun = "requires a delivery PR", "checking the running system"
	for _, tc := range []struct {
		name, refusal string
		live          bool
		mode          wire.CompletionMode
		checks        []wire.ReviewCheck
		recorded      []db.TodoCriterion
		want          []string
	}{
		{name: "landed with a commit", mode: wire.CompletionModeLanded, checks: check(true, "pushed", commit, commit), want: []string{page + sha}},
		{name: "landed with the Agent's recorded commit", mode: wire.CompletionModeLanded, checks: check(true, "pushed"), recorded: recorded, want: []string{page + other}},
		{name: "the review's commit replaces the recorded one", mode: wire.CompletionModeLanded, checks: check(true, "pushed", commit), recorded: recorded, want: []string{page + sha}},
		{name: "landed with nothing named", mode: wire.CompletionModeLanded, checks: check(true, "commit "+sha+" is on main"), refusal: needsPR},
		{name: "landed with a deployment only", mode: wire.CompletionModeLanded, checks: check(true, "active", running), refusal: needsPR},
		{name: "draft still needs a PR", mode: wire.CompletionModeDraft, checks: check(true, "pushed", commit), refusal: needsPR},
		{name: "ready still needs a PR", mode: wire.CompletionModeReady, checks: check(true, "pushed", commit), refusal: needsPR},
		{name: "verified with both", live: true, mode: wire.CompletionModeVerified, checks: check(true, "active on both", commit, running), want: []string{page + sha}},
		{name: "verified with the delivered commit deployed", live: true, mode: wire.CompletionModeVerified, checks: check(true, "active", commit, deployed(sha)), want: []string{page + sha}},
		{name: "verified with a commit only", live: true, mode: wire.CompletionModeVerified, checks: check(true, "pushed", commit), refusal: needsRun},
		{name: "verified with a deployment only", live: true, mode: wire.CompletionModeVerified, checks: check(true, "active", running), refusal: needsPR},
		{name: "verified on the Agent's word", live: true, mode: wire.CompletionModeVerified, checks: check(true, "ok", commit), recorded: recorded, refusal: needsRun},
		{name: "verified without what was seen", live: true, mode: wire.CompletionModeVerified, checks: check(true, " ", commit, running), refusal: needsRun},
		{name: "verified by an unmet check", live: true, mode: wire.CompletionModeVerified, checks: check(false, "failed", commit, running), refusal: needsRun},
		{name: "verified by another commit's deployment", live: true, mode: wire.CompletionModeVerified, checks: check(true, "active", commit, deployed(other)), refusal: needsRun},
		{name: "landed under a live setting", live: true, mode: wire.CompletionModeLanded, checks: check(true, "pushed", commit), refusal: needsRun},
	} {
		got, err := mainlineDelivery("task", tc.live, tc.mode, tc.checks, tc.recorded)
		if !slices.Equal(got, tc.want) || (err == nil) != (tc.refusal == "") || err != nil && !strings.Contains(err.Error(), tc.refusal) {
			t.Errorf("%s: %q, %v; want %q, refusal %q", tc.name, got, err, tc.want, tc.refusal)
		}
	}
}

// A review covers the commits its node check found. What the Agent names afterwards needs a new review.
func TestMainlineChanged(t *testing.T) {
	const repo = "https://git.example.test:8000/owner/notes"
	reviewed, other := strings.Repeat("47", 20), strings.Repeat("11", 20)
	at := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	later := at.Add(time.Minute)
	found := &wire.DeliveryVerification{Checks: []wire.DeliveryCheck{{Reason: commitOnDefaultBranch, Repository: repo, FullSHA: reviewed}}}
	pr := &wire.DeliveryVerification{Checks: []wire.DeliveryCheck{{Kind: wire.DeliveryCheckCommit, Reason: "merged", FullSHA: reviewed}}}
	row := func(at time.Time, sha string) []db.TodoCriterion {
		return []db.TodoCriterion{{Criterion: "Another"}, {Criterion: "Done", At: &at, Artifacts: []wire.CriterionArtifact{{Kind: wire.CriterionArtifactKindURL, URL: repo + "/commit/" + sha}}}}
	}
	for _, tc := range []struct {
		name     string
		report   *wire.DeliveryVerification
		criteria []db.TodoCriterion
		want     bool
	}{
		{"another commit since", found, row(later, other), true},
		{"the same commit reported again", found, row(later, reviewed), false},
		{"what the review itself recorded", found, row(at, other), false},
		{"nothing recorded", found, nil, false},
		{"a task with a pull request", pr, row(later, other), false},
		{"no evidence", nil, row(later, other), false},
	} {
		if got := MainlineChanged(tc.report, at, tc.criteria); got != tc.want {
			t.Errorf("%s: changed = %v, want %v", tc.name, got, tc.want)
		}
	}
}
