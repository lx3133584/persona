//go:build !assistant_shard || assistant_task

package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

type round5SendsOutHookStore struct {
	*db.DB
	onSendsOut func()
}

func (s *round5SendsOutHookStore) PutSetting(ctx context.Context, key string, value any) error {
	if err := s.DB.PutSetting(ctx, key, value); err != nil {
		return err
	}
	if key == sendsOutKey && s.onSendsOut != nil {
		hook := s.onSendsOut
		s.onSendsOut = nil
		hook()
	}
	return nil
}

// The task was still open when handTask resolved it, then became accepted before resumeAndSend created
// its sendsOut note. A revalidation refusal must answer that note instead of leaving a phantom send out.
func TestRound5RefusedResumeSettlesAcceptedSendNote(t *testing.T) {
	st := &round5SendsOutHookStore{DB: managerDB(t)}
	s, f, accepted := acceptedPlanTask(t, st)
	c := stoppedBoxAgent(longAgent)
	c.StartedByPersona = true
	resumingNode(f) // a setup failure must return a safe fake response rather than panic the test process
	am := Device{ID: "box", Name: "Box", Reachable: true}
	h := &handedTask{todo: accepted, self: "conv1", supervisor: "conv1", task: sendTask{Title: accepted.Title},
		run: SessionRef{MachineID: "box", SessionID: longAgent}}
	other, err := s.createTodo(t.Context(), "Different work", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	st.onSendsOut = func() {
		other.Agents = []TodoAgent{{MachineID: "box", SessionID: longAgent, LinkedAt: time.Now()}}
		putTodo(s, other)
	}
	_, err = s.resumeAndSend(t.Context(), "conv1", am, c,
		map[string]any{"session_id": longAgent, "text": "more work"}, "test", "more work", "", h)
	if err == nil || !strings.Contains(err.Error(), "Different work") {
		t.Fatalf("test setup did not refuse the changed task: %v", err)
	}
	s.tasks.mu.Lock()
	out := s.tasks.sendsOut[[2]string{"box", longAgent}]
	remaining := 0
	if out != nil {
		remaining = len(out.notes)
	}
	s.tasks.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("refused send left %d unanswered sendsOut notes", remaining)
	}
}

func TestRound5RefusedSecondResumeSendSettlesAcceptedNote(t *testing.T) {
	s, f, accepted := acceptedPlanTask(t, nil)
	c := stoppedBoxAgent(longAgent)
	c.StartedByPersona = true
	c.ContextTokens, c.ContextWindow = 190000, 200000 // force the compact-then-send second revalidation
	am := Device{ID: "box", Name: "Box", Reachable: true}
	h := &handedTask{todo: accepted, self: "conv1", supervisor: "conv1", task: sendTask{Title: accepted.Title},
		run: SessionRef{MachineID: "box", SessionID: longAgent}}
	other, err := s.createTodo(t.Context(), "Different work", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	f.answerNode(DeviceSessionStart, func(_ string, _ json.RawMessage) (any, error) {
		other.Agents = []TodoAgent{{MachineID: "box", SessionID: longAgent, LinkedAt: time.Now()}}
		putTodo(s, other) // after the first check, before the compacted text's second check
		return map[string]any{"session": proto.Session{SessionID: longAgent, Agent: "claude", Status: proto.StatusIdle}}, nil
	})
	_, err = s.resumeAndSend(t.Context(), "conv1", am, c,
		map[string]any{"session_id": longAgent, "text": "more work"}, "test", "more work", "", h)
	if err == nil || !strings.Contains(err.Error(), "Different work") {
		t.Fatalf("second revalidation did not refuse the changed task: %v", err)
	}
	s.tasks.mu.Lock()
	out := s.tasks.sendsOut[[2]string{"box", longAgent}]
	remaining := 0
	if out != nil {
		remaining = len(out.notes)
	}
	s.tasks.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("second revalidation refusal left %d unanswered sendsOut notes", remaining)
	}
}

