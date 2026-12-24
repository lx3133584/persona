//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// newInboxAgentStoppedHub has one open item, its processing conversation s1, and a linked child Agent on box.
// Handoff passes are held so a test only observes the stop it drives, not an unrelated sweep.
func newInboxAgentStoppedHub(t *testing.T) (*inboxHub, *InboxItem, proto.Session) {
	t.Helper()
	h, _, it := handledHub(t)
	h.Service.inbox.mu.Lock()
	it.Agent.MachineID, it.Agent.SessionID = "server", "s1" // a row from before: the owner's confirmation started the Agent from s1
	h.Service.inbox.mu.Unlock()
	h.Service.inbox.handing.Lock()
	t.Cleanup(h.Service.inbox.handing.Unlock)
	h.Service.inboxAgentStarted(context.Background(), "s1", "box", "s-sub", "check the example")
	waitNeedsYouIdle(t, h.Service)
	sess := proto.Session{MachineID: "box", SessionID: "s-sub", Status: proto.StatusIdle,
		LastText: "the example is fixed", UpdatedAt: time.Now().UTC()}
	h.f.setSessions("box", sess)
	return h, it, sess
}

func inboxAgentStoppedCount(it *InboxItem) int {
	n := 0
	for _, e := range it.Chain {
		if e.Kind == ChainAgentStopped {
			n++
		}
	}
	return n
}

func latestInboxAgentStop(t *testing.T, it *InboxItem) InboxChainEntry {
	t.Helper()
	for i := len(it.Chain) - 1; i >= 0; i-- {
		if it.Chain[i].Kind == ChainAgentStopped {
			return it.Chain[i]
		}
	}
	t.Fatal("no agent_stopped entry")
	return InboxChainEntry{}
}

