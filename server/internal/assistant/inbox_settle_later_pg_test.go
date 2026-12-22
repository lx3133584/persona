//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/db"
)

// What a failed save leaves behind waits for the item's next ordinary save and holds up nothing else meanwhile; nobody
// saves, deletes or takes back anything for it (the saves themselves: inbox_undecided_save_pg_test.go).

// 64 replied items whose closure could not be stored come before an ordinary update. They do not keep it from going
// out, and their receipts keep their plan. The sweeps write none of the items: the next ordinary save of each does.
func TestPhase2KeptClosuresHoldUpNothingElsePG(t *testing.T) {
	f, st := undecidedFixture(t)
	ctx := t.Context()
	target := f.todo(t, "todo_kept", "")
	f.bind(t, externalPushRef(), target, externalRealtime())
	var things []connector.InboxThing
	for i := range 65 {
		thing := externalPush(fmt.Sprintf("k%02d", i), "c1", "an update")
		thing.Context = ""
		things = append(things, thing)
	}
	now := f.collect(t, w.InboxSource{ID: "push", Things: things})
	receipts := func(at time.Time) map[string]w.ExternalInboxWork {
		work, err := f.store.ReadyExternalInboxEvents(ctx, at, 100)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]w.ExternalInboxWork{}
		for _, ev := range work {
			out[string(ev.InboxID)] = ev
		}
		return out
	}
	last := connectorInboxItemID("push", "k64", "c1")
	for id, ev := range receipts(now) {
		at := now
		if id == last {
			at = now.Add(time.Second)
		}
		planned(t, f, ev, at, false)
	}
	st.set(always("fail"), false)
	var closed []string
	for i := range 64 {
		id := connectorInboxItemID("push", fmt.Sprintf("k%02d", i), "c1")
		it := f.live(id)
		f.Service.inbox.mu.Lock()
		it.done(now, "replied") // as sendInboxReply does: the reply is out, only the closure is left to store
		f.Service.inbox.mu.Unlock()
		if !f.Service.saveInbox(ctx, []*InboxItem{it})[id] || f.memory(t, id).DoneAt == nil {
			t.Fatal("setup: the closure has to be refused and kept")
		}
		closed = append(closed, id)
	}
	written := 0
	st.set(func(ids []string) string {
		if slices.ContainsFunc(ids, func(id string) bool { return slices.Contains(closed, id) }) {
			written++
			return "fail"
		}
		return ""
	}, false)
	for i := range 3 {
		_ = f.Service.sweepExternalInbox(ctx, now.Add(time.Duration(i+1)*time.Minute))
	}
	if written != 0 {
		t.Errorf("the sweeps wrote items whose closure waits %d times, want never", written)
	}
	if n := len(f.feed(t, target)); n != 1 {
		t.Errorf("the update behind 64 closed items went out %d times, want 1", n)
	}
	waiting := receipts(now.Add(24 * time.Hour))
	for _, id := range closed {
		if ev, ok := waiting[id]; !ok || ev.Plan == nil || len(ev.Plan.FYI) != 1 || !commitOrderRow(t, f, id).open() {
			t.Fatalf("%s is stored open and its receipt has to wait with its plan: %t %+v", id, ok, ev.Plan)
		}
	}

	st.set(nil, false)
	var saves []*inboxWrite
	for i, id := range closed {
		saves = append(saves, f.change(f.live(id), func(it *InboxItem) {
			if it.Read = true; i == 0 {
				it.DoneAt, it.DoneBy = nil, "" // the user opens this one again before anything stored its closure
			}
		}))
	}
	if failed := f.Service.saveWrites(ctx, saves, "an ordinary change"); len(failed) != 0 {
		t.Fatal(failed)
	}
	for i := range 3 {
		if err := f.Service.sweepExternalInbox(ctx, now.Add(time.Duration(i+1)*time.Hour)); err != nil {
			t.Error(err)
		}
	}
	if open := slices.DeleteFunc(slices.Clone(closed[1:]), func(id string) bool { return !commitOrderRow(t, f, id).open() }); len(open) != 0 {
		t.Errorf("%d items were replied to and are still stored open", len(open))
	}
	if left := receipts(now.Add(24 * time.Hour)); len(left) != 0 || !commitOrderRow(t, f, closed[0]).open() {
		t.Errorf("%d receipts wait, want none; the item opened again is stored open=%t", len(left), commitOrderRow(t, f, closed[0]).open())
	}
	if n := len(f.feed(t, target)); n != 2 {
		t.Errorf("%d updates went out, want the ordinary one and that of the item opened again", n)
	}
}

