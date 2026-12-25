package integration_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

func (w *world) post(path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	w.svc.ServeHTTP(rec, r)
	return rec
}

// says has the owner send text to chat.
func (w *world) says(chat, text string) {
	w.t.Helper()
	w.svc.UserSpoke(context.Background(), assistantwire.SessionRef{MachineID: server, SessionID: chat})
	w.must(w.svc.Call(context.Background(), server, assistant.DeviceSessionSend, map[string]any{"session_id": chat, "text": text, "client_msg_id": "owner: " + text}, nil))
}

// ends has the turn the conversation is in end as change leaves its row, and its computer say so.
func (w *world) ends(chat string, change func(*proto.Session)) {
	w.t.Helper()
	id := w.active(chat)
	w.pc.set(func() {
		s := w.pc.sessions[id]
		s.SetRefusalStop(nil)
		s.Status, s.State, s.UpdatedAt = proto.StatusIdle, proto.StateIdle, time.Now()
		change(&s)
		w.pc.sessions[id] = s
		w.pc.refused[id], w.pc.spoken[id], w.pc.working[id] = false, true, false
	})
	w.list()
}

// toldTimes waits for n notifications.
func (w *world) toldTimes(n int) {
	w.t.Helper()
	w.until(fmt.Sprintf("told %d times", n), func() bool { return len(w.pc.told()) >= n })
}

// untouched fails if anything was done in or to a conversation that its owner did not ask for: a new segment, a message, a
// compaction, another model or a line of its own.
func (w *world) untouched(chat string) {
	w.t.Helper()
	w.still()
	for _, method := range []string{"assistant.segment.prepare", "assistant.segment.retire", assistant.DeviceSessionSend, assistant.DeviceAssistantSend,
		assistant.DeviceAssistantCompact, assistant.DeviceSessionStart, "session.set_model"} {
		if calls := w.pc.asked(method); len(calls) != 0 {
			w.t.Errorf("%s by itself: %v", method, calls)
		}
	}
	if id := w.active(chat); id != chat {
		w.t.Errorf("the conversation is in %s now", id)
	}
	if notes := w.notes(chat); len(notes) != 0 {
		w.t.Errorf("in the conversation: %v", notes)
	}
	if pending, err := w.st.ConversationInputPending(context.Background(), server, chat); err != nil || pending {
		w.t.Errorf("a message waits there: %v %v", pending, err)
	}
	if got := w.events(); len(got) != 0 {
		w.t.Errorf("written down to go on from: %+v", got)
	}
}

type event struct{ State, Reason string }

// events are the stops an earlier version wrote down that it took a conversation on from.
func (w *world) events() []event {
	w.t.Helper()
	var kept struct {
		Events []event `json:"events"`
	}
	_, err := w.st.Setting(context.Background(), "assistant.refusal_continuations", &kept)
	w.must(err)
	return kept.Events
}

// The first refusal stops a conversation of every kind, and so does the next: its owner is told, and nothing else is
// done, though a backup is saved and there is a to-do to go on with.
func TestEveryKindStopsAtOnce(t *testing.T) {
	for _, chat := range []string{mainChat, leadChat, plain} {
		for name, category := range map[string]string{"a mistaken one": mistaken, "another one": "cyber", "one of no category": proto.RefusalCategoryUnknown} {
			t.Run(chat+", "+name, func(t *testing.T) {
				w := newWorld(t, "codex")
				w.refuse(chat, category)
				w.toldTimes(1)
				w.untouched(chat)
				n := w.pc.told()[0]
				for _, want := range []string{"will not send it again", "will not go on by itself or switch models", "1 to-do of this conversation is not finished", "tap the model name", "“Go on”"} {
					if !strings.Contains(n.Body, want) {
						t.Errorf("no %q in what its owner is told:\n%s", want, n.Body)
					}
				}
				if n.SessionID != chat || !strings.Contains(n.Title, "Chat "+chat) || category != proto.RefusalCategoryUnknown && !strings.Contains(n.Body, category) {
					t.Errorf("told of %s: %s\n%s", n.SessionID, n.Title, n.Body)
				}
				for _, wrong := range []string{"Before an update", "Publish", asked, refusal} {
					if strings.Contains(n.Body, wrong) {
						t.Errorf("%q is in what its owner is told:\n%s", wrong, n.Body)
					}
				}
				w.refuse(chat, category)
				w.toldTimes(2)
				w.untouched(chat)
				if n := len(w.pc.told()); n != 2 {
					t.Errorf("told %d times of two stops", n)
				}
			})
		}
	}
}

