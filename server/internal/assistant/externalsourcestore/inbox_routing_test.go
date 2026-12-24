package externalsourcestore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

func TestExternalInboxLegacyClaimsAreAtomicAndKeepTheirOriginalRecipient(t *testing.T) {
	d, next := open(t), open(t)
	ctx, now := t.Context(), time.Now()
	event := func(id string) w.ExternalInboxEvent {
		return w.ExternalInboxEvent{Key: id, Ref: ref{Provider: "github"}, EventID: w.ExternalEventID(id)}
	}
	scoped, unclaimed, legacy := event("scoped"), event("unclaimed"), event("legacy")
	if err := d.SaveExternalInboxItems(ctx, nil, []w.ExternalInboxEvent{scoped}, now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.SaveExternalInboxProgress(context.Background(), scoped.Key, now, nil, true); err != nil {
			t.Error(err)
		}
	})
	claim := func(events []w.ExternalInboxEvent, owner string, want bool) {
		t.Helper()
		if ok, err := next.ClaimLegacyExternalInbox(ctx, events, owner, now); err != nil || ok != want {
			t.Fatalf("claim for %s: %t, %v, want %t", owner, ok, err, want)
		}
	}
	// A collision on one event must give every other event in the same legacy send back.
	unclaimed.Key = "first"
	claim([]w.ExternalInboxEvent{unclaimed, scoped}, "version_a", false)
	claim([]w.ExternalInboxEvent{unclaimed}, "version_b", true)
	claim([]w.ExternalInboxEvent{legacy}, "version_c", true)
	claim([]w.ExternalInboxEvent{legacy}, "version_c", true)
	claim([]w.ExternalInboxEvent{legacy}, "version_d", false)
	if err := d.SaveExternalInboxItems(ctx, nil, []w.ExternalInboxEvent{legacy}, now); err != nil {
		t.Fatal(err)
	}
	ready, err := d.ReadyExternalInboxEvents(ctx, now, 10)
	if err != nil || len(ready) != 1 || ready[0].Key != scoped.Key {
		t.Fatalf("scoped queue: %+v, %v", ready, err)
	}
}

// What sends an item to its direction is one commit: a source event another route has, or a write PostgreSQL refuses at
// the end, leaves no filed row, no receipt and no claim behind, and every source event is still there to take.
func TestSaveRoutedInboxItemIsAllOrNothing(t *testing.T) {
	d := open(t)
	ctx, now := t.Context(), time.Now()
	push := ref{Provider: "push", Container: w.ExternalRefNode{Kind: "source", ID: "routed_atomic"}}
	for _, tc := range []struct {
		name, owner string
		taken       bool // another route has the second of the source events
		want        error
	}{{"stored", "router", false, nil}, {"taken", "router", true, externalsourcestore.ErrExternalReceiptTaken}, {"refused", "rou\x00ter", false, nil}} {
		t.Run(tc.name, func(t *testing.T) {
			id := "routed_" + tc.name
			event := func(n string) w.ExternalInboxEvent {
				return w.ExternalInboxEvent{Key: id + n, Ref: push, EventID: w.ExternalEventID(id + n), InboxID: w.ExternalInboxItemID(id), Cursor: "1"}
			}
			routed, source := event("_routed"), []w.ExternalInboxEvent{event("_a"), event("_b")}
			routed.RoutedDirection = "dir_example"
			if tc.taken {
				if ok, err := d.ClaimLegacyExternalInbox(ctx, source[1:], "a task", now); err != nil || !ok {
					t.Fatalf("claim: %v, %v", ok, err)
				}
			}
			row := db.InboxRow{ID: id, UpdatedAt: now, DoneAt: &now, Data: []byte(`{"id":"` + id + `","last":"1","done_by":"routed"}`)}
			holds := func(stored []byte) error {
				if stored != nil {
					t.Errorf("no row was stored yet: %s", stored)
				}
				return nil
			}
			err := d.SaveRoutedInboxItem(ctx, row, holds, routed, source, tc.owner, now)
			stored := tc.name == "stored"
			if (err == nil) != stored || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("saved: %v", err)
			}
			rows, err := d.InboxItemsByID(ctx, []string{id})
			if err != nil || (rows[id] != nil) != stored {
				t.Fatalf("the row is there: %v, %v; want %v", rows[id] != nil, err, stored)
			}
			ready, err := d.ReadyExternalInboxEvents(ctx, now, 100)
			if err != nil || slices.ContainsFunc(ready, func(x w.ExternalInboxWork) bool { return x.Key == routed.Key }) != stored {
				t.Fatalf("the receipt is queued: %+v, %v; want %v", ready, err, stored)
			}
			if stored {
				if err := d.SaveExternalInboxProgress(ctx, routed.Key, now, nil, true); err != nil {
					t.Fatal(err)
				}
			}
			if ok, err := d.ClaimLegacyExternalInbox(ctx, source[:1], "another task", now); err != nil || ok == stored {
				t.Fatalf("the source event is free: %v, %v; want %v", ok, err, !stored)
			}
		})
	}
}

