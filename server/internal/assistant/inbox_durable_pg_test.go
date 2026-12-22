//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/externalbinding/externalbindingadapt"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
)

// A new path is authoritative only once its collection has committed.
func TestInboxUncommittedPathMovePG(t *testing.T) {
	f, st := undecidedFixture(t)
	ctx := t.Context()
	target := f.todo(t, "todo_move", "")
	thing := externalPush("example/repo#83", "comment:1", "an update")
	thing.Context = ""
	thing.Kind, thing.URL = "review_requested", "https://github.com/example/repo/pull/83"
	path, err := externalbindingadapt.Path(githubExternalRef(thing))
	if err != nil {
		t.Fatal(err)
	}
	f.bind(t, path[0], target, externalRealtime())
	collect := func(x connector.InboxThing) error {
		return f.Service.InboxCollected(context.WithoutCancel(ctx), w.InboxRound{Sources: []w.InboxSource{{ID: "gh", Via: "github", Things: []connector.InboxThing{x}}}})
	}
	if err := collect(thing); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	id := connectorInboxItemID("gh", thing.Thread, thing.Last)
	work, err := f.store.ReadyExternalInboxEvents(ctx, now, 10)
	if err != nil || len(work) != 1 {
		t.Fatalf("receipts: %v, %v", work, err)
	}
	planned(t, f, work[0], now, false)
	moved := thing
	moved.Last, moved.URL, moved.At, moved.Read, moved.Tier = "comment:2", "https://github.com/example/repo/pull/84", time.Now(), true, connector.TierFYI
	held, round := st.hold(), make(chan error, 1)
	go func() { round <- collect(moved) }()
	held.wait(t)
	it := f.memory(t, id)
	if it.open() || slices.Equal(it.ExternalPath, commitOrderRow(t, f, id).ExternalPath) {
		t.Fatalf("setup: the round has to close the item and move its path: %+v", it)
	}

	_ = f.Service.sweepExternalInbox(ctx, now.Add(time.Minute))
	held.what <- "fail"
	if err := <-round; err != nil {
		t.Fatal(err)
	}
	st.set(nil, false)
	for _, at := range []time.Duration{time.Hour, 2 * time.Hour} {
		_ = f.Service.sweepExternalInbox(ctx, now.Add(at))
	}
	if row := commitOrderRow(t, f, id); !row.open() || row.Last != thing.Last {
		t.Fatalf("setup: the round was refused, yet the row is %+v", row)
	}
	if n := len(f.feed(t, target)); n != 1 {
		t.Errorf("the item is open where it was, and its update went out %d times, want 1", n)
	}
}

func TestInboxForwardNeedsStoredVersionPG(t *testing.T) {
	for _, end := range []string{"", "fail"} {
		t.Run("first save "+map[string]string{"": "stored", "fail": "refused"}[end], func(t *testing.T) {
			f, st := undecidedFixture(t)
			ctx := t.Context()
			target := f.todo(t, "todo_once", "")
			thing := externalPush("forward", "c1", "an update")
			thing.Context = ""
			id := connectorInboxItemID("push", "forward", "c1")
			collect := func() error {
				return f.Service.InboxCollected(context.WithoutCancel(ctx), w.InboxRound{Sources: []w.InboxSource{{ID: "push", Things: []connector.InboxThing{thing}}}})
			}
			forward := func() int {
				code, out := inboxCall(t, f.Service, "POST", "/api/v1/tasks/"+string(target.ID)+"/inbox-items", `{"items":[{"id":"`+id+`"}],"forward_once":true}`)
				t.Logf("forward: %d scheduled=%v", code, out["forward_scheduled"])
				return code
			}
			held, round := st.hold(), make(chan error, 1)
			go func() { round <- collect() }()
			held.wait(t)
			scheduled := forward()
			held.what <- end
			if err := <-round; err != nil {
				t.Fatal(err)
			}
			st.set(nil, false)
			now := time.Now()
			_ = f.Service.sweepExternalInbox(ctx, now.Add(time.Minute))
			if err := collect(); err != nil {
				t.Fatal(err)
			}
			again := forward()
			for _, at := range []time.Duration{time.Hour, 2 * time.Hour} {
				_ = f.Service.sweepExternalInbox(ctx, now.Add(at))
			}
			if n := len(f.feed(t, target)); scheduled != http.StatusConflict || again != http.StatusOK || n != 1 {
				t.Errorf("the forward answered %d, then %d, and went out %d times; want rejection then one delivery", scheduled, again, n)
			}
		})
	}
	t.Run("stored cursor differs", func(t *testing.T) {
		f, _ := undecidedFixture(t)
		target := f.todo(t, "todo_version", "")
		id := f.collected(t, "version")[0]
		f.change(f.live(id), func(it *InboxItem) { it.Last = "c2" })
		code, _ := inboxCall(t, f.Service, "POST", "/api/v1/tasks/"+string(target.ID)+"/inbox-items", `{"items":[{"id":"`+id+`"}],"forward_once":true}`)
		if code != http.StatusConflict {
			t.Errorf("forward of an uncommitted cursor: %d", code)
		}
		ids, err := f.store.TaskLinks().ListConfirmedInboxItemIDsForTask(t.Context(), string(target.ID))
		if err != nil || len(ids) > 0 {
			t.Errorf("links left after stale selection: %v %v", ids, err)
		}
	})
}

