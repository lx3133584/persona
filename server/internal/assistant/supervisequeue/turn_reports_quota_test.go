package supervisequeue

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/prompts"
)

// A turn's reports are told as one entry, but each line of evidence still counts as what its own report was: a blocker
// earlier in the turn does not lift the routine evidence after it over another signal's failure.
func TestJoinedReportsKeepWhatEachLineRestsOn(t *testing.T) {
	const refused, broken = "the deploy key was refused", "migration failed at step 7"
	at := time.Date(2026, 12, 22, 3, 0, 0, 0, time.UTC)
	entry := func(minute int, kind, report, session string, evidence ...string) prompts.SuperviseEntry {
		return prompts.SuperviseEntry{ID: "todo_a", Title: "Deploy", Kind: kind, Report: report, Session: session, EvidenceAt: at.Add(time.Duration(minute) * time.Minute), Evidence: evidence}
	}
	var routine []string
	for i := range 5 {
		routine = append(routine, fmt.Sprintf("routine check %d", i+1))
	}
	blocked, progress := entry(1, "report", "blocked", "s1", refused), entry(9, "report", "progress", "s1", routine...)
	failed := entry(5, "failed", "", "s2", broken)
	for name, list := range map[string][]prompts.SuperviseEntry{
		"the blocker first":  {blocked, progress, failed, entry(10, "review", "", "s1")},
		"the progress first": {progress, blocked, entry(10, "review", "", "s1"), failed},
		"the stop first":     {entry(10, "idle", "", "s1"), failed, progress, blocked},
	} {
		joined := JoinTurnReports(list)
		if len(joined) != 2 {
			t.Fatalf("%s: %d entries, want the turn and the failure", name, len(joined))
		}
		for _, grouped := range []bool{true, false} {
			got := prompts.RenderSupervise(prompts.Supervise{Entries: joined, PromptContextDedup: grouped})
			for _, want := range []string{"- " + refused, "- " + broken, "- routine check 1\n", "- routine check 2\n", "- +3 more"} {
				if strings.Count(got, want) != 1 {
					t.Errorf("%s (grouped %v): %q is not there once:\n%s", name, grouped, want, got)
				}
			}
			if strings.Contains(got, "- routine check 3") {
				t.Errorf("%s (grouped %v): more than the task's four lines:\n%s", name, grouped, got)
			}
		}
	}
}
