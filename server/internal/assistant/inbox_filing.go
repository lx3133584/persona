package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
)

// Filing exposes its done marker while saves queue, so concurrent filing/reopening requests retain their order.
// Closing handling is staged separately: neither a delivery pass nor another save may see its stop note until the
// row commits. A failed row therefore never changes the live suggestion, draft, pending notes or delivery count.
type inboxFiling struct {
	*inboxWrite
	close         bool
	last          string
	now           time.Time
	why           string
	wasDone       bool      // the item was done before the request
	mark          doneState // the marker the request left
	staged        []byte
	plain         []byte // the row's stored form before the staged closure
	beforeClosure []byte
	handling      *InboxHandling
	suggestion    *InboxSuggestion
	reopened      *InboxItem
	// The request whose optimistic marker this one replaced, while that row was still being written.
	previousWrite *inboxFiling
	prepared      bool // its change was in the row its own save wrote
	closed        bool
	overtaken     bool // a newer request was stored first: there is nothing left of this one to store
}

type doneState struct {
	DoneAt *time.Time
	DoneBy string
}

func (b *inboxBook) beginFiling(it *InboxItem, now time.Time, why string) *inboxFiling {
	w := &inboxFiling{inboxWrite: beginWrite(it), last: it.Last, now: now, why: why, wasDone: it.DoneAt != nil,
		beforeClosure: closureState(it), handling: it.Handling, suggestion: it.Suggestion}
	w.filing, w.sets = w, []string{"done_at", "done_by"}
	w.previousWrite = b.filingOf(it)
	return w
}

func (b *inboxBook) settleFiling(w *inboxFiling) {
	if w.close && w.agent != nil {
		b.closing.Begin(w.it, w.held)
	}
	w.mark = doneState{w.it.DoneAt, w.it.DoneBy}
	b.record(w.inboxWrite)
}

// waitingFilings are the filing requests of the item no save has stored, oldest first. Under b.mu.
func (b *inboxBook) waitingFilings(it *InboxItem) []*inboxFiling {
	l := b.ledgers[it]
	if l == nil {
		return nil
	}
	var out []*inboxFiling
	for _, c := range l.changes {
		if c.by != nil && c.by.filing != nil {
			out = append(out, c.by.filing)
		}
	}
	return out
}

func (b *inboxBook) filingWaits(it *InboxItem) bool { return len(b.waitingFilings(it)) != 0 }

// filingOf is the waiting request that owns the item's live done marker, nil when none does: something else moved the
// marker since, or it is stored. Under b.mu.
func (b *inboxBook) filingOf(it *InboxItem) *inboxFiling {
	ws := b.waitingFilings(it)
	if len(ws) == 0 || b.items[it.ID] != it {
		return nil
	}
	w := ws[len(ws)-1]
	if !sameInboxDoneAt(it.DoneAt, w.mark.DoneAt) || it.DoneBy != w.mark.DoneBy {
		return nil
	}
	return w
}

// hasPendingFilingLocked reports whether a request still owns the live
// optimistic done marker. Callers hold b.mu.
func (b *inboxBook) hasPendingFilingLocked(it *InboxItem) bool {
	return it != nil && b.filingOf(it) != nil
}

// effectivelyOpenLocked lets collection keep work if either a pending reopen
// or the last committed filing state leaves the item open. It does not publish
// the optimistic marker.
func (b *inboxBook) effectivelyOpenLocked(it *InboxItem) bool {
	if it == nil {
		return false
	}
	if it.open() || !b.hasPendingFilingLocked(it) {
		return it.open()
	}
	row, _ := b.encode(it, nil)
	return row.open()
}

// closureState excludes unrelated fields: a concurrent title or parent edit must not prevent a committed closure.
func closureState(it *InboxItem) []byte {
	agent := it.Agent
	if agent != nil {
		a := *agent
		a.StartedAt = nil
		agent = &a
	}
	raw, _ := json.Marshal(struct {
		Agent      *InboxAgent
		Handling   *InboxHandling
		Suggestion *InboxSuggestion
	}{agent, it.Handling, it.Suggestion})
	return raw
}

