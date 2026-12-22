//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
)

// The Inbox under random interleavings and failures. Each round runs a few of its write paths at once over the same
// items: the first is held at one of its database calls (before or after the call took effect) while the others make
// their changes and queue behind it, and any call may fail before it starts, inside its transaction, with its request
// canceled, or after its commit with the answer lost. After every round
//
//   - memory is what PostgreSQL holds plus the changes that still wait for a save, and a restart loads the same item;
//   - a change whose request succeeded is there, one whose request failed is not;
//   - an update went out once for each receipt whose projection was stored, never for an archived or merged item, and
//     every message the rows carry has its receipt.

var errInjected = errors.New("injected database failure")

type inboxFaults struct {
	*repositorystore.Store
	mu      sync.Mutex
	rng     *rand.Rand
	on      bool
	park    int           // hold the park-th call from now on; negative: once it took effect
	parked  chan struct{} // closed once a call is held
	release chan struct{}

	calls    map[string][]inboxRowCall // by item, since the round began
	quiet    bool                      // nothing in this round closes, opens or moves an item
	events   map[string][2]string      // receipt -> its item and cursor
	feeds    map[string]bool           // the updates stored projections wrote
	owned    map[string]bool           // those of a to-do that took the message over, which are no projection
	injected map[string]int
	bad      []string
}

// inboxRowCall is what one write or read of an item's row came to.
type inboxRowCall struct {
	request        *inboxOp
	row            *InboxItem // what was written; nil: the row was read
	stored, failed bool       // it took effect; it said it did not work
}

// took notes what a write of rows came to. An item's calls come one after another: its saves wait for each other.
func (s *inboxFaults) took(ctx context.Context, rows []db.InboxRow, stored, failed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rows {
		row := new(InboxItem)
		_ = json.Unmarshal(r.Data, row)
		s.calls[r.ID] = append(s.calls[r.ID], inboxRowCall{opOf(ctx), row, stored, failed})
	}
}

// turn is the place of this request's first committed write, -1 when none did.
func (s *inboxFaults) turn(o *inboxOp) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.IndexFunc(s.calls[o.id], func(c inboxRowCall) bool {
		return c.request == o && c.stored && c.row != nil && inboxField(c.row, o.field) == o.value
	})
}

// Only the request that lost a commit can have an uncertain outcome. A
// successful retry or read-back settles it, even after other failed calls.
func (s *inboxFaults) unsettled(o *inboxOp) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	lost, unknown := false, false
	for _, c := range s.calls[o.id] {
		if c.request != o {
			continue
		}
		if !c.failed {
			lost, unknown = false, false
			continue
		}
		if lost {
			unknown = true
		}
		if c.stored && c.row != nil && inboxField(c.row, o.field) == o.value {
			lost = true
		}
	}
	return unknown
}

func (s *inboxFaults) fail(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bad = append(s.bad, fmt.Sprintf(format, args...))
}

// call runs one write, of those rows if any: run does it, reject has PostgreSQL refuse it inside its transaction.
func (s *inboxFaults) call(ctx context.Context, rows []db.InboxRow, run func(context.Context) error, reject func(context.Context) error) error {
	s.mu.Lock()
	kind := ""
	if s.on && s.rng.IntN(100) < 34 {
		kind = []string{"refused", "rejected", "canceled", "lost"}[s.rng.IntN(4)]
		s.injected[kind]++
	}
	hold := 0
	switch {
	case s.park == 1 || s.park == -1:
		hold, s.park = s.park, 0
	case s.park > 0:
		s.park--
	case s.park < 0:
		s.park++
	}
	s.mu.Unlock()
	if hold > 0 {
		close(s.parked)
		<-s.release
	}
	var err error
	stored := false
	switch kind {
	case "refused":
		err = errInjected
	case "rejected":
		err = reject(ctx)
	case "canceled":
		gone, cancel := context.WithCancel(ctx)
		cancel()
		err = run(gone)
		stored = err == nil
	default:
		err = run(ctx)
		if stored = err == nil; stored && kind == "lost" {
			err = errInjected
		}
	}
	s.took(ctx, rows, stored, err != nil)
	if hold < 0 {
		close(s.parked)
		<-s.release
	}
	return err
}

func badInboxRows(rows []db.InboxRow) []db.InboxRow {
	rows = slices.Clone(rows)
	rows[len(rows)-1].Data = []byte("{")
	return rows
}

