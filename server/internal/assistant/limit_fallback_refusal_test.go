//go:build !assistant_shard || assistant_models

package assistant

import (
	"encoding/json"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/convswitch"
	"github.com/nwverse/persona/server/internal/assistant/models"
)

// A turn moved to a backup launcher for its limit can turn out refused for safety while its continuation waits for the
// switch: the backup is not asked for it again, the conversation comes back, and what its owner sent meanwhile goes on.
func TestLimitFallbackLeavesATurnRefusedMeanwhile(t *testing.T) {
	const id = "main-chat"
	for _, tc := range []struct {
		name    string
		was     turnWas
		outcome string
		backup  int // what the backup was sent
	}{
		{"its record is written", turnRefusedSince, convswitch.Refused, 0},
		{"nothing says so", turnFailed, convswitch.Switched, 1},
		{"its node is an older one", turnOldNode, convswitch.Switched, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sends := newLimitFallbackRig(t)
			ctx := t.Context()
			limitRow(r, id, usageLimitTurn(time.Now().Add(time.Hour)))
			r.s.limitFallbackTurnSettled(ctx, "server", id)
			b := limitFallbackState(t, r.s).Batches[0]
			if !b.Fallback.Continued || b.Items[0].Outcome != convswitch.Switching {
				t.Fatalf("the continuation does not wait for the switch: %+v", b)
			}
			r.f.answerTurn(tc.was)
			if _, handled, err := r.s.logicalCall(ctx, "server", DeviceSessionSend, json.RawMessage(`{"session_id":"main-chat","text":"and then this","client_msg_id":"owner"}`)); !handled || err != nil {
				t.Fatal(handled, err)
			}
			var outcome string
			waitFor(t, "the switch to settle", func() bool {
				r.s.logicalSweep(ctx)
				outcome = conversationSwitchTestItemFor(t, conversationSwitchTestStatus(t, r.s, b.ID), id).Outcome
				return outcome != convswitch.Switching
			})
			if outcome != tc.outcome {
				t.Errorf("the switch ended %s, want %s", outcome, tc.outcome)
			}
			waitFor(t, "the owner's input", func() bool {
				r.s.logicalSweep(ctx)
				return len(limitSendsOf(sends, "owner")) == 1
			})
			for range 3 {
				r.s.logicalSweep(ctx)
				r.s.limitFallbackTurnSettled(ctx, "server", id)
			}
			if got := limitSendsOf(sends, b.Fallback.ContinueID); len(got) != tc.backup {
				t.Errorf("the refused turn was continued %d times, want %d: %+v", len(got), tc.backup, got)
			}
			want := id
			if tc.backup > 0 {
				want = "prepared-chat-1"
			}
			if got := limitSendsOf(sends, "owner"); len(got) != 1 || got[0]["session_id"] != want {
				t.Errorf("the owner's input went %+v, want once into %s", got, want)
			}
		})
	}
}

// What cannot be told yet holds the continuation in its queue, ahead of what came after it; it goes once it can be. The
// session the switch left had the turn: its transcript not found is not one that says nothing.
func TestLimitFallbackWaitsForTheTurnsRecord(t *testing.T) {
	for i, was := range []turnWas{turnUnread, turnUnrecorded, turnUnread, turnUnrecorded} {
		engine := []string{"codex", runtimeEngine}[i/2]
		t.Run(string(was)+", to "+engine, func(t *testing.T) {
			r, sends := newLimitFallbackRig(t)
			r.f.answerNode("assistant.segment.check", func(string, json.RawMessage) (any, error) {
				return segmentTarget{Registered: true, Engine: engine, SupervisionPolicy: true, Prepare: true}, nil
			})
			ctx := t.Context()
			limitRow(r, "main-chat", usageLimitTurn(time.Now().Add(time.Hour)))
			r.s.limitFallbackTurnSettled(ctx, "server", "main-chat")
			b := limitFallbackState(t, r.s).Batches[0]
			turn := r.f.answerTurn(was)
			waitFor(t, "the node to be asked more than once", func() bool {
				r.s.logicalSweep(ctx)
				conversationSwitchTestStatus(t, r.s, b.ID)
				return turn.asked.Load() > 4 || len(limitSendsOf(sends, b.Fallback.ContinueID)) > 0
			})
			if got := limitSendsOf(sends, b.Fallback.ContinueID); len(got) != 0 {
				t.Fatalf("continued unread: %+v", got)
			}
			turn.says.Store(turnFailed)
			conversationSwitchTestDrive(t, r.s, b.ID, map[string]string{"main-chat": convswitch.Switched})
			if got := limitSendsOf(sends, b.Fallback.ContinueID); len(got) != 1 {
				t.Fatalf("continued %d times once it was read, want 1", len(got))
			}
		})
	}
}

