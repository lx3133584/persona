package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal/refusedturn"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
)

// errTurnUnread: whether the turn was refused cannot be told now (drainLogicalInput).
var errTurnUnread = refusedturn.ErrUnread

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
		if back := refusedturn.Back(c); len(back) > 0 {
			segments = back
		}
	}
	told, err := s.turnRecords().MayGoOn(ctx, c, segments, at)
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
// there and have the one the switch leaves passed over.
func (s *Service) switchedTurnMayGoOn(ctx context.Context, c *db.LogicalConversation, at time.Time) error {
	segments := refusedturn.Back(c)
	if len(segments) > 0 && c.Switch != nil {
		if _, err := s.turnRecords().MayGoOn(ctx, c, segments[:1], at); err != nil {
			return err
		}
		segments = segments[1:]
	}
	_, err := s.turnRecords().MayGoOn(ctx, c, segments, at)
	return err
}

func (s *Service) turnRecords() refusedturn.Records {
	return refusedturn.New(func(ctx context.Context, machine string, p nodeproto.TurnRefusedParams) (json.RawMessage, error) {
		raw, err := s.logicalPhysical(readOnlyPhysical(ctx), machine, nodeproto.MethodTurnRefused, p)
		if code, _ := relayErrCode(err); code == proto.CodeNotFound {
			err = errors.Join(refusedturn.ErrNoRecord, err)
		} else if unknownMethod(err) {
			err = refusedturn.ErrOldNode
		}
		return raw, err
	}, s.store(), s.logf)
}
