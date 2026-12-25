// Package refusalstop tells the owner, once, that a conversation stopped on a safety refusal. The first one is told
// already, whatever its category: no conversation goes on by itself after it, in another segment or on another model.
//
// It goes by the state of a session (proto.Session.RefusalStop), not by the edge into it: a stop seen in the first list
// after a restart is told if nobody was told of it, and one already told is not told again. What was told is what the
// notifications log holds under the stop's own notification id; there is no other book. Nothing here answers the refused
// request or sends anything into the conversation.
//
// A stop that an earlier version took the conversation on from by itself (refusalcontinue) need not show on the row any
// more. Each of those left open is looked at once after a start (Component.Start): one the conversation clearly went on
// from, or a day old, is closed, and of any other the owner is told, once too often rather than not at all.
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
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal/refusalcontinue"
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
	// Unfinished is how many to-dos conversation session can work on now, 0 when that cannot be told.
	Unfinished(ctx context.Context, session string) int
	// Told is the notifications log, an error while it cannot be read.
	Told(ctx context.Context) ([]assistantwire.NotificationRecord, error)
	// Tell pushes n about machine's conversation sess, with its words as they may leave the conversation's space, and
	// records it in that log, handled by nobody yet. A push that reaches nobody may take another way to the owner, never
	// into the conversation: that note would run it again, onto the same refusal.
	Tell(ctx context.Context, machine string, sess proto.Session, n assistantwire.Notification)
}

// Earlier is what an earlier version did about a stop by itself (refusalcontinue.Records).
type Earlier interface {
	// Open are the stops it took a conversation on from that nobody has closed.
	Open(ctx context.Context) ([]refusalcontinue.Left, error)
	// WentOn reports whether it is clear, from the conversation's row (the zero one: not listed), that it went on from l.
	WentOn(ctx context.Context, l refusalcontinue.Left, sess proto.Session) bool
	// Close has no later manager look at l.
	Close(ctx context.Context, l refusalcontinue.Left) error
}

const (
	// tellWithin is how old a stop may be and still be news, as long as the outbox keeps a push.
	tellWithin = 24 * time.Hour
	// ringEvery is how often one conversation rings for this: work waking it again and again onto the same refusal is
	// recorded each time, and rings once.
	ringEvery  = 30 * time.Minute
	retryAfter = time.Minute
	callFor    = 30 * time.Second
	// listedWithin is how long after a start a conversation an earlier version took on may stay unlisted before it is
	// looked at without its row.
	listedWithin = 2 * time.Minute
)

// Component follows the stops of this process's lists. The zero value is ready.
type Component struct {
	mu   sync.Mutex
	seen map[proto.RefusalStopID]time.Time // the stops taken up here, by id: each is looked at once
	left []refusalcontinue.Left            // what an earlier version left open, until its conversation is listed or listedWithin is over
	tell sync.Mutex                        // one at a time: whether the next one rings goes by the last
}

// Tells reports whether sess stands on a stop this package tells of, so a turn's ordinary "finished" push is left out.
func Tells(sess proto.Session, now time.Time) bool {
	return safetyrefusal.Stopped(sess) && !sess.Archived && !donealert.CompletionChild(sess) &&
		(sess.Status != proto.StatusOffline || sess.Assistant || sess.StartedByPersona) && // not a history file's old stop
		now.Sub(sess.RefusalStop().At) < tellWithin
}

