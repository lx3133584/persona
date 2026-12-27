package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/proto"
)

// The answers of the Agents that the lead wrote to with agent_send.

// askedHub knows the input each Agent was last sent. The computer holds the next one back until hold is closed.
type askedHub struct {
	*lossyHub
	mu     sync.Mutex
	inputs map[string]string
	hold   chan struct{}
	hangs  func(assistant.DeviceCall) bool // the calls that are not answered
	gone   string                          // the conversation that no call reaches
}

func (h *askedHub) DeviceCall(ctx context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	h.mu.Lock()
	hangs, gone := h.hangs != nil && h.hangs(call), h.gone != "" && strings.Contains(string(call.Params), `"session_id":"`+h.gone+`"`)
	h.mu.Unlock()
	if gone {
		return nil, context.DeadlineExceeded
	}
	if hangs {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if call.Method == assistant.DeviceSessionSend || call.Method == assistant.DeviceSessionSendOnce {
		var in struct {
			SessionID string `json:"session_id"`
			Input     string `json:"client_msg_id"`
		}
		_ = json.Unmarshal(call.Params, &in)
		h.mu.Lock()
		hold := h.hold
		h.hold = nil
		h.mu.Unlock()
		if hold != nil {
			<-hold
		}
		h.mu.Lock()
		h.inputs[in.SessionID] = in.Input
		h.mu.Unlock()
	}
	return h.lossyHub.DeviceCall(ctx, call)
}

// replyWorld is a lead with a batch interval of minutes and one Agent on a to-do of its own for each of agents.
func replyWorld(t *testing.T, name string, digest bool, minutes int, test func(*testing.T, *wakeWorld), agents ...string) {
	wakeBubble(t, name, func(t *testing.T, w *wakeWorld) {
		w.front = &askedHub{lossyHub: &lossyHub{setupTestHub: w.hub}, inputs: map[string]string{}}
		w.hub.connected = map[string]time.Time{"server": w.now}
		w.config["supervision_batch_minutes"] = minutes
		if digest {
			w.config["supervision_digest_enabled"] = true
		}
		initCleanBaseTask(w)
		w.work() // its to-do has nothing to tell
		for _, id := range agents {
			addSupervisedTask(w, "todo_"+id, wakeLead, id, nil)
		}
		test(t, w)
	})
}

// both runs test on either scheduling path.
func both(t *testing.T, minutes int, test func(*testing.T, *wakeWorld), agents ...string) {
	replyWorld(t, "legacy", false, minutes, test, agents...)
	replyWorld(t, "digest_policy", true, minutes, test, agents...)
}

// joins adds Agent id to the to-do of another one.
func (w *wakeWorld) joins(id, todo string) {
	addSupervisedTask(w, "", wakeLead, id, nil)
	w.st.todos, w.st.supervision = w.st.todos[:len(w.st.todos)-1], w.st.supervision[:len(w.st.supervision)-1]
	w.st.agents[len(w.st.agents)-1].TodoID = todo
}

// busy adds Agent id to that to-do too, at work all the time: nothing is told because everybody stopped.
func (w *wakeWorld) busy(id, todo string) {
	w.joins(id, todo)
	w.agent(id, func(s *proto.Session) { s.Status, s.State = proto.StatusWorking, proto.StateWorking })
}

func (w *wakeWorld) tool(t *testing.T, name string, args map[string]any) {
	t.Helper()
	req, _ := json.Marshal(map[string]any{"name": name, "session_id": wakeLead, "assistant": true, "args": args})
	reply, handled, err := w.svc.NodeRequest(t.Context(), "server", "mcp.call", req)
	if res, ok := reply.(proto.ToolResult); err != nil || !handled || !ok || res.IsError {
		t.Fatalf("%s: %+v handled=%v err=%v", name, reply, handled, err)
	}
}

// writes has the lead write to each of agents, which start to work at it.
func (w *wakeWorld) writes(t *testing.T, agents ...string) {
	t.Helper()
	for _, id := range agents {
		w.tool(t, "agent_send", map[string]any{"machine": "server", "session_id": id, "text": "How far is it?"})
		w.agent(id, func(s *proto.Session) { s.Status, s.State = proto.StatusWorking, proto.StateWorking })
	}
}

func (w *wakeWorld) agent(id string, change func(*proto.Session)) {
	w.hub.mu.Lock()
	defer w.hub.mu.Unlock()
	for i := range w.hub.sessions {
		if s := &w.hub.sessions[i]; s.SessionID == id {
			s.Rev++
			s.UpdatedAt = time.Now()
			change(s)
		}
	}
}

// answers ends the Agent's turn with an answer to what it was last sent.
func (w *wakeWorld) answers(id string) {
	h := w.front.(*askedHub)
	h.mu.Lock()
	input := h.inputs[id]
	h.mu.Unlock()
	now := time.Now().UTC()
	w.hub.mu.Lock()
	w.hub.transcript[id] = []proto.Item{
		{Role: "user", Kind: proto.KindText, Text: "How far is it?", ClientMsgID: input, TS: now.Add(-time.Second)},
		{Role: "assistant", Kind: proto.KindText, Text: "Half of it is ready.", TS: now},
		{Kind: "turn_duration", TS: now},
	}
	w.hub.mu.Unlock()
	w.agent(id, func(s *proto.Session) { s.Status, s.State = proto.StatusIdle, proto.StateIdle })
}

// replies is when the lead was told that id settled with outcome.
func (w *wakeWorld) replies(id, outcome string) (at []time.Duration) {
	for _, send := range w.hub.deliveredTo(wakeLead) {
		for range strings.Count(send.Text, "(server/"+id+"): "+outcome) {
			at = append(at, send.At.Sub(w.now).Round(time.Second))
		}
	}
	return at
}

func (w *wakeWorld) toldOnce(t *testing.T, id, outcome string, from, to time.Duration) {
	t.Helper()
	if at := w.replies(id, outcome); len(at) != 1 || at[0] < from || at[0] > to {
		t.Errorf("that %s %s was told at %v, want once from %v to %v", id, outcome, at, from, to)
	}
}

// The first answer waits out the batch interval, and the other one goes along.
func TestOrdinaryAnswerWaitsForTheBatchInterval(t *testing.T) {
	both(t, 120, func(t *testing.T, w *wakeWorld) {
		w.busy("agent-cc", "todo_agent-aa")
		w.busy("agent-dd", "todo_agent-bb")
		w.run(t)
		w.at(time.Minute)
		w.writes(t, "agent-aa", "agent-bb")
		w.at(2 * time.Minute)
		w.answers("agent-aa")
		w.working(90 * time.Minute)
		w.answers("agent-bb")
		w.working(3 * time.Hour)
		w.toldOnce(t, "agent-aa", "replied", 121*time.Minute+45*time.Second, 123*time.Minute)
		w.toldOnce(t, "agent-bb", "replied", 121*time.Minute+45*time.Second, 123*time.Minute)
	}, "agent-aa", "agent-bb")
}

// Nobody else works on the to-do: after half an hour the lead is told that everybody stopped, which takes the answer along.
func TestAnswerGoesWithTheNewsThatEverybodyStopped(t *testing.T) {
	both(t, 120, func(t *testing.T, w *wakeWorld) {
		w.run(t)
		w.at(time.Minute)
		w.writes(t, "agent-aa")
		w.at(2 * time.Minute)
		w.answers("agent-aa")
		w.working(3 * time.Hour)
		w.toldOnce(t, "agent-aa", "replied", 32*time.Minute, 33*time.Minute)
	}, "agent-aa")
}

// Two Agents work on one to-do. The lead writes to the second while the first one's answer waits for company: that
// answer keeps its time, and is told once.
func TestWaitingAnswerIsNotPutOffByTheNextSend(t *testing.T) {
	both(t, 120, func(t *testing.T, w *wakeWorld) {
		w.joins("agent-bb", "todo_agent-aa")
		w.run(t)
		w.at(time.Minute)
		w.writes(t, "agent-aa")
		w.at(2 * time.Minute)
		w.answers("agent-aa")
		w.at(5 * time.Minute)
		w.writes(t, "agent-bb")
		w.working(3 * time.Hour)
		w.answers("agent-bb")
		w.working(6 * time.Hour)
		w.toldOnce(t, "agent-aa", "replied", 121*time.Minute+45*time.Second, 123*time.Minute)
		w.toldOnce(t, "agent-bb", "replied", 210*time.Minute, 211*time.Minute)
	}, "agent-aa")
}

// The second Agent answers while the first one's answer still waits: they go together, when the first one is due.
func TestLaterAnswerDoesNotPutOffTheFirst(t *testing.T) {
	both(t, 120, func(t *testing.T, w *wakeWorld) {
		w.joins("agent-bb", "todo_agent-aa")
		w.run(t)
		w.at(time.Minute)
		w.writes(t, "agent-aa")
		w.at(2 * time.Minute)
		w.answers("agent-aa")
		w.at(5 * time.Minute)
		w.writes(t, "agent-bb")
		w.working(100 * time.Minute)
		w.answers("agent-bb")
		w.working(5 * time.Hour)
		for _, id := range []string{"agent-aa", "agent-bb"} {
			w.toldOnce(t, id, "replied", 121*time.Minute+45*time.Second, 123*time.Minute)
		}
	}, "agent-aa")
}

// An Agent that is offline, was stopped or waits for somebody is told at once, and takes along what waits. What is
// answered after that waits again.
func TestUnfinishedAnswerGoesAtOnce(t *testing.T) {
	for outcome, status := range map[string]string{"offline": proto.StatusOffline, "interrupted": proto.StatusInterrupted, "needs_you": proto.StatusBlocked} {
		t.Run(outcome, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				w.run(t)
				w.at(time.Minute)
				w.writes(t, "agent-aa", "agent-bb", "agent-cc")
				w.at(2 * time.Minute)
				w.answers("agent-aa")
				w.at(4 * time.Minute)
				w.agent("agent-bb", func(s *proto.Session) { s.Status = status })
				w.at(6 * time.Minute)
				w.answers("agent-cc")
				w.working(3 * time.Hour)
				w.toldOnce(t, "agent-bb", outcome, 4*time.Minute, 5*time.Minute)
				w.toldOnce(t, "agent-aa", "replied", 4*time.Minute, 5*time.Minute)
				w.toldOnce(t, "agent-cc", "replied", 32*time.Minute, 36*time.Minute)
			}, "agent-aa", "agent-bb", "agent-cc")
		})
	}
}

