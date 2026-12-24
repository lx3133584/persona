//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
)

// commitOrderStore is the Postgres store with hooks around the writes of one Inbox row.
type commitOrderStore struct {
	*repositorystore.Store
	id     string
	mu     sync.Mutex
	before func()             // once, right before the projection's transaction
	put    func(n int) string // the n-th plain write of the row: "", "pause" or "fail"
	puts   int
	paused chan struct{}
	resume chan struct{}
}

func (s *commitOrderStore) CommitExternalProjection(ctx context.Context, live w.ExternalRoutingConfiguration, feeds []db.FeedRow, inbox *db.InboxRow, key string, when time.Time, plan *w.ExternalInboxPlan) ([]string, error) {
	s.mu.Lock()
	hook := s.before
	s.before = nil
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return s.Store.CommitExternalProjection(ctx, live, feeds, inbox, key, when, plan)
}

func (s *commitOrderStore) PutInboxItem(ctx context.Context, id string, data []byte, updated time.Time, done *time.Time) error {
	return s.Store.PutInboxItem(ctx, id, s.next(id, data), updated, done)
}

func (s *commitOrderStore) SaveInboxItemOver(ctx context.Context, row db.InboxRow, holds func([]byte) error) error {
	row.Data = s.next(row.ID, row.Data)
	return s.Store.SaveInboxItemOver(ctx, row, holds)
}

// next is what a plain write of the row, or the worker's guarded one, writes in its turn.
func (s *commitOrderStore) next(id string, data []byte) []byte {
	what := ""
	if id == s.id && s.put != nil {
		s.mu.Lock()
		s.puts++
		what = s.put(s.puts)
		s.mu.Unlock()
	}
	switch what {
	case "pause":
		close(s.paused)
		<-s.resume
	case "fail":
		data = []byte("{") // PostgreSQL itself refuses the row
	}
	return data
}

// commitOrderPlan collects one item and returns its receipt with a plan that writes one FYI (and asks, with ask).
func commitOrderPlan(t *testing.T, f externalRoutingFixture, target externalTarget, thread string, ask bool) (string, externalInboxReady, time.Time) {
	t.Helper()
	ctx := t.Context()
	f.bind(t, externalPushRef(), target, externalRealtime())
	thing := externalPush(thread, "c1", "an update")
	thing.Context = ""
	now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
	work, err := f.store.ReadyExternalInboxEvents(ctx, now, 10)
	if err != nil || len(work) != 1 {
		t.Fatalf("expected one receipt: %+v, %v", work, err)
	}
	if err := f.Service.ensureTodosLoaded(ctx); err != nil {
		t.Fatal(err)
	}
	sel, err := f.Service.externalSelection(ctx, f.store, work[0])
	if err != nil || len(sel.Candidates()) != 1 {
		t.Fatalf("expected one candidate: %+v, %v", sel.Candidates(), err)
	}
	plan := w.ExternalInboxPlan{Admitted: true, Ask: ask, FYI: []externalDelivery{sel.Candidates()[0].Recipient()}}
	if err := f.store.SaveExternalInboxProgress(ctx, work[0].Key, now, &plan, false); err != nil {
		t.Fatal(err)
	}
	return connectorInboxItemID("push", thing.Thread, thing.Last), externalInboxReady{work: work[0], selection: sel, plan: plan}, now
}

func commitOrderRow(t *testing.T, f externalRoutingFixture, id string) *InboxItem {
	t.Helper()
	raw, err := f.store.LoadExternalInboxItem(context.WithoutCancel(t.Context()), w.ExternalInboxItemID(id))
	var row InboxItem
	if err != nil || json.Unmarshal(raw, &row) != nil {
		t.Fatalf("read the stored Inbox row: %s, %v", raw, err)
	}
	return &row
}

func commitOrderReload(t *testing.T, f externalRoutingFixture, id string) *InboxItem {
	t.Helper()
	next := New(Options{Hub: newFakeHub().withMachine(), Store: func() Store { return f.store }, Logf: testLogf(t)})
	if err := next.inboxReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	next.inbox.mu.Lock()
	defer next.inbox.mu.Unlock()
	if next.inbox.items[id] == nil {
		t.Fatalf("a restart does not load %s", id)
	}
	return next.inbox.items[id]
}

