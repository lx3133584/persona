package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// Letters that told the lead nothing it could act on yet, or something it was told in the same letter.

// outboxStore is a wakeStore with what the outbox of a to-do's wakes needs.
type outboxStore struct{ *wakeStore }

func (s outboxStore) UpdateSetting(_ context.Context, key string, edit func(json.RawMessage) (json.RawMessage, error)) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := edit(s.settings[key])
	if err == nil {
		s.settings[key] = next
		s.revs[key]++
	}
	return next, err
}

const coveredWake, reviewWait = "signal=covered_by_done", "signal=cardless_wait"

// lettersWith is when the lead was told text, and what else each of those letters says.
func (w *wakeWorld) lettersWith(text string) (at []time.Duration, sent []string) {
	for _, send := range w.hub.deliveredTo(wakeLead) {
		if strings.Contains(send.Text, text) {
			at, sent = append(at, send.At.Sub(w.now).Round(time.Second)), append(sent, send.Text)
		}
	}
	return at, sent
}

func (w *wakeWorld) letterOnce(t *testing.T, text string, from, to time.Duration) string {
	t.Helper()
	at, sent := w.lettersWith(text)
	if len(at) != 1 || at[0] < from || at[0] > to {
		t.Errorf("%q was told at %v, want once from %v to %v; letters:\n%s", text, at, from, to, w.told(wakeLead))
		return ""
	}
	return sent[0]
}

// covered has the to-do of agent-bb, which is at work all the time, covered by the one of agent-aa.
func (w *wakeWorld) covered() {
	w.store = outboxStore{w.st}
	w.agent("agent-bb", func(s *proto.Session) { s.Status, s.State = proto.StatusWorking, proto.StateWorking })
	i := slices.IndexFunc(w.st.todos, func(t db.TodoRow) bool { return t.ID == "todo_agent-bb" })
	w.st.todos[i].CoveredBy = "todo_agent-aa"
}

// That the task which takes over another one ended is no news to hurry for: it waits out the batch interval, or goes with
// the first letter that does not wait.
func TestEndOfTheTaskThatTakesOverWaitsForTheBatch(t *testing.T) {
	t.Run("alone", func(t *testing.T) {
		both(t, 120, func(t *testing.T, w *wakeWorld) {
			w.covered()
			w.run(t)
			w.at(time.Minute)
			w.closeTodo(t, "todo_agent-aa")
			w.working(4 * time.Hour)
			w.letterOnce(t, coveredWake, 120*time.Minute+45*time.Second, 122*time.Minute)
		}, "agent-aa", "agent-bb")
	})
	t.Run("with_a_question", func(t *testing.T) {
		both(t, 120, func(t *testing.T, w *wakeWorld) {
			w.covered()
			w.run(t)
			w.at(time.Minute)
			w.closeTodo(t, "todo_agent-aa")
			w.at(9 * time.Minute)
			w.question(t, "agent-cc", "which-way?")
			w.working(4 * time.Hour)
			if text := w.letterOnce(t, coveredWake, 9*time.Minute, 10*time.Minute); !strings.Contains(text, "which-way?") {
				t.Errorf("it did not go with the question: %s", text)
			}
		}, "agent-aa", "agent-bb", "agent-cc")
	})
	t.Run("restart_and_busy_lead", func(t *testing.T) {
		both(t, 120, func(t *testing.T, w *wakeWorld) {
			w.covered()
			stop := startRestartable(t, w)
			w.at(time.Minute)
			w.closeTodo(t, "todo_agent-aa")
			w.at(9 * time.Minute)
			stop()
			startRestartable(t, w)
			w.working(110 * time.Minute)
			w.lead(true)
			w.working(130 * time.Minute)
			if at, _ := w.lettersWith(coveredWake); len(at) != 0 {
				t.Errorf("the busy lead was told at %v", at)
			}
			w.at(130*time.Minute + 10*time.Second)
			w.lead(false)
			w.working(5 * time.Hour)
			w.letterOnce(t, coveredWake, 130*time.Minute, 133*time.Minute)
		}, "agent-aa", "agent-bb")
	})
	t.Run("no_batch_interval", func(t *testing.T) {
		both(t, 0, func(t *testing.T, w *wakeWorld) {
			w.covered()
			w.run(t)
			w.at(time.Minute)
			w.closeTodo(t, "todo_agent-aa")
			w.working(2 * time.Hour)
			w.letterOnce(t, coveredWake, time.Minute, 2*time.Minute)
		}, "agent-aa", "agent-bb")
	})
}

