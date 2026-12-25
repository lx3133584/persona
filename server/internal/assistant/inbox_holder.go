package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/startops"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// Who has the message an item holds, the owner's conversations or the direction the triage model chose, is one record in
// storage for each version of the item (externalsourcestore/inbox_holder.go). Whoever sends takes it first: the owner's
// hand-offs here, from a direction too, and the direction's delivery in takeForDirection. What memory or the item's row
// say decides nothing, and having taken it once does not either: the text may wait long until it goes out, in this
// manager or another. So the record is asked again right before a text goes to a computer (callDevice, logicalPhysical):
// inboxSend, its sendGate. The conversation's own queue is no computer: what waits there, as while the conversation
// changes models, did not leave, and is asked about when it does (withQueuedSendGate).

// inboxMessage names the record of the message item id holds at version (inboxVersion), from a source on path.
func inboxMessage(id, version string, path []assistantwire.ExternalRef) assistantwire.ExternalInboxEvent {
	key := inboxMessageKey(version)
	event := assistantwire.ExternalInboxEvent{Key: key, EventID: assistantwire.ExternalEventID("routed:" + key), InboxID: assistantwire.ExternalInboxItemID(id)}
	if len(path) > 0 {
		event.Ref = path[0]
	}
	return event
}

func inboxMessageKey(version string) string { return namedClientID("inbox router\n" + version) }

// inboxHandover is one hand-off of the owner's: the message item holds at version ("": now), what a conversation is sent
// about it, and op, the id of the request.
type inboxHandover struct {
	item, version, op string
	main              bool // to the main conversation, whichever it is
	to                SessionRef
	preset            assistantwire.InboxHandoffPresetID // the one-tap ask it is ("handle": Hand to Main Chat); "" typed, or an app from before the field
	text              string
	mention           bool // handoffReq.mention
}

// ownerTake is the record's entry for h. Hand to Main Chat goes once for a message, from whichever device: the button names
// itself. Only an app from before it did is known by its words, which its text ends with, after the message as it shows it.
// What the owner typed goes each time.
func (s *Service) ownerTake(ctx context.Context, h inboxHandover) assistantwire.InboxOwnerTake {
	take := assistantwire.InboxOwnerTake{Main: h.main, To: h.to.SessionID, At: time.Now().UTC()}
	if !h.main {
		return take
	}
	take.To = mainHandoffTarget(s.settings(ctx)).SessionID
	older := h.preset == "" && slices.ContainsFunc(i18n.Langs, func(l i18n.Lang) bool {
		return strings.HasSuffix(strings.TrimSpace(h.text), "\n\n"+i18n.T(l, "assistant-inbox_handoff.handle_ask"))
	})
	if older || h.preset == assistantwire.InboxHandoffPresetIDHandle {
		take.Preset = assistantwire.InboxHandoffPresetIDHandle
	}
	return take
}

// inboxSend is a text about the message of an Inbox item on its way to a conversation, in the context of the calls that
// bring it there. Its leaving goes on the message's record right before the call to the computer, or refuses it.
type inboxSend struct {
	s       *Service
	message assistantwire.ExternalInboxEvent // no Key: nothing routes it, and only the queued turn op is noted to leave
	op      string                           // the owner's hand-off that sends it; "": its direction is told
	take    assistantwire.InboxOwnerTake

	mu   sync.Mutex
	goes bool // the record lets it go
	left bool // and had no note that it left before
}

// inboxRelayOnce starts the once-only id of a relay about a receipt of the external inbox. After it comes the key of the
// routed receipt, so that the id says whose message it is, or the delivery's own.
const inboxRelayOnce = "external-inbox-"

// withQueuedSendGate has the text that waited in a conversation's own queue as clientMsgID asked about again when it
// tells a direction of its message. The id goes with it from queue to queue, so nothing else has to.
func (s *Service) withQueuedSendGate(ctx context.Context, clientMsgID string) context.Context {
	if key, ok := strings.CutPrefix(clientMsgID, proto.SegmentOnceIDPrefix+inboxRelayOnce); ok {
		return withSendGate(ctx, &inboxSend{s: s, message: assistantwire.ExternalInboxEvent{Key: key}})
	}
	return ctx
}

