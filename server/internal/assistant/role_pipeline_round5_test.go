//go:build !assistant_shard || assistant_task

package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/rolepipeline"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// A retained timeout delivery still needs its one durable supervisor wake. Polling it again must not
// produce a stream of duplicate notifications while the late receipt is still being accepted.
func TestRound5RetainedDeliveryWakeIsIdempotent(t *testing.T) {
	s, f, todo := releasedWriterFixture(t)
	p := mustRolePipeline(t, s, todo.ID)
	p.State = assistantwire.RolePipelineStateRework
	p.Current = 0
	p.Delivery = &assistantwire.RoleStageDelivery{
		Key: "round5-retained-key", PriorState: assistantwire.RolePipelineStateRework,
		Previous: assistantwire.RolePipelineSessionID("s10000001"),
		Target: assistantwire.RolePipelineStageSession{StageIndex: 0, MachineID: "server",
			SessionID: "s00000001", At: time.Now().Add(-6 * time.Minute)},
	}
	if _, err := s.saveRolePipeline(t.Context(), p, p.Revision, time.Now()); err != nil {
		t.Fatal(err)
	}
	if f.nodes == nil {
		f.nodes = map[string]nodeAnswer{}
	}
	f.nodes[proto.MethodSessionEchoStatus] = func(_ string, _ json.RawMessage) (any, error) {
		return proto.SessionEchoStatus{State: proto.EchoUnknown}, nil
	}
	s.pollRoleDeliveries(t.Context())
	waitFor(t, "retained handoff wake", func() bool {
		return signalled(s, f, todo.ID, sigNeedsYou, "stage handoff was not confirmed")
	})
	cur := mustRolePipeline(t, s, todo.ID)
	if cur.State != assistantwire.RolePipelineNeedsUser || cur.Delivery == nil || cur.Delivery.Key != "round5-retained-key" {
		t.Fatalf("timeout must retain the operation: state=%s delivery=%+v", cur.State, cur.Delivery)
	}
	count := func() int {
		n := 0
		for _, notice := range f.notices() {
			if strings.Contains(notice, "stage handoff was not confirmed") {
				n++
			}
		}
		return n
	}
	before := count()
	s.pollRoleDeliveries(t.Context())
	time.Sleep(20 * time.Millisecond)
	if after := count(); after != before {
		t.Fatalf("same delivery key woke the supervisor again: before=%d after=%d", before, after)
	}
}

