package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// A question that an Agent asks its supervisor is told once, whatever becomes of the letter it went with.

// lead has the lead in a turn, or out of it.
func (w *wakeWorld) lead(busy bool) {
	w.hub.mu.Lock()
	defer w.hub.mu.Unlock()
	s := &w.hub.sessions[0]
	s.Status, s.State, s.UpdatedAt = proto.StatusIdle, proto.StateIdle, time.Now()
	if busy {
		s.Status, s.State = proto.StatusWorking, proto.StateWorking
	}
}

// toldAt is when the lead was told want, once for each time a letter says it.
func (w *wakeWorld) toldAt(want string) (at []time.Duration) {
	for _, send := range w.hub.deliveredTo(wakeLead) {
		for range strings.Count(send.Text, want) {
			at = append(at, send.At.Sub(w.now).Truncate(time.Minute))
		}
	}
	return at
}

func (w *wakeWorld) report(t *testing.T, session, kind, text string) {
	t.Helper()
	req, _ := json.Marshal(map[string]any{"name": "report_to_supervisor", "session_id": session, "args": map[string]any{"kind": kind, "text": text}})
	reply, handled, err := w.svc.NodeRequest(t.Context(), "server", "mcp.call", req)
	if res, ok := reply.(proto.ToolResult); err != nil || !handled || !ok || res.IsError {
		t.Fatalf("%+v handled=%v err=%v", reply, handled, err)
	}
}

// toldItWaits is how often the owner was told that a letter that asks for a decision waits.
func (w *wakeWorld) toldItWaits() (n int) {
	for _, p := range w.hub.pushSnapshot() {
		if strings.Contains(p.Notification.Body, "asks for a decision") || strings.Contains(p.Notification.Body, "拍板") {
			n++
		}
	}
	return n
}

// letters shows, when tests are verbose, what the lead was told and when.
func (w *wakeWorld) letters(t *testing.T) {
	t.Helper()
	sent := w.hub.deliveredTo(wakeLead)
	t.Logf("letters: %d", len(sent))
	if h, ok := w.front.(*lossyHub); ok {
		for _, text := range h.lost {
			_, text, _ = strings.Cut(text, "</persona-context>")
			t.Logf("lost letter: %s", text)
		}
	}
	for _, send := range sent {
		_, text, _ := strings.Cut(send.Text, "</persona-context>")
		t.Logf("letter at %v: %s", send.At.Sub(w.now).Round(time.Second), text)
	}
}

func (w *wakeWorld) question(t *testing.T, session, text string) {
	t.Helper()
	w.report(t, session, "question", text)
}

// working lets the assistant run until after, with every Agent that works at it all along.
func (w *wakeWorld) working(after time.Duration) {
	for time.Since(w.now) < after {
		w.at(min(after, time.Since(w.now)+5*time.Minute))
		w.hub.mu.Lock()
		for i := range w.hub.sessions {
			if s := &w.hub.sessions[i]; s.Status == proto.StatusWorking {
				s.UpdatedAt = time.Now()
			}
		}
		w.hub.mu.Unlock()
	}
}

// That everybody stopped waits behind the lead's turn, somebody asks, and the computer of one of the Agents goes away. The
// question goes when the turn ends, and that everybody stopped when the computer is back.
func TestQuestionDoesNotWaitForAComputerThatIsAway(t *testing.T) {
	wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
		w.config["supervision_batch_minutes"] = 120
		w.supervise(wakeTodo)
		w.st.agents = append(w.st.agents, db.TodoAgentRow{TodoID: wakeTodo, MachineID: "laptop", SessionID: "away", LinkedAt: w.now.Add(-time.Minute), Agent: "claude", Cwd: "/code/away"})
		w.hub.sessions = append(w.hub.sessions, proto.Session{SessionID: "away", MachineID: "laptop", Cwd: "/code/away", Agent: "claude", Title: "Away"})
		w.worker(func(s *proto.Session) { s.Status, s.State, s.UpdatedAt = proto.StatusIdle, proto.StateIdle, w.now })
		w.stopped(w.now)
		w.lead(true)
		w.run(t)
		w.working(80 * time.Minute)
		w.question(t, "worker", "which way?")
		w.working(85 * time.Minute)
		w.away.Store(true)
		w.working(100 * time.Minute)
		w.lead(false)
		w.working(150 * time.Minute)
		w.away.Store(false)
		w.working(5 * time.Hour)
		if at := w.toldAt("which way?"); !slices.Equal(at, []time.Duration{100 * time.Minute}) {
			t.Errorf("the question was told at %v, want once at 1h40m0s", at)
		}
		if at := w.toldAt("signal=all_stopped"); len(at) != 1 {
			t.Errorf("that everybody stopped was told at %v, want once", at)
		}
		w.letters(t)
	})
}

