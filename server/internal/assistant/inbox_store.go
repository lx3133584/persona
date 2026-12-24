package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/rpc"
)

type receiptConflictRecord struct {
	wholeRow bool
	keys     map[string]bool
	eventIDs map[assistantwire.ExternalEventID]bool
}

func (r *receiptConflictRecord) add(conflict *externalsourcestore.ExternalReceiptConflictError, inboxID string) {
	if len(conflict.Conflicts) == 0 {
		r.wholeRow = true
		return
	}
	matched := false
	for _, c := range conflict.Conflicts {
		if c.InboxID != inboxID {
			continue
		}
		matched = true
		if c.EventKey == "" {
			r.wholeRow = true
			continue
		}
		if r.keys == nil {
			r.keys = map[string]bool{}
		}
		r.keys[c.EventKey] = true
		if c.EventID != "" {
			if r.eventIDs == nil {
				r.eventIDs = map[assistantwire.ExternalEventID]bool{}
			}
			r.eventIDs[c.EventID] = true
		}
	}
	if !matched && slices.Contains(conflict.InboxIDs, inboxID) {
		r.wholeRow = true
	}
}

type receiptConflictTracker struct {
	inner     externalInboxStore
	conflicts map[string]*receiptConflictRecord
}

func (t *receiptConflictTracker) SaveExternalInboxItems(ctx context.Context, rows []db.InboxRow, events []assistantwire.ExternalInboxEvent, now time.Time) error {
	err := t.inner.SaveExternalInboxItems(ctx, rows, events, now)
	var conflict *externalsourcestore.ExternalReceiptConflictError
	if errors.As(err, &conflict) {
		if t.conflicts == nil {
			t.conflicts = map[string]*receiptConflictRecord{}
		}
		seen := map[string]bool{}
		for _, c := range conflict.Conflicts {
			if c.InboxID != "" {
				seen[c.InboxID] = true
			}
		}
		for _, id := range conflict.InboxIDs {
			if id != "" {
				seen[id] = true
			}
		}
		for id := range seen {
			rec := t.conflicts[id]
			if rec == nil {
				rec = &receiptConflictRecord{}
				t.conflicts[id] = rec
			}
			rec.add(conflict, id)
		}
	} else if len(rows) == 1 && t.conflicts != nil {
		// Single-row retry either succeeded or failed for a non-conflict DB reason;
		// never drop unconflicted events on a transient DB error.
		delete(t.conflicts, rows[0].ID)
	}
	return err
}

// inboxStore is the database's inbox (table inbox_items); a store without it keeps the inbox in memory. It keeps the
// done items for inboxKeepHistory (GET /api/v1/inbox/done pages them); the manager holds the open ones and those done
// within inboxForget.
type inboxStore interface {
	PutInboxItem(ctx context.Context, id string, data []byte, updatedAt time.Time, doneAt *time.Time) error
	// InboxItems hands each open item, and each one done since doneSince, to each (raw is valid only during the call).
	InboxItems(ctx context.Context, doneSince time.Time, each func(raw []byte) error) error
	// StoredInboxSources names every source retained, including completed items older than InboxItems holds.
	StoredInboxSources(ctx context.Context) ([]string, error)
	StoredInboxSourceLabels(ctx context.Context) ([]db.InboxSourceLabel, error)
	DoneInboxItems(ctx context.Context, q db.InboxDoneQuery) ([]db.InboxRow, error)
	DoneInboxDays(ctx context.Context, zone string, connectors bool) ([]db.InboxDay, error)
	DoneInboxItemsByID(ctx context.Context, ids []string) ([][]byte, error)
	PurgeInboxItems(ctx context.Context, doneBefore time.Time) (int64, error)
	DeleteInboxSource(ctx context.Context, source string, ids []string) ([]string, error)
}

func (s *Service) inboxDB() inboxStore {
	st, _ := s.store().(inboxStore)
	return st
}

// errInboxUnavailable: what the inbox keeps could not be read (CodeInboxUnavailable).
var errInboxUnavailable = &rpc.Error{Code: assistantwire.CodeInboxUnavailable, Message: "收件箱暂时读不到存着的内容，稍后再试"}