func TestInboxLateTriageKeepsNewerRowPG(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(map[bool]string{false: "stored and archived by the user", true: "stored, its answer lost, read back later"}[lost], func(t *testing.T) {
			f, st := undecidedFixture(t)
			ctx := t.Context()
			model, client := newTriageModel(t, "held", `{"tier":"action","summary":"late","reason":"late"}`)
			release := sync.OnceFunc(func() { close(model.resume) })
			defer release()
			setModel(t, f.Service, purposeTriage, ModelBinding{Provider: "legacy.triage"})
			f.hub.inbox.model = client
			round := func(x connector.InboxThing) {
				t.Helper()
				if err := f.Service.InboxCollected(ctx, w.InboxRound{Sources: []w.InboxSource{{ID: "plug", Extension: true, Things: []connector.InboxThing{x}}}}); err != nil {
					t.Fatal(err)
				}
			}
			first := genericThing("late", "c1", "first wording")
			round(first)
			waitForCondition(t, 10*time.Second, "the first triage call", func() bool { return len(model.asked()) > 0 })
			second := first
			second.Preview, second.Context, second.Tier, second.Why = "second wording", "second wording", connector.TierFYI, "a rule"
			if lost {
				st.set(always("lost"), true)
			}
			round(second)
			st.set(nil, false)
			id := connectorInboxItemID("plug", "late", "c1")
			if row := commitOrderRow(t, f, id); row.Preview != "second wording" {
				t.Fatalf("setup: the second round is not stored: %+v", row)
			}
			if err := f.Service.inboxReady(ctx); err != nil {
				t.Fatal(err)
			}
			if !lost {
				if _, err := f.Service.setInboxDone(ctx, id, true, false); err != nil {
					t.Fatal(err)
				}
			}
			release()
			f.Service.inbox.admitting.Lock()
			f.Service.inbox.admitting.Unlock() //nolint:staticcheck // waits for the admission
			row := commitOrderRow(t, f, id)
			if row.Preview != "second wording" || row.Tier != TierFYI || !lost && row.open() {
				t.Errorf("the late answer wrote over the stored row: preview %q tier %q open %t", row.Preview, row.Tier, row.open())
			}
		})
	}
}

