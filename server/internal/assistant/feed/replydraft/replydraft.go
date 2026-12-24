// Package replydraft is the reply drafts that wait in a task's conversation (docs/assistant/agent-work.md "Message
// drafts and task work"): the card an Inbox item's reply gets there, what the card says and offers when it is read, and
// what the owner decides on it: sent, not handled, or turned down with a reason, whose rewrite is a card of its own. The
// draft itself, its sending and the conversation that writes it are the Inbox's, reached through Host.
//
//persona:layer application
package replydraft

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// feedMessage is the feed's kind of a message card (the root's tasks.go): ref the Inbox item's id, body a MessageCard.
const feedMessage = "message"

// Item is one item of a conversation's feed, Card a message card's body.
type (
	Item = assistantwire.FeedItem
	Card = assistantwire.MessageCard
)

// Host is what the drafts take from the rest of the assistant. The root's tasks_messages.go implements it.
type Host interface {
	platform.Base

	// Append puts a card into conversation's feed under id and tells the apps, unless the feed has that id already
	// (looked for only when once) or its draft was dismissed (Fence, db.AppendDraftFeed). db.ErrFeedRewriteCame when the
	// card it rewrites has its rewrite.
	Append(ctx context.Context, id string, once bool, conversation, ref string, body Card) error
	// Tell has the apps told of a card that changed, by the goroutine that tells of the cards (Queue): it does not wait.
	Tell(id string)
	// FeedItem is one item by its id; nil when there is none.
	FeedItem(ctx context.Context, id string) (*Item, error)
	// Kept runs do with the feeds the assistant keeps without a database, by conversation, under their lock.
	Kept(do func(feeds map[string][]Item))
	// Hold takes the lock of a card's id, the one its Send, Don't handle and Reject with a reason share, and returns
	// what lets go of it.
	Hold(id string) func()

	// Task is the to-do a draft is about; false when there is none.
	Task(ctx context.Context, id string) (Task, bool, error)
	// Progress is the sessions of the to-do's agents, and whether every one of them could be read.
	Progress(ctx context.Context, todoID string) ([]proto.Session, bool)
	// Leads says whether conversation is a current direction's.
	Leads(ctx context.Context, conversation string) bool
	// Decided tells the to-do's readers that its decisions changed at at.
	Decided(ctx context.Context, todoID string, at time.Time)

	// InboxReady reads the Inbox into memory once; an error when it cannot be read.
	InboxReady(ctx context.Context) error
	// LastMessage is the version of the last message Inbox item id holds; "" when there is none.
	LastMessage(id string) string
	// SentAt is when the replies to the Inbox items ids that Persona sent went out, ClosedAt since when those that take
	// no reply from a card any more take none, by what is stored: a closing on its way there may not come about.
	SentAt(ctx context.Context, ids []string) map[string]time.Time
	ClosedAt(ctx context.Context, ids []string) map[string]time.Time
	// Instruct hands reason to the conversation that wrote itemID's reply, as said on card cardID, and returns once the
	// Inbox has stored it: nobody is told a reason that was not. refused is asked first, with the item as it is taken.
	Instruct(ctx context.Context, itemID, cardID, reason string, refused func(*Answered) error) error
	// StoreItem stores Inbox item id as it is now, and has its conversation told what it was not told yet.
	StoreItem(ctx context.Context, id string) error
	// RewriteAwaited is whether itemID's suggestion is version, written after the owner turned card's draft down.
	RewriteAwaited(itemID, card string, version int) bool
}

// Task is what the drafts read of a to-do.
type Task struct {
	origin    string // the conversation that opened it, where its cards are; "" for none
	done      bool
	direction string // the conversation of the direction it belongs to, if it is one (Host.Leads)
}

// TaskOf is a to-do opened from conversation origin. owners are the conversations it may belong to as a direction's, in
// the order of ownership ("" for none), before origin itself.
func TaskOf(origin string, done bool, owners ...string) Task {
	t := Task{origin: origin, done: done}
	for _, id := range append(owners, origin) {
		t.direction = cmp.Or(t.direction, strings.TrimSpace(id))
	}
	return t
}

// Component is the drafts' logic. It holds no state: the cards are the feed's, the replies the Inbox's.
type Component struct{ h Host }

