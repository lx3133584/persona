package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// How far the version before had got with a conversation it took on from a refusal by itself, when it ended.
const (
	written   = "written down"           // and nothing else done
	preparing = "asking for the segment" // its computer may have made it
	prepared  = "with the segment ready" // the one before may be closed to messages already
	active    = "in the segment"         // with nothing sent into it
	sending   = "sending"                // with no answer yet
	done      = "gone on"                // with its input taken
	stopped   = "come to nothing"        // and nobody told yet
	left      = "left alone"             // it did not try, and nobody was told yet
)

const second = "segment-9" // the node's session it moved the conversation to

// begun ends the manager and leaves plain in the database and on its computer as the version before had it at stage, after
// the first stop of a day (a blank segment) or the second one (other: on the backup). It returns the id of its input.
func (w *world) begun(stage string, other bool) string {
	w.t.Helper()
	w.stop()
	ctx := context.Background()
	stop := &proto.RefusalStop{ID: "turn-1", Category: mistaken, At: time.Now()}
	sum := sha256.Sum256([]byte(server + "\x00" + plain + "\x00" + string(stop.ID)))
	key := hex.EncodeToString(sum[:16])
	operation, input := "refusal-continue-"+key, "refusal-continue:"+key

	e := map[string]any{"machine": server, "session": plain, "stop": stop, "taken_at": time.Now(), "slot": 1, "epoch": 1, "state": "taken"}
	events := []map[string]any{e}
	if other {
		e["slot"] = 2
		events = []map[string]any{{"machine": server, "session": plain, "stop": proto.RefusalStop{ID: "turn-0", Category: mistaken}, "taken_at": time.Now().Add(-time.Hour),
			"slot": 1, "epoch": 1, "state": "left", "reason": "no_work"}, e}
	}
	switch stage {
	case done:
		e["state"] = "done"
	case stopped:
		e["state"], e["reason"] = "stopped", "failed"
	case left:
		e["state"], e["reason"] = "left", "no_work"
	}
	w.must(w.st.PutSetting(ctx, "assistant.refusal_continuations", map[string]any{"events": events}))
	w.pc.set(func() {
		s := w.pc.sessions[plain]
		s.SetRefusalStop(stop)
		w.pc.sessions[plain], w.pc.refused[plain] = s, true
	})
	if w.turns++; slices.Contains([]string{written, stopped, left}, stage) {
		return input
	}

	to := logwire.Segment{ID: "second", MachineID: server, SessionID: second, Engine: "claude", Launcher: "claude", Model: "claude-opus-5", Effort: "high", PermissionMode: "acceptEdits"}
	if other {
		to.Engine, to.Launcher, to.Model = "codex", "codex", "gpt-5.5"
	}
	const ready = "Do not do that step here again."
	request, err := json.Marshal(map[string]any{"operation_id": operation, "expected_epoch": 1, "machine_id": server, "launcher": to.Launcher, "model": to.Model, "effort": to.Effort,
		"permission_mode": to.PermissionMode, "fresh_segment": true, "carry": "none", "ready_handoff": ready})
	w.must(err)
	w.must(w.st.AdoptConversation(ctx, server, plain, "first", "claude", "h-"+plain))
	w.must(w.st.BeginConversationSwitch(ctx, server, plain, db.ConversationSwitch{OperationID: operation, ExpectedEpoch: 1, SourceSegment: "first", Request: request}))
	w.must(w.st.PutConversationHandoff(ctx, server, plain, operation, json.RawMessage(`{"clear":true,"ready":"`+ready+`"}`)))
	_, err = w.st.ClaimConversationPreparation(ctx, server, plain, operation, "")
	w.must(err)
	w.must(w.st.EnqueueConversationInput(ctx, server, plain, input, 1, json.RawMessage(`{"method":"session.send","params":{"client_msg_id":"`+input+`","message_source":{"kind":"auto-continue"},"session_id":"`+plain+`","text":"继续"}}`)))
	w.pc.set(func() {
		w.pc.sessions[second] = proto.Session{SessionID: second, MachineID: server, Cwd: dir, Assistant: true, Agent: to.Engine, Launcher: to.Launcher, Model: to.Model, Effort: to.Effort,
			PermissionMode: to.PermissionMode, Status: proto.StatusIdle, State: proto.StateIdle, Title: "Chat " + plain, UpdatedAt: time.Now()}
	})
	if stage == preparing {
		return input
	}
	w.must(w.st.PrepareConversationSegment(ctx, server, plain, operation, to, db.SegmentRoute{}, 3))
	if stage == prepared {
		return input
	}
	w.must(w.st.ActivateConversationSegment(ctx, server, plain, operation, 1))
	if stage == active {
		return input
	}
	claimed, err := w.st.ClaimConversationInput(ctx, server, plain, 2)
	w.must(err)
	w.must(w.st.MarkConversationSegmentDispatched(ctx, server, plain, "second"))
	if stage == done {
		w.pc.set(func() { w.pc.spoken[second] = true })
		w.must(w.st.ResolveClaimedConversationDelivery(ctx, server, plain, 2, *claimed, operation, "accepted"))
	}
	return input
}

