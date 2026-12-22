//go:build !assistant_shard || assistant_models

package assistant

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/convswitch"
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// A conversation that moved to another launcher since the turn failed is asked about where that turn was, as far back as
// the session that had it.
func TestTurnMayGoOnAsksWhereTheTurnStood(t *testing.T) {
	r, _ := newLimitFallbackRig(t)
	ctx := t.Context()
	limitRow(r, "main-chat", usageLimitTurn(time.Now().Add(time.Hour)))
	r.s.limitFallbackTurnSettled(ctx, "server", "main-chat")
	conversationSwitchTestDrive(t, r.s, limitFallbackState(t, r.s).Batches[0].ID, map[string]string{"main-chat": convswitch.Switched})
	limitRow(r, "main-chat", func(row *proto.Session) { row.TurnError, row.TurnErrorKind = "", "" })

	none := errors.New("not_found")
	refused, stood, later := nodeproto.TurnRefused{Refused: true, Stood: true}, nodeproto.TurnRefused{Stood: true}, nodeproto.TurnRefused{}
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name        string
		now, before any // what the sessions it is on and was on answer
		want        error
	}{
		{"nothing was said on the new one", none, refused, safetyrefusal.ErrRefused},
		{"the new one began later", later, refused, safetyrefusal.ErrRefused},
		{"it stood on the new one", stood, refused, nil},
		{"refused on the new one", refused, stood, safetyrefusal.ErrRefused},
		{"neither was refused", later, stood, nil},
		{"neither has a record", none, none, errTurnUnread},
		{"what it stood on has none now", later, none, errTurnUnread},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r.f.answerNode(nodeproto.MethodTurnRefused, func(_ string, raw json.RawMessage) (any, error) {
				var p nodeproto.TurnRefusedParams
				if err := json.Unmarshal(raw, &p); err != nil || p.AtMS != at.UnixMilli() {
					t.Errorf("asked %s (%v), want the turn at %v", raw, err, at)
				}
				answer := tc.now
				if p.SessionID == "main-chat" {
					answer = tc.before
				}
				if answer == any(none) {
					return nil, &rpc.Error{Code: proto.CodeNotFound, Message: "no transcript"}
				}
				return answer, nil
			})
			if err := r.s.turnMayGoOn(ctx, "server", "main-chat", at); !errors.Is(err, tc.want) || (err == nil) != (tc.want == nil) {
				t.Errorf("may go on: %v, want %v", err, tc.want)
			}
		})
	}
}

// A continuation handed over once the switch is done names the turn that failed.
func TestLimitContinueAsksOfTheFailedTurn(t *testing.T) {
	r, _ := newLimitFallbackRig(t)
	ctx := t.Context()
	limitRow(r, "main-chat", usageLimitTurn(time.Now().Add(time.Hour)))
	r.s.limitFallbackTurnSettled(ctx, "server", "main-chat")
	conversationSwitchTestDrive(t, r.s, limitFallbackState(t, r.s).Batches[0].ID, map[string]string{"main-chat": convswitch.Switched})
	turn := r.f.answerTurn(turnFailed)
	at := time.Now().Add(-time.Hour)
	if err := r.s.limitContinueMayGo(ctx, "server", "main-chat", at); err != nil {
		t.Fatal(err)
	}
	var p nodeproto.TurnRefusedParams
	if err := json.Unmarshal([]byte(turn.of.Load().(string)), &p); err != nil || p.AtMS != at.UnixMilli() {
		t.Errorf("asked %+v (%v), want the turn at %v", p, err, at)
	}
}

