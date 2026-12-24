package replydraft

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/feedwindow"
	"github.com/nwverse/persona/server/internal/db"
)

// MarkSent records on the cards about an inbox item put in by at that its reply went out (text: what it said; empty:
// not known) and has the clients told (tell), which draw them sent; the cards it changed. The inbox says when a reply
// went out. A card the owner put away was not what went out, a rejected one least of all: its rewrite was.
func (c *Component) MarkSent(ctx context.Context, itemID string, at time.Time, text string, tell bool) []Item {
	at = at.UTC()
	patch, _ := json.Marshal(struct {
		SentAt time.Time `json:"sent_at"`
		Sent   string    `json:"sent,omitempty"`
	}{at, text})
	var out []Item
	if st := c.h.Store(); st == nil {
		c.h.Kept(func(feeds map[string][]Item) {
			for _, list := range feeds {
				for i, it := range list {
					if it.Kind != feedMessage || it.Ref != itemID || it.At.After(at) || stateOf(it).settled() {
						continue
					}
					body := fields(it.Body)
					for k, v := range fields(patch) {
						body[k] = v
					}
					it.Body, _ = json.Marshal(body)
					list[i] = it
					out = append(out, it)
				}
			}
		})
	} else {
		rows, err := st.MarkFeedSent(ctx, feedMessage, itemID, at, patch)
		if err != nil {
			c.h.Logf("inbox %s: mark the cards sent: %v", itemID, err)
		}
		for _, r := range rows {
			out = append(out, Item{ID: r.ID, Conversation: r.Conversation, At: r.At, Kind: r.Kind, Ref: r.Ref, Body: r.Body})
		}
	}
	if tell {
		for _, it := range out {
			c.h.Tell(it.ID)
		}
	}
	return out
}

// unsentStore lists the cards about Inbox items that did not go out (db.UnsentMessageCards).
type unsentStore interface {
	UnsentMessageCards(ctx context.Context, itemIDs []string) ([]db.FeedRow, error)
}

// tellIn is how long it may take to find an item's cards, and to tell of one card. The reads take milliseconds, and the
// cards after it wait.
const tellIn = 3 * time.Second

