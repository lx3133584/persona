//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
)

func mergeItems(h *inboxHub) {
	now := time.Now()
	a := mailItem("a", "ana@example.com", "Ana")
	a.Title, a.Tier, a.Count, a.UpdatedAt, a.Last = "Budget numbers", TierFYI, 2, now.Add(-2*time.Hour), "1"
	b := mailItem("b", "ana@example.com", "Ana")
	b.Title, b.Tier, b.Count, b.UpdatedAt, b.Last = "Budget deadline", TierAction, 1, now.Add(-time.Hour), "1"
	c := mailItem("c", "li@example.com", "Li")
	c.Title, c.Tier, c.Count, c.UpdatedAt, c.Last = "Release notes", TierNoise, 1, now.Add(-3*time.Hour), "1"
	for _, it := range []*InboxItem{a, b, c} {
		h.Service.inbox.items[it.ID] = it
	}
}

// undoDeleteFailStore fails the next to-do deletion once, as a transient store error does.
type undoDeleteFailStore struct {
	Store
	todoStore
	fail bool
}

func (s *undoDeleteFailStore) DeleteTodo(ctx context.Context, id string) error {
	if s.fail {
		s.fail = false
		return fmt.Errorf("synthetic delete failure")
	}
	return s.todoStore.DeleteTodo(ctx, id)
}

func listedIDs(t *testing.T, h *inboxHub) string {
	t.Helper()
	_, out := inboxCall(t, h.routes(), "GET", "/api/v1/inbox", "")
	var ids []string
	for _, v := range out["items"].([]any) {
		ids = append(ids, v.(map[string]any)["id"].(string))
	}
	return strings.Join(sortedStrings(ids), ",")
}

func sortedStrings(in []string) []string {
	for i := range in {
		for j := i + 1; j < len(in); j++ {
			if in[j] < in[i] {
				in[i], in[j] = in[j], in[i]
			}
		}
	}
	return in
}

// Merge: the newest row survives with the highest tier and the sum of the counts; the others leave the list; a link naming
// one of them opens the survivor; a message into a member reopens the survivor; Undo gives the rows back.
func TestInboxMergeAndUndo(t *testing.T) {
	h := muteHub(t)
	mux := h.routes()
	mergeItems(h)

	if code, _ := inboxCall(t, mux, "POST", "/api/v1/inbox/merge", `{"items":[{"id":"a"}]}`); code != 400 {
		t.Fatalf("one row: %d", code)
	}
	code, out := inboxCall(t, mux, "POST", "/api/v1/inbox/merge", `{"items":[{"id":"a"},{"id":"b"},{"id":"c"},{"id":"gone"}]}`)
	if code != 200 {
		t.Fatalf("merge: %d %v", code, out)
	}
	item := out["item"].(map[string]any)
	if item["id"] != "b" || item["tier"] != TierAction || item["count"].(float64) != 4 || len(item["merged_from"].([]any)) != 2 {
		t.Fatalf("merged row: %v", item)
	}
	if fmt.Sprint(out["skipped"]) != "[map[id:gone reason:missing]]" {
		t.Fatalf("skipped: %v", out["skipped"])
	}
	if got := listedIDs(t, h); got != "b" {
		t.Fatalf("list after merge: %q", got)
	}
	if code, o := inboxCall(t, mux, "GET", "/api/v1/inbox/a", ""); code != 200 || o["id"] != "b" {
		t.Fatalf("a link to a member: %d %v", code, o["id"])
	}
	if h.Service.inbox.items["a"].open() {
		t.Fatal("a member counts as open")
	}
	if last := item["chain"].([]any); !strings.Contains(fmt.Sprint(last[len(last)-1]), "3") {
		t.Fatalf("chain ends with %v", last[len(last)-1])
	}

	// A message into a member (its own source collects it) reopens and updates the survivor.
	h.Service.inbox.mu.Lock()
	m := h.Service.inbox.items["c"]
	m.UpdatedAt, m.Preview, m.Tier = time.Now(), "one more", TierAction
	sv := h.Service.inbox.items["b"]
	sv.done(time.Now().Add(-time.Minute), "user")
	changed := h.Service.inbox.followMerged([]*InboxItem{m}, time.Now())
	h.Service.inbox.mu.Unlock()
	if len(changed) != 2 || !sv.open() || sv.Preview != "one more" || sv.Count != 5 {
		t.Fatalf("follow: %d %v %q %d", len(changed), sv.open(), sv.Preview, sv.Count)
	}

	code, out = inboxCall(t, mux, "POST", "/api/v1/inbox/merge/undo", `{"id":"b"}`)
	if code != 200 || listedIDs(t, h) != "a,b,c" {
		t.Fatalf("undo: %d %v list %q", code, out, listedIDs(t, h))
	}
	if got := h.Service.inbox.items["b"]; got.Tier != TierAction || got.MergedFrom != nil {
		t.Fatalf("survivor after undo: %+v", got)
	}
	if code, _ := inboxCall(t, mux, "POST", "/api/v1/inbox/merge/undo", `{"id":"b"}`); code != 404 {
		t.Fatalf("undo twice: %d", code)
	}
}