func TestRound5FailedReworkReceiptDoesNotPromiseUnpersistedState(t *testing.T) {
	words := pipelineReworkDeliveryWords(roleDispatchFailed)
	if strings.Contains(words, "marked needs_user") || strings.Contains(words, "failure is reported") {
		t.Fatalf("failed handoff receipt claims state/notification without proving either: %s", words)
	}
}

func TestRound5FirstProducingReworkKeepsCurrentWorker(t *testing.T) {
	s, f, todo := newSupervisedServiceOn(t, nil)
	agentTurn(s, f, proto.StatusWorking, "", 0)
	s.saveTestPipelineForTest(t, todo, []assistantwire.RolePipelineStage{{Role: "@dev", Prompt: "fix"}})
	s.bindTestRoleStage(t.Context(), todo.ID, 0, "box", "s1", "claude", "", "/code/app", false, true, time.Now())
	p := mustRolePipeline(t, s, todo.ID)
	if _, _, err := s.applyRolePipelineReceipt(t.Context(), todo.ID, assistantwire.RolePipelineReceipt{
		StageIndex: 0, Kind: assistantwire.RoleReceiptBlocked, Summary: "need another pass",
	}, p.Revision, time.Now()); err != nil {
		t.Fatal(err)
	}
	f.setSessions("box", proto.Session{SessionID: "s1", MachineID: "box", Cwd: "/code/app", Agent: "claude",
		Status: proto.StatusWorking, State: proto.StateWorking, StartedByPersona: true, UpdatedAt: time.Now()})
	startsBefore := len(startsOf(f))
	reply, err := counterRework(t, s, todo.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "in-place producing rework", func() bool { return mustRolePipeline(t, s, todo.ID).Delivery == nil })
	got := mustRolePipeline(t, s, todo.ID)
	if got.Current != 0 || got.ReworkRounds != 1 || got.State != assistantwire.RolePipelineStateRework {
		t.Fatalf("unexpected in-place rework state: %+v", got)
	}
	if s.roleStageSessionFenced(t.Context(), todo.ID, "box", "s1") || !slicesContainsAgent(todoNow(s, todo.ID).Agents, "s1") {
		t.Fatal("the current producing worker was fenced as if it were an old reviewer")
	}
	if len(startsOf(f)) != startsBefore {
		t.Fatal("an in-place rework unnecessarily started a replacement worker")
	}
	if sent := sentToAgent(f); len(sent) == 0 || !strings.Contains(sent[len(sent)-1], "counter check") {
		t.Fatalf("current worker did not receive the rework note: %v", sent)
	}
	if !strings.Contains(reply, "current producing stage") || strings.Contains(reply, "old review session") ||
		strings.Contains(reply, "previous producing stage") {
		t.Fatalf("in-place rework receipt claims a reviewer cleanup that never happened: %s", reply)
	}
}

func TestRound5LegacyReworkKeepsFenceWithoutStageSessions(t *testing.T) {
	s, _, todo := releasedWriterFixture(t)
	reviewer := "s10000001"
	rwAt := time.Now().Add(time.Minute)
	p := mustRolePipeline(t, s, todo.ID)
	p.StageSessions = nil // legacy document predates stage-session recording
	p.State, p.Current = assistantwire.RolePipelineStateRework, 0
	p.Reworks = append(p.Reworks, assistantwire.RolePipelineRework{FromStage: 1, ToStage: 0, Round: 1, At: rwAt})
	if _, err := s.saveRolePipeline(t.Context(), p, p.Revision, time.Now()); err != nil {
		t.Fatal(err)
	}
	cur := todoNow(s, todo.ID)
	cur.Agents = append(cur.Agents, TodoAgent{MachineID: "server", SessionID: reviewer, LinkedAt: rwAt.Add(-time.Minute)})
	putTodo(s, cur)
	s.fenceRoleStageSession(todo.ID, "server", reviewer)
	if !s.roleStageSessionFenced(t.Context(), todo.ID, "server", reviewer) {
		t.Fatal("missing legacy history was mistaken for a legal reassignment and cleared the fence")
	}
}