// The turn a continuation goes on with stood in the segment the switch left. A runtime's session never has a record of it,
// and that of the segment before can be gone for good: the continuation goes, and what the owner sent after it.
func TestLimitFallbackGoesPastAnEarlierSegmentsRecord(t *testing.T) {
	r, sends := newLimitFallbackRig(t)
	ctx := t.Context()
	conversationMoved(t, r.d, "server", "main-chat", movedSegment{"runtime-chat", runtimeEngine, true})
	for _, id := range []string{"runtime-chat", "main-chat"} {
		limitRow(r, id, usageLimitTurn(time.Now().Add(time.Hour)))
	}
	r.s.limitFallbackTurnSettled(ctx, "server", "main-chat")
	b := limitFallbackState(t, r.s).Batches[0]
	turn := r.f.answerTurn(turnUnrecorded)
	if _, handled, err := r.s.logicalCall(ctx, "server", DeviceSessionSend, json.RawMessage(`{"session_id":"main-chat","text":"and then this","client_msg_id":"owner"}`)); !handled || err != nil {
		t.Fatal(handled, err)
	}
	waitFor(t, "the node to be asked more than once", func() bool {
		r.s.logicalSweep(ctx)
		conversationSwitchTestStatus(t, r.s, b.ID)
		return turn.asked.Load() > 8 || len(limitSendsOf(sends, "owner")) > 0
	})
	for _, id := range []string{b.Fallback.ContinueID, "owner"} {
		if got := limitSendsOf(sends, id); len(got) != 1 || got[0]["session_id"] != "prepared-chat-1" {
			t.Errorf("%s went %+v, want once into the backup", id, got)
		}
	}
}

// A conversation goes from main-chat (first) to next-chat (left), both on Claude Code, and from there to a runtime for a
// limit. The continuation goes on with the turn of next-chat. It is claimed for the new segment by the time it is asked
// about, which says nothing of what that segment had, and it comes back to next-chat when the new one took nothing.
func TestLimitFallbackContinuationAsksTheSegmentItGoesOnFrom(t *testing.T) {
	const id, left, backup = "main-chat", "next-chat", "prepared-chat-1"
	for _, tc := range []struct {
		name                 string
		first, left, backup  turnWas
		read                 turnWas // what next-chat answers once the continuation was seen to wait for it
		lost                 bool    // the new segment takes nothing
		outcome              string
		continued, ownerInto string // the sessions the continuation, if it goes, and the owner's input behind it go into
	}{
		{"left unread at first", turnRefusedSince, turnUnread, turnUnrecorded, turnFailed, false, convswitch.Switched, backup, backup},
		{"left not found at first", turnRefusedSince, turnUnrecorded, turnUnrecorded, turnFailed, false, convswitch.Switched, backup, backup},
		{"left read", turnRefusedSince, turnFailed, turnUnrecorded, "", false, convswitch.Switched, backup, backup},
		{"new refused", turnRefusedSince, turnFailed, turnRefusedSince, "", false, convswitch.Refused, "", left},
		{"new refused, first not", turnFailed, turnFailed, turnRefusedSince, "", false, convswitch.Refused, "", left},
		{"new took nothing, first gone", turnUnrecorded, turnFailed, turnUnrecorded, "", true, convswitch.Refused, left, left},
		{"new took nothing, first refused", turnRefusedSince, turnFailed, turnUnrecorded, "", true, convswitch.Refused, left, left},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLimitFallback(t, tc.first, tc.left, tc.backup)
			m.ownerSends()
			if tc.lost {
				m.sends.lost = func(session any) bool { return session == backup }
			}
			if tc.read != "" {
				m.waits(convswitch.Switching)
				m.left.says.Store(tc.read)
			}
			m.goes(tc.outcome, tc.continued, tc.ownerInto)
		})
	}
}

