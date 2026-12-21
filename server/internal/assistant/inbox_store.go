package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/inboxautoagent"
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

// saveInbox persists changed items and tells the hub (it tells the extensions and the apps). It returns the ids
// whose rows could not be written (the in-memory state of those is the caller's to roll back: with saveInboxUndo).
func (s *Service) saveInbox(ctx context.Context, changed []*InboxItem) map[string]bool {
	return s.saveInboxUndo(ctx, changed, nil)
}

// saveInboxUndo is saveInbox with the rollback of what could not be written: undo runs with the failed ids, b.mu
// held, before the next save may start. Undone after b.saving, a save queued behind the failed one (the store back
// by then) would write the change first and the undo would leave memory behind the row until a restart (#4924).
func (s *Service) saveInboxUndo(ctx context.Context, changed []*InboxItem, undo func(failed map[string]bool)) map[string]bool {
	return s.saveInboxPrepared(ctx, changed, nil, undo)
}

// saveInboxPrepared can stage a detached row and publish its committed effects under mu before saving is released.
// prepare runs under mu; finish runs there after the store answers, including when every row succeeded. Every change
// of an item reaches the database here, so this is also where GET /api/v1/inbox forgets the changed items' kept bytes
// (inbox_list_memo.go): first, before waiting for another save, so a GET meanwhile lists what memory holds; as the rows
// are taken; and after finish, which may undo a change.
func (s *Service) saveInboxPrepared(ctx context.Context, changed []*InboxItem, prepare func(*InboxItem) *InboxItem, finish func(map[string]bool)) map[string]bool {
	return s.saveInboxRows(ctx, changed, nil, prepare, finish, nil, false)
}