// A row changed since the list, or filed, is left out; with fewer than two left nothing merges.
func TestInboxMergeSkipsChanged(t *testing.T) {
	h := muteHub(t)
	mux := h.routes()
	mergeItems(h)
	h.Service.inbox.items["c"].done(time.Now(), "user")
	code, out := inboxCall(t, mux, "POST", "/api/v1/inbox/merge", `{"items":[{"id":"a","version":"stale"},{"id":"b"},{"id":"c"}]}`)
	if code != 409 || h.Service.inbox.items["b"].MergedFrom != nil {
		t.Fatalf("%d %v", code, out)
	}
}

// Add to to-dos: one to-do each with the shared due day, the rows filed as turned into them, Undo deletes and reopens.
func TestInboxTodoAndUndo(t *testing.T) {
	h := muteHub(t)
	mux := h.routes()
	mergeItems(h)
	code, out := inboxCall(t, mux, "POST", "/api/v1/inbox/todo", `{"items":[{"id":"a"},{"id":"b","title":"Send Ana the numbers"},{"id":"nope"}],"due_date":"2026-11-15"}`)
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	made := out["todos"].([]any)
	if len(made) != 2 || len(out["changed"].([]any)) != 2 {
		t.Fatalf("made %v", out)
	}
	for _, m := range made {
		td := m.(map[string]any)["todo"].(map[string]any)
		if td["due_date"] != "2026-11-15" || td["inbox_item"] == "" {
			t.Fatalf("todo %v", td)
		}
		if m.(map[string]any)["item"].(map[string]any)["id"] == "b" && td["title"] != "Send Ana the numbers" {
			t.Fatalf("title %v", td["title"])
		}
	}
	a := h.Service.inbox.items["a"]
	if a.open() || a.DoneBy != doneByTodo || a.Chain[len(a.Chain)-1].Link == nil || a.Chain[len(a.Chain)-1].Link.Type != LinkTodo {
		t.Fatalf("row a: %+v", a)
	}
	if _, ok := h.Service.todoNow(made[0].(map[string]any)["todo"].(map[string]any)["id"].(string)); !ok {
		t.Fatal("no to-do")
	}
	code, out = inboxCall(t, mux, "POST", "/api/v1/inbox/todo/undo", fmt.Sprintf(`{"items":%s}`, rawJSON(out["undo"].(map[string]any)["items"])))
	if code != 200 || !h.Service.inbox.items["a"].open() || !h.Service.inbox.items["b"].open() {
		t.Fatalf("undo %d %v", code, out)
	}
	if _, ok := h.Service.todoNow(made[0].(map[string]any)["todo"].(map[string]any)["id"].(string)); ok {
		t.Fatal("to-do stays after Undo")
	}
}

// Each made to-do names its row as {"id": …}, the shape the iPhone app decodes (#7215): with a bare string id the app
// failed the whole answer and showed a decoding error, though the to-do was made and the row filed (#8310).
func TestInboxTodoReplyItemIsAnObject(t *testing.T) {
	h := muteHub(t)
	mergeItems(h)
	code, out := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/todo", `{"items":[{"id":"a"}]}`)
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	var reply struct {
		Todos []struct {
			Item struct {
				ID string `json:"id"`
			} `json:"item"`
			Todo struct {
				ID string `json:"id"`
			} `json:"todo"`
		} `json:"todos"`
	}
	if err := json.Unmarshal(rawJSON(out), &reply); err != nil {
		t.Fatalf("an app decoding item and todo as objects cannot read the answer: %v", err)
	}
	if len(reply.Todos) != 1 || reply.Todos[0].Item.ID != "a" || reply.Todos[0].Todo.ID == "" {
		t.Fatalf("todos %+v", reply.Todos)
	}
}

