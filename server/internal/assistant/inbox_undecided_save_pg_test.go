//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
)

// What the Inbox may rely on while a save is still on its way, or ended without anyone knowing what storage kept.

var errUndecided = errors.New("the database answered with an error")

// undecidedStore is the Postgres store with a say over each write of Inbox rows: "" lets it through, "fail" refuses
// it, and "lost" stores it and loses the answer. While blind is set no row can be read back.
type undecidedStore struct {
	*repositorystore.Store
	mu    sync.Mutex
	write func(ids []string) string
	blind bool
}

func (s *undecidedStore) set(write func(ids []string) string, blind bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.write, s.blind = write, blind
}

func (s *undecidedStore) call(rows []db.InboxRow, run func() error) error {
	s.mu.Lock()
	write := s.write
	s.mu.Unlock()
	what := ""
	if write != nil {
		ids := make([]string, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
		}
		what = write(ids)
	}
	if what == "fail" {
		return errUndecided
	}
	if err := run(); err != nil || what != "lost" {
		return err
	}
	return errUndecided
}

func (s *undecidedStore) PutInboxItem(ctx context.Context, id string, data []byte, updated time.Time, done *time.Time) error {
	return s.call([]db.InboxRow{{ID: id}}, func() error { return s.Store.PutInboxItem(ctx, id, data, updated, done) })
}

func (s *undecidedStore) PutInboxItems(ctx context.Context, rows []db.InboxRow) error {
	return s.call(rows, func() error { return s.Store.PutInboxItems(ctx, rows) })
}

func (s *undecidedStore) SaveExternalInboxItems(ctx context.Context, rows []db.InboxRow, events []w.ExternalInboxEvent, now time.Time) error {
	return s.call(rows, func() error { return s.Store.SaveExternalInboxItems(ctx, rows, events, now) })
}

func (s *undecidedStore) InboxItemsByID(ctx context.Context, ids []string) (map[string][]byte, error) {
	s.mu.Lock()
	blind := s.blind
	s.mu.Unlock()
	if blind {
		return nil, errUndecided
	}
	return s.Store.InboxItemsByID(ctx, ids)
}

func always(what string) func([]string) string { return func([]string) string { return what } }

// heldWrite is the next write of Inbox rows, stopped in the database call until end says how it ends. Its one-by-one
// retries end the same way.
type heldWrite struct {
	at   chan struct{}
	what chan string
	once sync.Once
	end  string
}

func (s *undecidedStore) hold() *heldWrite {
	h := &heldWrite{at: make(chan struct{}), what: make(chan string, 1)}
	s.set(func([]string) string {
		h.once.Do(func() { close(h.at); h.end = <-h.what })
		return h.end
	}, false)
	return h
}

func (h *heldWrite) wait(t *testing.T) {
	t.Helper()
	select {
	case <-h.at:
	case <-time.After(10 * time.Second):
		t.Fatal("the first save did not reach the database")
	}
}

// queued is a request's context that says when its save takes its turn behind the one held.
func queued(ctx context.Context) (context.Context, chan struct{}) {
	c := inboxOpCtx{Context: ctx, once: &sync.Once{}, entered: make(chan struct{})}
	return c, c.entered
}

func undecidedFixture(t *testing.T) (externalRoutingFixture, *undecidedStore) {
	t.Helper()
	f := newExternalRoutingFixture(t)
	f.Service.inbox.handing.Lock() // no conversation starts
	st := &undecidedStore{Store: f.store}
	f.Service.setStore(func() Store { return st })
	return f, st
}

// collected has the source push hand in one message in each thread, and returns the items' ids.
func (f externalRoutingFixture) collected(t *testing.T, threads ...string) []string {
	t.Helper()
	var things []connector.InboxThing
	var ids []string
	for _, thread := range threads {
		thing := externalPush(thread, "c1", "an update")
		thing.Context = ""
		things, ids = append(things, thing), append(ids, connectorInboxItemID("push", thread, "c1"))
	}
	f.collect(t, w.InboxSource{ID: "push", Things: things})
	return ids
}