// Nothing supervises the task: the lead may wait for the answer, which goes at once.
func TestAnswerWithoutSupervisionGoesAtOnce(t *testing.T) {
	both(t, 120, func(t *testing.T, w *wakeWorld) {
		w.st.supervision = w.st.supervision[:len(w.st.supervision)-1]
		w.run(t)
		w.at(time.Minute)
		w.writes(t, "agent-aa")
		w.at(2 * time.Minute)
		w.answers("agent-aa")
		w.at(20 * time.Minute)
		w.toldOnce(t, "agent-aa", "replied", 2*time.Minute, 3*time.Minute)
	}, "agent-aa")
}

// The restart comes before the lead writes to the other Agent, or after it.
func TestWaitingAnswerOutlivesARestart(t *testing.T) {
	for name, restart := range map[string]time.Duration{"before_the_send": 4 * time.Minute, "after_the_send": 6 * time.Minute} {
		t.Run(name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				w.joins("agent-bb", "todo_agent-aa")
				stop := startRestartable(t, w)
				w.at(time.Minute)
				w.writes(t, "agent-aa")
				w.at(2 * time.Minute)
				w.answers("agent-aa")
				w.at(min(restart, 5*time.Minute))
				if restart > 5*time.Minute {
					w.writes(t, "agent-bb")
					w.at(restart)
				}
				stop()
				startRestartable(t, w)
				if restart < 5*time.Minute {
					w.at(5 * time.Minute)
					w.writes(t, "agent-bb")
				}
				w.working(3 * time.Hour)
				w.toldOnce(t, "agent-aa", "replied", 121*time.Minute+45*time.Second, 123*time.Minute)
			}, "agent-aa")
		})
	}
}

