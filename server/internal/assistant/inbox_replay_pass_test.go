//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"bytes"
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/proto"
)

// recoverMoves runs what follows an explicit recovery of moves, to its end.
func recoverMoves(t *testing.T, s *Service, moves ...inboxMove) {
	t.Helper()
	passed := make(chan struct{}, 8)
	s.inbox.passHook = func() { passed <- struct{}{} }
	s.handleRecoveredInbox(t.Context(), moves)
	select {
	case <-passed:
	case <-time.After(10 * time.Second):
		t.Fatal("no pass followed the recovery")
	}
	s.inbox.handing.Lock()
	s.inbox.passHook = nil
	s.inbox.handing.Unlock()
}

// The pass after an explicit recovery sorts and routes what the recovery selected, still holding the message it named,
// and leaves every other item, its row and what goes out as they were: also when nothing it selected is left. The
// ordinary pass after it has all of them.
func TestRecoveredReplayPassTouchesOnlyWhatItSelected(t *testing.T) {
	for _, tc := range []struct {
		name string
		last string // the message the recovery names of "picked"
		gone bool   // it holds a newer one by then
	}{{"selected", "m1", false}, {"moved on", "m0", true}} {
		t.Run(tc.name, func(t *testing.T) {
			h, st, _, _ := routerHub(t, "ok", routerAnswer(TierAction, routerDirection))
			ctx := t.Context()
			if err := h.Service.inboxReady(ctx); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			item := func(id, last string) *InboxItem {
				return &InboxItem{ID: id, Source: "example", Kind: "comment", Title: id, Sender: "Reviewer", Last: last, Count: 1, StartedAt: now, UpdatedAt: now,
					Tier: TierFYI, TriagedAt: last, TriageRev: inboxTriageRev, Preview: id, Context: "Reviewer: " + id, Connector: &InboxConnector{Thread: "room:" + id}}
			}
			picked := item("picked", "m1")
			picked.TriagedAt = ""
			sorted, due, looking := item("sorted", "s1"), item("due", "d1"), item("looking", "l1")
			sorted.route = &inboxRoute{direction: routerDirection, of: "s1"}
			past := now.Add(-time.Minute)
			due.Handling, due.Follow = &InboxHandling{Owner: HandlingOwner, State: HandlingWaiting, Since: &past}, &InboxFollow{Who: "Reviewer", CheckAt: &past}
			looking.Agent, looking.Handling = &InboxAgent{State: AgentRunning, Of: "l1"}, &InboxHandling{Owner: HandlingOwner, State: HandlingLooking, Since: &past}
			others := []*InboxItem{sorted, due, looking}
			h.putItems(append(others, picked)...)
			h.Service.saveInbox(ctx, append(others, picked))
			held := func() map[string]string {
				out := map[string]string{}
				h.Service.inbox.mu.Lock()
				for _, it := range others {
					out[it.ID] = string(itemState(it))
				}
				h.Service.inbox.mu.Unlock()
				st.imu.Lock()
				defer st.imu.Unlock()
				for _, it := range others {
					out["row "+it.ID] = string(bytes.Clone(st.rows[it.ID]))
				}
				return out
			}
			before := held()
			recoverMoves(t, h.Service, inboxMove{"picked", tc.last})
			if after := held(); !maps.Equal(before, after) {
				t.Fatalf("the recovery changed another item:\nbefore %v\nafter  %v", before, after)
			}
			st.extMu.Lock()
			queued := len(st.byKey)
			st.extMu.Unlock()
			if got := routerItem(t, h, "m1"); got.open() != tc.gone {
				t.Fatalf("the selected item: open %v, want %v", got.open(), tc.gone)
			}
			if tc.gone && queued != 0 {
				t.Fatalf("%d events were queued", queued)
			}
			if got := routerDelivered(t, h); len(got) != map[bool]int{false: 1}[tc.gone] {
				t.Fatalf("sent %q", got)
			}
			routerPass(t, h)
			for id, was := range before {
				if now := held()[id]; now == was {
					t.Errorf("the ordinary pass left %s as it was: the case proves nothing about it", id)
				}
			}
		})
	}
}