func (f externalRoutingFixture) live(id string) *InboxItem {
	f.Service.inbox.mu.Lock()
	defer f.Service.inbox.mu.Unlock()
	return f.Service.inbox.items[id]
}

// memory is a copy of the item as memory has it.
func (f externalRoutingFixture) memory(t *testing.T, id string) InboxItem {
	t.Helper()
	f.Service.inbox.mu.Lock()
	defer f.Service.inbox.mu.Unlock()
	var it InboxItem
	if live := f.Service.inbox.items[id]; live == nil {
		t.Fatalf("memory has no %s", id)
	} else if err := json.Unmarshal(itemState(live), &it); err != nil {
		t.Fatal(err)
	}
	return it
}

func (f externalRoutingFixture) change(it *InboxItem, set func(*InboxItem)) *inboxWrite {
	f.Service.inbox.mu.Lock()
	defer f.Service.inbox.mu.Unlock()
	wr := beginWrite(it)
	set(it)
	f.Service.inbox.settle(wr)
	return wr
}

// A sweep runs while the closing of an item is not stored. Whatever becomes of the closing, the item's update goes out
// exactly when the item stays open.
func TestPhase2UnstoredClosureKeepsItsReceiptPG(t *testing.T) {
	for _, tc := range []struct {
		name string
		// close starts the closing; end finishes it and says whether the item is closed in the end.
		close func(t *testing.T, f externalRoutingFixture, st *undecidedStore, id string) (end func() bool)
	}{
		{"a collected closure that fails", func(t *testing.T, f externalRoutingFixture, st *undecidedStore, id string) func() bool {
			return collectedClosure(t, f, st, id, "fail")
		}},
		{"a collected closure that is stored", func(t *testing.T, f externalRoutingFixture, st *undecidedStore, id string) func() bool {
			return collectedClosure(t, f, st, id, "")
		}},
		{"a closure memory has not noted yet", func(t *testing.T, f externalRoutingFixture, st *undecidedStore, id string) func() bool {
			it, now := f.live(id), time.Now()
			mark := func(at *time.Time, by string) {
				f.Service.inbox.mu.Lock()
				defer f.Service.inbox.mu.Unlock()
				it.DoneAt, it.DoneBy = at, by
				f.Service.inbox.touched(id)
			}
			mark(&now, "read")
			return func() bool { mark(nil, ""); return false }
		}},
		{"a closure nobody knows the end of", func(t *testing.T, f externalRoutingFixture, st *undecidedStore, id string) func() bool {
			it, now := f.live(id), time.Now()
			st.set(always("fail"), true)
			f.change(it, func(it *InboxItem) { it.DoneAt, it.DoneBy = &now, "read" })
			if failed := f.Service.saveInbox(t.Context(), []*InboxItem{it}); !failed[id] || f.memory(t, id).DoneAt == nil {
				t.Fatal("setup: the closure has to wait in memory")
			}
			return func() bool {
				st.set(nil, false)
				if failed := f.Service.saveInbox(t.Context(), []*InboxItem{it}); len(failed) != 0 {
					t.Fatalf("the closure's next save: %v", failed)
				}
				return true
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, st := undecidedFixture(t)
			ctx := t.Context()
			target := f.todo(t, "todo_closing", "")
			id, _, now := commitOrderPlan(t, f, target, "closing", false)
			waiting := func(at time.Duration) int {
				left, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(at), 10)
				if err != nil {
					t.Fatal(err)
				}
				return len(left)
			}
			end := tc.close(t, f, st, id)
			if err := f.Service.sweepExternalInbox(ctx, now.Add(time.Minute)); err != nil && !errors.Is(err, errExternalCollectionPending) {
				t.Fatal(err)
			}
			if got := waiting(time.Hour); got != 1 || !commitOrderRow(t, f, id).open() {
				t.Errorf("the item is stored open=%t, yet %d receipts wait, want 1", commitOrderRow(t, f, id).open(), got)
			}
			want := 1
			if end() {
				want = 0
			}
			for _, at := range []time.Duration{time.Hour, 2 * time.Hour} {
				if err := f.Service.sweepExternalInbox(ctx, now.Add(at)); err != nil {
					t.Fatal(err)
				}
			}
			if feeds := len(f.feed(t, target)); feeds != want || waiting(3*time.Hour) != 0 {
				t.Errorf("%d updates went out and %d receipts wait, want %d and 0", feeds, waiting(3*time.Hour), want)
			}
			if row := commitOrderRow(t, f, id); row.open() != (want == 1) || f.memory(t, id).DoneAt == nil != (want == 1) {
				t.Errorf("the item is stored open=%t, want %t", row.open(), want == 1)
			}
		})
	}
}