// A closure that is only on its way delays its item's receipts no longer than its save takes: when that fails, the next
// sweep sends the update.
func TestPhase2AClosureOnItsWayDelaysNothingPG(t *testing.T) {
	f, st := undecidedFixture(t)
	target := f.todo(t, "todo_on_its_way", "")
	id, _, now := commitOrderPlan(t, f, target, "closing", false)
	end := collectedClosure(t, f, st, id, "fail")
	if err := f.Service.sweepExternalInbox(t.Context(), now.Add(time.Minute)); !errors.Is(err, errExternalCollectionPending) {
		t.Errorf("the sweep while the closure is being written: %v", err)
	}
	end()
	if err := f.Service.sweepExternalInbox(t.Context(), now.Add(time.Minute)); err != nil {
		t.Error(err)
	}
	if n := len(f.feed(t, target)); n != 1 {
		t.Errorf("the closure failed and the update went out %d times, want 1", n)
	}
}

// planned gives a receipt a plan that writes one FYI (and asks, with ask), to be carried out at at.
func planned(t *testing.T, f externalRoutingFixture, ev w.ExternalInboxWork, at time.Time, ask bool) externalInboxReady {
	t.Helper()
	ctx := t.Context()
	if err := f.Service.ensureTodosLoaded(ctx); err != nil {
		t.Fatal(err)
	}
	sel, err := f.Service.externalSelection(ctx, f.store, ev)
	if err != nil || len(sel.Candidates()) != 1 {
		t.Fatalf("setup: expected one candidate: %+v, %v", sel.Candidates(), err)
	}
	plan := w.ExternalInboxPlan{Admitted: true, Ask: ask, FYI: []externalDelivery{sel.Candidates()[0].Recipient()}}
	if err := f.store.SaveExternalInboxProgress(ctx, ev.Key, at, &plan, false); err != nil {
		t.Fatal(err)
	}
	return externalInboxReady{work: ev, selection: sel, plan: plan}
}

// relatedStore refuses the rows of one item.
type relatedStore struct {
	platformtest.DBOverride
	bad string
}

func (s *relatedStore) PutInboxItems(ctx context.Context, rows []db.InboxRow) error {
	if slices.ContainsFunc(rows, func(r db.InboxRow) bool { return r.ID == s.bad }) {
		return errUndecided
	}
	return s.DB.PutInboxItems(ctx, rows)
}

func (s *relatedStore) PutInboxItem(ctx context.Context, id string, data []byte, at time.Time, done *time.Time) error {
	if id == s.bad {
		return errUndecided
	}
	return s.DB.PutInboxItem(ctx, id, data, at, done)
}

