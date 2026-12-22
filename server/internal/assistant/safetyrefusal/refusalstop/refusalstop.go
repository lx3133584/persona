// Package refusalstop tells the owner, once, that a conversation stopped on a safety refusal.
//
// It goes by the state of a session (proto.Session.RefusalStop), not by the edge into it: a stop seen in the first list
// after a restart is told if nobody was told of it, and one already told is not told again. What was told is what the
// notifications log holds under the stop's own notification id; there is no other book. Nothing here answers the refused
// request or sends anything into the conversation.
//
//persona:layer application
package refusalstop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/donealert"
	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// Host is what the component needs of the assistant.
type Host interface {
	platform.Base
	// SettleDelay is how long a stop stays before it is told: a runtime that goes on by itself does so well within it.
	SettleDelay(ctx context.Context) time.Duration
	// Audience is who hears of machine's conversation sess: nobody (skip: a side exchange, an inbox agent, a private
	// meeting page), or the owner without a ring (quiet: muted).
	Audience(ctx context.Context, machine string, sess proto.Session) (skip, quiet bool)
	// Redacted is title and body as they may leave the conversation's space.
	Redacted(ctx context.Context, sess proto.Session, title, body string) (string, string)
	// Told is the notifications log, an error while it cannot be read.
	Told(ctx context.Context) ([]assistantwire.NotificationRecord, error)
	// Tell pushes n about machine's conversation sess and records it in that log, handled by nobody yet. A push that
	// reaches nobody may take another way to the owner, never into the conversation: that note would run it again, onto
	// the same refusal.
	Tell(ctx context.Context, machine string, sess proto.Session, n assistantwire.Notification)
}

const (
	// tellWithin is how old a stop may be and still be news, as long as the outbox keeps a push.
	tellWithin = 24 * time.Hour
	// ringEvery is how often one conversation rings for this: work waking it again and again onto the same refusal is
	// recorded each time, and rings once.
	ringEvery  = 30 * time.Minute
	retryAfter = time.Minute
	callFor    = 30 * time.Second
)

// Component follows the stops of this process's lists. The zero value is ready.
type Component struct {
	mu   sync.Mutex
	seen map[proto.RefusalStopID]time.Time // the stops taken up here, by id: each is looked at once
	tell sync.Mutex                        // one at a time: whether the next one rings goes by the last
}

// Tells reports whether sess stands on a stop this package tells of, so a turn's ordinary "finished" push is left out.
func Tells(sess proto.Session, now time.Time) bool {
	return safetyrefusal.Stopped(sess) && !sess.Archived && !donealert.CompletionChild(sess) &&
		(sess.Status != proto.StatusOffline || sess.Assistant || sess.StartedByPersona) && // not a history file's old stop
		now.Sub(sess.RefusalStop().At) < tellWithin
}

// Observe takes up the stops in list, machine's sessions as just listed. It never blocks.
func (c *Component) Observe(h Host, machine string, list []proto.Session) {
	now := time.Now()
	for i := range list {
		if sess := &list[i]; sess.RefusalStop() != nil && Tells(*sess, now) && c.take(sess.RefusalStop().ID, now) {
			session, id := sess.SessionID, sess.RefusalStop().ID
			time.AfterFunc(0, func() { c.after(h, h.SettleDelay(h.RunCtx()), machine, session, id) }) // it may ask the hub
		}
	}
}

// take reports whether stop id is new here.
func (c *Component) take(id proto.RefusalStopID, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.seen[id]; ok {
		return false
	}
	if c.seen == nil {
		c.seen = map[proto.RefusalStopID]time.Time{}
	}
	for old, at := range c.seen {
		if now.Sub(at) > 2*tellWithin {
			delete(c.seen, old)
		}
	}
	c.seen[id] = now
	return true
}

func (c *Component) drop(id proto.RefusalStopID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.seen, id)
}

func (c *Component) after(h Host, wait time.Duration, machine, session string, id proto.RefusalStopID) {
	time.AfterFunc(wait, func() {
		c.tell.Lock()
		defer c.tell.Unlock()
		ctx, cancel := context.WithTimeout(h.RunCtx(), callFor)
		defer cancel()
		if ctx.Err() == nil && !c.tellStop(ctx, h, machine, session, id) {
			c.after(h, retryAfter, machine, session, id)
		}
	})
}

// tellStop tells the owner of stop id if the conversation still stands on it and nobody was told. False: not known yet,
// to be tried again.
func (c *Component) tellStop(ctx context.Context, h Host, machine, session string, id proto.RefusalStopID) (done bool) {
	now := time.Now()
	sess, ok := h.Session(ctx, machine, session)
	if !ok || !Tells(sess, now) || sess.RefusalStop().ID != id {
		c.drop(id) // it went on, or its row is away for a moment: a later list brings it back if it still stands
		return true
	}
	skip, quiet := h.Audience(ctx, machine, sess)
	if skip {
		return true
	}
	told, err := h.Told(ctx)
	if err != nil {
		h.Logf("refusal stop: could not read what was told: %v", err)
		return false
	}
	name := notificationID(id)
	if slices.ContainsFunc(told, func(r assistantwire.NotificationRecord) bool { return r.ID == name }) {
		return true
	}
	rang := slices.ContainsFunc(told, func(r assistantwire.NotificationRecord) bool {
		return r.Source == platform.CardSourceRefusalStop && r.PushLevel == assistantwire.LevelP0 && !r.DeliveryFailed &&
			string(r.MachineID) == machine && string(r.SessionID) == session && now.Sub(r.At) < ringEvery
	})
	h.Tell(ctx, machine, sess, c.notice(ctx, h, machine, sess, !quiet && !rang))
	return true
}

// notice says which conversation stopped, on what category and what its owner can do, and nothing of the request or the
// provider's words.
func (c *Component) notice(ctx context.Context, h Host, machine string, sess proto.Session, rings bool) assistantwire.Notification {
	lang := h.Lang(ctx)
	body := i18n.T(lang, "push.refusal_stop_unknown")
	if r := sess.RefusalStop(); r.Category != proto.RefusalCategoryUnknown {
		body = i18n.T(lang, "push.refusal_stop", i18n.Args{"category": i18n.Verbatim(r.Category)})
	}
	title := "⚠️ " + i18n.T(lang, "push.refusal_stop_title", i18n.Args{"title": i18n.Verbatim(donealert.Title(sess))})
	title, body = h.Redacted(ctx, sess, title, body)
	id := string(notificationID(sess.RefusalStop().ID))
	n := assistantwire.Notification{ID: id, RelatedKey: id, Kind: assistantwire.NotifyPush, Subtitle: "Persona", DeviceID: machine,
		SessionID: sess.SessionID, Title: title, Body: body, Level: assistantwire.LevelP2, GateClass: assistantwire.PushGateSubscribed}
	if rings {
		// A stopped conversation does nothing until its owner comes: a lower level waits in a list nobody was told of.
		n.Level = assistantwire.LevelP0
	}
	return n
}

// notificationID names the one notification of stop id: the hub drops a second push of it and the log keeps one record.
func notificationID(id proto.RefusalStopID) assistantwire.NotificationID {
	sum := sha256.Sum256([]byte(id))
	return assistantwire.NotificationID("refusal_stop:" + hex.EncodeToString(sum[:12]))
}