// carriedOn fails if the manager sent anything of the version before or made anything for it.
func (w *world) carriedOn() {
	w.t.Helper()
	for _, method := range []string{"assistant.segment.prepare", "assistant.segment.retire", assistant.DeviceSessionSend, assistant.DeviceAssistantSend, assistant.DeviceAssistantCompact} {
		if calls := w.pc.asked(method); len(calls) != 0 {
			w.t.Errorf("%s by itself: %v", method, calls)
		}
	}
}

// What the version before had begun is not carried on by a manager of this one. What it put in place stays, the rest is
// taken back, and the owner is told once. Their next message is then the first thing that goes.
func TestWhatWasBegunIsNotCarriedOn(t *testing.T) {
	for _, tc := range []struct{ stage, in string }{{written, plain}, {stopped, plain}, {preparing, plain}, {prepared, plain}, {active, second}} {
		for name, other := range map[string]bool{"a blank segment": false, "the backup": true} {
			t.Run(name+", "+tc.stage, func(t *testing.T) {
				w := newWorld(t, "codex")
				input := w.begun(tc.stage, other)
				w.start()
				w.list()
				w.toldTimes(1)
				w.settled(plain)
				w.until("rid of its input", func() bool {
					state, err := w.st.ConversationInputState(context.Background(), server, plain, input)
					return err == nil && (state == "" || state == db.ConversationInputDismissed)
				})
				w.still()
				w.carriedOn()
				if id := w.active(plain); id != tc.in {
					t.Errorf("the conversation is in %s, want %s", id, tc.in)
				}
				w.closed()
				if tc.stage == prepared { // what could have been closed is open again, and the segment is not left behind
					w.until("rid of the segment", func() bool {
						open, gone := w.pc.asked("assistant.segment.restore"), w.pc.asked("session.close")
						return len(open) > 0 && open[0].str("session_id") == plain && len(gone) > 0 && gone[0].str("session_id") == second
					})
				}

				w.start() // and once more
				w.list()
				w.still()
				told := w.pc.told()
				if len(told) != 1 || !strings.Contains(told[0].Body, "Before an update") || !strings.Contains(told[0].Body, "tap the model name") {
					t.Fatalf("told %+v", told)
				}
				if notes := w.notes(plain); len(notes) != 0 {
					t.Errorf("in the conversation: %v", notes)
				}

				w.says(plain, "Go on")
				w.until("sent", func() bool { return len(w.pc.sends("")) > 0 })
				w.still()
				sent := w.pc.sends("")
				if len(sent) != 1 || sent[0].str("session_id") != tc.in || !strings.HasSuffix(sent[0].str("text"), "Go on") {
					t.Errorf("sent %v", sent)
				}
			})
		}
	}
}

// closed waits until nothing the version before wrote down is open any more.
func (w *world) closed() {
	w.t.Helper()
	w.until("closed", func() bool {
		return !slices.ContainsFunc(w.events(), func(e event) bool { return e.State == "taken" || e.State == "stopped" })
	})
}

