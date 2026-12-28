//go:build !assistant_shard || assistant_task

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// round3CASStore injects one concurrent pipeline revision bump at the ledger transaction boundary.
type round3CASStore struct {
	*db.DB
	inject atomic.Bool
}

func (st *round3CASStore) PutTodoSupervision(ctx context.Context, row db.TodoSupervisionRow) error {
	if st.inject.CompareAndSwap(true, false) && row.StateGuard.RolePipeline != nil && row.StateGuard.RolePipeline.Active {
		cur, err := st.DB.TodoRolePipeline(ctx, row.TodoID)
		if err != nil {
			return err
		}
		if _, err := st.DB.PutTodoRolePipeline(ctx, row.TodoID, cur.Pipeline, cur.Revision, time.Now()); err != nil {
			return err
		}
	}
	return st.DB.PutTodoSupervision(ctx, row)
}

// A CAS conflict must converge the cached pipeline revision so the immediate retry succeeds.
func TestRound3CASConflictReloadsAndRetries(t *testing.T) {
	st := &round3CASStore{DB: managerDB(t)}
	s, f, todo := newSupervisedServiceOn(t, st)
	reachReviewerRunning(t, s, f, todo)
	st.inject.Store(true)

	raw, _ := json.Marshal(map[string]any{"todo_id": todo.ID, "verdict": reviewRework, "note": "first rework"})
	if _, err := s.toolTaskReview(t.Context(), "conv1", raw); !errors.Is(err, errRolePipelineConflict) {
		t.Fatalf("first attempt: want CAS conflict, got %v", err)
	}
	if _, err := s.toolTaskReview(t.Context(), "conv1", raw); err != nil {
		t.Fatalf("retry after conflict must reload and succeed: %v", err)
	}
	got := mustRolePipeline(t, s, todo.ID)
	if got.ReworkRounds != 1 {
		t.Fatalf("retry pipeline rounds = %d, want 1", got.ReworkRounds)
	}
	rows, err := st.ListTodoSupervision(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.TodoID == todo.ID && r.Round != 1 {
			t.Fatalf("durable round = %d, want 1", r.Round)
		}
	}
}

// The interaction card route must be fenced for a rewound-away review session.
func TestRound3InteractionRaisedFenced(t *testing.T) {
	s, _, todo := releasedWriterFixture(t)
	reviewer := "s10000001"
	s.fenceRoleStageSession(todo.ID, "server", reviewer)

	ix := proto.Interaction{ID: "ix-round3", MachineID: "server", SessionID: reviewer, Kind: proto.IxQuestion,
		Questions: []proto.Question{{Question: "which branch?", Options: []proto.QuestionOption{{Label: "main"}, {Label: "dev"}}}}}
	s.InteractionRaised(context.Background(), InteractionRaised{Interaction: ix})

	s.reports.mu.Lock()
	pendingReports := len(s.reports.pending)
	s.reports.mu.Unlock()
	s.quiet.mu.Lock()
	pendingCards := len(s.quiet.pending)
	s.quiet.mu.Unlock()
	if pendingReports != 0 || pendingCards != 0 {
		t.Fatalf("fenced interaction routed: reports=%d cards=%d", pendingReports, pendingCards)
	}
}

type round3UnlinkFailStore struct {
	*db.DB
	failOnce atomic.Bool
	unlinked chan struct{}
}

func (st *round3UnlinkFailStore) UnlinkTodoAgent(ctx context.Context, todoID, machine, session string) error {
	if st.failOnce.CompareAndSwap(true, false) {
		select {
		case st.unlinked <- struct{}{}:
		default:
		}
		return errors.New("injected unlink failure")
	}
	return st.DB.UnlinkTodoAgent(ctx, todoID, machine, session)
}

func (st *round3UnlinkFailStore) UnlinkTodoAgentIfLinkedAtOrBefore(ctx context.Context, todoID, machine, session string, linkedAt time.Time) (bool, error) {
	if st.failOnce.CompareAndSwap(true, false) {
		select {
		case st.unlinked <- struct{}{}:
		default:
		}
		return false, errors.New("injected unlink failure")
	}
	return st.DB.UnlinkTodoAgentIfLinkedAtOrBefore(ctx, todoID, machine, session, linkedAt)
}