// collectedClosure has the source say the item's thing is over, and holds the round's write of it.
func collectedClosure(t *testing.T, f externalRoutingFixture, st *undecidedStore, id, what string) func() bool {
	t.Helper()
	held, round := st.hold(), make(chan error, 1)
	over := externalPush("closing", "c1", "an update")
	over.Done = connector.DoneRead
	go func() {
		round <- f.Service.InboxCollected(context.WithoutCancel(t.Context()), w.InboxRound{Sources: []w.InboxSource{{ID: "push", Things: []connector.InboxThing{over}}}})
	}()
	held.wait(t)
	if f.memory(t, id).DoneAt == nil {
		t.Fatal("setup: the round did not close the item")
	}
	return func() bool {
		held.what <- what
		if err := <-round; err != nil {
			t.Fatal(err)
		}
		st.set(nil, false)
		return what == ""
	}
}

// Storage takes a row, its answer is lost, and it cannot be read back. Whatever object then stands for the item, it is
// not written over the row; once storage answers, the row is what the Inbox has, and later news goes on from it.
func TestPhase2RowInDoubtOutlivesItsObjectPG(t *testing.T) {
	again := func(t *testing.T, f externalRoutingFixture, id string) { f.collected(t, "doubt") }
	replace := func(t *testing.T, f externalRoutingFixture, id string) {
		thing := externalPush("doubt", "c1", "an update")
		it := &InboxItem{ID: id, Source: "push"}
		fillConnectorItem(it, thing)
		f.Service.inbox.mu.Lock()
		f.Service.inbox.publishItem(id, it)
		wr := newWrite(it)
		f.Service.inbox.settle(wr)
		f.Service.inbox.mu.Unlock()
		if failed := f.Service.saveWrites(t.Context(), []*inboxWrite{wr}, "the object that took its place"); !failed[id] {
			t.Errorf("a row nobody could read was written over")
		}
	}
	list := func(t *testing.T, f externalRoutingFixture) {
		if code, _ := inboxCall(t, f.Service, "GET", "/api/v1/inbox", ""); code != http.StatusOK {
			t.Fatalf("GET answered %d", code)
		}
	}
	for _, tc := range []struct {
		name    string
		known   bool // the item was stored before
		replace func(t *testing.T, f externalRoutingFixture, id string)
		recover func(t *testing.T, f externalRoutingFixture)
	}{
		{"a new item is collected again, then the Inbox is read", false, again, list},
		{"a new item is collected again, then the hub reconnects", false, again, func(t *testing.T, f externalRoutingFixture) { f.Service.inboxConnected(t.Context()) }},
		{"a new item is collected again, then a round comes", false, again, func(t *testing.T, f externalRoutingFixture) { f.collect(t) }},
		{"another object takes a new item's place", false, replace, list},
		{"another object takes a known item's place", true, replace, list},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, st := undecidedFixture(t)
			ctx := t.Context()
			id := connectorInboxItemID("push", "doubt", "c1")
			if tc.known {
				f.collected(t, "doubt")
				it := f.live(id)
				st.set(always("lost"), true)
				if failed := f.Service.saveWrites(ctx, []*inboxWrite{f.change(it, func(it *InboxItem) { it.Folder = "lost" })}, "its folder"); !failed[id] {
					t.Fatal("setup: the save must be reported as failed")
				}
			} else {
				st.set(always("lost"), true)
				f.collected(t, "doubt")
				if f.live(id) != nil {
					t.Fatal("setup: the item whose row failed is still listed")
				}
			}
			row := commitOrderRow(t, f, id)
			row.Recap = "only storage has this"
			raw, _ := json.Marshal(row)
			if err := f.store.PutInboxItem(ctx, id, raw, row.UpdatedAt, nil); err != nil {
				t.Fatal(err)
			}
			st.set(nil, true) // rows are taken again, but still not read back
			tc.replace(t, f, id)
			if got := commitOrderRow(t, f, id); got.Recap != row.Recap {
				t.Errorf("the row in doubt was written over: recap %q", got.Recap)
			}
			st.set(nil, false)
			tc.recover(t, f)
			if f.live(id) == nil {
				t.Fatal("storage answers again, yet the item is not there")
			}
			if got := f.memory(t, id); got.Recap != row.Recap || got.Folder != row.Folder {
				t.Errorf("memory has recap %q and folder %q, storage %q and %q", got.Recap, got.Folder, row.Recap, row.Folder)
			}
			next := externalPush("doubt", "c2", "newer")
			f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{next}})
			if got := commitOrderRow(t, f, id); got.Last != "c2" || got.Recap != row.Recap || f.memory(t, id).Last != "c2" {
				t.Errorf("the next message was stored as last=%q recap=%q", got.Last, got.Recap)
			}
		})
	}
}