// inboxReady loads what the inbox keeps (its items and mutes) the first time anything needs it. A load that failed
// (the database did not answer) is errInboxUnavailable and is tried again the next time: until one goes through
// nothing is taken or written, so the items and mutes stored are not overwritten with what memory has.
func (s *Service) inboxReady(ctx context.Context) error {
	b := &s.inbox
	b.init()
	if b.loaded.Load() {
		s.recoverInbox(ctx)
		return nil
	}
	b.loadMu.Lock()
	defer b.loadMu.Unlock()
	if b.loaded.Load() {
		return nil
	}
	if !s.loadInbox(ctx) {
		return errInboxUnavailable
	}
	b.loaded.Store(true)
	s.tellInboxNeedsYou() // the hub was told none while it was unread
	return nil
}

// inboxItemIsGroup reports whether the referenced item is from a group chat, including older Lark items.
func (s *Service) inboxItemIsGroup(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	if err := s.inboxReady(ctx); err != nil {
		return false, err
	}
	b := &s.inbox
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.isGroupLocked(id), nil
}

// inboxUp is inboxReady for a route: false when it answered 503 inbox_unavailable.
func (s *Service) inboxUp(w http.ResponseWriter, r *http.Request) bool {
	if err := s.inboxReady(r.Context()); err != nil {
		apierr.WriteCode(w, http.StatusServiceUnavailable, assistantwire.CodeInboxUnavailable, err)
		return false
	}
	return true
}

// loadInbox reads the items still remembered and the mutes; false when the database could not be read.
func (s *Service) loadInbox(ctx context.Context) bool {
	b := &s.inbox
	if !s.loadInboxMutes(ctx) || !s.loadInboxPolicies(ctx) || !s.loadInboxFolders(ctx) || !s.loadMailBaselines(ctx) {
		return false
	}
	st := s.inboxDB()
	if st == nil {
		return true
	}
	now := time.Now()
	s.purgeInboxHistory(ctx, st, now)
	// Each row is decoded straight from the driver's buffer (json.Unmarshal copies every string and json.RawMessage it
	// keeps), so the rows' bytes are never all held besides the items; nothing is taken in until the read has ended.
	var loaded []*InboxItem
	err := st.InboxItems(ctx, now.Add(-inboxForget), func(raw []byte) error {
		var it InboxItem
		if json.Unmarshal(raw, &it) == nil && it.ID != "" {
			it.inStore = sumOf(raw, false)
			loaded = append(loaded, &it)
		}
		return nil
	})
	if err != nil {
		s.logf("inbox: load: %v", err)
		return false
	}
	cfg := s.inboxConfig(ctx)
	b.knowExtensions(cfg.Extensions)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.larkAccount = cfg.LarkAccount
	for _, it := range loaded {
		if _, have := b.items[it.ID]; have {
			continue // newer in memory than in the database
		}
		b.stored(it)
		b.publishItem(it.ID, it)
	}
	return true
}

// stored brings an item read from the database up to what the inbox holds now, under b.mu: the Lark account the apps
// pass for it, and what rows from before arrivals and chains lack.
func (b *inboxBook) stored(it *InboxItem) {
	b.larkRequestAccount(it)
	// Normalize historical reservations in memory only. No startup writes, stops or work.
	if a := it.Agent; !it.open() && a != nil && (a.State == AgentRunning || a.State == AgentQueued || it.Handling != nil && (it.Handling.State == HandlingLooking || it.Handling.State == HandlingAgent)) {
		it.retireTurn(false)
	}
	for _, a := range it.SuggestionAttempts {
		if a != nil && a.Status == suggestionSending {
			// No process-local sender survived loading this row. The original identity stays reserved, but its
			// delivery must be checked in the source rather than retried under a new caller UUID.
			a.Status, a.Retryable, a.active = suggestionUnknown, false, false
		}
	}
	if it.ArrivedOf == "" { // stored before arrivals were stamped
		it.ArrivedOf, it.ArrivedAt = it.Last, it.UpdatedAt
	}
	if len(it.Chain) == 0 { // stored before chains: received and triaged, from its fields
		it.Chain = synthesizedChain(b.userLang(), it)
		it.ChainSeq = len(it.Chain)
	}
	// Loading a previously linked item is not a new message. Resume the process-local signal cursor at the
	// stored snapshot; new batches collected after loading still change Last and reach the supervisor.
	if a := it.Agent; a != nil && a.TodoID != "" {
		_, a.signaled = receivedSince(it, 0, false)
		a.signaledOf = it.Last
	}
}

