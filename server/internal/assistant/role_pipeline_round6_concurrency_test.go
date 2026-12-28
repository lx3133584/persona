//go:build !assistant_shard || assistant_task

package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/rolepipeline"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

type round6ConcurrentHost struct {
	personalHost
	links   atomic.Int32
	arrived atomic.Int32
	release chan struct{}
}

func (h *round6ConcurrentHost) Link(ctx context.Context, ss assistantwire.RolePipelineStageSession) error {
	h.links.Add(1)
	if h.arrived.Add(1) == 2 {
		close(h.release)
	}
	select {
	case <-h.release:
	case <-time.After(5 * time.Second):
		return context.DeadlineExceeded
	}
	return h.personalHost.Link(ctx, ss)
}

func round6DeliverySetup(t *testing.T) (*Service, *fakeHub, Todo, *assistantwire.RoleStageDelivery) {
	t.Helper()
	s, f, todo := newSupervisedServiceOn(t, managerDB(t))
	reviewer := reachReviewerRunning(t, s, f, todo)
	p := mustRolePipeline(t, s, todo.ID)
	now := time.Now()
	p.State, p.Current = assistantwire.RolePipelineStateRework, 0
	p.ReworkRounds = 1
	p.Reworks = append(p.Reworks, assistantwire.RolePipelineRework{FromStage: 1, ToStage: 0, Round: 1, At: now})
	p.Delivery = &assistantwire.RoleStageDelivery{Key: "round6-direct-key", PriorState: assistantwire.RolePipelineStateRework,
		Previous: assistantwire.RolePipelineSessionID(reviewer), Target: assistantwire.RolePipelineStageSession{StageIndex: 0, MachineID: "box", At: now}}
	if _, err := s.saveRolePipeline(t.Context(), p, p.Revision, now); err != nil {
		t.Fatal(err)
	}
	return s, f, todoNow(s, todo.ID), p.Delivery
}

func TestRound6ConcurrentDirectAndPollBindOnce(t *testing.T) {
	s, _, todo, op := round6DeliverySetup(t)
	h := &round6ConcurrentHost{personalHost: personalHost{s: s, t: todo}, release: make(chan struct{})}
	results := make(chan error, 2)
	for range 2 { // direct start reply and the poll can finish the same operation concurrently
		go func() {
			results <- rolepipeline.FinishDelivery(t.Context(), h, op, "late-writer", "claude", nil, time.Now())
		}()
	}
	success := 0
	for range 2 {
		if err := <-results; err == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("same delivery had %d successful finishes, want one", success)
	}
	if got := h.links.Load(); got > 1 {
		t.Fatalf("same delivery linked its target %d times", got)
	}
	if !slicesContainsAgent(todoNow(s, todo.ID).Agents, "late-writer") {
		t.Fatal("successful delivery did not link its writer")
	}
}

