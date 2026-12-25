package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// helperBlocked is a report's line as its message has it. A later reminder quotes the report within a line of its own.
const helperBlocked = " the helper is blocked\n"

// A conversation that a safety check stopped waits for its owner. What Persona sends by itself, a supervision message or
// another conversation's, waits with it and goes in once it goes on. The refusals here are made-up records.

// rowsHub is a hub that keeps what each conversation shows waiting above its composer.
type rowsHub struct {
	*setupTestHub
	shown struct {
		sync.Mutex
		rows map[string][]string
	}
}

func (h *rowsHub) Snapshot(_ context.Context, snap assistant.Snapshot) (assistant.SnapshotResult, error) {
	h.shown.Lock()
	defer h.shown.Unlock()
	h.shown.rows = map[string][]string{}
	for _, v := range snap.Sessions {
		h.shown.rows[v.SessionID] = v.Queued
	}
	return assistant.SnapshotResult{}, nil
}

func (h *rowsHub) rows(conv string) []string {
	h.shown.Lock()
	defer h.shown.Unlock()
	return slices.Clone(h.shown.rows[conv])
}

type refusalWorld struct {
	*wakeWorld
	seen *rowsHub
	stop func()
}

// refusalBubble runs test in a world whose conversations and Agents are as set leaves them.
func refusalBubble(t *testing.T, name string, set func(*refusalWorld), test func(*testing.T, *refusalWorld)) {
	wakeBubble(t, name, func(t *testing.T, wake *wakeWorld) {
		w := &refusalWorld{wakeWorld: wake, seen: &rowsHub{setupTestHub: wake.hub}}
		w.front, w.home = w.seen, "/home/me"
		initCleanBaseTask(w.wakeWorld)
		for _, id := range []string{wakeLead, "other"} {
			w.change(id, func(s *proto.Session) { s.Cwd = "/home/me/.persona/assistant" })
		}
		set(w)
		w.stop = startRestartable(t, w.wakeWorld)
		test(t, w)
	})
}

func (w *refusalWorld) restart(t *testing.T) {
	w.stop()
	w.stop = startRestartable(t, w.wakeWorld)
}

func (w *refusalWorld) change(id string, change func(*proto.Session)) {
	w.hub.mu.Lock()
	defer w.hub.mu.Unlock()
	for i := range w.hub.sessions {
		if s := &w.hub.sessions[i]; s.SessionID == id {
			s.UpdatedAt = time.Now()
			change(s)
		}
	}
}

// refuse stops id as the node says it: its turn is over, and its record names the refusal.
func (w *refusalWorld) refuse(id string) {
	w.change(id, func(s *proto.Session) {
		s.Status, s.State = proto.StatusDone, proto.StateIdle
		s.SetRefusalStop(&proto.RefusalStop{ID: "line-1", Category: "frontier_llm", At: time.Now().UTC()})
	})
}

// until lets the manager run until after from the start, and tells it every step what the computer shows.
func (w *refusalWorld) until(step, after time.Duration) {
	for time.Since(w.now) < after {
		w.hub.mu.Lock()
		rows := slices.Clone(w.hub.sessions)
		w.hub.mu.Unlock()
		w.svc.SessionsChanged(context.Background(), assistant.DeviceSessions{MachineID: "server", Sessions: rows})
		<-time.After(step)
		synctest.Wait()
	}
}

func (w *refusalWorld) runFor(d time.Duration) { w.until(5*time.Second, time.Since(w.now)+d) }

// goesOn is a way in which a stopped conversation goes on.
type goesOn struct {
	name string
	do   func(*refusalWorld, string)
}

func ownerWrites(w *refusalWorld, id string) {
	w.svc.UserSpoke(context.Background(), assistant.SessionRef{MachineID: "server", SessionID: id})
	w.change(id, func(s *proto.Session) {
		s.Status, s.State = proto.StatusWorking, proto.StateWorking
		s.SetRefusalStop(nil)
	})
	w.runFor(40 * time.Second)
	w.change(id, func(s *proto.Session) { s.Status, s.State = proto.StatusDone, proto.StateIdle })
}