// While the first model call is running, another round may see the same
// item. Neither a duplicate nor a refused write has admitted it.
func TestInboxTriageStillNeededPG(t *testing.T) {
	for _, second := range []string{"duplicate", "refused"} {
		t.Run(second, func(t *testing.T) {
			f, st := undecidedFixture(t)
			ctx := t.Context()
			model, client := newTriageModel(t, "held", `{"tier":"action","summary":"first answer","reason":"review"}`)
			release := sync.OnceFunc(func() { close(model.resume) })
			defer release()
			setModel(t, f.Service, purposeTriage, ModelBinding{Provider: "legacy.triage"})
			f.hub.inbox.model = client
			thing := genericThing("repeat", "c1", "first wording")
			id := connectorInboxItemID("plug", thing.Thread, thing.Last)
			collect := func() {
				f.collect(t, w.InboxSource{ID: "plug", Extension: true, Things: []connector.InboxThing{thing}})
			}
			collect()
			waitForCondition(t, 10*time.Second, "first classification", func() bool { return len(model.asked()) == 1 })
			refused := false
			if second == "refused" {
				thing.Tier, thing.Why = connector.TierFYI, "later rule"
				st.set(func(ids []string) string {
					if slices.Contains(ids, id) {
						refused = true
						return "fail"
					}
					return ""
				}, false)
			}
			collect()
			st.set(nil, false)
			if refused != (second == "refused") || f.live(id) != nil || len(f.Service.inbox.unread()) != 0 {
				t.Fatal("the second round must leave no live item or undecided save")
			}
			release()
			f.Service.inbox.admitting.Lock()
			f.Service.inbox.admitting.Unlock() //nolint:staticcheck // wait for the model and its save
			raw, err := f.store.LoadExternalInboxItem(ctx, w.ExternalInboxItemID(id))
			if err != nil {
				t.Fatal(err)
			}
			var row InboxItem
			if len(model.asked()) != 1 || json.Unmarshal(raw, &row) != nil || row.Tier != TierAction || row.Summary != "first answer" || row.Last != "c1" {
				t.Errorf("first answer missing after %s: %d model calls, %d stored bytes, tier %q summary %q", second, len(model.asked()), len(raw), row.Tier, row.Summary)
			}
		})
	}
}

func TestInboxBatchParentCyclePG(t *testing.T) {
	f, _ := undecidedFixture(t)
	a, b := genericThing("pa", "c1", "one"), genericThing("pb", "c1", "two")
	a.Tier, b.Tier = connector.TierFYI, connector.TierFYI
	ida, idb := connectorInboxItemID("plug", "pa", "c1"), connectorInboxItemID("plug", "pb", "c1")
	a.Parent, b.Parent = &connector.ThingParent{Kind: ParentInbox, ID: idb}, &connector.ThingParent{Kind: ParentInbox, ID: ida}
	f.collect(t, w.InboxSource{ID: "plug", Extension: true, Things: []connector.InboxThing{a, b}})
	ra, rb := commitOrderRow(t, f, ida), commitOrderRow(t, f, idb)
	if (ra.Parent == nil) == (rb.Parent == nil) {
		t.Errorf("want one valid parent edge, got %v and %v", ra.Parent, rb.Parent)
	}
}

func TestInboxParentDetachesDuringCollectionPG(t *testing.T) {
	f, st := undecidedFixture(t)
	ctx := t.Context()
	var threads []string
	for i := range maxParentDepth + 1 {
		threads = append(threads, fmt.Sprintf("ancestor-%d", i))
	}
	ids := f.collected(t, threads...)
	for i := 1; i < len(ids); i++ {
		if _, _, err := f.Service.setInboxParent(ctx, ids[i], &InboxParent{Kind: ParentInbox, ID: ids[i-1]}); err != nil {
			t.Fatal(err)
		}
	}
	parent := ids[maxParentDepth]
	held, detached := st.hold(), make(chan error, 1)
	go func() {
		_, _, err := f.Service.setInboxParent(ctx, parent, nil)
		detached <- err
	}()
	held.wait(t)
	thing := externalPush("new-child", "c1", "a new update")
	thing.Context = ""
	thing.Parent = &connector.ThingParent{Kind: ParentInbox, ID: parent}
	child := connectorInboxItemID("push", thing.Thread, thing.Last)
	turn, entered := queued(ctx)
	collected := make(chan error, 1)
	go func() {
		collected <- f.Service.InboxCollected(turn, w.InboxRound{Sources: []w.InboxSource{{ID: "push", Things: []connector.InboxThing{thing}}}})
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		held.what <- ""
		t.Fatal("the child's collection did not queue before the move finished")
	}
	queuedChild := f.live(child) != nil
	held.what <- ""
	if err := <-detached; err != nil {
		t.Fatal(err)
	}
	if err := <-collected; err != nil {
		t.Fatal(err)
	}
	if !queuedChild || commitOrderRow(t, f, parent).Parent != nil {
		t.Fatal("expected a new child while its parent was leaving the old chain")
	}
	if p := commitOrderRow(t, f, child).Parent; p == nil || p.ID != parent || p.By != ParentByConnector {
		t.Errorf("child lost its connector parent after a successful move: %+v", p)
	}
}

