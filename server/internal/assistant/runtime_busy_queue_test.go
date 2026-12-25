//go:build !assistant_shard || assistant_task

package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/admissionline"
	"github.com/nwverse/persona/server/internal/assistant/startfailure"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// busyStart parks one task on a busy runtime: the node answers its start with agy_pool_full.
func busyStart(t *testing.T) (*Service, *fakeHub, *TaskPlan, Todo) {
	t.Helper()
	s, f, d := admissionHub(t)
	busyHealthy(d)
	f.setFailStart(&rpc.Error{Code: proto.CodeAgyPoolFull, Message: "pool full", Data: json.RawMessage(`{"delivered":"none","retryable":true}`)})
	p, todo := queuedStart(t, s, "busy")
	return s, f, p, todo
}

func dueQueue(t *testing.T, s *Service, p *TaskPlan, queuedAt time.Time, attempt int) {
	t.Helper()
	if err := s.patchPlanTask(context.Background(), p.ID, 0, func(pt *PlanTask) {
		pt.Queue.QueuedAt, pt.Queue.NextAt = queuedAt, time.Now().Add(-time.Second)
		if attempt > 0 {
			pt.Queue.Attempt = attempt
		}
	}); err != nil {
		t.Fatal(err)
	}
}

// A busy refusal parks the task quietly; past the admission queue's bounds it keeps waiting on one stretch, and once
// the runtime has room the next due sweep starts it.
func TestRuntimeBusyRefusalQueuesUntilRoom(t *testing.T) {
	s, f, p, todo := busyStart(t)
	q := p.Tasks[0].Queue
	if q == nil || q.Key != runtimeBusyQueueKey || q.Attempt != 1 || p.Tasks[0].Error != "" || !strings.Contains(q.Reason, startfailure.WaitWords(s.lang(context.Background()), time.Hour)) {
		t.Fatalf("the busy refusal must be queued with the one-hour limit: %+v", q)
	}
	quiet := func(when string) {
		got := todoNow(s, todo.ID)
		if got.DoneAt != nil || got.StartError != "" || failedSignalled(s, todo.ID) || strings.Contains(feedKinds(s, "conv1"), feedReceipt) {
			t.Fatalf("%s: a waiting task stays open with no receipt or supervisor signal: %+v", when, got)
		}
	}
	quiet("queued")
	if !s.stuckStartQueued(context.Background(), todoNow(s, todo.ID)) {
		t.Fatal("the stuck watch must see a start on its way")
	}
	if card := queuedCard(t, s, p.ID); card.State != "waiting" || card.Reason != "在等 Busy 的 agy 名额。最多等 1 小时，等不到算启动失败" {
		t.Fatalf("card = %q (%s), want waiting with the pool-full words", card.State, card.Reason)
	}

	queuedAt := time.Now().UTC().Add(-admissionQueueMaxWait - 10*time.Minute).Truncate(time.Microsecond)
	dueQueue(t, s, p, queuedAt, admissionQueueMaxAttempts+3)
	s.sweepAdmissionQueue(context.Background())
	queueSettle(t, s)
	if q := loadedQueue(t, s, p.ID); q == nil || q.Key != runtimeBusyQueueKey || q.Attempt != admissionQueueMaxAttempts+4 || !q.QueuedAt.Equal(queuedAt) {
		t.Fatalf("a refused retry past the admission bounds must queue again on the same stretch: %+v", q)
	}
	quiet("past the admission bounds")

	f.setFailStart(nil)
	dueQueue(t, s, p, queuedAt, 0)
	s.sweepAdmissionQueue(context.Background())
	queueSettle(t, s)
	if got := taskStartMachines(f); len(got) != 3 || loadedQueue(t, s, p.ID) != nil || len(activeTodoAgents(todoNow(s, todo.ID))) != 1 {
		t.Fatalf("the retry with room must start the task and clear its queue: starts %v", got)
	}
	quiet("started")
}