func TestInboxTodoUndoDeleteFailureKeepsRowFiled(t *testing.T) {
	h := muteHub(t)
	database := managerDB(t)
	failing := &undoDeleteFailStore{Store: h.st, todoStore: database, fail: true}
	h.Service.setStore(func() Store { return failing })
	mergeItems(h)
	code, out := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/todo", `{"items":[{"id":"a"}]}`)
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	todoID := out["todos"].([]any)[0].(map[string]any)["todo"].(map[string]any)["id"].(string)
	res := h.Service.undoInboxTodos(context.Background(), []inboxTodoUndoItem{{ID: "a", Todo: todoID}}, time.Now())
	if len(res.Changed) != 0 || strings.Join(res.Failed, ",") != "a" {
		t.Fatalf("a failed deletion must stay filed and report its ID: %+v", res)
	}
	if row := h.Service.inbox.items["a"]; row.open() || row.DoneBy != doneByTodo {
		t.Fatalf("the failed row must remain filed as a to-do: %+v", row)
	}
	if _, ok := h.Service.todoNow(todoID); !ok {
		t.Fatal("the failed deletion must retain the to-do")
	}

	res = h.Service.undoInboxTodos(context.Background(), []inboxTodoUndoItem{{ID: "a", Todo: todoID}}, time.Now())
	if len(res.Changed) != 1 || len(res.Failed) != 0 || !h.Service.inbox.items["a"].open() {
		t.Fatalf("the retry must reopen the row once: %+v", res)
	}
	if _, ok := h.Service.todoNow(todoID); ok {
		t.Fatal("the retry must delete the to-do")
	}
}

// A to-do suggestion: it needs a readable due, only the processing conversation may make one, and confirming adds the
// to-do (the user's edited due wins) and files the row.
func TestSuggestTodoValidation(t *testing.T) {
	for _, c := range []struct {
		in suggestIn
		ok bool
	}{
		{suggestIn{Kind: "todo", Text: "Send the numbers", Due: "2026-11-15"}, true},
		{suggestIn{Kind: "todo", Text: "Send the numbers", Due: "2026-11-15T18:00:00+08:00"}, true},
		{suggestIn{Kind: "todo", Text: "Send the numbers"}, true},
		{suggestIn{Kind: "todo", Text: "Send the numbers", Due: "Friday"}, false},
		{suggestIn{Kind: "reply", Text: "ok", Due: "2026-11-15"}, false},
		{suggestIn{Kind: "todo", Text: "x", Item: "a"}, true},
	} {
		if err := c.in.check(); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c.in, err)
		}
	}
}

func TestConfirmTodoSuggestion(t *testing.T) {
	h := muteHub(t)
	mergeItems(h)
	it := h.Service.inbox.items["b"]
	it.Agent = &InboxAgent{State: AgentDrafted}
	it.Suggestion = &InboxSuggestion{Version: 1, Kind: SuggestTodo, Text: "Send Ana the numbers", Due: "2026-11-15T18:00:00+08:00", At: time.Now()}
	edited := "2026-11-16"
	out, err := h.Service.actOnSuggestion(t.Context(), "b", suggestionReq{Version: 1, Action: suggestConfirm, Due: &edited}, true)
	if err != nil || out.DoneBy != doneByTodo || out.Suggestion != nil {
		t.Fatalf("%v %+v", err, out)
	}
	last := out.Chain[len(out.Chain)-1]
	td, ok := h.Service.todoNow(last.Link.ID)
	if !ok || td.Title != "Send Ana the numbers" || td.DueDate != "2026-11-16" || td.InboxItem != "b" {
		t.Fatalf("to-do %+v %v", td, ok)
	}
	if _, err := h.Service.actOnSuggestion(t.Context(), "a", suggestionReq{Version: 0, Action: suggestConfirm}, false); err == nil {
		t.Fatal("answer-only device confirmed")
	}
}

