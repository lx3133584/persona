package replydraft

import (
	"context"
	"encoding/json"
	"slices"
	"time"
)

// MarkSent records on the cards about an inbox item put in by at that its reply went out (text: what it said; empty:
// not known) and tells the clients (tell), which draw them sent; the cards it changed. The inbox says when a reply went
// out. A card the owner put away was not what went out, a rejected one least of all: its rewrite was.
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
			c.h.Tell(ctx, it)
		}
	}
	return out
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