// Past runtime_busy_max_wait_minutes the start fails for good, once, with the ordinary receipt and supervisor signal.
func TestRuntimeBusyQueueFailsAfterConfiguredMaxWait(t *testing.T) {
	s, _, p, todo := busyStart(t)
	limit, on := 5, true
	s.admission.mu.Lock()
	s.admission.cached, s.admission.at = &AdmissionSettings{Enabled: &on, RuntimeBusyMaxWaitMinutes: &limit}, time.Now()
	s.admission.mu.Unlock()
	dueQueue(t, s, p, time.Now().Add(-6*time.Minute), 0)
	s.sweepAdmissionQueue(context.Background())
	waitFor(t, "the over-budget task to fail", func() bool { return todoNow(s, todo.ID).StartError != "" })
	if reason := todoNow(s, todo.ID).StartError; !strings.Contains(reason, startfailure.WaitWords(s.lang(context.Background()), 5*time.Minute)) || strings.Contains(reason, "m0s") || loadedQueue(t, s, p.ID) != nil {
		t.Fatalf("the failure must name the configured limit and clear the queue: %q", reason)
	}
	if strings.Count(feedKinds(s, "conv1"), feedReceipt) != 1 || !failedSignalled(s, todo.ID) {
		t.Fatalf("one receipt and the supervisor's signal once the wait is over: %s", feedKinds(s, "conv1"))
	}
}

func TestRuntimeBusyMaxWaitSettingAndStretch(t *testing.T) {
	n, zero := 90, 0
	if runtimeBusyMaxWaitOf(AdmissionSettings{}) != time.Hour || runtimeBusyMaxWaitOf(AdmissionSettings{RuntimeBusyMaxWaitMinutes: &n}) != 90*time.Minute {
		t.Fatal("the wait is one hour by default and the setting's minutes when set")
	}
	if err := admissionline.ValidateSettings(AdmissionSettings{RuntimeBusyMaxWaitMinutes: &zero}); err == nil || !strings.Contains(err.Error(), "runtime_busy_max_wait_minutes") {
		t.Fatalf("validate(0) = %v", err)
	}
	card := admissionline.ChangeCard(i18n.En, AdmissionSettings{}, AdmissionSettings{RuntimeBusyMaxWaitMinutes: &n}, "")
	if !strings.Contains(card, i18n.T(i18n.En, "assistant-settings_tool.admission_runtime_busy_wait")) || !strings.Contains(card, "90") {
		t.Fatalf("the approval card must show the changed wait: %q", card)
	}
	now := time.Now().UTC()
	busy := &TaskQueue{Key: runtimeBusyQueueKey, Attempt: 7, QueuedAt: now.Add(-40 * time.Minute)}
	if q := admissionQueueEntry(now, "load", "assistant-tasks.admission_load", false, busy); q.Attempt != 1 || !q.QueuedAt.Equal(now) {
		t.Fatalf("an admission refusal after a busy wait starts a new stretch: %+v", q)
	}
	if q := runtimeBusyQueueEntry(now, "busy", false, busy); q.Attempt != 8 || !q.QueuedAt.Equal(busy.QueuedAt) {
		t.Fatalf("a busy refusal after a busy wait continues the stretch: %+v", q)
	}
}

// The gate holds a start back while the launcher's runtime pool is full; the first sweep with a free slot starts it,
// whether a running task ended or the runtime raised its limit.
func TestAdmissionWaitsForFullRuntimePool(t *testing.T) {
	t.Run("a task ended", func(t *testing.T) { admissionWaitsForPool(t, func(p *proto.RuntimePool) { p.Busy = 1 }) })
	t.Run("the limit rose", func(t *testing.T) { admissionWaitsForPool(t, func(p *proto.RuntimePool) { p.Limit = 6 }) })
}