// The user can edit a new task as soon as it appears, before its Inbox link is saved.
func TestInboxFailedLinkKeepsEditedTaskPG(t *testing.T) {
	ctx, database := t.Context(), todoTestDB(t)
	st := &admissionStore{DBOverride: overrideDB(database, struct{}{})}
	s, _ := newTaskServiceOn(t, st)
	const conversation = "inbox-edit-during-link"
	it := taskInboxItem(t, s, "example:edit", "box", conversation)
	if _, err := s.toolTaskPlanFrom(ctx, "box", conversation, taskInboxArgs(it.ID)); err != nil {
		t.Fatal(err)
	}
	linked, notes := "", "Keep this change"
	st.write = func() error {
		if linked == "" {
			s.inbox.mu.Lock()
			linked = it.Agent.TodoID
			s.inbox.mu.Unlock()
			if _, err := s.editTodo(ctx, linked, db.TodoEdit{Notes: &notes}); err != nil {
				t.Fatal(err)
			}
			if row, err := database.GetTodo(ctx, linked); err != nil || row.Notes != notes {
				t.Fatalf("edit not stored: %v %v", row, err)
			}
		}
		return errUndecided
	}
	p, err := s.startPlan(ctx, planOf(t, s, conversation).ID, nil, false)
	if err != nil || p.Tasks[0].Error == "" || linked == "" {
		t.Fatalf("expected failed link: %+v %v", p, err)
	}
	row, err := database.GetTodo(ctx, linked)
	if err != nil || row.Notes != notes || p.Tasks[0].TodoID != linked {
		t.Errorf("edited task after link failure: %v %v, plan kept %q", row, err, p.Tasks[0].TodoID)
	}
}

func TestInboxPlanRefusalKeepsUserConfirmationPG(t *testing.T) {
	ctx, database := t.Context(), todoTestDB(t)
	st := &admissionStore{DBOverride: overrideDB(database, struct{}{})}
	s, _ := newTaskServiceOn(t, st)
	const conversation = "inbox-confirm-during-reuse"
	it := taskInboxItem(t, s, "example:reuse", "box", conversation)
	task, err := s.createTodo(ctx, "Existing task", "", conversation, "")
	if err != nil {
		t.Fatal(err)
	}
	var args map[string][]map[string]any
	if err := json.Unmarshal(taskInboxArgs(it.ID), &args); err != nil {
		t.Fatal(err)
	}
	args["tasks"][0]["todo_id"] = task.ID
	if _, err := s.toolTaskPlanFrom(ctx, "box", conversation, rawJSON(args)); err != nil {
		t.Fatal(err)
	}
	confirmed := false
	st.write = func() error {
		if !confirmed {
			code, reply := inboxCall(t, s, "POST", "/api/v1/tasks/"+task.ID+"/inbox-items/"+it.ID+"/confirm", `{}`)
			if code != http.StatusOK {
				t.Fatalf("confirm: %d %v", code, reply)
			}
			confirmed = true
			t.Logf("owner confirmation returned %d before refusal", code)
		}
		return errUndecided
	}
	p, err := s.startPlan(ctx, planOf(t, s, conversation).ID, nil, false)
	if err != nil || p.Tasks[0].Error == "" || !confirmed {
		t.Fatalf("expected refusal after confirmation: %+v %v", p, err)
	}
	ids, err := database.TaskLinks().ListConfirmedInboxItemIDsForTask(ctx, task.ID)
	if err != nil || !slices.Contains(ids, it.ID) {
		t.Errorf("owner-confirmed link missing after plan refusal: %v %v", ids, err)
	}
}