// The link of a new task to its Inbox item, or to one related to that, failed, and the item may name the task all the
// same: the task stays. It stays for good, whatever is known later, also when the hub starts again or the user takes
// the item off it, and the model names it like any other new task.
func TestPhase2UndecidedAdmissionKeepsTheTaskPG(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lost    bool // the item's row is stored, only its answer is lost
		related bool // the item's row is stored and said so, that of a related one is refused
		restart bool
		unlink  bool
	}{
		{name: "never stored"},
		{name: "never stored, known only after a restart", restart: true},
		{name: "stored, known only after a restart", lost: true, restart: true},
		{name: "stored, the user takes the item off it", lost: true, unlink: true},
		{name: "only the related item failed, the user takes the item off it", related: true, unlink: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, database := t.Context(), todoTestDB(t)
			const title, named = "ultrathink inspect the reported defect", "Name by the model"
			conversation := "inbox-kept-admission-" + randomHex(4)
			blind, half := &admissionStore{DBOverride: overrideDB(database, struct{}{})}, &relatedStore{DBOverride: overrideDB(database, struct{}{})}
			var st Store = blind
			if tc.related {
				st = half
			}
			s, f := newTaskServiceOn(t, st)
			f.todoTitleReply, f.inbox = named, newFakeInbox()
			it, args := (*InboxItem)(nil), json.RawMessage(nil)
			if tc.related {
				if err := s.inboxReady(ctx); err != nil {
					t.Fatal(err)
				}
				now := time.Now().UTC()
				other := softTestItem("other:two", now)
				it, other.Source, args = softTestItem("example:one", now), "other", softTestArgs(title+" of Example Review", "Alice Example", "")
				s.inbox.mu.Lock()
				s.inbox.items[it.ID], s.inbox.items[other.ID] = it, other
				s.inbox.mu.Unlock()
				if len(s.saveInbox(ctx, []*InboxItem{it, other})) != 0 {
					t.Fatal("setup: the items are not stored")
				}
				half.bad = other.ID
			} else {
				it = taskInboxItem(t, s, "example:kept", "box", conversation)
				var plan map[string][]map[string]any
				_ = json.Unmarshal(taskInboxArgs(it.ID), &plan)
				plan["tasks"][0]["title"] = title
				args, _ = json.Marshal(plan)
			}
			if _, err := s.toolTaskPlanFrom(ctx, "box", conversation, args); err != nil {
				t.Fatal(err)
			}
			if !tc.related {
				blind.lost, blind.blind, blind.write = tc.lost, true, func() error { return errUndecided }
			}
			p, err := s.startPlan(ctx, planOf(t, s, conversation).ID, nil, false)
			if err != nil || p.Tasks[0].Error == "" || p.Tasks[0].TodoID == "" {
				t.Fatalf("the admission has to fail visibly and keep its task: %+v %v", p, err)
			}
			task := p.Tasks[0].TodoID
			s.todos.titling.Wait()
			blind.write, blind.blind, half.bad = nil, false, ""
			if tc.restart {
				s, _ = newTaskServiceOn(t, database)
				if err := s.recoverTaskStarts(ctx, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			names := func() bool {
				s.inbox.mu.Lock()
				defer s.inbox.mu.Unlock()
				a := s.inbox.items[it.ID].Agent
				return a != nil && a.TodoID == task
			}
			if tc.unlink {
				if err := s.inboxReady(ctx); err != nil {
					t.Fatal(err)
				}
				if !tc.related { // the next save of the item asks storage what it holds
					s.saveInbox(ctx, []*InboxItem{it})
				}
				if !names() {
					t.Fatal("setup: the item has to name the task")
				}
				s.SyncInboxTaskLink(ctx, w.ExternalInboxItemID(it.ID), w.TaskID(task), "")
			}
			for range 3 {
				if err := s.InboxCollected(ctx, w.InboxRound{}); err != nil {
					t.Fatal(err)
				}
			}
			if want := tc.lost && !tc.unlink; names() != want {
				t.Fatalf("setup: the item names the task: %t, want %t", !want, want)
			}
			row, err := database.GetTodo(ctx, task)
			if err != nil {
				t.Fatalf("the task is gone: %v", err)
			}
			if row.Title != named {
				t.Errorf("the task is called %q, want the model's %q", row.Title, named)
			}
			if stored, err := s.loadPlan(ctx, p.ID); err != nil || stored.Tasks[0].Error == "" || stored.Tasks[0].TodoID != task {
				t.Errorf("the plan has to keep the task and its error: %+v (%v)", stored, err)
			}
		})
	}
}

