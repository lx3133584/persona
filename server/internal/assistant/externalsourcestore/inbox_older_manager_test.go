package externalsourcestore_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

// olderReady is how a manager from before routed_direction asks for the receipts to deliver, word for word. It would
// give one that says a direction to whoever the message's source is bound to. Do not bring it up to date.
const olderReady = `
	SELECT input, received_at, plan, watch_only FROM assistant_external_inbox_events
	WHERE NOT completed AND ready_at <= $1 ORDER BY ready_at, id LIMIT $2`

// While an older and a newer manager overlap, or after a rollback, the older one never gets a receipt with a direction,
// whatever became of the delivery so far, and still gets its own. The newer one gets both when they are due.
func TestRoutedReceiptsAreNotForAnOlderManager(t *testing.T) {
	d := open(t)
	ctx, now := t.Context(), time.Now().UTC().Truncate(time.Microsecond)
	source := ref{Provider: "push", Container: w.ExternalRefNode{Kind: "source", ID: "older_manager"}}
	event := func(key string) w.ExternalInboxEvent {
		return w.ExternalInboxEvent{Key: key, Ref: source, EventID: w.ExternalEventID(key), InboxID: "older_item", Cursor: "1", Path: []ref{source}}
	}
	routed, plain := event("older_routed"), event("older_plain")
	routed.RoutedDirection = "dir_example"
	row := db.InboxRow{ID: "older_item", UpdatedAt: now, DoneAt: &now, Data: []byte(`{"id":"older_item","last":"1","done_by":"routed"}`)}
	if err := d.SaveExternalInboxItems(ctx, nil, []w.ExternalInboxEvent{plain}, now); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveRoutedInboxItem(ctx, row, func([]byte) error { return nil }, routed, nil, "router", now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // the package's tests share the storage
		for _, key := range []string{routed.Key, plain.Key} {
			if err := d.SaveExternalInboxProgress(context.Background(), key, now, nil, true); err != nil {
				t.Error(err)
			}
		}
	})
	check := func(state string, at time.Time, due bool) {
		t.Helper()
		var older []string
		if err := d.Transaction(ctx, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, olderReady, at.Add(1000*time.Hour), 100)
			if err != nil {
				return err
			}
			for rows.Next() {
				var x w.ExternalInboxWork
				var watchOnly bool
				if err := rows.Scan(&x.ExternalInboxEvent, &x.ReceivedAt, &x.Plan, &watchOnly); err != nil {
					return err
				}
				older = append(older, x.Key)
			}
			return rows.Err()
		}); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(older, routed.Key) || !slices.Contains(older, plain.Key) {
			t.Errorf("%s: the older manager gets %q, want its own alone", state, older)
		}
		ready, err := d.ReadyExternalInboxEvents(ctx, at, 100)
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.ContainsFunc(ready, func(x w.ExternalInboxWork) bool {
			return x.Key == routed.Key && x.RoutedDirection == routed.RoutedDirection
		}); got != due {
			t.Errorf("%s: the newer manager gets it: %v, want %v", state, got, due)
		}
	}
	check("filed", now, true)
	plan := &w.ExternalInboxPlan{Owner: &w.ExternalInboxDelivery{Target: w.ExternalInboxTarget{ID: "dir_example", Kind: w.ExternalTargetDirection}}}
	for _, step := range []struct {
		state string
		when  time.Time
		tried bool
		due   bool
	}{{"waiting for a retry", now.Add(time.Hour), false, false}, {"being sent", now, true, true}, {"refused, to be tried again", now, false, true}} {
		plan.Owner.Tried = step.tried
		if err := d.SaveExternalInboxProgress(ctx, routed.Key, step.when, plan, false); err != nil {
			t.Fatal(err)
		}
		check(step.state, now, step.due)
	}
	check("an hour later", now.Add(time.Hour), true)
	plan.Owner.Tried, plan.Owner.Delivered = true, true
	if err := d.SaveExternalInboxProgress(ctx, routed.Key, now, plan, true); err != nil {
		t.Fatal(err)
	}
	check("delivered", now, false)
	if _, err := d.TakeInboxItem(ctx, routed, "tap", w.InboxOwnerTake{At: now}); err != nil {
		t.Fatal(err)
	}
	check("taken by the owner's hand-off", now, false)
	if err := d.InboxItemSent(ctx, routed.Key, "tap", "server", "main"); err != nil {
		t.Fatal(err)
	}
	check("handed over, its direction to be told", now, true)
}