func (s *inboxFaults) PutInboxItem(ctx context.Context, id string, data []byte, updated time.Time, done *time.Time) error {
	return s.call(ctx, []db.InboxRow{{ID: id, Data: data}}, func(ctx context.Context) error { return s.Store.PutInboxItem(ctx, id, data, updated, done) },
		func(ctx context.Context) error { return s.Store.PutInboxItem(ctx, id, []byte("{"), updated, done) })
}

func (s *inboxFaults) PutInboxItems(ctx context.Context, rows []db.InboxRow) error {
	return s.call(ctx, rows, func(ctx context.Context) error { return s.Store.PutInboxItems(ctx, rows) },
		func(ctx context.Context) error { return s.Store.PutInboxItems(ctx, badInboxRows(rows)) })
}

func (s *inboxFaults) PutConversationInboxItems(ctx context.Context, machine, session string, rows []db.InboxRow) error {
	return s.call(ctx, rows, func(ctx context.Context) error { return s.Store.PutConversationInboxItems(ctx, machine, session, rows) },
		func(ctx context.Context) error {
			return s.Store.PutConversationInboxItems(ctx, machine, session, badInboxRows(rows))
		})
}

func (s *inboxFaults) SaveExternalInboxItems(ctx context.Context, rows []db.InboxRow, events []w.ExternalInboxEvent, now time.Time) error {
	s.mu.Lock()
	for _, e := range events {
		s.events[e.Key] = [2]string{string(e.InboxID), e.Cursor}
	}
	s.mu.Unlock()
	return s.call(ctx, rows, func(ctx context.Context) error { return s.Store.SaveExternalInboxItems(ctx, rows, events, now) },
		func(ctx context.Context) error {
			return s.Store.SaveExternalInboxItems(ctx, badInboxRows(rows), events, now)
		})
}

func (s *inboxFaults) CommitExternalProjection(ctx context.Context, before w.ExternalRoutingConfiguration, feeds []db.FeedRow, inbox *db.InboxRow, key string, when time.Time, plan *w.ExternalInboxPlan) (inserted []string, err error) {
	commit := func(ctx context.Context, inbox *db.InboxRow) error {
		inserted, err = s.Store.CommitExternalProjection(ctx, before, feeds, inbox, key, when, plan)
		if err != nil {
			return err
		}
		s.mu.Lock()
		id := s.events[key][0]
		for _, f := range feeds {
			if s.feeds[f.ID] {
				s.bad = append(s.bad, "update "+f.ID+" was projected twice")
			}
			s.feeds[f.ID] = true
		}
		s.mu.Unlock()
		// No save of the item can come in between: the projection still has its turn.
		if row := s.row(id); row == nil || !row.open() && !row.silentlyRouted() {
			s.fail("receipt %s was projected although its item %s is closed", key, id)
		}
		return nil
	}
	var rows []db.InboxRow
	if inbox != nil {
		rows = []db.InboxRow{*inbox}
	}
	err = s.call(ctx, rows, func(ctx context.Context) error { return commit(ctx, inbox) }, func(ctx context.Context) error {
		if inbox == nil {
			return errInjected
		}
		return commit(ctx, &badInboxRows([]db.InboxRow{*inbox})[0])
	})
	return inserted, err
}

func (s *inboxFaults) SaveExternalInboxProgress(ctx context.Context, key string, when time.Time, plan *w.ExternalInboxPlan, done bool) error {
	return s.call(ctx, nil, func(ctx context.Context) error {
		err := s.Store.SaveExternalInboxProgress(ctx, key, when, plan, done)
		s.mu.Lock()
		id, check := s.events[key][0], err == nil && done && plan == nil && s.quiet
		s.mu.Unlock()
		if check {
			if row := s.row(id); row != nil && row.open() {
				s.fail("receipt %s was completed without its update although its item %s is open", key, id)
			}
		}
		return err
	}, func(context.Context) error { return errInjected })
}

func (s *inboxFaults) DropExternalInboxEvent(ctx context.Context, key string, now time.Time) error {
	return s.call(ctx, nil, func(ctx context.Context) error {
		err := s.Store.DropExternalInboxEvent(ctx, key, now)
		s.mu.Lock()
		id, check := s.events[key][0], err == nil && s.quiet
		s.mu.Unlock()
		if check {
			if row := s.row(id); row != nil && row.open() {
				s.fail("receipt %s was dropped for a closed item although %s is open", key, id)
			}
		}
		return err
	}, func(context.Context) error { return errInjected })
}