func inboxAgentStoppedSnapshot(t *testing.T, h *inboxHub, it *InboxItem) InboxItem {
	t.Helper()
	h.Service.inbox.mu.Lock()
	raw, err := json.Marshal(it)
	h.Service.inbox.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var snapshot InboxItem
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

// inboxAgentStopFail is st rejecting only the next row carrying a new stop. A buggy timeout that follows gets a working
// store, so the rollback test can tell "no timeout was attempted" from "the timeout write failed too".
func inboxAgentStopFail(st *inboxMemStore) *inboxOver {
	var mu sync.Mutex
	failStop := true
	return &inboxOver{inboxMemStore: st, putInboxItem: func(ctx context.Context, id string, data []byte, updatedAt time.Time, doneAt *time.Time) error {
		mu.Lock()
		fail := failStop && strings.Contains(string(data), `"kind":"agent_stopped"`)
		if fail {
			failStop = false
		}
		mu.Unlock()
		if fail {
			return errMuteStoreDown
		}
		return st.PutInboxItem(ctx, id, data, updatedAt, doneAt)
	}}
}

func TestInboxAgentStoppedRecordsOnce(t *testing.T) {
	h, it, sess := newInboxAgentStoppedHub(t)
	h.Service.inboxAgentTurnSettled(context.Background(), "box", "s-sub")

	snapshot := inboxAgentStoppedSnapshot(t, h, it)
	e := latestInboxAgentStop(t, &snapshot)
	if e.Via != ViaAgent || e.Link == nil || e.Link.MachineID != "box" || e.Link.SessionID != "s-sub" ||
		e.Text != "Agent 停了" || e.Detail != sess.LastText || e.TurnAt == nil || !e.TurnAt.Equal(sess.UpdatedAt) {
		t.Fatalf("stop entry: %+v", e)
	}
	if snapshot.Handling.State != HandlingDone || snapshot.Agent.StartedAt != nil {
		t.Fatalf("the stop moved the item: %+v %+v", snapshot.Handling, snapshot.Agent)
	}
	for i, entry := range snapshot.listed().Chain {
		if entry.TurnAt != nil {
			t.Fatalf("listed chain %d exposes node bookkeeping: %+v", i, entry)
		}
	}
	h.Service.inboxAgentTurnSettled(context.Background(), "box", "s-sub")
	if got := inboxAgentStoppedCount(it); got != 1 {
		t.Fatalf("the same stop was recorded again: %d", got)
	}
	if sent := h.f.sentToAgents(); len(sent) != 0 {
		t.Fatalf("the stop told a conversation: %q", sent)
	}
}

func TestInboxAgentStoppedFailureIncludesError(t *testing.T) {
	h, it, sess := newInboxAgentStoppedHub(t)
	sess.TurnError = "API Error: example failed\nwith another line"
	sess.Background = []proto.BackgroundTask{{}} // failure is a stop even while background work remains
	h.f.setSessions("box", sess)
	h.Service.inboxAgentTurnSettled(context.Background(), "box", "s-sub")

	snapshot := inboxAgentStoppedSnapshot(t, h, it)
	e := latestInboxAgentStop(t, &snapshot)
	if e.Text != "Agent 失败了" || e.Detail != "API Error: example failed with another line" {
		t.Fatalf("failure entry: %+v", e)
	}
	if sent := h.f.sentToAgents(); len(sent) != 0 {
		t.Fatalf("the failure told a conversation: %q", sent)
	}
}

func TestInboxAgentStoppedWaitsForMoreWork(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*inboxHub, *proto.Session)
	}{
		{"working", func(_ *inboxHub, s *proto.Session) { s.Status = proto.StatusWorking }},
		{"starting", func(_ *inboxHub, s *proto.Session) { s.Starting = true }},
		{"needs you", func(_ *inboxHub, s *proto.Session) { s.State = proto.StateNeedsYou }},
		{"pending interaction", func(_ *inboxHub, s *proto.Session) { s.PendingInteractions = 1 }},
		{"blocked", func(_ *inboxHub, s *proto.Session) { s.Status = proto.StatusBlocked }},
		{"queued input", func(_ *inboxHub, s *proto.Session) { s.Queued = []string{"continue"} }},
		{"queued relay", func(h *inboxHub, _ *proto.Session) { h.Service.queueRelay("s-sub", relayMsg{From: "another"}) }},
		{"background", func(_ *inboxHub, s *proto.Session) { s.Background = []proto.BackgroundTask{{}} }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, it, sess := newInboxAgentStoppedHub(t)
			tc.setup(h, &sess)
			h.f.setSessions("box", sess)
			h.Service.inboxAgentTurnSettled(context.Background(), "box", "s-sub")
			if got := inboxAgentStoppedCount(it); got != 0 {
				t.Fatalf("recorded %d stops while more work was pending", got)
			}
			if it.Handling.State != HandlingDone || len(h.f.sentToAgents()) != 0 {
				t.Fatalf("the item moved: %+v, sent %v", it.Handling, h.f.sentToAgents())
			}
		})
	}
}

func TestInboxAgentStoppedAfterWorkingAgain(t *testing.T) {
	h, it, sess := newInboxAgentStoppedHub(t)
	h.Service.inboxAgentTurnSettled(context.Background(), "box", "s-sub")
	snapshot := inboxAgentStoppedSnapshot(t, h, it)
	first := latestInboxAgentStop(t, &snapshot)

	sess.Status = proto.StatusWorking
	sess.UpdatedAt = first.TurnAt.Add(time.Second)
	h.f.setSessions("box", sess)
	h.Service.inboxAgentTurnSettled(context.Background(), "box", "s-sub")
	if got := inboxAgentStoppedCount(it); got != 1 {
		t.Fatalf("working again recorded a stop: %d", got)
	}
	sess.Status = proto.StatusIdle
	sess.LastText = "the second pass is fixed"
	h.f.setSessions("box", sess)
	h.Service.inboxAgentTurnSettled(context.Background(), "box", "s-sub")
	if got := inboxAgentStoppedCount(it); got != 2 || latestInboxAgentStop(t, it).Detail != sess.LastText {
		t.Fatalf("the second stop was not recorded: %d, %+v", got, it.Chain)
	}
}

