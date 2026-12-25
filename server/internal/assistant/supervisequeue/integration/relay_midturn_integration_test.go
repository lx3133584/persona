package integration_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// What one conversation sends another that is answering goes into that turn as a message of its own, and never into a tool's result there.
// These run against earlier versions of the assistant, too.

// turnHub is laptopHub whose laptop gives a running turn messages (mid_turn): its agent has them unread until it reads them, or ends.
type turnHub struct {
	*laptopHub
	refuse bool             // that turn takes none
	lost   string           // a send into that turn is not answered: "before" the laptop has it, or "after"
	look   func()           // happens once, as the manager is about to ask for the first time what became of a message
	tries  []any            // the id of each send into it
	given  []map[string]any // what it took
	held   []map[string]any // of that, what the agent has not read
	state  map[any]string   // what the node knows of each, by its id
}

func (h *turnHub) DeviceCall(ctx context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	var p map[string]any
	_ = json.Unmarshal(call.Params, &p)
	h.mu.Lock()
	if look := h.look; look != nil && call.Device == "laptop" && call.Method == proto.MethodSessionEchoStatus {
		h.look = nil
		h.mu.Unlock()
		look()
		h.mu.Lock()
	}
	switch {
	case call.Device == "laptop" && call.Method == proto.MethodSessionEchoStatus:
		defer h.mu.Unlock()
		if state := h.state[p["client_msg_id"]]; state != "seen" {
			return json.Marshal(map[string]string{"state": "unknown", "queue": state})
		}
		return json.RawMessage(`{"state":"seen"}`), nil
	case call.Method == assistantwire.DeviceAssistantSend && p["mid_turn"] == true:
		defer h.mu.Unlock()
		if h.refuse {
			return nil, &rpc.Error{Code: "a2a_session_busy", Message: "busy"}
		}
		if h.tries = append(h.tries, p["once_id"]); h.lost == "before" {
			return nil, context.DeadlineExceeded
		}
		if h.state[p["once_id"]] != "held" {
			h.given, h.held, h.state[p["once_id"]] = append(h.given, p), append(h.held, p), "held"
		}
		if h.lost == "after" {
			return nil, context.DeadlineExceeded
		}
		return json.RawMessage(`{"session_id":"stuck","queued":true}`), nil
	}
	h.mu.Unlock()
	return h.laptopHub.DeviceCall(ctx, call)
}

// lets is the agent done with what it had unread, which the node then knows as state: "seen", "dropped", or "" for a new node.
func (h *turnHub) lets(state string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.held {
		h.state[p["once_id"]] = state
		if state == "seen" {
			h.transcript["stuck"] = append(h.transcript["stuck"], proto.Item{Role: "user", Kind: proto.KindText, Text: p["text"].(string), TS: time.Now().UTC()})
		}
	}
	h.held = nil
}

// reads is its agent reading what it had, of which only the node tells so far: the transcript has no line yet.
func (h *turnHub) reads() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.held {
		h.state[p["once_id"]] = "seen"
	}
	h.held = nil
}

// answers ends that sends are not answered.
func (h *turnHub) answers() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lost = ""
}

func (h *turnHub) turn(status string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stuck().Status = status
}

// takes is how many messages went into the turn, and to the conversation at rest.
func (h *turnHub) takes(t *testing.T, when string, turn, rest int) {
	t.Helper()
	h.mu.Lock()
	given := len(h.given)
	h.mu.Unlock()
	if n := h.attemptCount("stuck"); given != turn || n != rest {
		t.Errorf("%s: %d went into the turn and %d to the conversation at rest, want %d and %d", when, given, n, turn, rest)
	}
}

// inTurn runs test with n messages for conversation "stuck" of agent, which is in a long turn.
func inTurn(t *testing.T, name, agent string, n int, test func(*testing.T, *laptopWorld, *turnHub), set ...func(*laptopWorld, *turnHub)) {
	h := &turnHub{state: map[any]string{}}
	messages(t, name, long(n), func(t *testing.T, w *laptopWorld) { test(t, w, h) }, func(w *laptopWorld) {
		h.laptopHub, w.laptop.show, w.front = w.laptop, nil, h
		w.laptop.midTurn.Store(true)
		row := w.laptop.stuck()
		row.Status, row.Agent = proto.StatusWorking, agent
		w.st.seedSetting("assistant.origins", map[string]any{"stuck": map[string]any{"machine_id": "laptop", "origin": "user", "by": "start", "at": w.start}}) // may call tools
		for _, change := range set {
			change(w, h)
		}
	})
}

