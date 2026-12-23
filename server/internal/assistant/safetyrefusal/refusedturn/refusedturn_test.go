package refusedturn

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
)

type segments struct {
	started time.Time
	spoken  bool
}

func (s segments) ConversationSegmentDispatched(context.Context, string, string, string) (bool, error) {
	return s.spoken, nil
}
func (s segments) ConversationSegmentStartedAt(context.Context, string) (time.Time, error) {
	return s.started, nil
}

// A conversation refused in a transcript, now in a runtime's session that keeps none.
func TestARefusalBeforeARuntimesSession(t *testing.T) {
	moved := time.Now().Add(-time.Hour)
	left := 4
	c := &db.LogicalConversation{MachineID: "m", SessionID: "chat"}
	list := []logwire.Segment{
		{ID: "s2", MachineID: "m", SessionID: "two", Engine: "agy", Ordinal: 2},
		{ID: "s1", MachineID: "m", SessionID: "one", Engine: "claude", Ordinal: 1, FrozenEnd: &left},
	}
	for name, tc := range map[string]struct {
		st      any
		at      time.Time
		refused bool
	}{
		"a turn since the move":            {segments{moved, true}, moved.Add(time.Minute), false},
		"a turn before the move":           {segments{moved, true}, moved.Add(-time.Minute), true},
		"nothing said since the move":      {segments{moved, false}, moved.Add(time.Minute), true},
		"when the turn stood is not known": {segments{moved, true}, time.Time{}, true},
		"when it moved is not known":       {segments{time.Time{}, true}, moved.Add(time.Minute), true},
		"no store":                         {nil, moved.Add(time.Minute), true},
	} {
		t.Run(name, func(t *testing.T) {
			r := New(func(_ context.Context, _ string, p nodeproto.TurnRefusedParams) (json.RawMessage, error) {
				if p.SessionID == "one" {
					return json.Marshal(nodeproto.TurnRefused{Refused: true, Stood: true})
				}
				return nil, ErrNoRecord
			}, tc.st, t.Logf)
			if _, err := r.MayGoOn(t.Context(), c, list, tc.at); errors.Is(err, safetyrefusal.ErrRefused) != tc.refused {
				t.Errorf("got %v, refused should be %v", err, tc.refused)
			}
		})
	}
}

// Which refusal the latest turn ended on is told by the node's record alone.
func TestLatestStop(t *testing.T) {
	stop := proto.RefusalStop{ID: "turn-1", Category: "frontier_llm"}
	for name, tc := range map[string]struct {
		says   any
		err    error
		want   proto.RefusalStop
		unread bool
	}{
		"its record":               {says: nodeproto.TurnRefused{Refused: true, Stood: true, StopID: "turn-1", Category: "frontier_llm", MovedOn: nodeproto.TurnMovedOnNo}, want: stop},
		"it did not end on one":    {says: nodeproto.TurnRefused{Stood: true, MovedOn: nodeproto.TurnMovedOnNo}},
		"it moved on from it":      {says: nodeproto.TurnRefused{Refused: true, Stood: true, StopID: "turn-1", Category: "frontier_llm", MovedOn: nodeproto.TurnMovedOnYes}},
		"not whether it moved on":  {says: nodeproto.TurnRefused{Refused: true, Stood: true, StopID: "turn-1", Category: "frontier_llm"}, unread: true},
		"another word for it":      {says: nodeproto.TurnRefused{Refused: true, Stood: true, StopID: "turn-1", Category: "frontier_llm", MovedOn: "later"}, unread: true},
		"told by its words alone":  {says: nodeproto.TurnRefused{Refused: true, Stood: true, MovedOn: nodeproto.TurnMovedOnNo}, unread: true},
		"an older node":            {says: map[string]bool{"refused": true, "stood": true}, unread: true},
		"no turn at all":           {says: nodeproto.TurnRefused{MovedOn: nodeproto.TurnMovedOnNo}, unread: true},
		"no transcript":            {err: ErrNoRecord, unread: true},
		"it does not know of this": {err: ErrOldNode, unread: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := New(func(_ context.Context, machine string, p nodeproto.TurnRefusedParams) (json.RawMessage, error) {
				if machine != "m" || p != (nodeproto.TurnRefusedParams{SessionID: "one"}) {
					t.Errorf("asked %s of %+v", machine, p)
				}
				raw, _ := json.Marshal(tc.says)
				return raw, tc.err
			}, nil, t.Logf)
			if got, err := r.LatestStop(t.Context(), "m", "one"); got != tc.want || errors.Is(err, ErrUnread) != tc.unread || (err != nil) != tc.unread {
				t.Errorf("got %+v, %v", got, err)
			}
		})
	}
}
