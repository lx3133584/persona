package db

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFeedPageUpdatedCardsDoNotStarveProgress(t *testing.T) {
	// DELETE removes the fixture rows but retains index pages that can change a
	// later planner assertion after statistics refresh. Keep this bulk fixture
	// in its own migrated clone, including its table/index/catalog state.
	d, err := Open(context.Background(), migratedDatabase(t, AllSets), AllSets)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	ctx := context.Background()
	conversation := fmt.Sprintf("feed-page-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := d.pool.Exec(cleanup, `DELETE FROM assistant_feed WHERE conversation = $1`, conversation); err != nil {
			t.Error(err)
		}
	})
	oldAt := time.Now().UTC().Truncate(time.Microsecond).Add(-3 * time.Hour)
	since, until := oldAt.Add(time.Hour), oldAt.Add(2*time.Hour)
	updated := since.Add(time.Minute)
	// All 500 already-dismissed cards retain the same old at. Their newly
	// persisted updated_at makes them eligible for the incremental request.
	_, err = d.pool.Exec(ctx, `INSERT INTO assistant_feed (id,conversation,at,kind,ref,body,updated_at)
		SELECT $1 || '-' || lpad(n::text,3,'0'),$1,$2,'message','synthetic-item-' || n,
			jsonb_build_object('draft','Old progress','dismissed_at',$3::timestamptz,'dismissal_id','synthetic-decision'),$3
		FROM generate_series(0,499) n`, conversation, oldAt, updated)
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.pool.Exec(ctx, `INSERT INTO assistant_feed (id,conversation,at,kind,ref,body)
		VALUES ($1,$2,$3,'message','synthetic-new-item','{"draft":"New progress"}')`, conversation+"-new", conversation, since.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	first, err := d.FeedPage(ctx, conversation, since, until, time.Time{}, "", 500)
	if err != nil || len(first) != 500 {
		t.Fatalf("first page: %d %v", len(first), err)
	}
	if first[0].ID != conversation+"-000" || first[499].ID != conversation+"-499" {
		t.Fatalf("tie order: %s .. %s", first[0].ID, first[499].ID)
	}
	// A change newer than the frozen window belongs to the next incremental
	// traversal, not a later page of this one.
	_, err = d.pool.Exec(ctx, `UPDATE assistant_feed SET updated_at=$2 WHERE id=$1`, conversation+"-000", until.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	last := first[len(first)-1]
	second, err := d.FeedPage(ctx, conversation, since, until, last.At, last.ID, 500)
	if err != nil || len(second) != 1 || second[0].ID != conversation+"-new" {
		t.Fatalf("second page: %+v %v", second, err)
	}
	seen := map[string]bool{}
	for _, row := range append(first, second...) {
		if seen[row.ID] {
			t.Fatalf("duplicate row: %s", row.ID)
		}
		seen[row.ID] = true
	}
	if len(seen) != 501 {
		t.Fatalf("returned %d rows, want 501", len(seen))
	}
	next, err := d.FeedPage(ctx, conversation, until, until.Add(2*time.Minute), time.Time{}, "", 500)
	if err != nil || len(next) != 1 || next[0].ID != conversation+"-000" {
		t.Fatalf("next change window: %+v %v", next, err)
	}
	// Legacy pagination is deliberately unchanged, including its old-row
	// selection; only clients opting into FeedPage use the stable boundary.
	legacy, err := d.Feed(ctx, conversation, since, 500)
	if err != nil || len(legacy) != 500 || legacy[0].ID != conversation+"-000" {
		t.Fatalf("legacy feed changed: %+v %v", legacy, err)
	}
}

func TestFeedPageSentAndDismissedCardListedOnce(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	conversation := fmt.Sprintf("feed-page-sent-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := d.pool.Exec(cleanup, `DELETE FROM assistant_feed WHERE conversation=$1`, conversation); err != nil {
			t.Error(err)
		}
	})
	old := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	since, until := old.Add(time.Minute), old.Add(10*time.Minute)
	_, err := d.pool.Exec(ctx, `INSERT INTO assistant_feed (id,conversation,at,kind,ref,body,sent_at,updated_at)
		VALUES ($1,$1,$2,'message','synthetic-item','{}',$3,$3)`, conversation, old, since.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := d.FeedPage(ctx, conversation, since, until, time.Time{}, "", 500)
	if err != nil || len(rows) != 1 {
		t.Fatalf("card counted twice: %+v %v", rows, err)
	}
}