// finished has the worker's to-do wait for the lead's review since the start, after a turn that is judged done.
func (w *wakeWorld) finished() {
	since := w.now.UTC().Truncate(time.Microsecond)
	key := "review@" + since.Format(time.RFC3339Nano)
	v := &w.st.supervision[0]
	v.State, v.UpdatedAt, v.PendingSince = "pending_review", since, &since
	v.Reviews, _ = json.Marshal([]map[string]any{{"at": w.now, "verdict": "rework"}}) // it is no fresh assignment that nobody looked at
	w.worker(func(s *proto.Session) { s.Status, s.State, s.UpdatedAt = proto.StatusIdle, proto.StateIdle, w.now })
	w.st.seedSetting("assistant.task_turns", map[string]any{"since": w.now.Add(-time.Hour), "turns": map[string]any{wakeTodo: map[string]any{
		"machine": "server", "session": "worker", "key": "turn-1", "state": "done", "work": since, "at": since, "seen": since,
		"judged": map[string]any{"check": map[string]any{"verdict": "done"}, "at": since},
		"signal": map[string]any{"kind": "review", "key": key, "machine": "server"},
	}}})
}

// overdueApart is that the lead is told once that the task finished, from news on, and once that its review is overdue, from late on.
func (w *wakeWorld) overdueApart(t *testing.T, finished string, news, late time.Duration) {
	t.Helper()
	if text := w.letterOnce(t, finished, news, news+2*time.Minute); strings.Contains(text, reviewWait) {
		t.Errorf("one letter says that the task finished and that its review is overdue: %s", text)
	}
	w.letterOnce(t, reviewWait, late, late+2*time.Minute)
}

// The lead has ten minutes to review a finished task from when it was told of it, not from when the task finished: the two
// never come in one letter. That the review is overdue waits half an hour for company, as before.
func TestReviewIsNotOverdueBeforeTheLeadKnowsOfIt(t *testing.T) {
	const news = "signal=review"
	t.Run("batched", func(t *testing.T) {
		both(t, 120, func(t *testing.T, w *wakeWorld) {
			w.finished()
			w.run(t)
			w.working(110 * time.Minute)
			w.overdueApart(t, news, 30*time.Minute, 70*time.Minute)
		})
	})
	t.Run("done_report", func(t *testing.T) {
		both(t, 120, func(t *testing.T, w *wakeWorld) {
			w.finished()
			w.run(t)
			w.at(time.Minute)
			w.report(t, "worker", "done", "report-of-the-work")
			w.working(110 * time.Minute)
			w.overdueApart(t, "report-of-the-work", 15*time.Minute, 55*time.Minute)
		})
	})
	// The lead is busy when the news is due. A restart comes while it waits in the batch, in the busy lead's queue, or after
	// the lead had it.
	for name, restart := range map[string]time.Duration{"busy_lead": 0, "restart_batched": 20 * time.Minute, "restart_queued": 40 * time.Minute, "restart_told": 55 * time.Minute} {
		t.Run(name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				w.finished()
				stop := startRestartable(t, w)
				next := func(at time.Duration, step func()) {
					if time.Since(w.now) < restart && at > restart {
						w.working(restart)
						stop()
						startRestartable(t, w)
					}
					w.working(at)
					step()
				}
				next(5*time.Minute, func() { w.lead(true) })
				next(50*time.Minute, func() { w.lead(false) })
				next(110*time.Minute, func() {})
				w.overdueApart(t, news, 50*time.Minute, 90*time.Minute)
			})
		})
	}
}

const answered = "Half of it is ready."

// starts has Agent id at work from now on.
func (w *wakeWorld) starts(id string) {
	w.agent(id, func(s *proto.Session) { s.Status, s.State = proto.StatusWorking, proto.StateWorking })
}

// answeredWith is answers with these words.
func (w *wakeWorld) answeredWith(id, text string) {
	w.answers(id)
	w.hub.mu.Lock()
	defer w.hub.mu.Unlock()
	w.hub.transcript[id][1].Text = text
}

func (w *wakeWorld) quietUntil(t *testing.T, at time.Duration) {
	t.Helper()
	w.working(at)
	if sent := w.hub.deliveredTo(wakeLead); len(sent) != 0 {
		t.Errorf("the lead was told by %v: %s", at, w.told(wakeLead))
	}
}

