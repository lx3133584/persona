package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
)

// The second layer of Inbox routing (docs/assistant/inbox.md "Routing"). A message no owner's rule matched is sorted by
// one small model, which has three answers: a live direction, whose leader takes the message over; noise, folded; or the
// Inbox, as a plain card. Only the model's own answer folds or moves a message: no answer, or one that names no live
// direction, leaves it in the Inbox.

// inboxRoute is the direction the model gave an item's message to, until the pass after the sorting (routeInbox) files
// it there. It is not stored: after a restart in between, the item stays in the Inbox, sorted.
type inboxRoute struct {
	direction assistantwire.ExternalTargetID
	of        string // the item's Last it was sorted at
	// The event was cut out of a batch whose sender and mentions are not its own: only body, its own, may leave.
	unattributed bool
	body         string
}

// routeTo sends the item, sorted at its Last, to direction; "" keeps it in the Inbox. So does an event cut out of a
// batch that does not say which of its text is the event's: the rest may be another matter's, and is not that
// direction's to read. Under b.mu.
func (it *InboxItem) routeTo(direction assistantwire.ExternalTargetID) {
	it.route = nil
	if direction == "" {
		return
	}
	r := &inboxRoute{direction: direction, of: it.Last}
	if it.Group != nil && len(it.Meta) == 0 { // the hub cut it out itself (composeEvent); its connector keeps no meta
		if it.ownTextOf != it.Last || it.ownText == "" {
			return
		}
		r.unattributed, r.body = true, it.ownText
	}
	it.route = r
}

const (
	routeCatalogBytes = 2048 // of the directions' descriptions the model reads with every message
	routeScopeRunes   = 160
	routeTitleRunes   = 60
)

// inboxDirections are the directions the model may choose from: the live ones with a leader conversation of their own,
// read anew for each question.
func (s *Service) inboxDirections(ctx context.Context) []prompts.InboxDirection {
	if s.externalInboxDB() == nil {
		return nil // nothing could deliver
	}
	ids, names := s.currentLeaders(ctx, s.settings(ctx))
	out := make([]prompts.InboxDirection, 0, len(ids))
	left := routeCatalogBytes
	for _, id := range ids {
		d, ok := s.externalDirection(ctx, externalTarget{ID: assistantwire.ExternalTargetID(id), Kind: assistantwire.ExternalTargetDirection})
		title := cleanExternalText(names[id], routeTitleRunes)
		if !ok || d.Outside != nil || title == "" {
			continue
		}
		out = append(out, prompts.InboxDirection{ID: id, Title: title, Scope: cleanExternalText(d.Notes, routeScopeRunes)})
		left -= len(id) + len(title)
	}
	for i := range out { // every direction keeps its name; the descriptions share what is left
		if left -= len(out[i].Scope); left < 0 {
			out[i].Scope = ""
		}
	}
	return out
}

// pickDirection holds the model's answer to the directions it was shown. An answer that names a direction is never
// noise, whether or not there is one by that id.
func pickDirection(shown []prompts.InboxDirection, id, tier string) (direction assistantwire.ExternalTargetID, kept string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", tier
	}
	if tier == TierNoise {
		tier = TierFYI
	}
	if !slices.ContainsFunc(shown, func(d prompts.InboxDirection) bool { return d.ID == id }) {
		return "", tier
	}
	return assistantwire.ExternalTargetID(id), tier
}

// unsortedTier is the tier of an item the model gave no answer about, from its rule tier ("" none): it stays in the
// Inbox, where the owner sees it.
func unsortedTier(rule string) string {
	if rule == "" || rule == TierNoise {
		return TierFYI
	}
	return rule
}

// sortedRev is the criteria revision to stamp on an item's tier: none when neither the model nor a rule gave it, so that
// what stands in for an answer never holds back an owner's hard rule (externalInboxGate).
func sortedRev(answered bool, rule string) int {
	if !answered && rule == "" {
		return 0
	}
	return inboxTriageRev
}

// inboxDirectionLive: the direction still runs and has a leader conversation of its own.
func (s *Service) inboxDirectionLive(ctx context.Context, target externalTarget) bool {
	d, ok := s.externalDirection(ctx, target)
	return ok && d.Outside == nil
}

// handedByOwner: a conversation of the owner's was given the item at some time, and is asked about what comes next in it
// too. A route's own hand-offs are not the owner's. Who has the message it holds now is not said here (inbox_holder.go).
func (it *InboxItem) handedByOwner() bool {
	return slices.ContainsFunc(it.Handoffs, func(h InboxHandoff) bool {
		return h.PendingSuggestion || !isLayer1HandoffOp(it, h.Op)
	})
}