// Observe takes up the stops in list, machine's sessions as just listed. It never blocks.
func (c *Component) Observe(h Host, was Earlier, machine string, list []proto.Session) {
	c.listed(h, was, machine, list)
	now := time.Now()
	for i := range list {
		if sess := &list[i]; sess.RefusalStop() != nil && Tells(*sess, now) && c.take(sess.RefusalStop().ID, now) {
			session, stop := sess.SessionID, *sess.RefusalStop()
			time.AfterFunc(0, func() { c.after(h, was, h.SettleDelay(h.RunCtx()), machine, session, stop) }) // it may ask the hub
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

// Start looks once at every stop an earlier version left open: when its conversation is first listed, or listedWithin
// from now without it. Called once, as the manager starts to work; it never blocks.
func (c *Component) Start(h Host, was Earlier) {
	time.AfterFunc(0, func() {
		read := c.takeLeft(h, was)
		time.AfterFunc(listedWithin, func() {
			if !read {
				c.takeLeft(h, was)
			}
			c.mu.Lock()
			rest := c.left
			c.left = nil
			c.mu.Unlock()
			for _, l := range rest {
				c.look(h, was, l)
			}
		})
	})
}

// takeLeft reads what is open and looks at what is listed already; false when it cannot be read.
func (c *Component) takeLeft(h Host, was Earlier) bool {
	open, err := was.Open(h.RunCtx())
	if err != nil {
		h.Logf("refusal stop: could not read what an earlier version left: %v", err)
		return false
	}
	c.mu.Lock()
	c.left = slices.Clone(open)
	c.mu.Unlock()
	for _, l := range open {
		machine, session := l.Conversation()
		if sess, ok := h.Session(h.RunCtx(), machine, session); ok {
			c.listed(h, was, machine, []proto.Session{sess})
		}
	}
	return true
}

// listed has what an earlier version left of the conversations in list, machine's, looked at now.
func (c *Component) listed(h Host, was Earlier, machine string, list []proto.Session) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.left = slices.DeleteFunc(c.left, func(l refusalcontinue.Left) bool {
		on, session := l.Conversation()
		here := on == machine && slices.ContainsFunc(list, func(s proto.Session) bool { return s.SessionID == session && !s.LogicalPlaceholder })
		if here {
			time.AfterFunc(0, func() { c.look(h, was, l) })
		}
		return here
	})
}

// look is the one look at l: its owner is told unless the conversation went on, is archived, or stopped a day ago. Either
// way l is closed, once the telling is over: a manager that ends in between leaves it to the next one, and what was told
// is in the log.
func (c *Component) look(h Host, was Earlier, l refusalcontinue.Left) {
	c.tell.Lock()
	defer c.tell.Unlock()
	ctx, cancel := context.WithTimeout(h.RunCtx(), callFor)
	defer cancel()
	machine, session := l.Conversation()
	sess, ok := h.Session(ctx, machine, session)
	if !ok {
		sess = proto.Session{SessionID: session, Assistant: true} // that version took on no other kind
	}
	if h.RunCtx().Err() != nil {
		return // the next manager's
	}
	if time.Since(l.Stop().At) < tellWithin && !sess.Archived && !was.WentOn(ctx, l, sess) {
		_ = c.tellOnce(ctx, h, machine, sess, l.Stop(), true)
	}
	if err := was.Close(ctx, l); err != nil {
		h.Logf("refusal stop: could not close what an earlier version left: %v", err)
	}
}

func (c *Component) after(h Host, was Earlier, wait time.Duration, machine, session string, stop proto.RefusalStop) {
	time.AfterFunc(wait, func() {
		if h.RunCtx().Err() == nil && !c.settle(h, was, machine, session, stop) {
			c.after(h, was, retryAfter, machine, session, stop)
		}
	})
}

// settle has the owner told of stop if the conversation still stands on it and nobody was told. False: not known yet, to be
// tried again.
func (c *Component) settle(h Host, was Earlier, machine, session string, stop proto.RefusalStop) (done bool) {
	told, err := h.Told(h.RunCtx())
	if err != nil {
		h.Logf("refusal stop: could not read what was told: %v", err)
		return false
	}
	if tellsOf(told, stop.ID) {
		return true // the owner knows of it, and what comes next is theirs
	}
	c.tell.Lock()
	defer c.tell.Unlock()
	ctx, cancel := context.WithTimeout(h.RunCtx(), callFor)
	defer cancel()
	sess, ok := h.Session(ctx, machine, session)
	if !ok || !Tells(sess, time.Now()) || sess.RefusalStop().ID != stop.ID {
		c.drop(stop.ID) // it went on, or its row is away for a moment: a later list brings it back if it still stands
		return true
	}
	open, _ := was.Open(ctx) // unread, the notice only leaves out what that version had begun
	begun := slices.ContainsFunc(open, func(l refusalcontinue.Left) bool {
		on, of := l.Conversation()
		return on == machine && of == session && l.Stop().ID == stop.ID
	})
	return c.tellOnce(ctx, h, machine, sess, *sess.RefusalStop(), begun) == nil // its category can come with a later record
}

// tellsOf reports whether the notifications in told have the one of stop id.
func tellsOf(told []assistantwire.NotificationRecord, id proto.RefusalStopID) bool {
	name := notificationID(id)
	return slices.ContainsFunc(told, func(r assistantwire.NotificationRecord) bool { return r.ID == name })
}

// tellOnce tells the owner of conversation sess of stop unless the log has it. begun: an earlier version had begun to go
// on from it, and it is told even while the log cannot be read, under the id the hub drops a second push of.
func (c *Component) tellOnce(ctx context.Context, h Host, machine string, sess proto.Session, stop proto.RefusalStop, begun bool) error {
	skip, quiet := h.Audience(ctx, machine, sess)
	if skip {
		return nil
	}
	told, err := h.Told(ctx)
	if err != nil {
		h.Logf("refusal stop: could not read what was told: %v", err)
		if !begun {
			return err
		}
	}
	if tellsOf(told, stop.ID) {
		return nil
	}
	rang := slices.ContainsFunc(told, func(r assistantwire.NotificationRecord) bool {
		return r.Source == platform.CardSourceRefusalStop && r.PushLevel == assistantwire.LevelP0 && !r.DeliveryFailed &&
			string(r.MachineID) == machine && string(r.SessionID) == sess.SessionID && time.Since(r.At) < ringEvery
	})
	h.Tell(ctx, machine, sess, c.notice(ctx, h, machine, sess, stop, begun, !quiet && !rang))
	return nil
}

// notice says which conversation stopped, on what category, how many to-dos are left there and what its owner can do, and
// nothing of the request or the provider's words. A to-do's title can be the first words of a request: it stays out.
func (c *Component) notice(ctx context.Context, h Host, machine string, sess proto.Session, stop proto.RefusalStop, begun, rings bool) assistantwire.Notification {
	lang := h.Lang(ctx)
	body := i18n.T(lang, "push.refusal_stop_unknown")
	if stop.Category != proto.RefusalCategoryUnknown {
		body = i18n.T(lang, "push.refusal_stop", i18n.Args{"category": i18n.Verbatim(stop.Category)})
	}
	if begun {
		body = i18n.T(lang, "push.refusal_stop_earlier") + "\n" + body
	}
	next := "push.refusal_stop_agent"
	if sess.Assistant {
		next = "push.refusal_stop_chat"
		if n := h.Unfinished(ctx, sess.SessionID); n > 0 {
			body += "\n" + i18n.T(lang, "push.refusal_stop_todos", i18n.Args{"count": n})
		}
	}
	body += "\n" + i18n.T(lang, next)
	name := donealert.Title(sess)
	if sess.Title == "" && sess.Cwd == "" { // nobody lists it now
		name = i18n.T(lang, "assistant-conversation_segments.switch_expired_untitled")
	}
	title := "⚠️ " + i18n.T(lang, "push.refusal_stop_title", i18n.Args{"title": i18n.Verbatim(name)})
	id := string(notificationID(stop.ID))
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
