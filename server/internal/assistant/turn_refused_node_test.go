package assistant

import (
	"encoding/json"
	"errors"
	"sync/atomic"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// turnRecords answers what a send that goes by itself asks its node right before it goes: whether the turn was refused
// for safety (nodeproto.MethodTurnRefused, spelled out here: older code never asks).
type turnRecords struct {
	says  atomic.Value // turnWas
	asked atomic.Int64
	of    atomic.Value // the last question's parameters, a string
}

type turnWas string

const (
	turnRefusedSince turnWas = "refused" // the record came after the row was read
	turnFailed       turnWas = "failed"  // on something else
	turnUnread       turnWas = "unread"  // the node cannot say now
	turnUnrecorded   turnWas = "unrecorded"
	turnOldNode      turnWas = "old node"
)

func (f *fakeHub) answerTurn(was turnWas) *turnRecords { return f.answerTurns(was, nil) }

// answerTurns is answerTurn where the sessions in others answer for themselves.
func (f *fakeHub) answerTurns(was turnWas, others map[string]turnWas) *turnRecords {
	r := &turnRecords{}
	r.says.Store(was)
	r.of.Store("")
	f.answerNode("assistant.turn_refused", func(_ string, params json.RawMessage) (any, error) {
		r.asked.Add(1)
		r.of.Store(string(params))
		var p struct {
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		says, ok := others[p.SessionID]
		if !ok {
			says = r.says.Load().(turnWas)
		}
		switch says {
		case turnUnread:
			return nil, rpc.NotSent(errors.New("connection reset"))
		case turnUnrecorded:
			return nil, &rpc.Error{Code: proto.CodeNotFound, Message: "no transcript"}
		case turnOldNode:
			return nil, errors.New("unknown method assistant.turn_refused")
		case turnRefusedSince:
			return map[string]bool{"refused": true, "stood": true}, nil
		}
		return map[string]bool{"refused": false, "stood": true}, nil
	})
	return r
}