// A recovery's own message can go to a direction. The worker that tells it is not woken for that, since it sends every
// receipt that is due, another item's too: all of them go with its next round.
func TestRecoveredReplayWakesNoOtherDelivery(t *testing.T) {
	h, st, _, _ := routerHub(t, "ok", routerAnswer(TierAction, routerDirection))
	if err := h.Service.inboxReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	registerDirection(t, h.Service, "dir_other", "Other")
	routerLeads(t, h, routerDirection, "dir_other")
	h.f.setSessions("server", proto.Session{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: proto.StatusIdle},
		proto.Session{MachineID: "server", SessionID: "dir_other", Assistant: true, Status: proto.StatusIdle})
	now := time.Now()
	other := &InboxItem{ID: "example:other", Source: "example", Kind: "comment", Title: "other", Sender: "Reviewer", Last: "o1", Count: 1, StartedAt: now, UpdatedAt: now,
		Tier: TierAction, TriagedAt: "o1", TriageRev: inboxTriageRev, Preview: "other", Context: "Reviewer: other", Connector: &InboxConnector{Thread: "room:other"},
		route: &inboxRoute{direction: "dir_other", of: "o1"}}
	h.putItems(other)
	h.Service.saveInbox(t.Context(), []*InboxItem{other})
	routerPass(t, h)
	if other.open() {
		t.Fatal("the other item is not waiting for its delivery")
	}
	select { // what the ordinary pass asked for
	case <-h.Service.inbox.externalWake:
	default:
		t.Fatal("an ordinary pass did not wake the worker")
	}
	passed := make(chan struct{}, 8)
	h.Service.inbox.handing.Lock()
	h.Service.inbox.passHook = func() { passed <- struct{}{} }
	h.Service.inbox.handing.Unlock()
	thing := routerThing("m1", "disk usage is high")
	if err := h.Service.InboxCollected(t.Context(), w.InboxRound{Round: roundPoll, Replay: true, Names: map[string]string{"example": "Example"},
		Sources: []w.InboxSource{{ID: "example", Name: "Example", Things: []connector.InboxThing{thing}}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-passed:
	case <-time.After(10 * time.Second):
		t.Fatal("no pass followed the recovery")
	}
	h.Service.inbox.handing.Lock()
	h.Service.inbox.passHook = nil
	h.Service.inbox.handing.Unlock()
	if it := routerItem(t, h, "m1"); it.open() {
		t.Fatalf("the recovered message was not filed with its direction: tier %q triaged %q", it.Tier, it.TriagedAt)
	}
	select {
	case <-h.Service.inbox.externalWake:
		t.Fatal("the recovery woke the worker, which would send the other item's message too")
	default:
	}
	st.extMu.Lock()
	for _, e := range st.byKey {
		if e.work.RoutedDirection != "" && e.completed {
			t.Errorf("%s was sent by the recovery", e.work.InboxID)
		}
	}
	st.extMu.Unlock()
	if got := routerDelivered(t, h); len(got) != 2 {
		t.Fatalf("the worker's next round told %d leaders, want both: %q", len(got), got)
	}
}

// forwarded is which items went to a task.
func forwarded(s *Service) map[string]bool {
	s.inbox.mu.Lock()
	defer s.inbox.mu.Unlock()
	out := map[string]bool{}
	for id, it := range s.inbox.items {
		out[id] = it.TodoForward != nil
	}
	return out
}

// The same for the messages a pass forwards to a task by their exact link.
func TestRecoveredReplayForwardsOnlyWhatItSelected(t *testing.T) {
	for _, selected := range []bool{true, false} {
		s, f, _, todo := prForwardHub(t, nil)
		link := func(id string) *InboxItem {
			return &InboxItem{ID: id, Source: "github", Kind: "comment", Title: "Pull 777", Sender: "Reviewer", Last: id, Count: 1, Tier: TierAction, TriagedAt: id,
				TriageRev: inboxTriageRev, StartedAt: time.Now(), UpdatedAt: time.Now(), Preview: "please look at " + id,
				Connector: &InboxConnector{Thread: "example/repo#777", URL: "https://github.com/example/repo/pull/777",
					Tags: []connector.Tag{{Key: connector.TagRepo, Value: "example/repo", Name: "example/repo"}}}}
		}
		one, other := link("one"), link("other")
		putItems(s, one, other)
		move := inboxMove{"one", "one"}
		if !selected {
			move.last = "earlier"
		}
		recoverMoves(t, s, move)
		s.inbox.forwarding.Lock()   // a pass it left in the background, over every item, holds this until it is done
		s.inbox.forwarding.Unlock() //nolint:staticcheck // waiting for the pass
		if receipts := forwarded(s); receipts["one"] != selected || receipts["other"] || linkedTo(s, other) != "" ||
			(linkedTo(s, one) == todo.ID) != selected {
			t.Fatalf("selected %v: receipts %+v, links %q and %q", selected, receipts, linkedTo(s, one), linkedTo(s, other))
		}
		if sent := strings.Join(f.sentToAgents(), "\n"); strings.Contains(sent, "look at one") != selected || strings.Contains(sent, "look at other") {
			t.Fatalf("selected %v: sent %s", selected, sent)
		}
		s.handInbox(context.Background())
		s.inbox.handing.Lock()
		s.inbox.handing.Unlock() //nolint:staticcheck // waiting for the pass
		if !forwarded(s)["other"] || linkedTo(s, other) != todo.ID {
			t.Fatal("the ordinary pass does not forward the other one: the case proves nothing")
		}
	}
}