// A filing refused because its item's row is in doubt is over like any failed one: whoever waits for its closure goes
// on, whether or not the item is ever saved again.
func TestPhase2RefusedFilingReleasesItsClosurePG(t *testing.T) {
	f, st := undecidedFixture(t)
	ctx, b := t.Context(), &f.Service.inbox
	id := f.collected(t, "refused")[0]
	it := f.live(id)
	seed := f.change(it, func(it *InboxItem) {
		it.Agent = &InboxAgent{State: AgentRunning, MachineID: "server", SessionID: "s_refused"}
		it.Handling = &InboxHandling{Owner: HandlingOwner, State: HandlingLooking, MachineID: "server", SessionID: "s_refused"}
	})
	if failed := f.Service.saveWrites(ctx, []*inboxWrite{seed}, "seed"); len(failed) != 0 {
		t.Fatal("seed")
	}
	st.set(always("fail"), true)
	if failed := f.Service.saveWrites(ctx, []*inboxWrite{f.change(it, func(it *InboxItem) { it.Folder = "F" })}, "its folder"); !failed[id] {
		t.Fatal("setup: the save must fail")
	}
	if _, err := f.Service.setInboxDone(ctx, id, true, false); !errors.Is(err, errInboxNotPersisted) {
		t.Fatalf("setup: the archive must be refused: %v", err)
	}
	through := make(chan struct{})
	go func() {
		b.mu.Lock()
		decided := b.closing.Decision(it)
		b.mu.Unlock()
		if decided != nil {
			<-decided
		}
		close(through)
	}()
	st.set(nil, false)
	f.collect(t) // storage answers again, and nothing of the item is saved
	select {
	case <-through:
	case <-time.After(5 * time.Second):
		t.Error("the conversation still waits for a closure nobody decides")
	}
	b.mu.Lock()
	open, held, waits := it.open(), b.closing.Held(it), b.closing.Decision(it) != nil
	b.mu.Unlock()
	if !open || held || waits {
		t.Errorf("after the refused archive: open=%t, its slot is held=%t, a decision is awaited=%t", open, held, waits)
	}
	if _, err := f.Service.setInboxDone(ctx, id, true, false); err != nil || commitOrderRow(t, f, id).open() {
		t.Errorf("the next archive: %v", err)
	}
}