func TestInboxPlanTitleAfterAdmissionPG(t *testing.T) {
	for _, outcome := range []string{"refused", "stored"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, database := t.Context(), todoTestDB(t)
			st := &admissionStore{DBOverride: overrideDB(database, struct{}{})}
			s, hub := newTaskServiceOn(t, st)
			const conversation, named = "inbox-automatic-title", "Report review"
			hub.mu.Lock()
			hub.todoTitleReply = named
			hub.mu.Unlock()
			it := taskInboxItem(t, s, "example:autotitle", "box", conversation)
			var args map[string][]map[string]any
			if err := json.Unmarshal(taskInboxArgs(it.ID), &args); err != nil {
				t.Fatal(err)
			}
			args["tasks"][0]["title"] = "Investigate the reported issue and check whether the fix works"
			if _, err := s.toolTaskPlanFrom(ctx, "box", conversation, rawJSON(args)); err != nil {
				t.Fatal(err)
			}
			id := ""
			if outcome == "refused" {
				st.write = func() error {
					// Let any automatic naming that started before this save finish.
					s.todos.titling.Wait()
					s.inbox.mu.Lock()
					id = it.Agent.TodoID
					s.inbox.mu.Unlock()
					row, err := database.GetTodo(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					t.Logf("title at refusal: %q", row.Title)
					return errUndecided
				}
			}
			p, err := s.startPlan(ctx, planOf(t, s, conversation).ID, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			s.todos.titling.Wait()
			if outcome == "refused" {
				if p.Tasks[0].Error == "" || id == "" {
					t.Fatal("expected a refused link")
				}
				if row, err := database.GetTodo(ctx, id); !errors.Is(err, db.ErrTodoNotFound) || p.Tasks[0].TodoID != "" {
					t.Errorf("unclaimed task survived refusal: present=%t, plan kept %q, error %v", row != nil, p.Tasks[0].TodoID, err)
				}
				return
			}
			if row, err := database.GetTodo(ctx, p.Tasks[0].TodoID); err != nil || row.Title != named {
				t.Errorf("stored task did not get its title: %v %v", p.Tasks[0].Error, err)
			}
		})
	}
}

func TestInboxMergedHistoryKeepsPendingInstruction(t *testing.T) {
	b := &inboxBook{items: map[string]*InboxItem{}}
	now := time.Now().UTC()
	main, member := &InboxItem{ID: "main"}, &InboxItem{ID: "member"}
	b.items[main.ID], b.items[member.ID] = main, member
	b.chainAdd(main, InboxChainEntry{Kind: ChainInstructed, Text: "Please revise", At: now.Add(-time.Hour)})
	for i := range chainMax - 1 {
		b.chainAdd(main, InboxChainEntry{Kind: ChainReceived, At: now.Add(time.Duration(i-chainMax) * time.Second)})
	}
	b.chainAdd(member, InboxChainEntry{Kind: ChainReceived, At: now.Add(-time.Second)})
	b.mergeReleaseMembers([]*InboxItem{main, member}, now, main)
	if len(main.Chain) != chainMax || main.Chain[0].ID != "c1" || main.Chain[0].Kind != ChainInstructed || main.ReplyInstruction == nil || main.ReplyInstruction.ID != "c1" || main.Chain[len(main.Chain)-1].Kind != ChainMerged {
		t.Errorf("merged history has %d entries, first %v, instruction %v", len(main.Chain), main.Chain[0], main.ReplyInstruction)
	}
}