// mayRoute: nothing else has a say in where the item goes. The owner's own choices (a policy's tier, a mute, a merge, a
// conversation the item was handed to), work under way and a task the message is linked to all keep it. Under b.mu.
func (b *inboxBook) mayRoute(it *InboxItem) bool {
	if !it.open() || it.VisibilityExcluded || it.externallyRouted() || it.handled() || it.Follow != nil ||
		len(it.MergedFrom) != 0 || it.Kind == "bot_handoff" || it.Connector != nil && it.Connector.OwnerPromise != nil ||
		it.Agent != nil && it.Agent.TodoID != "" || b.mutedBy(it) != nil {
		return false
	}
	if p := b.policyOf(it); p != nil && p.Tier != "" {
		return false
	}
	return !it.handedByOwner()
}

// routeInbox files the items the model gave to a direction and queues each message for its leader, on the path
// of an owner's silent hard rule: the same receipt, worker, delivery and reply card (inbox_external_worker.go). It runs
// after the exact task links, which win. An item it cannot place stays in the Inbox as sorted. One the owner is handing
// over keeps its direction in memory until the hand-off is recorded, in case it does not go out (handingOver).
func (s *Service) routeInbox(ctx context.Context) {
	b := &s.inbox
	wait := func(it *InboxItem, r inboxRoute) {
		b.mu.Lock()
		if it.route == nil && it.Last == r.of {
			it.route = &r
		}
		b.mu.Unlock()
	}
	type want struct {
		it    *InboxItem
		snap  InboxItem
		route inboxRoute
	}
	var wants []want
	b.mu.Lock()
	for _, it := range b.items {
		if r := it.route; r != nil && inPass(ctx, it) && !b.hasPendingExternalCollectionLocked(it) {
			it.route = nil
			if r.of == it.Last && it.TriagedAt == it.Last && b.mayRoute(it) {
				w := want{it, *it, *r}
				b.backfillExternalPath(&w.snap)
				wants = append(wants, w)
			}
		}
	}
	b.mu.Unlock()
	slices.SortFunc(wants, func(x, y want) int {
		return cmp.Or(x.snap.UpdatedAt.Compare(y.snap.UpdatedAt), cmp.Compare(x.snap.ID, y.snap.ID))
	})
	queued := false
	for _, w := range wants {
		if store := s.externalInboxDB(); store != nil {
			if took, err := store.InboxItemTakes(ctx, inboxMessageKey(inboxVersion(&w.snap))); err != nil || len(took) != 0 {
				if err != nil || !errors.Is(externalsourcestore.OwnerHolds(took), externalsourcestore.ErrOwnerHasInboxItem) {
					wait(w.it, w.route)
				}
				continue
			}
		}
		target := externalTarget{ID: w.route.direction, Kind: assistantwire.ExternalTargetDirection}
		if !s.inboxDirectionLive(ctx, target) || s.sourceKeepsInbox(ctx, w.snap.ExternalPath) {
			continue
		}
		dest := taskapp.NewRoutedCandidate(target, time.Time{}).Recipient()
		s.resolveExternalRecipient(ctx, assistantwire.ExternalRef{}, &dest, assistantwire.ExternalDeliveryAuto)
		if dest.Session != string(target.ID) || dest.Method == "feed" {
			s.logf("inbox: %s stays: no leader to give it to in direction %s", w.snap.ID, target.ID)
			continue
		}
		if err := s.commitRoute(ctx, w.it, w.route, dest); err != nil {
			if errors.Is(err, externalsourcestore.ErrOwnerHasInboxItem) {
				wait(w.it, w.route)
			}
			s.logf("inbox: %s stays: giving it to direction %s: %v", w.snap.ID, target.ID, err)
			continue
		}
		queued = true
	}
	if queued && !recoveryPass(ctx) { // the worker sends every receipt that is due: a recovery's own go with its next round
		s.wakeExternalInbox()
	}
}

// sourceKeepsInbox: the owner turned automatic routing off where the message comes from. One that cannot be read now is
// asked for again before the delivery (routedSelection), which waits for the answer.
func (s *Service) sourceKeepsInbox(ctx context.Context, path []assistantwire.ExternalRef) bool {
	store := s.externalInboxDB()
	if store == nil || len(path) == 0 {
		return false
	}
	config, err := store.ExternalRoutingConfiguration(ctx, path)
	if err != nil {
		return false
	}
	off, err := taskapp.AutomaticRoutingOff(path, config)
	return err == nil && off
}

