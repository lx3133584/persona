package assistant

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/feed/replydraft"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
)

// The Inbox's half of the reply drafts in the tasks' conversations (feed/replydraft): the card of an item's reply, what
// the drafts ask of its item, and which processing turn was told why the owner turned a draft down.

// draftSource is what the other side wrote, as a processing turn was told it: the card of the reply that turn writes,
// whenever it is put in, quotes that and not what the item holds by then. Empty when nobody kept it; the card then quotes
// nothing.
type draftSource struct {
	Sender   string `json:"sender,omitempty"`
	Text     string `json:"text,omitempty"`
	Original string `json:"original,omitempty"`
	// Last is the version of the message that turn was told: the draft is one of that message, whatever came since.
	Last string `json:"last,omitempty"`
}

// draftSourceOf is what the item holds now, for the prompt or the note made of it under the same lock.
func draftSourceOf(it *InboxItem) draftSource {
	return draftSource{Sender: it.Sender, Text: clip(strings.TrimSpace(it.Preview), 400), Original: newMessagesText(it), Last: it.Last}
}

// newMessagesNote tells the item's conversation what the item holds now.
func newMessagesNote(it *InboxItem) inboxNote {
	return inboxNote{Name: prompts.NoteNewMessages, Context: it.Context, Source: draftSourceOf(it)}
}

// reads keeps what the turn that notes start is told. Without new messages among them it goes on from what its
// conversation was told before.
func (a *InboxAgent) reads(notes []inboxNote) {
	for _, n := range notes {
		if n.Name == prompts.NoteNewMessages {
			a.TurnSource = n.Source
		}
	}
}

// drafted is what a reply handed in now, by the turn under way, answers.
func (it *InboxItem) drafted() *draftSource {
	from := it.Agent.TurnSource
	from.Last = cmp.Or(from.Last, it.Last) // a turn from before Last was kept with it
	return &from
}

// draftCard is a message card to put in, with its id (replydraft.IDOf); "" for a reply from before draftSource, whose
// card, if it has one, has another.
type draftCard struct {
	MessageCard
	id string
}

// messageCardOf is the card for an item whose draft is about a task; nil when it is about none. Under b.mu.
func messageCardOf(it *InboxItem) *draftCard {
	if it.Agent == nil || it.Agent.TodoID == "" || it.Agent.Draft == "" {
		return nil
	}
	card := &draftCard{MessageCard: MessageCard{TodoID: it.Agent.TodoID, Source: it.Source, Account: it.AccountName, Chat: it.Title, Draft: it.Agent.Draft}}
	if g := currentSuggestion(it); g != nil && g.Kind == SuggestReply && g.Text == card.Draft {
		card.SuggestionVersion = g.Version
		if from := g.Drafted; from != nil {
			card.id = replydraft.IDOf(it.ID, g.Version, g.At, card.TodoID)
			card.MessageVersion, card.Sender, card.Text, card.Original = from.Last, from.Sender, from.Text, from.Original
		} else if g.SourceOf != "" && !replySuggestionTargetChanged(it, g) {
			// From before draftSource. The version stands, but not the text: a merged item takes in what its members get
			// without moving on, so nobody can tell what the draft answers, and the card quotes nothing.
			card.MessageVersion = it.Last
		}
	}
	if said := it.ReplyInstruction; said != nil && said.Turn != "" { // the feed says whether the rewrite came (Put)
		card.RewriteOf = said.Card
	}
	return card
}

// newMessagesText is what the item's draft answers, whole, as the conversation that wrote it read it: a Lark chat's new
// messages without the older ones around them, any other item's text as it is (a merged one's holds every member's).
func newMessagesText(it *InboxItem) string {
	text := inboxEventBody(it)
	if it.Source == "larkcli" && it.Group == nil && len(it.MergedFrom) == 0 {
		if _, current, ok := strings.Cut(text, larkCurrentMessages); ok {
			text, _, _ = strings.Cut(current, larkBackground)
		}
	}
	return strings.TrimSpace(text)
}

// saidOn notes on an instruction the card it was said on. One said in the Inbox leaves the card whose rewrite the
// instruction before it asked for.
func (e *InboxChainEntry) saidOn(card string, before *InboxChainEntry) {
	if card != "" {
		e.Card = card
	} else if before != nil {
		e.Card, e.Turn = before.Card, before.Turn
	}
}

// reasonIn is whether notes hold the reason of a card's rejection that no turn was told yet.
func (it *InboxItem) reasonIn(notes []inboxNote) bool {
	said := it.ReplyInstruction
	return said != nil && said.Card != "" && said.Turn == "" && slices.ContainsFunc(notes, func(n inboxNote) bool { return n.Card == said.Card })
}