// The same with a task that was there before and came from no item: it is never deleted, so it does not wait for what
// nobody knows. Its source is empty again unless the item names it, and another item can be put on it.
func TestPhase2UndecidedAdmissionGivesAReusedTaskBackPG(t *testing.T) {
	for _, tc := range []struct {
		name    string
		related bool // the item's row is stored and said so, that of a related one is refused
		restart bool
		again   bool // the task is then taken up for another item
	}{
		{name: "never stored"},
		{name: "never stored, known only after a restart", restart: true},
		{name: "never stored, then taken up for another item", again: true},
		{name: "never stored, then taken up for another item after a restart", restart: true, again: true},
		{name: "only the related item failed", related: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, database := t.Context(), todoTestDB(t)
			conversation := "inbox-reused-admission-" + randomHex(4)
			blind, half := &admissionStore{DBOverride: overrideDB(database, struct{}{})}, &relatedStore{DBOverride: overrideDB(database, struct{}{})}
			var st Store = blind
			if tc.related {
				st = half
			}
			s, f := newTaskServiceOn(t, st)
			f.inbox = newFakeInbox()
			task, err := s.createTodo(ctx, "Existing task", "", conversation, "")
			if err != nil {
				t.Fatal(err)
			}
			// start plans the task for an item, starts the plan and says what became of it.
			start := func(args json.RawMessage) PlanTask {
				t.Helper()
				var plan map[string][]map[string]any
				_ = json.Unmarshal(args, &plan)
				plan["tasks"][0]["todo_id"] = task.ID
				args, _ = json.Marshal(plan)
				if _, err := s.toolTaskPlanFrom(ctx, "box", conversation, args); err != nil {
					t.Fatal(err)
				}
				_, plans, err := s.feed(ctx, conversation, time.Time{})
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range plans {
					if p.State == planOpen {
						if p, err = s.startPlan(ctx, p.ID, nil, false); err != nil {
							t.Fatal(err)
						}
						return p.Tasks[0]
					}
				}
				t.Fatal("setup: no plan is open")
				return PlanTask{}
			}
			source := func() string {
				t.Helper()
				row, err := database.GetTodo(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				return row.InboxItem
			}

			want := ""
			if tc.related {
				if err := s.inboxReady(ctx); err != nil {
					t.Fatal(err)
				}
				now := time.Now().UTC()
				it, other := softTestItem("example:one", now), softTestItem("other:two", now)
				other.Source = "other"
				s.inbox.mu.Lock()
				s.inbox.items[it.ID], s.inbox.items[other.ID] = it, other
				s.inbox.mu.Unlock()
				if len(s.saveInbox(ctx, []*InboxItem{it, other})) != 0 {
					t.Fatal("setup: the items are not stored")
				}
				half.bad, want = other.ID, it.ID
				if p := start(softTestArgs("Example Review", "Alice Example", "")); p.Error == "" {
					t.Fatalf("setup: the admission has to fail visibly: %+v", p)
				}
			} else {
				it := taskInboxItem(t, s, "example:first", "box", conversation)
				blind.blind, blind.write = true, func() error { return errUndecided }
				if p := start(taskInboxArgs(it.ID)); p.Error == "" {
					t.Fatalf("setup: the admission has to fail visibly: %+v", p)
				}
			}
			if got := source(); got != want {
				t.Errorf("the admission failed and the task comes from %q, want %q", got, want)
			}
			blind.write, blind.blind, half.bad = nil, false, ""
			if tc.restart {
				s, f = newTaskServiceOn(t, database)
				f.inbox = newFakeInbox()
				if err := s.recoverTaskStarts(ctx, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := s.InboxCollected(ctx, w.InboxRound{}); err != nil {
					t.Fatal(err)
				}
			}
			if got := source(); got != want {
				t.Errorf("the task comes from %q later, want %q", got, want)
			}
			if !tc.again {
				return
			}
			next := taskInboxItem(t, s, "example:second", "box", conversation)
			if p := start(taskInboxArgs(next.ID)); p.Error != "" || p.TodoID != task.ID || source() != next.ID {
				t.Errorf("another item cannot be put on the task: %q; it comes from %q, want %q", p.Error, source(), next.ID)
			}
		})
	}
}

// A round merges the notices of one release into an item while a projection's record of it is being written. Both are
// stored: both histories are there, each record under a number of its own, oldest first and no more than a history holds.
func TestPhase2MergeKeepsAProjectionsRecordPG(t *testing.T) {
	f := newExternalRoutingFixture(t)
	f.Service.inbox.handing.Lock()
	ctx := t.Context()
	f.bind(t, externalPushRef(), f.todo(t, "todo_release", ""), externalRealtime())
	entity := &connectorwire.ReleaseEntity{Platform: "example", Site: "site", Scope: "service", ID: "42"}
	release := func(thread string, at time.Time) w.InboxSource {
		thing := externalPush(thread, "c1", "an update")
		thing.Context, thing.ReleaseEntity, thing.At = "", entity, at
		return w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}}
	}
	now := f.collect(t, release("r1", time.Now()))
	id := connectorInboxItemID("push", "r1", "c1")
	it, b := f.live(id), &f.Service.inbox
	b.mu.Lock()
	it.Chain, it.ChainSeq = nil, chainMax-1
	for i := range chainMax - 1 {
		kind := ChainReceived
		if i == 0 {
			kind = ChainInstructed // what the owner asked for and nobody did yet is kept
		}
		it.Chain = append(it.Chain, InboxChainEntry{ID: fmt.Sprintf("c%d", i+1), Kind: kind, Text: "earlier", At: now.Add(time.Duration(i-chainMax) * time.Hour).UTC()})
	}
	b.mu.Unlock()
	if len(f.Service.saveInbox(ctx, []*InboxItem{it})) != 0 {
		t.Fatal("setup: the history is not stored")
	}
	work, err := f.store.ReadyExternalInboxEvents(ctx, now, 10)
	if err != nil || len(work) != 1 {
		t.Fatalf("setup: expected one receipt: %+v, %v", work, err)
	}
	ready := planned(t, f, work[0], now, true)
	round := make(chan error, 1)
	st := &commitOrderStore{Store: f.store, id: id, before: func() {
		go func() {
			round <- f.Service.InboxCollected(context.WithoutCancel(ctx), w.InboxRound{Sources: []w.InboxSource{release("r2", now.Add(-90*time.Minute))}})
		}()
		waitForCondition(t, 10*time.Second, "the release to be merged in memory", func() bool {
			f.Service.inbox.mu.Lock()
			defer f.Service.inbox.mu.Unlock()
			return len(f.Service.inbox.items[id].MergedFrom) == 1
		})
	}}
	f.Service.setStore(func() Store { return st })
	if err := errors.Join(f.Service.deliverExternalPlan(ctx, st, now, ready), <-round); err != nil {
		t.Fatal(err)
	}
	for name, it := range map[string]*InboxItem{"storage": commitOrderRow(t, f, id), "a restart": commitOrderReload(t, f, id)} {
		seen, kinds := map[string]bool{}, []string{}
		for _, e := range it.Chain {
			if seen[e.ID] {
				t.Errorf("%s has two records numbered %s", name, e.ID)
			}
			seen[e.ID], kinds = true, append(kinds, e.Kind)
		}
		for _, kind := range []string{ChainInstructed, ChainHandling, ChainMerged} {
			if !slices.Contains(kinds, kind) {
				t.Errorf("%s has no %s record among its %v", name, kind, kinds)
			}
		}
		if n := len(it.Chain); n != chainMax || !slices.IsSortedFunc(it.Chain, func(x, y InboxChainEntry) int { return x.At.Compare(y.At) }) {
			t.Errorf("%s has %d records ending in %v, want %d by time", name, n, kinds[max(0, n-4):], chainMax)
		}
	}
}