// The same with a question every minute, and the lead in a turn of five minutes with each letter. That everybody stopped is not
// passed by for good: it goes with the first letter after the computer is back.
func TestEverybodyStoppedGoesWithTheNextQuestion(t *testing.T) {
	wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
		w.config["supervision_batch_minutes"] = 120
		w.supervise(wakeTodo)
		w.st.agents = append(w.st.agents, db.TodoAgentRow{TodoID: wakeTodo, MachineID: "laptop", SessionID: "away", LinkedAt: w.now.Add(-time.Minute), Agent: "claude", Cwd: "/code/away"})
		w.hub.sessions = append(w.hub.sessions, proto.Session{SessionID: "away", MachineID: "laptop", Cwd: "/code/away", Agent: "claude", Title: "Away"})
		w.worker(func(s *proto.Session) { s.Status, s.State, s.UpdatedAt = proto.StatusIdle, proto.StateIdle, w.now })
		w.stopped(w.now)
		w.lead(true)
		w.run(t)
		w.working(80 * time.Minute)
		seen, until, n := len(w.hub.deliveredTo(wakeLead)), 85*time.Minute, 0
		for at := 80 * time.Minute; at < 150*time.Minute; at += 5 * time.Second {
			w.at(at)
			w.away.Store(at >= 81*time.Minute && at < 120*time.Minute)
			if now := len(w.hub.deliveredTo(wakeLead)); now > seen {
				seen, until = now, at+5*time.Minute
				w.lead(true)
			} else if until > 0 && at >= until {
				until = 0
				w.lead(false)
			}
			if at%time.Minute == 0 && at < 140*time.Minute {
				w.question(t, "worker", fmt.Sprintf("way %d?", n))
				n++
			}
		}
		for i := range n {
			if at := w.toldAt(fmt.Sprintf("way %d?", i)); len(at) != 1 {
				t.Errorf("question %d was told at %v, want once", i, at)
			}
		}
		if at := w.toldAt("signal=all_stopped"); len(at) != 1 || at[0] > 130*time.Minute {
			t.Errorf("that everybody stopped was told at %v, want once by 2h10m", at)
		}
		w.letters(t)
	})
}

// An Agent asks every minute, and each letter starts a turn of five minutes. Every question is told once.
func TestEachOfManyQuestionsIsToldOnce(t *testing.T) {
	wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
		w.config["supervision_batch_minutes"] = 120
		w.supervise(wakeTodo)
		w.matter(wakeStep, "", 3*time.Hour)
		w.second(wakeStep)
		w.worker(func(s *proto.Session) { s.Status, s.State, s.UpdatedAt = proto.StatusIdle, proto.StateIdle, w.now })
		w.run(t)
		w.working(40 * time.Minute)
		w.question(t, "second", "which way?")
		seen, until, n := len(w.hub.deliveredTo(wakeLead)), time.Duration(0), 0
		for at := 41 * time.Minute; at < 100*time.Minute; at += 5 * time.Second {
			w.at(at)
			if now := len(w.hub.deliveredTo(wakeLead)); now > seen {
				seen, until = now, at+5*time.Minute
				w.lead(true)
			} else if until > 0 && at >= until {
				until = 0
				w.lead(false)
			}
			if at%time.Minute == 0 && at < 80*time.Minute {
				w.question(t, "second", fmt.Sprintf("way %d?", n))
				n++
			}
		}
		for i := range n {
			if at := w.toldAt(fmt.Sprintf("way %d?", i)); len(at) != 1 {
				t.Errorf("question %d was told at %v, want once", i, at)
			}
		}
		w.letters(t)
	})
}

