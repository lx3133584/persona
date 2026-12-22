package replydraft

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// reasonMax is the most runes of a draft or a reason a decision keeps (the root's decisionTextMax).
const reasonMax = 4000

func reasonText(s string) string { return textfmt.Clip(strings.TrimSpace(s), reasonMax) }

// now is now as Postgres keeps it (microseconds), so the order checks compare what was stored.
func now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

// Routes registers what the owner does on a message card besides sending it, each with its handler.
func (c *Component) Routes(handle func(pattern string, fn http.HandlerFunc)) {
	handle("POST /api/v1/assistant/feed/{id}/dismiss", func(w http.ResponseWriter, r *http.Request) { c.serve(w, r, false) })
	handle("POST /api/v1/assistant/feed/{id}/undo-dismiss", func(w http.ResponseWriter, r *http.Request) { c.serve(w, r, true) })
}

func (c *Component) serve(w http.ResponseWriter, r *http.Request, undo bool) {
	if !requestrole.Full(r) {
		apierr.Write(w, http.StatusForbidden, errors.New("read-only role cannot modify drafts"))
		return
	}
	var in struct {
		Draft       *string `json:"draft"`
		DismissalID string  `json:"dismissal_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		apierr.Write(w, http.StatusBadRequest, err)
		return
	}
	if !undo && in.Draft == nil || undo && in.DismissalID == "" {
		apierr.Write(w, http.StatusBadRequest, errors.New("draft or dismissal_id is required"))
		return
	}
	if undo {
		in.Draft = nil
	} else {
		in.DismissalID = ""
	}
	item, err := c.decide(r.Context(), r.PathValue("id"), in.Draft, in.DismissalID)
	switch {
	case err != nil && WriteError(w, err):
	case err != nil:
		apierr.Write(w, http.StatusServiceUnavailable, err)
	default:
		out := map[string]any{"item": item}
		if !undo {
			out["dismissal_id"] = stateOf(item).DismissalID
		}
		apierr.WriteJSON(w, out)
	}
}

// decide records only the user's decision on this immutable draft version.
// It neither files the inbox item nor sends, stops, closes or completes its task. Declining sends nothing, so it is
// taken whatever became of the item; Undo needs one that can still be replied to (Host.ClosedAt).
func (c *Component) decide(ctx context.Context, id string, draft *string, undoID string) (Item, error) {
	defer c.h.Hold(id)() // the same lock as Send: a dismissed card cannot send from a stale page
	if err := c.h.InboxReady(ctx); err != nil {
		return Item{}, err
	}
	for range 2 { // another manager may have committed the same decision first
		card, b, err := c.waiting(ctx, id)
		if err != nil {
			return Item{}, err
		}
		if draft != nil && *draft != b.Draft || b.SentAt != nil {
			return Item{}, errStale
		}
		if _, closed := c.h.ClosedAt(ctx, []string{card.Ref})[card.Ref]; closed && undoID != "" {
			return Item{}, errStale
		}
		if undoID == "" && b.DismissedAt != nil {
			return c.shown(ctx, *card), nil
		}
		if undoID != "" && b.DismissalID != undoID {
			return Item{}, errStale
		}
		body, at := fields(card.Body), now()
		if _, ok, err := c.h.Task(ctx, b.TodoID); err != nil {
			return Item{}, err
		} else if !ok {
			return Item{}, db.ErrTodoNotFound
		}
		// The immutable card's generation, not current Agent activity, is what
		// the user is declining. Only legacy cards need a baseline established.
		if undoID == "" && b.ProgressVersion == "" {
			body["progress_version"], _ = json.Marshal(c.progressVersion(ctx, b.TodoID))
		}
		if last := c.h.LastMessage(card.Ref); undoID == "" && b.MessageVersion == "" && last != "" {
			body["message_version"], _ = json.Marshal(last)
		}
		decision := c.decision(ctx, *card, b, b.Draft, at)
		if undoID == "" {
			body["dismissal_id"], _ = json.Marshal(decision.ID)
			body["dismissed_at"], _ = json.Marshal(at)
			decision.Choice = i18n.T(c.h.Lang(ctx), "assistant-tasks.draft_decision_ignore")
		} else {
			delete(body, "dismissal_id")
			delete(body, "dismissed_at")
			decision.SupersedesID = undoID
			decision.Choice = i18n.T(c.h.Lang(ctx), "assistant-tasks.draft_decision_undo")
			// Postgres compares decision timestamps at microsecond precision.
			if changed := b.DismissalUpdatedAt; changed != nil && !at.After(*changed) {
				at = changed.Add(time.Microsecond)
				decision.CreatedAt = at
			}
		}
		changed, err := c.apply(ctx, card, body, decision, at)
		if err != nil {
			return Item{}, err
		}
		if changed {
			return c.decided(ctx, *card, b.TodoID, at), nil
		}
	}
	return Item{}, errStale
}

// decision is the record, among the task's decisions, of one the owner made on card at at.
func (c *Component) decision(ctx context.Context, card Item, b Card, reason string, at time.Time) db.TodoDecisionRow {
	return db.TodoDecisionRow{ID: "dec_" + randomHex(), TodoID: b.TodoID, Source: db.DecisionCard,
		SourceSession: card.Conversation, SourceMessage: "draft:" + card.ID + ":" + randomHex(), CreatedAt: at,
		Question: i18n.T(c.h.Lang(ctx), "assistant-tasks.draft_decision_question"), Reason: reasonText(reason)}
}

// shown is card as a feed read shows it.
func (c *Component) shown(ctx context.Context, card Item) Item {
	items := []Item{card}
	c.file(ctx, items)
	return items[0]
}

// decided tells the clients about a card whose decision was stored, and returns the card as they see it.
func (c *Component) decided(ctx context.Context, card Item, todoID string, at time.Time) Item {
	card = c.shown(ctx, card)
	c.h.Tell(ctx, card)
	c.h.Decided(ctx, todoID, at)
	return card
}

// decisionStore is optional for older test stores; a configured store lacking
// atomic audit support fails closed rather than acknowledging an unrecorded choice.
type decisionStore interface {
	ApplyFeedDecision(context.Context, db.FeedRow, json.RawMessage, db.TodoDecisionRow, time.Time) (bool, error)
}

// apply stores body as card's, with the record of the decision; false when the card is not as it was read any more.
func (c *Component) apply(ctx context.Context, card *Item, body map[string]json.RawMessage, decision db.TodoDecisionRow, at time.Time) (changed bool, err error) {
	before := *card
	body["dismissal_updated_at"], _ = json.Marshal(at)
	raw, err := json.Marshal(body)
	if err != nil {
		return false, err
	}
	if st := c.h.Store(); st != nil {
		ds, ok := st.(decisionStore)
		if !ok {
			return false, errNoStore
		}
		changed, err = ds.ApplyFeedDecision(ctx, db.FeedRow{ID: before.ID, Conversation: before.Conversation, At: before.At,
			Kind: before.Kind, Ref: before.Ref, Body: before.Body}, raw, decision, at)
	} else {
		c.h.Kept(func(feeds map[string][]Item) { changed = applyKept(feeds[before.Conversation], before, raw, decision) })
	}
	if changed {
		card.Body = raw
	}
	return changed, err
}

// applyKept is ApplyFeedDecision's compare-and-replace rule where there is no database. Only Undo requires the latest
// card; dismissing an older card cannot change a new one.
func applyKept(feed []Item, before Item, body json.RawMessage, decision db.TodoDecisionRow) bool {
	for _, it := range feed {
		if decision.SupersedesID != "" && it.Kind == feedMessage && it.Ref == before.Ref &&
			(it.At.After(before.At) || it.At.Equal(before.At) && it.ID > before.ID) {
			return false
		}
	}
	for i, it := range feed {
		if it.ID == before.ID && string(it.Body) == string(before.Body) {
			feed[i].Body = body
			return true
		}
	}
	return false
}
