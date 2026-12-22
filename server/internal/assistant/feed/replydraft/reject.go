package replydraft

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
)

// Turning a draft down with a reason (docs/assistant/agent-work.md "Rejecting a reply draft with a reason"): `instruct`
// on the item's suggestion, with the card it was said on. The words go to the conversation that wrote the draft, as
// they do from the Inbox, and the card leaves Needs you; what is written next is a new card.

// Answered is the Inbox item a draft answers, as it is when the draft is turned down.
type Answered struct {
	rewrites    bool // whether anybody would write another reply
	holds       func(version string) bool
	suggestions int
	card, words string    // the last rejection it was told of
	suggests    bool      // whether it has a suggestion now
	reply       *reply    // that suggestion, when it is a reply the draft may be
	confirmed   error     // why its last suggestion can no longer be turned down, nil when it can
	joined      time.Time // when a row merged into it last got a message
}

type reply struct {
	version int
	at      time.Time
	text    string
	bound   bool
}

// NewAnswered is an item with no suggestion now, suggestions counting those it has had. rewrites is whether anybody
// would write it another reply, and holds says whether the message of a version is still its last one.
func NewAnswered(rewrites bool, suggestions int, holds func(version string) bool) *Answered {
	return &Answered{rewrites: rewrites, suggestions: suggestions, holds: holds}
}

// Told notes the last draft of it that was turned down: by its card, and with which words.
func (a *Answered) Told(card, words string) { a.card, a.words = card, words }

// Suggests notes that it has a suggestion now, which is no draft of its own conversation for the message it is about
// unless Replies says so.
func (a *Answered) Suggests() { a.suggests = true }

// Replies notes that its suggestion is a reply of its own conversation's to the target it still has. bound is whether
// the suggestion keeps which message it answers.
func (a *Answered) Replies(version int, at time.Time, text string, bound bool) {
	a.suggests, a.reply = true, &reply{version, at, text, bound}
}

// Joined notes when a row merged into it got its last message, which leaves the item's own version as it is.
func (a *Answered) Joined(at time.Time) {
	if at.After(a.joined) {
		a.joined = at
	}
}

// Confirmed notes that its last suggestion was confirmed as it is: it went out, or doubt says that nobody can tell yet.
func (a *Answered) Confirmed(doubt error) { a.confirmed = cmp.Or(doubt, errStale) }

// errTold: the item has these very words for this card already, from a request whose answer was lost.
var errTold = errors.New("the draft was turned down with these words already")

// refused is why card cannot be turned down with reason, by what the item is as it is taken. errStale when it has moved
// on, to another suggestion, the same words included, or to a newer message: the reason is not about that.
func refused(card Item, b Card, reason string, it *Answered) error {
	if it.card == card.ID && it.words == reason {
		return errTold
	}
	if !it.rewrites {
		return errNoRewrite
	}
	current, written := false, card.At
	if g := it.reply; g != nil && g.at.Before(written) { // the card may come later, with the item's task
		written = g.at
	}
	switch g := it.reply; {
	case it.joined.After(written):
	case b.MessageVersion != "" && !it.holds(b.MessageVersion):
	case b.MessageVersion == "" && (g == nil || !g.bound): // nothing tells which message it answers
	case !it.suggests: // taken back, and nothing took its place: its conversation hears the words all the same
		// Nothing tells whether one came and went since a card from before suggestion_version, so that one is refused.
		current = b.SuggestionVersion != 0 && b.SuggestionVersion == it.suggestions
	case g == nil || g.text != b.Draft:
	case b.SuggestionVersion != 0:
		current = b.SuggestionVersion == g.version
	default: // a card from before suggestion_version: put in after its suggestion was made
		current = !g.at.After(card.At)
	}
	if !current {
		return errStale
	}
	return it.confirmed
}

// Reject hands reason to the conversation that wrote card's draft, then takes the card out of Needs you. The words are
// stored first, on the item with the card they were said on: a card is never put away with its reason lost, the
// conversation hears nothing a restart would forget, and the rewrite is known for one however soon it comes. A repeat
// after a lost answer finds what the first one did and only does the rest.
func (c *Component) Reject(ctx context.Context, itemID, cardID, reason string) error {
	defer c.h.Hold(cardID)()
	if err := c.h.InboxReady(ctx); err != nil {
		return err
	}
	card, b, err := c.waiting(ctx, cardID)
	switch {
	case err != nil:
		return err
	case card.Ref != itemID:
		return errNotFound
	case b.DismissedAt != nil && b.RejectReason == reasonText(reason):
		return nil
	case b.SentAt != nil || b.DismissedAt != nil:
		return errStale
	}
	if _, ok, err := c.h.Task(ctx, b.TodoID); err != nil {
		return err
	} else if !ok {
		return db.ErrTodoNotFound
	}
	if _, closed := c.h.ClosedAt(ctx, []string{itemID})[itemID]; closed {
		return ErrItemDone
	}
	err = c.h.Instruct(ctx, itemID, cardID, reason, func(it *Answered) error { return refused(*card, b, reason, it) })
	if errors.Is(err, errTold) {
		err = c.h.StoreItem(ctx, itemID) // the item may hold the words in memory alone
	}
	if err != nil {
		return err
	}
	return c.putAway(ctx, cardID, reason)
}

// putAway stores the rejection on the card, with its record among the task's decisions. It writes dismissed_at and no
// dismissal_id: with one, the rewrite of the same message at the same progress would be dropped (db.AppendDraftFeed).
// A card something else settled meanwhile stays as that left it.
func (c *Component) putAway(ctx context.Context, cardID, reason string) error {
	for range 2 { // another manager may have changed the card first
		card, b, err := c.waiting(ctx, cardID)
		if err != nil {
			return err
		}
		if b.SentAt != nil || b.DismissedAt != nil {
			return nil
		}
		body, at := fields(card.Body), now()
		body["dismissed_at"], _ = json.Marshal(at)
		body["reject_reason"], _ = json.Marshal(reasonText(reason))
		decision := c.decision(ctx, *card, b, reason, at)
		decision.Choice = i18n.T(c.h.Lang(ctx), "assistant-tasks.draft_decision_reject")
		changed, err := c.apply(ctx, card, body, decision, at)
		if err != nil {
			return err
		}
		if changed {
			c.decided(ctx, *card, b.TodoID, at)
			return nil
		}
	}
	return errStale
}