// lossyHub loses letters to the lead: nobody answers the send, and nothing of it is written, or everything is.
type lossyHub struct {
	*setupTestHub
	guard      sync.Mutex
	lose       int  // how many letters more are lost
	written    bool // they did go in, and only the answer was lost
	unreadable bool // nobody can read the lead's transcript
	lost       []string
}

func (h *lossyHub) set(change func()) {
	h.guard.Lock()
	defer h.guard.Unlock()
	change()
}

func (h *lossyHub) DeviceCall(ctx context.Context, c assistant.DeviceCall) (json.RawMessage, error) {
	var to struct {
		Session string `json:"session_id"`
		Text    string `json:"text"`
	}
	if _ = json.Unmarshal(c.Params, &to); to.Session != wakeLead {
		return h.setupTestHub.DeviceCall(ctx, c)
	}
	h.guard.Lock()
	unreadable, lose, written := c.Method == assistant.DeviceSessionItems && h.unreadable, false, h.written
	if slices.Contains([]string{assistant.DeviceSessionSend, assistant.DeviceSessionSendOnce, assistantwire.DeviceAssistantSend}, c.Method) && h.lose > 0 {
		h.lose--
		h.lost, lose = append(h.lost, to.Text), true
	}
	h.guard.Unlock()
	if unreadable {
		return nil, errors.New("transcript unavailable")
	}
	if lose && !written {
		return nil, context.DeadlineExceeded
	}
	out, err := h.setupTestHub.DeviceCall(ctx, c)
	if lose && err == nil {
		return nil, context.DeadlineExceeded
	}
	return out, err
}

// The letter with a question does not arrive, and by the time that is known the rest of what it said is out of date.
func TestQuestionOutlivesTheLetterItWentWith(t *testing.T) {
	const asked = 40 * time.Minute
	for _, tc := range []struct {
		name  string
		fault func(*wakeWorld, *lossyHub) // when it is asked
		later func(*wakeWorld, *lossyHub) // half an hour, or three, after that
		after time.Duration
		by    time.Duration // when it is told at the latest
	}{
		{"lost once", func(_ *wakeWorld, h *lossyHub) { h.lose = 1 }, nil, 0, asked + 5*time.Minute},
		{"lost while nobody can read the conversation for half an hour", func(_ *wakeWorld, h *lossyHub) { h.lose, h.unreadable = 1, true },
			func(_ *wakeWorld, h *lossyHub) { h.unreadable = false }, 30 * time.Minute, 2*time.Hour + 15*time.Minute},
		{"lost while nobody can read the conversation for three hours", func(_ *wakeWorld, h *lossyHub) { h.lose, h.unreadable = 1, true },
			func(_ *wakeWorld, h *lossyHub) { h.unreadable = false }, 3 * time.Hour, asked + 4*time.Hour + 5*time.Minute},
		{"it went in and nobody could tell for three hours", func(_ *wakeWorld, h *lossyHub) { h.lose, h.written, h.unreadable = 1, true, true },
			func(_ *wakeWorld, h *lossyHub) { h.unreadable = false }, 3 * time.Hour, asked + time.Minute},
		{"lost again and again for half an hour", func(_ *wakeWorld, h *lossyHub) { h.lose = 1000 },
			func(_ *wakeWorld, h *lossyHub) { h.lose = 0 }, 30 * time.Minute, 2*time.Hour + 15*time.Minute},
		{"lost again and again for four hours", func(_ *wakeWorld, h *lossyHub) { h.lose = 1000 },
			func(_ *wakeWorld, h *lossyHub) { h.lose = 0 }, 4 * time.Hour, asked + 5*time.Hour + 5*time.Minute},
		{"its launcher is not ready for three hours", func(w *wakeWorld, _ *lossyHub) { w.hub.setFail(wakeLead, launcherNotReady) },
			func(w *wakeWorld, _ *lossyHub) { w.hub.setFail(wakeLead, nil) }, 3 * time.Hour, asked + 4*time.Hour + 5*time.Minute},
		{"refused for three hours", func(w *wakeWorld, _ *lossyHub) { w.hub.setFail(wakeLead, launcherGone) },
			func(w *wakeWorld, _ *lossyHub) { w.hub.setFail(wakeLead, nil) }, 3 * time.Hour, asked + 4*time.Hour + 5*time.Minute},
	} {
		wakeBubble(t, tc.name, func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			w.supervise(wakeTodo)
			w.matter(wakeStep, "", 3*time.Hour)
			w.second(wakeStep)
			w.worker(func(s *proto.Session) {
				s.Status, s.State, s.UpdatedAt = proto.StatusWorking, proto.StateWorking, w.now
			})
			front := &lossyHub{setupTestHub: w.hub}
			w.front = front
			w.run(t)
			w.working(asked - 5*time.Minute)
			w.lead(true)
			w.question(t, "worker", "keep the flag?")
			w.question(t, "second", "which way?")
			w.working(asked)
			before := len(w.hub.deliveredTo(wakeLead))
			front.set(func() { tc.fault(w, front) })
			w.lead(false)
			for tried := false; !tried; w.at(time.Since(w.now) + time.Second) {
				front.set(func() { tried = len(front.lost)+w.hub.attemptCount(wakeLead) > 0 })
			}
			w.closeTodo(t, wakeTodo) // the letter asks about it too
			if tc.later != nil {
				w.working(asked + tc.after)
				front.set(func() { tc.later(w, front) })
			}
			w.working(8 * time.Hour)
			at := w.toldAt("which way?")
			if len(at) != 1 || at[0] > tc.by {
				t.Errorf("the question was told at %v, want once by %v", at, tc.by)
			}
			front.set(func() {
				if len(front.lost) > 12 {
					t.Errorf("%d letters were lost, want at most 12 tries", len(front.lost))
				}
			})
			if n := w.toldItWaits(); n > 1 {
				t.Errorf("the owner was told %d times that the letter waits, want once at most", n)
			}
			w.letters(t)
			t.Logf("letters: %d before, %d after, %d lost, %d tries, %d pushes", before, len(w.hub.deliveredTo(wakeLead))-before, len(front.lost), w.hub.attemptCount(wakeLead), len(w.hub.pushSnapshot()))
		})
	}
}