// purgeInboxHistory deletes the items done more than inboxKeepHistory ago: at load, then from the rounds at most every
// inboxPurgeEvery. One that fails is only logged; the next one deletes them.
func (s *Service) purgeInboxHistory(ctx context.Context, st inboxStore, now time.Time) {
	b := &s.inbox
	b.mu.Lock()
	due := now.Sub(b.purgedAt) >= inboxPurgeEvery
	if due {
		b.purgedAt = now
	}
	b.mu.Unlock()
	if !due {
		return
	}
	if _, err := st.PurgeInboxItems(ctx, now.Add(-inboxKeepHistory)); err != nil {
		s.logf("inbox: purge the done items past %s: %v", inboxKeepHistory, err)
	}
}

// inboxRowReader reads rows back after a failed save, by id; an id without a row has none.
type inboxRowReader interface {
	InboxItemsByID(ctx context.Context, ids []string) (map[string][]byte, error)
}

var _ inboxRowReader = (*db.DB)(nil)

// inboxReadBack bounds reading rows back: saves wait meanwhile.
const inboxReadBack = 3 * time.Second

// readInboxRows reads what storage holds of ids now, false when it did not say.
func (s *Service) readInboxRows(ctx context.Context, ids []string) (map[string][]byte, bool) {
	st, ok := s.store().(inboxRowReader)
	if !ok || len(ids) == 0 {
		return nil, false
	}
	// The request may have ended (that is why its write failed); what became of the row still matters.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), inboxReadBack)
	defer cancel()
	rows, err := st.InboxItemsByID(ctx, ids)
	if err != nil {
		s.logf("inbox: read back %d items after a failed save: %v", len(ids), err)
	}
	return rows, err == nil
}

// confirmInbox asks again for the rows a failed save could not read back, and gives the items what they hold. It says
// whether storage answered for any. Under b.saving.
func (s *Service) confirmInbox(ctx context.Context) bool {
	b := &s.inbox
	ids := b.unread()
	rows, ok := s.readInboxRows(ctx, ids)
	if !ok {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, id := range ids {
		b.confirm(id, rows[id])
	}
	return true
}

// recoverInbox has whoever reads the Inbox, or connects, ask again too: an item in doubt must not stay hidden, or as
// last known, until something is saved or collected. A save under way asks by itself.
func (s *Service) recoverInbox(ctx context.Context) {
	b := &s.inbox
	if len(b.unread()) == 0 || !b.saving.TryLock() {
		return
	}
	confirmed := s.confirmInbox(ctx)
	b.saving.Unlock()
	if confirmed {
		s.inboxChanged(ctx, nil)
		s.tellCards()
	}
}

// unread are the ids of the items in doubt.
func (b *inboxBook) unread() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Collect(maps.Keys(b.doubt))
}

// inboxSave is one submission of Inbox changes to storage.
type inboxSave struct {
	items  []*InboxItem  // the rows to write and announce
	silent []*InboxItem  // written, not announced
	undo   []*inboxWrite // the changes it answers for: taken back when they cannot be stored
	what   string        // names them in the log
	// edit changes items under both locks, right before the rows are taken: no other save can store the change. It
	// says what to write; private keeps b.mu until that write is decided, so nothing sees the change before.
	edit    func() ([]*InboxItem, []*inboxWrite)
	private bool
	stage   func(*InboxItem) *InboxItem   // the row is a detached one (postToInbox)
	project func(row *InboxItem)          // changes the row alone: memory takes the change once it is stored
	filing  func(*InboxItem) *inboxFiling // the filing whose own save this is
	done    func(failed map[string]bool, rows map[string][]byte)
	// write stores the one row in a transaction of its own, nil when edit changed nothing.
	write  func(*db.InboxRow) error
	replay bool
}

