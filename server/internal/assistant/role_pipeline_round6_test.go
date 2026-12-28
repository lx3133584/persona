//go:build !assistant_shard || assistant_task

package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestRound6ModelLedHistoricalRebindDifferentTitleRefuses(t *testing.T) {
	s, f, old := releasedWriterFixture(t)
	setSettings(t, s, func(v *Settings) { v.OrchestrationPolicy = settings.OrchestrationAutonomous })
	f.setSessions("server", proto.Session{SessionID: "s00000001", MachineID: "server", Cwd: "/wt/app", Agent: "claude",
		Status: proto.StatusWorking, State: proto.StateWorking, StartedByPersona: true, UpdatedAt: time.Now()})
	other, err := s.createTodo(t.Context(), "Different work", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	s.agentSendRouteHook = func() {
		other.Agents = []TodoAgent{{MachineID: "server", SessionID: "s00000001", LinkedAt: time.Now()}}
		putTodo(s, other)
	}
	_, err = runJSON(t, s, "conv1", "agent_send", map[string]any{"machine": "server", "session_id": "s00000001",
		"text": "must not cross file", "task": map[string]any{"title": "Fix it"}})
	if err == nil || !strings.Contains(err.Error(), "Different work") {
		t.Fatalf("model-led historical rebind was allowed: %v", err)
	}
	if len(f.agentSent) != 0 {
		t.Fatalf("refused historical send reached the node: %+v", f.agentSent)
	}
	if got := todoNow(s, old.ID); got.ID != old.ID {
		t.Fatal("original todo disappeared")
	}
}

// Legacy nodes can list an offline but still send-capable session. Its direct-send branch gets the
// same final revalidation as the live path; this fixture intentionally creates no accepted sendsOut note.
func TestRound6LegacyDirectRebindRefuses(t *testing.T) {
	s, f, todo := newSupervisedServiceOn(t, nil)
	row := proto.Session{SessionID: "legacy01", MachineID: "box", Cwd: "/code/app", Agent: "claude",
		Status: proto.StatusOffline, State: proto.StateIdle, StartedByPersona: true, SourceKind: "codex_history",
		Capabilities: &proto.SessionCapabilities{Read: true, Terminal: true, Send: true}}
	f.setSessions("box", row)
	if err := s.linkTodoAgentMembership(t.Context(), todo.ID, "box", "legacy01", todo.Title, "/code/app", "claude", "", "test", "", todoAgentLinkMode{}); err != nil {
		t.Fatal(err)
	}
	other, err := s.createTodo(t.Context(), "Different work", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	s.agentSendRouteHook = func() {
		other.Agents = []TodoAgent{{MachineID: "box", SessionID: "legacy01", LinkedAt: time.Now()}}
		putTodo(s, other)
	}
	_, err = runJSON(t, s, "conv1", "agent_send", map[string]any{"machine": "box", "session_id": "legacy01",
		"text": "more work", "task": map[string]any{"title": todo.Title}})
	if err == nil || !strings.Contains(err.Error(), "Different work") {
		t.Fatalf("legacy direct send was not refused: %v", err)
	}
	if len(f.agentSent) != 0 {
		t.Fatalf("legacy refused send reached the node: %+v", f.agentSent)
	}
	s.tasks.mu.Lock()
	remaining := len(s.tasks.sendsOut)
	s.tasks.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("legacy refusal left %d sendsOut entries", remaining)
	}
}

func TestRound6SameTodoRevalidationRefreshesLinkGeneration(t *testing.T) {
	s, f, todo := newSupervisedServiceOn(t, nil)
	_ = f
	c := proto.Session{MachineID: "box", SessionID: "s1", Agent: "claude", Status: proto.StatusWorking, State: proto.StateWorking, StartedByPersona: true}
	h, err := s.handTask(t.Context(), "conv1", Device{ID: "box", Name: "Box", Reachable: true}, c, sendTask{Title: todo.Title}, "continue")
	if err != nil {
		t.Fatal(err)
	}
	before := h.followupRef().linkedAt
	if err := s.linkTodoAgentMembership(t.Context(), todo.ID, "box", "s1", todo.Title, "/code/app", "claude", "", "test", "", todoAgentLinkMode{}); err != nil {
		t.Fatal(err)
	}
	if err := h.revalidateActiveLinkBeforeSend(t.Context(), s, "conv1", Device{ID: "box", Name: "Box", Reachable: true}, c); err != nil {
		t.Fatal(err)
	}
	after := h.followupRef().linkedAt
	if !after.After(before) {
		t.Fatalf("same-todo legal relink kept stale generation: before=%s after=%s", before, after)
	}
}

func TestRound6RestoreFencedCardClearsAndNewGenerationSurvives(t *testing.T) {
	s, _, todo := releasedWriterFixture(t)
	reviewer := "s10000001"
	rwAt := time.Now().Add(time.Minute)
	p := mustRolePipeline(t, s, todo.ID)
	p.State, p.Current = assistantwire.RolePipelineStateRework, 0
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
	now := time.Now()
	ix := proto.Interaction{ID: "ix-round6-fenced", MachineID: "server", SessionID: reviewer,
		Kind: proto.IxQuestion, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		Questions: []proto.Question{{Question: "old review?", Options: []proto.QuestionOption{{Label: "answer"}}}}}
	s.fleet.mu.Lock()
	if s.fleet.interactions == nil {
		s.fleet.interactions = map[string]*pending{}
	}
	done := make(chan proto.Resolution, 1)
	s.fleet.interactions[ix.ID] = &pending{ix: ix, done: done, handedToOwner: true}
	s.fleet.mu.Unlock()
	_ = s.restoreRoute(context.Background(), ix)
	select {
	case got := <-done:
		if !got.Dismiss || got.Reason != proto.DismissedCleared {
			t.Fatalf("fenced card ended with the wrong resolution: %+v", got)
		}
	default:
		t.Fatal("fenced restored card was only suppressed, not formally settled")
	}
	for _, pending := range round6VisiblePendingCards(s) {
		if pending.ID == ix.ID {
			t.Fatal("settled old card remained in the visible pending projection")
		}
	}

	// A later active link is a new generation and must not inherit the old card's clearing.
	cur = todoNow(s, todo.ID)
	for i := range cur.Agents {
		if cur.Agents[i].SessionID == reviewer {
			cur.Agents[i].ReleasedAt, cur.Agents[i].DismissedAt = nil, nil
			cur.Agents[i].LinkedAt = rwAt.Add(time.Minute)
		}
	}
	putTodo(s, cur)
	fresh := ix
	fresh.ID = "ix-round6-new-generation"
	s.fleet.mu.Lock()
	freshDone := make(chan proto.Resolution, 1)
	s.fleet.interactions[fresh.ID] = &pending{ix: fresh, done: freshDone}
	s.fleet.mu.Unlock()
	if !s.restoreRoute(context.Background(), fresh) {
		s.show(fresh)
	}
	select {
	case got := <-freshDone:
		t.Fatalf("new generation card was incorrectly cleared: %+v", got)
	default:
	}
	found := false
	for _, pending := range round6VisiblePendingCards(s) {
		found = found || pending.ID == fresh.ID
	}
	if !found {
		t.Fatal("new generation card did not remain visible")
	}
}

func round6VisiblePendingCards(s *Service) []proto.Interaction {
	cards, _ := s.visiblePendingCards()
	return cards
}

func TestRound6UnrelatedNilDeliveryDoesNotWakeSnapshotKey(t *testing.T) {
	s, f, todo := releasedWriterFixture(t)
	holdDigest(s)
	p := mustRolePipeline(t, s, todo.ID)
	p.State, p.Current = assistantwire.RolePipelineStateRework, 0
	p.Delivery = &assistantwire.RoleStageDelivery{Key: "snapshot-key", PriorState: assistantwire.RolePipelineStateRework,
		Target: assistantwire.RolePipelineStageSession{StageIndex: 0, MachineID: "server", SessionID: "s00000001", At: time.Now()}}
	if _, err := s.saveRolePipeline(t.Context(), p, p.Revision, time.Now()); err != nil {
		t.Fatal(err)
	}
	f.beforeNodeCall(proto.MethodSessionEchoStatus, func(context.Context, DeviceCall) error {
		cur := mustRolePipeline(t, s, todo.ID)
		cur.State, cur.Delivery = assistantwire.RolePipelineNeedsUser, nil // another path settled it before this poll
		_, err := s.saveRolePipeline(t.Context(), cur, cur.Revision, time.Now())
		return err
	})
	if f.nodes == nil {
		f.nodes = map[string]nodeAnswer{}
	}
	f.nodes[proto.MethodSessionEchoStatus] = func(_ string, _ json.RawMessage) (any, error) {
		return proto.SessionEchoStatus{State: proto.EchoUnknown}, nil
	}
	s.pollRoleDeliveries(t.Context())
	s.supervise.mu.Lock()
	var keys []string
	for _, g := range s.supervise.pending {
		if g.Todo == todo.ID && g.Kind == sigNeedsYou {
			keys = append(keys, g.Key)
		}
	}
	s.supervise.mu.Unlock()
	if len(keys) != 0 {
		t.Fatalf("unrelated nil Delivery let the stale snapshot wake its key: %v", keys)
	}
}

func TestRound6StalePollSnapshotDoesNotWakeForNewDelivery(t *testing.T) {
	s, f, todo := releasedWriterFixture(t)
	holdDigest(s)
	p := mustRolePipeline(t, s, todo.ID)
	p.State = assistantwire.RolePipelineStateRework
	p.Current = 0
	p.Delivery = &assistantwire.RoleStageDelivery{Key: "old-key", PriorState: assistantwire.RolePipelineStateRework,
		Target: assistantwire.RolePipelineStageSession{StageIndex: 0, MachineID: "server", SessionID: "s00000001", At: time.Now()}}
	if _, err := s.saveRolePipeline(t.Context(), p, p.Revision, time.Now()); err != nil {
		t.Fatal(err)
	}
	if f.nodes == nil {
		f.nodes = map[string]nodeAnswer{}
	}
	calls := 0
	f.beforeNodeCall(proto.MethodSessionEchoStatus, func(context.Context, DeviceCall) error {
		calls++
		if calls == 1 {
			cur := mustRolePipeline(t, s, todo.ID)
			cur.State = assistantwire.RolePipelineNeedsUser
			cur.Delivery = &assistantwire.RoleStageDelivery{Key: "new-key", PriorState: assistantwire.RolePipelineStateRework,
				Target: assistantwire.RolePipelineStageSession{StageIndex: 0, MachineID: "server", SessionID: "s00000001", At: time.Now().Add(-6 * time.Minute)}}
			if _, err := s.saveRolePipeline(t.Context(), cur, cur.Revision, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	})
	f.nodes[proto.MethodSessionEchoStatus] = func(_ string, _ json.RawMessage) (any, error) {
		return proto.SessionEchoStatus{State: proto.EchoUnknown}, nil
	}
	s.pollRoleDeliveries(t.Context())
	s.supervise.mu.Lock()
	var keys []string
	for _, g := range s.supervise.pending {
		if g.Todo == todo.ID && g.Kind == sigNeedsYou {
			keys = append(keys, g.Key)
		}
	}
	s.supervise.mu.Unlock()
	if len(keys) != 0 {
		t.Fatalf("stale old snapshot woke for a newer delivery: %v", keys)
	}
	// The new key is itself actionable and gets exactly one normal prompt on the next poll.
	s.pollRoleDeliveries(t.Context())
	s.supervise.mu.Lock()
	keys = keys[:0]
	for _, g := range s.supervise.pending {
		if g.Todo == todo.ID && g.Kind == sigNeedsYou {
			keys = append(keys, g.Key)
		}
	}
	s.supervise.mu.Unlock()
	if len(keys) != 1 || !strings.Contains(keys[0], "new-key") {
		t.Fatalf("new delivery did not get its own prompt: %v", keys)
	}
}
