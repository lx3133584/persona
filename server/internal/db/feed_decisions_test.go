package db

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"
)

func draftRows(t *testing.T, d *DB) (FeedRow, TodoDecisionRow) {
	t.Helper()
	ctx := context.Background()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := d.pool.Exec(cleanup, `DELETE FROM assistant_feed WHERE id IN ('draft-card', 'repeated-card', 'new-progress-card')`); err != nil {
			t.Error(err)
		}
	})
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	if _, err := d.pool.Exec(ctx, `INSERT INTO todos (id, title, origin) VALUES ('draft-task', 'Synthetic task', 'draft-conversation')`); err != nil {
		t.Fatal(err)
	}
	card := FeedRow{ID: "draft-card", Conversation: "draft-conversation", Kind: "message", Ref: "synthetic-item", At: at,
		Body: json.RawMessage(`{"todo_id":"draft-task","draft":"Verification is in progress.","progress_version":"progress-1","message_version":"message-1"}`)}
	if err := d.AppendFeed(ctx, card); err != nil {
		t.Fatal(err)
	}
	decision := TodoDecisionRow{ID: "draft-decision", TodoID: "draft-task", Source: DecisionCard, SourceMessage: "draft:draft-card:1",
		Question: "Synthetic progress reply", Choice: "Do not handle this draft", CreatedAt: at.Add(time.Minute)}
	return card, decision
}

func dismissedBody(t *testing.T, card FeedRow, id string, at time.Time) json.RawMessage {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(card.Body, &body); err != nil {
		t.Fatal(err)
	}
	body["dismissal_id"], body["dismissed_at"], body["dismissal_updated_at"] = id, at, at
	raw, _ := json.Marshal(body)
	return raw
}

func TestFeedDraftDecisionDurableUndo(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	card, decision := draftRows(t, d)
	body := dismissedBody(t, card, decision.ID, decision.CreatedAt)
	if ok, err := d.ApplyFeedDecision(ctx, card, body, decision, decision.CreatedAt); err != nil || !ok {
		t.Fatalf("dismiss: %v %v", ok, err)
	}
	// A fresh pool observes both the card and its task audit; this is a manager
	// reload, not a database-server restart.
	d2, err := Open(ctx, os.Getenv("PERSONA_TEST_DATABASE_URL"), AllSets)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	current, err := d2.FeedItem(ctx, card.ID)
	if err != nil || current == nil {
		t.Fatalf("reload: %+v %v", current, err)
	}
	list, err := d2.ListTodoDecisions(ctx, decision.TodoID, true)
	if err != nil || len(list) != 1 || list[0].ID != decision.ID {
		t.Fatalf("audit: %+v %v", list, err)
	}
	rows, err := d2.Feed(ctx, card.Conversation, card.At, 100)
	if err != nil || len(rows) != 1 || rows[0].ID != card.ID {
		t.Fatalf("incremental dismiss: %+v %v", rows, err)
	}
	undoAt := decision.CreatedAt.Add(time.Minute)
	undo := decision
	undo.ID, undo.SourceMessage, undo.Choice, undo.SupersedesID, undo.CreatedAt = "undo-decision", "draft:draft-card:2", "Return this draft to pending", decision.ID, undoAt
	var restored map[string]any
	_ = json.Unmarshal(current.Body, &restored)
	delete(restored, "dismissal_id")
	delete(restored, "dismissed_at")
	restored["dismissal_updated_at"] = undoAt
	raw, _ := json.Marshal(restored)
	if ok, err := d2.ApplyFeedDecision(ctx, *current, raw, undo, undoAt); err != nil || !ok {
		t.Fatalf("Undo: %v %v", ok, err)
	}
	rows, err = d.Feed(ctx, card.Conversation, decision.CreatedAt, 100)
	if err != nil || len(rows) != 1 || string(rows[0].Body) == string(current.Body) {
		t.Fatalf("incremental Undo: %+v %v", rows, err)
	}
	list, err = d.ListTodoDecisions(ctx, decision.TodoID, false)
	if err != nil || len(list) != 1 || list[0].ID != undo.ID {
		t.Fatalf("superseding audit: %+v %v", list, err)
	}
	var doneAt *time.Time
	if err := d.pool.QueryRow(ctx, `SELECT done_at FROM todos WHERE id = $1`, decision.TodoID).Scan(&doneAt); err != nil || doneAt != nil {
		t.Fatalf("task closed: %v %v", doneAt, err)
	}
}

func TestFeedDraftDecisionConcurrentCAS(t *testing.T) {
	d := open(t)
	card, decision := draftRows(t, d)
	d2, err := Open(context.Background(), os.Getenv("PERSONA_TEST_DATABASE_URL"), AllSets)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	start := make(chan struct{})
	var wg sync.WaitGroup
	var results [2]bool
	var errs [2]error
	for i, st := range []*DB{d, d2} {
		wg.Go(func() {
			<-start
			row := decision
			if i == 1 {
				row.ID, row.SourceMessage = "other-decision", "draft:draft-card:other"
			}
			results[i], errs[i] = st.ApplyFeedDecision(context.Background(), card, dismissedBody(t, card, row.ID, row.CreatedAt), row, row.CreatedAt)
		})
	}
	close(start)
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || results[0] == results[1] {
		t.Fatalf("CAS: %v %v", results, errs)
	}
	list, err := d.ListTodoDecisions(context.Background(), decision.TodoID, true)
	if err != nil || len(list) != 1 {
		t.Fatalf("duplicate audit: %+v %v", list, err)
	}
}