// What that version did not get to telling is told once, unless it is clear that the conversation went on. That a message
// of its owner's was marked as sent does not make it clear: the marks of one that never arrived stay as well.
func TestALateNotice(t *testing.T) {
	row := func(session, status, state, text string) func(*world) {
		return func(w *world) {
			w.pc.set(func() {
				s := w.pc.sessions[session]
				s.SetRefusalStop(nil)
				s.Status, s.State, s.LastText = status, state, text
				w.pc.sessions[session], w.pc.refused[session], w.pc.spoken[session] = s, false, true
			})
		}
	}
	marked := func(state string) func(*world) { // the owner wrote in the new segment, and it ended as state
		return func(w *world) {
			ctx := w.t.Context()
			w.must(w.st.QueryRow(ctx, `UPDATE conversation_inputs SET state='dismissed' WHERE logical_session=$1 RETURNING client_msg_id`, plain).Scan(new(string)))
			w.must(w.st.EnqueueConversationInput(ctx, server, plain, "mine", 2, json.RawMessage(`{"method":"session.send","params":{"client_msg_id":"mine","session_id":"`+plain+`","text":"Do the index first"}}`)))
			w.must(w.st.MarkConversationSegmentDispatched(ctx, server, plain, "second"))
			w.must(w.st.QueryRow(ctx, `UPDATE conversation_inputs SET state=$2 WHERE logical_session=$1 AND client_msg_id='mine' RETURNING client_msg_id`, plain, state).Scan(new(string)))
		}
	}
	for name, tc := range map[string]struct {
		stage string
		since func(*world) // what happened before the update
		told  int
	}{
		"on the refused turn":                       {stage: stopped, told: 1},
		"in the segment, with nothing sent":         {stage: active, told: 1},
		"on a hub that follows another":             {stage: active, since: func(w *world) { w.pc.set(func() { w.pc.member = true }) }, told: 1},
		"the owner's message was refused":           {stage: active, since: marked("rejected"), told: 1},
		"the owner's message was taken back":        {stage: active, since: marked("dismissed"), told: 1},
		"the owner's message was given up":          {stage: active, since: marked("expired"), told: 1},
		"the owner's next turn runs":                {stage: stopped, since: row(plain, proto.StatusWorking, proto.StateWorking, "")},
		"the owner's next turn is over":             {stage: stopped, since: row(plain, proto.StatusIdle, proto.StateIdle, since)},
		"the owner's message in the segment runs":   {stage: active, since: row(second, proto.StatusWorking, proto.StateWorking, "")},
		"the owner has a reply in the segment":      {stage: active, since: row(second, proto.StatusIdle, proto.StateIdle, since)},
		"the version before sent, and has a reply":  {stage: sending, since: row(second, proto.StatusIdle, proto.StateIdle, since)},
		"the version before had it gone on already": {stage: done},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "codex")
			w.begun(tc.stage, false)
			if tc.since != nil {
				tc.since(w)
			}
			for range 2 {
				w.start()
				w.list()
				w.toldTimes(tc.told)
				w.closed()
				w.still()
				if told := w.pc.told(); len(told) != tc.told || tc.told == 1 && !strings.Contains(told[0].Body, "Before an update") {
					t.Fatalf("told %d times, want %d: %+v", len(told), tc.told, told)
				}
				w.carriedOn()
			}
		})
	}
}

// Refused once more after its owner went on, the conversation is told of for that alone.
func TestALateNoticeBesideALaterStop(t *testing.T) {
	w := newWorld(t, "codex")
	w.begun(stopped, false)
	w.pc.set(func() {
		s := w.pc.sessions[plain]
		s.SetRefusalStop(&proto.RefusalStop{ID: "turn-later", Category: "cyber", At: time.Now()})
		w.pc.sessions[plain] = s
	})
	for range 2 {
		w.start()
		w.list()
		w.toldTimes(1)
		w.still()
		if told := w.pc.told(); len(told) != 1 || !strings.Contains(told[0].Body, "cyber") || strings.Contains(told[0].Body, "Before an update") {
			t.Fatalf("told %+v", told)
		}
	}
}