// A model's verdict on a merged row never lowers it below the rows it stands for: its own tier before the merge, and its
// members' now (#7230).
func TestMergedTierSurvivesTriage(t *testing.T) {
	ctx := context.Background()
	merge := func(h *inboxHub, ids string) {
		t.Helper()
		if code, out := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/merge", `{"items":[`+ids+`]}`); code != 200 {
			t.Fatalf("merge: %d %v", code, out)
		}
	}
	t.Run("the survivor's own tier", func(t *testing.T) {
		h := muteHub(t)
		h.in.setModel(fakeModel(t, `{"tier":"noise","summary":"all of it","reason":"nothing to do"}`))
		mergeItems(h)
		merge(h, `{"id":"a"},{"id":"b"},{"id":"c"}`) // b is the newest and Needs you
		sv := h.Service.inbox.items["b"]
		if sv.TriagedAt != "" {
			t.Fatalf("a merged row is judged again: %q", sv.TriagedAt)
		}
		h.Service.saveWrites(ctx, []*inboxWrite{h.Service.triage(ctx, sv)}, "its triage")
		if sv.Tier != TierAction || sv.Summary != "all of it" || sv.TriagedAt != sv.Last {
			t.Fatalf("after triage: tier %q summary %q triaged %q", sv.Tier, sv.Summary, sv.TriagedAt)
		}
	})
	t.Run("a member's tier that moved", func(t *testing.T) {
		h := muteHub(t)
		h.in.setModel(fakeModel(t, `{"tier":"noise","summary":"s","reason":"r"}`))
		mergeItems(h)
		merge(h, `{"id":"a"},{"id":"c"}`) // a (FYI) survives c (collapsed)
		sv := h.Service.inbox.items["a"]
		if sv.Tier != TierFYI {
			t.Fatalf("merged tier %q", sv.Tier)
		}
		h.Service.inbox.mu.Lock()
		c := h.Service.inbox.items["c"]
		c.Tier, c.Reason, c.Urgent = TierAction, "asked for a time", true // its later verdict
		h.Service.inbox.mu.Unlock()
		h.Service.saveWrites(ctx, []*inboxWrite{h.Service.triage(ctx, sv)}, "its triage")
		if sv.Tier != TierAction || sv.Reason != "asked for a time" || !sv.Urgent {
			t.Fatalf("after triage: %q %q urgent=%v", sv.Tier, sv.Reason, sv.Urgent)
		}
	})
	t.Run("a verdict above them stands", func(t *testing.T) {
		h := muteHub(t)
		h.in.setModel(fakeModel(t, `{"tier":"action","summary":"s","reason":"r"}`))
		mergeItems(h)
		merge(h, `{"id":"a"},{"id":"c"}`)
		sv := h.Service.inbox.items["a"]
		h.Service.saveWrites(ctx, []*inboxWrite{h.Service.triage(ctx, sv)}, "its triage")
		if sv.Tier != TierAction || sv.Reason != "r" {
			t.Fatalf("after triage: %q %q", sv.Tier, sv.Reason)
		}
	})
}

