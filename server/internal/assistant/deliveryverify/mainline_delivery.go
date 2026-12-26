package deliveryverify

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// MainlineCommits returns the commit links that stand in for a delivery PR under an explicit landed or verified
// contract: those this review's checks carry as artifacts, else those the task's criteria recorded. A link only names
// the commit; VerifyMainline proves where it is.
func MainlineCommits(mode assistantwire.CompletionMode, checks []assistantwire.ReviewCheck, recorded []db.TodoCriterion) []string {
	if mode != assistantwire.CompletionModeLanded && mode != assistantwire.CompletionModeVerified {
		return nil
	}
	var links []string
	add := func(artifacts []assistantwire.CriterionArtifact) {
		for _, a := range artifacts {
			if _, _, ok := repository.ParseCommitLink(a.URL); ok && a.Kind == assistantwire.CriterionArtifactKindURL && !slices.Contains(links, a.URL) {
				links = append(links, a.URL)
			}
		}
	}
	for _, c := range checks {
		add(c.Artifacts)
	}
	if len(links) == 0 {
		for _, c := range recorded {
			add(c.Artifacts)
		}
	}
	return links
}

// MainlineChanged reports whether an Agent, after the review at that relied on the commits in report, put a commit on
// one of the task's criteria that the review did not look for. The review then no longer covers the delivery.
func MainlineChanged(report *assistantwire.DeliveryVerification, at time.Time, criteria []db.TodoCriterion) bool {
	var found []string
	if report != nil {
		for _, c := range report.Checks {
			if c.Reason == commitOnDefaultBranch {
				found = append(found, c.Repository+"@"+c.FullSHA)
			}
		}
	}
	return len(found) > 0 && slices.ContainsFunc(criteria, func(c db.TodoCriterion) bool {
		return c.At != nil && c.At.After(at) && slices.ContainsFunc(c.Artifacts, func(a assistantwire.CriterionArtifact) bool {
			repo, sha, ok := repository.ParseCommitLink(a.URL)
			return ok && a.Kind == assistantwire.CriterionArtifactKindURL && !slices.Contains(found, repo+"@"+sha)
		})
	})
}

// VerifyMainlineDelivery accepts a task without a delivery PR under an explicit landed or verified contract when every
// commit it delivered is on the remote default branch, as the node behind run finds it in one of places, and, under a
// live gate, this review checked the running system. It returns what was observed.
func VerifyMainlineDelivery(ctx context.Context, run NodeCommand, places []proto.Session, taskID string, live bool, mode assistantwire.CompletionMode, checks []assistantwire.ReviewCheck, recorded []db.TodoCriterion) ([]assistantwire.DeliveryCheck, error) {
	links, err := mainlineDelivery(taskID, live, mode, checks, recorded)
	if err != nil {
		return nil, err
	}
	found, err := VerifyMainline(ctx, run, places, links, time.Now().UTC())
	if err != nil {
		return nil, fmt.Errorf("task %s is not accepted: %w", taskID, err)
	}
	return found, nil
}

// mainlineDelivery decides what a task without a delivery PR must still prove: the commits to find on the default
// branch, or why it cannot be accepted. A live gate also needs this review's own check of what runs after deployment.
func mainlineDelivery(taskID string, live bool, mode assistantwire.CompletionMode, checks []assistantwire.ReviewCheck, recorded []db.TodoCriterion) ([]string, error) {
	links := MainlineCommits(mode, checks, recorded)
	if len(links) == 0 {
		why := fmt.Sprintf("task %s requires a delivery PR for %s; bind the actual delivery and retry task_review", taskID, mode)
		if mode == assistantwire.CompletionModeLanded || mode == assistantwire.CompletionModeVerified {
			why += `. Work pushed straight to the default branch has no PR: put each commit's page address, with the full commit, in a check's artifacts (kind "url") and the node verifies it`
		}
		return nil, errors.New(why)
	}
	if live && !deploymentChecked(checks, links) {
		return nil, fmt.Errorf(`task %s is not accepted: %s needs the result of checking the running system as well as the commit. Check it after deployment and retry task_review with a met check that has evidence (what was run and what it showed) and an artifact of kind "deploy" (build: what now runs; head_oid, if given, is the delivered commit)`, taskID, mode)
	}
	return links, nil
}

// deploymentChecked reports whether a met check of this review records what was observed running. What the Agent
// reported is not enough, and neither is a deployment of some other commit.
func deploymentChecked(checks []assistantwire.ReviewCheck, links []string) bool {
	delivered := func(head string) bool {
		return head == "" || slices.ContainsFunc(links, func(link string) bool {
			_, sha, _ := repository.ParseCommitLink(link)
			return strings.EqualFold(sha, head)
		})
	}
	return slices.ContainsFunc(checks, func(c assistantwire.ReviewCheck) bool {
		return c.Met && strings.TrimSpace(c.Evidence) != "" && slices.ContainsFunc(c.Artifacts, func(a assistantwire.CriterionArtifact) bool {
			return a.Kind == assistantwire.CriterionArtifactKindDeploy && strings.TrimSpace(a.Build) != "" && delivered(a.HeadOid)
		})
	})
}

// CriterionTexts are the texts of a task's criteria, in order.
func CriterionTexts(criteria []db.TodoCriterion) []string {
	texts := make([]string, 0, len(criteria))
	for _, c := range criteria {
		texts = append(texts, c.Criterion)
	}
	return texts
}