// queues: the direction's message only has to be the direction's still. The owner's hand-off is as good as sent, since
// that queue keeps it whatever becomes of this manager.
func (send *inboxSend) queues(ctx context.Context, method string) error {
	if send.op != "" {
		return send.leaves(ctx, method)
	}
	store := send.s.externalInboxDB()
	if store == nil {
		return nil
	}
	return store.InboxRouteQueues(ctx, send.message.Key, time.Now().UTC())
}

// inboxRouteHeld is why the routed message key is not its direction's now, if so (externalsourcestore.OwnerHolds).
func (s *Service) inboxRouteHeld(ctx context.Context, key string) error {
	store := s.externalInboxDB()
	if store == nil {
		return nil
	}
	took, err := store.InboxItemTakes(ctx, key)
	if err != nil {
		return err
	}
	return externalsourcestore.OwnerHolds(took)
}

// leaves asks whether it may still go to its conversation, and notes that it does. A try after a refusal (a start whose
// profile is corrected) is the same send.
func (send *inboxSend) leaves(ctx context.Context, method string) error {
	store := send.s.externalInboxDB()
	if store == nil || !conversationWrite(method) {
		return nil
	}
	send.mu.Lock()
	defer send.mu.Unlock()
	if send.goes {
		return nil
	}
	var err error
	if send.op != "" {
		send.left, err = store.InboxItemLeaves(ctx, send.message, send.op, send.take, time.Now().UTC())
	} else {
		send.left, err = store.InboxRouteLeaves(ctx, send.message.Key, time.Now().UTC())
	}
	send.goes = err == nil
	return err
}

// refused: the direction did not hear of the message after all. Of the owner's hand-off handingOver says so, by its last
// answer.
func (send *inboxSend) refused(ctx context.Context) {
	if send.op != "" {
		return
	}
	send.mu.Lock()
	defer send.mu.Unlock()
	if !send.left {
		return
	}
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := send.s.externalInboxDB().InboxRouteStayed(write, send.message.Key); err != nil {
		send.s.logf("inbox: a message its direction did not get stays noted as sent there: %v", err)
		return
	}
	send.goes, send.left = false, false
}

// handingOver runs send, which tells a conversation of the owner's what h names and says which it is, once the message is
// taken for it. take.As is the id to send under: h.op, or the one of an earlier tap on Hand to Main Chat. When that one
// has arrived (take.Arrived), there is nothing to send. When certainly nothing arrived, what h took is given back, and the
// direction that had the message has it again. After a send that arrived, or may have, it stays the owner's: the item is
// taken back from its route, for the owner to go on with, and the delivery worker ends the rest (endRoute). What was
// taken as its turn was queued stays the owner's too, however that turn ends. A manager that stops before it can say
// either leaves that to the next one (SettleInboxTakes).
func (s *Service) handingOver(ctx context.Context, h inboxHandover, send func(ctx context.Context, take assistantwire.InboxOwnerTake) (SessionRef, error)) error {
	b, store := &s.inbox, s.externalInboxDB()
	var path []assistantwire.ExternalRef
	b.mu.Lock()
	if it := b.items[h.item]; it != nil {
		h.version, path = cmp.Or(h.version, inboxVersion(it)), it.ExternalPath
	}
	b.mu.Unlock()
	going := &inboxSend{s: s, op: h.op}
	if store == nil || h.version == "" || h.mention { // nothing routes, or there is nothing to take
		_, err := send(withSendGate(ctx, going), assistantwire.InboxOwnerTake{As: h.op})
		return err
	}
	message := inboxMessage(h.item, h.version, path)
	take, err := store.TakeInboxItem(ctx, message, h.op, s.ownerTake(ctx, h))
	if err == nil {
		going.message, going.take = message, take
		var to SessionRef
		if to, err = send(withSendGate(ctx, going), take); err != nil {
			to = SessionRef{} // of a send in doubt, nobody can say where it is
		}
		if err == nil || sendInDoubt(err) || writeDelivered(err) != "none" {
			write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if noteErr := store.InboxItemSent(write, message.Key, h.op, to.MachineID, to.SessionID); noteErr != nil {
				s.logf("inbox: %s was handed over; its direction hears of it later: %v", h.item, noteErr)
			}
			if routeErr := s.takeBackFromRoute(write, h.item, message.EventID, ""); routeErr != nil {
				s.logf("inbox: %s was handed over; the worker takes it back from its route: %v", h.item, routeErr)
			}
			s.wakeExternalInbox()
			return err
		}
	}
	s.releaseInboxItem(ctx, h.item, message.Key, h.op, going.left)
	return err
}