func admissionWaitsForPool(t *testing.T, makeRoom func(*proto.RuntimePool)) {
	t.Helper()
	s, f, d := admissionHub(t)
	busyHealthy(d)
	d.samples["busy"].RuntimePools = []proto.RuntimePool{{Name: "shared", Launchers: []string{"work"}, Limit: 2, Busy: 2}}
	p, _ := queuedStart(t, s, "busy")
	if q := p.Tasks[0].Queue; q == nil || q.Key != admissionRuntimePoolFullKey || len(taskStartMachines(f)) != 0 || queueExpired(q, q.QueuedAt.Add(2*time.Hour)) {
		t.Fatalf("a full pool must queue the task at the gate, outside the generic bounds: %+v", q)
	}
	s.sweepAdmissionQueue(context.Background())
	makeRoom(&d.samples["busy"].RuntimePools[0])
	s.sweepAdmissionQueue(context.Background())
	queueSettle(t, s)
	if starts := taskStartMachines(f); len(starts) != 1 || loadedQueue(t, s, p.ID) != nil {
		t.Fatalf("the freed slot must start the task once: %v", starts)
	}
	if !s.runtimeBusyExpired(context.Background(), &TaskQueue{Key: admissionRuntimePoolFullKey, QueuedAt: time.Now().Add(-2 * time.Hour)}, time.Now()) {
		t.Fatal("a full pool's wait is bounded by the busy budget on every start path, the request gate's too")
	}
}

// A request-gated task parked on a busy runtime is held to the same budget, by the sweep and by a direct start: the
// gate's retry path must not keep it waiting for ever.
func TestRuntimeBusyQueueBoundsRequestGatedTask(t *testing.T) {
	for _, direct := range []bool{false, true} {
		s, f, _ := admissionHub(t)
		ctx := context.Background()
		todo, err := s.createTodo(ctx, "Gated", "Gated", "conv1", "plan_gate_busy")
		if err != nil {
			t.Fatal(err)
		}
		s.todos.mu.Lock()
		s.todos.todos[todo.ID].PartOf = "todo_req_root" // a piece of the confirmed request, its gate open
		s.todos.mu.Unlock()
		task := admissionPlanTask("busy", machineFixed)
		task.TodoID, task.RequestGate, task.OwnerStarted = todo.ID, "todo_req_root", true
		task.Queue = &TaskQueue{Key: runtimeBusyQueueKey, Reason: "busy", Attempt: 3,
			QueuedAt: time.Now().Add(-runtimeBusyMaxWaitDefault - time.Minute), NextAt: time.Now().Add(-time.Second)}
		p := &TaskPlan{ID: "plan_gate_busy", Conversation: "conv1", State: planStarted, Tasks: []PlanTask{*task}, CreatedAt: time.Now(), UpdatedAt: time.Now()}
		if err := s.savePlan(ctx, p); err != nil {
			t.Fatal(err)
		}
		if direct {
			s.startPlanTask(p.ID, p.Conversation, 0, *task, false)
		} else {
			s.sweepAdmissionQueue(ctx)
		}
		waitFor(t, "the over-budget gated task to fail", func() bool { return todoNow(s, todo.ID).StartError != "" })
		if starts := taskStartMachines(f); len(starts) != 0 || loadedQueue(t, s, p.ID) != nil {
			t.Fatalf("direct=%v: an over-budget wait must fail without starting again and clear its queue: %v", direct, starts)
		}
	}
}

// agyPool is the shared Antigravity pool that launcher "work" runs in, as a computer's sample reports it.
func agyPool(limit, busy int) []proto.RuntimePool {
	return []proto.RuntimePool{{Runtime: "agy", Name: "shared", Launchers: []string{"work"}, Limit: limit, Busy: busy}}
}

// poolQueued parks a task on Busy, whose agy pool takes two tasks and runs two: the gate refuses the start (refusedBy
// "gate"), or the node does because the last slot went after the gate read the pool ("runtime").
func poolQueued(t *testing.T, refusedBy string) (*Service, *fakeHub, *resourceDevs, *TaskPlan, Todo) {
	t.Helper()
	s, f, d := admissionHub(t)
	setAgentLanguage(f, "en")
	busyHealthy(d)
	if refusedBy == "gate" {
		d.samples["busy"].RuntimePools = agyPool(2, 2)
	} else {
		f.setFailStart(&rpc.Error{Code: proto.CodeAgyPoolFull, Message: "pool full", Data: json.RawMessage(`{"delivered":"none","retryable":true}`)})
	}
	p, todo := queuedStart(t, s, "busy")
	if p.Tasks[0].Queue == nil {
		t.Fatalf("a full pool must queue the task: %+v", p.Tasks[0])
	}
	d.samples["busy"].RuntimePools = agyPool(2, 2)
	return s, f, d, p, todo
}