// The lead writes to the first Agent once more before its answer is told: that answer is out of date and never told, also
// after a restart. What the others answered keeps its time, and the new answer is told once.
func TestAnswerOfAnAgentThatIsAskedAgainIsNotTold(t *testing.T) {
	for _, tc := range []struct {
		name             string
		answers, restart bool // the other Agent answered before; the assistant restarts after the last send
	}{{"other_at_work", false, false}, {"other_answered", true, false}, {"other_at_work_restart", false, true}, {"other_answered_restart", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				w.joins("agent-bb", "todo_agent-aa")
				w.busy("agent-cc", "todo_agent-aa")
				stop := startRestartable(t, w)
				w.at(time.Minute)
				w.writes(t, "agent-aa")
				w.at(2 * time.Minute)
				w.answers("agent-aa")
				w.at(5 * time.Minute)
				w.writes(t, "agent-bb")
				if tc.answers {
					w.at(6 * time.Minute)
					w.answers("agent-bb")
				}
				w.at(8 * time.Minute)
				w.writes(t, "agent-aa")
				if tc.restart {
					w.at(9 * time.Minute)
					stop()
					startRestartable(t, w)
				}
				w.working(135 * time.Minute)
				if at := w.replies("agent-aa", "replied"); len(at) != 0 {
					t.Errorf("the answer from before the second question was told at %v", at)
				}
				if tc.answers {
					w.toldOnce(t, "agent-bb", "replied", 121*time.Minute+45*time.Second, 127*time.Minute)
				}
				if tc.restart {
					return // it does not know of the second question any more
				}
				w.working(140 * time.Minute)
				w.answers("agent-aa")
				if !tc.answers {
					w.answers("agent-bb")
				}
				w.working(6 * time.Hour)
				w.toldOnce(t, "agent-aa", "replied", 259*time.Minute+45*time.Second, 261*time.Minute)
				if !tc.answers {
					w.toldOnce(t, "agent-bb", "replied", 259*time.Minute+45*time.Second, 261*time.Minute)
				}
			}, "agent-aa")
		})
	}
}