// saveInbox persists changed items and tells the hub (it tells the extensions and the apps). It returns the ids whose
// rows could not be written. Their changes stay in memory and wait for the items' next save: for a change whose effect
// already left Persona. One that can be taken back is a write (saveWrites).
func (s *Service) saveInbox(ctx context.Context, changed []*InboxItem) map[string]bool {
	return s.commitInbox(ctx, inboxSave{items: changed})
}

// inboxSavedRow is one item's row on its way to storage.
type inboxSavedRow struct {
	it      *InboxItem // the live item the row is of; a new post's candidate
	row     db.InboxRow
	carried []*inboxChange
	events  []assistantwire.ExternalInboxEvent
	cursor  string
	closed  bool // the row takes no reply from a card
}

// commitInbox is the only way an Inbox change reaches storage. Under b.saving it takes the rows (b.mu), writes them,
// and then either settles in each item's ledger what its row carried or rebuilds the item from what storage holds
// (inbox_rollback.go), before the next save may start. Every change passes here, so this is also where GET
// /api/v1/inbox forgets the changed items' kept bytes (inbox_list_memo.go): first, before waiting for another save, so
// a GET meanwhile lists what memory holds; as the rows are taken; and once the outcome is in.
func (s *Service) commitInbox(ctx context.Context, c inboxSave) map[string]bool {
	b := &s.inbox
	source, post := ctx.Value(inboxPostConversation{}).([2]string)
	changed, visible := append(slices.Clip(c.items), c.silent...), len(c.items)
	if c.edit == nil && len(changed) == 0 {
		return nil
	}
	b.mu.Lock()
	b.forgetListed(changed)
	b.mu.Unlock()
	if !b.loaded.Load() { // not read yet: what is stored stays as it is (inboxReady)
		s.logf("inbox: %d changed items not saved: what is stored was not read", len(changed))
		return nil
	}
	defer s.tellCards()
	var told []assistantwire.InboxChangedItem
	b.saving.Lock()
	unread := b.unread()
	s.confirmInbox(ctx)
	var st inboxStore
	if c.write == nil {
		st = s.inboxDB()
	}
	routing, _ := st.(externalInboxStore)
	decisions := map[*InboxItem]<-chan struct{}{}
	b.mu.Lock()
	if c.edit != nil {
		changed, c.undo = c.edit()
		visible = len(changed)
	}
	b.forgetListed(changed)
	rows := make([]db.InboxRow, 0, len(changed))
	saved := map[string]*inboxSavedRow{}
	failed := map[string]bool{}
	journaled := map[string][]assistantwire.ExternalInboxEvent{}
	now := time.Now()
	for i, it := range changed {
		if b.items[it.ID] != it && !(post && c.stage != nil) {
			// A forgotten or replaced row is not written; only a typed post stages a detached candidate.
			if slices.Contains(unread, it.ID) && !b.inDoubt(it.ID) {
				failed[it.ID] = true // storage had the item after all, and its row took this one's place (confirm)
			}
			continue
		}
		it.arrived(now)
		row, x := b.inboxSaveRow(&c, it, now)
		if done := b.closing.Decision(it); done != nil && row.DoneAt == it.DoneAt && row.MergedInto == it.MergedInto {
			decisions[it] = done // also of a row refused below: who waits for the closure must hear that it failed
		}
		// Never encode a cursor whose collection is still being evaluated, or whose
		// receipts this write cannot commit. In particular, a staged post can have
		// copied a different live row; check both the input and the staged row.
		journal := routing != nil && !post && !c.private && i < visible
		if b.inDoubt(row.ID) {
			failed[it.ID] = true // what storage holds is not known: this row must not overwrite it
			continue
		}
		if it.externalChecking || row.externalChecking || !journal && (len(it.externalMoves) != 0 || len(row.externalMoves) != 0) {
			failed[it.ID] = true
			continue
		}
		if journal && len(it.externalMoves) != 0 {
			x.events, x.cursor = slices.Clone(it.externalMoves), row.Last
			journaled[it.ID] = x.events
		}
		rows = append(rows, x.row)
		saved[it.ID] = x
		if i < min(visible, 50) { // a first round's hundreds: the plugin reads the inbox if it wants them all
			told = append(told, assistantwire.InboxChangedItem{ID: it.ID, Source: it.Source, Kind: it.Kind, Title: it.Title})
		}
	}
	if len(rows) == 0 && len(failed) == 0 && c.write == nil {
		b.mu.Unlock()
		b.saving.Unlock()
		return nil
	}
	if !c.private {
		b.mu.Unlock()
	}
	var blocked *externalsourcestore.ExternalProjectionBlockedError
	switch {
	case c.private:
		// One bounded write, all rows or none.
		if len(failed) == 0 && st != nil && len(rows) != 0 {
			writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			failed = inboxreconcile.PutRows(writeCtx, st, nil, [2]string{}, false, s.logf, rowsBefore(c.undo), rows, nil, now)
			cancel()
		}
		if len(failed) != 0 {
			failed = idsOf(changed)
		}
	case c.write != nil:
		// The external projection adds its row, if it changes one, to a transaction of its own.
		var row *db.InboxRow
		if len(rows) != 0 {
			row = &rows[0]
		}
		if len(failed) != 0 {
			break
		}
		if err := c.write(row); err != nil {
			failed = idsOf(changed)
			if errors.As(err, &blocked) {
				failed[blocked.InboxID] = true // whether the projection changed it or not
			}
		}
	case st != nil && len(rows) != 0:
		conflicts := &receiptConflictTracker{inner: routing}
		for id := range inboxreconcile.PutRows(ctx, st, conflicts, source, post, s.logf, nil, rows, journaled, now) {
			failed[id] = true
		}
		for _, it := range changed {
			if rec := conflicts.conflicts[it.ID]; failed[it.ID] && rec != nil && s.retryInboxReceiptConflict(ctx, st, routing, &c, it, saved[it.ID], rec, now) {
				delete(failed, it.ID)
			}
		}
	}
	// What a failed write left is storage's to say: its answer may have been lost after the commit. A store that cannot
	// be asked is taken at its word.
	_, asks := s.store().(inboxRowReader)
	held, read := s.readInboxRows(ctx, slices.Collect(maps.Keys(failed)))
	for id := range failed {
		x := saved[id]
		if f := x.filing(&c); read && x != nil && bytes.Equal(held[id], x.row.Data) && (f == nil || !f.overtaken) &&
			(len(x.events) == 0 || routing.SaveExternalInboxItems(ctx, []db.InboxRow{x.row}, x.events, now) == nil) {
			delete(failed, id)
		}
	}
	if !c.private {
		b.mu.Lock()
	}
	if read {
		for id := range failed {
			b.confirm(id, held[id]) // refused above for the doubt about it, which this answer ends
		}
	}
	if blocked != nil {
		if it := b.items[blocked.InboxID]; it != nil {
			if read {
				b.ledger(it, itemState(it)).known = true // another manager changed the row: memory follows it
			}
			if len(changed) == 0 {
				changed, visible = []*InboxItem{it}, 1
			}
		}
	}
	raws := map[string][]byte{}
	for _, it := range changed {
		x := saved[it.ID]
		live := it
		if x != nil {
			live = x.it
		}
		ws := writesOf(c.undo, it)
		if x != nil && !failed[it.ID] {
			b.cards.follow(x.row.ID, x.closed)
		}
		switch {
		case b.items[live.ID] != live && !post:
			delete(b.ledgers, live)
			continue
		case !failed[it.ID] && x != nil:
			raws[it.ID] = x.row.Data
			if l := b.rowStored(live, x.row.Data, x.carried, c.filingOf(it)); c.project != nil {
				b.rebuild(live, l) // the stored row, and what came since it was taken
			}
			for _, e := range x.events {
				it.externalMoves = slices.DeleteFunc(it.externalMoves, func(m assistantwire.ExternalInboxEvent) bool { return m.Key == e.Key })
			}
		case b.items[live.ID] != live:
			if x != nil && failed[it.ID] && asks && !read {
				b.leaveInDoubt(it, x.row.Data) // a new post never in the Book, which storage may hold all the same
			}
		case failed[it.ID]:
			if len(ws) != 0 && !slices.ContainsFunc(ws, func(w *inboxWrite) bool {
				return b.ledgers[live].waits(w) || w.filing != nil && w.filing.overtaken
			}) {
				delete(failed, it.ID) // another save stored it already
			} else if len(ws) != 0 {
				s.logf("inbox: %s: %s could not be saved; it is undone", it.ID, c.what)
			}
			var tried []byte
			if x != nil && asks {
				tried = x.row.Data
			}
			b.takeBack(live, ws, held[it.ID], read, tried)
		}
		if !failed[it.ID] {
			for _, w := range ws {
				if w.paced != nil {
					w.paced()
				}
			}
		}
	}
	if c.done != nil {
		c.done(failed, raws)
	}
	b.forgetListed(changed)
	plans, released := b.closing.Commit(decisions, failed, &b.hardBrakes, func(it *InboxItem) (string, bool, bool, *time.Time) {
		return it.ID, b.filingWaits(it), b.items[it.ID] == it && !it.open(), it.DoneAt
	}, func(id string) bool { return b.items[id] == nil || b.items[id].open() })
	b.mu.Unlock()
	b.saving.Unlock()
	if len(plans) > 0 {
		go executeInboxHardBrakes(context.WithoutCancel(ctx), s, plans)
	}
	if released && !c.replay && !recoveryPass(ctx) {
		// A queue pass is global. Never propagate a request's guarded writer
		// (possibly a failed successor filing) into unrelated delivery receipts.
		s.handInbox(context.Background())
	}
	// What was not stored is not announced: the apps would otherwise drop items the database still holds open.
	told = slices.DeleteFunc(told, func(i assistantwire.InboxChangedItem) bool { return failed[i.ID] })
	if visible > 0 {
		s.inboxChanged(ctx, told)
	}
	if len(journaled) > 0 && !c.replay && !recoveryPass(ctx) { // as above: the worker sends every receipt that is due
		s.wakeExternalInbox()
	}
	if len(failed) == 0 {
		return nil
	}
	return failed
}