// Only a session that had lines, of an engine whose transcripts its node keeps, is known to have one: any other goes on
// answering that there is none, and what waits for it would wait for good.
func TestATranscriptNotFoundIsUnreadWhereOneWas(t *testing.T) {
	r, _ := newLimitFallbackRig(t)
	r.f.answerTurn(turnUnrecorded)
	lines, none := 3, 0
	for _, tc := range []struct {
		name string
		seg  logwire.Segment
		want error
	}{
		{"left with lines on Claude Code", logwire.Segment{Engine: "claude", FrozenEnd: &lines}, errTurnUnread},
		{"left with lines on Codex", logwire.Segment{Engine: "codex", FrozenEnd: &lines}, errTurnUnread},
		{"left before anything was said", logwire.Segment{Engine: "claude", FrozenEnd: &none}, nil},
		{"the one it is on", logwire.Segment{Engine: "claude"}, nil},
		{"left with lines on a runtime", logwire.Segment{Engine: "agy|runtime:agy", FrozenEnd: &lines}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.seg.MachineID, tc.seg.SessionID, tc.seg.State = "server", "s", "active"
			c := &db.LogicalConversation{MachineID: "server", SessionID: "s", Segments: []logwire.Segment{tc.seg}}
			if err := r.s.switchedTurnMayGoOn(t.Context(), c, time.Now()); !errors.Is(err, tc.want) || (err == nil) != (tc.want == nil) {
				t.Errorf("may go on: %v, want %v", err, tc.want)
			}
		})
	}
}

// Only the record of the segment the turn stood in holds a send up. An earlier one can be gone for good (Claude Code
// deletes its transcripts after 30 days), and a runtime's session has none to say that the turn was its own.
func TestAnEarlierSegmentsRecordHoldsNothingUp(t *testing.T) {
	said, silent := movedSegment{"runtime-chat", runtimeEngine, true}, movedSegment{"runtime-chat", runtimeEngine, false}
	const goes, waits, stops = "goes", "waits", "stops"
	for _, tc := range []struct {
		name  string
		first turnWas // what the segment on Claude Code it began in answers; no other has a record
		to    []movedSegment
		want  string
	}{
		{"gone, said on the runtime it is on", turnUnrecorded, []movedSegment{said}, goes},
		{"unread, said on the runtime it is on", turnUnread, []movedSegment{said}, goes},
		{"gone, said on the runtime it left, on another runtime", turnUnrecorded, []movedSegment{said, {"next-chat", runtimeEngine, false}}, goes},
		{"gone, said on the runtime it left, on Claude Code", turnUnrecorded, []movedSegment{said, {"next-chat", "claude", false}}, goes},
		{"gone, nothing said on the runtime it is on", turnUnrecorded, []movedSegment{silent}, waits},
		{"unread, nothing said on the runtime it is on", turnUnread, []movedSegment{silent}, waits},
		{"gone, nothing said on Claude Code it is on", turnUnrecorded, []movedSegment{{"next-chat", "claude", false}}, waits},
		{"gone, nothing said on the runtime it left", turnUnrecorded, []movedSegment{silent, {"next-chat", runtimeEngine, false}}, waits},
		{"gone, as is the one on Claude Code it left after the runtime", turnUnrecorded, []movedSegment{said, {"next-chat", "claude", true}, {"last-chat", runtimeEngine, false}}, waits},
		{"refused, nothing said on the runtime it is on", turnRefusedSince, []movedSegment{silent}, stops},
		{"refused, nothing said on Claude Code it is on", turnRefusedSince, []movedSegment{{"next-chat", "claude", false}}, stops},
		{"refused, said on the runtime it is on", turnRefusedSince, []movedSegment{said}, stops},
		{"not refused, said on the runtime it is on", turnFailed, []movedSegment{said}, goes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := newLimitFallbackRig(t)
			conversationMoved(t, r.d, "server", "main-chat", tc.to...)
			r.f.answerTurns(turnUnrecorded, map[string]turnWas{"main-chat": tc.first})
			for _, at := range []time.Time{{}, time.Now().Add(-time.Hour)} {
				err, got := r.s.turnMayGoOn(t.Context(), "server", "main-chat", at), waits
				if err == nil {
					got = goes
				} else if errors.Is(err, safetyrefusal.ErrRefused) {
					got = stops
				}
				if got != tc.want {
					t.Errorf("of the turn at %v it %s (%v), want it %s", at, got, err, tc.want)
				}
			}
		})
	}
}