// A legal reassignment after the rework is a new link generation. A late finish of the old operation
// may bind its own writer, but must not release that reassigned reviewer by session id alone.
func TestRound5OldReworkFinishPreservesNewLinkGeneration(t *testing.T) {
	s, _, todo := releasedWriterFixture(t)
	reviewer := "s10000001"
	rwAt := time.Now()
	p := mustRolePipeline(t, s, todo.ID)
	p.State = assistantwire.RolePipelineStateRework
	p.Current = 0
	p.ReworkRounds = 1
	p.Reworks = append(p.Reworks, assistantwire.RolePipelineRework{FromStage: 1, ToStage: 0, Round: 1, At: rwAt})
	p.Delivery = &assistantwire.RoleStageDelivery{Key: "round5-old-op", PriorState: assistantwire.RolePipelineStateRework,
		Previous: assistantwire.RolePipelineSessionID(reviewer),
		Target:   assistantwire.RolePipelineStageSession{StageIndex: 0, MachineID: "server", Agent: "claude", At: rwAt}}
	saved, err := s.saveRolePipeline(t.Context(), p, p.Revision, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.linkTodoAgentMembership(t.Context(), todo.ID, "server", reviewer, todo.Title, "/wt/app", "claude", "", "test", "", todoAgentLinkMode{}); err != nil {
		t.Fatal(err)
	}
	cur := todoNow(s, todo.ID)
	newLinkAt := time.Time{}
	for _, a := range cur.Agents {
		if a.SessionID == reviewer && a.ReleasedAt == nil && a.DismissedAt == nil {
			newLinkAt = a.LinkedAt
		}
	}
	if newLinkAt.IsZero() || !newLinkAt.After(rwAt) {
		t.Fatalf("test setup: durable reassignment has no new generation: %+v", cur.Agents)
	}
	s.fenceRoleStageSession(todo.ID, "server", reviewer)
	if s.roleStageSessionFenced(t.Context(), todo.ID, "server", reviewer) {
		t.Fatal("test setup: the later active link must be recognized as a new generation")
	}
	if err := rolepipeline.FinishDelivery(t.Context(), personalHost{s: s, t: cur}, saved.Delivery,
		"round5-writer", "claude", nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	got := todoNow(s, todo.ID)
	foundNewGeneration := false
	for _, a := range got.Agents {
		if a.SessionID == reviewer && a.ReleasedAt == nil && a.DismissedAt == nil && a.LinkedAt.Equal(newLinkAt) {
			foundNewGeneration = true
		}
	}
	if !foundNewGeneration {
		t.Fatalf("old delivery released the reassigned reviewer: %+v", got.Agents)
	}
	if !slicesContainsAgent(got.Agents, "round5-writer") {
		t.Fatalf("the late writer itself was not linked: %+v", got.Agents)
	}
}

func TestRound5RestoreRouteRespectsReworkFence(t *testing.T) {
	s, _, todo := releasedWriterFixture(t)
	reviewer := "s10000001"
	rwAt := time.Now().Add(time.Minute)
	p := mustRolePipeline(t, s, todo.ID)
	p.State = assistantwire.RolePipelineStateRework
	p.Current = 0
	p.ReworkRounds = 1
	p.Reworks = append(p.Reworks, assistantwire.RolePipelineRework{FromStage: 1, ToStage: 0, Round: 1, At: rwAt})
	if _, err := s.saveRolePipeline(t.Context(), p, p.Revision, time.Now()); err != nil {
		t.Fatal(err)
	}
	cur := todoNow(s, todo.ID)
	cur.Supervision = &Supervision{Supervisor: "conv1"}
	cur.Agents = append(cur.Agents, TodoAgent{MachineID: "server", SessionID: reviewer, LinkedAt: rwAt.Add(-time.Minute)})
	putTodo(s, cur)
	setSettings(t, s, func(v *Settings) { v.Main = "conv1" })
	s.fenceRoleStageSession(todo.ID, "server", reviewer)
	if !s.roleCardSessionFenced("server", reviewer) {
		t.Fatal("test setup: old reviewer must be fenced")
	}
	now := time.Now()
	ix := proto.Interaction{ID: "ix-round5-restore", MachineID: "server", SessionID: reviewer,
		Kind: proto.IxQuestion, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		Questions: []proto.Question{{Question: "old review question", Options: []proto.QuestionOption{{Label: "answer"}}}}}
	s.fleet.mu.Lock()
	if s.fleet.interactions == nil {
		s.fleet.interactions = map[string]*pending{}
	}
	s.fleet.interactions[ix.ID] = &pending{ix: ix}
	s.fleet.mu.Unlock()
	_ = s.restoreRoute(context.Background(), ix)
	s.fleet.mu.Lock()
	pendingCard := s.fleet.interactions[ix.ID]
	s.fleet.mu.Unlock()
	if pendingCard != nil && (pendingCard.route != nil || pendingCard.ix.Delegating) {
		t.Fatalf("a fenced old review card was routed again through restore: %+v", pendingCard)
	}
}

func TestRound5HistoricalSendRevalidatesOriginalTaskTitle(t *testing.T) {
	s, _, old := releasedWriterFixture(t)
	am := Device{ID: "server", Name: "Server", Reachable: true}
	c := proto.Session{MachineID: "server", SessionID: "s00000001", Cwd: "/wt/app", Agent: "claude",
		Status: proto.StatusWorking, State: proto.StateWorking, StartedByPersona: true}
	h, err := s.handTask(t.Context(), "conv1", am, c, sendTask{Title: "Fix it"}, "continue")
	if err != nil {
		t.Fatal(err)
	}
	if !h.pipelineAttach || h.todo.ID != old.ID {
		t.Fatalf("test setup did not use historical pipeline routing: %+v", h)
	}
	other, err := s.createTodo(t.Context(), "Different work", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	other.Agents = []TodoAgent{{MachineID: "server", SessionID: "s00000001", LinkedAt: time.Now()}}
	putTodo(s, other)
	if err := h.revalidateActiveLinkBeforeSend(t.Context(), s, "conv1", am, c); err == nil ||
		!strings.Contains(err.Error(), "Different work") {
		t.Fatalf("empty historical task bypassed the original title check: %v", err)
	}
	if h.todo.ID != old.ID {
		t.Fatalf("a refused revalidation rebound the send to %s", h.todo.ID)
	}
}

func TestRound5SendFollowupStaysOnValidatedTodo(t *testing.T) {
	for _, resume := range []bool{false, true} {
		name := "live send"
		if resume {
			name = "resume and send"
		}
		t.Run(name, func(t *testing.T) {
			s, f, old := releasedWriterFixture(t)
			old.Supervision = &Supervision{Supervisor: "conv1"}
			putTodo(s, old)
			other, err := s.createTodo(t.Context(), "Different work", "", "conv1", "")
			if err != nil {
				t.Fatal(err)
			}
			other.Supervision = &Supervision{Supervisor: "conv1"}
			other.Agents = []TodoAgent{{MachineID: "server", SessionID: "s00000001", LinkedAt: time.Now()}}
			args := map[string]any{"machine": "server", "session_id": "s00000001", "text": "continue the original work",
				"task": map[string]any{"title": "Fix it"}}
			if resume {
				row := stoppedBoxAgent("s00000001")
				row.MachineID, row.Cwd, row.StartedByPersona = "server", "/wt/app", true
				f.setSessions("server", row)
				resumingNode(f)
				f.beforeNodeCall(DeviceSessionStart, func(context.Context, DeviceCall) error {
					putTodo(s, other) // the session is reassigned while resume is in flight
					return nil
				})
				args["resume"], args["resume_why"] = true, "keep the original context"
			} else {
				f.setSessions("server", proto.Session{SessionID: "s00000001", MachineID: "server", Cwd: "/wt/app", Agent: "claude",
					Status: proto.StatusWorking, State: proto.StateWorking, StartedByPersona: true, UpdatedAt: time.Now()})
				f.onSend = func(_ *fakeHub, a map[string]any) {
					if a["session_id"] == "s00000001" {
						putTodo(s, other) // the session is reassigned while the confirmed send is in flight
					}
				}
			}
			res, err := runJSON(t, s, "conv1", "agent_send", args)
			if err != nil {
				t.Fatalf("send failed: %v res=%s", err, res)
			}
			if !strings.Contains(res, old.ID) || strings.Contains(res, other.ID) {
				t.Fatalf("receipt changed the validated filing todo: %s", res)
			}
			if got := todoNow(s, old.ID).Supervision.FollowedUpAt; got != nil {
				t.Fatalf("the abandoned old link generation was still marked followed up: %v", got)
			}
			if got := todoNow(s, other.ID).Supervision.FollowedUpAt; got != nil {
				t.Fatalf("a different todo's supervision clock was reset: %v", got)
			}
		})
	}
}

// The generation guard must not suppress the ordinary, unchanged pipeline route: with no new active link,
// the confirmed supervisor send still records follow-up on the same original to-do.
func TestRound5PipelineSendFollowupWithoutRebind(t *testing.T) {
	s, f, old := releasedWriterFixture(t)
	old.Supervision = &Supervision{Supervisor: "conv1"}
	putTodo(s, old)
	f.setSessions("server", proto.Session{SessionID: "s00000001", MachineID: "server", Cwd: "/wt/app", Agent: "claude",
		Status: proto.StatusWorking, State: proto.StateWorking, StartedByPersona: true, UpdatedAt: time.Now()})
	res, err := runJSON(t, s, "conv1", "agent_send", map[string]any{"machine": "server", "session_id": "s00000001",
		"text": "continue", "task": map[string]any{"title": "Fix it"}})
	if err != nil {
		t.Fatalf("send failed: %v res=%s", err, res)
	}
	if got := todoNow(s, old.ID).Supervision.FollowedUpAt; got == nil {
		t.Fatal("unchanged validated route lost its original follow-up record")
	}
}

// PrepareReviewChecks legally fills the caller's machine before clipping the ledger copy. The full
// writer prompt must use that normalized artifact, rather than the original machine-less argument.
func TestRound5ReworkPromptUsesNormalizedArtifactMachine(t *testing.T) {
	s, f, todo := newSupervisedServiceOn(t, nil)
	reviewer := reachReviewerRunning(t, s, f, todo)
	before := len(startsOf(f))
	raw, _ := json.Marshal(map[string]any{"todo_id": todo.ID, "verdict": reviewRework, "note": "use the trace",
		"checks": []map[string]any{{"index": 1, "met": false, "criterion": "trace", "evidence": "see the attached trace",
			"artifacts": []map[string]any{{"kind": "file", "path": "/work/trace.txt"}}}}})
	ctx := withToolCaller(t.Context(), "box", "conv1")
	if reply, err := s.toolTaskReview(ctx, "conv1", raw); err != nil {
		t.Fatalf("rework failed: %v reply=%s", err, reply)
	}
	waitFor(t, "writer after normalized artifact rework", func() bool {
		return !slicesContainsAgent(todoNow(s, todo.ID).Agents, reviewer)
	})
	starts := startsOf(f)
	if len(starts) <= before {
		t.Fatal("writer was not started")
	}
	prompt, _ := starts[before]["prompt"].(string)
	if !strings.Contains(prompt, "/work/trace.txt on box") {
		t.Fatalf("writer prompt lost the normalized default node: %q", tailRunes(prompt, 500))
	}
}
