package integration_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/mcpdedup"
	"github.com/nwverse/persona/server/internal/db"
	devicestate "github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
)

// What wakes a to-do's supervisor, seen from outside: the assistant runs as it does in the manager, on a clock of its
// own, against a store and a computer in memory. Nothing here names anything inside the assistant, so the
// same bytes also run against its earlier versions.

const (
	wakeTodo = "todo_waiting"
	wakeStep = "todo_step"
	wakeLead = "lead"

	wakeWhole = "todo_whole" // see afterStep
	wakeFirst = "todo_first"
)

// wakeStore adds what the watch on unattended matters reads and writes.
type wakeStore struct {
	*setupTestStore
	*mcpdedup.MemStore

	matters map[string]string // open matters by root: ok or violation
	opened  chan string       // the roots of new violations

	plans    []db.TaskPlanRow
	plansErr error

	blockers    []db.TodoBlockerRow // what the to-dos wait for
	blockersErr error

	untold atomic.Bool // it cannot save that the owner was told why a letter waits
}

func (s *wakeStore) PutSettings(ctx context.Context, rows map[string]any) error {
	for key, v := range rows {
		if err := s.PutSetting(ctx, key, v); err != nil {
			return err
		}
	}
	return nil
}

func (s *wakeStore) SettingsPrefix(_ context.Context, prefix string) (map[string]json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]json.RawMessage{}
	for key, raw := range s.settings {
		if strings.HasPrefix(key, prefix) {
			out[key] = raw
		}
	}
	return out, nil
}

func (s *wakeStore) TakeSetting(ctx context.Context, key string, out any) (bool, error) {
	ok, err := s.Setting(ctx, key, out)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.settings, key)
	return ok, err
}

func (s *wakeStore) ReconcileMatters(_ context.Context, seen, live []string, complete bool, now time.Time, _ bool) ([]db.MatterTransition, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []db.MatterTransition
	step := func(ids []string, root string) bool {
		return slices.ContainsFunc(s.todos, func(t db.TodoRow) bool { return (t.ID == root || t.PartOf == root) && slices.Contains(ids, t.ID) })
	}
	for root, state := range s.matters {
		if step(live, root) {
			s.matters[root] = "ok"
		} else if complete && step(seen, root) && state == "ok" {
			s.matters[root] = "violation"
			s.opened <- root
			out = append(out, db.MatterTransition{ID: root, Supervisor: wakeLead, State: "violation", At: now})
		}
	}
	return out, nil
}

// MatterWakeCount and MatterWakeDetails answer for a matter only while it is unattended, as the database does.
func (s *wakeStore) MatterWakeCount(_ context.Context, id, _ string, _ time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.matters[id] == "violation" {
		return 1, nil
	}
	return 0, nil
}

func (s *wakeStore) MatterWakeDetails(ctx context.Context, id, _ string, _ time.Time) ([]db.MatterWakeRow, error) {
	if n, err := s.MatterWakeCount(ctx, id, "", time.Time{}); err != nil || n == 0 {
		return nil, err
	}
	return []db.MatterWakeRow{{ID: id, Title: id, Supervisor: wakeLead, State: "violation"}}, nil
}

func (s *wakeStore) A2AWaitingParticipants(context.Context, []db.A2AParticipant) ([]db.A2AParticipant, error) {
	return nil, nil
}

func (s *wakeStore) ListTodoDecisions(context.Context, string, bool) ([]db.TodoDecisionRow, error) {
	return nil, nil
}

func (s *wakeStore) OpenTaskPlans(context.Context) ([]db.TaskPlanRow, error) { return nil, nil }

func (s *wakeStore) TaskPlansQueued(context.Context, time.Time) ([]db.TaskPlanRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.plans, s.plansErr
}

func (s *wakeStore) TaskPlansQueuedForTodo(_ context.Context, id string) ([]db.TaskPlanRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(s.plans), func(p db.TaskPlanRow) bool {
		return !strings.Contains(string(p.Tasks), `"todo_id":"`+id+`"`) || !strings.Contains(string(p.Tasks), `"queue":{`)
	}), s.plansErr
}

func (s *wakeStore) StartedTaskPlansForTodo(_ context.Context, id string) ([]db.TaskPlanRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(s.plans), func(p db.TaskPlanRow) bool {
		return p.State != "started" || !strings.Contains(string(p.Tasks), `"todo_id":"`+id+`"`)
	}), s.plansErr
}

func (s *wakeStore) blockersWhere(keep func(db.TodoBlockerRow) bool) ([]db.TodoBlockerRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(s.blockers), func(b db.TodoBlockerRow) bool { return !keep(b) }), s.blockersErr
}

func (s *wakeStore) ListActiveTodoBlockers(context.Context) ([]db.TodoBlockerRow, error) {
	return s.blockersWhere(func(b db.TodoBlockerRow) bool { return b.State == db.TodoBlockerStateActive })
}