// hears notes that turn is told the reason the owner turned a card's draft down with, when it is among notes. Only what
// is handed in from then on can be the rewrite: a turn already under way answers something else. Under b.mu.
func (it *InboxItem) hears(turn string, notes []inboxNote) {
	if it.reasonIn(notes) {
		it.toldTurn(turn)
	}
}

// unheard takes back hears for a turn that never started.
func (it *InboxItem) unheard(turn string) {
	if said := it.ReplyInstruction; said != nil && said.Turn == turn {
		it.toldTurn("")
	}
}

// toldTurn changes a copy: a write under way holds the instruction before.
func (it *InboxItem) toldTurn(turn string) {
	said := *it.ReplyInstruction
	said.Turn = turn
	it.ReplyInstruction = &said
}

// rejectDraftRoute is POST /api/v1/inbox/{id}/suggestion for a request that names a card; true when it has answered.
func (s *Service) rejectDraftRoute(w http.ResponseWriter, r *http.Request, in suggestionReq) (InboxItem, error, bool) {
	if in.Action != suggestInstruct {
		apierr.Write(w, http.StatusBadRequest, i18n.ErrEnglish("inbox-errors.suggestion_action"))
		return InboxItem{}, nil, true
	}
	if !fullRole(r) {
		return InboxItem{}, errAnswerOnly, false
	}
	id := r.PathValue("id")
	err := draftsOf(s).Reject(r.Context(), id, in.Card, strings.TrimSpace(*in.Text))
	switch {
	case errors.Is(err, replydraft.ErrItemDone):
		return InboxItem{}, errInboxItemDone, false
	case err != nil:
		return InboxItem{}, err, replydraft.WriteError(w, err)
	}
	b := &s.inbox
	b.mu.Lock()
	defer b.mu.Unlock()
	if it := b.items[id]; it != nil {
		return it.listed(), nil, false
	}
	return InboxItem{}, errNoInboxItem, false
}

// answeredByDraft is it as a draft that is turned down finds it. Under b.mu.
func (b *inboxBook) answeredByDraft(it *InboxItem, g *InboxSuggestion, enabled bool) *replydraft.Answered {
	stands := g != nil && !replySuggestionTargetChanged(it, g)
	out := replydraft.NewAnswered(enabled, it.SuggestSeq, func(version string) bool {
		// A turn may hand in what answers the message it was told when a newer one is there already.
		return it.holdsLast(version) || stands && g.Drafted != nil && g.Drafted.Last == version
	})
	for _, ref := range it.MergedFrom {
		if m := b.items[ref.ID]; m != nil && m.MergedInto == it.ID {
			m.arrived(time.Now())
			if at := m.MergedAt; !at.IsZero() && m.UpdatedAt.After(at) && m.ArrivedAt.After(at) { // written since, and taken in since
				out.Joined(m.ArrivedAt)
			}
		}
	}
	if said := it.ReplyInstruction; said != nil {
		out.Told(said.Card, said.Detail)
	}
	if g != nil {
		out.Suggests()
		if g.Kind == SuggestReply && !g.Handback && g.Conversation == nil && stands {
			out.Replies(g.Version, g.At, g.Text, g.SourceOf != "")
		}
	}
	if a := suggestionAttempt(it, it.SuggestSeq); a != nil && a.Status == suggestionSent {
		out.Confirmed(nil)
	} else if a != nil && a.Status != suggestionFailed {
		out.Confirmed(unknownSuggestionReply())
	}
	return out
}

func (h draftHost) Hold(id string) func() {
	h.s.inbox.cardSends.acquire(id)
	return func() { h.s.inbox.cardSends.release(id) }
}

func (h draftHost) InboxReady(ctx context.Context) error { return h.s.inboxReady(ctx) }

func (h draftHost) LastMessage(id string) (last string) {
	h.item(id, func(it *InboxItem) { last = it.Last })
	return last
}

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

func (h draftHost) Instruct(ctx context.Context, itemID, cardID, reason string, refused func(*replydraft.Answered) error) error {
	_, err := h.s.actOnSuggestion(ctx, itemID, suggestionReq{Action: suggestInstruct, Text: &reason, Card: cardID, refused: refused}, true)
	return err
}

func (h draftHost) StoreItem(ctx context.Context, id string) error {
	var stored *InboxItem
	h.item(id, func(it *InboxItem) { stored = it })
	if stored == nil {
		return errNoInboxItem
	}
	if h.s.saveInbox(ctx, []*InboxItem{stored})[id] {
		return errInboxNotPersisted
	}
	h.s.tellSoon(ctx, stored) // its conversation has not heard yet what was in memory alone
	return nil
}

func (h draftHost) RewriteAwaited(itemID, card string, version int) (awaited bool) {
	h.item(itemID, func(it *InboxItem) {
		said, g := it.ReplyInstruction, it.Suggestion
		awaited = said != nil && said.Card == card && g != nil && g.Version == version
	})
	return awaited
}