func (s *inboxFaults) AppendFeed(ctx context.Context, f db.FeedRow) error {
	s.mu.Lock()
	s.owned[f.ID] = true
	s.mu.Unlock()
	return s.Store.AppendFeed(ctx, f)
}

func (s *inboxFaults) InboxItemsByID(ctx context.Context, ids []string) (map[string][]byte, error) {
	s.mu.Lock()
	gone := s.on && s.rng.IntN(100) < 18
	if gone {
		s.injected["unreadable"]++
	}
	for _, id := range ids {
		s.calls[id] = append(s.calls[id], inboxRowCall{request: opOf(ctx), failed: gone})
	}
	s.mu.Unlock()
	if gone {
		return nil, errInjected
	}
	return s.Store.InboxItemsByID(ctx, ids)
}

func (s *inboxFaults) row(id string) *InboxItem {
	rows, err := s.Store.InboxItemsByID(context.Background(), []string{id})
	var it InboxItem
	if err != nil || json.Unmarshal(rows[id], &it) != nil {
		return nil
	}
	return &it
}

// inboxOpCtx says when the operation is about to take its turn to save: its change is made by then.
type inboxOpCtx struct {
	context.Context
	once    *sync.Once
	entered chan struct{}
	gone    context.CancelFunc // the request ends right there, before its row is encoded
}

func (c inboxOpCtx) Value(key any) any {
	if key == any(inboxPostConversation{}) {
		c.once.Do(func() {
			if c.gone != nil {
				c.gone()
			}
			close(c.entered)
		})
	}
	return c.Context.Value(key)
}

type inboxOpKey struct{}

func opOf(ctx context.Context) *inboxOp {
	op, _ := ctx.Value(inboxOpKey{}).(*inboxOp)
	return op
}

// inboxOp is one write path, over one item. It says whether its request succeeded; field and value name what then has
// to be there.
type inboxOp struct {
	name, id     string
	field, value string
	run          func(ctx context.Context) bool
	ok           bool
}

type inboxInterleaving struct {
	externalRoutingFixture
	t      *testing.T
	st     *inboxFaults
	rng    *rand.Rand
	target externalTarget
	ids    []string           // the collected items
	apart  map[[2]string]bool // cursors an item reached while merged into another: those route nothing
	n      int                // names every value once
	at     time.Time
	ran    map[string]int
	ended  int
	trace  []string
}

func (r *inboxInterleaving) next(prefix string) string {
	r.n++
	return prefix + strconv.Itoa(r.n)
}

func (r *inboxInterleaving) thing(thread int) connector.InboxThing {
	r.n++
	summary := "fyi update"
	if r.rng.IntN(3) == 0 {
		summary = "ask update"
	}
	th := externalPush("t"+strconv.Itoa(thread), "k"+strconv.Itoa(r.n), summary+" "+strconv.Itoa(r.n))
	th.Context = ""
	return th
}

// locked runs change under the Inbox's lock and says whether it changed the item.
func (r *inboxInterleaving) locked(id string, change func(b *inboxBook, it *InboxItem) bool) *InboxItem {
	b := &r.Service.inbox
	b.mu.Lock()
	defer b.mu.Unlock()
	it := b.items[id]
	if it == nil || !change(b, it) {
		return nil
	}
	return it
}