func (x *inboxSavedRow) filing(c *inboxSave) *inboxFiling {
	if x == nil {
		return nil
	}
	return c.filingOf(x.it)
}

func (c *inboxSave) filingOf(it *InboxItem) *inboxFiling {
	if c.filing == nil {
		return nil
	}
	return c.filing(it)
}

func writesOf(ws []*inboxWrite, it *InboxItem) []*inboxWrite {
	return slices.DeleteFunc(slices.Clone(ws), func(w *inboxWrite) bool { return w.it != it })
}

func idsOf(items []*InboxItem) map[string]bool {
	ids := make(map[string]bool, len(items))
	for _, it := range items {
		ids[it.ID] = true
	}
	return ids
}

// rowsBefore are the rows as they were before the writes, for a store that has no transaction to roll back.
func rowsBefore(ws []*inboxWrite) []db.InboxRow {
	out := make([]db.InboxRow, 0, len(ws))
	for _, w := range ws {
		var it InboxItem
		if json.Unmarshal(w.prev, &it) == nil {
			out = append(out, db.InboxRow{ID: it.ID, Data: w.prev, UpdatedAt: it.UpdatedAt, DoneAt: it.DoneAt})
		}
	}
	return out
}

// inboxSaveRow is the row c writes for it, and what it carries. Under b.mu.
func (b *inboxBook) inboxSaveRow(c *inboxSave, it *InboxItem, now time.Time) (*InboxItem, *inboxSavedRow) {
	x := &inboxSavedRow{it: it}
	var row *InboxItem
	switch f := c.filingOf(it); {
	case c.stage != nil:
		row = c.stage(it)
		row.arrived(now) // the staged post, never the previously committed row
		if live := b.items[row.ID]; live != nil {
			x.it = live
			x.carried = slices.Clone(b.catchUp(live).changes) // the post is written over all of them, and opens the row again
		}
	case c.project != nil:
		base, carried := b.encode(it, nil)
		copy := *base
		copy.Chain = slices.Clone(copy.Chain)
		c.project(&copy)
		row, x.carried = &copy, carried
	case f != nil:
		row, x.carried = b.encode(it, f)
		row = b.prepareClosing(f, row)
	default:
		row, x.carried = b.encode(it, nil)
	}
	if l := b.ledgers[x.it]; l != nil {
		l.seq = max(l.seq, row.ChainSeq)
	}
	raw, _ := json.Marshal(row)
	x.row, x.closed = db.InboxRow{ID: row.ID, Data: raw, UpdatedAt: row.UpdatedAt, DoneAt: row.DoneAt}, !row.open()
	return row, x
}

