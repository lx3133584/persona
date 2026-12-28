//go:build !assistant_shard || assistant_task

package assistant

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestRound4CachePublishMonotonicUnderSlowReload(t *testing.T) {
	s := &Service{}
	id := assistantwire.RolePipelineTodoID("cache-monotonic")
	old := &assistantwire.RolePipeline{TodoID: id, Revision: 2}
	newer := &assistantwire.RolePipeline{TodoID: id, Revision: 3}

	s.publishRolePipelineCache(newer)
	slowLoaded := make(chan struct{})
	go func() {
		<-slowLoaded
		s.publishRolePipelineCache(old) // a slow store read returns the stale revision after the commit
	}()
	close(slowLoaded)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.publishRolePipelineCache(&assistantwire.RolePipeline{TodoID: id, Revision: 3})
		}()
	}
	wg.Wait()

	s.rolePipelines.mu.Lock()
	got := s.rolePipelines.byTodo[string(id)]
	s.rolePipelines.mu.Unlock()
	if got == nil || got.Revision != 3 {
		t.Fatalf("stale slow reload overwrote newer cache: %+v", got)
	}

	s.publishRolePipelineCache(&assistantwire.RolePipeline{TodoID: id, Revision: 4})
	s.rolePipelines.mu.Lock()
	got = s.rolePipelines.byTodo[string(id)]
	s.rolePipelines.mu.Unlock()
	if got == nil || got.Revision != 4 {
		t.Fatalf("newer revision did not publish: %+v", got)
	}
}

func TestRound4FencedSessionLaterLinkedAtIsNewGeneration(t *testing.T) {
	s, _, todo := releasedWriterFixture(t)
	reviewer := "s10000001"
	p := mustRolePipeline(t, s, todo.ID)
	rwAt := time.Now().Add(time.Hour)
	p.Current = 0
	p.State = assistantwire.RolePipelineStateRework
	p.ReworkRounds = 1
	p.Reworks = append(p.Reworks, assistantwire.RolePipelineRework{
		FromStage: 1, ToStage: 0, Round: 1, At: rwAt,
	})
	if _, err := s.saveRolePipeline(t.Context(), p, p.Revision, time.Now()); err != nil {
		t.Fatal(err)
	}
	s.fenceRoleStageSession(todo.ID, "server", reviewer)
	if !s.roleStageSessionFenced(t.Context(), todo.ID, "server", reviewer) {
		t.Fatal("old reviewer generation should be fenced")
	}

	cur, ok := s.todoNow(todo.ID)
	if !ok {
		t.Fatal("todo missing")
	}
	cur.Agents = append(cur.Agents, TodoAgent{
		MachineID: "server", SessionID: reviewer, LinkedAt: rwAt.Add(time.Minute),
	})
	putTodo(s, cur)
	if s.roleStageSessionFenced(t.Context(), todo.ID, "server", reviewer) {
		t.Fatal("a legal later link is a new assignment generation and must not be fenced")
	}
	s.rolePipelines.mu.Lock()
	fenced := s.rolePipelines.fenced[todo.ID][roleStageSessionKey("server", reviewer)]
	s.rolePipelines.mu.Unlock()
	if fenced {
		t.Fatal("stale in-memory fence was not cleared after reassignment")
	}
}

func TestRound4RouteCardRespectsReworkFence(t *testing.T) {
	s, f, todo := releasedWriterFixture(t)
	reviewer := "s10000001"
	s.fenceRoleStageSession(todo.ID, "server", reviewer)
	ix := proto.Interaction{ID: "ix-round4", MachineID: "server", SessionID: reviewer, Kind: proto.IxQuestion,
		Questions: []proto.Question{{Question: "branch?"}}}
	s.routeCard(ix)
	if notices := f.notices(); len(notices) != 0 {
		t.Fatalf("fenced card was routed: %v", notices)
	}
}