// settled waits until no switch of chat is under way.
func (w *world) settled(chat string) {
	w.t.Helper()
	w.until("settled", func() bool {
		c, err := w.st.LogicalConversation(context.Background(), server, chat)
		return err == nil && (c == nil || c.Switch == nil)
	})
}

// A stop that version left alone is told like any other.
func TestWhatWasLeftAlone(t *testing.T) {
	w := newWorld(t, "codex")
	w.begun(left, false)
	w.start()
	w.list()
	w.toldTimes(1)
	w.still()
	w.carriedOn()
	if told := w.pc.told(); len(told) != 1 || strings.Contains(told[0].Body, "Before an update") {
		t.Errorf("told %+v", told)
	}
}

// The owner's message that waits behind a segment that is taken back goes into the conversation as it was, and their Stop
// starts nothing.
func TestTheOwnerDuringTheUpdate(t *testing.T) {
	t.Run("message", func(t *testing.T) {
		w := newWorld(t, "codex")
		w.begun(preparing, false)
		w.must(w.st.EnqueueConversationInput(t.Context(), server, plain, "mine", 1, json.RawMessage(`{"method":"session.send","params":{"client_msg_id":"mine","session_id":"`+plain+`","text":"Do the index first"}}`)))
		w.start()
		w.list()
		w.until("sent", func() bool { return len(w.pc.sends("")) > 0 })
		w.settled(plain)
		w.still()
		if sent := w.pc.sends(""); len(sent) != 1 || sent[0].str("session_id") != plain || sent[0].str("text") != "Do the index first" || len(w.pc.prepared()) != 0 || len(w.pc.told()) > 1 {
			t.Errorf("sent %v, prepared %v, told %+v", sent, w.pc.prepared(), w.pc.told())
		}
	})
	for _, stage := range []string{preparing, active} {
		t.Run("stop, "+stage, func(t *testing.T) {
			w := newWorld(t, "codex")
			w.begun(stage, false)
			w.start()
			w.must(w.svc.Call(t.Context(), server, "session.interrupt", map[string]any{"session_id": plain}, nil))
			w.list()
			w.settled(plain)
			w.still()
			w.carriedOn()
			if n := len(w.pc.told()); n > 1 {
				t.Errorf("told %d times", n)
			}
		})
	}
}

// A conversation that version did get going stays where it is, and a later switch of the owner's own writes its handoff
// from there, not from the refused segment before it; the owner still sees all of it.
func TestALaterHandoffDoesNotReachTheRefusedTurn(t *testing.T) {
	w := newWorld(t)
	w.begun(done, false)
	w.start()
	w.list()
	body := `{"operation_id":"later","expected_epoch":2,"machine_id":"server","carry":"summary"}`
	if rec := w.post("/api/v1/assistant/conversations/"+plain+"/new-segment", body); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	w.until("in the third segment", func() bool { return w.active(plain) != second })
	w.says(plain, "What is left?")
	w.until("sent", func() bool { return len(w.pc.sends("")) > 0 })
	text := w.pc.sends(w.active(plain))[0].str("text")
	if !strings.Contains(text, since) || !strings.HasSuffix(text, "What is left?") {
		t.Errorf("not a handoff of the second segment:\n%s", text)
	}
	for _, gone := range []string{asked, refusal} {
		if strings.Contains(text, gone) {
			t.Errorf("%q is in the first message of the third segment:\n%s", gone, text)
		}
	}
	var page struct {
		Items []proto.Item `json:"items"`
	}
	w.must(w.svc.Call(t.Context(), server, assistant.DeviceSessionItems, map[string]any{"session_id": plain, "limit": 50}, &page))
	if !slices.ContainsFunc(page.Items, func(it proto.Item) bool { return it.Text == asked }) {
		t.Errorf("the owner no longer sees the refused turn: %s", fmt.Sprint(page.Items))
	}
}