// retryInboxReceiptConflict writes a row again without the receipts another route owns, and without what the row
// claimed for them. The correction is a change like any other: it lies beneath the filings still waiting, and is taken
// back with the rest when the row cannot be stored. Caller holds b.saving, not b.mu.
func (s *Service) retryInboxReceiptConflict(ctx context.Context, st inboxStore, routing externalInboxStore, c *inboxSave, it *InboxItem,
	x *inboxSavedRow, rec *receiptConflictRecord, now time.Time) bool {
	b := &s.inbox
	sent := x.events
	remaining := slices.Clone(sent)
	for len(remaining) != 0 && !rec.wholeRow {
		// A receipt without an identified conflict may not be discarded. Every
		// attempt must drop at least one known conflicting key, bounding retries.
		count := len(remaining)
		remaining = slices.DeleteFunc(remaining, func(e assistantwire.ExternalInboxEvent) bool { return rec.keys[e.Key] })
		if len(remaining) == count {
			return false
		}
		b.mu.Lock()
		if b.items[it.ID] != it || it.externalChecking || it.Last != x.cursor ||
			slices.ContainsFunc(it.externalMoves, func(e assistantwire.ExternalInboxEvent) bool {
				return !slices.ContainsFunc(sent, func(old assistantwire.ExternalInboxEvent) bool { return e.Key == old.Key })
			}) {
			b.mu.Unlock()
			return false // a newer cursor arrived; its own save carries its receipts
		}
		if w := b.amend(it, func(row *InboxItem) { rec.trimInboxRow(row, remaining) }); w != nil {
			c.undo = append(c.undo, w)
		}
		_, next := b.inboxSaveRow(c, it, now)
		b.mu.Unlock()
		x.row, x.closed, x.carried, x.events = next.row, next.closed, next.carried, remaining

		var err error
		if len(remaining) == 0 {
			err = st.PutInboxItem(ctx, x.row.ID, x.row.Data, x.row.UpdatedAt, x.row.DoneAt)
		} else {
			err = routing.SaveExternalInboxItems(ctx, []db.InboxRow{x.row}, remaining, now)
		}
		if err == nil {
			x.events = sent // the row is stored and its receipts have an owner, this one or another
			return true
		}
		var conflict *externalsourcestore.ExternalReceiptConflictError
		if !errors.As(err, &conflict) {
			s.logf("inbox: save %s after external receipt conflict: %v", it.ID, err)
			return false
		}
		rec.add(conflict, it.ID)
	}
	return false
}