func TestInboxMergeDoesNotCopyMemberReminder(t *testing.T) {
	h := newInboxHub(t)
	holdDigest(h.Service)
	ctx := t.Context()
	if err := h.Service.inboxReady(ctx); err != nil {
		t.Fatal(err)
	}
	b, now := &h.Service.inbox, time.Now().UTC()
	main := &InboxItem{ID: "newer", Source: "example", Last: "m1", Tier: TierAction, UpdatedAt: now.Add(-time.Hour)}
	member := &InboxItem{ID: "member", Source: "example", Account: "owner", Last: "m1", Title: "Question", Sender: "Example sender", Tier: TierAction, StartedAt: now.Add(-20 * time.Hour), UpdatedAt: now.Add(-20 * time.Hour), Connector: &InboxConnector{Thread: "member", CanReply: true}, Suggestion: &InboxSuggestion{Version: 1, Kind: SuggestReply, Text: "A draft", At: now.Add(-5 * time.Hour)}}
	b.mu.Lock()
	b.items[main.ID], b.items[member.ID] = main, member
	b.chainAdd(member, InboxChainEntry{Kind: ChainReceived, Text: "member history", At: member.UpdatedAt})
	b.mu.Unlock()
	h.Service.checkInboxReplyApprovals(ctx, now)
	if member.ReplyApproval == nil || member.ReplyApproval.ChainID == "" {
		t.Fatal("missing reminder")
	}
	text := member.ReplyApproval.Explanation
	if _, err := h.Service.mergeInbox(ctx, []inboxBulkTarget{{ID: main.ID}, {ID: member.ID}}, now); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	member.Suggestion = nil
	b.mu.Unlock()
	h.Service.clearStaleReplyApprovals(ctx)
	if member.MergedInto != main.ID || !slices.ContainsFunc(main.Chain, func(e InboxChainEntry) bool { return e.Text == "member history" }) {
		t.Fatal("member history missing")
	}
	for _, e := range main.Chain {
		if e.Text == text {
			t.Errorf("member reminder survived as %s", e.ID)
		}
	}
}

func TestInboxRefusedArchiveDoesNotTrimHistoryPG(t *testing.T) {
	for _, n := range []int{chainMax - 1, chainMax} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f, st := undecidedFixture(t)
			ctx := t.Context()
			id := f.collected(t, "history")[0]
			it := f.live(id)
			b := &f.Service.inbox
			b.mu.Lock()
			it.Chain, it.ChainSeq = nil, 0
			for i := range n {
				it.Chain = append(it.Chain, b.numbered(it, InboxChainEntry{Kind: ChainReceived, Text: fmt.Sprintf("before %d", i), At: time.Now().Add(time.Duration(i-n) * time.Hour)}))
			}
			b.mu.Unlock()
			if len(f.Service.saveInbox(ctx, []*InboxItem{it})) != 0 {
				t.Fatal("seed failed")
			}
			held := st.hold()
			first, second := make(chan error, 1), make(chan error, 1)
			go func() { _, err := f.Service.setInboxDone(ctx, id, true, false); first <- err }()
			held.wait(t)
			turn, entered := queued(ctx)
			go func() { _, err := f.Service.setInboxDone(turn, id, true, false); second <- err }()
			<-entered
			st.set(nil, false)
			held.what <- "fail"
			if err := <-first; err == nil {
				t.Fatal("first archive succeeded")
			}
			if err := <-second; err != nil {
				t.Fatal(err)
			}
			row := commitOrderReload(t, f, id)
			if row.open() || len(row.Chain) != chainMax || row.Chain[0].Text != fmt.Sprintf("before %d", n+1-chainMax) {
				t.Errorf("after one committed archive, history has %d entries starting with %q", len(row.Chain), row.Chain[0].Text)
			}
		})
	}
}