var waysOn = []goesOn{
	{"its owner writes there", ownerWrites},
	{"its owner picks another model and writes", func(w *refusalWorld, id string) {
		w.change(id, func(s *proto.Session) { s.Model = "another-model" }) // a pick sends nothing: it still stands on the refusal
		before := w.hub.attemptCount(id)
		w.runFor(2 * time.Minute)
		if n := w.hub.attemptCount(id); n != before {
			panic(fmt.Sprintf("picking a model alone let %d messages in", n-before))
		}
		ownerWrites(w, id)
	}},
	{"it goes on in another segment", func(w *refusalWorld, id string) {
		w.change(id, func(s *proto.Session) { // the row of the conversation is the new segment's, which refused nothing
			s.Status, s.State = proto.StatusIdle, proto.StateIdle
			s.SetRefusalStop(nil)
		})
	}},
}

func (w *refusalWorld) send(t *testing.T, from, to, text string) string {
	t.Helper()
	args, _ := json.Marshal(map[string]any{"id": to, "text": text})
	res := w.svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: from, Name: "conversation_send", Arguments: args})
	if res.IsError {
		t.Fatalf("conversation_send: %s", toolResultText(res))
	}
	return toolResultText(res)
}

// wantOnce checks that each of texts went into conv once, in that order.
func (w *refusalWorld) wantOnce(t *testing.T, conv string, texts ...string) {
	t.Helper()
	at := -1
	for _, text := range texts {
		var in []int
		for i, send := range w.hub.deliveredTo(conv) {
			if strings.Contains(send.Text, text) {
				in = append(in, i)
			}
		}
		if len(in) != 1 || in[0] < at {
			t.Fatalf("%q went into %s as messages %v, want once and after the one before it (%d); got:\n%s", text, conv, in, at, w.told(conv))
		}
		at = in[0]
	}
	if n := len(savedQueueHeads(w.st.setupTestStore, conv)); n != 0 {
		t.Errorf("%d still queued for %s", n, conv)
	}
}

// Letters of another conversation and a supervision message between them wait for the main conversation or a direction's
// lead while it stands on a refusal, however long and across restarts, and go in as they came once it goes on.
func TestLettersWaitForAConversationThatASafetyCheckStopped(t *testing.T) {
	for _, to := range []struct{ name, id, from string }{{"main", wakeLead, "other"}, {"a direction's lead", "other", wakeLead}} {
		for _, way := range waysOn {
			refusalBubble(t, to.name+"/"+way.name, func(w *refusalWorld) {
				addSupervisedTask(w.wakeWorld, "todo_held", to.id, "helper", nil)
				w.refuse(to.id)
			}, func(t *testing.T, w *refusalWorld) {
				w.runFor(time.Minute)
				if said := w.send(t, to.from, to.id, "first letter"); !strings.Contains(said, "not delivered") || !strings.Contains(said, "safety check") || strings.Contains(said, "Sent to") {
					t.Errorf("the sender was told %q, want that it is held and why", said)
				}
				w.runFor(20 * time.Second)
				w.report(t, "helper", "blocked", "the helper is blocked")
				w.runFor(time.Minute)
				w.send(t, to.from, to.id, "second letter")
				w.runFor(10 * time.Minute)
				w.restart(t)
				w.runFor(30 * time.Minute)
				if n := w.hub.attemptCount(to.id); n != 0 {
					t.Fatalf("%d messages went into the stopped conversation:\n%s", n, w.told(to.id))
				}
				if rows := w.seen.rows(to.id); len(rows) != 3 || !strings.Contains(rows[0], "first letter") || !strings.Contains(rows[1], "督办消息") || !strings.Contains(rows[2], "second letter") {
					t.Errorf("shown waiting: %q, want the three in order", rows)
				}
				way.do(w, to.id)
				w.runFor(15 * time.Minute)
				w.restart(t)
				w.runFor(15 * time.Minute)
				w.wantOnce(t, to.id, "first letter", helperBlocked, "second letter")
				if rows := w.seen.rows(to.id); len(rows) != 0 {
					t.Errorf("still shown waiting: %q", rows)
				}
			})
		}
	}
}