// TellDue tells the apps of the cards that are due, as a read of the feed shows them now, with push, and returns those
// it could not tell of (Queue). Each has its own time: one that is slow leaves the others theirs.
func (c *Component) TellDue(ctx context.Context, due Due, push func(context.Context, Item) error) (left Due) {
	inTime := func(do func(context.Context) error) error {
		ctx, cancel := context.WithTimeout(ctx, tellIn)
		defer cancel()
		return do(ctx)
	}
	cards := due.cards
	for _, id := range slices.Sorted(maps.Keys(due.items)) {
		if err := inTime(func(ctx context.Context) error {
			about, err := c.about(ctx, []string{id})
			for _, id := range about {
				note(&cards, id)
			}
			return err
		}); err != nil {
			c.h.Logf("inbox: read the cards of item %s, closed or reopened: %v", id, err)
			note(&left.items, id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(cards)) {
		if err := inTime(func(ctx context.Context) error {
			card, err := c.h.FeedItem(ctx, id)
			if err != nil || card == nil {
				return err
			}
			return push(ctx, c.shown(ctx, *card))
		}); err != nil {
			c.h.Logf("card %s: tell of it: %v", id, err)
			note(&left.cards, id)
		}
	}
	return left
}

// about are the cards to tell of when storage holds the Inbox items itemIDs as closed now, or as open again. The write
// that stored an item marked its cards as changed for the next read of the feed (db.PutInboxItem); without a database
// that is done here. A card whose reply went out is left to MarkSent, which knows what it said.
func (c *Component) about(ctx context.Context, itemIDs []string) (ids []string, err error) {
	var cards []Item
	if st := c.h.Store(); st == nil {
		c.h.Kept(func(feeds map[string][]Item) {
			for _, list := range feeds {
				for i, it := range list {
					s := stateOf(it)
					if it.Kind != feedMessage || !slices.Contains(itemIDs, it.Ref) || s.SentAt != nil {
						continue
					}
					at := now()
					if s.ChangedAt != nil && s.ChangedAt.After(at) {
						at = *s.ChangedAt
					}
					body := fields(it.Body)
					body["dismissal_updated_at"], _ = json.Marshal(at)
					list[i].Body, _ = json.Marshal(body)
					cards = append(cards, list[i])
				}
			}
		})
	} else if us, ok := st.(unsentStore); ok {
		rows, err := us.UnsentMessageCards(ctx, itemIDs)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			cards = append(cards, Item{ID: r.ID, Kind: r.Kind, Ref: r.Ref, Body: r.Body})
		}
	}
	if len(cards) == 0 {
		return nil, nil
	}
	sent := c.h.SentAt(ctx, itemIDs)
	for _, it := range cards {
		if _, out := sent[it.Ref]; !out || stateOf(it).settled() {
			ids = append(ids, it.ID)
		}
	}
	return ids, nil
}

// refs are the Inbox items of the message cards among items that say nothing of what for, each once.
func refs(items []Item, skip func(state) bool) (ids []string) {
	for _, it := range items {
		if it.Kind == feedMessage && !slices.Contains(ids, it.Ref) && !skip(stateOf(it)) {
			ids = append(ids, it.Ref)
		}
	}
	return ids
}

// Waiting is the message cards that still wait for Send, by conversation, oldest first: not settled, not sent by the
// Inbox's record, and with an item that still takes a reply. It says what Show would, and writes nothing.
func (c *Component) Waiting(ctx context.Context) (map[string][]Item, error) {
	var items []Item
	if st := c.h.Store(); st == nil {
		c.h.Kept(func(feeds map[string][]Item) { items = slices.Concat(slices.Collect(maps.Values(feeds))...) })
	} else if reader, ok := st.(interface {
		FeedDrafts(context.Context) ([]db.FeedRow, error)
	}); ok {
		rows, err := reader.FeedDrafts(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			items = append(items, feedwindow.FeedItemOfRow(r))
		}
	}
	ids := refs(items, state.settled)
	if len(ids) == 0 {
		return nil, nil
	}
	sent, closed := c.h.SentAt(ctx, ids), c.h.ClosedAt(ctx, ids)
	out := map[string][]Item{}
	for _, it := range items {
		at, ok := sent[it.Ref]
		if _, filed := closed[it.Ref]; it.Kind == feedMessage && !stateOf(it).settled() && !filed && (!ok || at.Before(it.At)) {
			out[it.Conversation] = append(out[it.Conversation], it)
		}
	}
	return out, nil
}

// Show works out what the message cards among items say when they are read: a missing send time from the Inbox's send
// record, kept (settle), then what is stored nowhere (file).
func (c *Component) Show(ctx context.Context, items []Item) {
	c.settle(ctx, items)
	c.file(ctx, items)
}

// settle restores a missing send time from the Inbox's send record. A source reply only files the draft.
func (c *Component) settle(ctx context.Context, items []Item) {
	ids := refs(items, state.settled)
	if len(ids) == 0 {
		return
	}
	sent := c.h.SentAt(ctx, ids)
	for _, it := range items {
		at, ok := sent[it.Ref]
		if it.Kind != feedMessage || !ok || at.Before(it.At) || stateOf(it).settled() {
			continue
		}
		for _, m := range c.MarkSent(ctx, it.Ref, at, "", false) {
			for j := range items {
				if items[j].ID == m.ID {
					items[j] = m
				}
			}
		}
	}
}

// file works out what the message cards among items say when read, none of it stored: filed_at on one that does not say
// sent_at and whose item takes no reply any more (Host.ClosedAt: Done, Dismiss, read elsewhere, archived, merged),
// where Send is refused (inbox_item_done), so the apps hide it (moved back to the inbox, the card offers Send again);
// and on one that waits, what it offers now (offers). Only a waiting card is asked about, so only it carries the whole
// message (original).
func (c *Component) file(ctx context.Context, items []Item) {
	ids := refs(items, func(s state) bool { return s.SentAt != nil })
	var closed map[string]time.Time
	if len(ids) > 0 {
		closed = c.h.ClosedAt(ctx, ids)
	}
	for i, it := range items {
		if it.Kind != feedMessage {
			continue
		}
		body, s := fields(it.Body), stateOf(it)
		at, filed := closed[it.Ref]
		if s.settled() || filed {
			delete(body, "original")
			if filed && s.SentAt == nil {
				body["filed_at"], _ = json.Marshal(at.UTC())
			}
		} else {
			var id string
			_ = json.Unmarshal(body["todo_id"], &id)
			t, _, _ := c.h.Task(ctx, id)
			body["card"], _ = json.Marshal(c.offers(ctx, t))
		}
		items[i].Body, _ = json.Marshal(body)
	}
}