// An Agent that works on after its answer does not wake the lead with it: the answer goes along with the next letter, whatever
// that is about, and says what the Agent answered.
func TestAnswerOfAnAgentAtWorkWakesNobody(t *testing.T) {
	for name, goesOn := range map[string]func(*wakeWorld){
		"next_turn": func(w *wakeWorld) { w.starts("agent-aa") },
		"background": func(w *wakeWorld) {
			w.agent("agent-aa", func(s *proto.Session) { s.BackgroundWorking, s.UpdatedAt = true, w.now.Add(4*time.Hour) })
		},
		"queued": func(w *wakeWorld) { w.agent("agent-aa", func(s *proto.Session) { s.QueuedRelayed = 1 }) },
		"timer": func(w *wakeWorld) {
			w.agent("agent-aa", func(s *proto.Session) {
				s.Status, s.Loop = proto.StatusDone, &proto.LoopInfo{Kind: "wakeup", NextAt: w.now.Add(5 * time.Hour)}
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				w.busy("agent-cc", "todo_agent-aa")
				w.starts("agent-bb")
				w.run(t)
				w.at(time.Minute)
				w.writes(t, "agent-aa")
				w.at(2 * time.Minute)
				w.answers("agent-aa")
				w.at(2*time.Minute + 35*time.Second) // the hub saw the answer
				goesOn(w)
				w.quietUntil(t, 4*time.Hour)
				w.question(t, "agent-bb", "which-way?")
				w.at(4*time.Hour + time.Minute)
				w.toldOnce(t, "agent-aa", "replied", 4*time.Hour, 4*time.Hour+time.Minute)
				if text := w.letterOnce(t, answered, 4*time.Hour, 4*time.Hour+time.Minute); !strings.Contains(text, "which-way?") {
					t.Errorf("the answer did not go with the question: %s", text)
				}
			}, "agent-aa", "agent-bb")
		})
	}
	// It goes back to work after the answer began to wait for company, which the lead was to be told of two hours later.
	t.Run("works_again_later", func(t *testing.T) {
		both(t, 120, func(t *testing.T, w *wakeWorld) {
			w.run(t)
			w.at(time.Minute)
			w.writes(t, "agent-aa")
			w.at(2 * time.Minute)
			w.answers("agent-aa")
			w.working(20 * time.Minute)
			w.starts("agent-aa")
			w.quietUntil(t, 4*time.Hour)
			w.report(t, "agent-aa", "done", "all-of-it")
			w.agent("agent-aa", func(s *proto.Session) { s.Status, s.State = proto.StatusIdle, proto.StateIdle })
			w.working(8 * time.Hour)
			if text := w.letterOnce(t, "all-of-it", 4*time.Hour+15*time.Minute, 4*time.Hour+17*time.Minute); !strings.Contains(text, answered) {
				t.Errorf("the answer did not go with the report: %s", text)
			}
			w.toldOnce(t, "agent-aa", "replied", 4*time.Hour+15*time.Minute, 4*time.Hour+17*time.Minute)
		}, "agent-aa")
	})
	t.Run("restart", func(t *testing.T) {
		both(t, 120, func(t *testing.T, w *wakeWorld) {
			w.busy("agent-cc", "todo_agent-aa")
			w.starts("agent-bb")
			stop := startRestartable(t, w)
			w.at(time.Minute)
			w.writes(t, "agent-aa")
			w.at(2 * time.Minute)
			w.answers("agent-aa")
			w.at(2*time.Minute + 35*time.Second) // the hub saw the answer
			w.starts("agent-aa")
			w.working(10 * time.Minute)
			stop()
			startRestartable(t, w)
			w.quietUntil(t, 3*time.Hour)
			w.question(t, "agent-bb", "which-way?")
			w.working(8 * time.Hour)
			w.letterOnce(t, answered, 3*time.Hour, 3*time.Hour+time.Minute)
		}, "agent-aa", "agent-bb")
	})
	// The answer is due while the lead is busy, and its Agent is at work again when the lead is free.
	t.Run("busy_lead", func(t *testing.T) {
		both(t, 120, func(t *testing.T, w *wakeWorld) {
			w.busy("agent-cc", "todo_agent-aa")
			w.starts("agent-bb")
			w.run(t)
			w.at(time.Minute)
			w.writes(t, "agent-aa")
			w.at(2 * time.Minute)
			w.answers("agent-aa")
			w.working(110 * time.Minute)
			w.lead(true)
			w.working(125 * time.Minute)
			w.starts("agent-aa")
			w.working(130 * time.Minute)
			w.lead(false)
			w.quietUntil(t, 4*time.Hour)
			w.question(t, "agent-bb", "which-way?")
			w.working(8 * time.Hour)
			w.letterOnce(t, answered, 4*time.Hour, 4*time.Hour+time.Minute)
		}, "agent-aa", "agent-bb")
	})
	// Another task's ordinary news keeps its own time, and takes the answer along.
	t.Run("with_ordinary_news", func(t *testing.T) {
		both(t, 120, func(t *testing.T, w *wakeWorld) {
			w.busy("agent-cc", "todo_agent-aa")
			w.starts("agent-bb")
			w.run(t)
			w.at(time.Minute)
			w.writes(t, "agent-aa")
			w.at(2 * time.Minute)
			w.answers("agent-aa")
			w.working(20 * time.Minute)
			w.starts("agent-aa")
			w.working(150 * time.Minute)
			w.report(t, "agent-bb", "done", "all-of-it")
			w.working(8 * time.Hour)
			if text := w.letterOnce(t, "all-of-it", 165*time.Minute, 167*time.Minute); !strings.Contains(text, answered) {
				t.Errorf("the answer did not go with the report: %s", text)
			}
			w.toldOnce(t, "agent-aa", "replied", 165*time.Minute, 167*time.Minute)
		}, "agent-aa", "agent-bb")
	})
	t.Run("no_batch_interval", func(t *testing.T) {
		both(t, 0, func(t *testing.T, w *wakeWorld) {
			w.busy("agent-cc", "todo_agent-aa")
			w.starts("agent-bb")
			w.run(t)
			w.at(time.Minute)
			w.writes(t, "agent-aa")
			w.at(2 * time.Minute)
			w.answers("agent-aa")
			w.at(2*time.Minute + 35*time.Second) // the hub saw the answer
			w.starts("agent-aa")
			w.quietUntil(t, 2*time.Hour)
			w.question(t, "agent-bb", "which-way?")
			w.working(8 * time.Hour)
			w.letterOnce(t, answered, 2*time.Hour, 2*time.Hour+time.Minute)
		}, "agent-aa", "agent-bb")
	})
}

