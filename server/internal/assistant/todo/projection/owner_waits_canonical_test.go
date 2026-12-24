package projection

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/todo/state"
	"github.com/nwverse/persona/server/internal/assistant/todo/state/stateadapt"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// The stored execution of a to-do says running, idle or needs_review while its Agent asks, its turn broke off, its
// delivery waits for approval or its report asks for a look: nothing writes those onto it. The view still says Needs
// you, exactly as the rules for a row with no stored state do, and what is the supervisor's stays out.
func TestCanonicalRowThatWaitsOnTheOwnerIsInNeedsYou(t *testing.T) {
	now := testNow
	asked := now.Add(-10 * time.Minute)
	session := func(edit func(*proto.Session)) []proto.Session {
		s := proto.Session{MachineID: "m", SessionID: "s", Title: "Worker", Status: proto.StatusWorking, State: proto.StateWorking, StateSince: asked, UpdatedAt: asked}
		if edit != nil {
			edit(&s)
		}
		return []proto.Session{s}
	}
	asks := func(s *proto.Session) { s.Status, s.State = proto.StatusBlocked, proto.StateNeedsYou }
	broken := func(s *proto.Session) {
		s.Status, s.State, s.TurnError, s.TurnErrorKind = proto.StatusIdle, proto.StateIdle, "API Error: 503", proto.TurnErrorTransient
	}
	rests := func(s *proto.Session) { s.Status, s.State = proto.StatusIdle, proto.StateIdle }
	card := func(delegating bool) []proto.Interaction {
		return []proto.Interaction{{ID: "card", MachineID: "m", SessionID: "s", Kind: "permission", CreatedAt: asked, Delegating: delegating}}
	}
	review := &Supervision{Supervisor: "lead", State: reviewPending, UpdatedAt: asked}
	look := &Ask{Verdict: "The export button is live; please check it", AskedAt: asked}
	hold := &Delivery{State: "pr", At: asked, Owner: true, Gate: "Approve the release"}
	needs := assistantwire.TodoListSectionNeedsYou
	for _, tc := range []struct {
		name, execution string
		facts           Facts
		section         assistantwire.TodoListSection
		reason          assistantwire.TodoReason
	}{
		{"its Agent asks for permission", "running", Facts{Sessions: session(asks), Interactions: card(false)}, needs, assistantwire.TodoReasonAgentAsks},
		{"its supervisor still holds the card", "running", Facts{Sessions: session(asks), Interactions: card(true), Supervision: &Supervision{Supervisor: "lead"}},
			assistantwire.TodoListSectionWorking, assistantwire.TodoReasonAgentRunning},
		{"its turn broke off", "running", Facts{Sessions: session(broken)}, needs, assistantwire.TodoReasonInterrupted},
		{"its supervised turn broke off", "running", Facts{Sessions: session(broken), Supervision: &Supervision{Supervisor: "lead"}},
			assistantwire.TodoListSectionWorking, assistantwire.TodoReasonAgentRunning},
		{"its delivery waits for approval", "idle", Facts{Sessions: session(rests), Delivery: hold}, needs, assistantwire.TodoReasonOwnerDecides},
		{"its delivery waits for approval and it is under review", "needs_review", Facts{Sessions: session(rests), Delivery: hold, Supervision: review}, needs, assistantwire.TodoReasonOwnerDecides},
		{"its delivery waits for its supervisor", "needs_review", Facts{Sessions: session(rests), Delivery: &Delivery{State: "pr", At: asked}, Supervision: review},
			assistantwire.TodoListSectionWorking, assistantwire.TodoReasonPersonaWorking},
		{"its report asks for a look during review", "needs_review", Facts{Sessions: session(rests), Ask: look, Supervision: review}, needs, assistantwire.TodoReasonOwnerDecides},
		{"the look was put off", "needs_review", Facts{Sessions: session(rests), Ask: look, Supervision: review, DecisionLaterUntil: now.Add(time.Hour)},
			assistantwire.TodoListSectionWorking, assistantwire.TodoReasonPersonaWorking},
		{"its report says done during review", "needs_review", Facts{Sessions: session(rests), Ask: &Ask{Outcome: outcomeDone, Verdict: "Shipped", AskedAt: asked}, Supervision: review},
			assistantwire.TodoListSectionWorking, assistantwire.TodoReasonPersonaWorking},
		{"an answered decision is still on the row", "running", Facts{Sessions: session(nil), Ask: &Ask{Outcome: outcomeDecide, Verdict: "Choose", AskedAt: asked}},
			assistantwire.TodoListSectionWorking, assistantwire.TodoReasonAgentRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var completion state.LegacyCompletion
			var activity state.LegacyActivity
			snap, err := stateadapt.Restore(stateadapt.Record{Lifecycle: "open", ExecutionState: tc.execution}, completion, activity)
			if err != nil {
				t.Fatal(err)
			}
			display := stateadapt.DisplayOf(snap)
			f := tc.facts
			f.ID, f.Origin, f.CreatedAt, f.UpdatedAt = "t", "main", asked, asked
			f.Agents, f.Canonical = []Agent{{MachineID: "m", SessionID: "s", Title: "Worker"}}, &display
			got := place(&f, now)
			if got.Section != tc.section || got.Reason != tc.reason {
				t.Fatalf("view = %s/%s, want %s/%s", got.Section, got.Reason, tc.section, tc.reason)
			}
			if tc.section == needs && got.boardSection != "needs_you" {
				t.Fatalf("board section = %q", got.boardSection)
			}
			counts := Counts([]Facts{f}, []assistantwire.TodoSummary{got.TodoSummary})
			if want := map[bool]int{true: 1}[tc.section == needs]; counts.NeedsYou != want {
				t.Fatalf("needs_you = %d, want %d", counts.NeedsYou, want)
			}
		})
	}
}