// The answer is due while the lead is busy, and waits for the end of its turn. In that turn the lead writes to nobody, to the
// other Agent, or to the one that answered, whose old answer is out of date then.
func TestAnswerIsToldWhenTheBusyLeadIsFree(t *testing.T) {
	for name, asked := range map[string]string{"no_send": "", "other_asked": "agent-bb", "same_asked": "agent-aa"} {
		t.Run(name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				w.busy("agent-bb", "todo_agent-aa")
				w.run(t)
				w.at(time.Minute)
				w.writes(t, "agent-aa")
				w.at(2 * time.Minute)
				w.answers("agent-aa")
				w.working(110 * time.Minute)
				w.lead(true)
				w.working(125 * time.Minute)
				if asked != "" {
					w.writes(t, asked)
				}
				w.working(130 * time.Minute)
				if at := w.replies("agent-aa", "replied"); len(at) != 0 {
					t.Errorf("the busy lead was told at %v", at)
				}
				w.at(130*time.Minute + 10*time.Second)
				w.lead(false)
				w.working(4 * time.Hour)
				if asked != "agent-aa" {
					w.toldOnce(t, "agent-aa", "replied", 130*time.Minute, 133*time.Minute)
				} else if at := w.replies("agent-aa", "replied"); len(at) != 0 {
					t.Errorf("the answer from before the second question was told at %v", at)
				}
			}, "agent-aa")
		})
	}
}