// Nobody can tell what became of the letter with the first question. The second question goes all the same, and in one letter.
func TestQuestionInDoubtDoesNotHoldUpTheNext(t *testing.T) {
	wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
		w.config["supervision_batch_minutes"] = 120
		w.supervise(wakeTodo)
		w.matter(wakeStep, "", 3*time.Hour)
		w.second(wakeStep)
		w.worker(func(s *proto.Session) {
			s.Status, s.State, s.UpdatedAt = proto.StatusWorking, proto.StateWorking, w.now
		})
		front := &lossyHub{setupTestHub: w.hub}
		w.front = front
		w.run(t)
		w.working(40 * time.Minute)
		front.set(func() { front.lose, front.unreadable = 1, true })
		w.question(t, "worker", "keep the flag?")
		w.working(50 * time.Minute)
		w.question(t, "second", "which way?")
		w.working(4 * time.Hour)
		front.set(func() { front.unreadable = false })
		w.working(8 * time.Hour)
		if at := w.toldAt("which way?"); len(at) != 1 || at[0] > 55*time.Minute {
			t.Errorf("the second question was told at %v, want once by 55m", at)
		}
		if at := w.toldAt("keep the flag?"); len(at) != 1 {
			t.Errorf("the first question was told at %v, want once", at)
		}
		w.letters(t)
	})
}

// The lead is free and refuses the letter outright. The question waits until it takes letters again, and the owner hears of it once.
func TestQuestionRefusedOutrightWaits(t *testing.T) {
	wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
		w.config["supervision_batch_minutes"] = 120
		w.matter(wakeStep, "", 3*time.Hour)
		w.second(wakeStep)
		w.run(t)
		w.working(40 * time.Minute)
		w.hub.setFail(wakeLead, &rpc.Error{Code: "bad_request", Message: "refused"})
		w.question(t, "second", "which way?")
		w.working(3 * time.Hour)
		if n := w.toldItWaits(); n != 1 {
			t.Errorf("the owner was told %d times that the letter waits, want once: %+v", n, w.hub.pushSnapshot())
		}
		w.hub.setFail(wakeLead, nil)
		w.working(8 * time.Hour)
		if at := w.toldAt("which way?"); len(at) != 1 || at[0] > 4*time.Hour+5*time.Minute {
			t.Errorf("the question was told at %v, want once by 4h5m", at)
		}
		w.letters(t)
	})
}

