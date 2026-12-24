package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"hash/fnv"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxcontext"
	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
)

// Memory changes before its row is written, so a write that fails must take back exactly its own change (#4366): a
// restart would read the old row, and until then the apps and the AI twin would act on a state that was never kept.
//
// Each item with a change on its way has a ledger: the row as storage holds it, and every change memory made since, in
// order, with who made it. A save that stores the row settles the changes it carried, whoever made them. One that
// fails reads the row back and rebuilds the item from it: the row, plus the changes still waiting for their own save
// (takeBack). No state from before a change is ever put back, so what others committed meanwhile cannot be lost.

// inboxWrite is one item's change on its way to the database.
type inboxWrite struct {
	it          *InboxItem
	open, held  bool
	prev        []byte       // the item's stored form before the change; nil for an item the change created
	applied     []byte       // the stored form the change left (settle); nil while a round's step is changing it (roundWrite)
	told, tell  int          // the agent's in-memory note count before the change, and after it
	agent, left *InboxAgent  // the agent record before the change, and after it
	filing      *inboxFiling // the filing request the change is; only its own save stores it (encode)
	sets        []string     // the fields a request set, even to what they were: an earlier request's failure leaves them
	undone      bool         // its row failed and the change was taken back
	// only, when set, says the item is still as the change left it. If not, a change whose row failed is not taken back
	// but waits for the item's next save: what came after was made upon it.
	only  func() bool
	paced func() // what the Inbox's pacing learns from the change (triagepace.Book), run only once its row is saved
}

// inboxChange is one step memory took: by who (nil: a change made without a write of its own), from and to which
// stored form.
type inboxChange struct {
	by       *inboxWrite
	from, to []byte
}

// inboxLedger is an item's row and the changes memory holds beyond it, under b.mu.
type inboxLedger struct {
	row     []byte         // the stored form storage holds; nil: none
	known   bool           // storage said so. Otherwise it is what memory held when the ledger began
	changes []*inboxChange // not stored yet, oldest first
	last    []byte         // the stored form after the newest of them
	open    *inboxWrite    // the running round's write of the item, while its step may still change it
	// owed says a save of the item failed and left changes waiting that may have no save of their own to come: the item's
	// next save carries them, whenever that is (errExternalRowOwed).
	owed bool
	// seq is the last chain number of a row that is out or that storage may hold: what memory adds meanwhile is numbered
	// after it, so that both entries stay when the two are put together (chainAdd).
	seq int
}

// inboxDoubt is a failed save whose row could not be read back: tried is what it wrote, which storage may hold after
// all. It is kept by the item's id, because memory may forget the item (a new one) and its source hand it in again as
// another object: whatever stands for the id, no row of it is written until storage was asked again (confirm).
type inboxDoubt struct {
	it    *InboxItem
	tried []byte
}

// inDoubt says nobody knows what storage holds of an item. Under b.mu.
func (b *inboxBook) inDoubt(id string) bool { return b.doubt[id] != nil }

func (b *inboxBook) leaveInDoubt(it *InboxItem, tried []byte) {
	if b.doubt == nil {
		b.doubt = map[string]*inboxDoubt{}
	}
	b.doubt[it.ID] = &inboxDoubt{it, tried}
}

// confirm ends the doubt about an item with the row storage holds of it, nil when it has none. The object the failed
// save was of is rebuilt from the row. One that took its place never saw the row: the row comes first, and what is new
// in the other comes with its source's next round. Under b.saving and b.mu.
func (b *inboxBook) confirm(id string, row []byte) {
	d := b.doubt[id]
	if d == nil {
		return
	}
	if b.items[id] == d.it {
		b.takeBack(d.it, nil, row, true, nil)
		return
	}
	delete(b.doubt, id)
	delete(b.ledgers, d.it)
	if it := new(InboxItem); json.Unmarshal(row, it) == nil && it.ID == id {
		b.stored(it)
		it.inStore = sumOf(row, false)
		b.publishItem(id, it)
		b.cards.follow(id, !it.open())
	}
}

// rowForms are the stored forms an item has, or can get back once the saves on their way have ended: its row, the one a
// save in doubt wrote, and what each waiting change left. Under b.mu.
func (b *inboxBook) rowForms(id string) (forms [][]byte) {
	if d := b.doubt[id]; d != nil {
		forms = append(forms, d.tried)
	}
	if l := b.ledgers[b.items[id]]; l != nil {
		forms = append(forms, l.row)
		for _, c := range l.changes {
			forms = append(forms, c.to)
		}
	}
	return forms
}