func (r *inboxInterleaving) op(kind string) *inboxOp {
	s, id := r.Service, r.ids[r.rng.IntN(len(r.ids))]
	o := &inboxOp{name: kind, id: id}
	switch kind {
	case "parent":
		o.field, o.value = "parent", r.next("todo_p")
		o.run = func(ctx context.Context) bool {
			_, code, _ := s.setInboxParent(ctx, id, &InboxParent{Kind: ParentTodo, ID: o.value})
			return code == 200
		}
	case "folder":
		o.field, o.value = "folder", r.next("F")
		o.run = func(ctx context.Context) bool {
			_, code, _ := s.setInboxFolder(ctx, id, &o.value)
			return code == 200
		}
	case "archive", "dismiss", "reopen":
		o.field, o.value = "done", strconv.FormatBool(kind != "reopen")
		o.run = func(ctx context.Context) bool {
			_, err := s.setInboxDone(ctx, id, kind != "reopen", kind == "dismiss")
			return err == nil
		}
	case "bulk archive", "bulk reopen":
		o.field, o.value = "done", strconv.FormatBool(kind == "bulk archive")
		more := r.ids[r.rng.IntN(len(r.ids))]
		o.run = func(ctx context.Context) bool {
			res := s.setInboxDoneBulk(ctx, []inboxBulkTarget{{ID: id}, {ID: more}}, kind == "bulk archive", time.Now())
			return !slices.Contains(res.Failed, id)
		}
	case "progress": // an effect that already left Persona: noted, and never taken back
		o.field, o.value = "recap", r.next("r")
		o.run = func(ctx context.Context) bool {
			it := r.locked(id, func(b *inboxBook, it *InboxItem) bool { it.Recap = o.value; b.touched(id); return true })
			s.saveInbox(ctx, []*InboxItem{it})
			return true
		}
	case "merge":
		o.run = func(ctx context.Context) bool {
			picked := []inboxBulkTarget{{ID: id}, {ID: r.ids[(slices.Index(r.ids, id)+1)%len(r.ids)]}}
			_, err := s.mergeInbox(ctx, picked, time.Now())
			return err == nil
		}
	case "unmerge":
		o.run = func(ctx context.Context) bool {
			for _, sv := range r.ids {
				if it := r.locked(sv, func(_ *inboxBook, it *InboxItem) bool { return len(it.MergedFrom) != 0 }); it != nil {
					_, err := s.unmergeInbox(ctx, sv, time.Now())
					return err == nil
				}
			}
			return false
		}
	case "collect":
		things := []connector.InboxThing{r.thing(slices.Index(r.ids, id)), r.thing(r.rng.IntN(len(r.ids)))}
		if things[0].Thread == things[1].Thread {
			things = things[:1]
		}
		o.run = func(ctx context.Context) bool {
			return s.InboxCollected(ctx, w.InboxRound{Sources: []w.InboxSource{{ID: "push", Things: things}}}) == nil
		}
	case "sweep":
		r.at = r.at.Add(2 * time.Hour)
		at := r.at
		o.run = func(ctx context.Context) bool { return s.sweepExternalInbox(ctx, at) == nil }
	case "post":
		title := r.next("result ")
		o.run = func(ctx context.Context) bool {
			_, err := s.postToInbox(ctx, "server", "s_interleaving", inboxPostArgs{Title: title, Summary: title, Reason: "asked"}, time.Now())
			return err == nil
		}
	case "delivered":
		o.field, o.value = "delivered", externalRuleDeliveryOp("rule", w.ExternalEventID(r.next("e")))
		o.run = func(ctx context.Context) bool { return s.markHardRuleDelivered(ctx, id, o.value) == nil }
	case "evaluated":
		o.run = func(ctx context.Context) bool {
			cursor := ""
			it := r.locked(id, func(b *inboxBook, it *InboxItem) bool {
				cursor, it.ExternalEvalPending = it.Last, it.Last
				b.touched(id)
				return true
			})
			s.saveInbox(ctx, []*InboxItem{it})
			return s.clearExternalEvalPending(ctx, id, cursor) == nil
		}
	case "classify":
		o.run = func(ctx context.Context) bool {
			var work w.ExternalInboxWork
			r.locked(id, func(_ *inboxBook, it *InboxItem) bool {
				work.InboxID, work.Cursor = w.ExternalInboxItemID(id), it.Last
				return true
			})
			return s.classifyExternalInbox(ctx, work, TierFYI) == nil
		}
	case "conflict": // a hard rule filed the item for a receipt another route already has
		key, ref := r.next("legacy"), externalPushRef()
		o.run = func(ctx context.Context) bool {
			ev := w.ExternalInboxEvent{Key: key, Ref: ref, EventID: w.ExternalEventID(key), Path: []w.ExternalRef{ref}, InboxID: w.ExternalInboxItemID(id)}
			if ok, err := r.store.ClaimLegacyExternalInbox(ctx, []w.ExternalInboxEvent{ev}, "legacy:other", time.Now()); err != nil || !ok {
				return false
			}
			it := r.locked(id, func(b *inboxBook, it *InboxItem) bool {
				if b.hasPendingExternalCollectionLocked(it) || b.hasPendingFilingLocked(it) || !it.open() || currentSuggestion(it) != nil {
					return false
				}
				now, op := time.Now().UTC(), externalRuleDeliveryOp("silent", ev.EventID)
				ev.Cursor = it.Last
				it.DoneAt, it.DoneBy, it.ExternalRouteOf = &now, DoneByRouted, it.Last
				it.ExternalRoute = &w.InboxExternalRoute{RuleID: "silent", EventID: ev.EventID, Cursor: it.Last, SilentRoute: true,
					Active: true, HandoffOp: op, MachineID: "server", SessionID: "s1"}
				it.Handoffs = append(slices.Clone(it.Handoffs), InboxHandoff{MachineID: "server", SessionID: "s1", At: now, Op: op})
				it.externalMoves = []w.ExternalInboxEvent{ev}
				b.touched(id)
				return true
			})
			return it != nil && len(s.saveInbox(ctx, []*InboxItem{it})) == 0
		}
	case "remind":
		o.run = func(ctx context.Context) bool {
			now := time.Now().UTC()
			it := r.locked(id, func(b *inboxBook, it *InboxItem) bool {
				if !it.open() || currentSuggestion(it) != nil || b.hasPendingFilingLocked(it) {
					return false
				}
				it.SuggestSeq++
				it.Suggestion = &InboxSuggestion{Version: it.SuggestSeq, Kind: SuggestReply, Text: "Draft", Note: "Note", At: now.Add(-5 * time.Hour)}
				b.touched(id)
				return true
			})
			s.checkInboxReplyApprovals(ctx, now)
			if it != nil { // answered
				r.locked(id, func(b *inboxBook, it *InboxItem) bool { it.Suggestion = nil; b.touched(id); return true })
				s.saveInbox(ctx, []*InboxItem{it})
			}
			s.clearStaleReplyApprovals(ctx)
			return true
		}
	default:
		r.t.Fatalf("no such operation %q", kind)
	}
	return o
}