// After a failed DB unlink and a full service reload, the durable rework record keeps the old reviewer fenced.
func TestRound3UnlinkFailureSurvivesReload(t *testing.T) {
	st := &round3UnlinkFailStore{DB: managerDB(t), unlinked: make(chan struct{}, 1)}
	s, f, todo := newSupervisedServiceOn(t, st)
	reviewer := reachReviewerRunning(t, s, f, todo)
	// Arm the failure only after the writer->reviewer handoff has durably released the writer. Arming it earlier
	// let that release consume the one-shot failure; the reviewer release then succeeded and the fence assertion
	// became timing-dependent.
	st.failOnce.Store(true)
	f.setFailStart(errors.New("round3 writer cannot start"))
	if _, err := counterRework(t, s, todo.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-st.unlinked:
	case <-time.After(5 * time.Second):
		t.Fatal("reviewer unlink was not attempted")
	}
	// The failed unlink must not have cleared the in-memory fence.
	s.rolePipelines.mu.Lock()
	fenced := s.rolePipelines.fenced[todo.ID][roleStageSessionKey("box", reviewer)]
	s.rolePipelines.mu.Unlock()
	if !fenced {
		cur, _ := s.todoNow(todo.ID)
		for _, a := range cur.Agents {
			if a.SessionID == reviewer {
				t.Fatalf("fence cleared after failed unlink: released=%v dismissed=%v", a.ReleasedAt != nil, a.DismissedAt != nil)
			}
		}
		t.Fatal("fence set cleared after failed unlink")
	}

	s2 := newServiceOn(t, newFakeHub().withMachine(), st)
	enablePipelineOffline(t, s2)
	if err := s2.ensureTodosLoaded(t.Context()); err != nil {
		t.Fatal(err)
	}
	ix := proto.Interaction{ID: "ix-reload", MachineID: "box", SessionID: reviewer, Kind: proto.IxQuestion,
		Questions: []proto.Question{{Question: "x"}}}
	s2.InteractionRaised(t.Context(), InteractionRaised{Interaction: ix})

	ans, err := s2.reportToSupervisor(t.Context(), "box", reviewer,
		json.RawMessage(`{"kind":"question","text":"late after reload"}`), time.Now())
	if !errors.Is(err, errNoSupervisor) {
		t.Fatalf("reloaded reviewer report: %q err=%v, want errNoSupervisor", ans, err)
	}
	s2.reports.mu.Lock()
	pending := len(s2.reports.pending)
	s2.reports.mu.Unlock()
	if pending != 0 {
		t.Fatalf("reloaded fenced interaction created a pending report: %d", pending)
	}
}

// A space unlink physically removes the agent row: the pipeline record alone must still locate the original todo.
func TestRound3PipelineLookupIgnoresRemovedAgentRow(t *testing.T) {
	s, _, todo := releasedWriterFixture(t)
	// Simulate the space-unlink removal of the old writer from the cached membership.
	cur, ok := s.todoNow(todo.ID)
	if !ok {
		t.Fatal("todo missing")
	}
	cur.Agents = nil
	putTodo(s, cur)

	got, found := s.openPipelineTodoForSession(t.Context(), "server", "s00000001")
	if !found || got.ID != todo.ID {
		t.Fatalf("pipeline lookup after agent removal: %+v found=%v", got, found)
	}
}

// Multiple pipeline hits compare the real StageIndex, not the slice position.
func TestRound3PipelineLookupUsesStageIndex(t *testing.T) {
	s := newServiceOn(t, newFakeHub().withMachine(), newPipelineTestStore())
	enablePipeline(t, s, nil)
	mk := func(id string, stage int) Todo {
		todo := roleTestTodo(t, s, "Fix it", "server", "s00000001", "claude", "/wt/app")
		if _, err := s.createRolePipelineDocument(t.Context(), todo, assistantwire.RolePipelineStartRequest{
			Stages: []assistantwire.RolePipelineStage{{Role: "@dev", Prompt: "fix"}, {Role: "@review", Prompt: "review"}},
		}, time.Now()); err != nil {
			t.Fatal(err)
		}
		s.bindTestRoleStage(t.Context(), todo.ID, stage, "server", "s00000001", "claude", "", "/wt/app", false, true, time.Now())
		return todoNow(s, todo.ID)
	}
	low := mk("low", 0)
	high := mk("high", 1)
	got, found := s.openPipelineTodoForSession(t.Context(), "server", "s00000001")
	if !found || got.ID != high.ID {
		t.Fatalf("want stage-%d todo %s, got %s found=%v (low=%s)", 1, high.ID, got.ID, found, low.ID)
	}
}