func (s *wakeStore) ListActiveTodoBlockersByTarget(_ context.Context, ref string) ([]db.TodoBlockerRow, error) {
	return s.blockersWhere(func(b db.TodoBlockerRow) bool {
		return b.State == db.TodoBlockerStateActive && strings.EqualFold(b.TargetRef, ref)
	})
}

func (s *wakeStore) ListTodoBlockersByTodo(_ context.Context, id string) ([]db.TodoBlockerRow, error) {
	return s.blockersWhere(func(b db.TodoBlockerRow) bool { return b.TodoID == id })
}

func (s *wakeStore) ListTodoReadinessBlockers(_ context.Context, ids []string) ([]db.TodoBlockerRow, error) {
	return s.blockersWhere(func(b db.TodoBlockerRow) bool { return slices.Contains(ids, b.TodoID) })
}

// Observe settles a blocker whose prerequisite the assistant found done or delivered.
func (s *wakeStore) Observe(_ context.Context, row db.TodoBlockerRow, at time.Time, _ *db.TodoRow) (*db.TodoBlockerRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.blockers {
		if b := &s.blockers[i]; b.ID == row.ID && b.State == db.TodoBlockerStateActive {
			b.State, b.ObservedAt, b.ResolvedAt = db.TodoBlockerStateSatisfied, &at, &at
			saved := *b
			return &saved, nil
		}
	}
	return nil, nil
}

func (s *wakeStore) TaskPlans(_ context.Context, conversation string) ([]db.TaskPlanRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(s.plans), func(p db.TaskPlanRow) bool { return p.Conversation != conversation }), nil
}

// wakeDevices is the computer "server", and "laptop" when an Agent is there, with the hub's sessions on them.
type wakeDevices struct {
	autoReviewDevices
	hub  *setupTestHub
	away *atomic.Bool // the laptop cannot be reached
	node *hungNode    // the server, when it no longer answers
	home string       // the server's home directory, for a test whose rows are told apart by where they run
}

func (d wakeDevices) ConnectedNodeIDs() (ids []string) {
	for _, m := range d.List() {
		ids = append(ids, m.ID)
	}
	return ids
}
func (d wakeDevices) List() []devicestate.Summary {
	list := []devicestate.Summary{{ID: "server", Name: "workstation", Home: d.home, Online: true, Reachable: true}}
	if _, ok := d.Sessions("laptop"); ok {
		list = append(list, devicestate.Summary{ID: "laptop", Name: "laptop", Online: !d.away.Load(), Reachable: !d.away.Load()})
	}
	return list
}
func (d wakeDevices) Summary(id string) (devicestate.Summary, bool) {
	for _, m := range d.List() {
		if m.ID == id {
			return m, true
		}
	}
	return d.List()[0], false
}
func (d wakeDevices) Sessions(machine string) ([]proto.Session, bool) {
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	list := slices.DeleteFunc(slices.Clone(d.hub.sessions), func(s proto.Session) bool { return s.MachineID != machine })
	return list, machine == "server" || len(list) > 0
}
func (d wakeDevices) ConnectedAt(machine string) time.Time {
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	return d.hub.connected[machine]
}
func (d wakeDevices) AppendSessions(dst []proto.Session, machine string) ([]proto.Session, bool) {
	list, ok := d.Sessions(machine)
	return append(dst, list...), ok
}
func (d wakeDevices) SessionsWhere(machine string, keep func(*proto.Session) bool) ([]proto.Session, bool) {
	list, ok := d.Sessions(machine)
	return slices.DeleteFunc(list, func(s proto.Session) bool { return !keep(&s) }), ok
}
func (d wakeDevices) Session(machine, id string) (proto.Session, bool) {
	list, _ := d.Sessions(machine)
	if i := slices.IndexFunc(list, func(s proto.Session) bool { return s.SessionID == id }); i >= 0 {
		return list[i], true
	}
	return proto.Session{}, false
}

type wakeWorld struct {
	svc    *assistant.Service
	st     *wakeStore
	hub    *setupTestHub
	now    time.Time // when it starts
	config map[string]any
	away   atomic.Bool     // the laptop cannot be reached
	node   hungNode        // wakeDevices.node
	front  assistant.Hub   // what the assistant talks to when it is not hub itself
	stop   func()          // stops the assistant, for a test that restarts it
	home   string          // wakeDevices.home
	store  assistant.Store // what the assistant keeps things in
}