var inboxOpKinds = []string{"parent", "parent", "folder", "archive", "archive", "dismiss", "reopen", "reopen", "bulk archive", "bulk reopen",
	"progress", "merge", "unmerge", "collect", "collect", "sweep", "sweep", "sweep", "post", "delivered", "evaluated", "classify", "conflict", "remind"}

func inboxField(it *InboxItem, field string) string {
	switch field {
	case "parent":
		if it.Parent == nil {
			return ""
		}
		return it.Parent.ID
	case "folder":
		return it.Folder
	case "done":
		return strconv.FormatBool(it.DoneAt != nil)
	case "recap":
		return it.Recap
	}
	return ""
}

func (r *inboxInterleaving) memory(id string) InboxItem {
	b := &r.Service.inbox
	b.mu.Lock()
	defer b.mu.Unlock()
	var it InboxItem
	if live := b.items[id]; live != nil {
		_ = json.Unmarshal(itemState(live), &it)
	}
	return it
}

// round runs up to four operations at once: the first is held at a database call while the others change memory.
func (r *inboxInterleaving) round() {
	ops := make([]*inboxOp, 2+r.rng.IntN(3))
	quiet := true
	for i := range ops {
		ops[i] = r.op(inboxOpKinds[r.rng.IntN(len(inboxOpKinds))])
		if i > 0 && r.rng.IntN(3) > 0 && ops[i].field != "" && ops[0].field != "" && ops[i].id != ops[0].id {
			for ops[i].id != ops[0].id { // most of the time over the same item
				ops[i] = r.op(ops[i].name)
			}
		}
		quiet = quiet && (ops[i].name == "sweep" || ops[i].field != "" && ops[i].field != "done")
		r.ran[ops[i].name]++
	}
	before := map[string]InboxItem{}
	for _, id := range r.ids {
		if it := r.locked(id, func(b *inboxBook, it *InboxItem) bool { return !b.inDoubt(id) }); it != nil {
			before[id] = r.memory(id)
		}
	}
	r.st.mu.Lock()
	r.st.quiet, r.st.calls = quiet, map[string][]inboxRowCall{}
	r.st.parked, r.st.release = make(chan struct{}), make(chan struct{})
	r.st.park = 1 + r.rng.IntN(3)
	if r.rng.IntN(2) == 0 {
		r.st.park = -r.st.park
	}
	r.st.mu.Unlock()
	finished := make([]chan struct{}, len(ops))
	for i, o := range ops {
		if o.name == "merge" || o.name == "unmerge" { // keeps the Inbox locked while it writes: never held there
			r.st.mu.Lock()
			r.st.park = 0
			r.st.mu.Unlock()
		}
		request, cancel := context.WithCancel(r.t.Context())
		defer cancel()
		ctx := inboxOpCtx{Context: context.WithValue(request, inboxOpKey{}, o), once: &sync.Once{}, entered: make(chan struct{})}
		if r.rng.IntN(12) == 0 {
			ctx.gone = cancel
			r.ended++
		}
		finished[i] = make(chan struct{})
		go func() {
			defer close(finished[i])
			o.ok = o.run(ctx)
		}()
		ready, wait := ctx.entered, 100*time.Millisecond // it may need something the held one has
		if i == 0 {
			ready = r.st.parked
		}
		ordered := i == 0 || o.field != "" // outcomes goes by the order these made their changes in
		if ordered {
			wait = 30 * time.Second
		}
		select {
		case <-ready:
		case <-finished[i]:
		case <-time.After(wait):
			if ordered {
				r.t.Fatalf("%s could not make its change while %s was being written", o.name, ops[0].name)
			}
		}
	}
	r.st.mu.Lock()
	r.st.park = 0
	r.st.mu.Unlock()
	close(r.st.release)
	for i, done := range finished {
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			r.t.Fatalf("%s never returned", ops[i].name)
		}
	}
	r.Service.inbox.titling.Wait()
	did := make([]string, len(ops))
	for i, o := range ops {
		did[i] = fmt.Sprintf("%s %s=%s of %s: %t", o.name, o.field, o.value, o.id, o.ok)
	}
	r.trace = append(r.trace, strings.Join(did, ", "))
	r.outcomes(ops, before)
}