// A later round has published its item, but the database has not answered
// when the first round's classification reaches the save queue.
func TestInboxTriageDuringCollectionSavePG(t *testing.T) {
	for _, outcome := range []string{"refused", "stored", "unreadable"} {
		t.Run(outcome, func(t *testing.T) {
			f, st := undecidedFixture(t)
			ctx := t.Context()
			model, client := newTriageModel(t, "held", `{"tier":"action","summary":"first answer","reason":"review"}`)
			release := sync.OnceFunc(func() { close(model.resume) })
			defer release()
			setModel(t, f.Service, purposeTriage, ModelBinding{Provider: "legacy.triage"})
			f.hub.inbox.model = client
			f.collect(t, w.InboxSource{ID: "plug", Extension: true})
			thing := genericThing("pending", "c1", "first wording")
			id := connectorInboxItemID("plug", thing.Thread, thing.Last)
			original := thing
			turn, entered := queued(ctx)
			admitCandidate(f, turn, original)
			waitForCondition(t, 10*time.Second, "first classification", func() bool { return len(model.asked()) == 1 })

			thing.Preview, thing.Context, thing.Tier, thing.Why = "second wording", "second wording", connector.TierFYI, "later rule"
			held, collected := st.hold(), make(chan error, 1)
			go func() {
				collected <- f.Service.InboxCollected(ctx, w.InboxRound{Sources: []w.InboxSource{{ID: "plug", Extension: true, Things: []connector.InboxThing{thing}}}})
			}()
			held.wait(t)
			release()
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				held.what <- ""
				t.Fatal("classification did not reach the save queue")
			}
			// Only the later round's write is held. Let the classification save normally.
			st.set(nil, outcome == "unreadable")
			held.what <- map[string]string{"refused": "fail", "stored": "", "unreadable": "lost"}[outcome]
			if err := <-collected; err != nil {
				t.Fatal(err)
			}
			f.Service.inbox.admitting.Lock()
			f.Service.inbox.admitting.Unlock() //nolint:staticcheck // wait for admission to finish
			if len(model.asked()) != 1 || slices.Contains(f.Service.inbox.unread(), id) != (outcome == "unreadable") {
				t.Fatal("unexpected model calls or save outcome")
			}
			if outcome == "refused" {
				// Both rounds may have missed the write. The source still has the same move.
				f.collect(t, w.InboxSource{ID: "plug", Extension: true, Things: []connector.InboxThing{original}})
				f.Service.inbox.admitting.Lock()
				f.Service.inbox.admitting.Unlock() //nolint:staticcheck // wait for the next round's admission
				t.Logf("model calls after redelivery: %d", len(model.asked()))
			}
			raw, err := f.store.LoadExternalInboxItem(ctx, w.ExternalInboxItemID(id))
			var row InboxItem
			if err != nil || json.Unmarshal(raw, &row) != nil || row.Last != "c1" {
				t.Fatalf("missing row after %s: %d stored bytes, error %v", outcome, len(raw), err)
			}
			if outcome == "refused" {
				if row.Preview != "first wording" || row.Tier != TierAction || row.Summary != "first answer" {
					t.Errorf("missing classification after redelivery: %q %q %q", row.Preview, row.Tier, row.Summary)
				}
			} else if row.Preview != "second wording" || row.Tier != TierFYI {
				t.Errorf("classification replaced the later row: %q %q", row.Preview, row.Tier)
			}
		})
	}
}

// Stop an answered candidate at the entrance to commitInbox, before the save lock.
func pauseAnsweredCandidate(t *testing.T, f externalRoutingFixture, thing connector.InboxThing) func() {
	t.Helper()
	_, client := newTriageModel(t, "ok", `{"tier":"action","summary":"first answer","reason":"review"}`)
	setModel(t, f.Service, purposeTriage, ModelBinding{Provider: "legacy.triage"})
	f.hub.inbox.model = client
	f.collect(t, w.InboxSource{ID: "plug", Extension: true})
	gate := &pauseExternalCollectionSave{Context: t.Context(), ready: make(chan struct{}), resume: make(chan struct{})}
	finish := sync.OnceFunc(func() {
		close(gate.resume)
		f.Service.inbox.admitting.Lock()
		f.Service.inbox.admitting.Unlock() //nolint:staticcheck // wait for the admission to finish
	})
	t.Cleanup(finish)
	admitCandidate(f, gate, thing)
	select {
	case <-gate.ready:
	case <-time.After(10 * time.Second):
		t.Fatal("classification did not reach the save queue")
	}
	return finish
}

func admitCandidate(f externalRoutingFixture, ctx context.Context, thing connector.InboxThing) {
	id := connectorInboxItemID("plug", thing.Thread, thing.Last)
	first := &InboxItem{ID: id, Source: "plug"}
	fillConnectorItem(first, thing)
	batch := newInboxBatch()
	batch.items[id], batch.from[id], batch.read["plug"] = first, "plug", "plug"
	f.Service.admitInbox(ctx, batch, []*InboxItem{first})
}