// What cannot be read does not hold up the owner's input for good: the continuation is given up five minutes after it was
// queued, and the conversation stays on the launcher it is on then.
func TestLimitFallbackContinuationWaitsFiveMinutes(t *testing.T) {
	const left, backup = "next-chat", "prepared-chat-1"
	for _, tc := range []struct {
		name, waiting, ownerInto string
		ownerLater               bool // nothing is queued behind the continuation while it waits
	}{
		{"on the new launcher", convswitch.Switching, backup, false},
		{"on the new launcher, nothing behind it", convswitch.Switching, backup, true},
		{"back on its own", convswitch.Refused, left, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLimitFallback(t, turnFailed, turnUnread, turnUnrecorded)
			if !tc.ownerLater {
				m.ownerSends()
			}
			var later atomic.Int64
			m.r.s.logicalInputClock = func() time.Time { return time.Now().Add(time.Duration(later.Load())) }
			outcome := convswitch.Switched
			if tc.waiting == convswitch.Refused {
				outcome = convswitch.Refused
				m.left.says.Store(turnFailed)
				m.sends.lost = func(session any) bool {
					m.left.says.Store(turnUnread)
					return session == backup
				}
			}
			m.waits(tc.waiting)
			later.Store(int64(4 * time.Minute))
			m.waits(tc.waiting)
			later.Store(int64(6 * time.Minute))
			if tc.ownerLater {
				waitFor(t, "the switch to settle", func() bool { return m.outcome() != convswitch.Switching })
				m.ownerSends()
			}
			m.goes(outcome, "", tc.ownerInto)
		})
	}
}

// movedLimitFallback is a conversation that is moved for a limit, with its continuation queued.
type movedLimitFallback struct {
	t     *testing.T
	r     *conversationSwitchTestRig
	sends *limitSends
	batch convswitch.ConversationSwitchBatch
	left  *turnRecords // of the segment the switch leaves, which can come to answer something else
}

func newMovedLimitFallback(t *testing.T, first, left, backup turnWas) *movedLimitFallback {
	t.Helper()
	r, sends := newLimitFallbackRig(t)
	r.f.answerNode("assistant.segment.check", func(string, json.RawMessage) (any, error) {
		return segmentTarget{Registered: true, Engine: runtimeEngine, SupervisionPolicy: true, Prepare: true}, nil
	})
	conversationMoved(t, r.d, "server", "main-chat", movedSegment{"next-chat", "claude", true})
	for _, id := range []string{"next-chat", "main-chat"} {
		limitRow(r, id, usageLimitTurn(time.Now().Add(time.Hour)))
	}
	r.s.limitFallbackTurnSettled(t.Context(), "server", "main-chat")
	m := &movedLimitFallback{t: t, r: r, sends: sends, batch: limitFallbackState(t, r.s).Batches[0]}
	m.left = r.f.answerTurns(left, map[string]turnWas{"main-chat": first, "prepared-chat-1": backup})
	return m
}

func (m *movedLimitFallback) ownerSends() {
	m.t.Helper()
	if _, handled, err := m.r.s.logicalCall(m.t.Context(), "server", DeviceSessionSend, json.RawMessage(`{"session_id":"main-chat","text":"and then this","client_msg_id":"owner"}`)); !handled || err != nil {
		m.t.Fatal(handled, err)
	}
}

func (m *movedLimitFallback) outcome() string {
	m.t.Helper()
	m.r.s.logicalSweep(m.t.Context())
	return conversationSwitchTestItemFor(m.t, conversationSwitchTestStatus(m.t, m.r.s, m.batch.ID), "main-chat").Outcome
}

func (m *movedLimitFallback) sentInto() (into []string) {
	m.sends.mu.Lock()
	defer m.sends.mu.Unlock()
	for _, p := range m.sends.sent {
		into = append(into, fmt.Sprintf("%v into %v", p["client_msg_id"], p["session_id"]))
	}
	return into
}