// admissionStore loses the answer to Inbox writes, or refuses them, and may not read rows back.
type admissionStore struct {
	platformtest.DBOverride
	write func() error // nil: the row is stored; else what the write answers
	lost  bool         // stored all the same
	blind bool
}

func (s *admissionStore) PutInboxItem(ctx context.Context, id string, data []byte, at time.Time, done *time.Time) error {
	if s.write == nil {
		return s.DB.PutInboxItem(ctx, id, data, at, done)
	}
	if s.lost {
		if err := s.DB.PutInboxItem(ctx, id, data, at, done); err != nil {
			return err
		}
	}
	return s.write()
}

func (s *admissionStore) InboxItemsByID(ctx context.Context, ids []string) (map[string][]byte, error) {
	if s.blind {
		return nil, errUndecided
	}
	return s.DB.InboxItemsByID(ctx, ids)
}

// A task whose link to its Inbox item failed goes only when nothing names it: not the row, which may have been stored
// all the same, and no change that still waits and may come back.
func TestPhase2FailedAdmissionKeepsANamedTaskPG(t *testing.T) {
	for _, tc := range []struct {
		name        string
		lost, blind bool
		unlink      bool // the item is taken off the task while the link is being written, and that write fails too
		kept        bool
	}{
		{name: "the answer is lost and the row cannot be read", lost: true, blind: true, kept: true},
		{name: "an unlink on its way fails after the link", unlink: true, kept: true},
		{name: "the link is known not to be stored", kept: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, database := context.Background(), todoTestDB(t)
			st := &admissionStore{DBOverride: overrideDB(database, struct{}{})}
			s, _ := newTaskServiceOn(t, st)
			const conversation = "inbox-undecided-admission"
			it := taskInboxItem(t, s, "example:undecided", "box", conversation)
			if _, err := s.toolTaskPlanFrom(ctx, "box", conversation, taskInboxArgs(it.ID)); err != nil {
				t.Fatal(err)
			}
			linked, unlink := "", (*inboxWrite)(nil)
			st.lost, st.blind = tc.lost, tc.blind
			st.write = func() error {
				s.inbox.mu.Lock()
				defer s.inbox.mu.Unlock()
				if linked == "" {
					linked = it.Agent.TodoID
					if tc.unlink {
						unlink = beginWrite(it)
						it.Agent.TodoID = ""
						s.inbox.settle(unlink)
					}
				}
				return errUndecided
			}
			p, err := s.startPlan(ctx, planOf(t, s, conversation).ID, nil, false)
			if err != nil || p.Tasks[0].Error == "" || linked == "" {
				t.Fatalf("setup: the admission must fail visibly after linking %q: %+v %v", linked, p, err)
			}
			if unlink != nil {
				if failed := s.saveWrites(ctx, []*inboxWrite{unlink}, "its task link update"); !failed[it.ID] {
					t.Fatal("setup: the unlink must fail too")
				}
			}
			st.write, st.blind = nil, false
			if err := s.InboxCollected(ctx, w.InboxRound{}); err != nil {
				t.Fatal(err)
			}
			s.inbox.mu.Lock()
			named := s.inbox.items[it.ID].Agent != nil && s.inbox.items[it.ID].Agent.TodoID == linked
			s.inbox.mu.Unlock()
			row, err := database.GetTodo(ctx, linked)
			if err != nil && !errors.Is(err, db.ErrTodoNotFound) {
				t.Fatal(err)
			}
			if named != tc.kept || (row != nil) != tc.kept {
				t.Errorf("the item names the task: %t, the task is there: %t; want both %t", named, row != nil, tc.kept)
			}
		})
	}
}