// No news that the Agent stopped will come: the answer makes a letter of its own, with what the Agent answered.
func TestAnswerThatNothingElseTellsIsTold(t *testing.T) {
	last := func(w *wakeWorld) *db.TodoSupervisionRow { return &w.st.supervision[len(w.st.supervision)-1] }
	for _, tc := range []struct {
		name     string
		prepare  func(*wakeWorld)
		sent     func(*testing.T, *wakeWorld) // before the answer
		from, to time.Duration
	}{
		{"not_supervised", func(w *wakeWorld) { w.st.supervision = w.st.supervision[:len(w.st.supervision)-1] }, nil, 2 * time.Minute, 3 * time.Minute},
		{"other_supervisor", func(w *wakeWorld) { last(w).Supervisor = "other" }, nil, 2 * time.Minute, 3 * time.Minute},
		{"waits_for_the_owner", func(w *wakeWorld) { last(w).State = "needs_user" }, nil, 2 * time.Minute, 123 * time.Minute},
		{"closed_after_the_send", nil, func(t *testing.T, w *wakeWorld) { w.closeTodo(t, "todo_agent-aa") }, 2 * time.Minute, 123 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				if tc.prepare != nil {
					tc.prepare(w)
				}
				w.run(t)
				w.at(time.Minute)
				w.writes(t, "agent-aa")
				w.at(90 * time.Second)
				if tc.sent != nil {
					tc.sent(t, w)
				}
				w.at(2 * time.Minute)
				w.answers("agent-aa")
				w.working(6 * time.Hour)
				w.toldOnce(t, "agent-aa", "replied", tc.from, tc.to)
				w.letterOnce(t, answered, tc.from, tc.to)
			}, "agent-aa")
		})
	}
	// Somebody else closes the to-do before the lead was told: the answer waits for company, or for its Agent, until then.
	for name, goesOn := range map[string]bool{"closed_after_the_answer": false, "closed_while_the_agent_works_on": true} {
		t.Run(name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				w.run(t)
				w.at(time.Minute)
				w.writes(t, "agent-aa")
				w.at(2 * time.Minute)
				w.answers("agent-aa")
				w.at(2*time.Minute + 35*time.Second) // the hub saw the answer
				if goesOn {
					w.starts("agent-aa")
				}
				w.at(10 * time.Minute)
				w.closeTodo(t, "todo_agent-aa")
				w.working(6 * time.Hour)
				w.toldOnce(t, "agent-aa", "replied", 10*time.Minute, 123*time.Minute)
				w.letterOnce(t, answered, 10*time.Minute, 123*time.Minute)
			}, "agent-aa")
		})
	}
	t.Run("sent_after_the_close", func(t *testing.T) {
		both(t, 120, func(t *testing.T, w *wakeWorld) {
			w.run(t)
			w.at(time.Minute)
			w.closeTodo(t, "todo_agent-aa")
			w.at(2 * time.Minute)
			w.writes(t, "agent-aa")
			w.at(3 * time.Minute)
			w.answers("agent-aa")
			w.working(6 * time.Hour)
			w.letterOnce(t, answered, 3*time.Minute, 4*time.Minute)
		}, "agent-aa")
	})
	// The Agent went away with its to-do, as it is meant to.
	t.Run("gone_after_the_close", func(t *testing.T) {
		both(t, 120, func(t *testing.T, w *wakeWorld) {
			w.run(t)
			w.at(time.Minute)
			w.writes(t, "agent-aa")
			w.at(90 * time.Second)
			w.closeTodo(t, "todo_agent-aa")
			w.agent("agent-aa", func(s *proto.Session) { s.Status = proto.StatusOffline })
			w.working(6 * time.Hour)
			if at := w.replies("agent-aa", ""); len(at) != 0 {
				t.Errorf("an Agent that was closed with its to-do was told at %v", at)
			}
		}, "agent-aa")
	})
	t.Run("long", func(t *testing.T) {
		both(t, 120, func(t *testing.T, w *wakeWorld) {
			w.st.supervision = w.st.supervision[:len(w.st.supervision)-1]
			w.run(t)
			w.at(time.Minute)
			w.writes(t, "agent-aa")
			w.at(2 * time.Minute)
			w.answeredWith("agent-aa", "the-beginning "+strings.Repeat("and so on ", 1000)+"the-end")
			w.at(20 * time.Minute)
			text := w.letterOnce(t, "the-beginning", 2*time.Minute, 3*time.Minute)
			if !strings.Contains(text, "the-end") || !strings.Contains(text, "全文用 agent_read 读回") || len(text) > 3000 {
				t.Errorf("want the start, the end and how to read the rest: %s", text)
			}
		}, "agent-aa")
	})
}