func TestFeedDraftOlderDismissDoesNotChangeNewerCard(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	card, decision := draftRows(t, d)
	newer := card
	newer.ID, newer.At = "new-progress-card", decision.CreatedAt
	newer.Body = json.RawMessage(`{"todo_id":"draft-task","draft":"Verification passed.","progress_version":"progress-2","message_version":"message-1"}`)
	if ok, err := d.AppendDraftFeed(ctx, newer); err != nil || !ok {
		t.Fatalf("new draft: %v %v", ok, err)
	}
	if ok, err := d.ApplyFeedDecision(ctx, card, dismissedBody(t, card, decision.ID, decision.CreatedAt), decision, decision.CreatedAt); err != nil || !ok {
		t.Fatalf("older exact dismissal: %v %v", ok, err)
	}
	current, err := d.FeedItem(ctx, newer.ID)
	if err != nil || current == nil {
		t.Fatalf("newer card: %+v %v", current, err)
	}
	var body map[string]any
	_ = json.Unmarshal(current.Body, &body)
	if body["draft"] != "Verification passed." || body["dismissal_id"] != nil {
		t.Fatalf("newer card changed: %s", current.Body)
	}
	older, _ := d.FeedItem(ctx, card.ID)
	undo := decision
	undo.ID, undo.SourceMessage, undo.SupersedesID, undo.CreatedAt = "stale-undo", "draft:draft-card:undo", decision.ID, decision.CreatedAt.Add(time.Minute)
	if ok, err := d.ApplyFeedDecision(ctx, *older, card.Body, undo, undo.CreatedAt); err != nil || ok {
		t.Fatalf("older Undo: %v %v", ok, err)
	}
}

func TestFeedDraftDecisionRollbackAndNewProgress(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	card, decision := draftRows(t, d)
	body := dismissedBody(t, card, decision.ID, decision.CreatedAt)
	bad := decision
	bad.SupersedesID = "missing-decision"
	if ok, err := d.ApplyFeedDecision(ctx, card, body, bad, bad.CreatedAt); ok || !errors.Is(err, ErrDecisionSupersede) {
		t.Fatalf("audit failure: %v %v", ok, err)
	}
	current, _ := d.FeedItem(ctx, card.ID)
	var decoded map[string]any
	_ = json.Unmarshal(current.Body, &decoded)
	if decoded["dismissal_id"] != nil {
		t.Fatalf("card committed without audit: %s", current.Body)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if ok, err := d.ApplyFeedDecision(cancelled, card, body, decision, decision.CreatedAt); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled write: %v %v", ok, err)
	}
	if ok, err := d.ApplyFeedDecision(ctx, card, body, decision, decision.CreatedAt); !ok || err != nil {
		t.Fatalf("retry: %v %v", ok, err)
	}
	// Producer suppression survives a reload and ignores wording changes until
	// there is a new source message or actual Agent progress generation.
	repeated := card
	repeated.ID, repeated.At = "repeated-card", decision.CreatedAt.Add(time.Minute)
	repeated.Body = json.RawMessage(`{"todo_id":"draft-task","draft":"Still verifying.","progress_version":"progress-1","message_version":"message-1"}`)
	if ok, err := d.AppendDraftFeed(ctx, repeated); err != nil || ok {
		t.Fatalf("same progress resurfaced: %v %v", ok, err)
	}
	repeated.ID, repeated.Body = "new-progress-card", json.RawMessage(`{"todo_id":"draft-task","draft":"Verification passed.","progress_version":"progress-2","message_version":"message-1"}`)
	if ok, err := d.AppendDraftFeed(ctx, repeated); err != nil || !ok {
		t.Fatalf("new progress hidden: %v %v", ok, err)
	}
	current, _ = d.FeedItem(ctx, card.ID)
	undo := decision
	undo.ID, undo.SourceMessage, undo.SupersedesID, undo.CreatedAt = "stale-undo", "draft:draft-card:undo", decision.ID, repeated.At.Add(time.Minute)
	if ok, err := d.ApplyFeedDecision(ctx, *current, card.Body, undo, undo.CreatedAt); err != nil || ok {
		t.Fatalf("Undo covered new progress: %v %v", ok, err)
	}
	list, err := d.ListTodoDecisions(ctx, decision.TodoID, true)
	if err != nil || len(list) != 1 {
		t.Fatalf("stale Undo audit: %+v %v", list, err)
	}
}