// B hangs under A. One request takes B off, and while that is being written another hangs A under B. When the first
// fails B is under A again, so the second must not be stored.
func TestPhase2OpposedParentMovesLeaveNoCyclePG(t *testing.T) {
	for _, tc := range []struct {
		name, first string
		offered     bool // the source, not the user, hangs A under B
		want        int
	}{{"the first fails", "fail", false, http.StatusConflict}, {"the first is stored", "", false, http.StatusOK},
		{"the first fails under a source's offer", "fail", true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			f, st := undecidedFixture(t)
			ctx, b := t.Context(), &f.Service.inbox
			ids := f.collected(t, "a", "b")
			idA, idB := ids[0], ids[1]
			if _, code, err := f.Service.setInboxParent(ctx, idB, &InboxParent{Kind: ParentInbox, ID: idA}); code != http.StatusOK {
				t.Fatalf("seed: %d %v", code, err)
			}
			held, first, second := st.hold(), make(chan int, 1), make(chan int, 1)
			go func() {
				_, code, _ := f.Service.setInboxParent(ctx, idB, nil)
				first <- code
			}()
			held.wait(t)
			turn, entered := queued(ctx)
			go func() {
				if !tc.offered {
					_, code, _ := f.Service.setInboxParent(turn, idA, &InboxParent{Kind: ParentInbox, ID: idB})
					second <- code
					return
				}
				b.mu.Lock()
				it := b.items[idA]
				b.offerParent(it, &InboxParent{Kind: ParentInbox, ID: idB, By: ParentByConnector})
				b.touched(idA)
				b.mu.Unlock()
				f.Service.saveInbox(turn, []*InboxItem{it})
				second <- 0
			}()
			<-entered
			st.set(nil, false) // only the write held now ends otherwise
			held.what <- tc.first
			if code, want := <-first, map[string]int{"": http.StatusOK, "fail": http.StatusInternalServerError}[tc.first]; code != want {
				t.Fatalf("setup: the first move answered %d, want %d", code, want)
			}
			if code := <-second; code != tc.want {
				t.Errorf("the second move answered %d, want %d", code, tc.want)
			}
			parent := func(it *InboxItem) string {
				if it.Parent == nil {
					return ""
				}
				return it.Parent.ID
			}
			wantA, wantB := "", idA
			if tc.first == "" {
				wantA, wantB = idB, ""
			}
			rowA, rowB := commitOrderRow(t, f, idA), commitOrderRow(t, f, idB)
			memA, memB := f.memory(t, idA), f.memory(t, idB)
			if parent(rowA) != wantA || parent(rowB) != wantB || parent(&memA) != wantA || parent(&memB) != wantB {
				t.Errorf("A is under %q (memory %q) and B under %q (memory %q), want %q and %q",
					parent(rowA), parent(&memA), parent(rowB), parent(&memB), wantA, wantB)
			}
		})
	}
}

// Two moves of one item: the second is made while the first is being written, and the first fails. The second was
// answered as done, so the item is where it said, by the user's hand.
func TestPhase2LaterFolderMoveOutlivesAFailedOnePG(t *testing.T) {
	folder := func(s string) *string { return &s }
	for _, tc := range []struct {
		name       string
		to         *string
		folder, by string
	}{{"to the same folder", folder("F"), "F", FolderByUser}, {"out of any folder", folder(""), "", FolderByUser},
		{"to another folder", folder("G"), "G", FolderByUser}, {"back to the model", nil, "", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			f, st := undecidedFixture(t)
			ctx := t.Context()
			id := f.collected(t, "folder")[0]
			seed := f.change(f.live(id), func(it *InboxItem) { it.Folder, it.FolderBy, it.FolderOf = "M", FolderByModel, it.Last })
			if failed := f.Service.saveWrites(ctx, []*inboxWrite{seed}, "seed"); len(failed) != 0 {
				t.Fatal("seed")
			}
			held, first, second := st.hold(), make(chan int, 1), make(chan int, 1)
			go func() {
				_, code, _ := f.Service.setInboxFolder(ctx, id, folder("F"))
				first <- code
			}()
			held.wait(t)
			turn, entered := queued(ctx)
			go func() {
				_, code, _ := f.Service.setInboxFolder(turn, id, tc.to)
				second <- code
			}()
			<-entered
			st.set(nil, false)
			held.what <- "fail"
			if one, two := <-first, <-second; one != http.StatusInternalServerError || two != http.StatusOK {
				t.Fatalf("the moves answered %d and %d", one, two)
			}
			row, mem := commitOrderRow(t, f, id), f.memory(t, id)
			if row.Folder != tc.folder || row.FolderBy != tc.by || mem.Folder != tc.folder || mem.FolderBy != tc.by {
				t.Errorf("stored in %q by %q, memory has %q by %q; want %q by %q", row.Folder, row.FolderBy, mem.Folder, mem.FolderBy, tc.folder, tc.by)
			}
		})
	}
}