// listedPoolWaitTask is the only task's row on the web's and the phone's Tasks pages now.
func listedPoolWaitTask(t *testing.T, s *Service) assistantwire.TaskSummary {
	t.Helper()
	rows := decodeTaskReply[assistantwire.TaskList](t, serve(s, http.MethodGet, "/api/v1/tasks", "")).Tasks
	if len(rows) != 1 {
		t.Fatalf("task list = %+v, want the one task", rows)
	}
	return rows[0]
}

// saysWait checks that every reader of the queued task says it waits for want: the Tasks pages' row and detail, the
// supervisor's todo_get and snapshot, and the plan's card. An empty want: none names a slot.
func saysWait(t *testing.T, s *Service, p *TaskPlan, todo Todo, want string) {
	t.Helper()
	ctx := context.Background()
	reads := map[string]string{}
	row := listedPoolWaitTask(t, s)
	detail := decodeTaskReply[struct{ Task assistantwire.TaskSummary }](t, serve(s, http.MethodGet, "/api/v1/tasks/"+todo.ID, "")).Task
	for name, task := range map[string]assistantwire.TaskSummary{"task list": row, "task page": detail} {
		reads[name] = ""
		if task.Wait != nil {
			reads[name] = string(task.Wait.Reason)
		}
		if want != "" && (task.Phase != assistantwire.CoreTaskPhaseIdle || task.Idle == nil || task.Idle.Reason != assistantwire.CoreTaskIdleReasonQueued) {
			t.Errorf("%s: a queued task stays queued whatever it waits for: %s %+v", name, task.Phase, task.Idle)
		}
	}
	got, err := runJSON(t, s, "conv1", "todo_get", map[string]any{"id": todo.ID})
	if err != nil {
		t.Fatal(err)
	}
	reads["todo_get"] = got
	reads["snapshot"] = prompts.RenderSnapshot(prompts.Snapshot{Tasks: s.snapshotTasks(ctx, "")})
	reads["card"] = queuedCard(t, s, p.ID).Reason
	for name, text := range reads {
		if want == "" && strings.Contains(text, "agy slot") || !strings.Contains(text, want) {
			t.Errorf("%s = %q, want %q", name, text, want)
		}
	}
}

// A task queued because the computer's agy slots are taken says so wherever it is read, with the numbers as they are at
// that read; a sample that has none, or an old one, leaves them out; once a slot frees and the task starts, nothing is
// left of it.
func TestPoolWaitSaysTheSameEverywhere(t *testing.T) {
	const noNumbers = "Waiting for a free agy slot on Busy. The start fails after 1 hour"
	for _, refusedBy := range []string{"gate", "runtime"} {
		t.Run(refusedBy, func(t *testing.T) {
			s, f, d, p, todo := poolQueued(t, refusedBy)
			sample := d.samples["busy"]
			saysWait(t, s, p, todo, "Waiting for a free agy slot: Busy allows 2 now, 2 in use. The start fails after 1 hour")
			sample.RuntimePools = agyPool(3, 3)
			saysWait(t, s, p, todo, "Busy allows 3 now, 3 in use.")
			sample.RuntimePools = agyPool(1, 2) // its memory ran low
			saysWait(t, s, p, todo, "Busy allows 1 now, 2 in use.")

			sample.T = time.Now().Add(-time.Minute).Unix()
			saysWait(t, s, p, todo, noNumbers)
			sample.T, sample.RuntimePools = time.Now().Unix(), nil // an older node
			saysWait(t, s, p, todo, noNumbers)
			delete(d.samples, "busy")
			saysWait(t, s, p, todo, noNumbers)

			d.samples["busy"] = sample
			sample.RuntimePools = agyPool(2, 2)
			for locale, want := range map[string]string{
				"zh-Hans": "在等 agy 名额：Busy 现在最多 2 个，已用 2 个。最多等 1 小时，等不到算启动失败",
				"ja":      "agy の空き待ち：Busy は現在最大 2 件、使用中 2 件。最長 1 時間待ち、空かなければ開始失敗",
				"en":      "Waiting for a free agy slot: Busy allows 2 now, 2 in use. The start fails after 1 hour",
			} {
				setAgentLanguage(f, locale)
				saysWait(t, s, p, todo, want)
			}
			setAgentLanguage(f, "en")

			sample.RuntimePools = agyPool(2, 1)
			saysWait(t, s, p, todo, noNumbers) // the slot is free, the sweep is yet to come
			f.setFailStart(nil)
			dueQueue(t, s, p, time.Now().Add(-10*time.Minute), 0)
			s.sweepAdmissionQueue(context.Background())
			queueSettle(t, s)
			if starts := taskStartMachines(f); loadedQueue(t, s, p.ID) != nil || starts[len(starts)-1] != "busy" {
				t.Fatalf("the freed slot must start the task: %v", starts)
			}
			saysWait(t, s, p, todo, "")
			if row := listedPoolWaitTask(t, s); row.Wait != nil || row.Idle != nil && row.Idle.Reason == assistantwire.CoreTaskIdleReasonQueued {
				t.Fatalf("a started task waits for nothing: %+v %+v", row.Wait, row.Idle)
			}
		})
	}
}

