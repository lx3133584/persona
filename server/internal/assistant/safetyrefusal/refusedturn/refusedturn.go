// Package refusedturn asks the nodes of a conversation's segments whether the turn it stood in was refused for safety.
//
//persona:layer library
package refusedturn

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
)

// wait bounds the question: a node reads the end of a transcript for it.
const wait = 15 * time.Second

var (
	// ErrUnread: whether the turn was refused cannot be told now.
	ErrUnread = errors.New("the record of the turn cannot be read now")
	// ErrNoRecord and ErrOldNode are answers of ask: the node has no transcript of the session, or does not know
	// the question.
	ErrNoRecord = errors.New("no record of the session")
	ErrOldNode  = errors.New("the node does not know the question")
)

// Store is what tells which segment a turn was in (*db.DB); a store without it leaves that open.
type Store interface {
	ConversationSegmentDispatched(ctx context.Context, machine, session, segment string) (bool, error)
	ConversationSegmentStartedAt(ctx context.Context, segment string) (time.Time, error)
}

// Records are the nodes' records of turns.
type Records struct {
	ask   func(ctx context.Context, machine string, p nodeproto.TurnRefusedParams) (json.RawMessage, error)
	store any
	logf  func(format string, args ...any)
}

// New are the records that ask has machine's node answer from; store tells which segment a turn was in (Store).
func New(ask func(ctx context.Context, machine string, p nodeproto.TurnRefusedParams) (json.RawMessage, error), store any, logf func(format string, args ...any)) Records {
	return Records{ask, store, logf}
}

// Back is c's active segment and the ones before it, the latest first; none when it has no active one.
func Back(c *db.LogicalConversation) (back []logwire.Segment) {
	if c == nil {
		return nil
	}
	active, ok := c.Active()
	if !ok {
		return nil
	}
	for _, seg := range c.Segments {
		if seg.Ordinal <= active.Ordinal {
			back = append(back, seg)
		}
	}
	slices.SortFunc(back, func(a, b logwire.Segment) int { return b.Ordinal - a.Ordinal })
	return back
}

// keepsTranscript reports whether seg is of an engine whose transcripts its node reads itself. A runtime's session has
// none there at any time.
func keepsTranscript(seg logwire.Segment) bool {
	return seg.Engine == "claude" || seg.Engine == "codex"
}

// spokenIn reports whether anything was said in seg of c: a switch left it with lines, or it is the active one and was
// sent something. What cannot be verified counts as said.
func (r Records) spokenIn(ctx context.Context, c *db.LogicalConversation, seg logwire.Segment) (bool, error) {
	if seg.FrozenEnd != nil {
		return *seg.FrozenEnd > 0, nil
	}
	st, ok := r.store.(Store)
	if c == nil || !ok {
		return true, nil
	}
	return st.ConversationSegmentDispatched(ctx, c.MachineID, c.SessionID, seg.ID)
}

// startedBefore reports whether at is known to be no earlier than the switch that made seg.
func (r Records) startedBefore(ctx context.Context, seg logwire.Segment, at time.Time) bool {
	st, ok := r.store.(Store)
	if !ok || at.IsZero() {
		return false
	}
	started, err := st.ConversationSegmentStartedAt(ctx, seg.ID)
	return err == nil && !started.IsZero() && !at.Before(started)
}

// MayGoOn asks the nodes of c's segments, the latest first, for the turn that stood at at (zero: the latest), as far back
// as the one that had it; told is false when none has a record to say it by. One that had a transcript and answers
// ErrNoRecord cannot be read now (ErrUnread). That holds nothing up once a later one that never has a record was spoken
// in: the turn is taken for that one's, and the transcript before it can be gone for good (Claude Code keeps them for 30
// days). What such an earlier one does say counts as ever, unless the later one was there by at: the turn is known to be
// that one's then, and a refusal the conversation moved on from does not hold it.
func (r Records) MayGoOn(ctx context.Context, c *db.LogicalConversation, segments []logwire.Segment, at time.Time) (told bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var ms int64
	if !at.IsZero() {
		ms = at.UnixMilli()
	}
	stoodLater := false
	for _, seg := range segments {
		raw, err := r.ask(ctx, seg.MachineID, nodeproto.TurnRefusedParams{SessionID: nodeproto.TurnSessionID(seg.SessionID), AtMS: ms})
		if err != nil {
			switch {
			case errors.Is(err, ErrOldNode):
				return false, nil
			case stoodLater:
				r.logf("turn record of %s/%.8s passed over, the conversation went on since: %v", seg.MachineID, seg.SessionID, err)
			case !errors.Is(err, ErrNoRecord):
				return false, err
			case !keepsTranscript(seg):
				if stoodLater, err = r.spokenIn(ctx, c, seg); err != nil {
					return false, err
				}
				if stoodLater && r.startedBefore(ctx, seg, at) {
					return false, nil
				}
			case seg.FrozenEnd != nil && *seg.FrozenEnd > 0:
				return false, errors.Join(ErrUnread, err)
			}
			continue // nothing was written there, or it is not asked about
		}
		var turn nodeproto.TurnRefused
		if err := json.Unmarshal(raw, &turn); err != nil {
			return false, err
		}
		if turn.Refused {
			return true, safetyrefusal.ErrRefused
		}
		if turn.Stood {
			return true, nil
		}
	}
	return false, nil
}

// LatestStop is the refusal the latest turn of session, one node's own, ended on, by the node's record of it as it is
// now; the zero one when that turn did not end on a refusal, or the session does not stand on it any more: its user
// stopped it since, or it was given something to do. Its time is not part of the answer. ErrUnread when the node
// does not say which refusal it was, or whether the session moved on: an older one, or a turn whose words alone tell.
func (r Records) LatestStop(ctx context.Context, machine, session string) (proto.RefusalStop, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	raw, err := r.ask(ctx, machine, nodeproto.TurnRefusedParams{SessionID: nodeproto.TurnSessionID(session)})
	if err != nil {
		return proto.RefusalStop{}, errors.Join(ErrUnread, err)
	}
	var turn nodeproto.TurnRefused
	if err := json.Unmarshal(raw, &turn); err != nil {
		return proto.RefusalStop{}, errors.Join(ErrUnread, err)
	}
	if !turn.Stood || !turn.MovedOn.Valid() || turn.Refused != (turn.StopID != "") {
		return proto.RefusalStop{}, ErrUnread
	}
	if turn.MovedOn == nodeproto.TurnMovedOnYes {
		return proto.RefusalStop{}, nil
	}
	return proto.RefusalStop{ID: proto.RefusalStopID(turn.StopID), Category: turn.Category}, nil
}
