package projection

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/todo/state/stateadapt"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// entriesCase is what a tray case (spec/fixtures/entries) says of its to-dos: each as the list carries it, its view
// with it.
type entriesCase struct {
	Name  string `json:"name"`
	Input struct {
		Now   time.Time         `json:"now"`
		Todos []json.RawMessage `json:"todos"`
		listRead
		// ViewFrom is what the list was read from when that is older than the case's live sessions and cards.
		ViewFrom *listRead `json:"view_from"`
		// Stateless are the to-dos the manager keeps no state of: they are from before it did.
		Stateless []string `json:"stateless"`
	} `json:"input"`
}

type listRead struct {
	Sessions     []proto.Session     `json:"sessions"`
	Interactions []proto.Interaction `json:"interactions"`
}

func readEntriesCases(t *testing.T, file string) []entriesCase {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "spec", "fixtures", "entries", file))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []entriesCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Cases) == 0 {
		t.Fatalf("%s: %v, %d cases", file, err, len(doc.Cases))
	}
	return doc.Cases
}

// storedState is the state the manager keeps for a case's to-do: what its writers recorded, never what a live session
// says now. Linking an Agent records running, a report needs_review, a decision waiting_owner.
// waits: the row carries the wait the manager lists it with.
func storedState(t *testing.T, f *Facts, waits bool) *assistantwire.TodoDisplayState {
	t.Helper()
	seen := f.DoneAt != nil && f.SeenAt != nil && !f.SeenAt.Before(*f.DoneAt)
	supervision := ""
	if f.Supervision != nil {
		supervision = f.Supervision.State
	}
	completion := stateadapt.LegacyCompletion(f.DoneAt != nil, f.DoneBy, seen, f.StartError)
	activity := stateadapt.LegacyActivity(false, supervision, f.ID, "", "", "")
	r := stateadapt.Record{}
	canWait := false
	if f.DoneAt == nil && f.StartError == "" {
		r = stateadapt.Record{Lifecycle: "open", ExecutionState: "idle"}
		asked := f.UpdatedAt
		if f.Ask != nil {
			asked = f.Ask.AskedAt
		}
		switch {
		case supervision == reviewNeedsUser, f.Ask != nil && (f.Ask.Outcome == outcomeDecide || f.Ask.Outcome == outcomeCannot):
			r.ExecutionState, r.AskID, r.CanWait = "waiting_owner", DecisionAskID(asked), &canWait
		case supervision == reviewPending, supervision == reviewUserCheck:
			r.ExecutionState = "needs_review"
		case f.PlanID != "" && len(f.Agents) == 0 && supervision == "": // a started plan queues each task, one that waits too
			r.ExecutionState = "queued"
		case waits && len(f.ActiveBlockers) == 0, supervision == reviewParked:
			r.ExecutionState, r.WaitSource, r.WaitReference, r.Wake = "waiting_external", "legacy_supervision", f.ID, "manual"
		case len(activeRuns(f, f.UpdatedAt)) > 0:
			r.ExecutionState = "running"
		}
	}
	snapshot, err := stateadapt.Restore(r, completion, activity)
	if err != nil {
		t.Fatalf("%s: %v", f.ID, err)
	}
	display := stateadapt.DisplayOf(snapshot)
	return &display
}

// withoutBadPendingSince drops a pending_since that is no time: a client reads such a row as one with none, and the
// manager never holds one.
func withoutBadPendingSince(t *testing.T, raw json.RawMessage) json.RawMessage {
	t.Helper()
	var row map[string]any
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatal(err)
	}
	sup, _ := row["supervision"].(map[string]any)
	since, _ := sup["pending_since"].(string)
	if _, err := time.Parse(time.RFC3339, since); since == "" || err == nil {
		return raw
	}
	delete(sup, "pending_since")
	out, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// entriesViews are the views and waits the manager lists a case's to-dos with.
func entriesViews(t *testing.T, c entriesCase) ([]assistantwire.TodoSummary, []*assistantwire.TodoWait) {
	t.Helper()
	read := c.Input.listRead
	if c.Input.ViewFrom != nil {
		read = *c.Input.ViewFrom
	}
	list := make([]Facts, len(c.Input.Todos))
	for i, raw := range c.Input.Todos {
		raw = withoutBadPendingSince(t, raw)
		f := decodeFacts(t, raw, read.Sessions, nil)
		var row struct {
			Delivery *struct {
				Unblock string `json:"unblock"`
				State   string `json:"state"`
			} `json:"delivery"`
			DecisionLater *assistantwire.TodoDecisionLater `json:"decision_later"`
			Wait          *assistantwire.TodoWait          `json:"wait"`

			ActiveBlockers []assistantwire.TodoActiveBlocker `json:"active_blockers"`
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		f.ActiveBlockers = row.ActiveBlockers
		if d := row.Delivery; d != nil {
			f.Delivery.Owner = d.Unblock == "user" && (d.State == "pr" || d.State == "merged" || d.State == "off")
		}
		if l := row.DecisionLater; l != nil {
			f.DecisionLaterUntil = l.LaterUntil
		}
		f.Interactions = read.Interactions
		if !slices.Contains(c.Input.Stateless, f.ID) {
			f.Canonical = storedState(t, &f, row.Wait != nil)
		}
		list[i] = f
	}
	return ViewsAndWaits(list, c.Input.Now)
}

// TestTheTrayCasesCarryTheManagersViews holds the view on every to-do of the shared tray cases to what this projection
// answers for it, and a row in Waiting to its wait. The trays read both, so a case with a view of its own would pin a
// tray no manager sends.
func TestTheTrayCasesCarryTheManagersViews(t *testing.T) {
	for _, file := range []string{"cases.json", "tray/cases.json"} {
		for _, c := range readEntriesCases(t, file) {
			t.Run(c.Name, func(t *testing.T) {
				views, waits := entriesViews(t, c)
				for i, v := range views {
					var row struct {
						ID   string                  `json:"id"`
						View json.RawMessage         `json:"view"`
						Wait *assistantwire.TodoWait `json:"wait"`
					}
					if err := json.Unmarshal(c.Input.Todos[i], &row); err != nil {
						t.Fatal(err)
					}
					if len(row.View) == 0 {
						t.Errorf("%s has no view", row.ID)
						continue
					}
					sameJSON(t, "TodoSummary", v, row.View)
					if (waits[i] == nil) != (row.Wait == nil) {
						t.Errorf("%s: wait = %+v, want one: %v", row.ID, row.Wait, waits[i] != nil)
					}
				}
			})
		}
	}
}