// A projection that changes no Inbox row (the item is being handled, or its question was already asked) and an archive
// of the same item: either the archive is stored first and nothing is projected, or the projection is stored first and
// goes out once.
func TestPhase2ProjectionWithoutRowAndArchiveAreOrderedPG(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ask      bool
		elsewise bool // another manager archives the row
	}{{"fyi", false, false}, {"ask", true, false}, {"fyi/another manager", false, true}, {"ask/another manager", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			target := f.todo(t, "todo_order", "")
			id, ready, now := commitOrderPlan(t, f, target, "order", tc.ask)
			b := &f.Service.inbox
			b.mu.Lock()
			it := b.items[id]
			it.Handling = &InboxHandling{Owner: HandlingOwner, State: HandlingWaiting}
			if tc.ask {
				it.ExternalAsked = ready.work.Key
			}
			b.mu.Unlock()
			if failed := f.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
				t.Fatalf("seed: %v", failed)
			}
			archived := make(chan error, 1)
			archivedFirst := false
			st := &commitOrderStore{Store: f.store, id: id, before: func() {
				if tc.elsewise {
					row, at := commitOrderRow(t, f, id), time.Now().UTC()
					row.DoneAt, row.DoneBy = &at, "user"
					raw, _ := json.Marshal(row)
					archived <- f.store.PutInboxItem(ctx, id, raw, row.UpdatedAt, &at)
				} else {
					go func() {
						_, err := f.Service.setInboxDone(ctx, id, true, false)
						archived <- err
					}()
					// An archive that has to wait for the projection never lands here.
					ownerActionPoll(t, 2*time.Second, func() bool { return !commitOrderRow(t, f, id).open() })
				}
				archivedFirst = !commitOrderRow(t, f, id).open()
			}}
			f.Service.setStore(func() Store { return st })
			err := f.Service.deliverExternalPlan(ctx, st, now, ready)
			if err := <-archived; err != nil {
				t.Fatalf("archive: %v", err)
			}
			feeds := len(f.feed(t, target))
			pending, readErr := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if archivedFirst && (feeds != 0 || len(pending) != 1) {
				t.Errorf("the archive was stored first, yet %d updates went out and %d receipts wait (want 0 and 1): %v", feeds, len(pending), err)
			}
			if !archivedFirst && (feeds != 1 || len(pending) != 0) {
				t.Errorf("the projection was stored first, yet %d updates went out and %d receipts wait (want 1 and 0): %v", feeds, len(pending), err)
			}
			for _, at := range []time.Duration{time.Hour, 2 * time.Hour} {
				if err := f.Service.sweepExternalInbox(ctx, now.Add(at)); err != nil && !errors.Is(err, errExternalCollectionPending) {
					t.Fatal(err)
				}
			}
			if after := len(f.feed(t, target)); after != feeds {
				t.Errorf("a later sweep changed the updates from %d to %d", feeds, after)
			}
			if left, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(3*time.Hour), 10); err != nil || len(left) != 0 {
				t.Errorf("the receipt never completed: %+v, %v", left, err)
			}
			b.mu.Lock()
			open := b.items[id].open()
			b.mu.Unlock()
			if row := commitOrderRow(t, f, id); open || row.open() {
				t.Errorf("the item did not stay archived: memory open=%t, PG open=%t", open, row.open())
			}
		})
	}
}