func checkPlugCursors(t *testing.T, f externalRoutingFixture, want ...string) {
	t.Helper()
	var live, stored []string
	b := &f.Service.inbox
	b.mu.Lock()
	for _, it := range b.items {
		if it.Source == "plug" {
			live = append(live, it.Last)
		}
	}
	b.mu.Unlock()
	if err := f.store.InboxItems(t.Context(), time.Time{}, func(raw []byte) error {
		var row InboxItem
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		if row.Source == "plug" {
			stored = append(stored, row.Last)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(live, want) || !slices.Equal(stored, want) {
		t.Errorf("source cursors in memory %q, in storage %q, want %q", live, stored, want)
	}
}

func TestInboxAnsweredCandidateKeepsThreadPG(t *testing.T) {
	f, _ := undecidedFixture(t)
	first := genericThing("thread", "c1", "first wording")
	finish := pauseAnsweredCandidate(t, f, first)
	next := genericThing(first.Thread, "c2", "second wording")
	next.At, next.Tier, next.Why = first.At.Add(time.Second), connector.TierFYI, "later rule"
	f.collect(t, w.InboxSource{ID: "plug", Extension: true, Things: []connector.InboxThing{next}})
	finish()
	checkPlugCursors(t, f, "c2")
}

func TestInboxAnsweredCandidateRespectsForgetPG(t *testing.T) {
	f, _ := undecidedFixture(t)
	prior := genericThing("previous", "prior", "already stored")
	prior.Tier = connector.TierFYI
	f.collect(t, w.InboxSource{ID: "plug", Extension: true, Things: []connector.InboxThing{prior}})
	checkPlugCursors(t, f, "prior")
	finish := pauseAnsweredCandidate(t, f, genericThing("pending", "c1", "first wording"))
	f.collect(t, w.InboxSource{ID: "plug", Extension: true, Off: true})
	if n, err := f.Service.InboxForget(t.Context(), "plug"); err != nil || n == 0 {
		t.Fatalf("forget source: removed %d items, error %v", n, err)
	}
	finish()
	checkPlugCursors(t, f)
}

func TestInboxPlanTitleAfterUserEditPG(t *testing.T) {
	for _, editTitle := range []bool{false, true} {
		t.Run(map[bool]string{false: "notes", true: "notes and title"}[editTitle], func(t *testing.T) {
			ctx, database := t.Context(), todoTestDB(t)
			st := &admissionStore{DBOverride: overrideDB(database, struct{}{})}
			s, hub := newTaskServiceOn(t, st)
			const conversation, named = "inbox-title-after-edit", "Report review"
			hub.mu.Lock()
			hub.todoTitleReply = named
			hub.mu.Unlock()
			it := taskInboxItem(t, s, "example:edited", "box", conversation)
			var args map[string][]map[string]any
			if err := json.Unmarshal(taskInboxArgs(it.ID), &args); err != nil {
				t.Fatal(err)
			}
			args["tasks"][0]["title"] = "Investigate the reported issue and check whether the fix works"
			if _, err := s.toolTaskPlanFrom(ctx, "box", conversation, rawJSON(args)); err != nil {
				t.Fatal(err)
			}
			id, notes, want := "", "Keep this change", named
			edit := db.TodoEdit{Notes: &notes}
			if editTitle {
				want = "My own title"
				edit.Title = &want
			}
			st.write = func() error {
				s.inbox.mu.Lock()
				id = it.Agent.TodoID
				s.inbox.mu.Unlock()
				if _, err := s.editTodo(ctx, id, edit); err != nil {
					t.Fatal(err)
				}
				return errUndecided
			}
			p, err := s.startPlan(ctx, planOf(t, s, conversation).ID, nil, false)
			if err != nil || p.Tasks[0].Error == "" || id == "" || p.Tasks[0].TodoID != id {
				t.Fatalf("expected the refused plan to keep the edited task: %+v %v", p, err)
			}
			s.todos.titling.Wait()
			row, err := database.GetTodo(ctx, id)
			if err != nil || row.Notes != notes {
				t.Fatalf("the edited task or notes were lost: %+v %v", row, err)
			}
			if row.Title != want {
				t.Errorf("kept task title %q, want %q", row.Title, want)
			}
		})
	}
}