// Records two writers add to one item's history at once are both kept, each under a number of its own.
func TestPhase2ConcurrentHistoryRecordsAreBothKeptPG(t *testing.T) {
	check := func(t *testing.T, f externalRoutingFixture, id string, kinds ...string) {
		t.Helper()
		mem := f.memory(t, id)
		for name, it := range map[string]*InboxItem{"memory": &mem, "storage": commitOrderRow(t, f, id), "a restart": commitOrderReload(t, f, id)} {
			numbers := map[string]bool{}
			var have []string
			for _, e := range it.Chain {
				if n, err := strconv.Atoi(strings.TrimPrefix(e.ID, "c")); err != nil || n > it.ChainSeq || numbers[e.ID] {
					t.Errorf("%s: the record %q of %s is numbered twice, or past %d", name, e.ID, e.Kind, it.ChainSeq)
				}
				numbers[e.ID] = true
				have = append(have, e.Kind)
			}
			for _, kind := range kinds {
				if !slices.Contains(have, kind) {
					t.Errorf("%s lost the %s record: %v", name, kind, have)
				}
			}
		}
	}
	for _, tc := range []struct {
		name string
		ask  bool
		kind string
	}{{"a suggested to-do and an archive", true, ChainHandling}, {"an FYI and an archive", false, ChainTriaged}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx, b := t.Context(), &f.Service.inbox
			b.handing.Lock()
			target := f.todo(t, "todo_history", "")
			id, ready, now := commitOrderPlan(t, f, target, "history", tc.ask)
			archived := make(chan error, 1)
			st := &commitOrderStore{Store: f.store, id: id, before: func() {
				turn, entered := queued(ctx)
				go func() {
					_, err := f.Service.setInboxDone(turn, id, true, false)
					archived <- err
				}()
				<-entered
			}}
			f.Service.setStore(func() Store { return st })
			if err := f.Service.deliverExternalPlan(ctx, st, now, ready); err != nil {
				t.Fatalf("the projection: %v", err)
			}
			if err := <-archived; err != nil {
				t.Fatalf("the archive: %v", err)
			}
			check(t, f, id, ChainReceived, tc.kind, ChainDone)
			if commitOrderRow(t, f, id).open() {
				t.Error("the archive was not stored")
			}
		})
	}
	t.Run("an archive in doubt and a record made meanwhile", func(t *testing.T) {
		f, st := undecidedFixture(t)
		ctx := t.Context()
		id := f.collected(t, "history")[0]
		it := f.live(id)
		st.set(always("lost"), true)
		if _, err := f.Service.setInboxDone(ctx, id, true, false); !errors.Is(err, errInboxNotPersisted) {
			t.Fatalf("setup: the archive's answer is lost: %v", err)
		}
		f.change(it, func(it *InboxItem) {
			f.Service.inbox.chainAdd(it, InboxChainEntry{Kind: ChainSent, Text: "sent meanwhile"})
		})
		f.Service.saveInbox(ctx, []*InboxItem{it}) // refused: it waits
		st.set(nil, false)
		if failed := f.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
			t.Fatalf("the next save: %v", failed)
		}
		check(t, f, id, ChainReceived, ChainDone, ChainSent)
	})
}