// newWakeWorld is a to-do of wakeLead's with one Agent, idle. Nothing runs yet.
func newWakeWorld() *wakeWorld {
	now := time.Now().UTC()
	old := now.Add(-3 * time.Hour)
	st := &wakeStore{setupTestStore: newSetupTestStore(), MemStore: mcpdedup.NewMemStore(time.Now, 100), matters: map[string]string{}, opened: make(chan string, 9)}
	st.todos = []db.TodoRow{{ID: wakeTodo, Title: "Ship the change", Origin: wakeLead, CreatedAt: old, ItemType: "task"}}
	st.agents = []db.TodoAgentRow{{TodoID: wakeTodo, MachineID: "server", SessionID: "worker", LinkedAt: old, Agent: "claude", Cwd: "/code/app"}}
	hub := newSetupTestHub(newFakeClock(now))
	hub.sessions = []proto.Session{
		{SessionID: wakeLead, MachineID: "server", Assistant: true, Status: proto.StatusIdle, Title: "Lead"},
		{SessionID: "worker", MachineID: "server", Cwd: "/code/app", Agent: "claude", Status: proto.StatusIdle, Title: "Worker"},
		{SessionID: "other", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Title: "Other"},
	}
	return &wakeWorld{st: st, store: st, hub: hub, now: now,
		config: map[string]any{"machine_id": "server", "main": wakeLead, "leaders": []string{"other"}}}
}

// supervise saves that id is supervised by wakeLead.
func (w *wakeWorld) supervise(id string) {
	w.st.supervision = append(w.st.supervision, db.TodoSupervisionRow{TodoID: id, Supervisor: wakeLead, Round: 1,
		DoneWhen: []string{"merged"}, UpdatedAt: w.now.Add(-2 * time.Hour)})
}

// todo adds the to-do id, a part of partOf, that nobody works on or supervises, made age before the start.
func (w *wakeWorld) todo(id, partOf string, age time.Duration, after ...string) *db.TodoRow {
	w.st.todos = append(w.st.todos, db.TodoRow{ID: id, Title: id, Origin: wakeLead, CreatedAt: w.now.Add(-age), ItemType: "task", PartOf: partOf, After: after})
	for _, dep := range after {
		w.blocked(id, "todo_done", dep)
		w.st.blockers[len(w.st.blockers)-1].LegacyAfter = true
	}
	return &w.st.todos[len(w.st.todos)-1]
}

// matter is todo for one that is supervised.
func (w *wakeWorld) matter(id, partOf string, age time.Duration, after ...string) *db.TodoRow {
	w.supervise(id)
	return w.todo(id, partOf, age, after...)
}

// blocked has id wait for ref.
func (w *wakeWorld) blocked(id, kind, ref string) {
	at := w.now.Add(-time.Hour)
	w.st.blockers = append(w.st.blockers, db.TodoBlockerRow{ID: id + " " + ref, TodoID: id, Kind: kind, TargetRef: ref, ConditionJSON: "{}",
		State: db.TodoBlockerStateActive, EdgeEpoch: 1, CreatedAt: at, UpdatedAt: at})
}

// second has another Agent at work on id.
func (w *wakeWorld) second(id string) {
	w.st.agents = append(w.st.agents, db.TodoAgentRow{TodoID: id, MachineID: "server", SessionID: "second", LinkedAt: w.now.Add(-time.Minute), Agent: "claude", Cwd: "/code/second"})
	w.hub.sessions = append(w.hub.sessions, proto.Session{SessionID: "second", MachineID: "server", Cwd: "/code/second", Agent: "claude",
		Status: proto.StatusWorking, State: proto.StateWorking, Title: "Second", UpdatedAt: w.now})
}

// merged has the pull request of id merged, with id itself still open.
func (w *wakeWorld) merged(id string) {
	const url = "https://github.com/example/app/pull/7"
	w.st.seedSetting("assistant.todo_stages", map[string]any{id: map[string]any{"stage": "pr", "stage_kind": "pr", "pr": url,
		"pr_status": map[string]any{"url": url, "state": "merged", "checked_at": w.now}}})
}

// afterStep has wakeStep wait for wakeFirst, a step of wakeWhole that nobody is on. Its next step is the worker's wakeTodo.
func (w *wakeWorld) afterStep() {
	w.matter(wakeWhole, "", 3*time.Hour)
	w.matter(wakeFirst, wakeWhole, 3*time.Hour)
	w.matter(wakeStep, "", 3*time.Hour, wakeFirst)
	w.st.todos[0].PartOf = wakeWhole
}

// stopped has every Agent of the to-dos but the worker stopped at.
func (w *wakeWorld) stopped(at time.Time) {
	w.hub.mu.Lock()
	defer w.hub.mu.Unlock()
	for i := range w.hub.sessions {
		if s := &w.hub.sessions[i]; !s.Assistant && s.SessionID != "worker" {
			s.Status, s.State, s.UpdatedAt = proto.StatusIdle, proto.StateIdle, at
		}
	}
}