// The longest wait and its end are what the setting says, on both ways into the queue.
func TestPoolWaitSaysItsRealLimit(t *testing.T) {
	for _, refusedBy := range []string{"gate", "runtime"} {
		t.Run(refusedBy, func(t *testing.T) {
			s, f, _, p, todo := poolQueued(t, refusedBy)
			limit, on := 5, true
			useAdmissionSettings(t, s, AdmissionSettings{Enabled: &on, RuntimeBusyMaxWaitMinutes: &limit})
			const words = "Busy allows 2 now, 2 in use. The start fails after 5 minutes"
			dueQueue(t, s, p, time.Now().Add(-4*time.Minute), 0)
			s.sweepAdmissionQueue(context.Background())
			queueSettle(t, s)
			saysWait(t, s, p, todo, words)
			if got := todoNow(s, todo.ID); got.StartError != "" || strings.Contains(feedKinds(s, "conv1"), feedReceipt) || len(f.pushed()) != 0 {
				t.Fatalf("waiting tells nobody: %q, feed %s, pushes %v", got.StartError, feedKinds(s, "conv1"), f.pushed())
			}
			dueQueue(t, s, p, time.Now().Add(-6*time.Minute), 0)
			s.sweepAdmissionQueue(context.Background())
			waitFor(t, "the start to fail at its limit", func() bool { return todoNow(s, todo.ID).StartError != "" })
			if row := listedPoolWaitTask(t, s); row.Wait != nil || loadedQueue(t, s, p.ID) != nil {
				t.Fatalf("a failed start waits for nothing: %+v", row.Wait)
			}
		})
	}
}

// Every other wait keeps its words: the row says it is queued and no more, the card the queue's reason.
func TestOtherQueuedWaitsKeepTheirWords(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		load       float64
		card       string
	}{
		{name: "the computer's load", load: 99, card: "Queued, the Persona server will retry automatically: "},
		{name: "agy restarting", code: proto.CodeAgyUpgrading, load: 0.5,
			card: "Queued, the Persona server will retry automatically: Antigravity on busy is restarting after an update."},
		{name: "agy starting too slowly", code: proto.CodeAgyColdStartTimeout, load: 0.5,
			card: "Queued, the Persona server will retry automatically: The Agent on busy has no room for another task right now."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, d := admissionHub(t)
			setAgentLanguage(f, "en")
			busyHealthy(d)
			d.samples["busy"].Load = &tc.load
			if tc.code != "" {
				f.setFailStart(&rpc.Error{Code: tc.code, Message: "busy", Data: json.RawMessage(`{"delivered":"none","retryable":true}`)})
			}
			p, todo := queuedStart(t, s, "busy")
			d.samples["busy"].RuntimePools = agyPool(2, 2) // full as well, and not what holds the task
			saysWait(t, s, p, todo, "")
			q := loadedQueue(t, s, p.ID)
			if row := listedPoolWaitTask(t, s); q == nil || row.Wait != nil || row.Idle == nil || row.Idle.Reason != assistantwire.CoreTaskIdleReasonQueued {
				t.Fatalf("row = %+v %+v, queue %+v; want queued and no more", row.Wait, row.Idle, q)
			}
			if card := queuedCard(t, s, p.ID); !strings.HasPrefix(card.Reason, tc.card) || !strings.HasSuffix(card.Reason, q.Reason) {
				t.Fatalf("card = %q, want %q and the queue's reason %q", card.Reason, tc.card, q.Reason)
			}
		})
	}
}