func (s *wakeStore) CompareSettingRevision(ctx context.Context, key string, revision int64, value any) (int64, bool, error) {
	if raw, _ := json.Marshal(value); s.untold.Load() && key == relaySettingKey && strings.Contains(string(raw), `"end_told"`) {
		return 0, false, errors.New("the database went away")
	}
	return s.setupTestStore.CompareSettingRevision(ctx, key, revision, value)
}

// The owner hears that a letter that asks for a decision waits once that is saved: a restart does not say it again.
func TestOwnerHearsThatAQuestionWaitsOnceItIsSaved(t *testing.T) {
	wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
		w.st.untold.Store(true)
		w.matter(wakeStep, "", 3*time.Hour)
		w.second(wakeStep)
		w.run(t)
		w.working(40 * time.Minute)
		w.hub.setFail(wakeLead, &rpc.Error{Code: "bad_request", Message: "refused"})
		w.question(t, "second", "which way?")
		w.working(3 * time.Hour)
		if n := w.toldItWaits(); n != 0 {
			t.Errorf("the owner was told %d times before that was saved", n)
		}
		w.st.untold.Store(false)
		w.working(6 * time.Hour)
		if n := w.toldItWaits(); n != 1 {
			t.Errorf("the owner was told %d times once it could be saved, want once", n)
		}
	})
}

// Another question joins the letter that the conversation goes on refusing: the owner is not told again, and both go in once.
func TestQuestionThatJoinsARefusedOneIsNotAnnouncedAgain(t *testing.T) {
	wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
		w.matter(wakeStep, "", 3*time.Hour)
		w.second(wakeStep)
		w.run(t)
		w.working(40 * time.Minute)
		w.hub.setFail(wakeLead, &rpc.Error{Code: "bad_request", Message: "refused"})
		for i, question := range []string{"which way?", "and how far?"} {
			w.question(t, "second", question)
			w.working(time.Duration(i+1) * 2 * time.Hour)
			if n := w.toldItWaits(); n != 1 {
				t.Errorf("after %q the owner was told %d times that the letter waits, want once", question, n)
			}
		}
		w.hub.setFail(wakeLead, nil)
		w.working(7 * time.Hour)
		if a, b := w.toldAt("which way?"), w.toldAt("and how far?"); len(a) != 1 || len(b) != 1 {
			t.Errorf("the questions were told at %v and %v, want once each", a, b)
		}
	})
}

// closeTodo has the owner tick off a to-do.
func (w *wakeWorld) closeTodo(t *testing.T, id string) {
	t.Helper()
	if rec := serveJSONRequest(t, w.svc, "PATCH", "/api/v1/todos/"+id, `{"done":true}`); rec.Code != 200 {
		t.Fatalf("close %s: %d %s", id, rec.Code, rec.Body)
	}
}

// The Agent that asked is on no computer's list any more when its question is told: the letter still names its conversation.
func TestQuestionOfAnAgentThatIsGoneNamesItsConversation(t *testing.T) {
	wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
		w.matter(wakeStep, "", 3*time.Hour)
		w.second(wakeStep)
		w.run(t)
		w.at(5 * time.Minute)
		w.lead(true)
		w.question(t, "second", "which way?")
		w.at(6 * time.Minute)
		w.hub.mu.Lock()
		w.hub.sessions = slices.DeleteFunc(w.hub.sessions, func(s proto.Session) bool { return s.SessionID == "second" })
		w.hub.mu.Unlock()
		w.at(10 * time.Minute)
		w.lead(false)
		w.at(30 * time.Minute)
		if at := w.toldAt("which way?"); len(at) != 1 {
			t.Fatalf("the question was told at %v, want once: %s", at, w.told(wakeLead))
		}
		for _, send := range w.hub.deliveredTo(wakeLead) {
			if strings.Contains(send.Text, "which way?") && (!strings.Contains(send.Text, "session_id=second") || !strings.Contains(send.Text, "workstation")) {
				t.Fatalf("the letter does not say which conversation asked: %s", send.Text)
			}
		}
	})
}