// run starts the assistant, and stops it when the test ends.
func (w *wakeWorld) run(t *testing.T) {
	t.Helper()
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1") // it reads the model prices a minute after it starts
	w.st.seedSetting("assistant", w.config)
	w.st.seedSetting("assistant.directions", map[string]any{"other": map[string]any{"name": "Other", "machine_id": "server", "by": "user", "at": w.now}})
	front := w.front
	if front == nil {
		front = w.hub
	}
	w.svc = assistant.New(assistant.Options{Hub: front, Devices: wakeDevices{hub: w.hub, away: &w.away}, Store: func() assistant.Store { return w.store }, Modules: []modapi.Module{},
		Logf: func(format string, args ...any) {
			t.Logf("%s "+format, append([]any{time.Since(w.now).Round(time.Second)}, args...)...)
		}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.svc.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

// at lets the assistant run until it is after from the start.
func (w *wakeWorld) at(after time.Duration) {
	<-time.After(time.Until(w.now.Add(after)))
	synctest.Wait()
}

// plan saves that task is the one of a started plan of wakeLead's for to-do id.
func (w *wakeWorld) plan(id string, task map[string]any) {
	at := w.now.Add(-time.Minute)
	task["title"], task["todo_id"], task["machine"], task["cwd"] = id, id, "server", "/code/app"
	tasks, _ := json.Marshal([]map[string]any{task})
	w.st.plans = append(w.st.plans, db.TaskPlanRow{ID: "plan_" + id, Conversation: wakeLead, Tasks: tasks, State: "started", CreatedAt: at, UpdatedAt: at})
}

// queue has the start of id wait for blockers in the queue.
func (w *wakeWorld) queue(id string, blockers ...string) {
	w.queued(id, map[string]any{"key": "todo_blockers", "blockers": blockers}, time.Minute)
}

// queued has the start of id wait since age before the start, and not be tried again soon.
func (w *wakeWorld) queued(id string, entry map[string]any, age time.Duration) {
	entry["queued_at"], entry["next_at"] = w.now.Add(-age), w.now.Add(time.Hour)
	w.plan(id, map[string]any{"queue": entry})
}

// work has the worker at work on wakeTodo, since just now.
func (w *wakeWorld) work() {
	w.st.mu.Lock()
	w.st.agents[0].LinkedAt = w.now.Add(-time.Minute)
	w.st.mu.Unlock()
	w.worker(func(s *proto.Session) {
		s.Status, s.State, s.UpdatedAt = proto.StatusWorking, proto.StateWorking, time.Now()
	})
}

// worker changes the worker's session.
func (w *wakeWorld) worker(change func(*proto.Session)) {
	w.hub.mu.Lock()
	defer w.hub.mu.Unlock()
	change(&w.hub.sessions[1])
}

// opens waits until root is taken for an unattended matter, at most until limit.
func (w *wakeWorld) opens(t *testing.T, root string, limit time.Duration) {
	t.Helper()
	select {
	case got := <-w.st.opened:
		if got != root {
			t.Fatalf("matter %s is unattended", got)
		}
	case <-time.After(time.Until(w.now.Add(limit))):
		t.Fatalf("matter %s is not taken for unattended within %v", root, limit)
	}
}

func (w *wakeWorld) told(conv string) string {
	var texts []string
	for _, send := range w.hub.deliveredTo(conv) {
		texts = append(texts, send.Text)
	}
	return strings.Join(texts, "\n---\n")
}

func wakeBubble(t *testing.T, name string, test func(*testing.T, *wakeWorld)) {
	t.Run(name, func(t *testing.T) { synctest.Test(t, func(t *testing.T) { test(t, newWakeWorld()) }) })
}

// Nobody is told of a matter without work before it went without for five minutes on end, nor while something accounts
// for that.
func TestUnattendedMatterIsToldAfterFiveMinutesWithNothingToAccountForIt(t *testing.T) {
	const outside = "todo_outside"
	for _, tc := range []struct {
		name string
		set  func(w *wakeWorld)
		told bool          // from 5 minutes after the start on; else not in 20 minutes
		by   time.Duration // 6 minutes when zero
	}{
		{name: "nothing", set: func(w *wakeWorld) { w.matter(wakeStep, "", 3*time.Hour) }, told: true},
		{name: "just made", set: func(w *wakeWorld) { w.matter(wakeStep, "", 0) }, told: true},
		{name: "worked on", set: func(w *wakeWorld) {
			w.matter(wakeStep, "", 3*time.Hour)
			w.st.todos[0].PartOf = wakeStep // the worker's
		}},
		{name: "after a to-do that is worked on", set: func(w *wakeWorld) {
			w.matter(outside, "", 3*time.Hour)
			w.matter(wakeStep, "", 3*time.Hour, outside)
			w.st.todos[0].PartOf = outside
		}},
		{name: "after a to-do that nobody is on", set: func(w *wakeWorld) {
			w.matter(outside, "", 3*time.Hour)
			w.matter(wakeStep, "", 3*time.Hour, outside)
		}, told: true},
		{name: "after two, one of them worked on", set: func(w *wakeWorld) {
			w.matter(outside, "", 3*time.Hour)
			w.matter("todo_idle", "", 3*time.Hour)
			w.matter(wakeStep, "", 3*time.Hour, "todo_idle", outside)
			w.st.todos[0].PartOf = outside
		}},
		{name: "after one that waits for one that is worked on", set: func(w *wakeWorld) {
			w.matter(outside, "", 3*time.Hour)
			w.matter("todo_between", "", 3*time.Hour, outside)
			w.matter(wakeStep, "", 3*time.Hour, "todo_between")
			w.st.todos[0].PartOf = outside
		}},
		{name: "after one that waits for it", set: func(w *wakeWorld) {
			w.matter(outside, "", 3*time.Hour, wakeStep)
			w.matter(wakeStep, "", 3*time.Hour, outside)
		}, told: true},
		{name: "after a to-do that was cancelled", set: func(w *wakeWorld) {
			dep := w.matter(outside, "", 3*time.Hour)
			dep.DoneAt, dep.DoneBy = &w.now, db.DoneByCancelled
			w.matter(wakeStep, "", 3*time.Hour, outside)
		}, told: true, by: 8 * time.Minute}, // it is told first that this one ended so
		{name: "after a to-do that failed to start", set: func(w *wakeWorld) {
			dep := w.matter(outside, "", 3*time.Hour)
			dep.DoneAt, dep.StartError = &w.now, "no such directory"
			w.matter(wakeStep, "", 3*time.Hour, outside)
		}, told: true, by: 8 * time.Minute},
		{name: "after a to-do whose pull request merged", set: func(w *wakeWorld) {
			w.matter(outside, "", 3*time.Hour)
			w.merged(outside)
			w.matter(wakeStep, "", 3*time.Hour, outside)
			w.st.todos[0].PartOf = outside // still worked on
		}, told: true, by: 8 * time.Minute}, // it is told first that this one can start
		{name: "after an Agent's to-do without a supervisor", set: func(w *wakeWorld) {
			w.todo(outside, "", 3*time.Hour)
			w.second(outside)
			w.matter(wakeStep, "", 3*time.Hour, outside)
		}},
		{name: "after a to-do without a supervisor whose Agent is gone", set: func(w *wakeWorld) {
			w.todo(outside, "", 3*time.Hour)
			w.second(outside)
			s := &w.hub.sessions[len(w.hub.sessions)-1]
			s.Status, s.State = proto.StatusOffline, proto.StateIdle
			w.matter(wakeStep, "", 3*time.Hour, outside)
		}, told: true},
		{name: "after a to-do without a supervisor whose Agent was let go", set: func(w *wakeWorld) {
			w.todo(outside, "", 3*time.Hour)
			w.second(outside)
			w.st.agents[len(w.st.agents)-1].ReleasedAt = &w.now
			w.matter(wakeStep, "", 3*time.Hour, outside)
		}, told: true},
		{name: "after a to-do of the owner's own", set: func(w *wakeWorld) {
			w.todo(outside, "", 3*time.Hour)
			w.matter(wakeStep, "", 3*time.Hour, outside)
		}},
		{name: "blocked by a to-do that is worked on", set: func(w *wakeWorld) {
			w.matter(outside, "", 3*time.Hour)
			w.matter(wakeStep, "", 3*time.Hour)
			w.blocked(wakeStep, "todo_done", outside)
			w.st.todos[0].PartOf = outside
		}},
		{name: "blocked by a to-do that nobody is on", set: func(w *wakeWorld) {
			w.matter(outside, "", 3*time.Hour)
			w.matter(wakeStep, "", 3*time.Hour)
			w.blocked(wakeStep, "todo_done", outside)
		}, told: true},
		{name: "blocked by a person", set: func(w *wakeWorld) {
			w.matter(wakeStep, "", 3*time.Hour)
			w.blocked(wakeStep, "manual_wait", "the key from the vendor")
		}},
		{name: "blocked by a pull request", set: func(w *wakeWorld) {
			w.matter(wakeStep, "", 3*time.Hour)
			w.blocked(wakeStep, "pr_merged", "https://github.com/example/app/pull/8")
		}},
		{name: "blockers cannot be read", set: func(w *wakeWorld) {
			w.matter(wakeStep, "", 3*time.Hour)
			w.st.blockersErr = errors.New("the database is away")
		}},
		{name: "after a to-do that is done", set: func(w *wakeWorld) {
			w.matter(wakeStep, "", 3*time.Hour, outside)
			w.st.todos = append(w.st.todos, db.TodoRow{ID: outside, Title: outside, Origin: wakeLead, CreatedAt: w.now.Add(-3 * time.Hour), ItemType: "task", DoneAt: &w.now})
		}, told: true},
		{name: "after a step of its own", set: func(w *wakeWorld) {
			w.matter(wakeStep, "", 3*time.Hour)
			w.matter("todo_first", wakeStep, 3*time.Hour)
			w.matter("todo_second", wakeStep, 3*time.Hour, "todo_first")
		}, told: true},
		{name: "a step of its own waits for another matter", set: func(w *wakeWorld) {
			w.matter(outside, "", 3*time.Hour)
			w.matter(wakeStep, "", 3*time.Hour)
			w.matter("todo_first", wakeStep, 3*time.Hour, outside)
			w.st.todos[0].PartOf = outside
		}},
		// What accounts for a wait for one step is that step, not the next one of its matter.
		{name: "after a step whose Agent stopped, the next one worked on", set: func(w *wakeWorld) {
			w.afterStep()
			w.second(wakeFirst)
			w.st.agents[len(w.st.agents)-1].LinkedAt = w.now.Add(-3 * time.Hour)
			w.stopped(w.now.Add(-2 * time.Hour))
		}, told: true, by: 37 * time.Minute}, // a stopped Agent may be handed over for half an hour
		{name: "after a step that nobody is on, the next one worked on", set: (*wakeWorld).afterStep, told: true},
		{name: "blocked by a step that nobody is on, the next one worked on", set: func(w *wakeWorld) {
			w.matter(wakeWhole, "", 3*time.Hour)
			w.matter(wakeFirst, wakeWhole, 3*time.Hour)
			w.matter(wakeStep, "", 3*time.Hour)
			w.blocked(wakeStep, "todo_done", wakeFirst)
			w.st.todos[0].PartOf = wakeWhole
		}, told: true},
		{name: "a step of its own waits for a step that nobody is on, the next one worked on", set: func(w *wakeWorld) {
			w.matter(wakeWhole, "", 3*time.Hour)
			w.matter(wakeFirst, wakeWhole, 3*time.Hour)
			w.matter(wakeStep, "", 3*time.Hour)
			w.matter("todo_own", wakeStep, 3*time.Hour, wakeFirst)
			w.st.todos[0].PartOf = wakeWhole
		}, told: true},
		{name: "after a step that is worked on", set: func(w *wakeWorld) {
			w.afterStep()
			w.second(wakeFirst)
		}},
		{name: "after a step with one under it that is worked on", set: func(w *wakeWorld) {
			w.afterStep()
			w.st.todos[0].PartOf = wakeFirst
		}},
		{name: "after a step with one under a finished one that is worked on", set: func(w *wakeWorld) {
			w.afterStep()
			w.matter("todo_finished", wakeFirst, 3*time.Hour).DoneAt = &w.now
			w.st.todos[0].PartOf = "todo_finished"
		}},
		{name: "after a step that waits for the next one, which is worked on", set: func(w *wakeWorld) {
			w.afterStep()
			w.blocked(wakeFirst, "todo_done", wakeTodo)
		}},
		{name: "after a step that is queued until its computer has room", set: func(w *wakeWorld) {
			w.afterStep()
			w.queued(wakeFirst, map[string]any{"key": "assistant-tasks.admission_load"}, time.Minute)
		}},
		{name: "after a whole matter with one step worked on", set: func(w *wakeWorld) {
			w.afterStep()
			w.blocked(wakeStep, "todo_done", wakeWhole)
		}},
		{name: "queued behind another matter", set: func(w *wakeWorld) {
			w.matter(outside, "", 3*time.Hour)
			w.matter(wakeStep, "", 3*time.Hour, outside)
			w.queue(wakeStep, outside)
			w.st.todos[0].PartOf = outside
		}},
		{name: "queued behind a step of its own", set: func(w *wakeWorld) {
			w.matter(wakeStep, "", 3*time.Hour, "todo_first")
			w.matter("todo_first", wakeStep, 3*time.Hour)
			w.queue(wakeStep, "todo_first")
		}, told: true},
		{name: "queued until its computer has room", set: func(w *wakeWorld) {
			w.matter(wakeStep, "", 3*time.Hour)
			w.queued(wakeStep, map[string]any{"key": "assistant-tasks.admission_load"}, time.Minute)
		}},
		{name: "queued for an hour for a directory", set: func(w *wakeWorld) {
			w.matter(wakeStep, "", 3*time.Hour)
			w.queued(wakeStep, map[string]any{"key": "workspace_occupied"}, time.Hour)
		}, told: true, by: 8 * time.Minute}, // it is told first that this start is stuck
		{name: "queued with a claim that a crash left", set: func(w *wakeWorld) {
			w.matter(wakeStep, "", 3*time.Hour)
			w.queued(wakeStep, map[string]any{"key": "workspace_occupied", "claimed": true}, time.Minute)
		}, told: true},
		{name: "queue cannot be read", set: func(w *wakeWorld) {
			w.matter(wakeStep, "", 3*time.Hour)
			w.st.plansErr = errors.New("the database is away")
		}},
	} {
		wakeBubble(t, tc.name, func(t *testing.T, w *wakeWorld) {
			w.supervise(wakeTodo)
			w.work()
			tc.set(w)
			w.st.matters[wakeStep] = "ok"
			w.run(t)
			if !tc.told {
				w.at(20 * time.Minute)
				if len(w.st.opened) != 0 || strings.Contains(w.told(wakeLead), "matter_unattended") {
					t.Fatalf("told %q", w.told(wakeLead))
				}
				return
			}
			by := cmp.Or(tc.by, 6*time.Minute)
			w.opens(t, wakeStep, by)
			if got := time.Since(w.now); got < 5*time.Minute {
				t.Errorf("taken for unattended after %v", got)
			}
			w.at(by)
			if text := w.told(wakeLead); strings.Count(text, "matter_unattended") != 1 || !strings.Contains(text, wakeStep) {
				t.Errorf("told %q", text)
			}
		})
	}
	wakeBubble(t, "queued behind another matter before it is told", func(t *testing.T, w *wakeWorld) {
		t.Cleanup(assistant.SetSuperviseTimings(2*time.Minute, 2*time.Minute, 2*time.Minute)) // the next look comes first
		w.supervise(wakeTodo)
		w.work()
		w.matter(outside, "", 3*time.Hour)
		w.st.todos[0].PartOf = outside
		w.matter(wakeStep, "", 3*time.Hour)
		w.st.matters[wakeStep] = "ok"
		w.run(t)
		w.opens(t, wakeStep, 6*time.Minute)
		w.st.mu.Lock()
		w.blocked(wakeStep, "todo_done", outside)
		w.queue(wakeStep, outside)
		w.st.mu.Unlock()
		w.at(20 * time.Minute)
		if text := w.told(wakeLead); strings.Contains(text, "matter_unattended") {
			t.Errorf("told %q", text)
		}
	})
}

// Two to-dos queue, each behind one that an Agent works on. Nobody is told of them until those Agents stop.
func TestQueuedMattersAreToldOnceTheAgentsTheyWaitForStop(t *testing.T) {
	wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
		w.supervise(wakeTodo)
		w.work()
		w.matter("todo_other", "", 3*time.Hour)
		w.second("todo_other")
		for id, dep := range map[string]string{"todo_next": wakeTodo, "todo_last": "todo_other"} {
			w.matter(id, "", 3*time.Hour, dep)
			w.queue(id, dep)
			w.st.matters[id] = "ok"
		}
		w.run(t)
		w.at(30 * time.Minute)
		if text := w.told(wakeLead); len(w.st.opened) != 0 || strings.Contains(text, "matter_unattended") {
			t.Fatalf("told while both are worked on: %q", text)
		}
		w.hub.mu.Lock()
		for i := range w.hub.sessions {
			if s := &w.hub.sessions[i]; !s.Assistant {
				s.Status, s.State, s.UpdatedAt = proto.StatusIdle, proto.StateIdle, time.Now()
			}
		}
		w.hub.mu.Unlock()
		w.at(64 * time.Minute) // a stopped Agent may be handed over for half an hour
		if text := w.told(wakeLead); len(w.st.opened) != 0 || strings.Contains(text, "matter_unattended") {
			t.Fatalf("told within five minutes: %q", text)
		}
		w.at(70 * time.Minute)
		text := w.told(wakeLead)
		for _, id := range []string{"todo_next", "todo_last"} {
			if w.st.matters[id] != "violation" || !strings.Contains(text, id) {
				t.Errorf("%s is %s, told %q", id, w.st.matters[id], text)
			}
		}
		if len(w.st.opened) != 2 {
			t.Errorf("%d matters opened", len(w.st.opened))
		}
	})
}

// A matter waits for a step that one Agent works on, while another Agent works on the next step beside it. Once the first
// one stops, nothing accounts for the wait any more, however long the other one goes on.
func TestUnattendedMatterIsToldOnceTheAgentOfTheStepItWaitsForStops(t *testing.T) {
	wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
		w.supervise(wakeTodo)
		w.work()
		w.afterStep()
		w.second(wakeFirst)
		w.st.matters[wakeStep], w.st.matters[wakeWhole] = "ok", "ok"
		w.run(t)
		w.at(30 * time.Minute)
		if text := w.told(wakeLead); len(w.st.opened) != 0 || strings.Contains(text, "matter_unattended") {
			t.Fatalf("told while the step is worked on: %q", text)
		}
		w.stopped(time.Now())
		w.at(64 * time.Minute) // a stopped Agent may be handed over for half an hour
		if text := w.told(wakeLead); len(w.st.opened) != 0 || strings.Contains(text, "matter_unattended") {
			t.Fatalf("told within five minutes: %q", text)
		}
		w.at(70 * time.Minute)
		if text := w.told(wakeLead); w.st.matters[wakeStep] != "violation" || strings.Count(text, "matter_unattended") != 1 || !strings.Contains(text, wakeStep) {
			t.Errorf("%s is %s, told %q", wakeStep, w.st.matters[wakeStep], text)
		}
		if w.st.matters[wakeWhole] != "ok" || len(w.st.opened) != 1 {
			t.Errorf("the matter with the other Agent is %s, %d opened", w.st.matters[wakeWhole], len(w.st.opened))
		}
	})
}