// toolResult is all that a tool call of the conversation in that turn returns to its agent.
func (w *laptopWorld) toolResult(t *testing.T) string {
	t.Helper()
	out, handled, err := w.svc.NodeRequest(context.Background(), "laptop", "mcp.call",
		json.RawMessage(`{"name":"todo_list","session_id":"stuck","assistant":true,"args":{}}`))
	raw, _ := json.Marshal(out)
	if !handled || err != nil || strings.Contains(string(raw), `"is_error":true`) {
		t.Errorf("the tool call did not go through: %s, %v, handled %v", raw, err, handled)
	}
	return string(raw)
}

func TestRunningTurnHearsAnotherConversationInAMessageOfItsOwn(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		inTurn(t, agent, agent, 2, func(t *testing.T, w *laptopWorld, h *turnHub) {
			w.until(minute)
			if out := w.toolResult(t); strings.Contains(out, "stop build") {
				t.Errorf("a message is in a tool's result: %s", out)
			}
			h.takes(t, "a minute into the turn", 2, 0)
			if len(h.given) != 2 {
				return
			}
			p := h.given[0]
			if source, _ := p["message_source"].(map[string]any); source["kind"] != "conversation" || source["conversation_id"] != "lead" ||
				p["interject_background"] != false || !strings.Contains(p["text"].(string), "stop build 0") {
				t.Errorf("sent as %v, want the first message with its sender, interrupting nothing", p)
			}
			w.until(6 * minute)
			if n := len(savedQueueHeads(w.st, "stuck")); n != 2 {
				t.Errorf("%d messages wait, want both: their agent has not read them", n)
			}
			h.lets("seen")
			w.until(12 * minute)
			h.turn(proto.StatusDone)
			w.until(2 * time.Hour)
			h.takes(t, "after the turn", 2, 0)
			if n := len(savedQueueHeads(w.st, "stuck")); n != 0 || w.told() != "" {
				t.Errorf("%d messages wait that were read, and their sender heard %q", n, w.told())
			}
		})
	}
}

// An agent that ended with the message unread gets it again, once and within seconds, whatever ended it: with the message that starts its
// next turn, or in the turn of the process that took over.
func TestMessageLeftUnreadGoesAgainOnce(t *testing.T) {
	for name, c := range map[string]struct {
		knows, status string // what the node knows of the message then, and what the conversation does
		turn, rest    int
	}{
		"at rest": {"dropped", proto.StatusDone, 1, 1}, "in a new turn": {"dropped", proto.StatusWorking, 2, 0},
		"at rest, on a new node": {"", proto.StatusDone, 1, 1},
	} {
		inTurn(t, name, "claude", 1, func(t *testing.T, w *laptopWorld, h *turnHub) {
			w.until(minute)
			h.takes(t, "in the turn", 1, 0)
			h.lets(c.knows)
			h.turn(c.status)
			w.every(time.Second, minute+15*time.Second)
			if c.status == proto.StatusDone {
				h.takes(t, "15 seconds after its agent ended", c.turn, c.rest)
			}
			w.until(5 * minute)
			h.lets("seen")
			h.turn(proto.StatusDone)
			w.until(2 * time.Hour)
			h.takes(t, "hours later", c.turn, c.rest)
			ids := slices.Collect(maps.Keys(h.state))
			if again := w.hub.attemptsFor("stuck"); len(ids) != 1 || len(again) == 1 && again[0].OnceID != ids[0] {
				t.Errorf("sent under the ids %v and %+v, want one", ids, again)
			}
			if n := len(savedQueueHeads(w.st, "stuck")); n != 0 {
				t.Errorf("%d messages wait, want none", n)
			}
		})
	}
}