// errRouteMoved: what the item holds, or who has it, changed since it was sorted.
var errRouteMoved = errors.New("it moved on since it was sorted")

// routeHolds judges the row storage has of an item, locked, before a route is written over it: it has to be the one the
// route was decided on (was). Another manager may have stored a newer message or the owner's own choice since, which
// memory here has not seen; it then follows the row. A row that is only behind what memory holds leaves memory alone.
func (b *inboxBook) routeHolds(id string, was, stored []byte) error {
	if len(stored) == 0 {
		return errRouteMoved
	}
	if sameRow(was, stored) {
		return nil
	}
	var before, now InboxItem
	if json.Unmarshal(was, &before) != nil || json.Unmarshal(stored, &now) != nil {
		return errRouteMoved
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if now.UpdatedAt.After(before.UpdatedAt) || now.Last == before.Last && !b.mayRoute(&now) {
		return errors.Join(errRouteMoved, &externalsourcestore.ExternalProjectionBlockedError{InboxID: id})
	}
	return errRouteMoved
}

// commitRoute stores, all or nothing, that dest takes an item's message: the row filed with it, the receipt of the
// delivery, and the claim on the source events, taken over the same cursor under the save lock (SaveRoutedInboxItem),
// and over the same row in storage (routeHolds). Not stored, the item is in the Inbox as sorted and its events are still
// any other route's to take.
func (s *Service) commitRoute(ctx context.Context, it *InboxItem, r inboxRoute, dest externalDelivery) error {
	store := s.externalInboxDB()
	if store == nil {
		return errNoInboxItem // nothing could deliver (inboxDirections shows no direction then)
	}
	b := &s.inbox
	err := errRouteMoved
	var event assistantwire.ExternalInboxEvent
	var source []assistantwire.ExternalInboxEvent
	var owner string
	var was []byte // the row the route was decided on, as storage should have it
	failed := s.commitInbox(ctx, inboxSave{what: "its direction", edit: func() ([]*InboxItem, []*inboxWrite) {
		if b.items[it.ID] != it || it.Last != r.of || !b.mayRoute(it) || b.hasPendingExternalCollectionLocked(it) || b.inDoubt(it.ID) {
			return nil, nil
		}
		err = nil
		now := time.Now()
		if was = itemState(it); b.ledgers[it] != nil {
			was = b.ledgers[it].row
		}
		wr := beginWrite(it)
		b.backfillExternalPath(it) // a row from before paths: the owner's rules are asked by it
		event = routedInboxEvent(it, r)
		source, owner = legacyInboxClaim(it, string(taskapp.RouterRuleID))
		it.ExternalRouteOf = it.Last
		b.applyHardRulePreRegistrationLocked(it, dest, event.EventID, it.Last, externalRuleDeliveryOp(dest.RuleID, event.EventID), true, now)
		b.file(it, now, DoneByRouted)
		b.settle(wr)
		return []*InboxItem{it}, []*inboxWrite{wr}
	}, write: func(row *db.InboxRow) error {
		if err == nil {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second) // the Inbox's other saves wait meanwhile
			defer cancel()
			holds := func(stored []byte) error { return b.routeHolds(it.ID, was, stored) }
			err = store.SaveRoutedInboxItem(ctx, *row, holds, event, source, owner, time.Now().UTC())
		}
		return err
	}})
	if errors.Is(err, errRouteMoved) {
		return err
	}
	if failed[it.ID] {
		return cmp.Or(err, errInboxNotPersisted)
	}
	return nil // storage has the row, so also what its transaction wrote, even when the answer was lost
}

// routedInboxEvent is the one delivery of an item's message to the direction the model chose. Its identity is its own,
// that of the record of who has the message (inbox_holder.go): the source event's may already stand for a watch's or a
// task's receipt. So are its words: the title of an event out of a batch was written by a model that had read all of it,
// other matters too, so its own text names it instead.
func routedInboxEvent(it *InboxItem, r inboxRoute) assistantwire.ExternalInboxEvent {
	event, record := inboxExternalUpdate(it), inboxMessage(it.ID, inboxVersion(it), it.ExternalPath)
	event.RoutedDirection = r.direction
	event.Key, event.EventID = record.Key, record.EventID
	own := cmp.Or(event.Summary, event.Payload)
	if r.unattributed {
		event.UnattributedMetadata, event.AttributedBody = true, r.body
		own = r.body
	}
	if it.Group != nil {
		event.Title = cleanExternalText(own, 120)
	}
	return event
}