func TestInboxAgentStopDedupUsesOnlyNodeTime(t *testing.T) {
	turn := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	it := &InboxItem{Chain: []InboxChainEntry{
		{Kind: ChainAgent, At: turn.Add(time.Hour), Link: &InboxChainLink{Type: LinkSession, MachineID: "box", SessionID: "s-sub"}},
		{Kind: ChainAgentStopped, At: turn.Add(2 * time.Hour), TurnAt: &turn, Link: &InboxChainLink{Type: LinkSession, MachineID: "box", SessionID: "s-sub"}},
	}}
	sess := proto.Session{MachineID: "box", SessionID: "s-sub", UpdatedAt: turn}
	if linked, duplicate := inboxAgentStopDuplicate(it, sess); !linked || !duplicate {
		t.Fatalf("hub display time was mixed into the node-time comparison: linked %v, duplicate %v", linked, duplicate)
	}
	sess.UpdatedAt = turn.Add(time.Nanosecond)
	if _, duplicate := inboxAgentStopDuplicate(it, sess); duplicate {
		t.Fatal("new node activity was swallowed by the hub-side display time")
	}
	var zero time.Time
	it.Chain[1].TurnAt = &zero
	sess.UpdatedAt = zero
	if _, duplicate := inboxAgentStopDuplicate(it, sess); !duplicate {
		t.Fatal("a zero node timestamp did not deduplicate the same stop")
	}
	if got := inboxAgentStopDisplayTime(it, sess, turn.Add(time.Hour)); !got.Equal(turn.Add(2 * time.Hour)) {
		t.Fatalf("display time went behind the existing chain or followed the zero node time: %s", got)
	}
}

func TestInboxAgentStoppedDeduplicatesAfterItemReload(t *testing.T) {
	h, it, _ := newInboxAgentStoppedHub(t)
	h.Service.inboxAgentTurnSettled(context.Background(), "box", "s-sub")
	restored := inboxAgentStoppedSnapshot(t, h, it)
	h.Service.inbox.mu.Lock()
	h.Service.inbox.items[restored.ID] = &restored
	h.Service.inbox.mu.Unlock()
	before := len(h.f.sentToAgents())
	h.Service.inboxAgentTurnSettled(context.Background(), "box", "s-sub")
	if got := inboxAgentStoppedCount(&restored); got != 1 || len(h.f.sentToAgents()) != before {
		t.Fatalf("reload lost the stop marker: stops %d, sends %d → %d", got, before, len(h.f.sentToAgents()))
	}
}

func TestInboxAgentStoppedIsDeduplicatedPerItem(t *testing.T) {
	h, first, _ := newInboxAgentStoppedHub(t)
	second := actionItem("second-item", time.Now())
	second.Chain = []InboxChainEntry{{Kind: ChainAgent, At: time.Now(),
		Link: &InboxChainLink{Type: LinkSession, MachineID: "box", SessionID: "s-sub"}}}
	h.Service.inbox.mu.Lock()
	h.Service.inbox.items[second.ID] = second
	h.Service.inbox.mu.Unlock()
	h.Service.inboxAgentTurnSettled(context.Background(), "box", "s-sub")
	if inboxAgentStoppedCount(first) != 1 || inboxAgentStoppedCount(second) != 1 {
		t.Fatalf("linked items did not each record the stop: first %+v, second %+v", first.Chain, second.Chain)
	}
	before := len(h.f.sentToAgents())
	h.Service.inboxAgentTurnSettled(context.Background(), "box", "s-sub")
	if inboxAgentStoppedCount(first) != 1 || inboxAgentStoppedCount(second) != 1 || len(h.f.sentToAgents()) != before {
		t.Fatal("a repeated stop was not deduplicated independently on both items")
	}
}

func TestInboxAgentStoppedSkipsClosedItems(t *testing.T) {
	h, it, _ := newInboxAgentStoppedHub(t)
	it.done(time.Now(), "user")
	h.Service.inboxAgentTurnSettled(context.Background(), "box", "s-sub")
	if got := inboxAgentStoppedCount(it); got != 0 || len(h.f.sentToAgents()) != 0 {
		t.Fatalf("closed item: stops %d, sent %v", got, h.f.sentToAgents())
	}
}

func TestInboxAgentStoppedWithoutAConversationOnlyRecords(t *testing.T) {
	h, it, _ := newInboxAgentStoppedHub(t)
	it.Agent, it.Handling = nil, nil
	h.Service.inboxAgentTurnSettled(context.Background(), "box", "s-sub")
	if got := inboxAgentStoppedCount(it); got != 1 || it.Agent != nil || len(h.f.sentToAgents()) != 0 {
		t.Fatalf("no-conversation item: stops %d, agent %+v, sent %v", got, it.Agent, h.f.sentToAgents())
	}
}