// The manager follows a message from before it sends it into the turn, also when nobody answers the send: what was read is delivered, what no
// agent has goes again under its id, and what the user took back does not. Until one of that is known, it waits.
func TestMessageIsFollowedWhateverItsSendIsAnswered(t *testing.T) {
	type step func(t *testing.T, w *laptopWorld, h *turnHub, waits func(when string, n int))
	for name, c := range map[string]struct {
		lost       string
		look       func(h *turnHub)
		then       step
		turn, rest int
	}{
		"its agent ends before the first look":             {"", func(h *turnHub) { h.lets("dropped"); h.turn(proto.StatusDone) }, nil, 1, 1},
		"its agent ends before the first look, unanswered": {"after", func(h *turnHub) { h.lets("dropped"); h.turn(proto.StatusDone) }, nil, 1, 1},
		"cut off before it was written": {"before", nil, func(t *testing.T, w *laptopWorld, h *turnHub, waits func(string, int)) {
			h.takes(t, "cut off", 0, 0)
			waits("cut off", 1)
			h.answers()
			w.until(6 * minute)
			h.takes(t, "connected again", 1, 0)
			waits("unread", 1)
			h.lets("seen")
		}, 1, 0},
		"read, but the answer is lost": {"after", func(h *turnHub) { h.reads() }, func(t *testing.T, w *laptopWorld, h *turnHub, waits func(string, int)) {
			waits("read", 0)
		}, 1, 0},
		"unread, and the answer is lost": {"after", nil, func(t *testing.T, w *laptopWorld, h *turnHub, waits func(string, int)) {
			w.until(20 * minute)
			h.takes(t, "20 minutes later", 1, 0)
			waits("20 minutes later", 1)
			h.lets("seen")
		}, 1, 0},
		"the manager restarts while it is unread": {"", nil, func(t *testing.T, w *laptopWorld, h *turnHub, waits func(string, int)) {
			w.restart(t)
			w.until(8 * minute)
			h.takes(t, "after the restart", 1, 0)
			waits("after the restart", 1)
			h.lets("seen")
		}, 1, 0},
		"the manager stops before the answer, and its agent ends": {"after", nil, func(t *testing.T, w *laptopWorld, h *turnHub, waits func(string, int)) {
			h.lets("dropped")
			w.restart(t)
			h.answers()
			w.until(6 * minute)
			h.takes(t, "after the restart", 2, 0)
			waits("after the restart", 1)
			h.lets("seen")
		}, 2, 0},
		"taken back by the user, and the answer is lost": {"after", nil, func(t *testing.T, w *laptopWorld, h *turnHub, waits func(string, int)) {
			id := h.tries[0].(string)
			h.lets("")
			h.answers()
			w.takeOut(proto.StatusWorking, id)
			w.until(minute + saidFor)
			waits("taken back", 0)
			if n := strings.Count(w.told(), taken); n != 1 {
				t.Errorf("its sender heard %q, want that it was taken back, once", w.told())
			}
			w.takeOut(proto.StatusDone)
		}, 1, 0},
	} {
		inTurn(t, name, "claude", 1, func(t *testing.T, w *laptopWorld, h *turnHub) {
			waits := func(when string, n int) {
				t.Helper()
				if got := len(savedQueueHeads(w.st, "stuck")); got != n {
					t.Errorf("%s: %d messages wait, want %d", when, got, n)
				}
			}
			w.until(minute)
			if c.then != nil {
				c.then(t, w, h, waits)
			}
			w.every(time.Minute, 30*minute)
			h.turn(proto.StatusDone)
			w.until(2 * time.Hour)
			h.takes(t, "hours later", c.turn, c.rest)
			waits("hours later", 0)
			ids := map[any]bool{}
			for _, id := range h.tries {
				ids[id] = true
			}
			for _, again := range w.hub.attemptsFor("stuck") {
				ids[again.OnceID] = true
			}
			if len(ids) != 1 {
				t.Errorf("sent under the ids %v, want one", ids)
			}
		}, func(w *laptopWorld, h *turnHub) {
			if h.lost = c.lost; c.look != nil {
				h.look = func() { c.look(h) }
			}
		})
	}
}

// A new node may have taken the running agent over without knowing what that has unread. While the turn goes on the message is not sent
// again, and it is delivered as soon as the transcript has it.
func TestMessageStaysWithAnAgentThatOutlivedItsNode(t *testing.T) {
	inTurn(t, "", "codex", 1, func(t *testing.T, w *laptopWorld, h *turnHub) {
		w.until(minute)
		clear(h.state)
		w.until(9 * minute)
		h.takes(t, "in the turn", 1, 0)
		h.lets("seen")
		clear(h.state)
		w.until(2 * time.Hour)
		h.takes(t, "hours later", 1, 0)
		if n := len(savedQueueHeads(w.st, "stuck")); n != 0 {
			t.Errorf("%d messages wait that were read", n)
		}
	})
}

// Where a turn takes no message it waits for the end: a turn that refuses it (its last words are said, a card is open, it is being compacted),
// agy, which reads nothing before that, and a node that can't say what became of one. No refusal is a failed try.
func TestMessageWaitsForTheEndOfATurnThatTakesNone(t *testing.T) {
	for name, c := range map[string]struct {
		agent        string
		refuse, node bool
	}{"refused": {"claude", true, true}, "agy": {"agy", false, true}, "an older node": {"claude", false, false}} {
		inTurn(t, name, c.agent, 1, func(t *testing.T, w *laptopWorld, h *turnHub) {
			w.until(10 * minute)
			if out := w.toolResult(t); strings.Contains(out, "stop build") {
				t.Errorf("the message is in a tool's result: %s", out)
			}
			h.takes(t, "in the turn", 0, 0)
			h.turn(proto.StatusDone)
			w.every(time.Second, 10*minute+15*time.Second)
			h.takes(t, "15 seconds after it", 0, 1)
			w.until(2 * time.Hour)
			h.takes(t, "hours later", 0, 1)
			if w.told() != "" {
				t.Errorf("its sender heard %q", w.told())
			}
		}, func(w *laptopWorld, h *turnHub) {
			h.refuse = c.refuse
			w.laptop.midTurn.Store(c.node)
		})
	}
}