// An answer that waits is told also when another Agent of the task answers after the assistant forgot who was asked before: at a
// restart, or hours later.
func TestWaitingAnswerOutlivesAnotherAgentsAnswer(t *testing.T) {
	for _, tc := range []struct {
		name          string
		works         bool // agent-aa goes on working after its answer
		restart, asks time.Duration
	}{
		{"same_run", false, 0, 20 * time.Minute},
		{"restart", false, 10 * time.Minute, 20 * time.Minute},
		{"at_work", true, 0, 20 * time.Minute},
		{"at_work_restart", true, 10 * time.Minute, 20 * time.Minute},
		{"at_work_for_days", true, 0, 40 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				w.joins("agent-bb", "todo_agent-aa")
				w.busy("agent-cc", "todo_agent-aa")
				w.agent("agent-bb", func(s *proto.Session) { s.Status, s.State = proto.StatusWorking, proto.StateWorking })
				stop := startRestartable(t, w)
				w.at(time.Minute)
				w.writes(t, "agent-aa")
				w.at(2 * time.Minute)
				w.answeredWith("agent-aa", "words-of-aa")
				if tc.works {
					w.at(2*time.Minute + 35*time.Second) // the hub saw the answer
					w.starts("agent-aa")
				}
				if tc.restart > 0 {
					w.working(tc.restart)
					stop()
					startRestartable(t, w)
				}
				w.working(tc.asks)
				w.writes(t, "agent-bb")
				w.working(tc.asks + 2*time.Minute)
				w.answeredWith("agent-bb", "words-of-bb")
				w.working(tc.asks + 3*time.Hour)
				for id, words := range map[string]string{"agent-aa": "words-of-aa", "agent-bb": "words-of-bb"} {
					w.toldOnce(t, id, "replied", 0, tc.asks+3*time.Hour)
					w.letterOnce(t, words, 0, tc.asks+3*time.Hour)
				}
			}, "agent-aa")
		})
	}
}