// outcomes checks that each field holds what the last successful request for it set, and nothing a failed one did.
func (r *inboxInterleaving) outcomes(ops []*inboxOp, before map[string]InboxItem) {
	busy := slices.ContainsFunc(ops, func(o *inboxOp) bool {
		return slices.Contains([]string{"merge", "unmerge", "collect", "conflict"}, o.name) || strings.HasPrefix(o.name, "bulk")
	})
	for _, id := range r.ids {
		it := r.memory(id)
		if merged := func(o *inboxOp) bool { return o.name == "merge" || o.name == "unmerge" }; it.MergedInto != "" || slices.ContainsFunc(ops, merged) {
			r.apart[[2]string{id, it.Last}] = true
		}
		if _, known := before[id]; !known {
			continue // storage had not said what it holds of the item
		}
		for _, field := range []string{"parent", "folder", "recap", "done"} {
			was := before[id]
			if field == "done" && (busy || was.MergedInto != "" || was.DoneBy == DoneByRouted) {
				continue // more than the filings moves it
			}
			asked := slices.DeleteFunc(slices.Clone(ops), func(o *inboxOp) bool { return o.id != id || o.field != field })
			if field == "parent" { // a move is made in its turn to be saved, which goes by the order the rows were stored in
				slices.SortStableFunc(asked, func(a, b *inboxOp) int { return r.st.turn(a) - r.st.turn(b) })
			}
			allowed := []string{inboxField(&was, field)}
			for _, o := range asked {
				switch {
				case o.ok:
					allowed = []string{o.value}
					if field == "parent" && r.st.turn(o) < 0 {
						r.st.fail("%s of %s: %q succeeded and was never stored", field, id, o.value)
					}
				case r.st.unsettled(o):
					allowed = append(allowed, o.value)
				}
			}
			if got := inboxField(&it, field); !slices.Contains(allowed, got) {
				r.st.fail("%s of %s is %q, want one of %q", field, id, got, allowed)
			}
		}
		for _, o := range ops {
			if o.id == id && o.field == "delivered" && o.ok && !busy && it.ExternalRoute != nil && !hardRuleOpDelivered(it.ExternalRoute, o.value) {
				r.st.fail("%s lost delivery receipt %s", id, o.value)
			}
		}
	}
}