// A to-do's title can be the first words of what its owner asked, so the notification has the number of them and no title.
func TestTheNoticeHasNoTitleOfAToDo(t *testing.T) {
	w := newWorld(t)
	w.stop()
	title := strings.TrimSpace(asked[:40])
	w.must(w.st.CreateTodo(t.Context(), db.TodoRow{ID: "todo_asked", Title: title, Notes: asked, Origin: plain, ConversationID: plain, CreatedAt: time.Now(), ItemType: "task"}))
	w.start()
	w.refuse(plain, "cyber")
	w.toldTimes(1)
	if n := w.pc.told()[0]; strings.Contains(n.Title+n.Body, title) || !strings.Contains(n.Body, "2 to-dos of this conversation are not finished") {
		t.Errorf("told %s\n%s", n.Title, n.Body)
	}
}

// The notification of a conversation in a space whose words stay there has none of them.
func TestAStopInAPrivateSpace(t *testing.T) {
	w := newWorld(t)
	w.pc.set(func() {
		s := w.pc.sessions[plain]
		s.Space = assistant.SpaceHealth
		w.pc.sessions[plain] = s
	})
	w.refuse(plain, mistaken)
	w.toldTimes(1)
	n := w.pc.told()[0]
	if text := n.Title + "\n" + n.Body; strings.Contains(text, plain) || strings.Contains(text, "to-do") || strings.Contains(text, mistaken) || n.Track != assistant.SpaceHealth {
		t.Errorf("told of %s:\n%s", n.Track, text)
	}
}

// A manager that starts tells of a stop nobody was told of, and of no other, and does nothing else about either.
func TestAStopOverARestart(t *testing.T) {
	for name, told := range map[string]bool{"told before it": true, "not told before it": false} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "codex")
			if !told {
				w.stop()
			}
			w.refuse(plain, mistaken)
			if told {
				w.toldTimes(1)
				w.still() // until the log has it: a push cut off before that is made again under its ID, which the hub drops
			}
			w.start()
			w.list()
			w.toldTimes(1)
			w.untouched(plain)
			if n := len(w.pc.told()); n != 1 {
				t.Errorf("told %d times", n)
			}
		})
	}
}

// What the owner writes goes into the conversation as it is, once, whether they were told of the stop or not yet.
func TestTheOwnersMessage(t *testing.T) {
	for name, told := range map[string]bool{"after they were told": true, "right away": false} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "codex")
			w.refuse(plain, mistaken)
			if told {
				w.toldTimes(1)
			}
			w.says(plain, "Do the index first")
			w.list()
			w.still()
			if sent := w.pc.sends(""); len(sent) != 1 || sent[0].str("session_id") != plain || sent[0].str("text") != "Do the index first" {
				t.Errorf("sent %v", sent)
			}
			if len(w.pc.prepared()) != 0 || len(w.pc.told()) > 1 || len(w.events()) != 0 {
				t.Errorf("moved %v, told %+v, written down %+v", w.pc.prepared(), w.pc.told(), w.events())
			}
		})
	}
}

// The owner's Stop on a conversation that stands on a refusal starts nothing.
func TestTheOwnersStop(t *testing.T) {
	w := newWorld(t, "codex")
	w.refuse(plain, mistaken)
	w.must(w.svc.Call(t.Context(), server, "session.interrupt", map[string]any{"session_id": plain}, nil))
	w.list()
	w.untouched(plain)
	if n := len(w.pc.told()); n > 1 {
		t.Errorf("told %d times", n)
	}
}