// A conversation that takes a finished task over has its own ten minutes to review it, from when it was told of it: what the
// former one knew does not count, nor a reminder that waits already, after a restart neither.
func TestReviewTimeStartsAnewForTheNextLead(t *testing.T) {
	const news = "signal=review）"
	for _, tc := range []struct {
		name          string
		to            string        // the next main conversation, or a direction's
		over, restart time.Duration // over is 0 for a minute after the former one was reminded
		busy          bool          // the former one goes on working: the news waits in its queue
		gone          bool          // the former one's computer no longer answers for it: nobody knows whether it has the news
	}{
		{"main", "lead_next", 35 * time.Minute, 0, false, false},
		{"direction", "other", 35 * time.Minute, 0, false, false},
		{"reminder_waits", "lead_next", 45 * time.Minute, 0, false, false},
		{"reminder_waits_direction", "other", 45 * time.Minute, 0, false, false},
		{"reminder_raised", "lead_next", 41 * time.Minute, 0, false, false},
		{"reminder_raised_direction", "other", 41 * time.Minute, 0, false, false},
		{"reminded", "lead_next", 0, 0, false, false},
		{"reminded_direction", "other", 0, 0, false, false},
		{"queued", "lead_next", 35 * time.Minute, 0, true, false},
		{"queued_direction", "other", 35 * time.Minute, 0, true, false},
		{"queued_restart", "lead_next", 35 * time.Minute, 38 * time.Minute, true, false},
		{"queued_restart_direction", "other", 35 * time.Minute, 38 * time.Minute, true, false},
		{"gone", "lead_next", 35 * time.Minute, 0, false, true},
		{"gone_direction", "other", 35 * time.Minute, 0, false, true},
		{"gone_restart", "lead_next", 35 * time.Minute, 70 * time.Minute, false, true},
		{"gone_restart_direction", "other", 35 * time.Minute, 70 * time.Minute, false, true},
		{"restart_before", "lead_next", 40 * time.Minute, 33 * time.Minute, false, false},
		{"restart_batched", "lead_next", 40 * time.Minute, 50 * time.Minute, false, false},
		{"restart_told", "lead_next", 40 * time.Minute, 75 * time.Minute, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				w.finished()
				w.hub.sessions = append(w.hub.sessions, proto.Session{
					SessionID: "lead_next", MachineID: "server", Assistant: true, Title: "Next lead",
					Status: proto.StatusIdle, State: proto.StateIdle, UpdatedAt: w.now,
				})
				stop := startRestartable(t, w)
				until := func(at time.Duration) {
					if time.Since(w.now) < tc.restart && at > tc.restart {
						w.working(tc.restart)
						stop()
						startRestartable(t, w)
					}
					w.working(at)
				}
				if tc.busy {
					until(25 * time.Minute)
					w.lead(true)
				}
				if tc.gone {
					until(25 * time.Minute)
					h := w.front.(*askedHub)
					h.mu.Lock()
					h.gone = wakeLead
					h.mu.Unlock()
				}
				until(tc.over)
				for tc.over == 0 && time.Since(w.now) < 2*time.Hour && !strings.Contains(w.told(wakeLead), reviewWait) {
					w.working(time.Since(w.now) + 15*time.Second)
				}
				if tc.over == 0 {
					w.letterOnce(t, reviewWait, 40*time.Minute, 2*time.Hour)
					w.working(time.Since(w.now) + time.Minute)
				}
				if !tc.busy && !tc.gone {
					w.letterOnce(t, news, 30*time.Minute, 32*time.Minute)
				}
				method, path, body := http.MethodPut, "/api/v1/assistant", `{"main":"lead_next"}`
				if tc.to == "other" {
					method, path, body = http.MethodPost, "/api/v1/assistant/agents/server/worker/supervisor", `{"supervisor":"other"}`
				} else {
					w.config["main"] = tc.to // after a restart too
				}
				if rec := serveJSONRequest(t, w.svc, method, path, body); rec.Code != http.StatusOK {
					t.Fatalf("hand the task over: %d %s", rec.Code, rec.Body.String())
				}
				until(4 * time.Hour)
				told := func(text string) (at []time.Duration) {
					for _, send := range w.hub.deliveredTo(tc.to) {
						if strings.Contains(send.Text, text) {
							at = append(at, send.At.Sub(w.now).Round(time.Second))
						}
					}
					return at
				}
				first, late := told(news), told(reviewWait)
				by := 45 * time.Minute
				if tc.busy { // what is moved out of the former one's queue is told again when its batch ends, as before
					first = first[:min(len(first), 1)]
				}
				if tc.busy || tc.gone { // a manager started again counts from then
					by = 75 * time.Minute
				}
				if len(first) != 1 || len(late) != 1 || late[0] < first[0]+10*time.Minute || late[0] > first[0]+by {
					t.Errorf("the next lead was told of the review at %v and that it is overdue at %v; letters:\n%s", first, late, w.told(tc.to))
				}
			})
		})
	}
}

// The answers that a round holds back, for however many leads, are saved in one write.
func TestAnswersHeldInOneRoundAreSavedOnce(t *testing.T) {
	leads := []string{wakeLead, "other", "third"}
	both(t, 120, func(t *testing.T, w *wakeWorld) {
		w.hub.sessions = append(w.hub.sessions, proto.Session{SessionID: "third", MachineID: "server", Assistant: true, Title: "Third lead", Status: proto.StatusIdle, State: proto.StateIdle, UpdatedAt: w.now})
		for _, lead := range leads {
			addSupervisedTask(w, "todo_of_"+lead, lead, "worker_of_"+lead, nil)
			w.busy("busy_of_"+lead, "todo_of_"+lead)
		}
		w.run(t)
		w.at(time.Minute)
		for _, lead := range leads {
			req, _ := json.Marshal(map[string]any{"name": "agent_send", "session_id": lead, "assistant": true,
				"args": map[string]any{"machine": "server", "session_id": "worker_of_" + lead, "text": "How far is it?"}})
			if reply, handled, err := w.svc.NodeRequest(t.Context(), "server", "mcp.call", req); err != nil || !handled || reply.(proto.ToolResult).IsError {
				t.Fatalf("%s writes to its Agent: %+v handled=%v err=%v", lead, reply, handled, err)
			}
			w.starts("worker_of_" + lead)
		}
		w.at(2 * time.Minute)
		for _, lead := range leads {
			w.answeredWith("worker_of_"+lead, "words-for-"+lead)
		}
		w.at(2*time.Minute + 35*time.Second) // the hub saw the answers
		for _, lead := range leads {
			w.starts("worker_of_" + lead)
		}
		saved := func() int64 {
			w.st.mu.Lock()
			defer w.st.mu.Unlock()
			return w.st.revs[relaySettingKey]
		}
		w.working(122 * time.Minute)
		before := saved()
		w.working(122*time.Minute + 50*time.Second) // they were due meanwhile
		if n := saved() - before; n != 1 {
			t.Errorf("the answers for %d leads that go on waiting were saved in %d writes, want one", len(leads), n)
		}
		for _, lead := range leads {
			if strings.Contains(w.told(lead), "words-for-") {
				t.Errorf("%s was told the answer of an Agent that works on: %s", lead, w.told(lead))
			}
		}
	})
}