func TestRound6LateReceiptCannotPullSessionFromAnotherTodo(t *testing.T) {
	s, _, todo, op := round6DeliverySetup(t)
	other, err := s.createTodo(t.Context(), "Other task", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.linkTodoAgentMembership(t.Context(), other.ID, "box", "late-writer", other.Title, "/other", "claude", "", "test", "", todoAgentLinkMode{}); err != nil {
		t.Fatal(err)
	}
	before := todoNow(s, other.ID).Agents[0].LinkedAt
	err = rolepipeline.FinishDelivery(t.Context(), personalHost{s: s, t: todo}, op, "late-writer", "claude", nil, time.Now())
	if err == nil {
		t.Fatal("late receipt stole an already reassigned session")
	}
	got := todoNow(s, other.ID)
	if len(got.Agents) != 1 || got.Agents[0].ReleasedAt != nil || got.Agents[0].DismissedAt != nil || !got.Agents[0].LinkedAt.Equal(before) {
		t.Fatalf("other todo's link generation changed: %+v", got.Agents)
	}
	if slicesContainsAgent(todoNow(s, todo.ID).Agents, "late-writer") {
		t.Fatal("late writer was pulled back to the old pipeline todo")
	}
}

type round6RebindReviewStore struct {
	*db.DB
	s      *Service
	todoID string
	once   atomic.Bool
}

func (st *round6RebindReviewStore) PutTodoSupervision(ctx context.Context, row db.TodoSupervisionRow) error {
	if err := st.DB.PutTodoSupervision(ctx, row); err != nil {
		return err
	}
	if row.StateGuard.RolePipeline != nil && row.StateGuard.RolePipeline.Active && st.once.CompareAndSwap(false, true) {
		st.s.todos.writing.Lock()
		defer st.s.todos.writing.Unlock()
		// Commit the link without dispatching another stage: the intended interleaving is after the review
		// transaction commits and before applyPipelineReworkWrite publishes its post-commit actions.
		return st.s.writeTodoAgentMembership(ctx, st.todoID, "box", "new-reviewer", "Fix it", "/code/app", "claude", "", "test", "", todoAgentLinkMode{})
	}
	return nil
}

func TestRound6ReworkUsesObservedReviewerAfterReplacement(t *testing.T) {
	st := &round6RebindReviewStore{DB: managerDB(t)}
	s, f, todo := newSupervisedServiceOn(t, st)
	st.s, st.todoID = s, todo.ID
	oldReviewer := reachReviewerRunning(t, s, f, todo)
	f.setSessions("box", proto.Session{SessionID: "new-reviewer", MachineID: "box", Cwd: "/code/app", Agent: "claude",
		Status: proto.StatusWorking, State: proto.StateWorking, StartedByPersona: true, UpdatedAt: time.Now()})
	if _, err := counterRework(t, s, todo.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "writer after reviewer replacement", func() bool { return mustRolePipeline(t, s, todo.ID).Delivery == nil })
	if !slicesContainsAgent(todoNow(s, todo.ID).Agents, "new-reviewer") {
		t.Fatal("rework stopped/released the newly assigned reviewer instead of the observed old one")
	}
	var interrupted []string
	f.mu.Lock()
	for _, call := range f.calls {
		if call.Method != "session.interrupt" {
			continue
		}
		var params map[string]any
		_ = json.Unmarshal(call.Params, &params)
		if sid, _ := params["session_id"].(string); sid != "" {
			interrupted = append(interrupted, sid)
		}
	}
	f.mu.Unlock()
	for _, sid := range interrupted {
		if sid == "new-reviewer" {
			t.Fatalf("new reviewer was interrupted: %v", interrupted)
		}
	}
	foundOld := false
	for _, sid := range interrupted {
		foundOld = foundOld || sid == oldReviewer
	}
	if !foundOld {
		t.Fatalf("observed old reviewer was not interrupted: %v", interrupted)
	}
}

type round6FollowupBlockStore struct {
	*db.DB
	todoID  string
	armed   atomic.Bool
	entered chan struct{}
	allow   chan struct{}
}

func (st *round6FollowupBlockStore) PutTodoSupervision(ctx context.Context, row db.TodoSupervisionRow) error {
	if st.armed.Load() && row.TodoID == st.todoID {
		st.armed.Store(false)
		close(st.entered)
		<-st.allow
	}
	return st.DB.PutTodoSupervision(ctx, row)
}

func TestRound6StorelessLedgerAndPipelineConflictAreAtomic(t *testing.T) {
	s, f, todo := newSupervisedServiceOn(t, nil)
	reviewer := reachReviewerRunning(t, s, f, todo)
	s.rolePipelineMemoryCommitHook = func() {
		s.rolePipelineMemoryCommitHook = nil
		p := mustRolePipeline(t, s, todo.ID)
		_, _, err := s.applyRolePipelineReceipt(t.Context(), todo.ID, assistantwire.RolePipelineReceipt{
			StageIndex: 1, Kind: assistantwire.RoleReceiptDone, Head: strings.Repeat("a", 40), Verdict: "pass",
		}, p.Revision, time.Now())
		if err != nil {
			t.Fatal(err)
		}
	}
	reply, err := counterRework(t, s, todo.ID)
	if err == nil {
		t.Fatalf("competing receipt was not returned as a conflict: %s", reply)
	}
	if got := todoNow(s, todo.ID).Supervision.Round; got != 0 {
		t.Fatalf("failed storeless commit counted supervision round %d", got)
	}
	if got := mustRolePipeline(t, s, todo.ID).ReworkRounds; got != 0 {
		t.Fatalf("failed storeless commit counted pipeline rework %d", got)
	}
	if strings.Contains(reply, "returned the findings") {
		t.Fatalf("failed commit reported a completed return: %s", reply)
	}
	_ = reviewer
}

func TestRound6MixedStoreReworkPersistsPipeline(t *testing.T) {
	st := &pipelinePlanStore{profileTaskStore: &profileTaskStore{memStore: &memStore{}, plans: map[string]db.TaskPlanRow{}}, rp: newPipelineTestStore()}
	s, f, todo := newSupervisedServiceOn(t, st)
	reachReviewerRunning(t, s, f, todo)
	if _, err := counterRework(t, s, todo.ID); err != nil {
		t.Fatal(err)
	}
	row, err := st.rp.TodoRolePipeline(t.Context(), todo.ID)
	if err != nil {
		t.Fatal(err)
	}
	var stored assistantwire.RolePipeline
	if err := json.Unmarshal(row.Pipeline, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.ReworkRounds != 1 {
		t.Fatalf("independent pipeline store did not persist the rework: rounds=%d", stored.ReworkRounds)
	}
}

func TestRound6PreboundReceiptKeepsTargetLinkGeneration(t *testing.T) {
	s, f, todo := newSupervisedServiceOn(t, managerDB(t))
	reviewer := reachReviewerRunning(t, s, f, todo)
	p := mustRolePipeline(t, s, todo.ID)
	before, ok := s.todoNow(todo.ID)
	if !ok {
		t.Fatal("todo missing")
	}
	var linkedAt time.Time
	for _, a := range before.Agents {
		if a.SessionID == reviewer {
			linkedAt = a.LinkedAt
		}
	}
	if linkedAt.IsZero() {
		t.Fatal("active reviewer link missing")
	}
	now := time.Now()
	p.Delivery = &assistantwire.RoleStageDelivery{Key: "prebound-key", PriorState: assistantwire.RolePipelineRunning,
		Target: assistantwire.RolePipelineStageSession{StageIndex: p.Current, MachineID: "box", SessionID: assistantwire.RolePipelineSessionID(reviewer), At: now}}
	if _, err := s.saveRolePipeline(t.Context(), p, p.Revision, now); err != nil {
		t.Fatal(err)
	}
	if err := rolepipeline.FinishDelivery(t.Context(), personalHost{s: s, t: before}, p.Delivery,
		assistantwire.RolePipelineSessionID(reviewer), "", nil, now); err != nil {
		t.Fatal(err)
	}
	after := todoNow(s, todo.ID)
	found := false
	for _, a := range after.Agents {
		if a.SessionID == reviewer {
			found = true
			if !a.LinkedAt.Equal(linkedAt) {
				t.Fatalf("pre-bound receipt rotated LinkedAt: before=%s after=%s", linkedAt, a.LinkedAt)
			}
		}
	}
	if !found {
		t.Fatal("pre-bound receipt lost its reviewer membership")
	}
}

func TestRound6FollowupWriteSerializesWithRelink(t *testing.T) {
	st := &round6FollowupBlockStore{DB: managerDB(t), entered: make(chan struct{}), allow: make(chan struct{})}
	s, _, todo := newSupervisedServiceOn(t, st)
	current := todoNow(s, todo.ID)
	route := taskFollowupRef{todoID: todo.ID, linkedAt: current.Agents[0].LinkedAt}
	other, err := s.createTodo(t.Context(), "Different work", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	other.Supervision = &Supervision{Supervisor: "conv1"}
	putTodo(s, other)
	st.todoID = todo.ID
	st.armed.Store(true)
	noteDone := make(chan struct{})
	go func() {
		s.noteTaskFollowup(t.Context(), "conv1", "box", "s1", route)
		close(noteDone)
	}()
	select {
	case <-st.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("follow-up did not reach its database write")
	}
	rebindDone := make(chan struct{})
	go func() {
		_ = s.linkTodoAgentMembership(t.Context(), other.ID, "box", "s1", other.Title, "/other", "claude", "", "test", "", todoAgentLinkMode{})
		close(rebindDone)
	}()
	select {
	case <-rebindDone:
		close(st.allow)
		<-noteDone
		t.Fatal("relink crossed the follow-up write boundary")
	case <-time.After(100 * time.Millisecond):
		// Expected: the relink waits for the membership writer held by the follow-up commit.
	}
	close(st.allow)
	select {
	case <-noteDone:
	case <-time.After(5 * time.Second):
		t.Fatal("follow-up did not finish")
	}
	select {
	case <-rebindDone:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked relink did not finish after the follow-up")
	}
	if todoNow(s, todo.ID).Supervision.FollowedUpAt == nil {
		t.Fatal("validated original route lost its follow-up")
	}
	if got := todoNow(s, other.ID).Supervision.FollowedUpAt; got != nil {
		t.Fatalf("new todo was incorrectly marked followed up: %v", got)
	}
}
