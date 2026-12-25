//go:build !assistant_shard || assistant_todo

package assistant

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// taskStatusRow is what a client reads of a to-do's row: the view, and the status of the task itself beside it.
type taskStatusRow struct {
	ID    string                           `json:"id"`
	Phase assistantwire.CoreTaskPhase      `json:"task_phase"`
	Idle  assistantwire.CoreTaskIdleReason `json:"task_idle"`
	View  assistantwire.TodoSummary        `json:"view"`
}

func taskStatusRows(t *testing.T, e *todoEnv) map[string]taskStatusRow {
	t.Helper()
	var list struct{ Todos []taskStatusRow }
	if err := json.Unmarshal(e.must(http.MethodGet, "/api/v1/todos", "").Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	rows := map[string]taskStatusRow{}
	for _, r := range list.Todos {
		rows[r.ID] = r
	}
	return rows
}

// taskUnderAStep has a parent and its step, each with a run at work: once the parent's own rests, the step leads its row.
func taskUnderAStep(t *testing.T, e *todoEnv) (parent string, own, steps proto.Session) {
	t.Helper()
	setTodosV2Enabled(t, e.s, false)
	began := time.Now().UTC().Add(-time.Minute)
	own, steps = workingRun("s1", began, "drawing the plan"), workingRun("s2", began, "pruning the hedge")
	e.sessions("server", own, steps)
	parent = e.create("Redo the garden").ID
	step := e.create("Prune the hedge").ID
	e.must(http.MethodPatch, "/api/v1/todos/"+step, `{"part_of":"`+parent+`"}`)
	e.must(http.MethodPut, "/api/v1/todos/"+parent+"/agents/server/s1", "")
	e.must(http.MethodPut, "/api/v1/todos/"+step+"/agents/server/s2", "")
	return parent, own, steps
}

// rested is run c once its turn ended, at.
func rested(c proto.Session, at time.Time) proto.Session {
	c.Status, c.State, c.Activity, c.StateSince, c.UpdatedAt = proto.StatusIdle, proto.StateUnread, "", at, at
	return c
}

// A to-do's row carries the status the Tasks API answers for the same task, also where a step speaks in its view.
func TestTodoRowsCarryTheTasksStatus(t *testing.T) {
	todoStores(t, func(t *testing.T, e *todoEnv, _ *db.DB) {
		clock := todoViewClock(e)
		parent, own, steps := taskUnderAStep(t, e)
		e.sessions("server", rested(own, own.StateSince.Add(40*time.Second)), steps)
		clock.advance(time.Minute)
		waiting, closed, cancelled := e.create("Order the seeds").ID, e.create("Rake the path").ID, e.create("Paint the fence").ID
		e.must(http.MethodPatch, "/api/v1/todos/"+closed, `{"done":true}`)
		if ok, err := e.s.reviewDoneTodoWithSupervision(t.Context(), cancelled, "Not needed", false, nil, true); err != nil || !ok {
			t.Fatalf("cancel: %t, %v", ok, err)
		}
		// One cancelled before the hub kept when, which nobody has looked at: its view says unseen, its status how it ended.
		at := clock.Now()
		putTodo(e.s, Todo{ID: "todo_cancelled_before", Title: "Order the gravel", CreatedAt: at, UpdatedAt: at, DoneAt: &at, DoneBy: db.DoneByCancelled})
		rows := taskStatusRows(t, e)
		if r := rows[parent]; r.View.Phase != assistantwire.TodoPhaseWorking || r.Phase != assistantwire.CoreTaskPhaseIdle || r.Idle != assistantwire.CoreTaskIdleReasonFinished {
			t.Errorf("the parent under its step: %+v", r)
		}
		if r := rows[waiting]; r.Phase != assistantwire.CoreTaskPhaseIdle || r.Idle != assistantwire.CoreTaskIdleReasonNotStarted {
			t.Errorf("a task nobody started: %+v", r)
		}
		if got := rows[closed].Phase; got != assistantwire.CoreTaskPhaseDone {
			t.Errorf("a done task: %q", got)
		}
		if got := rows[cancelled].Phase; got != assistantwire.CoreTaskPhaseCancelled {
			t.Errorf("a cancelled task: %q", got)
		}
		if r := rows["todo_cancelled_before"]; r.View.Reason != assistantwire.TodoReasonClosedUnseen || r.Phase != assistantwire.CoreTaskPhaseCancelled {
			t.Errorf("a task cancelled before the hub kept when: %+v", r)
		}
		var tasks assistantwire.TaskList
		if err := json.Unmarshal(e.must(http.MethodGet, "/api/v1/tasks", "").Body.Bytes(), &tasks); err != nil {
			t.Fatal(err)
		}
		listed := false
		for _, task := range tasks.Tasks {
			var idle assistantwire.CoreTaskIdleReason
			if task.Idle != nil {
				idle = task.Idle.Reason
			}
			var one struct{ Todo taskStatusRow }
			if err := json.Unmarshal(e.must(http.MethodGet, "/api/v1/todos/"+task.ID.String(), "").Body.Bytes(), &one); err != nil {
				t.Fatal(err)
			}
			for from, r := range map[string]taskStatusRow{"the list": rows[task.ID.String()], "its own read": one.Todo} {
				if r.Phase != task.Phase || r.Idle != idle {
					t.Errorf("%s: %s says %q %q, the Tasks API %q %q", task.Title, from, r.Phase, r.Idle, task.Phase, idle)
				}
			}
			listed = listed || task.ID.String() == parent
		}
		if !listed {
			t.Errorf("the Tasks API leaves the parent out: %+v", tasks)
		}
	})
}

// While its supervisor reviews a task, a delivery that waits for the owner's release is the owner's and one that waits for
// the review is not: the rows, the Tasks API and the section the row is in say the same.
func TestTodoRowUnderReviewSaysWhomItWaitsFor(t *testing.T) {
	todoStores(t, func(t *testing.T, e *todoEnv, _ *db.DB) {
		clock := todoViewClock(e)
		setTodosV2Enabled(t, e.s, false)
		start := clock.Now()
		want := map[string]assistantwire.CoreTaskPhase{}
		for title, held := range map[string]struct {
			unblock string
			phase   assistantwire.CoreTaskPhase
		}{
			"Publish the importer": {unblockUser, assistantwire.CoreTaskPhaseNeedsYou},
			"Tidy the changelog":   {unblockSupervisor, assistantwire.CoreTaskPhaseWorking},
		} {
			id := e.create(title).ID
			if _, ok, err := e.s.updateSupervision(t.Context(), id, func(sv *Supervision) bool {
				sv.Supervisor, sv.State, sv.PendingSince = "lead", reviewPending, &start
				sv.Reviews = []TaskReview{{At: start, Verdict: reviewPending}}
				return true
			}); err != nil || !ok {
				t.Fatalf("review: %t, %v", ok, err)
			}
			if !e.s.setTaskDelivery(t.Context(), id, TodoDelivery{State: deliveryPR, Gate: "Approve the release", Unblock: held.unblock, At: start}) {
				t.Fatal("no delivery")
			}
			want[id] = held.phase
		}
		for _, after := range []time.Duration{time.Minute, 48 * time.Hour} { // a review that waits long is still its supervisor's
			clock.advance(after)
			rows := taskStatusRows(t, e)
			var tasks assistantwire.TaskList
			if err := json.Unmarshal(e.must(http.MethodGet, "/api/v1/tasks", "").Body.Bytes(), &tasks); err != nil {
				t.Fatal(err)
			}
			listed := map[string]assistantwire.CoreTaskPhase{}
			for _, task := range tasks.Tasks {
				listed[task.ID.String()] = task.Phase
			}
			for id, phase := range want {
				var one struct{ Todo taskStatusRow }
				if err := json.Unmarshal(e.must(http.MethodGet, "/api/v1/todos/"+id, "").Body.Bytes(), &one); err != nil {
					t.Fatal(err)
				}
				if rows[id].Phase != phase || one.Todo.Phase != phase || listed[id] != phase {
					t.Errorf("after %s: the list says %q, its own read %q, the Tasks API %q, want %q", after, rows[id].Phase, one.Todo.Phase, listed[id], phase)
				}
			}
		}
	})
}

// The task's own run ends while its step still works: the view reads the same, led by the step, and the apps are told once.
func TestTodoViewPushFollowsTheTaskUnderAStep(t *testing.T) {
	todoStores(t, func(t *testing.T, e *todoEnv, _ *db.DB) {
		clock := todoViewClock(e)
		parent, own, steps := taskUnderAStep(t, e)
		clock.advance(time.Minute)
		before := taskStatusRows(t, e)[parent]
		sent, tag := todosSent(e), readTodosRevision(e.s, "").Header().Get("ETag")

		own = rested(own, own.StateSince.Add(40*time.Second))
		e.sessions("server", own, steps)
		clock.advance(todoViewSettle + todosSettle)
		if n := todosSent(e); n != sent+1 {
			t.Errorf("the task's own run ending sent %d todos events, want 1", n-sent)
		}
		if got := readTodosRevision(e.s, tag); got.Code == http.StatusNotModified {
			t.Error("the list's revision stayed")
		}
		after := taskStatusRows(t, e)[parent]
		if before.Phase != assistantwire.CoreTaskPhaseWorking || after.Phase != assistantwire.CoreTaskPhaseIdle || after.Idle != assistantwire.CoreTaskIdleReasonFinished {
			t.Errorf("the task's status went from %q to %q %q", before.Phase, after.Phase, after.Idle)
		}
		if before.View.Phase != after.View.Phase || before.View.Reason != after.View.Reason {
			t.Errorf("the view moved: %+v, %+v", before.View, after.View)
		}
		sent = todosSent(e)
		e.sessions("server", own, steps)
		clock.advance(todoViewSettle + todosSettle)
		if n := todosSent(e); n != sent {
			t.Errorf("the same runs again sent %d todos events", n-sent)
		}
	})
}

// The clock looks again when the view or the task's own status is due to change, whichever comes first.
func TestTodoNextChangeCoversTheTaskItself(t *testing.T) {
	soon, late := time.Unix(100, 0), time.Unix(200, 0)
	for _, c := range []struct{ view, own, want time.Time }{
		{late, soon, soon}, {soon, late, soon}, {time.Time{}, soon, soon}, {soon, time.Time{}, soon}, {},
	} {
		p := todoProjection{views: []assistantwire.TodoSummary{{NextChangeAt: c.view}}, tasks: []taskReadProjection{{nextChangeAt: c.own}}}
		if got := p.nextChangeAt(0); !got.Equal(c.want) {
			t.Errorf("view %v, own %v: %v, want %v", c.view, c.own, got, c.want)
		}
	}
}