// releaseInboxItem gives back what the hand-off op took, and lets the route that waited for it go on. left: its text went
// on the wire with this try, and did not arrive. That of an earlier try may have, which this one's failure does not undo.
func (s *Service) releaseInboxItem(ctx context.Context, id, key, op string, left bool) {
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.externalInboxDB().ReleaseInboxItem(write, key, op, left); err != nil {
		s.logf("inbox: %s was not handed over, and stays the owner's: %v", id, err)
		return
	}
	s.wakeExternalInbox()
	s.triageInbox(context.WithoutCancel(ctx))
}

// sentHandoff is the id the queued hand-off op of item id was sent under (InboxOwnerTake.As).
func (s *Service) sentHandoff(ctx context.Context, id, version, op string) string {
	b, store := &s.inbox, s.externalInboxDB()
	b.mu.Lock()
	if it := b.items[id]; it != nil {
		version = cmp.Or(version, inboxVersion(it))
	}
	b.mu.Unlock()
	if store == nil || version == "" {
		return op
	}
	took, err := store.InboxItemTakes(ctx, inboxMessageKey(version))
	if err != nil {
		return op
	}
	return cmp.Or(took[op].As, op)
}

// sendInDoubt: after err, nobody can say that nothing of what was sent arrived.
func sendInDoubt(err error) bool {
	return startResultUnknown(err) || nodeMayHaveTaken(err) || relayInDoubt(err)
}

// takeForDirection has the direction of a routed event take the message, before it is sent or queued, and marks the
// delivery in plan tried. The owner's hand-off that was first keeps it: ErrOwnerHasInboxItem.
func (s *Service) takeForDirection(ctx context.Context, store externalInboxStore, work assistantwire.ExternalInboxWork, plan *externalPlan, now time.Time) error {
	return store.TakeRoutedInboxItem(ctx, work.Key, plan, now, func(stored []byte) bool {
		var row InboxItem
		return json.Unmarshal(stored, &row) == nil && row.handedByOwner()
	})
}

// inboxMovedTool marks the word to a direction that the owner moved a message it was given to another conversation.
const inboxMovedTool = "inbox_moved"

// endRoute ends the direction's part in the message of a routed event, which the owner's hand-off has: the item is no
// longer filed with it, it cannot answer for it any more, and when it was told, it is told that too. One whose message
// did not leave yet never gets it, whichever manager's queue it is in (inboxSend). There is nothing to say then, unless
// its conversation showed the message as waiting (RoutedWaitsAt), from where it goes without having been sent. The word
// waits for its next message (relay_later.go): nobody is woken to do nothing. Each step may be taken again; the last one
// completes the receipt.
func (s *Service) endRoute(ctx context.Context, store externalInboxStore, work assistantwire.ExternalInboxWork, now time.Time) error {
	err := s.takeBackFromRoute(ctx, string(work.InboxID), work.EventID, work.Cursor)
	if err == nil && work.Plan != nil && work.Plan.Owner != nil && !(work.RoutedLeftAt.IsZero() && work.RoutedWaitsAt.IsZero()) {
		err = s.tellRouteMoved(ctx, work, *work.Plan.Owner)
	}
	if retry, err := s.inbox.pace.Route(work.Key, "revoke", err, now); err != nil {
		return errors.Join(err, store.SaveExternalInboxProgress(ctx, work.Key, retry, work.Plan, false))
	}
	return store.SaveExternalInboxProgress(ctx, work.Key, now, nil, true)
}