// The first Agent answers the first question while the second one is still on its way to it. That answer is out of date all
// the same, also after a restart; the other Agent's keeps its time.
func TestAnswerThatCrossesTheNextQuestionIsNotTold(t *testing.T) {
	for name, restart := range map[string]bool{"same_process": false, "restart": true} {
		t.Run(name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				w.joins("agent-bb", "todo_agent-aa")
				w.busy("agent-cc", "todo_agent-aa")
				stop := startRestartable(t, w)
				w.at(time.Minute)
				w.writes(t, "agent-aa", "agent-bb")
				w.at(2*time.Minute + 20*time.Second)
				w.answers("agent-bb")
				w.at(2*time.Minute + 25*time.Second)
				hold, saved := make(chan struct{}), false
				w.front.(*askedHub).hold = hold
				time.AfterFunc(time.Second, func() { w.answers("agent-aa") })
				time.AfterFunc(10*time.Second, func() {
					saved = strings.Contains(string(w.st.rawSetting(relaySettingKey)), "(server/agent-aa): replied")
					close(hold)
				})
				w.writes(t, "agent-aa")
				if !saved {
					t.Fatal("the first answer was not seen before the second question arrived")
				}
				w.at(3 * time.Minute)
				if restart {
					stop()
					startRestartable(t, w)
				}
				w.working(3 * time.Hour)
				if at := w.replies("agent-aa", "replied"); len(at) != 0 {
					t.Errorf("the answer to the first question was told at %v", at)
				}
				w.toldOnce(t, "agent-bb", "replied", 121*time.Minute+45*time.Second, 123*time.Minute+30*time.Second)
			}, "agent-aa")
		})
	}
}

// The first Agent's answer began the wait, and is taken out because that Agent is asked again: what the other one answered
// later is still told when the first was due, also after a restart.
func TestAnswerKeepsTheDeadlineItShared(t *testing.T) {
	for name, restart := range map[string]bool{"same_process": false, "restart": true} {
		t.Run(name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				w.joins("agent-bb", "todo_agent-aa")
				w.busy("agent-cc", "todo_agent-aa")
				stop := startRestartable(t, w)
				w.at(time.Minute)
				w.writes(t, "agent-aa", "agent-bb")
				w.at(2 * time.Minute)
				w.answers("agent-aa")
				w.working(90 * time.Minute)
				w.answers("agent-bb")
				w.working(92 * time.Minute)
				w.writes(t, "agent-aa")
				w.working(93 * time.Minute)
				if restart {
					stop()
					startRestartable(t, w)
				}
				w.working(4 * time.Hour)
				if at := w.replies("agent-aa", "replied"); len(at) != 0 {
					t.Errorf("the answer from before the second question was told at %v", at)
				}
				w.toldOnce(t, "agent-bb", "replied", 121*time.Minute+45*time.Second, 123*time.Minute)
			}, "agent-aa")
		})
	}
}

func TestAnswerTheLeadReadIsNotTold(t *testing.T) {
	both(t, 120, func(t *testing.T, w *wakeWorld) {
		w.joins("agent-bb", "todo_agent-aa")
		w.run(t)
		w.at(time.Minute)
		w.writes(t, "agent-aa")
		w.at(2 * time.Minute)
		w.answers("agent-aa")
		w.at(5 * time.Minute)
		w.writes(t, "agent-bb")
		w.at(8 * time.Minute)
		w.tool(t, "agent_read", map[string]any{"machine": "server", "session_id": "agent-aa"})
		w.at(10 * time.Minute)
		w.answers("agent-bb")
		w.working(3 * time.Hour)
		if at := w.replies("agent-aa", "replied"); len(at) != 0 {
			t.Errorf("the answer that the lead read was told at %v", at)
		}
		w.toldOnce(t, "agent-bb", "replied", 40*time.Minute, 41*time.Minute)
	}, "agent-aa")
}