// Recording the current reviewer into the existing StageSessions history at the rework commit keeps the
// fence durable after a restart, without adding a wire field or a migration for legacy documents.
func TestRound5LegacyReworkRecordsReviewSession(t *testing.T) {
	s, f, todo := newSupervisedServiceOn(t, nil)
	reviewer := reachReviewerRunning(t, s, f, todo)
	p := mustRolePipeline(t, s, todo.ID)
	p.StageSessions = nil
	if _, err := s.saveRolePipeline(t.Context(), p, p.Revision, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := counterRework(t, s, todo.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "legacy writer handoff", func() bool {
		return !slicesContainsAgent(todoNow(s, todo.ID).Agents, reviewer) && mustRolePipeline(t, s, todo.ID).Delivery == nil
	})
	got := mustRolePipeline(t, s, todo.ID)
	for _, ss := range got.StageSessions {
		if ss.StageIndex == 1 && string(ss.SessionID) == reviewer {
			return
		}
	}
	t.Fatalf("legacy rework did not persist the old reviewer identity: %+v", got.StageSessions)
}

func TestRound5InPlacePrepareFailureKeepsCurrentWorker(t *testing.T) {
	s, f, todo := newSupervisedServiceOn(t, nil)
	agentTurn(s, f, proto.StatusWorking, "", 0)
	s.saveTestPipelineForTest(t, todo, []assistantwire.RolePipelineStage{{Role: "@dev", Prompt: "fix"}})
	s.bindTestRoleStage(t.Context(), todo.ID, 0, "box", "s1", "claude", "", "/code/app", false, true, time.Now())
	p := mustRolePipeline(t, s, todo.ID)
	p.State = assistantwire.RolePipelineStateRework
	p.Reworks = []assistantwire.RolePipelineRework{{FromStage: 0, ToStage: 0, Round: 1, At: time.Now()}}
	p.HotSwaps = []assistantwire.RolePipelineHotSwap{{StageIndex: 0, ToRole: "@dev", Runtime: "missing-runtime", HandoffSent: false}}
	if _, err := s.saveRolePipeline(t.Context(), p, p.Revision, time.Now()); err != nil {
		t.Fatal(err)
	}
	if status := s.handoffRoleStage(t.Context(), todoNow(s, todo.ID), p, 0); status != roleDispatchFailed {
		t.Fatalf("test setup: invalid runtime did not fail preparation: %s", status)
	}
	if !slicesContainsAgent(todoNow(s, todo.ID).Agents, "s1") {
		t.Fatal("in-place prepare failure detached the current producing worker")
	}
	if got := mustRolePipeline(t, s, todo.ID); got.State != assistantwire.RolePipelineNeedsUser {
		t.Fatalf("prepare failure was not recorded as needs_user: %s", got.State)
	}
}

func TestRound5ReleaseRetryCompletesBlockedSettlement(t *testing.T) {
	st := &round3UnlinkFailStore{DB: managerDB(t), unlinked: make(chan struct{}, 1)}
	s, f, todo := newSupervisedServiceOn(t, st)
	reachReviewerRunning(t, s, f, todo)
	p := mustRolePipeline(t, s, todo.ID)
	p.HotSwaps = []assistantwire.RolePipelineHotSwap{{StageIndex: 0, ToRole: "@dev", Runtime: "missing-runtime", HandoffSent: false}}
	if _, err := s.saveRolePipeline(t.Context(), p, p.Revision, time.Now()); err != nil {
		t.Fatal(err)
	}
	st.failOnce.Store(true)
	reply, err := counterRework(t, s, todo.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply, "could not start") {
		t.Fatalf("synchronous review reply did not report the failed handoff: %s", reply)
	}
	got := mustRolePipeline(t, s, todo.ID)
	if got.State != assistantwire.RolePipelineNeedsUser || got.Delivery != nil {
		t.Fatalf("successful release retry did not complete blocked settlement: state=%s delivery=%+v", got.State, got.Delivery)
	}
}