// A merge numbers what the members bring and nothing else: the survivor's own records stay what storage, a reminder and
// the apps know them by, so a reminder that is over is still found and taken away.
func TestInboxMergeKeepsTheSurvivorsRecordNumbers(t *testing.T) {
	h := newInboxHub(t)
	holdDigest(h.Service)
	ctx := t.Context()
	if err := h.Service.inboxReady(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	b := &h.Service.inbox
	item := func(id string, at time.Time) *InboxItem {
		it := &InboxItem{ID: id, Source: "example", Account: "owner", Last: "m1", Title: "Question " + id, Sender: "Example sender",
			Tier: TierAction, StartedAt: at, UpdatedAt: at, Connector: &InboxConnector{Thread: id, CanReply: true}}
		b.mu.Lock()
		defer b.mu.Unlock()
		b.items[id] = it
		b.chainAdd(it, InboxChainEntry{Kind: ChainReceived, Text: "from " + id, At: at})
		return it
	}
	// The member's record is the older one: by time it goes first.
	main, other := item("reminded", now.Add(-20*time.Hour)), item("other", now.Add(-21*time.Hour))
	b.mu.Lock()
	main.Suggestion = &InboxSuggestion{Version: 1, Kind: SuggestReply, Text: "A draft", At: now.Add(-5 * time.Hour)}
	b.mu.Unlock()
	h.Service.checkInboxReplyApprovals(ctx, now)
	if main.ReplyApproval == nil || main.ReplyApproval.ChainID == "" || len(main.Chain) < 2 {
		t.Fatalf("setup: no reminder: %+v", main)
	}
	numbers := map[string]string{}
	for _, e := range main.Chain {
		numbers[e.ID] = e.Text
	}
	reminder := main.ReplyApproval.Explanation
	if _, err := h.Service.mergeInbox(ctx, []inboxBulkTarget{{ID: main.ID}, {ID: other.ID}}, now); err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, e := range main.Chain {
		if _, twice := seen[e.ID]; twice {
			t.Errorf("two records are numbered %s", e.ID)
		}
		seen[e.ID] = e.Text
	}
	for id, text := range numbers {
		if seen[id] != text {
			t.Errorf("the survivor's record %s was %q and is %q", id, text, seen[id])
		}
	}
	if len(main.MergedFrom) != 1 || main.Chain[0].Text != "from "+other.ID || main.Chain[len(main.Chain)-1].Kind != ChainMerged {
		t.Errorf("the merged history is %+v, want the member's older record first and the merge last", main.Chain)
	}
	b.mu.Lock()
	main.Suggestion = nil
	b.mu.Unlock()
	h.Service.clearStaleReplyApprovals(ctx)
	if main.ReplyApproval != nil || slices.ContainsFunc(main.Chain, func(e InboxChainEntry) bool { return e.Text == reminder }) {
		t.Errorf("the reminder is over and still in the history: %+v", main.Chain)
	}
}