// The letter with the answer has no known outcome when the lead writes to another Agent: it settles under its own ID,
// and nothing tells the answer a second time.
func TestAnswerInDoubtIsToldOnceAfterAnotherSend(t *testing.T) {
	needsHold(t)
	for name, written := range map[string]bool{"went_in": true, "did_not": false} {
		t.Run(name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				front := w.front.(*askedHub).lossyHub
				w.joins("agent-bb", "todo_agent-aa")
				w.busy("agent-cc", "todo_agent-aa")
				w.run(t)
				w.at(time.Minute)
				w.writes(t, "agent-aa")
				w.at(2 * time.Minute)
				w.answers("agent-aa")
				w.working(110 * time.Minute)
				front.set(func() { front.lose, front.written, front.unreadable = 1, written, true })
				w.at(123 * time.Minute)
				w.writes(t, "agent-bb")
				w.at(124 * time.Minute)
				front.set(func() { front.unreadable = false })
				w.working(3 * time.Hour)
				w.answers("agent-bb")
				w.working(6 * time.Hour)
				w.toldOnce(t, "agent-aa", "replied", 121*time.Minute+45*time.Second, 128*time.Minute)
				w.toldOnce(t, "agent-bb", "replied", 299*time.Minute+45*time.Second, 301*time.Minute)
			}, "agent-aa")
		})
	}
}

// The same while the lead writes to the Agent whose answer is in doubt: the letter goes in as it was, or went in already,
// and the second answer is told once after it.
func TestAnswerInDoubtSettlesAsItWasWhenItsAgentIsAskedAgain(t *testing.T) {
	needsHold(t)
	for name, written := range map[string]bool{"went_in": true, "did_not": false} {
		t.Run(name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				front := w.front.(*askedHub).lossyHub
				w.joins("agent-bb", "todo_agent-aa")
				w.busy("agent-cc", "todo_agent-aa")
				w.run(t)
				w.at(time.Minute)
				w.writes(t, "agent-aa")
				w.at(2 * time.Minute)
				w.answers("agent-aa")
				w.at(5 * time.Minute)
				w.writes(t, "agent-bb")
				w.working(110 * time.Minute)
				front.set(func() { front.lose, front.written, front.unreadable = 1, written, true })
				w.at(123 * time.Minute)
				w.writes(t, "agent-aa")
				w.at(124 * time.Minute)
				front.set(func() { front.unreadable = false })
				w.working(3 * time.Hour)
				w.answers("agent-aa")
				w.answers("agent-bb")
				w.working(6 * time.Hour)
				if at := w.replies("agent-aa", "replied"); len(at) != 2 || at[0] > 128*time.Minute || at[1] < 299*time.Minute || at[1] > 301*time.Minute {
					t.Errorf("the two answers were told at %v, want each once", at)
				}
				if sent := w.hub.deliveredTo(wakeLead); len(sent) == 0 || len(front.lost) != 1 || sent[0].Text != front.lost[0] {
					t.Errorf("the letter in doubt was not settled as it was: %d sent, %d lost", len(sent), len(front.lost))
				}
				w.toldOnce(t, "agent-bb", "replied", 299*time.Minute, 301*time.Minute)
			}, "agent-aa")
		})
	}
}

// With supervision_batch_minutes 0 an answer waits only for the lead's cooldown, and a send to another Agent of the
// to-do has it wait for that one's answer.
func TestAnswersWithoutBatchInterval(t *testing.T) {
	both(t, 0, func(t *testing.T, w *wakeWorld) {
		w.joins("agent-cc", "todo_agent-bb")
		w.run(t)
		w.at(time.Minute)
		w.writes(t, "agent-aa", "agent-bb")
		w.at(2 * time.Minute)
		w.answers("agent-aa")
		w.at(4 * time.Minute)
		w.answers("agent-bb")
		w.at(6 * time.Minute)
		w.writes(t, "agent-cc")
		w.at(20 * time.Minute)
		w.answers("agent-cc")
		w.working(3 * time.Hour)
		later, last := 30*time.Minute+15*time.Second, 30*time.Minute+15*time.Second
		if w.config["supervision_digest_enabled"] == true { // it spaces the messages about one to-do, not all of the lead's
			later, last = 4*time.Minute+45*time.Second, 20*time.Minute+45*time.Second
		}
		w.toldOnce(t, "agent-aa", "replied", 2*time.Minute+45*time.Second, 2*time.Minute+45*time.Second)
		w.toldOnce(t, "agent-bb", "replied", later, later)
		w.toldOnce(t, "agent-cc", "replied", last, last)
	}, "agent-aa", "agent-bb")
}