func TestFeedPageIncludesDispatchedPlanAtItsOriginalPosition(t *testing.T) {
	d, err := Open(t.Context(), migratedDatabase(t, AllSets), AllSets)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	since, until := at.Add(time.Minute), at.Add(10*time.Minute)
	plan := TaskPlanRow{ID: "plan", Conversation: "conversation", State: "open", Tasks: []byte("[]"), CreatedAt: at, UpdatedAt: at}
	if err := d.CreateTaskPlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	item := FeedRow{ID: "feed-plan", Conversation: plan.Conversation, At: at, Kind: "plan", Ref: plan.ID, Body: []byte("{}")}
	if err := d.AppendFeed(ctx, item); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.UpdateTaskPlan(ctx, plan.ID, "open", "started", plan.Tasks, since.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("start: %v %v", ok, err)
	}
	handoff := FeedRow{ID: "feed-handoff", Conversation: plan.Conversation, At: at.Add(-time.Second), Kind: "machine_handoff", Body: []byte("{}")}
	if err := d.AppendFeed(ctx, handoff); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.UpdateMachineHandoff(ctx, handoff.ID, handoff.Body, []byte(`{"updated":true}`), since.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("update machine handoff: %v %v", ok, err)
	}
	check := func(rows []FeedRow, err error) {
		t.Helper()
		if err != nil || len(rows) != 2 || rows[0].ID != handoff.ID || !rows[0].At.Equal(handoff.At) ||
			rows[1].ID != item.ID || !rows[1].At.Equal(item.At) {
			t.Fatalf("expected both changed cards at their original positions: %+v %v", rows, err)
		}
	}
	check(d.FeedPage(ctx, plan.Conversation, since, until, time.Time{}, "", 5))
	check(d.Feed(ctx, plan.Conversation, since, 5))
}