// A flexible task moved off a loaded computer waits for the one whose runtime refused it, not the one it was planned on.
func TestPoolWaitNamesTheComputerThatRefused(t *testing.T) {
	s, f, d := admissionHub(t)
	setAgentLanguage(f, "en")
	busyOverloaded(d)
	healthyIdle(d)
	f.setFailStart(&rpc.Error{Code: proto.CodeAgyPoolFull, Message: "pool full", Data: json.RawMessage(`{"delivered":"none","retryable":true}`)})
	ctx := context.Background()
	todo, err := s.createTodo(ctx, "Moved", "Moved", "conv1", "plan_moved")
	if err != nil {
		t.Fatal(err)
	}
	task := admissionPlanTask("busy", machineFlexible)
	task.TodoID = todo.ID
	p := &TaskPlan{ID: "plan_moved", Conversation: "conv1", State: planStarted, Tasks: []PlanTask{*task}, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := s.savePlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	s.startPlanTask(p.ID, p.Conversation, 0, *task, false)
	d.samples["busy"].RuntimePools, d.samples["idle"].RuntimePools = agyPool(9, 9), agyPool(2, 2)
	saysWait(t, s, p, todoNow(s, todo.ID), "Waiting for a free agy slot: Idle allows 2 now, 2 in use.")
}

// Open Tasks pages follow the numbers: the sweep has them read the list again when the words changed, and only then.
func TestPoolWaitRefreshesOpenPagesWhenItsWordsChange(t *testing.T) {
	s, f, d := admissionHub(t)
	clock := newFakeClock()
	s.tpush.SetAfter(clock.After)
	busyHealthy(d)
	d.samples["busy"].RuntimePools = agyPool(2, 2)
	queuedStart(t, s, "busy")
	refreshes := func() int {
		count := func() (n int) {
			for _, kind := range strings.Fields(f.eventTypes()) {
				if kind == string(assistantwire.TodosChanged) {
					n++
				}
			}
			return n
		}
		before := count()
		s.sweepAdmissionQueue(context.Background())
		queueSettle(t, s)
		clock.advance(todosSettle)
		return count() - before
	}
	refreshes() // the first sweep of this process
	sample := d.samples["busy"]
	tag := serve(s, http.MethodGet, "/api/v1/tasks", "").Header().Get("ETag")
	for _, step := range []struct {
		name  string
		pools []proto.RuntimePool
		want  int
	}{
		{"nothing moved", agyPool(2, 2), 0},
		{"the limit rose and filled up", agyPool(3, 3), 1},
		{"nothing moved again", agyPool(3, 3), 0},
		{"memory lowered the limit", agyPool(1, 3), 1},
	} {
		sample.RuntimePools = step.pools
		if got := refreshes(); got != step.want {
			t.Errorf("%s: %d list refreshes, want %d", step.name, got, step.want)
		}
		r := httptest.NewRequest(http.MethodGet, "/api/v1/tasks", nil)
		r.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if tag == "" || (w.Code == http.StatusNotModified) != (step.want == 0) {
			t.Errorf("%s: a page holding the last list got %d", step.name, w.Code)
		}
		tag = w.Header().Get("ETag")
	}
	if len(f.pushed()) != 0 {
		t.Fatalf("the wait pushes nothing to the phone: %v", f.pushed())
	}
}
