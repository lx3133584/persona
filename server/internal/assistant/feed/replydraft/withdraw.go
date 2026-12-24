package replydraft

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
)

var (
	// ErrNotTheirs: another conversation wrote the draft.
	ErrNotTheirs = errors.New("the draft belongs to another conversation")
	// ErrDecided: the owner sent the draft or put it away first, which stands.
	ErrDecided = errors.New("the draft was sent or put away already")
	// ErrSending: a reply to the draft's message began to go out, and nobody can say that it did not arrive.
	ErrSending = errors.New("a reply may have gone out already")
	// ErrNoDraft: there is no such card.
	ErrNoDraft = errNotFound
)

type withdrawnBefore struct{ reason string }

func (e withdrawnBefore) Error() string { return "the draft was withdrawn: " + e.reason }

// WithdrawnBefore is why the draft had been taken back already, when err is Withdraw's answer to that.
func WithdrawnBefore(err error) (reason string, ok bool) {
	e := withdrawnBefore{}
	ok = errors.As(err, &e)
	return e.reason, ok
}

// Withdraw takes back the draft card cardID for the conversation that wrote it (theirs), while the owner has not
// decided on it: the same lock as Send, and the same compare-and-replace as Don't handle, so one of them counts. The card
// is put away as a rejected one is, with dismissed_at and no dismissal_id (putAway): an app that does not know
// withdrawn_reason has it as put away, and its Send is refused. Withdrawn again it stays as it is (WithdrawnBefore).
func (c *Component) Withdraw(ctx context.Context, cardID, reason string, theirs func(Item) bool) error {
	defer c.h.Hold(cardID)()
	for range 2 { // another manager may have changed the card first
		card, b, err := c.waiting(ctx, cardID)
		switch {
		case err != nil:
			return err
		case !theirs(*card):
			return ErrNotTheirs
		case b.WithdrawnReason != "":
			return withdrawnBefore{b.WithdrawnReason}
		case b.SentAt != nil || b.DismissedAt != nil:
			return ErrDecided
		case stateOf(*card).SendingAt != nil:
			return ErrSending
		}
		body, at := fields(card.Body), now()
		body["dismissed_at"], _ = json.Marshal(at)
		body["withdrawn_reason"], _ = json.Marshal(reasonText(reason))
		decision := c.decision(ctx, *card, b, reason, at)
		decision.Source = db.DecisionAgent // the owner decided nothing
		decision.Choice = i18n.T(c.h.Lang(ctx), "assistant-tasks.draft_decision_withdraw")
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

// sendingStore keeps on the cards about an Inbox item that a reply to it is going out (db.MarkFeedSending).
type sendingStore interface {
	MarkFeedSending(ctx context.Context, kind, ref string, at time.Time) error
	ClearFeedSending(ctx context.Context, kind, ref string, at time.Time) error
}

// Sending records on the cards about Inbox item itemID that a reply to it is about to go out, from a card or not, as
// MarkSent then does that it did. The returned func takes that back, for a reply that certainly did not. Left there, as
// when no answer came or the manager stopped meanwhile, it says that one may have gone out.
func (c *Component) Sending(ctx context.Context, itemID string) (notSent func(), err error) {
	at := now()
	st, ok := c.h.Store().(sendingStore)
	if !ok {
		c.sending(itemID, func(s state) bool { return !s.settled() && s.SendingAt == nil }, &at)
		return func() {
			c.sending(itemID, func(s state) bool { return s.SendingAt != nil && s.SendingAt.Equal(at) }, nil)
		}, nil
	}
	if err := st.MarkFeedSending(ctx, feedMessage, itemID, at); err != nil {
		return nil, err
	}
	return func() {
		if err := st.ClearFeedSending(context.WithoutCancel(ctx), feedMessage, itemID, at); err != nil {
			c.h.Logf("inbox %s: the cards still say that a reply may have gone out: %v", itemID, err)
		}
	}, nil
}

// sending is MarkFeedSending and ClearFeedSending (nil at) where there is no database.
func (c *Component) sending(itemID string, which func(state) bool, at *time.Time) {
	c.h.Kept(func(feeds map[string][]Item) {
		for _, list := range feeds {
			for i, it := range list {
				if it.Kind != feedMessage || it.Ref != itemID || !which(stateOf(it)) {
					continue
				}
				body := fields(it.Body)
				if delete(body, "sending_at"); at != nil {
					body["sending_at"], _ = json.Marshal(at)
				}
				list[i].Body, _ = json.Marshal(body)
			}
		}
	})
}