// New is the drafts on h.
func New(h Host) *Component { return &Component{h} }

var (
	errNotFound  = errors.New("task reply card not found")
	errStale     = i18n.ErrEnglish("assistant-tasks.draft_changed")
	errNoRewrite = i18n.ErrEnglish("assistant-tasks.draft_rewrite_off")
	errNoStore   = errors.New("decisions need the hub's database")

	// ErrDismissed: the card was put away, and its draft is not sent.
	ErrDismissed = i18n.ErrEnglish("assistant-tasks.draft_dismissed")
	// ErrItemDone: the Inbox item takes no reply any more.
	ErrItemDone = errors.New("the draft's inbox item takes no reply any more")
)

// WriteError answers what a decision on a draft was refused for; false for any other error.
func WriteError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, errNotFound), errors.Is(err, db.ErrTodoNotFound):
		apierr.Write(w, http.StatusNotFound, err)
	case errors.Is(err, errStale):
		apierr.WriteBody(w, http.StatusConflict, map[string]any{"code": "task_draft_stale", "error": i18n.T(i18n.OfWriter(w), "assistant-tasks.draft_changed")})
	case errors.Is(err, errNoRewrite):
		apierr.WriteBody(w, http.StatusUnprocessableEntity, map[string]any{"code": "inbox_agent_off", "error": i18n.T(i18n.OfWriter(w), "assistant-tasks.draft_rewrite_off")})
	default:
		return false
	}
	return true
}

// state is what a stored card says became of it.
type state struct {
	SentAt      *time.Time `json:"sent_at"`
	SendingAt   *time.Time `json:"sending_at"`   // since when a reply is going out, until it is known what came of it (Sending)
	DismissalID string     `json:"dismissal_id"` // this card's Don't handle, never every future draft's for its item
	DismissedAt *time.Time `json:"dismissed_at"` // Don't handle, or its draft turned down, which leaves no dismissal id
	ChangedAt   *time.Time `json:"dismissal_updated_at"`
}

func stateOf(it Item) (s state) {
	_ = json.Unmarshal(it.Body, &s)
	return s
}

// settled is whether it asks nothing of the owner any more by what it says itself.
func (s state) settled() bool { return s.SentAt != nil || s.DismissedAt != nil }

// ChangedSince is whether a message card was sent, put away or brought back after since.
func ChangedSince(it Item, since time.Time) bool {
	s := stateOf(it)
	return it.Kind == feedMessage && (s.SentAt != nil && s.SentAt.After(since) || s.ChangedAt != nil && s.ChangedAt.After(since))
}

// fields is a stored card's body, for a change that keeps what it does not know.
func fields(raw json.RawMessage) map[string]json.RawMessage {
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil || body == nil {
		return map[string]json.RawMessage{}
	}
	return body
}

// Sent is whether card cardID, about Inbox item itemID, says its reply went out ("Send" on a card sends once);
// ErrDismissed when it was put away.
func (c *Component) Sent(ctx context.Context, cardID, itemID string) (bool, error) {
	card, err := c.h.FeedItem(ctx, cardID)
	if err != nil || card == nil || card.Kind != feedMessage || card.Ref != itemID {
		return false, err
	}
	s := stateOf(*card)
	if s.DismissedAt != nil {
		return false, ErrDismissed
	}
	return s.SentAt != nil, nil
}

// offers is what a waiting draft about t offers beside Send: asking in the direction's conversation only while that is
// a current one, by the ownership order of a task decision's (projection.DecisionCardWithDirection).
func (c *Component) offers(ctx context.Context, t Task) *proto.PendingCard {
	direction := t.direction
	if direction != "" && !c.h.Leads(ctx, direction) {
		direction = ""
	}
	return proto.ReplyDraftCard(direction)
}

// waiting is message card id as stored and the draft it keeps.
func (c *Component) waiting(ctx context.Context, id string) (*Item, Card, error) {
	var b Card
	card, err := c.h.FeedItem(ctx, id)
	if err != nil {
		return nil, b, err
	}
	if card == nil || card.Kind != feedMessage {
		return nil, b, errNotFound
	}
	if err := json.Unmarshal(card.Body, &b); err != nil {
		return nil, b, err
	}
	if b.TodoID == "" {
		return nil, b, errNotFound
	}
	return card, b, nil
}