// taskLeader has Agent "leader" lead the task that Agent "helper" works for.
func taskLeader(w *refusalWorld) {
	addSupervisedTask(w.wakeWorld, "todo_leader", wakeLead, "leader", nil)
	w.st.agents[len(w.st.agents)-1].Source = "leader"
	addSupervisedTask(w.wakeWorld, "todo_part", "server/leader", "helper", func(_ *db.TodoRow, sup *db.TodoSupervisionRow) { sup.SupervisorSource = "" })
	w.st.agents[len(w.st.agents)-1].Source, w.st.agents[len(w.st.agents)-1].Via = "worker", "todo_leader"
}

// A task's leader is an Agent, which has no queue of the manager's: what its workers report stays gathered.
func TestSupervisionWaitsForATaskLeaderThatASafetyCheckStopped(t *testing.T) {
	for _, status := range []string{proto.StatusDone, proto.StatusOffline} {
		for _, way := range waysOn {
			refusalBubble(t, status+"/"+way.name, func(w *refusalWorld) {
				taskLeader(w)
				w.refuse("leader")
				w.change("leader", func(s *proto.Session) { s.Status = status })
			}, func(t *testing.T, w *refusalWorld) {
				w.runFor(time.Minute)
				w.report(t, "helper", "blocked", "the helper is blocked")
				w.runFor(10 * time.Minute)
				w.restart(t)
				w.runFor(30 * time.Minute)
				if n := w.hub.attemptCount("leader"); n != 0 {
					t.Fatalf("%d messages went into the stopped leader:\n%s", n, w.told("leader"))
				}
				if told := w.told(wakeLead); strings.Contains(told, "the helper is blocked") {
					t.Errorf("a leader that waits for its owner was passed over:\n%s", told)
				}
				way.do(w, "leader")
				w.runFor(15 * time.Minute)
				w.restart(t)
				w.runFor(15 * time.Minute)
				w.wantOnce(t, "leader", helperBlocked)
			})
		}
	}
}

// A retry to a task's leader that was already running when a safety check stopped it waits as well, and is taken up after.
func TestRunningRetryWaitsForATaskLeaderThatASafetyCheckStopped(t *testing.T) {
	refusalBubble(t, "", taskLeader, func(t *testing.T, w *refusalWorld) {
		w.hub.setFail("leader", &rpc.Error{Code: proto.CodeAgentStopped, Message: "it has stopped", Data: json.RawMessage(`{"delivered":"none"}`)})
		w.runFor(time.Minute)
		w.report(t, "helper", "blocked", "the helper is blocked")
		w.runFor(time.Minute)
		tries := w.hub.attemptCount("leader")
		w.refuse("leader")
		w.hub.setFail("leader", nil)
		w.runFor(2 * time.Hour)
		if n := w.hub.attemptCount("leader"); tries == 0 || n != tries {
			t.Fatalf("%d tries before the leader was stopped and %d after, want some and none", tries, n-tries)
		}
		ownerWrites(w, "leader")
		w.runFor(3 * time.Minute) // not at the next try of a retry that waits half an hour between two
		w.wantOnce(t, "leader", helperBlocked)
	})
}

// Another Agent that takes the task over leads it: what waited for the stopped one goes to it, and nothing goes there.
func TestSupervisionGoesToTheAgentThatTakesOverFromAStoppedLeader(t *testing.T) {
	refusalBubble(t, "", func(w *refusalWorld) {
		taskLeader(w)
		w.refuse("leader")
	}, func(t *testing.T, w *refusalWorld) {
		w.runFor(time.Minute)
		w.report(t, "helper", "blocked", "the helper is blocked")
		w.runFor(20 * time.Minute)
		w.stop()
		next := w.st.agents[slices.IndexFunc(w.st.agents, func(a db.TodoAgentRow) bool { return a.SessionID == "leader" })]
		next.SessionID, next.Cwd, next.LinkedAt = "leader2", "/code/leader2", time.Now().UTC()
		w.st.agents = append(w.st.agents, next)
		w.hub.mu.Lock()
		w.hub.sessions = append(w.hub.sessions, proto.Session{SessionID: "leader2", MachineID: "server", PaneID: "%2", Cwd: "/code/leader2",
			Agent: "claude", Status: proto.StatusIdle, State: proto.StateIdle, Title: "leader2", UpdatedAt: time.Now()})
		w.hub.mu.Unlock()
		w.stop = startRestartable(t, w.wakeWorld)
		w.runFor(15 * time.Minute)
		w.wantOnce(t, "leader2", helperBlocked)
		if n := w.hub.attemptCount("leader"); n != 0 {
			t.Errorf("%d messages went into the stopped leader:\n%s", n, w.told("leader"))
		}
	})
}