// trimInboxRow takes off the row what it claimed for the receipts it lost. It edits a detached candidate.
func (r *receiptConflictRecord) trimInboxRow(row *InboxItem, remaining []assistantwire.ExternalInboxEvent) {
	route := row.ExternalRoute
	routeForCursor := route != nil && (route.Cursor == "" || route.Cursor == row.Last)
	routeDelivered := routeForCursor && hardRuleRouteDelivered(route, route.EventID)
	routeConflicted := !routeDelivered && (routeForCursor && (route.EventID == "" || r.eventIDs[route.EventID]) || !routeForCursor && len(remaining) == 0)
	if routeConflicted {
		if routeForCursor && route.Active {
			copy := *route
			op := copy.HandoffOp
			copy.Active, copy.HandoffOp = false, ""
			row.ExternalRoute = &copy
			if op != "" {
				row.Handoffs = slices.DeleteFunc(slices.Clone(row.Handoffs), func(h InboxHandoff) bool { return h.Op == op && !h.PendingSuggestion })
			}
		}
		if row.DoneBy == DoneByRouted && currentSuggestion(row) == nil && !hardRuleRouteDelivered(route, "") {
			row.DoneAt, row.DoneBy = nil, ""
		}
		if row.ExternalRouteOf == row.Last {
			row.ExternalRouteOf = ""
		}
	}
	if row.ExternalEvalPending != "" && row.ExternalEvalPending == row.Last &&
		!slices.ContainsFunc(remaining, func(e assistantwire.ExternalInboxEvent) bool {
			return !e.WatchOnly && e.ManualTask == "" && e.Cursor == row.ExternalEvalPending
		}) {
		row.ExternalEvalPending = ""
	}
}