// An active link appearing while the send is in flight is detected after delivery but must not rebind or mutate the
// newly active to-do: the delivered fact stays on the route resolved before the call.
func TestRound3SendBoundaryRechecksActiveLink(t *testing.T) {
	s, f, todo := releasedWriterFixture(t)
	f.setSessions("server", proto.Session{SessionID: "s00000001", MachineID: "server", Cwd: "/wt/app", Agent: "claude",
		Status: proto.StatusWorking, State: proto.StateWorking, StartedByPersona: true, UpdatedAt: time.Now()})
	newTodo, err := s.createTodo(t.Context(), "Fix it", "New work", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	newTodo.Agents = []TodoAgent{{MachineID: "server", SessionID: "s00000001", LinkedAt: time.Now().UTC()}}
	f.onSend = func(_ *fakeHub, a map[string]any) {
		if a["session_id"] == "s00000001" {
			putTodo(s, newTodo)
		}
	}
	res, err := runJSON(t, s, "conv1", "agent_send", map[string]any{
		"machine": "server", "session_id": "s00000001", "text": "note after new active link",
		"task": map[string]any{"title": "Fix it"},
	})
	if err != nil {
		t.Fatalf("agent_send: %v res=%s", err, res)
	}
	if !strings.Contains(res, todo.ID) || strings.Contains(res, newTodo.ID) {
		t.Fatalf("message must stay filed under the pre-send todo %s, got: %s", todo.ID, res)
	}
	old := todoNow(s, todo.ID)
	if old.ReopenedAt != nil || old.Supervision != nil && old.Supervision.State == reviewUserCheck {
		t.Fatalf("old todo was mutated: reopened=%v state=%v", old.ReopenedAt, old.Supervision.State)
	}
	gotNew := todoNow(s, newTodo.ID)
	if gotNew.ReopenedAt != nil || gotNew.Supervision != nil {
		t.Fatalf("newly active todo was reopened or modified without authorization: %+v", gotNew)
	}
}

// Long opinion and long check evidence (with met flag and artifact ids) reach the writer prompt untruncated.
func TestRound3LongReworkTextKeepsTailsAndArtifacts(t *testing.T) {
	s, f, todo := newSupervisedServiceOn(t, nil)
	reviewer := reachReviewerRunning(t, s, f, todo)
	note := strings.Repeat("n", 5000) + " note-tail-marker"
	evidence := strings.Repeat("e", 1500) + " evidence-tail-marker"
	raw, _ := json.Marshal(map[string]any{"todo_id": todo.ID, "verdict": reviewRework, "note": note,
		"checks": []map[string]any{{"index": 1, "met": false, "criterion": "tests", "evidence": evidence,
			"artifacts": []map[string]any{{"kind": "file", "machine_id": "box", "path": "/wt/app/marker-artifact-path"}}}}})
	before := len(startsOf(f))
	if reply, err := s.toolTaskReview(t.Context(), "conv1", raw); err != nil {
		t.Fatalf("rework failed: %v reply=%s", err, reply)
	}
	waitFor(t, "writer delivery", func() bool { return !slicesContainsAgent(todoNow(s, todo.ID).Agents, reviewer) })
	starts := startsOf(f)
	if len(starts) <= before {
		t.Fatalf("expected a writer start, got %d", len(starts)-before)
	}
	prompt, _ := starts[before]["prompt"].(string)
	for _, marker := range []string{"note-tail-marker", "evidence-tail-marker", "marker-artifact-path", "[not met]"} {
		if !strings.Contains(prompt, marker) {
			t.Fatalf("writer prompt missing %q; prompt len=%d tail=%q", marker, len(prompt), tailRunes(prompt, 200))
		}
	}
}

func tailRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}