// An Agent stops with a question to its supervisor in its last words, is answered, and stops with another one. Nothing else
// tells of either stop here, so each question has a reminder of its own, and only one.
func TestSecondQuestionOfAnAssignmentIsReminded(t *testing.T) {
	wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
		w.supervise(wakeTodo)
		w.st.agents[0].LinkedAt = w.now
		w.work()
		row := func(status, state, words string) {
			w.worker(func(s *proto.Session) {
				s.PaneID, s.Status, s.State, s.UpdatedAt, s.LastText = "%1", status, state, time.Now(), words // its tab is open
			})
		}
		w.run(t)
		w.at(time.Minute)
		row(proto.StatusIdle, proto.StateIdle, "Both ways work. Please decide: keep the old name? Waiting for the supervisor.")
		w.at(40 * time.Minute)
		row(proto.StatusWorking, proto.StateWorking, "")
		w.at(45 * time.Minute)
		row(proto.StatusIdle, proto.StateIdle, "The name is kept. Please confirm: delete the old table? Waiting for the supervisor.")
		w.at(100 * time.Minute)
		for _, want := range []string{"keep the old name?", "delete the old table?"} {
			var told []time.Duration
			for _, sent := range w.hub.deliveredTo(wakeLead) {
				if strings.Contains(sent.Text, "signal=idle") && strings.Contains(sent.Text, want) {
					told = append(told, sent.At.Sub(w.now).Truncate(time.Minute))
				}
			}
			if len(told) != 1 {
				t.Errorf("%q was told at %v, want once", want, told)
			}
		}
		w.letters(t)
	})
}

// silentOn is a computer that answers everything but the letters that say text, until it answers those too.
type silentOn struct {
	*setupTestHub
	text    string
	answers atomic.Bool
}

func (h *silentOn) DeviceCall(ctx context.Context, c assistant.DeviceCall) (json.RawMessage, error) {
	if c.Method == assistantwire.DeviceAssistantSend && strings.Contains(string(c.Params), h.text) && !h.answers.Load() {
		return nil, context.DeadlineExceeded
	}
	return h.setupTestHub.DeviceCall(ctx, c)
}

// Nobody answers the letter with one question. Those that come later go in as they come, and that they do does not put off
// the time when it is said that the one did not arrive. Once the computer answers it goes in too, one time.
func TestLaterQuestionsDoNotPutOffTheEndOfASilentOne(t *testing.T) {
	wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
		w.supervise(wakeTodo)
		w.matter(wakeStep, "", 3*time.Hour)
		w.second(wakeStep)
		w.worker(func(s *proto.Session) {
			s.Status, s.State, s.UpdatedAt = proto.StatusWorking, proto.StateWorking, w.now
		})
		front := &silentOn{setupTestHub: w.hub, text: "which window?"}
		w.front = front
		w.run(t)
		w.working(40 * time.Minute)
		w.question(t, "worker", "which window?")
		ended := func() (yes bool) {
			for _, m := range savedQueueHeads(w.st.setupTestStore, wakeLead) {
				yes = yes || strings.Contains(m["text"].(string), "which window?") && m["end_told"] == true
			}
			return yes
		}
		for i := range 9 {
			at := time.Duration(i+4) * 15 * time.Minute
			w.working(at)
			ask := fmt.Sprintf("which setting, %d?", i)
			w.question(t, "second", ask)
			w.working(at + 5*time.Minute)
			if told := w.toldAt(ask); len(told) != 1 {
				t.Errorf("later question %d was told at %v, want once within five minutes", i, told)
			}
			if at < 2*time.Hour && ended() {
				t.Errorf("the one was called undelivered before %v", at)
			}
		}
		w.working(3*time.Hour + 5*time.Minute)
		if !ended() {
			t.Errorf("two hours and a half after it was sent: nobody is told that the one did not arrive")
		}
		front.answers.Store(true)
		w.working(5 * time.Hour)
		if told := w.toldAt("which window?"); len(told) != 1 {
			t.Errorf("the one was told at %v, want once", told)
		}
	})
}