// routingWaits protects a receipt from a path change or closure that a refused save can undo. Under b.mu.
func (b *inboxBook) routingWaits(it *InboxItem) bool {
	l := b.ledgers[it]
	if l == nil || len(l.changes) == 0 && l.open == nil {
		return false
	}
	var row InboxItem
	return json.Unmarshal(l.row, &row) != nil || !slices.Equal(row.ExternalPath, it.ExternalPath) ||
		!it.open() && !it.silentlyRouted() && row.open()
}

// itemState is an item's stored form, leaving out the arrival stamp the save itself sets (arrived). Under b.mu.
func itemState(it *InboxItem) []byte {
	c := *it
	c.ArrivedOf, c.ArrivedAt = "", time.Time{}
	raw, _ := json.Marshal(&c)
	return raw
}

// rowTree decodes a stored form (nil: no row) for inboxreconcile.Rebase, without the arrival stamp.
func rowTree(raw []byte) any {
	if len(raw) == 0 {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var row map[string]any
	if d.Decode(&row) != nil {
		return nil
	}
	delete(row, "arrived_of")
	delete(row, "arrived_at")
	return row
}

// inboxRowSum tells the row storage was last known to hold of an item from any other. Memory alone cannot say whether
// another manager stored one since: it may hold more than its own row, which the item's next save writes.
type inboxRowSum struct {
	sum   uint64
	wrote bool // of a row this manager wrote, which storage spells its own way; else of the bytes as they were read
}

func sumOf(raw []byte, wrote bool) inboxRowSum {
	if wrote {
		raw, _ = json.Marshal(rowTree(raw))
	}
	h := fnv.New64a()
	_, _ = h.Write(raw)
	return inboxRowSum{h.Sum64(), wrote}
}

// is says stored is that row. No row is known: it is not.
func (s inboxRowSum) is(stored []byte) bool { return s != inboxRowSum{} && s == sumOf(stored, s.wrote) }

func sameRow(a, b []byte) bool {
	return bytes.Equal(a, b) || reflect.DeepEqual(rowTree(a), rowTree(b))
}

// beginWrite snapshots an item before a change; newWrite stands for an item the change creates. Under b.mu, which is
// held until the change is settled (a round's write: roundWrite).
func beginWrite(it *InboxItem) *inboxWrite {
	w := &inboxWrite{it: it, prev: itemState(it), open: it.open(), held: inboxConversationRunning(it)}
	if w.agent = it.Agent; w.agent != nil {
		w.told = w.agent.told
	}
	it.HandedDrafts = it.HandedDrafts.KeepBlanks(replyTexts(it)...) // the change may put a draft out of reach
	return w
}

func newWrite(it *InboxItem) *inboxWrite { return &inboxWrite{it: it} }

// asLeft says, from now on, whether nothing changed the item after w, which is settled (inboxWrite.only). Under b.mu.
func (b *inboxBook) asLeft(w *inboxWrite) func() bool {
	gen := b.mark[w.it.ID]
	return func() bool { return b.mark[w.it.ID] == gen && bytes.Equal(itemState(w.it), w.applied) }
}

// restore takes back a change that is not settled yet. Under b.mu, held since it began.
func (b *inboxBook) restore(w *inboxWrite) {
	b.listMemo.forget(w.it.ID)
	takeRow(w.it, rowTree(w.prev), true)
}

// settle records what the change left and stamps the item. Under b.mu, right after the change.
func (b *inboxBook) settle(w *inboxWrite) {
	if it := w.it; w.open && !it.open() && it.Agent != nil && !b.filingWaits(it) {
		if b.closing.Decision(it) == nil {
			it.retireTurn(false)
		}
		// Some source paths clear handling before setting DoneAt.
		b.closing.Begin(it, w.held)
	}
	b.record(w)
}

// record puts a change into its item's ledger, under b.mu.
func (b *inboxBook) record(w *inboxWrite) {
	l, first := b.ledger(w.it, w.prev), w.applied == nil
	w.applied = itemState(w.it)
	if w.left = w.it.Agent; w.left != nil {
		w.tell = w.left.told
	}
	if first && l.open != w {
		l.step(l.open, w.prev) // what a round's open step, or a change without a write, did before this one began
	}
	l.step(w, w.applied)
	if l.open == w {
		l.open = nil
	}
	b.touched(w.it.ID)
}

// ledger is the item's, started from what memory holds (state) when it has none. Under b.mu.
func (b *inboxBook) ledger(it *InboxItem, state []byte) *inboxLedger {
	l := b.ledgers[it]
	if l == nil {
		l = &inboxLedger{row: state, last: state}
		if b.ledgers == nil {
			b.ledgers = map[*InboxItem]*inboxLedger{}
		}
		b.ledgers[it] = l
	}
	return l
}

// catchUp notes in the item's ledger what was changed without a write. Under b.mu.
func (b *inboxBook) catchUp(it *InboxItem) *inboxLedger {
	state := itemState(it)
	l := b.ledger(it, state)
	l.step(l.open, state)
	return l
}

func (l *inboxLedger) step(by *inboxWrite, to []byte) {
	changed := !bytes.Equal(l.last, to)
	if by != nil && (by != l.open || changed) || changed && !sameRow(l.last, to) {
		l.changes = append(l.changes, &inboxChange{by, l.last, to})
	}
	l.last = to
}

// waits says w's change is still not stored.
func (l *inboxLedger) waits(w *inboxWrite) bool {
	return l != nil && slices.ContainsFunc(l.changes, func(c *inboxChange) bool { return c.by == w })
}

// with is the row and the changes keep says yes to.
func (l *inboxLedger) with(keep func(*inboxChange) bool) any {
	row := rowTree(l.row)
	for _, c := range l.changes {
		if !keep(c) {
			continue
		}
		from, to := rowTree(c.from), rowTree(c.to)
		parted := !reflect.DeepEqual(rowChain(row), rowChain(from)) && !reflect.DeepEqual(rowChain(from), rowChain(to))
		if parted && len(rowChain(to)) == chainMax {
			replayChainAppend(from, to)
		}
		row = inboxreconcile.Rebase(row, from, to)
		if parted {
			joinChain(row)
		}
		if c.by != nil && len(c.by.sets) != 0 {
			row = inboxreconcile.SetFields(row, to, c.by.sets)
		}
	}
	return row
}

func rowChain(row any) []any {
	r, _ := row.(map[string]any)
	chain, _ := r["chain"].([]any)
	return chain
}

// replayChainAppend recognizes an append followed by capacity trimming.
// Replay just the append against the surviving history. Explicit removals
// (such as a cleared reminder) still go through the ordinary list diff.
func replayChainAppend(from, to any) {
	before, after := rowChain(from), rowChain(to)
	if len(before) == 0 {
		return
	}
	added := slices.IndexFunc(after, func(e any) bool {
		return !slices.ContainsFunc(before, func(prev any) bool { return chainField(prev, "id") == chainField(e, "id") })
	})
	if added < 0 {
		return
	}
	full := append(slices.Clip(before), after[added:]...)
	if reflect.DeepEqual(trimRowChain(full), after) {
		to.(map[string]any)["chain"] = full
	}
}

func chainField(e any, key string) string {
	m, _ := e.(map[string]any)
	v, _ := m[key].(string)
	return v
}

func trimRowChain(chain []any) []any {
	return inboxcontext.TrimChain(chain, chainMax, func(e any) string { return chainField(e, "kind") }, ChainConfirmed, ChainRejected, ChainInstructed)
}

// joinChain makes one history of what storage and memory each added to a row's: oldest first, and no longer than either
// may be (chainAdd).
func joinChain(row any) {
	chain := rowChain(row)
	slices.SortStableFunc(chain, func(a, b any) int {
		x, _ := time.Parse(time.RFC3339, chainField(a, "at"))
		y, _ := time.Parse(time.RFC3339, chainField(b, "at"))
		return x.Compare(y)
	})
	if len(chain) > chainMax {
		row.(map[string]any)["chain"] = trimRowChain(chain)
	}
}

func everyChange(*inboxChange) bool { return true }

// kept is the item without the changes that are taken back should their save fail. Under b.mu.
func (b *inboxBook) kept(it *InboxItem) *InboxItem {
	l, stays := b.ledgers[it], func(c *inboxChange) bool { return c.by == nil }
	if l == nil || !slices.ContainsFunc(l.changes, func(c *inboxChange) bool { return !stays(c) }) {
		return it
	}
	row := *it
	takeRow(&row, l.with(stays), false)
	return &row
}

// encode is the item's row for a save of own (nil: a save that is no filing) and the changes the row carries. It
// leaves out the other filings still waiting: an unrelated save (such as a delivery acknowledgement) must not make a
// filing durable before that request reaches its own write. The row is the item itself when there are none. The item
// has a ledger from here on: what changes while the row is out is told from it. Under b.mu.
func (b *inboxBook) encode(it *InboxItem, own *inboxFiling) (*InboxItem, []*inboxChange) {
	l := b.catchUp(it)
	carried := func(c *inboxChange) bool { return c.by == nil || c.by.filing == nil || c.by.filing == own }
	if !slices.ContainsFunc(l.changes, func(c *inboxChange) bool { return !carried(c) }) {
		return it, slices.Clone(l.changes)
	}
	row := *it
	takeRow(&row, l.with(carried), false)
	return &row, slices.DeleteFunc(slices.Clone(l.changes), func(c *inboxChange) bool { return !carried(c) })
}

// amend changes the row beneath the filings still waiting, as a change of its own. Nil: change left it as it was.
// Under b.mu.
func (b *inboxBook) amend(it *InboxItem, change func(row *InboxItem)) *inboxWrite {
	l := b.catchUp(it)
	row, _ := b.encode(it, nil)
	w := &inboxWrite{it: it, prev: itemState(row)}
	fixed := *row
	change(&fixed)
	w.applied = itemState(&fixed)
	if bytes.Equal(w.prev, w.applied) {
		b.closeLedger(it, l)
		return nil
	}
	at := slices.IndexFunc(l.changes, func(c *inboxChange) bool { return c.by != nil && c.by.filing != nil })
	if at < 0 {
		at = len(l.changes)
	}
	l.changes = slices.Insert(l.changes, at, &inboxChange{w, w.prev, w.applied})
	b.rebuild(it, l)
	return w
}

// rowStored takes note that storage holds row, which carried those changes. A filing that a newer one overtook has
// nothing left to store. Under b.mu.
func (b *inboxBook) rowStored(it *InboxItem, row []byte, carried []*inboxChange, own *inboxFiling) *inboxLedger {
	l, overtaken := b.catchUp(it), false
	if at := slices.IndexFunc(l.changes, func(c *inboxChange) bool { return own != nil && c.by == own.inboxWrite }); at > 0 {
		older := func(c *inboxChange) bool {
			if c.by == nil || c.by.filing == nil || c.by.filing == own {
				return false
			}
			c.by.filing.overtaken, overtaken = true, true
			return true
		}
		l.changes = append(slices.DeleteFunc(slices.Clone(l.changes[:at]), older), l.changes[at:]...)
	}
	l.changes = slices.DeleteFunc(l.changes, func(c *inboxChange) bool { return slices.Contains(carried, c) })
	l.row, l.known, l.seq, l.owed = row, true, 0, false
	it.inStore = sumOf(row, true)
	if overtaken {
		if own.plain != nil {
			l.row = own.plain // the closure is published once the store has answered (saveInboxFilings)
		}
		b.rebuild(it, l)
		l.row = row
	}
	b.closeLedger(it, l)
	return l
}

// takeBack rebuilds an item whose save failed: the row storage holds (read says it could be read; tried is what the
// save wrote, nil when it wrote nothing), plus the changes that still wait for their own save. ws are taken back. A
// save that takes nothing back (the change's effect already left Persona) keeps its change waiting for the item's next
// save. When the row could not be read, the last one known stands in and the item stays marked until it is
// (confirmInbox). Under b.mu.
func (b *inboxBook) takeBack(it *InboxItem, ws []*inboxWrite, row []byte, read bool, tried []byte) {
	ws = slices.DeleteFunc(slices.Clone(ws), func(w *inboxWrite) bool { return w.only != nil && !w.only() })
	l := b.catchUp(it)
	if read {
		wrote := func(form []byte) bool { return form != nil && sameRow(row, form) }
		d := b.doubt[it.ID]
		if theirs := it.inStore != (inboxRowSum{}) && !it.inStore.is(row); !l.known && !theirs && !sameRow(row, l.row) && !wrote(tried) && (d == nil || !wrote(d.tried)) {
			// Memory held more than its row before the ledger began (progress no save has stored): that waits too. Of a
			// row another manager stored since, the difference is theirs, and memory follows it.
			l.changes = slices.Insert(l.changes, 0, &inboxChange{nil, row, l.row})
		}
		l.row, l.known = row, true
		it.inStore = sumOf(row, false)
		delete(b.doubt, it.ID)
		var stored InboxItem
		if json.Unmarshal(row, &stored) == nil {
			b.cards.follow(it.ID, !stored.open())
		}
	} else if tried != nil {
		b.leaveInDoubt(it, tried)
	}
	if !b.inDoubt(it.ID) {
		l.seq = 0
	}
	ws = slices.DeleteFunc(ws, func(w *inboxWrite) bool { return !l.waits(w) })
	l.changes = slices.DeleteFunc(l.changes, func(c *inboxChange) bool { return c.by != nil && slices.Contains(ws, c.by) })
	l.owed = len(l.changes) != 0
	b.rebuild(it, l)
	for _, w := range slices.Backward(ws) {
		w.undone = true
		switch a := it.Agent; {
		case a == nil || a != w.left:
		case w.agent != nil && w.agent != a: // the change detached the record: who still holds it (deliverNotes) goes on
			it.Agent = takeRecord(w.agent, a, true)
		case a.told == w.tell:
			a.told = w.told
		}
	}
	b.closeLedger(it, l)
}

// rebuild gives the item what its ledger says; an item no row and no change is left of is forgotten. Under b.mu.
func (b *inboxBook) rebuild(it *InboxItem, l *inboxLedger) {
	b.listMemo.forget(it.ID)
	if len(l.row) == 0 {
		if len(l.changes) == 0 {
			if b.items[it.ID] == it {
				delete(b.items, it.ID)
			}
			l.last = nil
			return
		}
		l.changes[0].from = nil // what changed the item since creates its row now
	}
	last := it.Last
	takeRow(it, l.with(everyChange), true)
	if it.Last != last {
		// An Inbox version whose transaction failed cannot leave a receipt behind for a later, unrelated save.
		it.externalMoves, it.externalChecking = nil, false
	}
	var at struct {
		Last      string    `json:"last"`
		ArrivedOf string    `json:"arrived_of"`
		ArrivedAt time.Time `json:"arrived_at"`
	}
	if json.Unmarshal(l.row, &at) == nil && at.ArrivedOf != "" && at.Last == it.Last {
		it.ArrivedOf, it.ArrivedAt = at.ArrivedOf, at.ArrivedAt
	}
	l.last = itemState(it)
}

// closeLedger forgets a ledger with nothing waiting. Under b.mu.
func (b *inboxBook) closeLedger(it *InboxItem, l *inboxLedger) {
	if d := b.doubt[it.ID]; len(l.changes) == 0 && l.open == nil && (d == nil || d.it != it) {
		delete(b.ledgers, it)
	}
}

// takeRow gives it the stored fields of row that differ from its own. What only memory knows stays: unexported fields,
// and with live the agent and handling records themselves (copied into), so code holding them (deliverNotes compares
// it.Agent) still finds them.
func takeRow(it *InboxItem, row any, live bool) {
	want, _ := row.(map[string]any)
	have, _ := rowTree(itemState(it)).(map[string]any)
	raw, err := json.Marshal(want)
	var p InboxItem
	if err != nil || json.Unmarshal(raw, &p) != nil {
		return
	}
	to, from := reflect.ValueOf(it).Elem(), reflect.ValueOf(&p).Elem()
	for i := range to.NumField() {
		f := to.Type().Field(i)
		key, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if !f.IsExported() || key == "" || strings.HasPrefix(key, "arrived_") || reflect.DeepEqual(have[key], want[key]) {
			continue
		}
		switch f.Name {
		case "Agent":
			it.Agent = takeRecord(it.Agent, p.Agent, live)
		case "Handling":
			it.Handling = takeRecord(it.Handling, p.Handling, live)
		case "SuggestionAttempts":
			it.SuggestionAttempts = restoreSuggestionAttempts(p.SuggestionAttempts, it.SuggestionAttempts)
		default:
			to.Field(i).Set(from.Field(i))
		}
	}
}

// takeRecord is cur with next's exported fields, in place when live.
func takeRecord[T any](cur, next *T, live bool) *T {
	if cur == nil || next == nil {
		return next
	}
	out := cur
	if !live {
		c := *cur
		out = &c
	}
	to, from := reflect.ValueOf(out).Elem(), reflect.ValueOf(next).Elem()
	for i := range to.NumField() {
		if to.Type().Field(i).IsExported() {
			to.Field(i).Set(from.Field(i))
		}
	}
	return out
}

// A collection round (InboxCollected) is written the same way (#91). It changes items in steps, and some steps let
// b.mu go before they change anything (a mail's text and a connector's settling are asked for meanwhile), so each
// step takes the round's write of an item before it changes the item (roundWrite, roundNew) and settles those
// writes before it lets b.mu go (settleRound); the last step keeps them open while external routing is read, and what
// others change meanwhile has its own place in the ledger. Undoing is safe because the sources hand the same things in
// again: a connector's Collect answers from what it holds, a mail round reads each account's newest page, a settling
// connector is asked every round. What is undone comes back with the next round.

// roundWrite is called before the running round changes an item, under b.mu; outside a round it does nothing.
func (b *inboxBook) roundWrite(it *InboxItem) {
	r := b.batch
	if r == nil {
		return
	}
	w := r.writes[it.ID]
	switch {
	case w == nil || w.it != it:
		w = beginWrite(it)
		r.writes[it.ID] = w
		b.openWrite(w, w.prev)
	case w.applied != nil: // an earlier step's, taken up again
		b.openWrite(w, itemState(it))
	}
}

// roundNew stands for an item the running round creates, under b.mu: undone, it is forgotten.
func (b *inboxBook) roundNew(it *InboxItem) {
	if r := b.batch; r != nil {
		w := newWrite(it)
		r.writes[it.ID] = w
		b.openWrite(w, nil)
	}
}

// openWrite lets the running round change the item, whose stored form is state now, until settleRound.
func (b *inboxBook) openWrite(w *inboxWrite, state []byte) {
	l := b.ledger(w.it, state)
	l.step(nil, state)
	w.applied, l.open = nil, w
}

// settleRound settles what the running round's step changed, under b.mu, before the step lets it go.
func (b *inboxBook) settleRound() {
	if r := b.batch; r != nil {
		for _, w := range r.writes {
			if w.applied == nil {
				b.settle(w)
			}
		}
	}
}

// endRound settles the round's writes and ends it, under b.mu. The new plugin items that wait for the model are
// admission's to write (admit).
func (b *inboxBook) endRound() *inboxBatch {
	r := b.batch
	b.settleRound()
	for _, it := range r.items {
		if b.items[it.ID] != it {
			delete(b.ledgers, it)
		}
	}
	b.batch = nil
	return r
}

// roundMuted takes the filings of the round's mutes (applyMutes) into its writes, under b.mu, for its last step.
func (b *inboxBook) roundMuted(ws []*inboxWrite) []*InboxItem {
	r := b.batch
	out := make([]*InboxItem, 0, len(ws))
	for _, w := range ws {
		if cur := r.writes[w.it.ID]; cur != nil && cur.it == w.it {
			for _, c := range b.ledgers[w.it].changes {
				if c.by == w {
					c.by = cur
				}
			}
			w = cur
		}
		r.writes[w.it.ID] = w
		b.openWrite(w, itemState(w.it))
		out = append(out, w.it)
	}
	return out
}

// saved is the round's writes of the items it saves now, once settled; under b.mu.
func (r *inboxBatch) saved(changed []*InboxItem) []*inboxWrite {
	var ws []*inboxWrite
	for _, it := range changed {
		if w := r.writes[it.ID]; w != nil && w.it == it && !slices.Contains(ws, w) {
			ws = append(ws, w)
		}
	}
	return ws
}

// saveWrites persists the items of settled writes and takes back, before the next save may start (#4924), each change
// that could not be stored; what names the change in the log. It returns the failed ids. A change another save already
// stored has not failed, whatever became of this one.
func (s *Service) saveWrites(ctx context.Context, ws []*inboxWrite, what string) map[string]bool {
	return s.commitInbox(ctx, inboxSave{items: itemsOf(ws), undo: ws, what: what})
}