// A draft turned down with a reason is put away with dismissed_at alone: its rewrite answers the same message at the
// same progress and is a new card. With a dismissal_id, as Don't handle writes, it would be dropped.
func TestFeedDraftRejectedLetsTheRewriteIn(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	card, decision := draftRows(t, d)
	var body map[string]any
	_ = json.Unmarshal(dismissedBody(t, card, decision.ID, decision.CreatedAt), &body)
	delete(body, "dismissal_id")
	body["reject_reason"] = "Say which release has the fix."
	raw, _ := json.Marshal(body)
	if ok, err := d.ApplyFeedDecision(ctx, card, raw, decision, decision.CreatedAt); err != nil || !ok {
		t.Fatalf("reject: %v %v", ok, err)
	}
	rewrite := card
	rewrite.ID, rewrite.At = "repeated-card", decision.CreatedAt.Add(time.Minute)
	rewrite.Body = json.RawMessage(`{"todo_id":"draft-task","draft":"The fix ships in the next release.","progress_version":"progress-1","message_version":"message-1"}`)
	if ok, err := d.AppendDraftFeed(ctx, rewrite); err != nil || !ok {
		t.Fatalf("the rewrite was dropped: %v %v", ok, err)
	}
	// Its reply went out: the card turned down before it was not what was sent.
	sent, err := d.MarkFeedSent(ctx, "message", card.Ref, rewrite.At.Add(time.Minute), json.RawMessage(`{"sent_at":"2026-01-01T00:00:00Z"}`))
	if err != nil || len(sent) != 1 || sent[0].ID != rewrite.ID {
		t.Fatalf("marked sent: %+v %v, want only the rewrite", sent, err)
	}
}

// Two drafts of one message at one progress, the older one dismissed: the rewrite of the newer one, which names it, is
// a new card whichever of the two decisions was stored first or whether the rejection is stored at all yet. Any other
// draft at that progress stays suppressed. One rejection has one rewrite, whatever was dismissed: a second draft naming
// the card is told that it came.
func TestFeedDraftRewriteBesideADismissedOlderDraft(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	older, decision := draftRows(t, d)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := d.pool.Exec(cleanup, `DELETE FROM assistant_feed WHERE ref IN ('synthetic-item', 'other-item')`); err != nil {
			t.Error(err)
		}
	})
	came := false // whether the last card added was told that the rewrite is there
	add := func(id string, after time.Duration, ref, rewriteOf string) bool {
		t.Helper()
		body := map[string]string{"todo_id": "draft-task", "draft": id, "progress_version": "progress-1", "message_version": "message-1"}
		if rewriteOf != "" {
			body["rewrite_of"] = rewriteOf
		}
		raw, _ := json.Marshal(body)
		in, err := d.AppendDraftFeed(ctx, FeedRow{ID: id, Conversation: older.Conversation, Kind: "message", Ref: ref, At: older.At.Add(after), Body: raw})
		if err != nil && !errors.Is(err, ErrFeedRewriteCame) {
			t.Fatal(err)
		}
		came = err != nil
		return in
	}
	dismiss := func(id string, decision TodoDecisionRow) {
		t.Helper()
		card, err := d.FeedItem(ctx, id)
		if err != nil || card == nil {
			t.Fatalf("read %s: %v", id, err)
		}
		if ok, err := d.ApplyFeedDecision(ctx, *card, dismissedBody(t, *card, decision.ID, decision.CreatedAt), decision, decision.CreatedAt); err != nil || !ok {
			t.Fatalf("dismiss %s: %v %v", id, ok, err)
		}
	}
	if !add("newer-card", time.Second, older.Ref, "") || !add("newest-card", 1500*time.Millisecond, older.Ref, "") {
		t.Fatal("the newer draft was dropped")
	}
	if !add("open-rewrite", 1600*time.Millisecond, older.Ref, "newest-card") || add("open-second", 1700*time.Millisecond, older.Ref, "newest-card") || !came {
		t.Fatal("with nothing dismissed, one rejection has not exactly one rewrite")
	}
	if !add("other-item-rewrite", 1800*time.Millisecond, "other-item", "newest-card") {
		t.Fatal("another item's card was taken for the rewrite")
	}
	newest := decision
	newest.ID, newest.SourceMessage = "newest-decision", "draft:newest-card:1"
	dismiss("newest-card", newest)
	dismiss(older.ID, decision)
	if add("unasked-card", 2*time.Second, older.Ref, "") {
		t.Fatal("a draft nobody asked for came though its progress was dismissed")
	}
	if add("wrong-card", 2*time.Second, older.Ref, "no-such-card") || came {
		t.Fatal("a draft that names no card came though its progress was dismissed")
	}
	if !add("rewrite-card", 3*time.Second, older.Ref, "newer-card") {
		t.Fatal("the rewrite of the newer draft was dropped for the dismissal of another")
	}
	if add("second-rewrite", 3500*time.Millisecond, older.Ref, "newer-card") || !came {
		t.Fatal("a second draft came for one rejection while the first waits")
	}
	decision.ID, decision.SourceMessage = "rewrite-decision", "draft:rewrite-card:1"
	dismiss("rewrite-card", decision)
	if add("repeated-rewrite", 4*time.Second, older.Ref, "newer-card") || !came {
		t.Fatal("a draft came again after the rewrite was dismissed")
	}
	if !add("other-item-card", 5*time.Second, "other-item", "") {
		t.Fatal("another item's draft was dropped")
	}
}