// What another Agent says puts the answers that wait into the queue of the busy lead, one after the other.
func TestQueuedAnswerOutlivesAnotherAgentsAnswer(t *testing.T) {
	for _, kind := range []string{"question", "done"} {
		t.Run(kind, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				w.joins("agent-bb", "todo_agent-aa")
				w.busy("agent-cc", "todo_agent-aa")
				w.starts("agent-bb")
				w.starts("agent-dd")
				w.starts("agent-ee")
				w.run(t)
				w.at(time.Minute)
				w.writes(t, "agent-aa")
				w.at(2 * time.Minute)
				w.answeredWith("agent-aa", "words-of-aa")
				w.at(5 * time.Minute)
				w.lead(true)
				w.report(t, "agent-dd", kind, "news-of-dd")
				w.working(25 * time.Minute)
				w.writes(t, "agent-bb")
				w.at(27 * time.Minute)
				w.answeredWith("agent-bb", "words-of-bb")
				w.at(30 * time.Minute)
				w.report(t, "agent-ee", kind, "news-of-ee")
				w.working(50 * time.Minute)
				w.lead(false)
				w.working(3 * time.Hour)
				for _, text := range []string{"news-of-dd", "news-of-ee", "words-of-aa", "words-of-bb"} {
					w.letterOnce(t, text, 50*time.Minute, 53*time.Minute)
				}
			}, "agent-aa", "agent-dd", "agent-ee")
		})
	}
}

// forgetAnswers has the assistant that is stopped keep what an older version kept: that Agents answered, not what.
func (w *wakeWorld) forgetAnswers(t *testing.T) {
	t.Helper()
	raw := string(w.st.rawSetting(relaySettingKey))
	old := regexp.MustCompile(`,\\?"answer\\?":\{[^{}]*\}`).ReplaceAllString(raw, "")
	if !strings.Contains(raw, "words-of-") || strings.Contains(old, "words-of-") {
		t.Fatalf("no answer waits with its words, or one still does: %s", old)
	}
	w.st.seedSetting(relaySettingKey, json.RawMessage(old))
}

// An older version kept only that an Agent answered. What the Agent said to somebody else since is not that answer.
func TestAnswerKeptWithoutItsWordsIsNotALaterOne(t *testing.T) {
	const readIt = "请用 agent_read 读回" // i18n-ignore: matches the assistant's supervision prompt
	for _, tc := range []struct {
		name   string
		gone   bool // its transcript no longer reaches back to the answer
		atWork bool // it works on yet another turn
		late   bool // the manager starts again when the answer is overdue
	}{{"in_transcript", false, false, false}, {"at_work", false, true, false}, {"not_in_transcript", true, false, false}, {"overdue", false, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				w.busy("agent-cc", "todo_agent-aa")
				w.starts("agent-bb")
				stop := startRestartable(t, w)
				w.at(time.Minute)
				w.writes(t, "agent-aa")
				w.at(2 * time.Minute)
				w.answeredWith("agent-aa", "words-of-aa")
				w.working(10 * time.Minute)
				stop()
				w.forgetAnswers(t)
				now := time.Now().UTC()
				w.hub.mu.Lock()
				items := append(w.hub.transcript["agent-aa"],
					proto.Item{Role: "user", Kind: proto.KindText, Text: "Something else?", ClientMsgID: "another-input", TS: now},
					proto.Item{Role: "assistant", Kind: proto.KindText, Text: "words-for-another", TS: now},
					proto.Item{Kind: "turn_duration", TS: now})
				if tc.gone {
					items = items[3:]
				}
				if tc.atWork {
					items = append(items, proto.Item{Role: "user", Kind: proto.KindText, Text: "And now?", ClientMsgID: "third-input", TS: now},
						proto.Item{Role: "assistant", Kind: proto.KindText, Text: "words-half-way", TS: now})
				}
				w.hub.transcript["agent-aa"] = items
				w.hub.mu.Unlock()
				w.agent("agent-aa", func(s *proto.Session) {
					if tc.atWork {
						s.Status, s.State = proto.StatusWorking, proto.StateWorking
					}
				})
				if tc.late {
					w.at(130 * time.Minute)
				}
				startRestartable(t, w)
				w.working(3 * time.Hour)
				w.question(t, "agent-bb", "which-way?")
				w.working(4 * time.Hour)
				w.toldOnce(t, "agent-aa", "replied", 121*time.Minute, 3*time.Hour+time.Minute)
				all := w.told(wakeLead)
				if strings.Contains(all, "words-for-another") || strings.Contains(all, "words-half-way") {
					t.Errorf("the letter gives an answer to something else: %s", all)
				}
				if tc.gone != strings.Contains(all, readIt) || tc.gone == strings.Contains(all, "words-of-aa") {
					t.Errorf("the letter neither says what the answer was nor to read it: %s", all)
				}
			}, "agent-aa", "agent-bb")
		})
	}
}