// Without a batch interval, unset or 0 on either scheduling path, an answer that waits for the cooldown is withdrawn when the
// lead writes to another Agent of the to-do, after a restart too: one letter less, and the next answer does not wait for it.
func TestAnswerWithoutBatchIntervalIsWithdrawnAfterARestart(t *testing.T) {
	for name, digest := range map[string]bool{"unset": false, "legacy": false, "digest_policy": true} {
		replyWorld(t, name, digest, 0, func(t *testing.T, w *wakeWorld) {
			if name == "unset" {
				delete(w.config, "supervision_batch_minutes")
			}
			w.joins("agent-bb", "todo_agent-aa")
			w.busy("agent-cc", "todo_agent-aa")
			stop := startRestartable(t, w)
			w.at(time.Minute)
			w.writes(t, "agent-aa")
			w.at(2 * time.Minute)
			w.answers("agent-aa") // it goes at once and begins the cooldown
			w.at(4 * time.Minute)
			w.writes(t, "agent-aa")
			w.at(5 * time.Minute)
			w.answers("agent-aa")
			w.at(7 * time.Minute)
			if !strings.Contains(string(w.st.rawSetting(relaySettingKey)), "(server/agent-aa): replied") {
				t.Fatal("the second answer does not wait")
			}
			stop()
			w.lead(true)
			startRestartable(t, w)
			w.at(7*time.Minute + 30*time.Second)
			w.writes(t, "agent-bb")
			w.at(8 * time.Minute)
			w.lead(false)
			w.at(15 * time.Minute)
			w.answers("agent-bb")
			w.working(2 * time.Hour)
			w.toldOnce(t, "agent-aa", "replied", 2*time.Minute, 3*time.Minute)
			w.toldOnce(t, "agent-bb", "replied", 15*time.Minute, 16*time.Minute)
		}, "agent-aa")
	}
}

func TestWaitingAnswerGoesOnceBatchingIsSwitchedOff(t *testing.T) {
	both(t, 120, func(t *testing.T, w *wakeWorld) {
		w.joins("agent-cc", "todo_agent-bb")
		w.run(t)
		w.at(time.Minute)
		w.writes(t, "agent-aa", "agent-bb")
		w.at(2 * time.Minute)
		w.answers("agent-aa")
		w.answers("agent-bb")
		w.at(4 * time.Minute)
		w.writes(t, "agent-cc")
		w.at(5 * time.Minute)
		if rec := serveJSONRequest(t, w.svc, http.MethodPut, "/api/v1/assistant", `{"supervision_batch_minutes":0}`); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		w.working(3 * time.Hour)
		for _, id := range []string{"agent-aa", "agent-bb"} {
			w.toldOnce(t, id, "replied", 5*time.Minute, 6*time.Minute)
		}
	}, "agent-aa", "agent-bb")
}

// Two Agents of one to-do are asked together: what the first one answered waits from then on, not from the last answer.
func TestAnswersWaitFromTheFirstOne(t *testing.T) {
	both(t, 120, func(t *testing.T, w *wakeWorld) {
		w.joins("agent-bb", "todo_agent-aa")
		w.run(t)
		w.at(time.Minute)
		w.writes(t, "agent-aa", "agent-bb")
		w.at(2 * time.Minute)
		w.answers("agent-aa")
		w.working(100 * time.Minute)
		w.answers("agent-bb")
		w.working(5 * time.Hour)
		for _, id := range []string{"agent-aa", "agent-bb"} {
			w.toldOnce(t, id, "replied", 121*time.Minute+45*time.Second, 123*time.Minute)
		}
	}, "agent-aa")
}