// The model writes one title for a merged row, in the background, from every row: the row keeps the newest row's title
// until it answers (and when it cannot); Undo puts the old title back; a title the user wrote stays (#7229).
func TestMergedRowTitle(t *testing.T) {
	merge := func(h *inboxHub, ids string) map[string]any {
		t.Helper()
		code, out := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/merge", `{"items":[`+ids+`]}`)
		if code != 200 {
			t.Fatalf("merge: %d %v", code, out)
		}
		return out
	}
	t.Run("written, and undone", func(t *testing.T) {
		h := muteHub(t)
		model, calls := captureModel(t, `{"title":"Budget for the quarter"}`)
		h.in.setModel(model)
		mergeItems(h)
		out := merge(h, `{"id":"a"},{"id":"b"},{"id":"c"}`)
		if got := out["item"].(map[string]any)["title"]; got != "Budget deadline" {
			t.Fatalf("the reply carries the newest title before the model answers: %v", got)
		}
		h.Service.inbox.titling.Wait()
		sv := h.Service.inbox.items["b"]
		if sv.Title != "Budget for the quarter" || sv.TitleBy != TitleByMerged || sv.PreMergeTitle != "Budget deadline" {
			t.Fatalf("after the model: %q by %q (was %q)", sv.Title, sv.TitleBy, sv.PreMergeTitle)
		}
		call := onlyCall(t, calls())
		for _, want := range []string{"Budget numbers", "Budget deadline", "Release notes"} {
			if !strings.Contains(call.User, want) {
				t.Errorf("the model was not shown %q:\n%s", want, call.User)
			}
		}
		if _, l := inboxCall(t, h.routes(), "GET", "/api/v1/inbox/b", ""); l["title"] != "Budget for the quarter" || l["pre_merge_title"] != nil || l["merge_title"] != nil {
			t.Fatalf("listed: %v", l)
		}
		inboxCall(t, h.routes(), "POST", "/api/v1/inbox/merge/undo", `{"id":"b"}`)
		if sv.Title != "Budget deadline" || sv.TitleBy != "" || sv.MergeTitle != "" {
			t.Fatalf("after undo: %q by %q", sv.Title, sv.TitleBy)
		}
	})
	t.Run("the user's title stays, and a failure leaves the newest", func(t *testing.T) {
		h := muteHub(t)
		h.in.setModel(fakeModel(t, `{"title":"Something else"}`))
		mergeItems(h)
		h.Service.inbox.items["b"].TitleBy = TitleByUser
		merge(h, `{"id":"a"},{"id":"b"}`)
		h.Service.inbox.titling.Wait()
		if sv := h.Service.inbox.items["b"]; sv.Title != "Budget deadline" || sv.TitleBy != TitleByUser {
			t.Fatalf("the user's title: %q by %q", sv.Title, sv.TitleBy)
		}
		h2 := muteHub(t)
		h2.in.setModel(fakeModel(t, `not json`))
		mergeItems(h2)
		merge(h2, `{"id":"a"},{"id":"b"}`)
		h2.Service.inbox.titling.Wait()
		if sv := h2.Service.inbox.items["b"]; sv.Title != "Budget deadline" || sv.TitleBy == TitleByMerged {
			t.Fatalf("after a failed answer: %q by %q", sv.Title, sv.TitleBy)
		}
	})
	t.Run("grouping leaves it alone, an undone merge drops a late answer", func(t *testing.T) {
		h := muteHub(t)
		h.in.setModel(fakeModel(t, `{"title":"One matter"}`))
		mergeItems(h)
		merge(h, `{"id":"a"},{"id":"b"}`)
		h.Service.inbox.titling.Wait()
		if !keepsWords(h.Service.inbox.items["b"]) {
			t.Fatal("grouping would rewrite the merged title")
		}
		// a late answer: the row was undone meanwhile
		h.Service.inbox.mu.Lock()
		sv := h.Service.inbox.items["b"]
		h.Service.inbox.unmerge(sv, time.Now())
		h.Service.inbox.mu.Unlock()
		h.Service.rewriteMergedTitle(context.Background(), "b")
		if sv.Title != "Budget deadline" || sv.MergeTitle != "" {
			t.Fatalf("after undo and a late answer: %q %q", sv.Title, sv.MergeTitle)
		}
	})
}

// Stop collection after it advances the live cursor but before routing evaluates the new event.
// All writes and the routing configuration reads still use PostgreSQL.
type pauseExternalCaptureStore struct {
	*repositorystore.Store
	ctx           context.Context
	ready, resume chan struct{}
}

func (s *pauseExternalCaptureStore) ExternalInboxCaptureRefs(ctx context.Context, refs []w.ExternalRef) ([]w.ExternalRef, []w.ExternalRef, error) {
	if ctx == s.ctx {
		close(s.ready)
		<-s.resume
	}
	return s.Store.ExternalInboxCaptureRefs(ctx, refs)
}