// A follow-up opens a turn, and what another conversation sends then goes into it. Once that turn is answered the follow-up succeeded, also
// beside a command that an earlier turn left running, and also when the manager restarts before the answer. A message that starts a turn of
// its own instead leaves it unconfirmed. It goes in once in any case.
func TestFollowupIsAnsweredInATurnThatTookAMessage(t *testing.T) {
	const succeeded, unconfirmed = assistantwire.ScheduleSucceeded, assistantwire.ScheduleUnconfirmed
	for name, c := range map[string]struct {
		messages                   int
		ownTurn, leftOver, restart bool
		want                       assistantwire.ScheduleRunPhase
	}{
		"no message":                              {0, false, false, false, succeeded},
		"no message, beside an earlier command":   {0, false, true, false, succeeded},
		"a message":                               {1, false, false, false, succeeded},
		"a message, and the manager restarts":     {1, false, false, true, succeeded},
		"a message, beside an earlier command":    {1, false, true, false, succeeded},
		"beside a command, the manager restarts":  {1, false, true, true, succeeded},
		"a message that starts its own turn":      {1, true, false, false, unconfirmed},
		"it starts its own, the manager restarts": {1, true, true, true, unconfirmed},
	} {
		inTurn(t, name, "claude", c.messages, func(t *testing.T, w *laptopWorld, h *turnHub) {
			runs := func() []schedule.ScheduleRun {
				rec := httptest.NewRecorder()
				w.svc.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/assistant/runs?ref=release", nil))
				var history struct {
					Runs   []schedule.ScheduleRun `json:"runs"`
					States []schedule.ScheduleRun `json:"run_states"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &history); err != nil {
					t.Fatalf("runs: %d %s", rec.Code, rec.Body)
				}
				return append(history.Runs, history.States...)
			}
			w.every(time.Second, 20*time.Second)
			sent := runs()
			if len(sent) != 1 || h.attemptCount("stuck") != 1 {
				t.Fatalf("%d runs of %d sends, want the follow-up sent once", len(sent), h.attemptCount("stuck"))
			}
			h.mu.Lock()
			ask := &h.transcript["stuck"][0]
			ask.ID, ask.Source = "ask", &proto.MessageSource{Kind: proto.SourceFollowup, ScheduleRunID: sent[0].ID} // as the node ties it to the send
			h.mu.Unlock()
			h.turn(proto.StatusWorking)
			w.until(minute)
			h.takes(t, "while it is answered", c.messages, 1)
			if c.restart {
				w.restart(t)
				w.until(3 * minute)
			}
			h.lets("seen")
			h.mu.Lock()
			for i := range h.transcript["stuck"][1:] {
				h.transcript["stuck"][1+i].Queued = !c.ownTurn
			}
			h.transcript["stuck"] = append(h.transcript["stuck"], proto.Item{ID: "reply", Role: "assistant", Kind: proto.KindText, Text: "Reviewed"},
				proto.Item{ID: "end", Role: "system", Kind: schedule.TurnDurationKind})
			h.mu.Unlock()
			h.turn(proto.StatusDone)
			w.until(3 * time.Hour)
			if over := runs(); len(over) != 1 || over[0].ID != sent[0].ID || over[0].Phase != c.want {
				t.Errorf("runs %+v, want the one that was sent, %s", over, c.want)
			}
			h.takes(t, "hours later", c.messages, 1)
		}, func(w *laptopWorld, h *turnHub) {
			row := w.laptop.stuck()
			row.Status = proto.StatusDone
			if c.leftOver {
				row.Background = []proto.BackgroundTask{{ID: "b1", Kind: proto.BackgroundTaskKindShell, Command: "make", StartedAt: w.start.Add(-time.Hour)}}
			}
			w.st.seedSetting(schedule.TasksKey, []schedule.Task{{ID: "release", Title: "Release", Prompt: "Review the release", Repeat: schedule.RepeatOnce,
				Enabled: true, At: w.start.Add(4 * time.Second), MachineID: "laptop", SessionID: "stuck", CreatedBy: "assistant"}})
			queued := long(c.messages)
			for _, m := range queued {
				m["at"], m["queued_at"], m["due"] = w.start, w.start, w.start.Add(35*time.Second)
			}
			w.st.seedSetting(relaySettingKey, map[string]any{"queue": map[string]any{"stuck": queued}})
		})
	}
}