// waits: the node is asked again and again, and neither input goes, the switch being at outcome.
func (m *movedLimitFallback) waits(outcome string) {
	m.t.Helper()
	waitFor(m.t, "the switch to be "+outcome, func() bool { return m.outcome() == outcome || len(m.sentInto()) > 0 })
	asked := m.left.asked.Load()
	waitFor(m.t, "the node to be asked more than once", func() bool {
		return m.outcome() != outcome || m.left.asked.Load() > asked+4 || len(m.sentInto()) > 0
	})
	if got, sent := m.outcome(), m.sentInto(); got != outcome || len(sent) != 0 {
		m.t.Fatalf("the switch is %s with %q sent while the turn is unread, want it %s and both inputs to wait", got, sent, outcome)
	}
}

// goes: the switch ends as outcome, and the continuation, unless continued is empty, and then the owner's input go once.
func (m *movedLimitFallback) goes(outcome, continued, owner string) {
	m.t.Helper()
	waitFor(m.t, "the switch to settle and the owner's input to go", func() bool {
		return m.outcome() != convswitch.Switching && len(limitSendsOf(m.sends, "owner")) > 0
	})
	for range 3 {
		m.r.s.limitFallbackTurnSettled(m.t.Context(), "server", "main-chat")
		if got := m.outcome(); got != outcome {
			m.t.Fatalf("the switch ended %s, want %s", got, outcome)
		}
	}
	want := []string{"owner into " + owner}
	if continued != "" {
		want = []string{m.batch.Fallback.ContinueID + " into " + continued, want[0]}
	}
	if got := m.sentInto(); !slices.Equal(got, want) {
		m.t.Errorf("sent %q, want %q", got, want)
	}
}

// A backup of the same runtime takes the conversation over in the segment it is in: the turn is that one's, and nothing
// of an earlier one that is gone holds the continuation up.
func TestLimitFallbackContinuesInTheSegmentItKeeps(t *testing.T) {
	r, sends := newLimitFallbackRig(t)
	conversationMoved(t, r.d, "server", "main-chat", movedSegment{"next-chat", "claude", true})
	r.f.answerTurns(turnFailed, map[string]turnWas{"main-chat": turnUnrecorded})
	b := convswitch.ConversationSwitchBatch{Fallback: &convswitch.ConversationSwitchFallback{ContinueID: "limit-fallback:b", FailedTurnAt: time.Now()},
		Items: []convswitch.ConversationSwitchItem{{Machine: "server", ConversationID: "main-chat", Outcome: convswitch.Switched, Level: models.SwitchResume}}}
	r.s.limitFallbackContinue(t.Context(), &b)
	waitFor(t, "the continuation to go", func() bool {
		r.s.logicalSweep(t.Context())
		return b.Fallback.ContinueTries > 0 || len(limitSendsOf(sends, "limit-fallback:b")) > 0
	})
	if got := limitSendsOf(sends, "limit-fallback:b"); len(got) != 1 || got[0]["session_id"] != "next-chat" || !b.Fallback.Continued {
		t.Errorf("continued %+v, %+v; want once into next-chat", got, b.Fallback)
	}
}

// A continuation handed over once the switch is done asks as well: refused it is given up, unread it keeps its tries.
func TestLimitFallbackContinuationAsksForTheTurnsRecord(t *testing.T) {
	for _, tc := range []struct {
		was         turnWas
		sent, tries int
		done        bool
	}{{turnRefusedSince, 0, 0, true}, {turnUnread, 0, 1, false}, {turnFailed, 1, 0, true}} {
		t.Run(string(tc.was), func(t *testing.T) {
			r, sends := newLimitFallbackRig(t)
			r.f.answerTurn(tc.was)
			fb := &convswitch.ConversationSwitchFallback{ContinueID: "limit-fallback:b", FailedTurnAt: time.Now()}
			b := convswitch.ConversationSwitchBatch{Fallback: fb, Items: []convswitch.ConversationSwitchItem{{Machine: "server", ConversationID: "main-chat", Outcome: convswitch.Switched}}}
			r.s.limitFallbackContinue(t.Context(), &b)
			if got := len(sends.to("main-chat")); got != tc.sent || fb.Continued != tc.done || fb.ContinueTries != tc.tries {
				t.Errorf("sent %d, %+v; want %d sent, %d tries, done %t", got, fb, tc.sent, tc.tries, tc.done)
			}
		})
	}
}

func limitSendsOf(l *limitSends, clientMsgID string) (out []map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, p := range l.sent {
		if p["client_msg_id"] == clientMsgID {
			out = append(out, p)
		}
	}
	return out
}