// Some signals are only gathered, never queued, since they are looked at again right before they go. They wait and are shown
// all the same.
func TestGatheredSignalIsShownWaitingForAStoppedConversation(t *testing.T) {
	refusalBubble(t, "", func(w *refusalWorld) {
		w.matter(wakeStep, "", 3*time.Hour)
		w.st.matters[wakeStep] = "ok" // until it is found to be without work
		w.refuse(wakeLead)
	}, func(t *testing.T, w *refusalWorld) {
		w.runFor(10 * time.Minute)
		w.restart(t)
		w.runFor(10 * time.Minute)
		if n, queued := w.hub.attemptCount(wakeLead), len(savedQueueHeads(w.st.setupTestStore, wakeLead)); n != 0 || queued != 0 {
			t.Fatalf("%d messages went into the stopped conversation and %d are queued, want none", n, queued)
		}
		if rows := w.seen.rows(wakeLead); !slices.Equal(rows, []string{"督办消息"}) {
			t.Errorf("shown waiting: %q, want the supervision message", rows)
		}
		ownerWrites(w, wakeLead)
		w.runFor(3 * time.Minute)
		w.wantOnce(t, wakeLead, wakeStep)
		if rows := w.seen.rows(wakeLead); len(rows) != 0 {
			t.Errorf("still shown waiting: %q", rows)
		}
	})
}

// Neither the day a letter has nor a restart just as the conversation goes on takes one away: its owner may come days later.
func TestLetterHeldForDaysGoesInOnceItsConversationGoesOn(t *testing.T) {
	refusalBubble(t, "", func(w *refusalWorld) { w.refuse(wakeLead) }, func(t *testing.T, w *refusalWorld) {
		w.runFor(time.Minute)
		w.send(t, "other", wakeLead, "a letter from days ago")
		w.until(5*time.Minute, 50*time.Hour)
		w.restart(t)
		w.until(5*time.Minute, 75*time.Hour)
		if n := w.hub.attemptCount(wakeLead); n != 0 {
			t.Fatalf("%d messages went into the stopped conversation", n)
		}
		w.stop() // its owner writes there, and the manager comes back to a conversation that is not stopped any more
		w.change(wakeLead, func(s *proto.Session) { s.SetRefusalStop(nil) })
		w.stop = startRestartable(t, w.wakeWorld)
		w.runFor(10 * time.Minute)
		w.wantOnce(t, wakeLead, "a letter from days ago")
		if told := w.told("other"); strings.Contains(told, "not delivered") || strings.Contains(told, "was not sent") {
			t.Errorf("its sender was told that it did not arrive:\n%s", told)
		}
	})
}

// What the owner did there themselves goes in at once, past everything that waits.
func TestOwnersAnswerGoesIntoAStoppedConversation(t *testing.T) {
	for name, mark := range map[string]string{"a question asked without waiting": "owner", "a card or a to-do": "by_owner"} {
		refusalBubble(t, name, func(w *refusalWorld) {
			w.refuse(wakeLead)
			at := w.now.Add(-time.Minute)
			w.st.seedSetting(relaySettingKey, map[string]any{"queue": map[string]any{wakeLead: []map[string]any{
				{"from": "other", "from_title": "Other", "tool": "conversation_send", "text": "a letter", "at": at, "queued_at": at},
				{"from": "ask-0", "from_title": "A question", "tool": "ask_answer", "text": "its default was taken", "at": at, "queued_at": at},
				{"from": "ask-1", "from_title": "A question", "tool": "ask_answer", "text": "the owner's answer", mark: true, "at": at, "queued_at": at},
			}}})
		}, func(t *testing.T, w *refusalWorld) {
			w.runFor(5 * time.Minute)
			if told := w.told(wakeLead); !strings.Contains(told, "the owner's answer") || strings.Contains(told, "a letter") || strings.Contains(told, "its default was taken") {
				t.Fatalf("went in: %q, want the owner's answer alone", told)
			}
			w.restart(t)
			ownerWrites(w, wakeLead)
			w.runFor(10 * time.Minute)
			w.wantOnce(t, wakeLead, "the owner's answer", "a letter", "its default was taken")
		})
	}
}