// hungNode is a computer that, while on, answers nothing it is asked itself; the hub still has the list of its sessions.
type hungNode struct {
	on    atomic.Bool
	asked atomic.Int32
}

func (d wakeDevices) CurrentConnectionListed(string) bool { return d.node != nil && d.node.on.Load() }

func (d wakeDevices) CallNode(ctx context.Context, machine, method string, params json.RawMessage) (json.RawMessage, error) {
	if d.node == nil || !d.node.on.Load() {
		return d.autoReviewDevices.CallNode(ctx, machine, method, params)
	}
	d.node.asked.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

// Answers of Agents on a computer that hangs are due when another lead's Agent asks or cannot go on.
func TestComputerThatHangsHoldsUpNobodyElse(t *testing.T) {
	var agents []string
	for i := range 8 {
		agents = append(agents, fmt.Sprintf("agent-%02d", i))
	}
	for _, tc := range []struct {
		name, kind string
		wordless   bool // the answers were kept without their words; else only the computer can say what became of its Agents
	}{{"unlisted_question", "question", false}, {"unlisted_blocked", "blocked", false}, {"wordless_question", "question", true}, {"wordless_blocked", "blocked", true}} {
		t.Run(tc.name, func(t *testing.T) {
			both(t, 120, func(t *testing.T, w *wakeWorld) {
				addSupervisedTask(w, "todo_other", "other", "agent-uu", nil)
				w.starts("agent-uu")
				for i, id := range agents {
					w.busy(fmt.Sprintf("busy-%02d", i), "todo_"+id)
				}
				stop := startRestartable(t, w)
				w.at(time.Minute)
				w.writes(t, agents...)
				w.at(2 * time.Minute)
				for _, id := range agents {
					w.answeredWith(id, "words-of-"+id)
				}
				w.working(10 * time.Minute)
				if tc.wordless {
					stop()
					w.forgetAnswers(t)
					startRestartable(t, w)
				}
				at := 122*time.Minute + 18*time.Second // they are due in a moment, before the news of the other
				w.working(at)
				h := w.front.(*askedHub)
				h.mu.Lock()
				h.hangs = func(call assistant.DeviceCall) bool {
					if call.Method != assistant.DeviceSessionItems || !slices.ContainsFunc(agents, func(id string) bool { return strings.Contains(string(call.Params), id) }) {
						return false
					}
					w.node.asked.Add(1)
					return true
				}
				h.mu.Unlock()
				w.node.asked.Store(0)
				w.node.on.Store(true)
				if !tc.wordless {
					w.hub.mu.Lock()
					w.hub.sessions = slices.DeleteFunc(w.hub.sessions, func(s proto.Session) bool { return slices.Contains(agents, s.SessionID) })
					w.hub.mu.Unlock()
				}
				w.report(t, "agent-uu", tc.kind, "news-of-uu")
				w.working(at + 20*time.Second)
				asked, told := w.node.asked.Load(), w.told("other")
				w.node.on.Store(false)
				h.mu.Lock()
				h.hangs = nil
				h.mu.Unlock()
				if !strings.Contains(told, "news-of-uu") {
					t.Errorf("the other lead was not told within 20 seconds of %v; the computer was asked %d times", at, asked)
				}
				if tc.wordless && asked == 0 {
					t.Error("the computer that hangs was not asked for the words")
				}
				w.working(4 * time.Hour)
				for _, id := range agents {
					w.toldOnce(t, id, "replied", 121*time.Minute, 125*time.Minute)
				}
			}, agents...)
		})
	}
}