// FeedOpen keeps, from before a bounded feed read's window, only the cards that still ask something of the owner:
// an open plan, an unfinished to-do's task and start_remedy cards, an unsent and undismissed message card (#23048).
func TestFeedOpenKeepsOnlyCardsThatStillAsk(t *testing.T) {
	d, err := Open(t.Context(), migratedDatabase(t, AllSets), AllSets)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := t.Context()
	since := time.Now().UTC().Truncate(time.Microsecond).Add(-24 * time.Hour)
	old := since.Add(-time.Hour)
	for _, p := range []TaskPlanRow{{ID: "plan-open", State: "open"}, {ID: "plan-started", State: "started"}} {
		p.Conversation, p.Tasks, p.CreatedAt, p.UpdatedAt = "window-chat", []byte("[]"), old, old
		if err := d.CreateTaskPlan(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.pool.Exec(ctx, `INSERT INTO todos (id, title, done_at) VALUES
		('todo-open', 'Synthetic open task', NULL), ('todo-done', 'Synthetic done task', $1)`, old); err != nil {
		t.Fatal(err)
	}
	sent, dismissed := `{"draft":"Synthetic reply","sent_at":"2026-01-01T00:00:00Z"}`, `{"draft":"Synthetic reply","dismissed_at":"2026-01-01T00:00:00Z"}`
	for _, c := range []FeedRow{
		{ID: "a-plan-open", Kind: "plan", Ref: "plan-open"}, {ID: "b-plan-started", Kind: "plan", Ref: "plan-started"},
		{ID: "c-task-open", Kind: "task", Ref: "todo-open"}, {ID: "d-task-done", Kind: "task", Ref: "todo-done"},
		{ID: "e-remedy-open", Kind: "start_remedy", Ref: "todo-open"}, {ID: "f-draft", Kind: "message", Ref: "synthetic-item"},
		{ID: "g-dismissed", Kind: "message", Ref: "synthetic-item", Body: []byte(dismissed)},
		{ID: "h-sent", Kind: "message", Ref: "synthetic-item", Body: []byte(sent)},
		{ID: "i-receipt", Kind: "receipt", Ref: "todo-open"},
		{ID: "j-recent", Kind: "message", Ref: "synthetic-item", At: since.Add(time.Minute)},
		{ID: "k-before-floor", Kind: "message", Ref: "synthetic-item", At: old.Add(-2 * time.Hour)},
		{ID: "l-other-chat", Conversation: "other-chat", Kind: "message", Ref: "synthetic-item"},
	} {
		c.Conversation, c.At = cmp.Or(c.Conversation, "window-chat"), cmp.Or(c.At, old)
		if err := d.AppendFeed(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	ids := func(rows []FeedRow, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, row := range rows {
			out = append(out, row.ID)
		}
		return strings.Join(out, " ")
	}
	floor := old.Add(-time.Hour)
	if got := ids(d.FeedOpen(ctx, "window-chat", floor, since, 500)); got != "a-plan-open c-task-open e-remedy-open f-draft" {
		t.Fatalf("open cards: %q", got)
	}
	// A card exactly at the window's start is still before it; the limit keeps the newest, oldest first.
	if got := ids(d.FeedOpen(ctx, "window-chat", floor, old, 2)); got != "e-remedy-open f-draft" {
		t.Fatalf("limited open cards: %q", got)
	}
	if got := ids(d.FeedOpen(ctx, "window-chat", old, since, 500)); got != "" {
		t.Fatalf("cards at the clear floor are after it: %q", got)
	}
	// Every conversation's message cards that wait for Send, whatever their age: the manager's trays list them.
	if got := ids(d.FeedDrafts(ctx)); got != "l-other-chat k-before-floor f-draft j-recent" {
		t.Fatalf("message cards neither sent nor dismissed: %q", got)
	}
}

// A message card is among what changed once its Inbox item is stored as closed, or as open again, and not before: the
// feed read that asks what changed since shows the card's new state only when it gets the card (feed/replydraft).
func TestFeedHasTheCardsOfAnItemThatClosesOrReopens(t *testing.T) {
	d, err := Open(t.Context(), migratedDatabase(t, AllSets), AllSets)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx, at := t.Context(), time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	for _, card := range []FeedRow{
		{ID: "waits", Kind: "message", Ref: "item", Body: []byte(`{"draft":"Got it."}`)},
		{ID: "dismissed", Kind: "message", Ref: "item", Body: []byte(`{"draft":"On it.","dismissed_at":"2026-01-02T03:04:05Z"}`)},
		{ID: "sent", Kind: "message", Ref: "item", Body: []byte(`{"draft":"Hi.","sent_at":"2026-01-02T03:04:05Z"}`)},
		{ID: "other", Kind: "message", Ref: "another", Body: []byte(`{"draft":"Hello."}`)},
		{ID: "status", Kind: "status", Ref: "item", Body: []byte(`{}`)},
	} {
		card.Conversation, card.At = "conversation", at
		if err := d.AppendFeed(ctx, card); err != nil {
			t.Fatal(err)
		}
	}
	const open, merged = `{"id":"item"}`, `{"id":"item","merged_into":"another"}`
	put := func(data string, done *time.Time) func() error {
		return func() error { return d.PutInboxItem(ctx, "item", []byte(data), at, done) }
	}
	if err := put(open, nil)(); err != nil {
		t.Fatal(err)
	}
	within := func(data string, done *time.Time, commit bool) func() error {
		return func() error {
			tx, err := d.pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if err := WriteInboxItems(ctx, tx, []InboxRow{{ID: "none", Data: []byte(`{}`), UpdatedAt: at, DoneAt: done},
				{ID: "item", Data: []byte(data), UpdatedAt: at, DoneAt: done}}); err != nil || !commit {
				return err
			}
			return tx.Commit(ctx)
		}
	}
	for _, step := range []struct {
		name    string
		write   func() error
		changed bool
	}{
		{"written, open as before", put(`{"id":"item","read":true}`, nil), false},
		{"closed, rolled back", within(open, &at, false), false},
		{"closed", put(open, &at), true},
		{"written, closed as before", put(`{"id":"item","read":true}`, &at), false},
		{"open again", put(open, nil), true},
		{"merged into another", put(merged, nil), true},
		{"the row it is in closes too", put(merged, &at), false},
		{"open again, from both", put(open, nil), true},
		{"closed with others", within(open, &at, true), true},
	} {
		since := time.Now().Add(-time.Microsecond) // as Postgres keeps it: before this write, and after the last one
		if err := step.write(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		want := ""
		if step.changed {
			want = "dismissed waits"
		}
		page, err := d.FeedPage(ctx, "conversation", since, time.Now(), time.Time{}, "", 50)
		rows, err2 := d.Feed(ctx, "conversation", since, 50)
		for read, rows := range map[string][]FeedRow{"a page": page, "the feed": rows} {
			var ids []string
			for _, r := range rows {
				ids = append(ids, r.ID)
				if !r.At.Equal(at) {
					t.Errorf("%s: %s has %s moved to %v", step.name, read, r.ID, r.At)
				}
			}
			slices.Sort(ids)
			if got := strings.Join(ids, " "); got != want || err != nil || err2 != nil {
				t.Errorf("%s: %s has %q (%v %v), want %q", step.name, read, got, err, err2, want)
			}
		}
	}
}

// A closing that waited for a lock marks the item's cards as changed when it got it, and never sets back what a decision
// on one marked meanwhile, nor does a decision set back what a closing marked: an app that read the feed in between has
// to get the card when it asks what changed.
func TestFeedHasACardThatChangedWhileItsItemWaitedToClose(t *testing.T) {
	d, err := Open(t.Context(), migratedDatabase(t, AllSets), AllSets)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	ctx := t.Context()
	card, decision := draftRows(t, d)
	open := []byte(`{"id":"synthetic-item","last":"message-1"}`)
	single := func(done *time.Time) error { return d.PutInboxItem(ctx, card.Ref, open, card.At, done) }
	among := func(done *time.Time) error {
		return d.PutInboxItems(ctx, []InboxRow{{ID: card.Ref, Data: open, UpdatedAt: card.At, DoneAt: done}})
	}
	changed := func(t *testing.T, since time.Time) {
		t.Helper()
		page, err := d.FeedPage(ctx, card.Conversation, since, time.Now(), time.Time{}, "", 10)
		rows, err2 := d.Feed(ctx, card.Conversation, since, 10)
		if err != nil || err2 != nil || len(page) != 1 || len(rows) != 1 {
			t.Fatalf("what changed since %v: %v %v, %v %v", since, page, err, rows, err2)
		}
	}
	reopen := func(t *testing.T) {
		t.Helper()
		if _, err := d.pool.Exec(ctx, `UPDATE assistant_feed SET body = $2, updated_at = NULL WHERE id = $1`, card.ID, card.Body); err != nil {
			t.Fatal(err)
		}
		if _, err := d.pool.Exec(ctx, `DELETE FROM inbox_items`); err != nil {
			t.Fatal(err)
		}
		if err := single(nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		gate  string // takes the lock it waits for
		close func(*time.Time) error
	}{
		{"for the item's row", `SELECT pg_backend_pid() FROM inbox_items WHERE id = 'synthetic-item' FOR SHARE`, single},
		{"for the item's row, with others", `SELECT pg_backend_pid() FROM inbox_items WHERE id = 'synthetic-item' FOR SHARE`, among},
		{"for the card", `SELECT pg_backend_pid() FROM assistant_feed WHERE id = 'draft-card' FOR SHARE`, single},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reopen(t)
			gate, err := d.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = gate.Rollback(ctx) }()
			var holder int32
			if err := gate.QueryRow(ctx, tc.gate).Scan(&holder); err != nil {
				t.Fatal(err)
			}
			done, closed := time.Now(), make(chan error, 1)
			go func() { closed <- tc.close(&done) }()
			for end, waits := time.Now().Add(20*time.Second), false; !waits; time.Sleep(5 * time.Millisecond) { // sleep-ok: poll interval of a deadline loop
				if err := d.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
					AND $1::int = ANY(pg_blocking_pids(pid)))`, holder).Scan(&waits); err != nil {
					t.Fatal(err)
				}
				if time.Now().After(end) {
					t.Fatal("the closing does not wait")
				}
			}
			since := time.Now().Add(-time.Microsecond) // as Postgres keeps it
			if tc.name != "for the card" {
				at := time.Now().UTC().Truncate(time.Microsecond)
				decision.ID, decision.SourceMessage, decision.CreatedAt = "decision "+tc.name, "draft:"+tc.name, at
				if ok, err := d.ApplyFeedDecision(ctx, card, dismissedBody(t, card, decision.ID, at), decision, at); err != nil || !ok {
					t.Fatalf("dismiss: %v %v", ok, err)
				}
				changed(t, since)
			}
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-closed; err != nil {
				t.Fatal(err)
			}
			changed(t, since)
		})
	}
	t.Run("with clocks that differ", func(t *testing.T) {
		at := func() (at time.Time) {
			if err := d.pool.QueryRow(ctx, `SELECT updated_at FROM assistant_feed WHERE id = $1`, card.ID).Scan(&at); err != nil {
				t.Fatal(err)
			}
			return at
		}
		done, ahead := time.Now(), time.Now().Truncate(time.Microsecond).Add(time.Hour)
		reopen(t) // the decisions and the reads are ahead of the database
		if _, err := d.pool.Exec(ctx, putInboxItemSQL, card.Ref, open, card.At, &done, ahead); err != nil {
			t.Fatal(err)
		}
		if got := at(); !got.Equal(ahead) {
			t.Fatalf("changed at %v, and it is %v", got, ahead)
		}
		if err := single(nil); err != nil { // and so was an earlier change
			t.Fatal(err)
		}
		if got := at(); !got.Equal(ahead) {
			t.Fatalf("set back from %v to %v", ahead, got)
		}
	})
	t.Run("a decision made before it and stored after it", func(t *testing.T) {
		reopen(t)
		at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Second)
		done, since := time.Now(), time.Now().Add(-time.Microsecond)
		if err := single(&done); err != nil {
			t.Fatal(err)
		}
		decision.ID, decision.SourceMessage, decision.CreatedAt = "decision before", "draft:before", at
		if ok, err := d.ApplyFeedDecision(ctx, card, dismissedBody(t, card, decision.ID, at), decision, at); err != nil || !ok {
			t.Fatalf("dismiss: %v %v", ok, err)
		}
		changed(t, since)
	})
}