// A direction whose process ended while a safety check had it stopped keeps what it has to decide, past the time after which
// the main conversation takes over from one that is gone.
func TestStoppedDirectionKeepsWhatItHasToDecideWhileItsProcessIsGone(t *testing.T) {
	refusalBubble(t, "", func(w *refusalWorld) {
		addSupervisedTask(w.wakeWorld, "todo_direction", "other", "helper", nil)
		w.refuse("other")
		w.change("other", func(s *proto.Session) { s.Status = proto.StatusOffline })
	}, func(t *testing.T, w *refusalWorld) {
		w.runFor(time.Minute)
		w.report(t, "helper", "blocked", "the helper has a question")
		w.runFor(35 * time.Minute)
		if n := w.hub.attemptCount("other"); n != 0 || strings.Contains(w.told(wakeLead), "the helper has a question") {
			t.Fatalf("tried the stopped direction %d times, and the main conversation was told %q", n, w.told(wakeLead))
		}
		waysOn[2].do(w, "other")
		w.runFor(8 * time.Minute)
		w.wantOnce(t, "other", "the helper has a question")
	})
}

// The owner's own message is not the manager's to hold, and a conversation that stands on nothing takes everything as before:
// one that is idle, one whose turn failed otherwise and one that only once was refused.
func TestOnlyAStandingRefusalHoldsLetters(t *testing.T) {
	refusalBubble(t, "the owner's own message", func(w *refusalWorld) { w.refuse(wakeLead) }, func(t *testing.T, w *refusalWorld) {
		w.runFor(time.Minute)
		if _, err := w.svc.SendParams(t.Context(), assistant.SendParams{MachineID: "server", SessionID: wakeLead,
			Params: map[string]any{"session_id": wakeLead, "text": "Go on"}}); err != nil {
			t.Errorf("the owner's message was held up: %v", err)
		}
	})
	for name, change := range map[string]func(*proto.Session){
		"idle":                      func(*proto.Session) {},
		"its turn failed":           func(s *proto.Session) { s.TurnError, s.TurnErrorKind = "API Error: 503", proto.TurnErrorUser },
		"it went on from a refusal": func(s *proto.Session) { s.LastText = "API Error: safeguards flagged this message" },
	} {
		refusalBubble(t, name, func(w *refusalWorld) { w.change(wakeLead, change) }, func(t *testing.T, w *refusalWorld) {
			w.runFor(time.Minute)
			if said := w.send(t, "other", wakeLead, "a letter"); !strings.Contains(said, "Sent to") {
				t.Errorf("the sender was told %q, want that it was sent", said)
			}
			w.report(t, "worker", "blocked", "the worker is blocked")
			w.runFor(3 * time.Minute)
			w.wantOnce(t, wakeLead, "a letter", "the worker is blocked")
		})
	}
}

// The reminder that a letter still waits says why, also where the conversation's process has ended.
func TestSenderHearsThatTheConversationStandsOnARefusal(t *testing.T) {
	for _, status := range []string{proto.StatusDone, proto.StatusOffline} {
		refusalBubble(t, status, func(w *refusalWorld) {
			w.config["relay_queue_alert_minutes"] = 10
			w.refuse(wakeLead)
			w.change(wakeLead, func(s *proto.Session) { s.Status = status })
		}, func(t *testing.T, w *refusalWorld) {
			w.runFor(time.Minute)
			w.send(t, "other", wakeLead, "a letter")
			w.runFor(30 * time.Minute)
			if told := w.told("other"); strings.Count(told, "without delivery") != 1 || !strings.Contains(told, "a safety check stopped") {
				t.Errorf("the sender was told %q, want once that it waits and why", told)
			}
		})
	}
}