// prepareClosing is the row of the filing's own save. It detaches every record closeHandling mutates.
// Under mu.
func (b *inboxBook) prepareClosing(w *inboxFiling, row *InboxItem) *InboxItem {
	it := w.it
	w.prepared = b.ledgers[it].waits(w.inboxWrite)
	if w.prepared && !w.close && w.wasDone && w.previousWrite == nil && w.sameHandling(w.beforeClosure) {
		// A failed reopen must not change the live record.
		c := *row
		w.plain = itemState(row)
		c.detachTurn()
		c.retireTurn(true)
		w.staged = w.beforeClosure
		w.reopened = &c
		return &c
	}
	if !w.close || !w.prepared {
		return row
	}
	if w.previousWrite != nil && w.previousWrite.closed && !it.handled() {
		w.closed = true
		return row // its earlier committed closure is already queued
	}
	if !w.sameHandling(w.beforeClosure) {
		return row // handling changed while this filing was waiting for its save turn
	}
	w.staged = w.beforeClosure
	w.plain = itemState(row)
	c := *row
	c.detachTurn()
	b.closeHandling(&c, w.now)
	return &c
}

func (w *inboxFiling) sameHandling(state []byte) bool {
	return w.it.Last == w.last && w.it.Agent == w.agent && w.it.Handling == w.handling && w.it.Suggestion == w.suggestion &&
		(w.agent == nil || w.agent.told == w.told) && bytes.Equal(closureState(w.it), state)
}

// publishClosing gives the live item the closure its row was stored with (row). A concurrent handling update owns its next save: publish only on the same conversation; a
// replaced agent or a new suggestion must not be stopped by this older row, and that update's change then starts from
// the closed row. Under b.mu.
func (b *inboxBook) publishClosing(w *inboxFiling, row []byte) {
	it := w.it
	if w.sameHandling(w.staged) {
		if c := w.reopened; c == nil {
			w.closed = true
			b.closeHandling(it, w.now)
			return
		} else if !b.filingWaits(it) && it.open() {
			it.Agent, it.Handling, it.Suggestion = c.Agent, c.Handling, c.Suggestion
			return
		}
	}
	l := b.ledger(it, itemState(it))
	l.row, l.known = row, true
	if n := len(l.changes); n > 0 {
		c := *l.changes[n-1]
		c.from, _ = json.Marshal(inboxreconcile.Rebase(rowTree(c.from), rowTree(w.plain), rowTree(row)))
		l.changes[n-1] = &c
	} else {
		l.last = row
		l.step(nil, itemState(it))
	}
}

func (s *Service) saveInboxFilings(ctx context.Context, ws []*inboxFiling) map[string]bool {
	if len(ws) == 0 {
		return nil
	}
	b := &s.inbox
	byID := make(map[string]*inboxFiling, len(ws))
	c := inboxSave{what: "its filing"}
	for _, w := range ws {
		c.items, c.undo = append(c.items, w.it), append(c.undo, w.inboxWrite)
		byID[w.it.ID] = w
	}
	c.filing = func(it *InboxItem) *inboxFiling { return byID[it.ID] }
	c.done = func(failed map[string]bool, rows map[string][]byte) {
		for _, w := range ws {
			if failed[w.it.ID] || !w.prepared || b.items[w.it.ID] != w.it {
				continue
			}
			if w.close {
				b.closing.Filed(w.it, w.mark.DoneAt)
			}
			if w.staged != nil {
				b.publishClosing(w, rows[w.it.ID])
			}
		}
	}
	failed := s.commitInbox(ctx, c)
	if !recoveryPass(ctx) {
		s.wakeExternalInbox()
	}
	return failed
}