// The user moves an item while the receipt of a delivered hard rule, whose row still has the old parent, is being
// stored; the move's own row then fails. The user is told so, and the item is where the row says. The move is made in
// its turn to be saved, so it is not in memory while it waits.
func TestPhase2FailedParentMoveAfterReceiptCommitPG(t *testing.T) {
	f := newExternalRoutingFixture(t)
	ctx := t.Context()
	thing := externalPush("parent", "c1", "initial")
	thing.Context = ""
	f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
	id := connectorInboxItemID("push", thing.Thread, thing.Last)
	op := externalRuleDeliveryOp("rule_parent", "e1")
	parentA, parentB := f.todo(t, "todo_parent_a", ""), f.todo(t, "todo_parent_b", "")
	b := &f.Service.inbox
	b.mu.Lock()
	it := b.items[id]
	it.Parent = &InboxParent{Kind: ParentTodo, ID: string(parentA.ID), By: ParentByUser}
	it.ExternalRoute = &w.InboxExternalRoute{RuleID: "rule_parent", EventID: "e1", Cursor: "c1", Active: true, HandoffOp: op,
		MachineID: "server", SessionID: "s_parent"}
	b.mu.Unlock()
	if failed := f.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
		t.Fatalf("seed: %v", failed)
	}
	st := &commitOrderStore{Store: f.store, id: id, paused: make(chan struct{}), resume: make(chan struct{}),
		put: func(n int) string { return map[int]string{1: "pause", 2: "fail"}[n] }}
	f.Service.setStore(func() Store { return st })
	marked := make(chan error, 1)
	go func() { marked <- f.Service.markHardRuleDelivered(ctx, id, op) }()
	select {
	case <-st.paused:
	case <-time.After(10 * time.Second):
		t.Fatal("the delivery receipt did not reach its write")
	}
	moved := make(chan int, 1)
	turn := inboxOpCtx{Context: ctx, once: &sync.Once{}, entered: make(chan struct{})}
	go func() {
		_, code, _ := f.Service.setInboxParent(turn, id, &InboxParent{Kind: ParentTodo, ID: string(parentB.ID)})
		moved <- code
	}()
	parentOf := func() string {
		b.mu.Lock()
		defer b.mu.Unlock()
		if it.Parent == nil {
			return ""
		}
		return it.Parent.ID
	}
	select {
	case <-turn.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the move did not start")
	}
	if got := parentOf(); got != string(parentA.ID) {
		t.Errorf("the move that waits for its turn is in memory already: %q", got)
	}
	close(st.resume)
	if err := <-marked; err != nil {
		t.Fatalf("delivery receipt: %v", err)
	}
	code := <-moved
	f.Service.setStore(func() Store { return f.store })
	row, again := commitOrderRow(t, f, id), commitOrderReload(t, f, id)
	if code != http.StatusInternalServerError || row.Parent == nil || row.Parent.ID != string(parentA.ID) {
		t.Fatalf("setup: the move answered %d and PG has %+v, want 500 and the old parent", code, row.Parent)
	}
	if got := parentOf(); got != row.Parent.ID || again.Parent == nil || again.Parent.ID != row.Parent.ID {
		t.Errorf("after the failed move memory has %q, PG %q, a restart %+v", got, row.Parent.ID, again.Parent)
	}
	b.mu.Lock()
	delivered := hardRuleOpDelivered(it.ExternalRoute, op)
	b.mu.Unlock()
	if !delivered || !hardRuleOpDelivered(row.ExternalRoute, op) {
		t.Errorf("the delivery receipt was lost: memory %t, PG %t", delivered, hardRuleOpDelivered(row.ExternalRoute, op))
	}
}

// An FYI is stored (tier, update and receipt) while an archive of the item waits, and the archive then fails: the item
// is open again with the stored tier, since the completed receipt never brings it back.
func TestPhase2CommittedFYISurvivesFailedArchivePG(t *testing.T) {
	f := newExternalRoutingFixture(t)
	ctx := t.Context()
	target := f.todo(t, "todo_fyi_archive", "")
	id, ready, now := commitOrderPlan(t, f, target, "fyi-archive", false)
	b := &f.Service.inbox
	b.mu.Lock()
	seed := b.items[id]
	seed.Tier = TierAction
	b.mu.Unlock()
	if failed := f.Service.saveInbox(ctx, []*InboxItem{seed}); len(failed) != 0 {
		t.Fatalf("seed: %v", failed)
	}
	archived := make(chan error, 1)
	st := &commitOrderStore{Store: f.store, id: id, put: func(n int) string { return map[int]string{1: "fail"}[n] }}
	st.before = func() {
		go func() {
			_, err := f.Service.setInboxDone(ctx, id, true, false)
			archived <- err
		}()
		if !ownerActionPoll(t, 10*time.Second, func() bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			return !b.items[id].open()
		}) {
			t.Error("the archive did not start")
		}
	}
	f.Service.setStore(func() Store { return st })
	err := f.Service.deliverExternalPlan(ctx, st, now, ready)
	if archiveErr := <-archived; archiveErr == nil {
		t.Fatal("setup: the archive did not fail")
	}
	f.Service.setStore(func() Store { return f.store })
	row, again := commitOrderRow(t, f, id), commitOrderReload(t, f, id)
	if feeds := len(f.feed(t, target)); feeds != 1 || row.Tier != TierFYI || !row.open() {
		t.Fatalf("setup: %d updates, PG tier %q open=%t (%v), want one update on an open FYI", feeds, row.Tier, row.open(), err)
	}
	b.mu.Lock()
	it := *b.items[id]
	b.mu.Unlock()
	if it.Tier != row.Tier || it.TriagedAt != row.TriagedAt || it.TriagedBy != row.TriagedBy || !it.open() || again.Tier != row.Tier {
		t.Errorf("memory has tier %q (%s at %q, open=%t), PG %q (%s at %q), a restart %q",
			it.Tier, it.TriagedBy, it.TriagedAt, it.open(), row.Tier, row.TriagedBy, row.TriagedAt, again.Tier)
	}
	if left, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10); err != nil || len(left) != 0 {
		t.Errorf("the receipt did not complete: %+v, %v", left, err)
	}
}
