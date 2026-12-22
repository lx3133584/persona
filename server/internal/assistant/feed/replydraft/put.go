package replydraft

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/db"
)

// IDOf is the one id of the card about to-do todoID for the reply that Inbox item itemID got at at, as its version-th:
// putting it in again after a failed write makes no second.
func IDOf(itemID string, version int, at time.Time, todoID string) string {
	raw, _ := json.Marshal([]any{itemID, version, at.UTC(), todoID})
	sum := sha256.Sum256(raw)
	return "feed_" + hex.EncodeToString(sum[:8])
}

func randomHex() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Put puts body's card, id for IDOf ("" for a reply that has none, whose card gets a new one), into the conversation
// that opened the task (none when the task is gone, or done unless it is the rewrite the owner waits for, rewrite_of).
// The feed alone says whether that rewrite came, with the card itself: a card that could not be stored was none, and the
// reply handed in again, or the next one, is what they wait for. Of drafts handed in at once it is the one that stands.
// An error is a card that should be there and could not be stored.
func (c *Component) Put(ctx context.Context, itemID, id string, body Card) error {
	once := id != ""
	id = cmp.Or(id, "feed_"+randomHex())
	defer c.h.Hold(id)()
	if !c.h.RewriteAwaited(itemID, body.RewriteOf, body.SuggestionVersion) {
		body.RewriteOf = ""
	}
	t, ok, err := c.h.Task(ctx, body.TodoID)
	if err != nil || !ok || t.origin == "" {
		return err
	}
	body.ProgressVersion, body.Card = c.progressVersion(ctx, body.TodoID), c.offers(ctx, t)
	for !t.done || body.RewriteOf != "" {
		err := c.h.Append(ctx, id, once, t.origin, itemID, body)
		if errors.Is(err, db.ErrFeedRewriteCame) { // a draft like any other
			body.RewriteOf = ""
			continue
		}
		if err != nil {
			c.h.Logf("task %s: message card: %v", body.TodoID, err)
		} else if _, closed := c.h.ClosedAt(ctx, []string{itemID})[itemID]; closed {
			c.h.Tell(id) // the item was closed as the card came, and the apps have it waiting
		}
		return err
	}
	return nil
}

// CardStore is the store that keeps a message card out by the same rule as Fence, with its insertion.
type CardStore interface {
	AppendDraftFeed(context.Context, db.FeedRow) (bool, error)
}

// Fence is the producer's fence where there is no database, by db.AppendDraftFeed's rule: whether card is not shown
// among feeds, or db.ErrFeedRewriteCame. The caller holds the feeds' lock (Host.Kept).
func Fence(feeds map[string][]Item, card Item) (hidden bool, err error) {
	var next Card
	_ = json.Unmarshal(card.Body, &next)
	dismissed, asked := false, false
	for _, list := range feeds {
		for _, old := range list {
			if old.Kind != feedMessage || old.Ref != card.Ref {
				continue
			}
			var b Card
			_ = json.Unmarshal(old.Body, &b)
			if next.RewriteOf != "" && b.RewriteOf == next.RewriteOf {
				return false, db.ErrFeedRewriteCame
			}
			dismissed = dismissed || b.DismissalID != "" && b.TodoID == next.TodoID && b.MessageVersion == next.MessageVersion &&
				(next.ProgressVersion == "" || b.ProgressVersion == next.ProgressVersion)
			asked = asked || old.ID == next.RewriteOf
		}
	}
	return dismissed && !asked, nil
}

// progressVersion changes with Agent output, not polling, read receipts or task-decision timestamps. Missing sessions
// fail closed: an offline Agent is not evidence of a new progress generation. No transcript text is exposed in the key.
func (c *Component) progressVersion(ctx context.Context, todoID string) string {
	type progress struct {
		Machine, Session, Last, Activity string
		Rev                              int64
		ActivityAt                       int64
	}
	agents, all := c.h.Progress(ctx, todoID)
	if !all {
		return ""
	}
	var rows []progress
	for _, a := range agents {
		r := progress{Machine: a.MachineID, Session: a.SessionID, Last: a.LastText, Activity: a.Activity, Rev: a.Rev}
		if a.ActivityAt != nil {
			r.ActivityAt = a.ActivityAt.UnixMicro()
		}
		rows = append(rows, r)
	}
	slices.SortFunc(rows, func(a, b progress) int {
		return cmp.Or(cmp.Compare(a.Machine, b.Machine), cmp.Compare(a.Session, b.Session))
	})
	raw, _ := json.Marshal(rows)
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}