func (s *Service) tellRouteMoved(ctx context.Context, work assistantwire.ExternalInboxWork, had externalDelivery) error {
	key, sent := "assistant-inbox_handoff.moved", func(t assistantwire.InboxOwnerTake) bool { return t.Sent }
	answered := slices.ContainsFunc(slices.Collect(maps.Values(work.OwnerTook)), sent)
	for _, take := range work.OwnerTook {
		switch {
		case answered && !take.Sent: // still on its way: it may not go out
		case take.To == had.Session:
			return nil // the owner's own words went to the same conversation
		case take.Main:
			key = "assistant-inbox_handoff.moved_to_main"
		}
	}
	title, _ := s.inboxTitle(string(work.InboxID))
	l := s.lang(ctx)
	if _, ok := s.keepRelayLater(had.Session, relayMsg{
		From: inboxMovedTool, FromTitle: i18n.T(l, "assistant-conversations.inbox_notice_source"), Tool: inboxMovedTool,
		Text: i18n.T(l, key, i18n.Args{"title": title, "id": string(work.InboxID)}), At: time.Now().UTC(), OnceID: "inbox-moved-" + work.Key,
	}); !ok {
		return errRelayLaterUnavailable
	}
	s.publish(ctx)
	return nil
}

// inboxTitle is what a line to a conversation calls item id. there: the Inbox has it.
func (s *Service) inboxTitle(id string) (title string, there bool) {
	b := &s.inbox
	b.mu.Lock()
	defer b.mu.Unlock()
	it := b.items[id]
	if it == nil {
		return id, false
	}
	return cmp.Or(clip(oneLine(it.Title), 80), id), true
}

// saveOver stores a settled change of the delivery worker's to an item, but only over the row this manager last knew
// storage to hold. Another manager may have stored a newer one, with a hand-off of the owner's that this one would write
// over: that row stays, memory follows it, and the change is undone. The error has the worker look at the item again with
// its next try.
func (s *Service) saveOver(ctx context.Context, wr *inboxWrite, what string) error {
	store := s.externalInboxDB()
	if store == nil {
		if s.saveWrites(ctx, []*inboxWrite{wr}, what)[wr.it.ID] || wr.undone {
			return errInboxNotPersisted
		}
		return nil
	}
	b, id := &s.inbox, wr.it.ID
	var known inboxRowSum
	var was []byte
	failed := s.commitInbox(ctx, inboxSave{what: what, edit: func() ([]*InboxItem, []*inboxWrite) {
		known, was = wr.it.inStore, b.ledger(wr.it, itemState(wr.it)).row
		return []*InboxItem{wr.it}, []*inboxWrite{wr}
	}, write: func(row *db.InboxRow) error {
		if row == nil {
			return nil
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second) // the Inbox's other saves wait meanwhile
		defer cancel()
		return store.SaveInboxItemOver(ctx, *row, func(stored []byte) error {
			if len(stored) == 0 || known.is(stored) || sameRow(was, stored) {
				return nil
			}
			return &externalsourcestore.ExternalProjectionBlockedError{InboxID: id}
		})
	}})
	if failed[id] || wr.undone {
		return errInboxNotPersisted
	}
	return nil
}

// handoffTurns admits a turn that hands an item over with the item's message taken for it in the same transaction, so
// that no direction is told while the turn waits. Any other store, and any other turn, is st as it is. nil: the Inbox could
// not be read, so nobody can say whose the message is.
func (s *Service) handoffTurns(ctx context.Context, st startops.InteractiveStore, in *queuedInboxHandoff) startops.InteractiveStore {
	queue, ok := st.(inboxHandoffQueue)
	if !ok || in == nil {
		return st
	}
	if s.inboxReady(ctx) != nil {
		return nil
	}
	b := &s.inbox
	b.mu.Lock()
	it := b.items[in.Item]
	if it == nil || in.Version != inboxVersion(it) {
		b.mu.Unlock()
		return st // the turn takes what it finds, or refuses, when its time comes
	}
	message := inboxMessage(it.ID, in.Version, it.ExternalPath)
	b.mu.Unlock()
	return takingTurns{InteractiveStore: st, queue: queue, message: message, take: s.ownerTake(ctx, in.handover(""))}
}

type inboxHandoffQueue interface {
	EnqueueInboxHandoff(context.Context, db.AssistantTurn, assistantwire.ExternalInboxEvent, assistantwire.InboxOwnerTake) (*db.AssistantTurn, error)
}

type takingTurns struct {
	startops.InteractiveStore
	queue   inboxHandoffQueue
	message assistantwire.ExternalInboxEvent
	take    assistantwire.InboxOwnerTake
}

func (t takingTurns) EnqueueAssistantTurn(ctx context.Context, turn db.AssistantTurn) (*db.AssistantTurn, error) {
	return t.queue.EnqueueInboxHandoff(ctx, turn, t.message, t.take)
}