// The caller judges the row as storage has it when the route is written, not as it was read: a change that another
// writer commits while the route waits for the row is seen, and refusing it writes nothing.
func TestSaveRoutedInboxItemJudgesTheRowAsStored(t *testing.T) {
	d := open(t)
	ctx, now, id := t.Context(), time.Now(), "routed_judged"
	rowOf := func(data string) db.InboxRow {
		return db.InboxRow{ID: id, UpdatedAt: now, Data: []byte(`{"id":"` + id + `",` + data + `}`)}
	}
	if err := d.PutInboxItems(ctx, []db.InboxRow{rowOf(`"last":"1"`)}); err != nil {
		t.Fatal(err)
	}
	event := w.ExternalInboxEvent{Key: id + "_event", Ref: ref{Provider: "push", Container: w.ExternalRefNode{Kind: "source", ID: "routed_judged"}},
		EventID: w.ExternalEventID(id), InboxID: w.ExternalInboxItemID(id), Cursor: "1", RoutedDirection: "dir_example"}
	refused := errors.New("it moved on")
	written, commit, saved := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	other := make(chan error, 1)
	go func() {
		other <- open(t).Transaction(ctx, func(tx pgx.Tx) error {
			defer close(written)
			if err := db.WriteInboxItems(ctx, tx, []db.InboxRow{rowOf(`"last":"2"`)}); err != nil {
				return err
			}
			written <- struct{}{}
			<-commit
			return nil
		})
	}()
	<-written
	var judged []byte
	go func() {
		saved <- d.SaveRoutedInboxItem(ctx, rowOf(`"last":"1","done_by":"routed"`), func(stored []byte) error {
			judged = stored
			return refused
		}, event, nil, "router", now)
	}()
	select {
	case err := <-saved:
		t.Fatalf("the route did not wait for the row another writer holds: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(commit)
	if err := <-other; err != nil {
		t.Fatal(err)
	}
	if err := <-saved; !errors.Is(err, refused) {
		t.Fatalf("saved: %v", err)
	}
	var row struct {
		Last   string `json:"last"`
		DoneBy string `json:"done_by"`
	}
	if err := json.Unmarshal(judged, &row); err != nil || row.Last != "2" {
		t.Fatalf("judged %s (%v), want the row the other writer stored", judged, err)
	}
	rows, err := d.InboxItemsByID(ctx, []string{id})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rows[id], &row); err != nil || row.Last != "2" || row.DoneBy != "" {
		t.Fatalf("the refused route changed the row: %s (%v)", rows[id], err)
	}
	ready, err := d.ReadyExternalInboxEvents(ctx, now, 100)
	if err != nil || slices.ContainsFunc(ready, func(x w.ExternalInboxWork) bool { return x.Key == event.Key }) {
		t.Fatalf("the refused route left a receipt: %+v, %v", ready, err)
	}
}

func TestExternalInboxReceiptsCommitAndDeduplicateAcrossWriters(t *testing.T) {
	d := open(t)
	ctx := t.Context()
	now := time.Now()
	ev := w.ExternalInboxEvent{Key: "event_key", EventID: "comment:12", Ref: ref{Provider: "github"},
		Summary: "Synthetic review"}
	row := db.InboxRow{ID: "invalid", UpdatedAt: now, Data: []byte(`{"source":"\u0000"}`)}
	if err := d.SaveExternalInboxItems(ctx, []db.InboxRow{row}, []w.ExternalInboxEvent{ev}, now); err == nil {
		t.Fatal("invalid Inbox row committed its receipt")
	}
	if got, err := d.ReadyExternalInboxEvents(ctx, now, 5); err != nil || len(got) != 0 {
		t.Fatalf("partial commit: %+v, %v", got, err)
	}
	next := open(t)
	stores := []interface {
		SaveExternalInboxItems(context.Context, []db.InboxRow, []w.ExternalInboxEvent, time.Time) error
	}{d, next}
	var wg sync.WaitGroup
	errs := make(chan error, len(stores))
	for i, store := range stores {
		wg.Go(func() {
			key := fmt.Sprintf("inbox_%d", i)
			copy := ev
			copy.InboxID = w.ExternalInboxItemID(key)
			row := db.InboxRow{ID: key, UpdatedAt: now, Data: []byte(`{"source":"github"}`)}
			errs <- store.SaveExternalInboxItems(ctx, []db.InboxRow{row}, []w.ExternalInboxEvent{copy}, now)
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got, err := next.ReadyExternalInboxEvents(ctx, now, 5); err != nil || len(got) != 1 || got[0].EventID != ev.EventID {
		t.Fatalf("event receipt: %+v, %v", got, err)
	}
	plan := &w.ExternalInboxPlan{Owner: &w.ExternalInboxDelivery{
		Target: w.ExternalInboxTarget{ID: "todo_a", Kind: w.ExternalTargetTodo},
	}}
	if err := next.SaveExternalInboxProgress(ctx, ev.Key, time.Time{}, plan, true); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveExternalInboxItems(ctx, nil, []w.ExternalInboxEvent{ev}, now); err != nil {
		t.Fatal(err)
	}
	if got, err := d.ReadyExternalInboxEvents(ctx, now, 5); err != nil || len(got) != 0 {
		t.Fatalf("a replay re-opened a completed receipt: %+v, %v", got, err)
	}
	if owners, err := d.RecentExternalInboxOwners(ctx, ev.Ref, "other_event"); err != nil || len(owners) != 1 || owners[0].Target != plan.Owner.Target {
		t.Fatalf("a new event cannot find the old owner: %+v, %v", owners, err)
	}
}

func TestExternalInboxReceiptsSurviveRacingWritersOfOneEvent(t *testing.T) {
	stores := [...]*externalsourcestore.Store{open(t).Store, open(t).Store, open(t).Store, open(t).Store}
	ctx, now := t.Context(), time.Now()
	event := func(operation string, round int) w.ExternalInboxEvent {
		id := fmt.Sprintf("receipt_race_%s_%d", operation, round)
		return w.ExternalInboxEvent{Key: id, Ref: ref{Provider: "github"}, EventID: w.ExternalEventID(id)}
	}

	for round := range 25 {
		ev := event("save", round)
		t.Cleanup(func() {
			if err := stores[0].SaveExternalInboxProgress(context.Background(), ev.Key, now, nil, true); err != nil {
				t.Error(err)
			}
		})
		var wg sync.WaitGroup
		var errs [len(stores)]error
		start := make(chan struct{})
		for i, store := range stores {
			id := fmt.Sprintf("%s_inbox_%d", ev.Key, i)
			input := ev
			input.InboxID = w.ExternalInboxItemID(id)
			row := db.InboxRow{ID: id, UpdatedAt: now, Data: []byte(`{"source":"github"}`)}
			wg.Go(func() {
				<-start
				errs[i] = store.SaveExternalInboxItems(ctx, []db.InboxRow{row}, []w.ExternalInboxEvent{input}, now)
			})
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("save round %d writer %d: %v", round, i, err)
			}
		}
	}

	for round := range 25 {
		ev := event("claim", round)
		var wg sync.WaitGroup
		var errs [len(stores)]error
		var claimed [len(stores)]bool
		start := make(chan struct{})
		for i, store := range stores {
			owner := fmt.Sprintf("owner_%d", i)
			wg.Go(func() {
				<-start
				claimed[i], errs[i] = store.ClaimLegacyExternalInbox(ctx, []w.ExternalInboxEvent{ev}, owner, now)
			})
		}
		close(start)
		wg.Wait()
		winners := 0
		for i, err := range errs {
			if err != nil {
				t.Fatalf("claim round %d writer %d: %v", round, i, err)
			}
			if claimed[i] {
				winners++
			}
		}
		if winners != 1 {
			t.Fatalf("claim round %d: got %d winners, want 1", round, winners)
		}
	}
}

func TestExternalInboxSweepExcludesAnOverlappingManager(t *testing.T) {
	first, second := open(t), open(t)
	lease, err := first.AcquireExternalInboxSweepLease(t.Context(), "mgr-1", 2*time.Minute)
	if err != nil || lease == nil {
		t.Fatalf("first manager did not acquire its lease: lease=%v err=%v", lease, err)
	}
	t.Cleanup(func() { _ = first.ReleaseExternalInboxSweepLease(context.Background(), lease) })

	// While first holds the durable lease, second cannot acquire it, yet first holds zero open DB
	// transactions and can freely query the same pool even at MaxConns=1.
	other, err := second.AcquireExternalInboxSweepLease(t.Context(), "mgr-2", 2*time.Minute)
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	if other != nil {
		t.Fatalf("overlapping manager acquired sweep lease while first still holds it: %+v", other)
	}
	if err := first.RenewExternalInboxSweepLease(t.Context(), lease, 2*time.Minute); err != nil {
		t.Fatalf("first renew: %v", err)
	}
	if _, err := first.ReadyExternalInboxEvents(t.Context(), time.Now().UTC(), 10); err != nil {
		t.Fatalf("query while holding background lease: %v", err)
	}
	if err := first.ReleaseExternalInboxSweepLease(t.Context(), lease); err != nil {
		t.Fatalf("first release: %v", err)
	}
	next, err := second.AcquireExternalInboxSweepLease(t.Context(), "mgr-2", 2*time.Minute)
	if err != nil || next == nil {
		t.Fatalf("second manager did not acquire lease after release: lease=%v err=%v", next, err)
	}
	if err := second.ReleaseExternalInboxSweepLease(t.Context(), next); err != nil {
		t.Fatalf("second release: %v", err)
	}
}
