package integration_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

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