func TestPhase2InboxGroupChangeBeforeExternalCollectionPG(t *testing.T) {
	for _, op := range []string{"merge", "undo"} {
		t.Run(op, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			target := f.todo(t, "todo_group_cursor", "")
			f.bind(t, externalPushRef(), target, externalRealtime())
			triage := func(_ context.Context, input externalTriageInput) ([]externalVerdict, error) {
				out := make([]externalVerdict, len(input.Summaries))
				for i := range out {
					out[i] = externalVerdict{Disposition: "fyi", FYI: []externalTarget{target}}
				}
				return out, nil
			}
			f.Service.inbox.externalTriage = triage
			base := time.Now().UTC().Add(-10 * time.Minute)
			push := func(thread, cursor, summary string, at time.Time) connector.InboxThing {
				thing := externalPush(thread, cursor, summary)
				thing.Context, thing.At = "", at
				return thing
			}
			a := push("group-cursor", "first", "initial survivor", base)
			b := push("group-member", "member-first", "initial member", base.Add(-time.Minute))
			now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{a, b}})
			f.sweep(t, now)
			aID, bID := connectorInboxItemID("push", a.Thread, a.Last), connectorInboxItemID("push", b.Thread, b.Last)
			targets := []inboxBulkTarget{{ID: aID}, {ID: bID}}
			if op == "undo" {
				if reply, err := f.Service.mergeInbox(ctx, targets, now); err != nil || reply.Item.ID != aID {
					t.Fatalf("prepare Undo: survivor=%s, err=%v", reply.Item.ID, err)
				}
				f.Service.inbox.titling.Wait()
			}

			collectionCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			groupGate := &pauseExternalCollectionSave{Context: ctx, ready: make(chan struct{}), resume: make(chan struct{})}
			changeDone := make(chan error, 1)
			go func() {
				if op == "undo" {
					_, err := f.Service.unmergeInbox(groupGate, aID, now)
					changeDone <- err
				} else {
					_, err := f.Service.mergeInbox(groupGate, targets, now)
					changeDone <- err
				}
			}()
			groupResumed := false
			releaseGroup := func() {
				if !groupResumed {
					close(groupGate.resume)
					groupResumed = true
				}
			}
			defer releaseGroup()
			select {
			case <-groupGate.ready:
			case err := <-changeDone:
				t.Fatalf("group change did not reach its save boundary: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("group change did not reach its save boundary")
			}

			second := push(a.Thread, "second", "new collection event", base.Add(time.Minute))
			round := w.InboxRound{Sources: []w.InboxSource{{ID: "push", Things: []connector.InboxThing{second}}}}
			collectionGate := &pauseExternalCollectionSave{Context: collectionCtx, ready: make(chan struct{}), resume: make(chan struct{})}
			captureGate := &pauseExternalCaptureStore{Store: f.store, ctx: collectionCtx, ready: make(chan struct{}), resume: make(chan struct{})}
			var collectCtx context.Context = collectionGate
			ready, resume := collectionGate.ready, collectionGate.resume
			if op == "undo" {
				collectCtx = collectionCtx
				ready, resume = captureGate.ready, captureGate.resume
				f.Service.setStore(func() Store { return captureGate })
			}
			collected := make(chan error, 1)
			go func() { collected <- f.Service.InboxCollected(collectCtx, round) }()
			abort := func() { cancel(); releaseGroup(); close(resume); <-collected }
			defer func() {
				if abort != nil {
					abort()
				}
			}()
			select {
			case <-ready:
			case err := <-collected:
				abort = nil
				t.Fatalf("collection did not reach its pause: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("collection did not reach its pause")
			}
			// Release the group save while E2 is still blocked from committing.
			releaseGroup()
			changeErr := <-changeDone
			f.Service.inbox.titling.Wait()
			read := func(id string) InboxItem {
				t.Helper()
				raw, err := f.store.LoadExternalInboxItem(ctx, w.ExternalInboxItemID(id))
				var item InboxItem
				if err != nil || json.Unmarshal(raw, &item) != nil {
					t.Fatalf("read saved row %s: %s, %v", id, raw, err)
				}
				return item
			}
			workAt := now.Add(time.Hour)
			work, err := f.store.ReadyExternalInboxEvents(ctx, workAt, 10)
			if err != nil {
				t.Fatal(err)
			}
			saved := read(aID)
			journaled := slices.ContainsFunc(work, func(e w.ExternalInboxWork) bool { return e.Cursor == "second" })
			if saved.Last != "first" && (saved.Last != "second" || !journaled) {
				t.Errorf("persisted cursor without its receipt: cursor=%q journaled=%t group_error=%v", saved.Last, journaled, changeErr)
			}
			if changeErr != nil {
				wantGrouped := op == "undo"
				member := read(bID)
				book := &f.Service.inbox
				book.mu.Lock()
				grouped := len(book.items[aID].MergedFrom) != 0
				linked := book.items[bID].MergedInto == aID
				book.mu.Unlock()
				if grouped != wantGrouped || linked != wantGrouped || (len(saved.MergedFrom) != 0) != wantGrouped || (member.MergedInto == aID) != wantGrouped {
					t.Error("rejected group change altered membership in memory or in PostgreSQL")
				}
			}

			// Discard the first Manager's live book and its uncommitted collection.
			abort()
			abort = nil
			next := New(Options{Hub: f.hub, Store: func() Store { return f.store }, Logf: testLogf(t)})
			next.inbox.externalTriage = triage
			for range 2 {
				if err := next.InboxCollected(ctx, round); err != nil {
					t.Fatal(err)
				}
				if err := next.sweepExternalInbox(ctx, workAt); err != nil {
					t.Fatal(err)
				}
			}
			var deliveries int
			for _, row := range f.feed(t, target) {
				var body map[string]string
				if err := json.Unmarshal(row.Body, &body); err != nil {
					t.Fatal(err)
				}
				if body["text"] == "Update group-cursor\nnew collection event" {
					deliveries++
				}
			}
			if deliveries != 1 {
				t.Errorf("restart and replay delivered E2 %d times, want 1", deliveries)
			}
		})
	}
}