func (s *Service) saveInboxRows(ctx context.Context, changed, silent []*InboxItem, prepare func(*InboxItem) *InboxItem, finish func(map[string]bool), merge map[string]InboxItem, replay bool) map[string]bool {
	visible := len(changed)
	changed = append(changed, silent...)
	b := &s.inbox
	source, post := ctx.Value(inboxPostConversation{}).([2]string)
	if len(changed) == 0 {
		return nil
	}
	b.mu.Lock()
	b.forgetListed(changed)
	b.mu.Unlock()
	if !b.loaded.Load() { // not read yet: what is stored stays as it is (inboxReady)
		if merge != nil {
			b.saving.Unlock()
		}
		s.logf("inbox: %d changed items not saved: what is stored was not read", len(changed))
		return nil
	}
	var told []assistantwire.InboxChangedItem
	if merge == nil {
		b.saving.Lock()
	} // merge takes the save lock before changing any member
	var rollback []db.InboxRow
	decisions := map[*InboxItem]<-chan struct{}{}
	b.mu.Lock()
	b.forgetListed(changed)
	rows := make([]db.InboxRow, 0, len(changed))
	events := map[string][]assistantwire.ExternalInboxEvent{}
	now := time.Now()
	for i, it := range changed {
		if current := b.items[it.ID]; current != it {
			if !post || prepare == nil || it.Source != inboxPostSource || it.Kind != inboxPostKind {
				continue // generic saves still refuse forgotten/replaced rows; only a typed post stages a detached candidate
			}
		}
		it.arrived(now)
		row := it
		if prepare != nil {
			row = prepare(it)
		} else {
			row, _ = b.filingSnapshot(it, nil)
		}
		if post {
			row.arrived(now) // the staged post, never the previously committed row
		}
		if i < visible && !it.externalChecking && len(it.externalMoves) != 0 {
			events[it.ID] = slices.Clone(it.externalMoves)
		}
		if done := b.closing.Decision(it); done != nil && row.DoneAt == it.DoneAt && row.MergedInto == it.MergedInto {
			decisions[it] = done
		}
		if merge != nil {
			prev := merge[it.ID]
			raw, _ := json.Marshal(&prev)
			rollback = append(rollback, db.InboxRow{ID: it.ID, Data: raw, UpdatedAt: prev.UpdatedAt, DoneAt: prev.DoneAt})
		}
		raw, _ := json.Marshal(row)
		rows = append(rows, db.InboxRow{ID: row.ID, Data: raw, UpdatedAt: row.UpdatedAt, DoneAt: row.DoneAt})
		if i < min(visible, 50) { // a first round's hundreds: the plugin reads the inbox if it wants them all
			told = append(told, assistantwire.InboxChangedItem{ID: it.ID, Source: it.Source, Kind: it.Kind, Title: it.Title})
		}
	}
	b.mu.Unlock()
	if len(rows) == 0 {
		b.saving.Unlock()
		return nil
	}
	var failed map[string]bool
	var tracker *receiptConflictTracker
	if st := s.inboxDB(); st != nil {
		routing, _ := st.(externalInboxStore)
		if routing != nil && len(events) != 0 {
			tracker = &receiptConflictTracker{inner: routing}
			failed = inboxreconcile.PutRows(ctx, st, tracker, source, post, s.logf, rollback, rows, events, now)
		} else {
			failed = inboxreconcile.PutRows(ctx, st, routing, source, post, s.logf, rollback, rows, events, now)
		}
		// R5-M6 / R6-M2: If any Layer-1 pre-registered row failed because another Inbox row or
		// legacy forward already owns specific (external_ref, event_id) journal receipt(s), drop
		// only the conflicted event key(s), strip Layer-1 pre-registration only if the pre-registered
		// event itself conflicted (or no events remain), and atomically persist the row with any
		// remaining unconflicted events.
		if tracker != nil && len(tracker.conflicts) > 0 {
			for _, it := range changed {
				rec := tracker.conflicts[it.ID]
				if !failed[it.ID] || rec == nil {
					continue
				}
				origSent := events[it.ID]
				remaining := slices.Clone(origSent)
				for attempt := 0; attempt <= len(origSent); attempt++ {
					var dropKeys map[string]bool
					var dropEventIDs map[assistantwire.ExternalEventID]bool
					if rec.wholeRow {
						remaining = nil
					} else {
						dropKeys = rec.keys
						dropEventIDs = rec.eventIDs
						remaining = slices.DeleteFunc(remaining, func(e assistantwire.ExternalInboxEvent) bool {
							return dropKeys[e.Key]
						})
					}
					var rewritten db.InboxRow
					b.mu.Lock()
					stripPreReg := rec.wholeRow || len(remaining) == 0 ||
						(it.ExternalRoute != nil && (it.ExternalRoute.EventID == "" || dropEventIDs[it.ExternalRoute.EventID]))
					if stripPreReg {
						if it.ExternalRoute != nil && it.ExternalRoute.Active && !hardRuleRouteDelivered(it.ExternalRoute, it.ExternalRoute.EventID) {
							op := it.ExternalRoute.HandoffOp
							it.ExternalRoute.Active = false
							it.ExternalRoute.HandoffOp = ""
							if op != "" {
								it.Handoffs = slices.DeleteFunc(it.Handoffs, func(h InboxHandoff) bool {
									return h.Op == op && !h.PendingSuggestion
								})
							}
						}
						if it.DoneBy == DoneByRouted && currentSuggestion(it) == nil {
							it.DoneAt, it.DoneBy = nil, ""
						}
						if it.ExternalRouteOf == it.Last {
							it.ExternalRouteOf = ""
						}
					}
					// R7-M1 / R8-M1: If no unconflicted owner-evaluable event matching ExternalEvalPending's
					// exact cursor remains for this row, clear ExternalEvalPending so it cannot stay stranded
					// forever with no worker event capable of clearing it.
					if it.ExternalEvalPending != "" && it.ExternalEvalPending == it.Last &&
						(rec.wholeRow || !slices.ContainsFunc(remaining, func(e assistantwire.ExternalInboxEvent) bool {
							return !e.WatchOnly && e.ManualTask == "" && e.Cursor == it.ExternalEvalPending
						})) {
						it.ExternalEvalPending = ""
					}
					if rec.wholeRow {
						if len(origSent) > 0 {
							it.externalMoves = slices.DeleteFunc(it.externalMoves, func(e assistantwire.ExternalInboxEvent) bool {
								return slices.ContainsFunc(origSent, func(saved assistantwire.ExternalInboxEvent) bool { return e.Key == saved.Key })
							})
						}
					} else if len(dropKeys) > 0 {
						it.externalMoves = slices.DeleteFunc(it.externalMoves, func(e assistantwire.ExternalInboxEvent) bool {
							return dropKeys[e.Key]
						})
					}
					row := it
					if b.filing[it.ID] != nil {
						row, _ = b.filingSnapshot(it, nil)
					}
					raw, _ := json.Marshal(row)
					rewritten = db.InboxRow{ID: row.ID, Data: raw, UpdatedAt: row.UpdatedAt, DoneAt: row.DoneAt}
					b.mu.Unlock()

					if len(remaining) == 0 {
						if err := st.PutInboxItem(ctx, rewritten.ID, rewritten.Data, rewritten.UpdatedAt, rewritten.DoneAt); err == nil {
							events[it.ID] = nil
							delete(failed, it.ID)
						} else {
							s.logf("inbox: save %s after external receipt conflict: %v", rewritten.ID, err)
						}
						break
					}
					err := routing.SaveExternalInboxItems(ctx, []db.InboxRow{rewritten}, remaining, now)
					if err == nil {
						events[it.ID] = remaining
						delete(failed, it.ID)
						break
					}
					var nextConflict *externalsourcestore.ExternalReceiptConflictError
					if !errors.As(err, &nextConflict) {
						s.logf("inbox: save %s remaining external receipts after conflict: %v", rewritten.ID, err)
						break
					}
					nextRec := &receiptConflictRecord{}
					nextRec.add(nextConflict, it.ID)
					if !nextRec.wholeRow && len(nextRec.keys) == 0 {
						nextRec.wholeRow = true
					}
					rec = nextRec
				}
			}
		}
	}
	var plans []inboxautoagent.HardBrakeTarget
	released := false
	if finish != nil || len(events) != 0 || len(decisions) != 0 {
		b.mu.Lock()
		if finish != nil {
			finish(failed)
			b.forgetListed(changed)
		}
		plans, released = b.closing.Commit(decisions, failed, &b.hardBrakes, func(it *InboxItem) (string, bool, bool, *time.Time) {
			return it.ID, b.filing[it.ID] != nil, b.items[it.ID] == it && !it.open(), it.DoneAt
		}, func(id string) bool { return b.items[id] == nil || b.items[id].open() })
		for _, it := range changed {
			if sent := events[it.ID]; len(sent) > 0 && !failed[it.ID] {
				it.externalMoves = slices.DeleteFunc(it.externalMoves, func(e assistantwire.ExternalInboxEvent) bool {
					return slices.ContainsFunc(sent, func(saved assistantwire.ExternalInboxEvent) bool { return e.Key == saved.Key })
				})
			}
		}
		b.mu.Unlock()
	}
	b.saving.Unlock()
	if len(plans) > 0 {
		go executeInboxHardBrakes(context.WithoutCancel(ctx), s, plans)
	}
	if released && !replay {
		// A queue pass is global. Never propagate a request's guarded writer
		// (possibly a failed successor filing) into unrelated delivery receipts.
		s.handInbox(context.Background())
	}
	if len(failed) > 0 {
		// What was not stored is not announced: the apps would otherwise drop items the database still holds open.
		told = slices.DeleteFunc(told, func(i assistantwire.InboxChangedItem) bool { return failed[i.ID] })
	}
	if visible > 0 {
		s.inboxChanged(ctx, told)
	}
	if len(events) > 0 {
		s.wakeExternalInbox()
	}
	return failed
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