// The leader reports and the Agents' snapshot read the facts without the stored state. To them a look asked for during
// review is not a wait on the owner, so three quiet hours are not told as a stall and wake nobody (taskStuck); what waited on
// the owner there still does.
func TestALookDuringReviewIsNoStallToReport(t *testing.T) {
	asked := testNow.Add(-3 * time.Hour)
	needs := assistantwire.TodoListSectionNeedsYou
	for _, tc := range []struct {
		name    string
		facts   Facts
		section assistantwire.TodoListSection
	}{
		{"a look beside the review", Facts{Supervision: &Supervision{Supervisor: "lead", State: reviewPending, UpdatedAt: asked},
			Ask: &Ask{Verdict: "Please check the export button", AskedAt: asked}}, assistantwire.TodoListSectionJustFinished},
		{"a delivery that waits for approval", Facts{Supervision: &Supervision{Supervisor: "lead", State: reviewPending, UpdatedAt: asked},
			Delivery: &Delivery{State: "pr", At: asked, Owner: true, Gate: "Approve the release"}}, needs},
		{"a review handed to the owner", Facts{Supervision: &Supervision{Supervisor: "lead", State: reviewNeedsUser, UpdatedAt: asked}}, needs},
		{"a decision", Facts{Ask: &Ask{Outcome: outcomeDecide, Verdict: "Choose", AskedAt: asked}}, needs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.facts
			f.ID, f.Origin, f.CreatedAt, f.UpdatedAt = "t", "main", asked, asked
			f.Agents = []Agent{{MachineID: "m", SessionID: "s", Title: "Worker"}}
			f.Sessions = []proto.Session{{MachineID: "m", SessionID: "s", Status: proto.StatusIdle, State: proto.StateIdle, StateSince: asked, UpdatedAt: asked}}
			if got := View(f, testNow); got.Section != tc.section {
				t.Fatalf("view = %s/%s, want %s", got.Section, got.Reason, tc.section)
			}
		})
	}
}
