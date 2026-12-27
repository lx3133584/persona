//go:build !assistant_shard || assistant_task

package assistant

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// reachReviewerRunning walks the two-stage investigation -> review pipeline to the point where the read-only
// reviewer session is active and has not handed its verdict back.
func reachReviewerRunning(t *testing.T, s *Service, f *fakeHub, todo Todo) string {
	t.Helper()
	ctx := t.Context()
	agentTurn(s, f, proto.StatusWorking, "", 0)
	s.saveTestPipelineForTest(t, todo, []assistantwire.RolePipelineStage{
		{Role: "@dev", Prompt: "fix"}, {Role: "@review", Prompt: "review"},
	})
	s.bindTestRoleStage(ctx, todo.ID, 0, "box", "s1", "claude", "", "/code/app", false, true, time.Now())
	head := strings.Repeat("a", 40)
	if _, err := s.reportToSupervisor(ctx, "box", "s1", json.RawMessage(
		`{"kind":"done","text":"fixed","head":"`+head+`"}`), time.Now()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the independent reviewer starts", func() bool {
		active, ok := rolePipelineAgent(todoNow(s, todo.ID))
		return ok && active.SessionID != "s1" && mustRolePipeline(t, s, todo.ID).Delivery == nil
	})
	reviewer, ok := rolePipelineAgent(todoNow(s, todo.ID))
	if !ok {
		t.Fatal("reviewer is not linked")
	}
	// Keep the reviewer session live in the node listing, as it is in production while its turn runs.
	f.setSessions("box", proto.Session{SessionID: reviewer.SessionID, MachineID: "box", Cwd: "/code/app",
		Agent: "claude", Status: proto.StatusWorking, State: proto.StateWorking, UpdatedAt: time.Now()})
	return reviewer.SessionID
}

func (s *Service) saveTestPipelineForTest(t *testing.T, todo Todo, stages []assistantwire.RolePipelineStage) {
	t.Helper()
	enablePipelineOffline(t, s)
	saveTestPipeline(t, s, todo, stages)
}

// The reviewer has not returned when the supervisor reworks: the pipeline rewinds to production, the note is not sent
// to the review session, the to-do stays the same, and a late reviewer receipt cannot move the document.
func TestRolePipelineEarlyReworkBeforeReviewReturnsToWriter(t *testing.T) {
	s, f, todo := newSupervisedServiceOn(t, nil)
	reviewer := reachReviewerRunning(t, s, f, todo)

	sentBefore := len(sentToAgent(f))
	startsBefore := len(startsOf(f))
	raw, _ := json.Marshal(map[string]any{"todo_id": todo.ID, "verdict": reviewRework, "note": "the timer still leaks"})
	reply, err := s.toolTaskReview(t.Context(), "conv1", raw)
	if err != nil {
		t.Fatalf("early rework failed: %v reply=%s", err, reply)
	}
	if !strings.Contains(reply, "previous producing stage") {
		t.Fatalf("reply should explain pipeline routing: %s", reply)
	}

	p := mustRolePipeline(t, s, todo.ID)
	if p.State != assistantwire.RolePipelineStateRework || p.Current != 0 || p.ReworkRounds != 1 {
		t.Fatalf("pipeline after early rework = %s/%d rounds=%d", p.State, p.Current, p.ReworkRounds)
	}
	if len(p.Reworks) != 1 || p.Reworks[0].FromStage != 1 || p.Reworks[0].ToStage != 0 {
		t.Fatalf("rework record = %+v", p.Reworks)
	}
	if got := onlyTodo(s); got.ID != todo.ID {
		t.Fatalf("early rework created a to-do: %+v", got)
	}
	// The writer stage is handed off (a fresh worker in the existing worktree); the reviewer is released.
	waitFor(t, "the producing stage handoff", func() bool {
		cur := todoNow(s, todo.ID)
		active, ok := rolePipelineAgent(cur)
		return ok && active.SessionID != reviewer && !slicesContainsAgent(cur.Agents, reviewer) &&
			mustRolePipeline(t, s, todo.ID).Delivery == nil
	})
	if got := sentToAgent(f); len(got) != sentBefore {
		t.Fatalf("reviewer received an ordinary send after pipeline rework: %v", got[sentBefore:])
	}
	if starts := startsOf(f); len(starts) <= startsBefore {
		t.Fatalf("expected a producing-stage worker start, got %+v", starts[startsBefore:])
	}
	for _, a := range f.agentSent[sentBefore:] {
		if a["session_id"] == reviewer || strings.Contains(agentWords(a), "timer still leaks") {
			t.Fatalf("the review session received the rework note: %v", a)
		}
	}

	// A late conclusion from the old reviewer changes nothing.
	before := mustRolePipeline(t, s, todo.ID)
	answer, reportErr := s.reportToSupervisor(t.Context(), "box", reviewer, json.RawMessage(
		`{"kind":"done","text":"passed late","head":"`+strings.Repeat("a", 40)+`","verdict":"pass"}`), time.Now())
	if reportErr == nil && !strings.Contains(answer, "only the current stage worker") && !strings.Contains(answer, "Nobody receives") {
		t.Fatalf("late reviewer report was not refused: %q", answer)
	}
	after := mustRolePipeline(t, s, todo.ID)
	if after.State != before.State || after.Current != before.Current || after.ReworkRounds != before.ReworkRounds || len(after.Reworks) != len(before.Reworks) {
		t.Fatalf("late review receipt changed the pipeline: before=%s/%d/%d after=%s/%d/%d",
			before.State, before.Current, before.ReworkRounds, after.State, after.Current, after.ReworkRounds)
	}
}