// With batching off, a version that did not mark a wait yet left a report that waits for the lead's cooldown: in the busy
// lead's queue, or taken out of it again. The version that takes over has it wait to the end of that too.
func TestUnmarkedWaitOfAnOlderVersionRunsToItsEnd(t *testing.T) {
	for name, takeover := range map[string]time.Duration{"queued": 3*time.Minute + 30*time.Second, "gathered": 6 * time.Minute} {
		replyWorld(t, name, false, 0, func(t *testing.T, w *wakeWorld) {
			next := func(at time.Duration, step func()) {
				if since := time.Since(w.now); since < takeover && at > takeover {
					w.at(takeover)
					w.takeover(t)
				}
				w.at(at)
				step()
			}
			w.stop = startRestartable(t, w)
			next(time.Minute, func() { w.report(t, "agent-aa", "done", "first-done") }) // it goes at once and begins the lead's cooldown
			next(2*time.Minute, func() { w.report(t, "agent-aa", "done", "second-done") })
			next(3*time.Minute, func() {
				w.lead(true)
				w.question(t, "agent-bb", "withdrawn-question?") // it takes the second report along into the queue
			})
			next(4*time.Minute, func() { w.closeTodo(t, "todo_agent-bb") })
			next(4*time.Minute+30*time.Second, func() { w.lead(false) })
			next(40*time.Minute, func() {})
			if n, times := countDeliveredContaining(w, wakeLead, "second-done"); n != 1 || times[0] < 11*time.Minute || times[0] > 14*time.Minute {
				t.Errorf("the report was told %d time(s) at %v, want once after the cooldown", n, times)
			}
		}, "agent-aa", "agent-bb")
	}
}

// The same with batching on, which is switched off only after the newer version took over.
func TestUnmarkedWaitIsNotEndedBySwitchingBatchingOff(t *testing.T) {
	replyWorld(t, "legacy", false, 120, func(t *testing.T, w *wakeWorld) {
		w.stop = startRestartable(t, w)
		w.at(2 * time.Minute)
		w.report(t, "agent-aa", "done", "waiting-done")
		w.at(3 * time.Minute)
		w.lead(true)
		w.question(t, "agent-bb", "withdrawn-question?")
		w.at(3*time.Minute + 30*time.Second)
		w.takeover(t)
		w.at(4 * time.Minute)
		w.closeTodo(t, "todo_agent-bb")
		w.at(4*time.Minute + 30*time.Second)
		w.lead(false)
		w.at(7 * time.Minute)
		if rec := serveJSONRequest(t, w.svc, http.MethodPut, "/api/v1/assistant", `{"supervision_batch_minutes":0}`); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		w.working(40 * time.Minute)
		if n, times := countDeliveredContaining(w, wakeLead, "waiting-done"); n != 1 || times[0] < 16*time.Minute || times[0] > 19*time.Minute {
			t.Errorf("the report was told %d time(s) at %v, want once at its own time", n, times)
		}
	}, "agent-aa", "agent-bb")
}

// takeover restarts the assistant on what is saved, without the marks an older version did not write.
func (w *wakeWorld) takeover(t *testing.T) {
	t.Helper()
	w.stop()
	raw := string(w.st.rawSetting(relaySettingKey))
	old := strings.NewReplacer(`,\"cooling\":true`, "", `,\"batch\":true`, "", `,"cooling":true`, "", `,"batch":true`, "").Replace(raw)
	if !strings.Contains(old, "borrowed_window") || strings.Contains(old, "cooling") || strings.Contains(old, `batch\\":true`) {
		t.Fatalf("no wait without a mark is saved: %s", old)
	}
	w.st.seedSetting(relaySettingKey, json.RawMessage(old))
	w.stop = startRestartable(t, w)
}
