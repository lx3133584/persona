package projection

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	todoview "github.com/nwverse/persona/server/internal/assistant/todo/projection"
	"github.com/nwverse/persona/server/internal/assistant/todo/state/stateadapt"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// TestTheTaskStatusCases holds spec/fixtures/task-status to what this projection answers for its to-dos: the phase and
// the idle reason the Tasks API sends, which the to-do lists carry too, and the view beside them, where a subtask that
// leads the row speaks. All come from one read of the to-do with its subtasks, as projectTodoReads has them.
func TestTheTaskStatusCases(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "spec", "fixtures", "task-status", "cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Now   time.Time `json:"now"`
		Cases []struct {
			Name string `json:"name"`
			fixtureTodo
			Steps  []fixtureTodo `json:"steps"`
			Status struct {
				Phase assistantwire.CoreTaskPhase      `json:"phase"`
				Idle  assistantwire.CoreTaskIdleReason `json:"idle"`
			} `json:"status"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Cases) == 0 {
		t.Fatalf("%v, %d cases", err, len(doc.Cases))
	}
	for _, c := range doc.Cases {
		t.Run(c.Name, func(t *testing.T) {
			var row struct {
				View  *assistantwire.TodoSummary       `json:"view"`
				Wait  *assistantwire.TodoWait          `json:"wait"`
				Phase assistantwire.CoreTaskPhase      `json:"task_phase"`
				Idle  assistantwire.CoreTaskIdleReason `json:"task_idle"`
			}
			if err := json.Unmarshal(c.Todo, &row); err != nil {
				t.Fatal(err)
			}
			list := []todoview.Facts{c.facts(t)}
			for _, step := range c.Steps {
				list = append(list, step.facts(t))
			}
			var view assistantwire.TodoSummary
			var waits *assistantwire.TodoWait
			var got assistantwire.TaskSummary
			first := func(visit func(assistantwire.TodoSummary, *assistantwire.TodoWait)) todoview.RowVisitor {
				return func(i int, v assistantwire.TodoSummary, wait *assistantwire.TodoWait, _ string, _ assistantwire.TodoBlockerID) {
					if i == 0 {
						visit(v, wait)
					}
				}
			}
			todoview.VisitReadRows(list, doc.Now, true,
				first(func(v assistantwire.TodoSummary, wait *assistantwire.TodoWait) { view, waits = v, wait }),
				first(func(v assistantwire.TodoSummary, wait *assistantwire.TodoWait) {
					got = Summary("manager", &list[0], v, wait, false)
				}))
			if !reflect.DeepEqual(jsonOf(t, view), jsonOf(t, row.View)) {
				t.Errorf("view = %s", jsonText(t, view))
			}
			if !reflect.DeepEqual(jsonOf(t, waits), jsonOf(t, row.Wait)) {
				t.Errorf("wait = %s", jsonText(t, waits))
			}
			var idle assistantwire.CoreTaskIdleReason
			if got.Idle != nil {
				idle = got.Idle.Reason
			}
			if got.Phase != c.Status.Phase || idle != c.Status.Idle {
				t.Errorf("status = %s %q, want %s %q", got.Phase, idle, c.Status.Phase, c.Status.Idle)
			}
			if row.Phase != c.Status.Phase || row.Idle != c.Status.Idle {
				t.Errorf("the to-do lists %s %q", row.Phase, row.Idle)
			}
		})
	}
}

// fixtureTodo is a to-do of the fixture as the lists carry it, its Agents' sessions, and the execution state the hub
// stores for it.
type fixtureTodo struct {
	Todo     json.RawMessage `json:"todo"`
	Sessions []proto.Session `json:"sessions"`
	Stored   string          `json:"stored"`
}

func (c fixtureTodo) facts(t *testing.T) todoview.Facts {
	t.Helper()
	var f todoview.Facts
	var row struct {
		Orphaned *struct {
			Reason string    `json:"reason"`
			Since  time.Time `json:"since"`
		} `json:"orphaned"`
		Delivery *struct {
			Unblock string `json:"unblock"`
		} `json:"delivery"`
	}
	for _, into := range []any{&f, &row} {
		if err := json.Unmarshal(c.Todo, into); err != nil {
			t.Fatal(err)
		}
	}
	f.Sessions = c.Sessions
	if o := row.Orphaned; o != nil {
		f.OrphanReason, f.OrphanSince = o.Reason, o.Since
	}
	if d := row.Delivery; d != nil {
		f.Delivery.Owner = d.Unblock == "user"
	}
	if c.Stored != "" {
		snapshot, err := stateadapt.Restore(stateadapt.Record{Lifecycle: "open", ExecutionState: c.Stored},
			stateadapt.LegacyCompletion(f.DoneAt != nil, f.DoneBy, false, f.StartError),
			stateadapt.LegacyActivity(false, "", f.ID, "", "", ""))
		if err != nil {
			t.Fatal(err)
		}
		display := stateadapt.DisplayOf(snapshot)
		f.Canonical = &display
	}
	return f
}

func jsonText(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func jsonOf(t *testing.T, v any) (out any) {
	t.Helper()
	if err := json.Unmarshal([]byte(jsonText(t, v)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}