// While a stage handoff claims the pipeline, a rework is refused before any ledger write: no round counted, nothing sent.
func TestRolePipelineEarlyReworkBusyDuringDelivery(t *testing.T) {
	s, f, todo := newSupervisedServiceOn(t, nil)
	reachReviewerRunning(t, s, f, todo)
	p := mustRolePipeline(t, s, todo.ID)
	p.Delivery = &assistantwire.RoleStageDelivery{Key: "op-busy", Target: assistantwire.RolePipelineStageSession{StageIndex: p.Current}}
	saved, err := s.saveRolePipeline(t.Context(), p, p.Revision, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	_ = saved

	sentBefore := len(sentToAgent(f))
	startsBefore := len(startsOf(f))
	raw, _ := json.Marshal(map[string]any{"todo_id": todo.ID, "verdict": reviewRework, "note": "retry me"})
	_, err = s.toolTaskReview(t.Context(), "conv1", raw)
	if err == nil || !strings.Contains(err.Error(), "handing a stage over") {
		t.Fatalf("busy rework err = %v, want handoff-busy error", err)
	}
	cur := todoNow(s, todo.ID)
	if cur.Supervision != nil && cur.Supervision.Round != 0 {
		t.Fatalf("busy rework counted a supervision round: %d", cur.Supervision.Round)
	}
	if len(cur.Supervision.Reviews) != 0 {
		t.Fatalf("busy rework appended a review: %+v", cur.Supervision.Reviews)
	}
	after := mustRolePipeline(t, s, todo.ID)
	if after.ReworkRounds != 0 || after.Current != 1 || after.State != assistantwire.RolePipelineRunning {
		t.Fatalf("busy rework mutated the pipeline: %s/%d rounds=%d", after.State, after.Current, after.ReworkRounds)
	}
	if len(sentToAgent(f)) != sentBefore || len(startsOf(f)) != startsBefore {
		t.Fatalf("busy rework sent or started work: sends=%d starts=%d", len(sentToAgent(f)), len(startsOf(f)))
	}
}

// A review that is itself the first stage has no earlier step: refuse clearly instead of messaging the review session.
func TestRolePipelineEarlyReworkWithoutPreviousStage(t *testing.T) {
	s, f, todo := newSupervisedServiceOn(t, nil)
	agentTurn(s, f, proto.StatusWorking, "", 0)
	s.saveTestPipelineForTest(t, todo, []assistantwire.RolePipelineStage{{Role: "@review", Prompt: "review"}})
	s.bindTestRoleStage(t.Context(), todo.ID, 0, "box", "s1", "claude", "", "/code/app", true, false, time.Now())

	sentBefore := len(sentToAgent(f))
	raw, _ := json.Marshal(map[string]any{"todo_id": todo.ID, "verdict": reviewRework, "note": "nothing to return to"})
	_, err := s.toolTaskReview(t.Context(), "conv1", raw)
	if err == nil || !strings.Contains(err.Error(), "first stage") {
		t.Fatalf("no-target rework err = %v", err)
	}
	cur := todoNow(s, todo.ID)
	if cur.Supervision != nil && cur.Supervision.Round != 0 {
		t.Fatalf("no-target rework counted a round: %d", cur.Supervision.Round)
	}
	if p := mustRolePipeline(t, s, todo.ID); p.ReworkRounds != 0 || p.Current != 0 {
		t.Fatalf("no-target rework mutated pipeline: %+v", p)
	}
	if len(sentToAgent(f)) != sentBefore {
		t.Fatalf("no-target rework sent a message: %v", sentToAgent(f)[sentBefore:])
	}
}

func slicesContainsAgent(agents []TodoAgent, sessionID string) bool {
	for _, a := range agents {
		if a.SessionID == sessionID && a.ReleasedAt == nil && a.DismissedAt == nil {
			return true
		}
	}
	return false
}

// agent_send with task parameters to a released previous-stage session files under the original open to-do: one
// delivery, no duplicate card, and the pipeline is not rewound.
func TestAgentSendTaskToReleasedStageSessionAttachesToOpenTodo(t *testing.T) {
	s, f, todo := releasedWriterFixture(t)
	ctx := t.Context()
	f.setSessions("server", proto.Session{SessionID: "s00000001", MachineID: "server", Cwd: "/wt/app", Agent: "claude",
		Status: proto.StatusWorking, State: proto.StateWorking, StartedByPersona: true, UpdatedAt: time.Now()})

	before := mustRolePipeline(t, s, todo.ID)
	res, err := runJSON(t, s, "conv1", "agent_send", map[string]any{
		"machine": "server", "session_id": "s00000001", "text": "please keep going",
		"task": map[string]any{"title": "Fix it"},
	})
	if err != nil {
		t.Fatalf("agent_send task failed: %v res=%s", err, res)
	}
	if !strings.Contains(res, todo.ID) || !strings.Contains(res, "no new task was made") {
		t.Fatalf("receipt should name the existing to-do: %s", res)
	}
	if !strings.Contains(res, "pipeline was not rewound") {
		t.Fatalf("receipt should state the pipeline was not rewound: %s", res)
	}
	if got := onlyTodo(s); got.ID != todo.ID {
		t.Fatalf("agent_send created a second to-do: %+v", got)
	}
	sent := f.agentSent
	if len(sent) != 1 || sent[0]["session_id"] != "s00000001" || !strings.Contains(agentWords(sent[0]), "please keep going") {
		t.Fatalf("expected exactly one delivery to s0, got %+v", sent)
	}
	after := mustRolePipeline(t, s, todo.ID)
	if after.State != before.State || after.Current != before.Current || after.ReworkRounds != before.ReworkRounds ||
		len(after.Reworks) != len(before.Reworks) {
		t.Fatalf("agent_send rewound the pipeline: before %s/%d/%d after %s/%d/%d",
			before.State, before.Current, before.ReworkRounds, after.State, after.Current, after.ReworkRounds)
	}

	// Another conversation cannot file a task under it.
	am := Device{ID: "server", Name: "Box", Reachable: true}
	sess := proto.Session{SessionID: "s00000001", Status: proto.StatusWorking}
	if err := s.sendTaskAllowed(ctx, "other-chat", am, sess, sendTask{Title: "Fix it"}, "x"); err == nil {
		t.Fatal("another conversation was allowed to attach to the pipeline to-do")
	}
}

// An active link to a later to-do wins over the old pipeline's recorded stage session: the send is filed under that
// active to-do, not the pipeline's still-open card.
func TestAgentSendTaskToActiveTodoWinsOverPipelineHistory(t *testing.T) {
	s, f, x := releasedWriterFixture(t)
	y := roleTestTodo(t, s, "Fix it", "server", "s00000001", "claude", "/wt/app")
	if y.ID == x.ID {
		t.Fatal("fixture reused the pipeline to-do")
	}
	f.setSessions("server", proto.Session{SessionID: "s00000001", MachineID: "server", Cwd: "/wt/app", Agent: "claude",
		Status: proto.StatusWorking, State: proto.StateWorking, StartedByPersona: true, UpdatedAt: time.Now()})

	res, err := runJSON(t, s, "conv1", "agent_send", map[string]any{
		"machine": "server", "session_id": "s00000001", "text": "continue on the active task",
		"task": map[string]any{"title": "Fix it"},
	})
	if err != nil {
		t.Fatalf("agent_send failed: %v res=%s", err, res)
	}
	if !strings.Contains(res, y.ID) || strings.Contains(res, x.ID) {
		t.Fatalf("message should file under active todo %s, got: %s", y.ID, res)
	}
	if strings.Contains(res, "pipeline was not rewound") {
		t.Fatalf("the active to-do path must not be labelled a pipeline attachment: %s", res)
	}
	if sent := f.agentSent; len(sent) != 1 || sent[0]["session_id"] != "s00000001" {
		t.Fatalf("expected one delivery, got %+v", sent)
	}
}

// Once the original to-do is closed, agent_send with task keeps the old adoption behavior: a new to-do is made.
func TestAgentSendTaskToClosedStageTodoCreatesNewTask(t *testing.T) {
	s, f, todo := releasedWriterFixture(t)
	done := time.Now()
	closed := todo
	closed.DoneAt = &done
	putTodo(s, closed)
	s.todos.mu.Lock()
	delete(s.todos.activeBySession, [2]string{"server", "s00000001"})
	s.todos.mu.Unlock()
	f.setSessions("server", proto.Session{SessionID: "s00000001", MachineID: "server", Cwd: "/wt/app", Agent: "claude",
		Status: proto.StatusIdle, State: proto.StateIdle, StartedByPersona: true, UpdatedAt: time.Now()})

	res, err := runJSON(t, s, "conv1", "agent_send", map[string]any{
		"machine": "server", "session_id": "s00000001", "text": "new work",
		"task": map[string]any{"title": "Fix it"},
	})
	if err != nil {
		t.Fatalf("agent_send on a closed to-do failed: %v res=%s", err, res)
	}
	if strings.Contains(res, "no new task was made") {
		t.Fatalf("closed to-do should adopt a new task, got: %s", res)
	}
	if got := onlyTodo(s); got.ID == todo.ID {
		t.Fatalf("expected a new to-do, still only %s", todo.ID)
	}
	if len(sentToAgent(f)) != 1 {
		t.Fatalf("expected one delivery, got %+v", sentToAgent(f))
	}
}

// Without task parameters the plain send keeps its old behavior and never adopts a to-do.
func TestAgentSendWithoutTaskToReleasedStageSessionSendsOnly(t *testing.T) {
	s, f, todo := releasedWriterFixture(t)
	f.setSessions("server", proto.Session{SessionID: "s00000001", MachineID: "server", Cwd: "/wt/app", Agent: "claude",
		Status: proto.StatusWorking, State: proto.StateWorking, StartedByPersona: true, UpdatedAt: time.Now()})
	res, err := runJSON(t, s, "conv1", "agent_send", map[string]any{
		"machine": "server", "session_id": "s00000001", "text": "plain note",
	})
	if err != nil {
		t.Fatalf("plain agent_send failed: %v res=%s", err, res)
	}
	if strings.Contains(res, "no new task") {
		t.Fatalf("plain send should not file a task: %s", res)
	}
	if got := onlyTodo(s); got.ID != todo.ID {
		t.Fatalf("plain send created a to-do: %+v", got)
	}
	if sent := f.agentSent; len(sent) != 1 || sent[0]["session_id"] != "s00000001" {
		t.Fatalf("unexpected sends: %+v", sent)
	}
}

// releasedWriterFixture builds an open pipeline to-do whose writer stage session s0 was unlinked during the
// writer -> review handoff; the review stage is current.
func releasedWriterFixture(t *testing.T) (*Service, *fakeHub, Todo) {
	t.Helper()
	f := newFakeHub().withMachine()
	s := newServiceOn(t, f, newPipelineTestStore())
	enablePipeline(t, s, nil)
	todo := roleTestTodo(t, s, "Fix it", "server", "s00000001", "claude", "/wt/app")
	head := strings.Repeat("a", 40)
	if _, err := s.createRolePipelineDocument(t.Context(), todo, assistantwire.RolePipelineStartRequest{
		Stages: []assistantwire.RolePipelineStage{
			{Role: "@dev", Prompt: "fix"}, {Role: "@review", Prompt: "review"},
		},
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.applyRolePipelineReceipt(t.Context(), todo.ID, assistantwire.RolePipelineReceipt{
		StageIndex: 0, Kind: assistantwire.RoleReceiptDone, Head: head,
	}, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	s.bindTestRoleStage(t.Context(), todo.ID, 0, "server", "s00000001", "claude", "", "/wt/app", false, true, time.Now())
	s.bindTestRoleStage(t.Context(), todo.ID, 1, "server", "s10000001", "claude", "", "/wt/app", true, false, time.Now())
	s.releaseRoleStageAgent(t.Context(), todo.ID, "server", "s00000001")
	return s, f, todoNow(s, todo.ID)
}