// ask raises ix for session, as its computer does. result is how it was settled at once, nil while it waits for an
// answer; gone takes it back.
func (w *wakeWorld) ask(t *testing.T, session string, ix proto.Interaction) (result *proto.Resolution, gone func()) {
	t.Helper()
	ix.SessionID, ix.Agent, ix.Cwd = session, "claude", "/code/app"
	ix.CreatedAt, ix.ExpiresAt = time.Now().UTC(), time.Now().Add(time.Hour).UTC()
	raw, _ := json.Marshal(map[string]any{"interaction": ix})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *proto.Resolution, 1)
	go func() {
		out, _, err := w.svc.NodeRequest(ctx, "server", "interaction.create", raw)
		if r, ok := out.(proto.Resolution); ok && err == nil {
			done <- &r
		} else {
			done <- &proto.Resolution{}
		}
	}()
	synctest.Wait()
	select {
	case result = <-done:
		cancel()
		return result, func() {}
	default:
		return nil, func() {
			end, _ := json.Marshal(map[string]any{"id": ix.ID})
			w.svc.NodeEvent("server", "interaction.cancel", end)
			cancel()
			<-done
			synctest.Wait()
		}
	}
}

// A read-only Agent's lookups at Persona, and its reports when it has a supervisor, raise no card. Whatever else it
// asks Persona for does, and so do those while the tool is hidden from it.
func TestReadonlyAgentLooksUpAndReportsWithoutACard(t *testing.T) {
	const report = "report_to_supervisor"
	lookups := []string{"kb_search", "kb_get", "task_get", "task_list", "todo_get", "todo_list", "list_followups"}
	outward := func(ix *proto.Interaction) { ix.OutwardWrite = true }
	gated := func(ix *proto.Interaction) {
		ix.GatedCommand = &proto.GatedCommandSummary{Risk: proto.GatedCommandWrite, LineCount: 1}
	}
	foreign := func(ix *proto.Interaction) { ix.MCPServerName = "untrusted" }
	for _, tc := range []struct {
		name    string
		tools   []string
		change  func(*proto.Interaction)
		alone   bool // its to-do has no supervisor
		hidden  bool // the tools are hidden from it
		allowed bool
	}{
		{name: "lookups", tools: lookups, allowed: true},
		{name: "lookups, no supervisor", tools: lookups, alone: true, allowed: true},
		{name: "lookups that write to others", tools: lookups, change: outward},
		{name: "lookups with a gated command", tools: lookups, change: gated},
		{name: "lookups of another server", tools: lookups, change: foreign},
		{name: "lookups hidden from it", tools: lookups, hidden: true},
		{name: "report", tools: []string{report}, allowed: true},
		{name: "report that writes to others", tools: []string{report}, change: outward, allowed: true},
		{name: "report, no supervisor", tools: []string{report}, alone: true},
		{name: "report that writes to others, no supervisor", tools: []string{report}, change: outward, alone: true},
		{name: "report with a gated command", tools: []string{report}, change: gated},
		{name: "report to another server", tools: []string{report}, change: foreign},
		{name: "report hidden from it", tools: []string{report}, hidden: true},
		{name: "report that writes to others, hidden from it", tools: []string{report}, change: outward, hidden: true},
		{name: "another conversation", tools: []string{"conversations_list", "conversation_read", "agent_read"}},
		{name: "writes", tools: []string{"agent_send", "todo_update", "mail_send"}},
	} {
		wakeBubble(t, tc.name, func(t *testing.T, w *wakeWorld) {
			if !tc.alone {
				w.supervise(wakeTodo)
			}
			w.plan(wakeTodo, map[string]any{"readonly": true})
			if tc.hidden {
				w.st.seedSetting("assistant.tool_visibility", map[string]any{"sessions": []map[string]any{{"machine": "server", "session": "worker", "denylist": tc.tools}}})
			}
			w.work()
			w.run(t)
			w.at(time.Second)
			for _, tool := range tc.tools {
				ix := proto.Interaction{ID: "ix_" + tool, Kind: proto.IxPermission, ToolName: "mcp__persona__" + tool, ToolInput: json.RawMessage(`{}`), Summary: tool}
				if tc.change != nil {
					tc.change(&ix)
				}
				result, gone := w.ask(t, "worker", ix)
				if allowed := result != nil && result.Allow != nil && *result.Allow; allowed != tc.allowed || !tc.allowed && result != nil {
					t.Errorf("%s: settled at once as %+v", tool, result)
				}
				gone()
			}
		})
	}
}