func TestRound4PreSendActiveLinkMustPassOwnershipChecks(t *testing.T) {
	t.Run("other conversation", func(t *testing.T) {
		s, _, old := releasedWriterFixture(t)
		newTodo, err := s.createTodo(t.Context(), "Other work", "notes", "conv-other", "")
		if err != nil {
			t.Fatal(err)
		}
		newTodo.Agents = []TodoAgent{{MachineID: "server", SessionID: "s00000001", LinkedAt: time.Now()}}
		putTodo(s, newTodo)
		h := &handedTask{todo: old, self: "conv1", task: sendTask{Title: "Fix it"}}
		err = h.revalidateActiveLinkBeforeSend(t.Context(), s, "conv1",
			Device{ID: "server"}, proto.Session{MachineID: "server", SessionID: "s00000001"})
		if err == nil || !strings.Contains(err.Error(), "another conversation") {
			t.Fatalf("want ownership refusal, got %v", err)
		}
		if h.todo.ID != old.ID {
			t.Fatalf("refused send must not rebind to %s", h.todo.ID)
		}
	})

	t.Run("own task", func(t *testing.T) {
		s, _, old := releasedWriterFixture(t)
		newTodo, err := s.createTodo(t.Context(), "Fix it", "notes", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		newTodo.Agents = []TodoAgent{{MachineID: "server", SessionID: "s00000001", LinkedAt: time.Now()}}
		putTodo(s, newTodo)
		h := &handedTask{todo: old, self: "conv1", task: sendTask{Title: "Fix it"}}
		if err := h.revalidateActiveLinkBeforeSend(t.Context(), s, "conv1",
			Device{ID: "server"}, proto.Session{MachineID: "server", SessionID: "s00000001"}); err != nil {
			t.Fatal(err)
		}
		if h.todo.ID != newTodo.ID {
			t.Fatalf("allowed new active link should become the filing todo, got %s", h.todo.ID)
		}
	})
}

func TestRound4AsyncStartFailureWakesSupervisor(t *testing.T) {
	s, f, todo := newSupervisedServiceOn(t, nil)
	_ = reachReviewerRunning(t, s, f, todo)
	f.setFailStart(&rpc.Error{Code: "not_delivered", Message: "node refused start",
		Data: json.RawMessage(`{"delivered":"none"}`)})
	if _, err := counterRework(t, s, todo.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "failed handoff signal", func() bool {
		return signalled(s, f, todo.ID, sigNeedsYou, "producing-stage worker")
	})
	p := mustRolePipeline(t, s, todo.ID)
	if p.State != assistantwire.RolePipelineNeedsUser || p.Delivery != nil {
		t.Fatalf("pipeline state=%s delivery=%+v, want needs_user settled", p.State, p.Delivery)
	}
}

func TestRound4PollReconcileFailureWakesSupervisor(t *testing.T) {
	s, f, todo := releasedWriterFixture(t)
	reviewer := "s10000001"
	p := mustRolePipeline(t, s, todo.ID)
	p.State = assistantwire.RolePipelineStateRework
	p.Current = 0
	p.Delivery = &assistantwire.RoleStageDelivery{
		Key:        "round4-poll-key",
		PriorState: assistantwire.RolePipelineStateRework,
		Previous:   assistantwire.RolePipelineSessionID(reviewer),
		Target: assistantwire.RolePipelineStageSession{
			StageIndex: 0, MachineID: "server", At: time.Now().Add(-6 * time.Minute),
		},
	}
	if _, err := s.saveRolePipeline(t.Context(), p, p.Revision, time.Now()); err != nil {
		t.Fatal(err)
	}
	if f.nodes == nil {
		f.nodes = map[string]nodeAnswer{}
	}
	f.nodes[proto.MethodStartStatus] = func(_ string, _ json.RawMessage) (any, error) {
		return proto.StartStatus{State: proto.StartStatusUnknown, RetrySafe: true}, nil
	}
	s.pollRoleDeliveries(t.Context())
	waitFor(t, "reconciled failure signal", func() bool {
		return signalled(s, f, todo.ID, sigNeedsYou, "stage handoff was not confirmed")
	})
}

func TestRound4PipelineLookupToleratesNullSessionsAndClosedTodos(t *testing.T) {
	st := managerDB(t)
	s := newServiceOn(t, newFakeHub().withMachine(), st)
	enablePipelineOffline(t, s)
	todo, err := s.createTodo(t.Context(), "Round4 lookup", "notes", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	now := time.Now()
	if _, err := st.PutTodoRolePipeline(ctx, todo.ID,
		json.RawMessage(`{"stage_sessions":null}`), 0, now); err != nil {
		t.Fatal(err)
	}
	ids, err := st.TodoRolePipelinesBySession(ctx, "server", "s-null")
	if err != nil {
		t.Fatalf("null stage_sessions must not raise SQLSTATE 22023: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("null sessions matched: %v", ids)
	}

	raw := `{"stage_sessions":[{"stage_index":0,"machine_id":"server","session_id":"s-null"}]}`
	if _, err := st.PutTodoRolePipeline(ctx, todo.ID, json.RawMessage(raw), 1, now); err != nil {
		t.Fatal(err)
	}
	ids, err = st.TodoRolePipelinesBySession(ctx, "server", "s-null")
	if err != nil || len(ids) != 1 || ids[0] != todo.ID {
		t.Fatalf("open pipeline lookup ids=%v err=%v", ids, err)
	}

	done := true
	if _, err := st.UpdateTodo(ctx, todo.ID, nil, nil, &done, now); err != nil {
		t.Fatal(err)
	}
	ids, err = st.TodoRolePipelinesBySession(ctx, "server", "s-null")
	if err != nil || len(ids) != 0 {
		t.Fatalf("closed todo must be excluded: ids=%v err=%v", ids, err)
	}
}