// check compares memory, PostgreSQL and a restart; settled says nothing may be waiting any more.
func (r *inboxInterleaving) check(settled bool) {
	ctx, b := context.Background(), &r.Service.inbox
	var restarted *Service
	if settled || r.n%7 == 0 {
		restarted = New(Options{Hub: newFakeHub().withMachine(), Store: func() Store { return r.store }, Logf: func(string, ...any) {}})
		if err := restarted.inboxReady(ctx); err != nil {
			r.t.Fatal(err)
		}
	}
	rows, receipts, pushed := map[string][]byte{}, map[string]bool{}, map[string]string{}
	err := r.store.Transaction(ctx, func(tx pgx.Tx) error {
		for query, each := range map[string]func(id string, data []byte){
			`SELECT id, convert_to(data::text, 'UTF8') FROM inbox_items`: func(id string, data []byte) { rows[id] = data },
			`SELECT id, convert_to(completed::text, 'UTF8') FROM assistant_external_inbox_events`: func(id string, data []byte) {
				receipts[id] = string(data) == "true"
			},
			`SELECT id, convert_to(body::text, 'UTF8') FROM assistant_feed WHERE kind = '` + feedRouted + `'`: func(id string, body []byte) {
				pushed[id] = string(body)
			},
		} {
			got, err := tx.Query(ctx, query)
			if err != nil {
				return err
			}
			var id string
			var data []byte
			if _, err := pgx.ForEachRow(got, []any{&id, &data}, func() error { each(id, slices.Clone(data)); return nil }); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		r.t.Fatal(err)
	}
	b.mu.Lock()
	unread := len(b.doubt) != 0
	for id, it := range b.items {
		l, mem := b.ledgers[it], itemState(it)
		if l == nil {
			if !sameRow(mem, rows[id]) {
				r.st.fail("%s differs from its row with nothing waiting:\nmemory %s\nPG     %s", id, mem, rows[id])
			}
		} else {
			if !b.inDoubt(id) && !sameRow(l.row, rows[id]) && l.known {
				r.st.fail("%s: the ledger's row is not PostgreSQL's:\nledger %s\nPG     %s", id, l.row, rows[id])
			}
			l.step(l.open, mem)
			if built, _ := json.Marshal(l.with(everyChange)); !sameRow(built, mem) {
				r.st.fail("%s is not its row and what waits:\nmemory %s\nbuilt  %s", id, mem, built)
			}
			if settled {
				r.st.fail("%s still has a ledger after a clean save: %d changes, unread %t", id, len(l.changes), b.inDoubt(id))
			}
		}
		if restarted != nil && l == nil {
			var again InboxItem
			_ = json.Unmarshal(mem, &again)
			b.stored(&again)
			if next := restarted.inbox.items[id]; next == nil || !sameRow(itemState(next), itemState(&again)) {
				r.st.fail("a restart loads another %s", id)
			}
		}
	}
	for id := range rows {
		if b.items[id] == nil && !unread {
			r.st.fail("PostgreSQL has %s, memory does not", id)
		}
	}
	b.mu.Unlock()
	r.st.mu.Lock()
	defer r.st.mu.Unlock()
	for id, body := range pushed {
		if !r.st.feeds[id] && !r.st.owned[id] {
			r.st.bad = append(r.st.bad, "update "+id+" went out without its projection: "+body)
		}
	}
	for id := range r.st.feeds {
		if _, there := pushed[id]; !there {
			r.st.bad = append(r.st.bad, "update "+id+" of a stored projection is missing")
		}
	}
	has := map[[2]string]bool{}
	number := func(cursor string) int { n, _ := strconv.Atoi(strings.TrimPrefix(cursor, "k")); return n }
	for key, at := range r.st.events {
		done, stored := receipts[key]
		if !stored || strings.HasPrefix(key, "legacy") {
			continue
		}
		has[at] = true
		var row InboxItem
		if json.Unmarshal(rows[at[0]], &row) != nil || number(row.Last) < number(at[1]) {
			r.st.bad = append(r.st.bad, fmt.Sprintf("receipt %s of %s at %s was stored without its row (%s)", key, at[0], at[1], row.Last))
		}
		if settled && !done {
			r.st.bad = append(r.st.bad, fmt.Sprintf("receipt %s of %s never completed", key, at[0]))
		}
	}
	for _, id := range r.ids {
		var row InboxItem
		if json.Unmarshal(rows[id], &row) == nil && row.MergedInto != "" {
			r.apart[[2]string{id, row.Last}] = true
		}
		if row.ID == "" || !has[[2]string{id, row.Last}] && !r.apart[[2]string{id, row.Last}] {
			r.st.bad = append(r.st.bad, fmt.Sprintf("%s was stored at %s without its receipt: %s", id, row.Last, rows[id]))
		}
	}
}

func (r *inboxInterleaving) failed(seed uint64, round int) {
	r.st.mu.Lock()
	defer r.st.mu.Unlock()
	if len(r.st.bad) != 0 {
		r.t.Fatalf("seed %d, round %d:\n%s\nafter\n%s", seed, round, strings.Join(r.st.bad, "\n"), strings.Join(r.trace[max(0, len(r.trace)-6):], "\n"))
	}
}

// settle has the database back: whatever waits is stored by one clean save, the owner answers the open questions, and
// the deliveries that were owed go out.
func (r *inboxInterleaving) settle() {
	b := &r.Service.inbox
	for range 6 {
		b.mu.Lock()
		var all []*InboxItem
		for _, it := range b.items {
			if it.Suggestion != nil {
				it.Suggestion = nil
				b.touched(it.ID)
			}
			all = append(all, it)
		}
		b.mu.Unlock()
		if failed := r.Service.saveInbox(r.t.Context(), all); len(failed) != 0 {
			r.t.Fatalf("clean save: %v", failed)
		}
		r.at = r.at.Add(48 * time.Hour)
		if err := r.Service.sweepExternalInbox(r.t.Context(), r.at); err != nil {
			r.trace = append(r.trace, "sweep: "+err.Error())
		}
	}
}

// PERSONA_INBOX_INTERLEAVINGS="first-last" runs other seeds than the fixed ones.
func TestPhase2InboxInterleavingsPG(t *testing.T) {
	first, last, rounds := uint64(1), uint64(8), 200
	if v := os.Getenv("PERSONA_INBOX_INTERLEAVINGS"); v != "" {
		if _, err := fmt.Sscanf(v, "%d-%d", &first, &last); err != nil {
			t.Fatal(err)
		}
	}
	for seed := first; seed <= last; seed++ {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			f.Service.logf = func(string, ...any) {}
			f.Service.inbox.handing.Lock() // no conversation starts
			r := &inboxInterleaving{externalRoutingFixture: f, t: t, rng: rand.New(rand.NewPCG(seed, 1)), ran: map[string]int{}, apart: map[[2]string]bool{}}
			r.st = &inboxFaults{Store: f.store, rng: rand.New(rand.NewPCG(seed, 2)), calls: map[string][]inboxRowCall{}, events: map[string][2]string{}, feeds: map[string]bool{}, owned: map[string]bool{}, injected: map[string]int{}}
			r.target = f.todo(t, "todo_interleaving", "")
			f.bind(t, externalPushRef(), r.target, externalRealtime())
			f.Service.setStore(func() Store { return r.st })
			f.Service.inbox.externalTriage = func(_ context.Context, in externalTriageInput) ([]externalVerdict, error) {
				out := make([]externalVerdict, len(in.Summaries))
				for i, summary := range in.Summaries {
					if out[i] = (externalVerdict{Disposition: "new"}); !strings.Contains(fmt.Sprint(summary), "ask update") {
						out[i] = externalVerdict{Disposition: "fyi", FYI: []externalTarget{r.target}}
					}
				}
				return out, nil
			}
			var things []connector.InboxThing
			for i := range 5 {
				things = append(things, r.thing(i))
				r.ids = append(r.ids, connectorInboxItemID("push", things[i].Thread, things[i].Last))
			}
			r.at = f.collect(t, w.InboxSource{ID: "push", Things: things})
			for _, id := range r.ids {
				it := r.locked(id, func(_ *inboxBook, it *InboxItem) bool {
					it.ExternalRoute = &w.InboxExternalRoute{RuleID: "rule", EventID: "e0", Cursor: it.Last}
					return true
				})
				if it == nil || len(f.Service.saveInbox(t.Context(), []*InboxItem{it})) != 0 {
					t.Fatalf("seed item %s", id)
				}
			}
			for i := range rounds {
				r.st.mu.Lock()
				r.st.on = true
				r.st.mu.Unlock()
				r.round()
				r.st.mu.Lock()
				r.st.on = false
				r.st.mu.Unlock()
				r.check(false)
				if i%10 == 9 || i == rounds-1 {
					r.settle()
					r.check(true)
				}
				r.failed(seed, i)
			}
			t.Logf("%d rounds, %d updates, %d receipts; ran %v; failures %v, %d requests gone before their row was encoded",
				rounds, len(r.st.feeds), len(r.st.events), r.ran, r.st.injected, r.ended)
		})
	}
}

func TestInboxLostAnswerBelongsToOneRequest(t *testing.T) {
	a := &inboxOp{id: "item", field: "done", value: "true"}
	b := *a
	now := time.Now()
	row := &InboxItem{ID: a.id, DoneAt: &now}
	st := &inboxFaults{calls: map[string][]inboxRowCall{a.id: {
		{request: a, row: row, stored: true, failed: true},
		{request: a, failed: true},
		{request: &b, row: row, failed: true},
	}}}
	if !st.unsettled(a) {
		t.Error("request with a lost commit and unreadable row needs reconciliation")
	}
	if st.unsettled(&b) {
		t.Error("second request inherited the first lost answer")
	}
	st.calls[a.id] = append(st.calls[a.id], inboxRowCall{request: a})
	if st.unsettled(a) {
		t.Error("a successful read did not settle the first request")
	}
}
