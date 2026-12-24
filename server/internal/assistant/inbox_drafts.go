package assistant

import (
	"context"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/feed/replydraft"
)

// The Inbox's half of the reply drafts in the tasks' conversations (feed/replydraft): what the drafts ask of its items, and
// what their cards hear of them.

func (h draftHost) Hold(id string) func() {
	h.s.inbox.cardSends.acquire(id)
	return func() { h.s.inbox.cardSends.release(id) }
}

func (h draftHost) InboxReady(ctx context.Context) error { return h.s.inboxReady(ctx) }

// item runs do with Inbox item id under b.mu, unless there is none.
func (h draftHost) item(id string, do func(it *InboxItem)) {
	b := &h.s.inbox
	b.mu.Lock()
	defer b.mu.Unlock()
	if it := b.items[id]; it != nil {
		do(it)
	}
}

func (h draftHost) SentAt(ctx context.Context, ids []string) map[string]time.Time {
	return h.s.inboxSentAt(ctx, ids)
}

// ClosedAt is since when the items were filed, or merged into another row (a member has no filing of its own; its
// survivor stands for it). The one rule for what a card says when read and for what may still be done on it.
func (h draftHost) ClosedAt(ctx context.Context, ids []string) map[string]time.Time {
	out := h.s.inboxFiledAt(ctx, ids)
	for _, id := range ids {
		if _, filed := out[id]; filed {
			continue
		}
		h.item(id, func(it *InboxItem) {
			if h.s.inbox.kept(it).open() {
				return
			}
			out[id] = it.UpdatedAt
			if survivor := h.s.inbox.items[it.MergedInto]; survivor != nil {
				for _, e := range survivor.Chain {
					if e.Kind == ChainMerged {
						out[id] = e.At // the last one
					}
				}
			}
		})
	}
	return out
}

// inboxCards is what the drafts' cards have to hear of the Inbox's rows: which items storage holds as closed, or as open
// again. closed is under inboxBook.mu.
type inboxCards struct {
	replydraft.Queue
	closed map[string]bool // the items in memory whose rows are closed
}

// follow notes that storage holds item id, closed or open. Whoever calls it wakes the telling (tellCards).
func (c *inboxCards) follow(id string, closed bool) {
	if c.closed[id] != closed {
		c.know(id, closed)
		c.Item(id)
	}
}

// know is follow for an item whose cards have nothing to hear: it was just read.
func (c *inboxCards) know(id string, closed bool) {
	if c.closed == nil {
		c.closed = map[string]bool{}
	}
	if c.closed[id] = closed; !closed {
		delete(c.closed, id)
	}
}

// tellCards has the apps told of the cards that are due (replydraft.Queue).
func (s *Service) tellCards() {
	s.inbox.cards.Wake(func(due replydraft.Due) replydraft.Due {
		return draftsOf(s).TellDue(s.runCtx(), due, draftHost{s, s}.push)
	})
}

func (h draftHost) Tell(id string) {
	h.s.inbox.cards.Card(id)
	h.s.tellCards()
}