// switches has the owner pick launcher for chat.
func (w *world) switches(chat, launcher string) {
	w.t.Helper()
	c, err := w.st.LogicalConversation(context.Background(), server, chat)
	w.must(err)
	epoch := int64(1)
	if c != nil {
		epoch = c.Epoch
	}
	body := fmt.Sprintf(`{"source_machine_id":"server","operation_id":"owner-%s","expected_epoch":%d,"machine_id":"server","launcher":%q,"model":"gpt-5.5","effort":"high"}`, launcher, epoch, launcher)
	if rec := w.post("/api/v1/assistant/conversations/"+chat+"/switch", body); rec.Code >= 300 {
		w.t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	w.until("on "+launcher, func() bool { id := w.active(chat); return id != chat && w.pc.session(id).Launcher == launcher })
}

// What the owner is told to do works: they pick another model, and their own message goes to it. So does a switch of a
// conversation that nothing stopped.
func TestTheOwnerSwitchesTheModel(t *testing.T) {
	for _, chat := range []string{mainChat, leadChat, plain} {
		for name, refused := range map[string]bool{"after a refusal": true, "without one": false} {
			t.Run(chat+", "+name, func(t *testing.T) {
				w := newWorld(t)
				if refused {
					w.refuse(chat, mistaken)
					w.toldTimes(1)
				}
				w.switches(chat, "codex")
				w.still()
				if sent := w.pc.sends(""); len(sent) != 0 {
					t.Fatalf("sent before the owner said anything: %v", sent)
				}
				w.says(chat, "Go on")
				w.until("sent", func() bool { return len(w.pc.sends("")) > 0 })
				w.still()
				sent := w.pc.sends("")
				if len(sent) != 1 || sent[0].str("session_id") != w.active(chat) || !strings.HasSuffix(sent[0].str("text"), "Go on") || len(w.pc.prepared()) != 1 {
					t.Errorf("sent %v, prepared %v", sent, w.pc.prepared())
				}
			})
		}
	}
}

// A blank or summarized segment the owner asks for in a conversation that nothing stopped comes as before.
func TestAnOrdinaryNewSegment(t *testing.T) {
	for _, carry := range []string{"summary", "none"} {
		t.Run(carry, func(t *testing.T) {
			w := newWorld(t)
			body := fmt.Sprintf(`{"operation_id":"mine","expected_epoch":1,"machine_id":"server","carry":%q}`, carry)
			if rec := w.post("/api/v1/assistant/conversations/"+plain+"/new-segment", body); rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			w.until("in a new segment", func() bool { return w.active(plain) != plain })
			w.says(plain, "What is left?")
			w.until("sent", func() bool { return len(w.pc.sends("")) > 0 })
			text := w.pc.sends(w.active(plain))[0].str("text")
			if !strings.HasSuffix(text, "What is left?") || strings.Contains(text, asked) != (carry == "summary") {
				t.Errorf("the first message:\n%s", text)
			}
			if s := w.pc.session(w.active(plain)); s.Launcher != "claude" || len(w.pc.told()) != 0 {
				t.Errorf("on %s, told %+v", s.Launcher, w.pc.told())
			}
		})
	}
}

// A conversation that ran out of its quota, with nothing refused, still goes on on the saved backup.
func TestTheQuotaFallbackStays(t *testing.T) {
	for _, chat := range []string{mainChat, leadChat, plain} {
		t.Run(chat, func(t *testing.T) {
			w := newWorld(t, "codex")
			w.says(chat, "Index the notes")
			w.list()
			reset := time.Now().Add(2 * time.Hour)
			w.ends(chat, func(s *proto.Session) {
				s.TurnError, s.TurnErrorKind, s.TurnErrorResetsAt = "You've hit your session limit", proto.TurnErrorUsageLimit, &reset
			})
			w.until("on the backup, and going on", func() bool { id := w.active(chat); return id != chat && len(w.pc.sends(id)) == 1 })
			if s := w.pc.session(w.active(chat)); s.Launcher != "codex" || len(w.pc.told()) != 0 {
				t.Errorf("on %s, told %+v", s.Launcher, w.pc.told())
			}
		})
	}
}

func (c *computer) session(id string) (s proto.Session) {
	c.set(func() { s = c.sessions[id] })
	return s
}