func sameInboxDoneAt(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func (s *Service) wakeExternalInbox() {
	select {
	case s.inbox.externalWake <- struct{}{}:
	default:
	}
}

// inboxChanged tells the hub what changed (EventInboxChanged): it tells the extensions and the apps.
func (s *Service) inboxChanged(ctx context.Context, items []assistantwire.InboxChangedItem) {
	if items == nil {
		items = []assistantwire.InboxChangedItem{}
	}
	s.hub.InboxChanged(ctx, assistantwire.InboxChanged{Items: items})
	s.tellInboxNeedsYou()
}

// inboxTeller is tellInboxNeedsYou's state, under inboxBook.needsYouMu: a teller runs (telling), and the inbox changed
// since it last counted (again). The teller reads s.hub through currentHub() (under s.hubMu), so a test can swap the
// hub while one runs (setHub); nothing else changes it after New.
type inboxTeller struct{ telling, again bool }

// tellInboxNeedsYou tells the hub how many open items are in "Needs you" (EventInboxNeedsYou), for the roster's
// inbox_needs_you: after every change (inboxChanged), once what is stored was first read (inboxReady), and after each
// handshake (BusHub.onHello). Nothing is told while the stored items are unread: the hub then shows no number.
//
// It never waits for the hub: one teller at a time counts and tells on its own goroutine, and a change that comes
// while it does is counted and told by it afterwards. So a save's tail is not held up by a connection that stalls,
// the counts reach the hub in the order they were counted, and the last one told is of the inbox as it is.
func (s *Service) tellInboxNeedsYou() {
	b := &s.inbox
	if !b.loaded.Load() {
		return
	}
	b.needsYouMu.Lock()
	if b.needsYou.telling {
		b.needsYou.again = true
		b.needsYouMu.Unlock()
		return
	}
	b.needsYou.telling = true
	b.needsYouMu.Unlock()
	hub := s.currentHub()
	go func() {
		for {
			n, unread, handoffs := 0, 0, false
			b.mu.Lock()
			cutoff := time.Now().Add(-inboxKeepDone)
			duplicates := b.larkDuplicates(cutoff, b.listedDoneCut(cutoff, true), true)
			for _, it := range b.items {
				if duplicates.hidden[it.ID] {
					continue
				}
				handoffs = handoffs || (len(it.Handoffs) > 0 && it.open())
				if it.status() == StatusAction {
					n++
					if !it.Read {
						unread++
					}
				}
			}
			b.mu.Unlock()
			_ = hub.Tell(assistantwire.EventInboxNeedsYou, assistantwire.InboxNeedsYou{Count: n, Unread: &unread, HasOpenHandoffs: &handoffs}) // an error: not connected, told at the handshake
			b.needsYouMu.Lock()
			if !b.needsYou.again {
				b.needsYou.telling = false
				b.needsYouMu.Unlock()
				return
			}
			b.needsYou.again = false
			b.needsYouMu.Unlock()
			hub = s.currentHub()
		}
	}()
}
