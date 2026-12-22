package assistant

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

// turnMayGoOnWait bounds the question: a node reads the end of a transcript for it.
const turnMayGoOnWait = 15 * time.Second

// errTurnUnread: whether the turn was refused cannot be told now (drainLogicalInput).
var errTurnUnread = errors.New("the record of the turn cannot be read now")

// turnUnreadWait is how long after it was queued a continuation still waits for that: what is queued behind it, the
// owner's input too, waits as long.
const turnUnreadWait = 5 * time.Minute

// turnMayGoOn is the one question asked right before anything goes into conversation sid by itself, or its turn goes on
// somewhere else: nil when it may. It is safetyrefusal.ErrRefused when the turn the conversation stood in at at (zero:
// its latest), or one after it, was refused for safety, and any other error while that cannot be told: nothing goes
// then either, until the caller's next try. The node reads the turn's record for the answer (nodeproto.MethodTurnRefused):
// a row, a list or what was known when the send was set up can be older than the record.
func (s *Service) turnMayGoOn(ctx context.Context, machine, sid string, at time.Time) error {
	segments := []logwire.Segment{{MachineID: machine, SessionID: sid}}
	var c *db.LogicalConversation
	if st, ok := s.store().(logicalConversationStore); ok {
		var err error
		if c, err = s.physicalLogicalConversation(ctx, st, machine, sid); err != nil {
			return err
		}
		if back := segmentsBack(c); len(back) > 0 {
			segments = back
		}
	}
	told, err := s.segmentsMayGoOn(ctx, c, segments, at)
	if err != nil || told {
		return err
	}
	if row, _ := s.session(ctx, machine, sid); safetyRefused(row) { // all there is to go by
		return safetyrefusal.ErrRefused
	}
	return nil
}

// switchedTurnMayGoOn is turnMayGoOn for the continuation a move of conversation c to a backup launcher sends: the turn
// it goes on with is the one that stood at at (zero: the last one) in the segment the switch leaves, and that is the
// active one again once the switch was taken back, or when it needed no new one. While the switch is under way the new
// segment answers for itself alone: the continuation is on its way there already, which would count as something said
// there (spokenIn) and have the one the switch leaves passed over.
func (s *Service) switchedTurnMayGoOn(ctx context.Context, c *db.LogicalConversation, at time.Time) error {
	segments := segmentsBack(c)
	if len(segments) > 0 && c.Switch != nil {
		if _, err := s.segmentsMayGoOn(ctx, c, segments[:1], at); err != nil {
			return err
		}
		segments = segments[1:]
	}
	_, err := s.segmentsMayGoOn(ctx, c, segments, at)
	return err
}

// segmentsBack is c's active segment and the ones before it, the latest first; none when it has no active one.
func segmentsBack(c *db.LogicalConversation) (back []logwire.Segment) {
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
func (s *Service) spokenIn(ctx context.Context, c *db.LogicalConversation, seg logwire.Segment) (bool, error) {
	if seg.FrozenEnd != nil {
		return *seg.FrozenEnd > 0, nil
	}
	st, ok := s.store().(logicalSegmentInputStore)
	if c == nil || !ok {
		return true, nil
	}
	return st.ConversationSegmentDispatched(ctx, c.MachineID, c.SessionID, seg.ID)
}

// segmentsMayGoOn asks the nodes of c's segments, the latest first, for the turn that stood at at, as far back as the one
// that had it; told is false when none has a record to say it by. One that had a transcript and answers not_found cannot
// be read now (errTurnUnread). That holds nothing up once a later one that never has a record was spoken in: the turn is
// taken for that one's, and the transcript before it can be gone for good (Claude Code keeps them for 30 days). What such
// an earlier one does say counts as ever.
func (s *Service) segmentsMayGoOn(ctx context.Context, c *db.LogicalConversation, segments []logwire.Segment, at time.Time) (told bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, turnMayGoOnWait)
	defer cancel()
	var ms int64
	if !at.IsZero() {
		ms = at.UnixMilli()
	}
	stoodLater := false
	for _, seg := range segments {
		raw, err := s.logicalPhysical(readOnlyPhysical(ctx), seg.MachineID, nodeproto.MethodTurnRefused, nodeproto.TurnRefusedParams{SessionID: nodeproto.TurnSessionID(seg.SessionID), AtMS: ms})
		if err != nil {
			code, _ := relayErrCode(err)
			switch {
			case unknownMethod(err):
				return false, nil // an older node
			case stoodLater:
				s.logf("turn record of %s/%s passed over, the conversation went on since: %v", seg.MachineID, short(seg.SessionID), err)
			case code != proto.CodeNotFound:
				return false, err
			case !keepsTranscript(seg):
				if stoodLater, err = s.spokenIn(ctx, c, seg); err != nil {
					return false, err
				}
			case seg.FrozenEnd != nil && *seg.FrozenEnd > 0:
				return false, errors.Join(errTurnUnread, err)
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