// A draft that was never published cannot be confirmed, so nobody is asked to: it gets no reminder, and a reminder
// made before it failed goes.
func TestInboxReplyApprovalSkipsUnpublishedDrafts(t *testing.T) {
	mark := map[string]func(*InboxSuggestion){
		"published":           func(*InboxSuggestion) {},
		"publication pending": func(g *InboxSuggestion) { g.ReplyPublicationPending = true },
		"publication failed":  func(g *InboxSuggestion) { g.ReplyPublicationFailed = true },
	}
	for name, set := range mark {
		for _, when := range []string{"before the reminder", "after the reminder"} {
			t.Run(name+" "+when, func(t *testing.T) {
				s, f, it, _, now := approvalBlockedFixture(t, 0)
				apply := func() {
					s.inbox.mu.Lock()
					defer s.inbox.mu.Unlock()
					set(it.Suggestion)
					s.inbox.touched(it.ID)
				}
				pushes := 0
				if when == "before the reminder" {
					apply()
				} else {
					s.checkInboxReplyApprovals(t.Context(), now)
					apply()
					pushes = 1
				}
				if name == "published" {
					pushes = 1
				}
				s.checkInboxReplyApprovals(t.Context(), now)
				s.inbox.mu.Lock()
				urgent, receipt, note := it.Urgent, it.ReplyApproval != nil, it.Suggestion.Note
				s.inbox.mu.Unlock()
				if want := name == "published"; urgent != want || receipt != want || (note != "Original note") != want {
					t.Errorf("urgent=%t, reminded=%t, note %q; want a reminder: %t", urgent, receipt, note, want)
				}
				f.mu.Lock()
				told := len(f.pushes)
				f.mu.Unlock()
				if told != pushes {
					t.Errorf("%d notifications, want %d", told, pushes)
				}
				if name == "published" {
					return
				}
				if _, err := s.actOnSuggestion(t.Context(), it.ID, suggestionReq{Version: 1, Action: suggestConfirm}, true); !errors.Is(err, errInboxNotPersisted) {
					t.Errorf("confirming it answered %v", err)
				}
			})
		}
	}
}

// Forgetting a source after scheduling a forward must also discard its payload.
func TestInboxMissingRowSettlesManualReceiptPG(t *testing.T) {
	f, _ := undecidedFixture(t)
	ctx := t.Context()
	target := f.todo(t, "todo_once", "")
	id := f.collected(t, "forget")[0]
	code, out := inboxCall(t, f.Service, "POST", "/api/v1/tasks/"+string(target.ID)+"/inbox-items", `{"items":[{"id":"`+id+`"}],"forward_once":true}`)
	if code != http.StatusOK {
		t.Fatalf("forward: %d %v", code, out)
	}
	now := time.Now()
	pending, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Minute), 10)
	if err != nil || len(pending) != 1 || string(pending[0].ManualTask) != string(target.ID) {
		t.Fatalf("expected a scheduled forward: %+v %v", pending, err)
	}
	if n, err := f.Service.InboxForget(ctx, "push"); err != nil || n != 1 {
		t.Fatalf("forget: %d %v", n, err)
	}
	if err := f.Service.sweepExternalInbox(ctx, now.Add(time.Minute)); err != nil {
		t.Errorf("unexpected retry after deletion: %v", err)
	}
	left, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(24*time.Hour), 10)
	if err != nil || len(left) != 0 || len(f.feed(t, target)) != 0 {
		t.Errorf("deleted source still has %d pending forwards or delivered an update: %v", len(left), err)
	}
	var done, cleared bool
	err = f.store.Transaction(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT completed, input = '{}'::jsonb FROM assistant_external_inbox_events WHERE id = $1`, pending[0].Key).Scan(&done, &cleared)
	})
	if err != nil || !done || !cleared {
		t.Errorf("manual receipt completed=%t, payload erased=%t, error=%v", done, cleared, err)
	}
}
