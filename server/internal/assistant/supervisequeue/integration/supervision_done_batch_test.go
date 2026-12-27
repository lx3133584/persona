package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// startRestartable starts w.svc like w.run(t) and returns a stop func so tests can simulate clean hub restarts
// inside the same synctest bubble without leaking goroutines.
func startRestartable(t *testing.T, w *wakeWorld) func() {
	t.Helper()
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	w.st.seedSetting("assistant", w.config)
	w.st.seedSetting("assistant.directions", map[string]any{
		"other": map[string]any{"name": "Other", "machine_id": "server", "by": "user", "at": w.now},
	})
	front := w.front
	if front == nil {
		front = w.hub
	}
	w.svc = assistant.New(assistant.Options{
		Hub:     front,
		Devices: wakeDevices{hub: w.hub, away: &w.away, node: &w.node},
		Store:   func() assistant.Store { return w.store },
		Modules: []modapi.Module{},
		Logf: func(format string, args ...any) {
			t.Logf("%s "+format, append([]any{time.Since(w.now).Round(time.Second)}, args...)...)
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.svc.Run(ctx) }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

func seedPendingSignals(t *testing.T, st *wakeStore, pending map[string]map[string]any) {
	t.Helper()
	var doc map[string]any
	if raw := st.rawSetting(relaySettingKey); len(raw) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal relay state: %v", err)
		}
	}
	if doc == nil {
		doc = map[string]any{}
	}
	doc["supervise_pending"] = pending
	st.seedSetting(relaySettingKey, doc)
}

func seedDoneReportTranscript(w *wakeWorld, session, inputID, text string, ts time.Time) {
	w.hub.mu.Lock()
	defer w.hub.mu.Unlock()
	w.hub.transcript[session] = []proto.Item{
		{Role: "user", Kind: proto.KindText, Text: "finish the task", ClientMsgID: inputID, TS: ts.Add(-time.Second)},
		{
			Role:      "assistant",
			Kind:      proto.KindToolUse,
			ToolUseID: "tu-" + inputID,
			ToolName:  "mcp__persona__report_to_supervisor",
			ToolInput: json.RawMessage(fmt.Sprintf(`{"kind":"done","text":%q}`, text)),
			TS:        ts,
		},
	}
}

func addSupervisedTask(w *wakeWorld, todoID, supervisor, session string, modify func(*db.TodoRow, *db.TodoSupervisionRow)) {
	recent := w.now.Add(-time.Minute)
	todo := db.TodoRow{ID: todoID, Title: todoID, Origin: supervisor, CreatedAt: recent, UpdatedAt: recent, ItemType: "task"}
	sup := db.TodoSupervisionRow{TodoID: todoID, Supervisor: supervisor, SupervisorSource: "explicit", Round: 1, DoneWhen: []string{"verified"}, UpdatedAt: recent}
	if modify != nil {
		modify(&todo, &sup)
	}
	w.st.todos = append(w.st.todos, todo)
	w.st.supervision = append(w.st.supervision, sup)
	if session != "" {
		w.st.agents = append(w.st.agents, db.TodoAgentRow{TodoID: todoID, MachineID: "server", SessionID: session, LinkedAt: recent, Agent: "claude", Cwd: "/code/" + session})
		w.hub.sessions = append(w.hub.sessions, proto.Session{SessionID: session, MachineID: "server", PaneID: "%1", Cwd: "/code/" + session, Agent: "claude", Status: proto.StatusIdle, State: proto.StateIdle, Title: session, UpdatedAt: recent})
	}
}

// initCleanBaseTask resets the default wakeTodo/worker fixture to a fresh, open-pane session so unrelated
// 60m stuck/all_stopped or closed-pane orphaned watches do not fire spurious urgent wakes during batch tests.
func initCleanBaseTask(w *wakeWorld) {
	recent := w.now.Add(-time.Minute)
	w.supervise(wakeTodo)
	w.st.supervision[0].UpdatedAt = recent
	w.st.todos[0].CreatedAt = recent
	w.st.todos[0].UpdatedAt = recent
	w.st.agents[0].LinkedAt = recent
	w.worker(func(s *proto.Session) {
		s.PaneID = "%1"
		s.Status, s.State, s.UpdatedAt = proto.StatusIdle, proto.StateIdle, recent
	})
}

func countDeliveredContaining(w *wakeWorld, conv, sub string) (count int, times []time.Duration) {
	for _, send := range w.hub.deliveredTo(conv) {
		if strings.Contains(send.Text, sub) {
			count++
			times = append(times, send.At.Sub(w.now).Round(time.Second))
		}
	}
	return count, times
}

// TestDoneBatchWindow15mAndSameTurnAssociation verifies the 15-minute tier for ordinary done reports and proven
// same-turn idle/review signals, the 30-minute tier for standalone ordinary idle/review/review-only cardless_wait,
// non-association across different turns/workers/missing proofs, non-extension on repeat, progress card-only, and
// preserved auto-review NotBefore.
func TestDoneBatchWindow15mAndSameTurnAssociation(t *testing.T) {
	t.Run("ordinary_done_capped_at_15m_under_120m_batch", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			w.run(t)
			w.at(time.Minute)
			w.report(t, "worker", "done", "ordinary-done-15m")

			// At 14m55s after the report (t=15m55s), it must still wait.
			w.at(15*time.Minute + 55*time.Second)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("ordinary done delivered early at 14m55s: %d letters", got)
			}
			// Right after 15m (t=16m10s), it must flush in one letter instead of waiting 120m.
			w.at(16*time.Minute + 10*time.Second)
			n, times := countDeliveredContaining(w, wakeLead, "ordinary-done-15m")
			if n != 1 {
				t.Fatalf("ordinary done delivered %d time(s) at %v, want once by 15m", n, times)
			}
		})
	})

	t.Run("ordinary_done_uses_min_of_configured_window_and_15m", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 10
			initCleanBaseTask(w)
			w.run(t)
			w.at(time.Minute)
			w.report(t, "worker", "done", "ordinary-done-10m")

			w.at(10*time.Minute + 50*time.Second)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("ordinary done delivered before 10m configured cap: %d letters", got)
			}
			w.at(11*time.Minute + 10*time.Second)
			if n, times := countDeliveredContaining(w, wakeLead, "ordinary-done-10m"); n != 1 {
				t.Fatalf("ordinary done under 10m window delivered %d time(s) at %v, want once at 10m", n, times)
			}
		})
	})

	t.Run("same_turn_idle_with_done_merges_into_one_15m_letter", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			// Seed an ordinary idle from turn "in-same-1" at T0 and matching worker transcript so report_to_supervisor
			// extracts the same verified TurnInputIDs.
			t0 := w.now
			seedPendingSignals(t, w.st, map[string]map[string]any{
				wakeTodo + "|idle": {
					"Todo":           wakeTodo,
					"Kind":           "idle",
					"Key":            "turn-same-1",
					"At":             t0,
					"Machine":        "server",
					"Session":        "worker",
					"Detail":         "idle-same-turn",
					"turn_input_ids": []string{"in-same-1"},
				},
			})
			seedDoneReportTranscript(w, "worker", "in-same-1", "done-same-turn", w.now.Add(time.Minute))
			w.run(t)
			w.at(time.Minute)
			w.report(t, "worker", "done", "done-same-turn")

			// Must not wake immediately (idle used to be immediate) and must still hold at 14m50s from t0.
			w.at(14*time.Minute + 50*time.Second)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("same-turn done+idle delivered before 15m: %d letter(s): %s", got, w.told(wakeLead))
			}
			// At 15m10s from t0, both flush together in ONE letter.
			w.at(15*time.Minute + 10*time.Second)
			sent := w.hub.deliveredTo(wakeLead)
			if len(sent) != 1 || !strings.Contains(sent[0].Text, "done-same-turn") || !strings.Contains(sent[0].Text, "idle-same-turn") {
				t.Fatalf("same-turn done+idle letters=%d text=%q, want 1 merged letter containing both", len(sent), w.told(wakeLead))
			}
		})
	})

	t.Run("same_turn_review_with_done_merges_into_one_15m_letter", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			t0 := w.now.UTC().Truncate(time.Microsecond)
			w.st.supervision[0].State = "pending_review"
			w.st.supervision[0].UpdatedAt = t0
			w.st.supervision[0].PendingSince = &t0
			w.st.supervision[0].CardlessToldAt = &t0
			// Keep worker's idle age under the 15m #22485 follow-up backstop until past T0+15m so flushing at
			// T0+15m proves same-turn review+done tightening rather than a follow-up wake.
			w.worker(func(s *proto.Session) { s.UpdatedAt = t0.Add(5 * time.Minute) })
			seedPendingSignals(t, w.st, map[string]map[string]any{
				wakeTodo + "|review": {
					"Todo":           wakeTodo,
					"Kind":           "review",
					"Key":            "review@" + t0.UTC().Format(time.RFC3339Nano),
					"At":             t0,
					"Machine":        "server",
					"Session":        "worker",
					"Detail":         "review-same-turn",
					"turn_input_ids": []string{"in-rev-1"},
				},
			})
			// Even if the matching done report arrives 10 minutes later, the proven same-turn review keeps its T0
			// anchor and tightens from 30m to T0+15m.
			seedDoneReportTranscript(w, "worker", "in-rev-1", "done-rev-same-turn", w.now.Add(10*time.Minute))
			w.run(t)
			w.at(10 * time.Minute)
			w.report(t, "worker", "done", "done-rev-same-turn")

			w.at(14*time.Minute + 50*time.Second)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("same-turn review+done delivered early: %d: %s", got, w.told(wakeLead))
			}
			w.at(15*time.Minute + 15*time.Second)
			sent := w.hub.deliveredTo(wakeLead)
			if len(sent) != 1 || !strings.Contains(sent[0].Text, "done-rev-same-turn") || !strings.Contains(sent[0].Text, "review-same-turn") || strings.Contains(sent[0].Text, "signal=idle") {
				t.Fatalf("same-turn review+done did not flush together at T0+15m: letters=%d text=%q", len(sent), w.told(wakeLead))
			}
		})
	})

	t.Run("different_turn_other_worker_or_unproven_does_not_join_done_15m", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			idleSession string
			idleInputs  []string
			doneInputs  []string
		}{
			{"different_turn", "worker", []string{"in-turn-1"}, []string{"in-turn-2"}},
			{"different_worker", "second", []string{"in-turn-1"}, []string{"in-turn-1"}},
			{"unproven_missing_turn_ids", "worker", nil, nil},
		} {
			wakeBubble(t, tc.name, func(t *testing.T, w *wakeWorld) {
				w.config["supervision_batch_minutes"] = 120
				initCleanBaseTask(w)
				if tc.idleSession == "second" {
					w.second(wakeTodo)
					w.hub.mu.Lock()
					for i := range w.hub.sessions {
						if w.hub.sessions[i].SessionID == "second" {
							w.hub.sessions[i].PaneID = "%2"
							w.hub.sessions[i].Status, w.hub.sessions[i].State, w.hub.sessions[i].UpdatedAt = proto.StatusIdle, proto.StateIdle, w.now.Add(-time.Minute)
						}
					}
					w.hub.mu.Unlock()
				}
				t0 := w.now
				idle := map[string]any{
					"Todo":    wakeTodo,
					"Kind":    "idle",
					"Key":     "idle-" + tc.name,
					"At":      t0,
					"Machine": "server",
					"Session": tc.idleSession,
					"Detail":  "idle-" + tc.name,
				}
				if len(tc.idleInputs) > 0 {
					idle["turn_input_ids"] = tc.idleInputs
				}
				seedPendingSignals(t, w.st, map[string]map[string]any{wakeTodo + "|idle": idle})
				if len(tc.doneInputs) > 0 {
					seedDoneReportTranscript(w, "worker", tc.doneInputs[0], "done-"+tc.name, w.now.Add(10*time.Minute))
				}
				w.run(t)
				// Done report arrives at T+10m (its own 15m deadline is T+25m). If idle were falsely proven same-turn,
				// idle would enter 15m tier from T0 and flush at T+15m. Correct behavior: idle stays 30m (T+30m) and
				// waits for done's T+25m deadline.
				w.at(10 * time.Minute)
				w.report(t, "worker", "done", "done-"+tc.name)

				w.at(16 * time.Minute)
				if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
					t.Fatalf("%s falsely associated idle into 15m tier and flushed by T+16m: %s", tc.name, w.told(wakeLead))
				}
				w.at(25*time.Minute + 15*time.Second)
				sent := w.hub.deliveredTo(wakeLead)
				if len(sent) != 1 || !strings.Contains(sent[0].Text, "done-"+tc.name) || !strings.Contains(sent[0].Text, "idle-"+tc.name) {
					t.Fatalf("%s did not flush together at done's T+25m cap: letters=%d text=%q", tc.name, len(sent), w.told(wakeLead))
				}
			})
		}
	})

	t.Run("standalone_ordinary_idle_and_review_only_cardless_batch_30m", func(t *testing.T) {
		wakeBubble(t, "ordinary_idle_30m", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			seedPendingSignals(t, w.st, map[string]map[string]any{
				wakeTodo + "|idle": {
					"Todo":    wakeTodo,
					"Kind":    "idle",
					"Key":     "standalone-idle",
					"At":      w.now,
					"Machine": "server",
					"Session": "worker",
					"Detail":  "standalone-ordinary-idle",
				},
			})
			w.run(t)
			w.at(29 * time.Minute)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("standalone ordinary idle woke before 30m: %d", got)
			}
			w.at(30*time.Minute + 15*time.Second)
			if n, times := countDeliveredContaining(w, wakeLead, "standalone-ordinary-idle"); n != 1 {
				t.Fatalf("standalone ordinary idle delivered %d time(s) at %v, want once at 30m", n, times)
			}
		})

		wakeBubble(t, "review_only_cardless_30m", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			pendingSince := w.now.Add(-20 * time.Minute).UTC().Truncate(time.Microsecond)
			w.st.supervision[0].State = "pending_review"
			w.st.supervision[0].UpdatedAt = pendingSince
			w.st.supervision[0].PendingSince = &pendingSince
			w.st.agents[0].ReleasedAt = &pendingSince
			seedPendingSignals(t, w.st, map[string]map[string]any{
				wakeTodo + "|cardless_wait": {
					"Todo":    wakeTodo,
					"Kind":    "cardless_wait",
					"Key":     "cardless@" + pendingSince.Format(time.RFC3339Nano),
					"At":      w.now,
					"Minutes": 20,
				},
			})
			w.run(t)
			w.at(29 * time.Minute)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("review-only cardless_wait woke before 30m: %d: %s", got, w.told(wakeLead))
			}
			w.at(30*time.Minute + 15*time.Second) // nobody told the lead yet that the task finished: that comes first
			if sent := w.hub.deliveredTo(wakeLead); len(sent) != 1 || !strings.Contains(sent[0].Text, "signal=review") || strings.Contains(sent[0].Text, "signal=cardless_wait") {
				t.Fatalf("want the review by itself at 30m, got %d letter(s): %s", len(sent), w.told(wakeLead))
			}
			w.at(2 * time.Hour)
			if n, times := countDeliveredContaining(w, wakeLead, "signal=cardless_wait"); n != 1 || times[0] < 40*time.Minute || times[0] > 41*time.Minute {
				t.Fatalf("review-only cardless_wait delivered %d time(s) at %v, want once at 40m", n, times)
			}
		})
	})

	t.Run("repeated_done_does_not_extend_15m_window", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			w.run(t)
			w.at(time.Minute)
			w.report(t, "worker", "done", "first-done-report")
			w.at(10 * time.Minute)
			w.report(t, "worker", "done", "repeated-done-report")

			// Must still flush by T0+15m (t=16m10s), NOT extended to T10+15m (t=25m).
			w.at(16*time.Minute + 15*time.Second)
			sent := w.hub.deliveredTo(wakeLead)
			if len(sent) != 1 || !strings.Contains(sent[0].Text, "first-done-report") || !strings.Contains(sent[0].Text, "repeated-done-report") {
				t.Fatalf("repeated done extended window or split: letters=%d text=%q", len(sent), w.told(wakeLead))
			}
		})
	})

	t.Run("progress_stays_card_only_and_auto_review_not_before_preserved", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			addSupervisedTask(w, "todo_autorev", wakeLead, "worker_ar", nil)
			// Seed a done report held by a future NotBefore (active auto-review window until T+45m).
			seedPendingSignals(t, w.st, map[string]map[string]any{
				"todo_autorev|report:done": {
					"Todo":      "todo_autorev",
					"Kind":      "report",
					"Report":    "done",
					"Key":       "ar-done-1",
					"At":        w.now,
					"NotBefore": w.now.Add(45 * time.Minute),
					"Detail":    "done-waiting-autoreview",
				},
			})
			w.run(t)
			w.at(time.Minute)
			w.report(t, "worker", "progress", "progress-only-card")
			w.at(20 * time.Minute)
			if got := w.told(wakeLead); strings.Contains(got, "progress-only-card") || strings.Contains(got, "done-waiting-autoreview") {
				t.Fatalf("progress or auto-review-held done woke supervisor: %s", got)
			}
			// Even an urgent question on wakeTodo must NOT sweep todo_autorev's NotBefore-held done.
			w.question(t, "worker", "urgent-beside-autoreview?")
			w.at(21 * time.Minute)
			if got := w.told(wakeLead); !strings.Contains(got, "urgent-beside-autoreview?") || strings.Contains(got, "done-waiting-autoreview") {
				t.Fatalf("urgent question mishandled auto-review NotBefore: %s", got)
			}
		})
	})
}

// TestUrgentSignalsWakeImmediatelyAndSweepSameRecipient tests every immediate/0m category individually:
// question, blocked, folded urgent report, decision/owner_wait/follow_up/handoff/owner-wait-cardless,
// failure (failed/external-run/wait-until-failed), unknown kind & unknown report, high priority & owner override,
// and pending downstream after-dependent. Each wakes immediately, sweeps same-recipient waiting ordinary done,
// and leaves another recipient's waiting done untouched.
func TestUrgentSignalsWakeImmediatelyAndSweepSameRecipient(t *testing.T) {
	type urgentCase struct {
		name      string
		setup     func(t *testing.T, w *wakeWorld)
		trigger   func(t *testing.T, w *wakeWorld)
		wantToken string
	}
	cases := []urgentCase{
		{
			name:      "question",
			trigger:   func(t *testing.T, w *wakeWorld) { w.question(t, "worker_u", "urgent-question?") },
			wantToken: "urgent-question?",
		},
		{
			name:      "blocked",
			trigger:   func(t *testing.T, w *wakeWorld) { w.report(t, "worker_u", "blocked", "urgent-blocked") },
			wantToken: "urgent-blocked",
		},
		{
			name: "folded_urgent_report_in_done_slot",
			setup: func(t *testing.T, w *wakeWorld) {
				t0 := w.now
				seedPendingSignals(t, w.st, map[string]map[string]any{
					"todo_u|report:done": {
						"Todo":   "todo_u",
						"Kind":   "report",
						"Report": "done",
						"Key":    "k-done-after-block",
						"At":     t0,
						"Detail": "folded-done-after-block",
						"report_fold": map[string]any{
							"unsettled": []map[string]any{{
								"key":    "k-block-1",
								"report": "blocked",
								"at":     t0,
								"detail": "folded-urgent-blocker",
							}},
							"own": map[string]any{
								"key":    "k-done-after-block",
								"report": "done",
								"at":     t0.Add(time.Second),
								"detail": "folded-done-after-block",
							},
						},
					},
				})
			},
			wantToken: "folded-urgent-blocker",
		},
		{
			name: "decision_owner_wait_idle",
			setup: func(t *testing.T, w *wakeWorld) {
				work := w.now
				for i := range w.st.supervision {
					if w.st.supervision[i].TodoID == "todo_u" {
						w.st.supervision[i].Waits, _ = json.Marshal(map[string]any{"work": work, "at": work, "reason": "need owner decision"})
					}
				}
				seedPendingSignals(t, w.st, map[string]map[string]any{
					"todo_u|idle": {
						"Todo":   "todo_u",
						"Kind":   "idle",
						"Key":    work.UTC().Format(time.RFC3339Nano),
						"At":     work,
						"Detail": "urgent-owner-wait-idle",
					},
				})
			},
			wantToken: "urgent-owner-wait-idle",
		},
		{
			name: "decision_supervisor_followup_idle",
			setup: func(t *testing.T, w *wakeWorld) {
				seedPendingSignals(t, w.st, map[string]map[string]any{
					"todo_u|idle": {
						"Todo":   "todo_u",
						"Kind":   "idle",
						"Key":    "supervisor-follow-up:worker_u@" + w.now.UTC().Format(time.RFC3339Nano),
						"At":     w.now,
						"Detail": "urgent-followup-15m",
					},
				})
			},
			wantToken: "urgent-followup-15m",
		},
		{
			name: "decision_handoff_idle",
			setup: func(t *testing.T, w *wakeWorld) {
				seedPendingSignals(t, w.st, map[string]map[string]any{
					"todo_u|idle": {
						"Todo":    "todo_u",
						"Kind":    "idle",
						"Key":     "handoff-1",
						"Handoff": true,
						"At":      w.now,
						"Detail":  "urgent-handoff-idle",
					},
				})
			},
			wantToken: "urgent-handoff-idle",
		},
		{
			name: "decision_owner_wait_cardless",
			setup: func(t *testing.T, w *wakeWorld) {
				work := w.now.Add(-15 * time.Minute).UTC().Truncate(time.Microsecond)
				for i := range w.st.supervision {
					if w.st.supervision[i].TodoID == "todo_u" {
						w.st.supervision[i].Waits, _ = json.Marshal(map[string]any{"work": work, "at": work, "reason": "owner wait cardless"})
					}
				}
				seedPendingSignals(t, w.st, map[string]map[string]any{
					"todo_u|cardless_wait": {
						"Todo":    "todo_u",
						"Kind":    "cardless_wait",
						"Key":     "cardless-wait@" + work.Format(time.RFC3339Nano),
						"At":      w.now,
						"Minutes": 15,
						"Detail":  "owner wait cardless",
					},
				})
			},
			wantToken: "signal=cardless_wait",
		},
		{
			name: "failure_start_failed",
			setup: func(t *testing.T, w *wakeWorld) {
				seedPendingSignals(t, w.st, map[string]map[string]any{
					"todo_u|failed": {
						"Todo":   "todo_u",
						"Kind":   "failed",
						"Key":    "start-failed-1",
						"At":     w.now,
						"Detail": "urgent-start-failed",
					},
				})
			},
			wantToken: "urgent-start-failed",
		},
		{
			name: "failure_external_run_idle",
			setup: func(t *testing.T, w *wakeWorld) {
				seedPendingSignals(t, w.st, map[string]map[string]any{
					"todo_u|idle": {
						"Todo":   "todo_u",
						"Kind":   "idle",
						"Key":    "external-run:ci/run-1@failed:" + w.now.UTC().Format(time.RFC3339Nano),
						"At":     w.now,
						"Detail": "urgent-external-run-failed",
					},
				})
			},
			wantToken: "urgent-external-run-failed",
		},
		{
			name: "unknown_report_kind",
			setup: func(t *testing.T, w *wakeWorld) {
				seedPendingSignals(t, w.st, map[string]map[string]any{
					"todo_u|report:mystery": {
						"Todo":   "todo_u",
						"Kind":   "report",
						"Report": "mystery",
						"Key":    "unknown-rep-1",
						"At":     w.now,
						"Detail": "urgent-unknown-report",
					},
				})
			},
			wantToken: "urgent-unknown-report",
		},
		{
			name: "unknown_signal_kind",
			setup: func(t *testing.T, w *wakeWorld) {
				seedPendingSignals(t, w.st, map[string]map[string]any{
					"todo_u|unknown_future_signal": {
						"Todo":   "todo_u",
						"Kind":   "unknown_future_signal",
						"Key":    "unknown-kind-1",
						"At":     w.now,
						"Detail": "urgent-unknown-signal-kind",
					},
				})
			},
			wantToken: "urgent-unknown-signal-kind",
		},
		{
			name: "high_priority_done",
			setup: func(t *testing.T, w *wakeWorld) {
				for i := range w.st.todos {
					if w.st.todos[i].ID == "todo_u" {
						w.st.todos[i].Priority = db.PriorityHigh
					}
				}
			},
			trigger:   func(t *testing.T, w *wakeWorld) { w.report(t, "worker_u", "done", "urgent-high-priority-done") },
			wantToken: "urgent-high-priority-done",
		},
		{
			name: "owner_priority_override_done",
			setup: func(t *testing.T, w *wakeWorld) {
				for i := range w.st.todos {
					if w.st.todos[i].ID == "todo_u" {
						w.st.todos[i].OwnerPriorityOverride = true
					}
				}
			},
			trigger:   func(t *testing.T, w *wakeWorld) { w.report(t, "worker_u", "done", "urgent-owner-override-done") },
			wantToken: "urgent-owner-override-done",
		},
		{
			name: "downstream_after_dependent_done",
			setup: func(t *testing.T, w *wakeWorld) {
				w.matter("todo_downstream", "", time.Hour, "todo_u")
			},
			trigger:   func(t *testing.T, w *wakeWorld) { w.report(t, "worker_u", "done", "urgent-downstream-done") },
			wantToken: "urgent-downstream-done",
		},
	}

	for _, tc := range cases {
		wakeBubble(t, tc.name, func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w) // ordinary waiting done for wakeLead
			addSupervisedTask(w, "todo_u", wakeLead, "worker_u", nil)
			addSupervisedTask(w, "todo_other", "other", "worker_other", nil)

			if tc.setup != nil && tc.trigger == nil {
				// Pre-seed waiting ordinary done for both recipients alongside the seeded urgent signal so the urgent
				// signal fires immediately on startup and sweeps wakeLead's waiting done without touching "other".
				stop := startRestartable(t, w)
				w.at(time.Minute)
				w.report(t, "worker", "done", "waiting-done-for-lead")
				w.report(t, "worker_other", "done", "waiting-done-for-other")
				w.at(2 * time.Minute)
				if len(w.hub.deliveredTo(wakeLead)) != 0 || len(w.hub.deliveredTo("other")) != 0 {
					t.Fatalf("ordinary done signals did not hold before urgent trigger")
				}
				// Restart with the urgent signal injected into durable SupervisePending alongside existing pending.
				var relayDoc map[string]any
				_ = json.Unmarshal(w.st.rawSetting(relaySettingKey), &relayDoc)
				existingPending, _ := relayDoc["supervise_pending"].(map[string]any)
				tc.setup(t, w)
				var newDoc map[string]any
				_ = json.Unmarshal(w.st.rawSetting(relaySettingKey), &newDoc)
				injected, _ := newDoc["supervise_pending"].(map[string]any)
				for k, v := range existingPending {
					if _, dup := injected[k]; !dup {
						injected[k] = v
					}
				}
				newDoc["supervise_pending"] = injected
				w.st.seedSetting(relaySettingKey, newDoc)
				stop()
				startRestartable(t, w)
				w.at(4 * time.Minute)
			} else {
				if tc.setup != nil {
					tc.setup(t, w)
				}
				w.run(t)
				w.at(time.Minute)
				w.report(t, "worker", "done", "waiting-done-for-lead")
				w.report(t, "worker_other", "done", "waiting-done-for-other")
				w.at(2 * time.Minute)
				if len(w.hub.deliveredTo(wakeLead)) != 0 || len(w.hub.deliveredTo("other")) != 0 {
					t.Fatalf("ordinary done signals did not hold before urgent trigger")
				}
				tc.trigger(t, w)
				w.at(4 * time.Minute)
			}

			sentLead := w.hub.deliveredTo(wakeLead)
			if len(sentLead) != 1 || !strings.Contains(sentLead[0].Text, tc.wantToken) || !strings.Contains(sentLead[0].Text, "waiting-done-for-lead") {
				t.Fatalf("%s: lead got %d letter(s), want 1 immediate letter carrying both %q and waiting-done-for-lead:\n%s",
					tc.name, len(sentLead), tc.wantToken, w.told(wakeLead))
			}
			// Another recipient ("other") must NOT be swept by wakeLead's urgent signal.
			if got := len(w.hub.deliveredTo("other")); got != 0 {
				t.Fatalf("%s: other recipient was swept early (%d letters)", tc.name, got)
			}
			// At T+16m15s, "other" flushes its own 15m ordinary done once.
			w.at(16*time.Minute + 15*time.Second)
			if n, _ := countDeliveredContaining(w, "other", "waiting-done-for-other"); n != 1 {
				t.Fatalf("%s: other recipient got %d deliveries at 15m, want 1", tc.name, n)
			}
		})
	}
}

// TestDoneBatchFaultToleranceAndNoLossNoDuplicate covers hub restart, tightened shared deadline survival,
// supervisor handover, node offline / uncertain delivery, owner interjection, and retracted urgent companion.
func TestDoneBatchFaultToleranceAndNoLossNoDuplicate(t *testing.T) {
	t.Run("hub_restart_mid_window_keeps_original_15m_deadline_no_dup", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			stop := startRestartable(t, w)
			w.at(time.Minute)
			w.report(t, "worker", "done", "restart-mid-window-done")
			w.at(5 * time.Minute)
			if len(w.hub.deliveredTo(wakeLead)) != 0 {
				t.Fatalf("delivered before restart")
			}
			stop()
			startRestartable(t, w)
			// At 15m50s (14m50s after T1m report), must still hold.
			w.at(15*time.Minute + 50*time.Second)
			if len(w.hub.deliveredTo(wakeLead)) != 0 {
				t.Fatalf("delivered early after restart: %s", w.told(wakeLead))
			}
			// At 16m15s (15m15s after T1m report), delivers exactly once.
			w.at(16*time.Minute + 15*time.Second)
			if n, times := countDeliveredContaining(w, wakeLead, "restart-mid-window-done"); n != 1 {
				t.Fatalf("after restart delivered %d time(s) at %v, want once", n, times)
			}
			// Extra idle time must not duplicate.
			w.at(40 * time.Minute)
			if n, times := countDeliveredContaining(w, wakeLead, "restart-mid-window-done"); n != 1 {
				t.Fatalf("duplicated after delivery: %d at %v", n, times)
			}
		})
	})

	t.Run("hub_restart_keeps_tightened_shared_deadline_after_companion_closed", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			addSupervisedTask(w, "todo_notice", wakeLead, "worker_n", nil)
			// Seed a 120m routine notice (sigOwnerWords standing instruction) at T0 so it remains valid across restart.
			seedPendingSignals(t, w.st, map[string]map[string]any{
				"|owner_words@np-1": {
					"Kind":   "owner_words",
					"Key":    "np-1",
					"To":     wakeLead,
					"At":     w.now,
					"Detail": "routine-120m-notice",
				},
			})
			stop := startRestartable(t, w)
			w.at(2 * time.Minute)
			// Ordinary done arrives at T+2m, tightening recipient deadline from T+120m to T+17m.
			w.report(t, "worker", "done", "tightening-done")
			w.at(4 * time.Minute)
			if len(w.hub.deliveredTo(wakeLead)) != 0 {
				t.Fatalf("delivered before tightened deadline")
			}
			// Close wakeTodo (retracting the done report) and restart the hub.
			w.closeTodo(t, wakeTodo)
			stop()
			startRestartable(t, w)

			// The 120m notice must still honor the committed T+17m deadline instead of sliding back to T+120m.
			w.at(16*time.Minute + 45*time.Second)
			if len(w.hub.deliveredTo(wakeLead)) != 0 {
				t.Fatalf("delivered before committed tightened deadline")
			}
			w.at(17*time.Minute + 20*time.Second)
			if n, times := countDeliveredContaining(w, wakeLead, "routine-120m-notice"); n != 1 {
				t.Fatalf("tightened 120m notice delivered %d time(s) at %v, want once by T+17m", n, times)
			}
		})
	})

	t.Run("supervisor_handover_does_not_leak_to_old_or_reopen_window", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			addSupervisedTask(w, "todo_u", wakeLead, "worker_u", nil)
			w.run(t)
			w.at(time.Minute)
			w.report(t, "worker", "done", "handed-over-done")
			w.at(3 * time.Minute)
			// Transfer wakeTodo from wakeLead to "other" via real HTTP route.
			rec := serveJSONRequest(t, w.svc, http.MethodPost, "/api/v1/assistant/agents/server/worker/supervisor", `{"supervisor":"other"}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("transfer supervisor: %d %s", rec.Code, rec.Body.String())
			}
			// Urgent question on wakeLead must NOT sweep wakeTodo's transferred done report.
			w.at(5 * time.Minute)
			w.question(t, "worker_u", "lead-only-question?")
			w.at(7 * time.Minute)
			if got := w.told(wakeLead); !strings.Contains(got, "lead-only-question?") || strings.Contains(got, "handed-over-done") {
				t.Fatalf("old supervisor leaked transferred pending done: %s", got)
			}
			// New supervisor ("other") receives it at the original T1m+15m deadline (t=16m15s), not reopened.
			w.at(16*time.Minute + 20*time.Second)
			if n, times := countDeliveredContaining(w, "other", "handed-over-done"); n != 1 {
				t.Fatalf("new supervisor got %d deliveries at %v, want 1 by original 15m deadline", n, times)
			}
		})
	})

	t.Run("main_segment_handover_keeps_original_15m_deadline_no_dup", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			w.hub.sessions = append(w.hub.sessions, proto.Session{
				SessionID: "lead_next", MachineID: "server", Assistant: true,
				Status: proto.StatusIdle, State: proto.StateIdle, Title: "Lead Next Segment", UpdatedAt: w.now,
			})
			w.run(t)
			w.at(time.Minute)
			w.report(t, "worker", "done", "segment-handover-done")
			w.at(5 * time.Minute)
			// Switch main conversation to a fresh segment (换段).
			rec := serveJSONRequest(t, w.svc, http.MethodPut, "/api/v1/assistant", `{"main":"lead_next"}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("switch main segment: %d %s", rec.Code, rec.Body.String())
			}
			w.at(15*time.Minute + 40*time.Second)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("old main segment leaked pending done: %s", w.told(wakeLead))
			}
			if got := len(w.hub.deliveredTo("lead_next")); got != 0 {
				t.Fatalf("new main segment received pending done early: %s", w.told("lead_next"))
			}
			w.at(16*time.Minute + 20*time.Second)
			if n, times := countDeliveredContaining(w, "lead_next", "segment-handover-done"); n != 1 {
				t.Fatalf("new main segment got %d deliveries at %v, want 1 by original 15m deadline", n, times)
			}
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("old main segment received duplicate after handover: %s", w.told(wakeLead))
			}
		})
	})

	t.Run("node_offline_across_15m_deadline_delivers_once_on_recovery", func(t *testing.T) {
		needsHold(t)
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			w.run(t)
			w.at(time.Minute)
			w.report(t, "worker", "done", "offline-recovery-done")
			w.at(5 * time.Minute)
			// Node drops before the 15m deadline matures and stays unreachable past T+16m.
			w.hub.setFail(wakeLead, rpc.ErrDropped)
			w.at(20 * time.Minute)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("delivered while node offline: %d", got)
			}
			// Node recovers -> queued 15m done delivers exactly once without loss or duplication.
			w.hub.setFail(wakeLead, nil)
			w.at(28 * time.Minute)
			if n, times := countDeliveredContaining(w, wakeLead, "offline-recovery-done"); n != 1 {
				t.Fatalf("after node recovery delivered %d time(s) at %v, want exactly 1", n, times)
			}
		})
	})

	t.Run("uncertain_delivery_at_15m_uses_same_once_id_no_loss_no_dup", func(t *testing.T) {
		needsHold(t)
		for _, written := range []bool{false, true} {
			name := "not_written"
			if written {
				name = "written_answer_lost"
			}
			wakeBubble(t, name, func(t *testing.T, w *wakeWorld) {
				w.config["supervision_batch_minutes"] = 120
				initCleanBaseTask(w)
				front := &lossyHub{setupTestHub: w.hub}
				w.front = front
				w.run(t)
				w.at(time.Minute)
				w.report(t, "worker", "done", "uncertain-15m-done")
				front.set(func() { front.lose, front.written, front.unreadable = 1, written, true })
				// At T+17m (after the 15m done window expires, before any 30m all_stopped watch), the first attempt must
				// have fired and entered uncertain reconciliation.
				w.at(17 * time.Minute)
				front.set(func() {
					if len(front.lost) == 0 {
						t.Fatalf("uncertain delivery (%s): ordinary done did not attempt delivery by 15m", name)
					}
				})
				w.at(20 * time.Minute)
				front.set(func() { front.unreadable = false })
				w.at(28 * time.Minute)
				n, times := countDeliveredContaining(w, wakeLead, "uncertain-15m-done")
				if n != 1 {
					t.Fatalf("uncertain delivery (%s): delivered %d time(s) at %v, want exactly 1", name, n, times)
				}
				tries := w.hub.attemptsFor(wakeLead)
				for _, try := range tries {
					if try.OnceID != tries[0].OnceID || try.Text != tries[0].Text {
						t.Errorf("retry changed identity: got (%q, %q), first (%q, %q)", try.OnceID, try.Text, tries[0].OnceID, tries[0].Text)
					}
				}
			})
		}
	})

	t.Run("pending_done_does_not_block_owner_turn_or_urgent_or_decision", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			addSupervisedTask(w, "todo_u", wakeLead, "worker_u", nil)
			// Mark owner as actively speaking right before ordinary done arrives.
			w.st.seedSetting(relaySettingKey, map[string]any{
				"spoke": map[string]any{wakeLead: w.now.Add(time.Minute)},
			})
			w.run(t)
			w.at(time.Minute)
			w.report(t, "worker", "done", "quiet-done-under-owner")
			w.at(2 * time.Minute)
			if len(w.hub.deliveredTo(wakeLead)) != 0 {
				t.Fatalf("ordinary done interrupted active owner turn")
			}
			// After owner presence window clears, an urgent question wakes immediately without waiting for done's 15m.
			w.at(4 * time.Minute)
			w.question(t, "worker_u", "urgent-after-owner?")
			w.at(5 * time.Minute)
			if n, _ := countDeliveredContaining(w, wakeLead, "urgent-after-owner?"); n != 1 {
				t.Fatalf("urgent question blocked behind waiting done: %s", w.told(wakeLead))
			}
		})
	})

	t.Run("mixed_urgent_retracted_restores_ordinary_done_15m_window", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			addSupervisedTask(w, "todo_u", wakeLead, "worker_u", nil)
			w.run(t)
			w.at(time.Minute)
			w.report(t, "worker", "done", "borrowed-done-restored")
			w.at(2 * time.Minute)
			// Lead is busy so urgent question + borrowed done enter durable relay queue.
			w.lead(true)
			w.question(t, "worker_u", "retracted-before-idle?")
			w.at(3 * time.Minute)
			// Retract the urgent question by closing its task before lead finishes its turn.
			w.closeTodo(t, "todo_u")
			w.lead(false)
			// Done report must return to its original T1m+15m window (not sent early at T+5m, not dropped).
			w.at(5 * time.Minute)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("borrowed done delivered early after urgent companion retracted: %s", w.told(wakeLead))
			}
			w.at(16*time.Minute + 20*time.Second)
			if n, times := countDeliveredContaining(w, wakeLead, "borrowed-done-restored"); n != 1 {
				t.Fatalf("restored done delivered %d time(s) at %v, want once at original 15m deadline", n, times)
			}
		})
	})
}

// TestDoneBatchDisableWithZeroMinutes verifies disabling batching via assistant.supervision_batch_minutes=0 across
// all four required cases: unexpired pending, borrowed urgent member, already-tried queued message, and restart with 0.
func TestDoneBatchDisableWithZeroMinutes(t *testing.T) {
	t.Run("unexpired_pending_released_immediately_and_supervision_continues", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			addSupervisedTask(w, "todo_after", wakeLead, "worker_after", nil)
			w.run(t)
			// First deliver a prior message so b.last / b.told are recent (testing that disabling batching does not
			// trap the released done report behind the 10m routine cooldown).
			w.at(time.Minute)
			w.question(t, "worker_after", "prior-msg?")
			w.at(2 * time.Minute)
			if len(w.hub.deliveredTo(wakeLead)) != 1 {
				t.Fatalf("prior message not delivered")
			}
			// Now ordinary done enters the 15m batch.
			w.report(t, "worker", "done", "release-on-zero-done")
			w.at(3 * time.Minute)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 1 {
				t.Fatalf("ordinary done did not hold before setting 0: %d", got)
			}
			// Disable batching via settings API.
			rec := serveJSONRequest(t, w.svc, http.MethodPut, "/api/v1/assistant", `{"supervision_batch_minutes":0}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("set supervision_batch_minutes=0: %d %s", rec.Code, rec.Body.String())
			}
			// Must release immediately (within seconds, not waiting 10m cooldown or 15m batch).
			w.at(3*time.Minute + 30*time.Second)
			if n, times := countDeliveredContaining(w, wakeLead, "release-on-zero-done"); n != 1 {
				t.Fatalf("disabling batch did not release pending done immediately: n=%d times=%v", n, times)
			}
			// Supervision itself remains active afterwards.
			w.at(5 * time.Minute)
			w.question(t, "worker_after", "after-disable-still-works?")
			w.at(6 * time.Minute)
			if n, _ := countDeliveredContaining(w, wakeLead, "after-disable-still-works?"); n != 1 {
				t.Fatalf("supervision stopped working after setting batch minutes to 0")
			}
		})
	})

	t.Run("borrowed_urgent_member_released_when_disabled_and_urgent_retracted", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			addSupervisedTask(w, "todo_u", wakeLead, "worker_u", nil)
			w.run(t)
			w.at(time.Minute)
			w.report(t, "worker", "done", "borrowed-done-on-zero")
			w.at(2 * time.Minute)
			// Lead becomes busy so urgent+borrowed enters the durable relay queue.
			w.lead(true)
			w.question(t, "worker_u", "retracted-urgent?")
			w.at(3 * time.Minute)
			// Switch batching off and retract the urgent task by closing it while lead is still busy.
			rec := serveJSONRequest(t, w.svc, http.MethodPut, "/api/v1/assistant", `{"supervision_batch_minutes":0}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("set 0: %d %s", rec.Code, rec.Body.String())
			}
			w.closeTodo(t, "todo_u")
			w.lead(false)
			// When lead turns idle, borrowed-done-on-zero must go out immediately rather than returning to a 15m wait.
			w.at(4 * time.Minute)
			if n, times := countDeliveredContaining(w, wakeLead, "borrowed-done-on-zero"); n != 1 {
				t.Fatalf("borrowed done was not released when batching disabled: n=%d times=%v", n, times)
			}
		})
	})

	t.Run("borrowed_member_keeps_the_routine_cooldown_at_zero", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 0
			initCleanBaseTask(w)
			addSupervisedTask(w, "todo_u", wakeLead, "worker_u", nil)
			w.run(t)
			w.at(time.Minute)
			w.report(t, "worker", "done", "first-done") // it goes at once and begins the lead's cooldown
			w.at(2 * time.Minute)
			w.report(t, "worker", "done", "second-done")
			w.at(3 * time.Minute)
			w.lead(true)
			w.question(t, "worker_u", "retracted-question?") // it takes the second report along into the busy lead's queue
			w.at(4 * time.Minute)
			w.closeTodo(t, "todo_u")
			w.at(4*time.Minute + 30*time.Second)
			w.lead(false)
			w.at(40 * time.Minute)
			if n, times := countDeliveredContaining(w, wakeLead, "second-done"); n != 1 || times[0] < 11*time.Minute {
				t.Fatalf("the report whose question went away was told %d time(s) at %v, want once after the cooldown", n, times)
			}
		})
	})

	t.Run("already_tried_queued_message_kept_intact_on_zero", func(t *testing.T) {
		needsHold(t)
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			addSupervisedTask(w, "todo_tried", wakeLead, "worker_t", nil)
			front := &lossyHub{setupTestHub: w.hub}
			w.front = front
			w.run(t)
			// Send an urgent message that gets tried and stays in doubt while transcript is unreadable.
			w.at(time.Minute)
			front.set(func() { front.lose, front.unreadable = 1, true })
			w.question(t, "worker_t", "already-tried-question?")
			w.at(2 * time.Minute)
			headsBefore := savedQueueHeads(w.st.setupTestStore, wakeLead)
			if len(headsBefore) != 1 {
				t.Fatalf("expected queued already-tried question before batch=0, got %d heads", len(headsBefore))
			}
			savedText, _ := headsBefore[0]["text"].(string)
			savedOnce, _ := headsBefore[0]["once_id"].(string)
			if !strings.Contains(savedText, "already-tried-question?") {
				t.Fatalf("unexpected queued head text: %q", savedText)
			}
			// Hold an unexpired ordinary done in pending, then disable batching.
			w.report(t, "worker", "done", "pending-beside-tried")
			w.at(3 * time.Minute)
			rec := serveJSONRequest(t, w.svc, http.MethodPut, "/api/v1/assistant", `{"supervision_batch_minutes":0}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("set 0: %d %s", rec.Code, rec.Body.String())
			}
			w.at(3*time.Minute + 30*time.Second)
			headsAfterZero := savedQueueHeads(w.st.setupTestStore, wakeLead)
			keptIntact := false
			for _, h := range headsAfterZero {
				hText, _ := h["text"].(string)
				hOnce, _ := h["once_id"].(string)
				if hOnce == savedOnce && hText == savedText {
					keptIntact = true
					break
				}
			}
			if !keptIntact {
				t.Fatalf("already-tried queue entry missing or rewritten after setting batch=0: len=%d saved=(%q,%q) heads=%v",
					len(headsAfterZero), savedOnce, savedText, headsAfterZero)
			}
			// Recover transcript readability -> already-tried message must retry with exact original OnceID/Text,
			// and pending-beside-tried must also be delivered without loss.
			w.at(4 * time.Minute)
			front.set(func() { front.unreadable = false })
			w.at(20 * time.Minute)
			if n, _ := countDeliveredContaining(w, wakeLead, "already-tried-question?"); n != 1 {
				t.Fatalf("already-tried question lost or duplicated: %d", n)
			}
			if n, _ := countDeliveredContaining(w, wakeLead, "pending-beside-tried"); n != 1 {
				t.Fatalf("pending done beside tried message lost or duplicated: %d", n)
			}
			for _, try := range w.hub.attemptsFor(wakeLead) {
				if strings.Contains(try.Text, "already-tried-question?") && (savedOnce != "" && try.OnceID != savedOnce || !strings.HasSuffix(try.Text, savedText)) {
					t.Errorf("already-tried message was rewritten after setting batch=0: got (%q, %q), saved (%q, %q)",
						try.OnceID, try.Text, savedOnce, savedText)
				}
			}
		})
	})

	t.Run("restart_recovery_with_zero_releases_immediately", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			addSupervisedTask(w, "todo_notice", wakeLead, "worker_n", nil)
			seedPendingSignals(t, w.st, map[string]map[string]any{
				"|owner_words@np-restart-zero": {
					"Kind":   "owner_words",
					"Key":    "np-restart-zero",
					"To":     wakeLead,
					"At":     w.now,
					"Detail": "notice-release-after-restart-zero",
				},
			})
			stop := startRestartable(t, w)
			w.at(2 * time.Minute)
			w.report(t, "worker", "done", "done-release-after-restart-zero")
			w.at(4 * time.Minute)
			if len(w.hub.deliveredTo(wakeLead)) != 0 {
				t.Fatalf("delivered before restart")
			}
			stop()
			// Restart with batching switched off (0).
			w.config["supervision_batch_minutes"] = 0
			startRestartable(t, w)
			w.at(5 * time.Minute)
			if n, times := countDeliveredContaining(w, wakeLead, "done-release-after-restart-zero"); n != 1 {
				t.Fatalf("done not released after restart with 0: n=%d times=%v", n, times)
			}
			if n, times := countDeliveredContaining(w, wakeLead, "notice-release-after-restart-zero"); n != 1 {
				t.Fatalf("tightened notice not released after restart with 0: n=%d times=%v", n, times)
			}
		})
	})
}

// With the batch interval at 0 an ordinary stop and a review nobody can answer go at once, as they did before the tiers,
// although the lead was told of the same task a minute before: on the legacy schedule and with the digest policy on.
func TestZeroBatchMinutesSendsStopsAndCardlessReviewsAtOnce(t *testing.T) {
	for _, path := range []string{"legacy", "digest_policy"} {
		for _, kind := range []string{"idle", "cardless_wait"} {
			wakeBubble(t, path+"/"+kind, func(t *testing.T, w *wakeWorld) {
				w.config["supervision_batch_minutes"] = 0
				if path == "digest_policy" {
					w.config["supervision_digest_enabled"] = true
				}
				initCleanBaseTask(w)
				if kind == "idle" {
					seedPendingSignals(t, w.st, map[string]map[string]any{wakeTodo + "|idle": {"Todo": wakeTodo, "Kind": "idle", "Key": "zero-stop",
						"At": w.now, "NotBefore": w.now.Add(2 * time.Minute), "Machine": "server", "Session": "worker", "Detail": "zero-stop-detail"}})
				} else { // the review is told first, and the watch raises this ten minutes after that
					since := w.now.Add(-8 * time.Minute).UTC().Truncate(time.Microsecond)
					w.st.supervision[0].State, w.st.supervision[0].UpdatedAt, w.st.supervision[0].PendingSince = "pending_review", since, &since
				}
				w.run(t)
				w.at(time.Minute)
				if kind == "idle" {
					w.report(t, "worker", "done", "zero-letter-before")
				}
				w.at(90 * time.Second)
				if sent := w.hub.deliveredTo(wakeLead); len(sent) != 1 || strings.Contains(sent[0].Text, "signal="+kind) {
					t.Fatalf("want one letter about the task before the %s, got %d: %s", kind, len(sent), w.told(wakeLead))
				}
				from, by := 2*time.Minute, 3*time.Minute
				if kind == "cardless_wait" {
					from, by = 10*time.Minute, 12*time.Minute
				}
				w.at(by)
				if n, times := countDeliveredContaining(w, wakeLead, "signal="+kind); n != 1 || times[0] < from {
					t.Fatalf("%s was delivered %d time(s) at %v with batching off, want once from %v to %v: %s", kind, n, times, from, by, w.told(wakeLead))
				}
				w.at(40 * time.Minute)
				if n, times := countDeliveredContaining(w, wakeLead, "signal="+kind); n != 1 {
					t.Fatalf("%s was delivered %d time(s) at %v, want once", kind, n, times)
				}
			})
		}
	}
}

// Switching batching off three minutes in lets a stop that waits go at once, not after the cooldown that the letter before
// it began: one held in its window, and one that comes to the gather only then.
func TestStopThatWaitsGoesOnceBatchingIsSwitchedOff(t *testing.T) {
	for name, from := range map[string]time.Duration{"in_its_window": 90 * time.Second, "still_gathering": 3*time.Minute + 5*time.Second} {
		wakeBubble(t, name, func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			addSupervisedTask(w, "todo_before", wakeLead, "worker_before", nil)
			seedPendingSignals(t, w.st, map[string]map[string]any{wakeTodo + "|idle": {"Todo": wakeTodo, "Kind": "idle", "Key": "waiting-stop",
				"At": w.now, "NotBefore": w.now.Add(from), "Machine": "server", "Session": "worker", "Detail": "waiting-stop-detail"}})
			w.run(t)
			w.at(time.Minute)
			w.question(t, "worker_before", "letter-before?")
			w.at(3 * time.Minute)
			if sent := w.hub.deliveredTo(wakeLead); len(sent) != 1 || strings.Contains(sent[0].Text, "waiting-stop-detail") {
				t.Fatalf("want the question alone before the switch, got %d: %s", len(sent), w.told(wakeLead))
			}
			if rec := serveJSONRequest(t, w.svc, http.MethodPut, "/api/v1/assistant", `{"supervision_batch_minutes":0}`); rec.Code != http.StatusOK {
				t.Fatalf("set 0: %d %s", rec.Code, rec.Body)
			}
			w.at(3*time.Minute + 30*time.Second)
			if n, times := countDeliveredContaining(w, wakeLead, "waiting-stop-detail"); n != 1 {
				t.Fatalf("the stop was told %d time(s) at %v, want once after the switch: %s", n, times, w.told(wakeLead))
			}
			w.at(40 * time.Minute)
			if n, times := countDeliveredContaining(w, wakeLead, "waiting-stop-detail"); n != 1 {
				t.Fatalf("the stop was told %d time(s) at %v, want once", n, times)
			}
		})
	}
	// The digest policy also spaces the letters about one task: a stop that this holds goes at once too.
	wakeBubble(t, "in_its_task's_cooldown", func(t *testing.T, w *wakeWorld) {
		w.config["supervision_batch_minutes"], w.config["supervision_digest_enabled"], w.config["supervision_todo_interval_minutes"] = 120, true, 60
		initCleanBaseTask(w)
		addSupervisedTask(w, "todo_beside", wakeLead, "worker_beside", nil)
		at := w.now.Add(16 * time.Minute)
		seedPendingSignals(t, w.st, map[string]map[string]any{wakeTodo + "|idle": {"Todo": wakeTodo, "Kind": "idle", "Key": "waiting-stop",
			"At": at, "NotBefore": at, "Machine": "server", "Session": "worker", "Detail": "waiting-stop-detail"}})
		w.run(t)
		w.report(t, "worker", "done", "told-at-15m") // it begins the task's cooldown
		w.at(5 * time.Minute)
		w.report(t, "worker_beside", "done", "told-at-20m") // its window is the stop's too, which the cooldown then holds alone
		w.at(25 * time.Minute)
		if got := w.told(wakeLead); !strings.Contains(got, "told-at-15m") || !strings.Contains(got, "told-at-20m") || strings.Contains(got, "waiting-stop-detail") {
			t.Fatalf("want both reports and not the stop before the switch: %s", got)
		}
		if rec := serveJSONRequest(t, w.svc, http.MethodPut, "/api/v1/assistant", `{"supervision_batch_minutes":0}`); rec.Code != http.StatusOK {
			t.Fatalf("set 0: %d %s", rec.Code, rec.Body)
		}
		w.at(25*time.Minute + 30*time.Second)
		if n, times := countDeliveredContaining(w, wakeLead, "waiting-stop-detail"); n != 1 {
			t.Fatalf("the stop was told %d time(s) at %v, want once after the switch", n, times)
		}
	})
}

// closeAndReopen has the owner tick off wakeTodo now and open it again a minute later. The hub that halt stops is down
// meanwhile: a reopening is a Postgres transaction, which this store does not have. Another one runs after it.
func (w *wakeWorld) closeAndReopen(t *testing.T, halt func()) {
	t.Helper()
	halt()
	edit := func(done bool) {
		w.st.mu.Lock()
		defer w.st.mu.Unlock()
		db.TodoEdit{Done: &done}.Apply(&w.st.todos[0], time.Now().UTC())
	}
	edit(true)
	w.at(time.Since(w.now) + time.Minute)
	edit(false)
	if row := w.st.todos[0]; row.DoneAt != nil || row.ReopenedAt == nil || !row.ReopenedAt.Equal(time.Now()) {
		t.Fatalf("not reopened: %+v", row)
	}
	startRestartable(t, w)
}

// A stop that waited for its batch when the owner closed the task is over: opening the task again does not bring it back,
// neither out of the gather nor out of the lead's queue. What the new round raises, and a message that was tried before
// the task closed, go as ever.
func TestStopOfAClosedRoundIsNotToldAfterReopening(t *testing.T) {
	stop := func(key string, at time.Time) map[string]map[string]any {
		return map[string]map[string]any{wakeTodo + "|idle": {"Todo": wakeTodo, "Kind": "idle", "Key": key, "At": at,
			"Machine": "server", "Session": "worker", "Detail": key + "-detail"}}
	}
	wakeBubble(t, "first_send", func(t *testing.T, w *wakeWorld) {
		w.config["supervision_batch_minutes"] = 120
		initCleanBaseTask(w)
		seedPendingSignals(t, w.st, stop("old-round", w.now))
		halt := startRestartable(t, w)
		w.at(5 * time.Minute)
		w.closeTodo(t, wakeTodo) // also as the hub that has the stop in its gather sees it
		w.at(6 * time.Minute)
		w.closeAndReopen(t, halt)
		w.at(50 * time.Minute)
		if n, times := countDeliveredContaining(w, wakeLead, "old-round-detail"); n != 0 {
			t.Fatalf("the stop of the closed round was told %d time(s) at %v: %s", n, times, w.told(wakeLead))
		}
	})
	wakeBubble(t, "review_without_a_card", func(t *testing.T, w *wakeWorld) {
		w.config["supervision_batch_minutes"] = 120
		initCleanBaseTask(w)
		since := w.now.Add(-9 * time.Minute).UTC().Truncate(time.Microsecond)
		w.st.supervision[0].State, w.st.supervision[0].UpdatedAt, w.st.supervision[0].PendingSince = "pending_review", since, &since
		halt := startRestartable(t, w)
		w.at(5 * time.Minute) // the watch raised it a minute in, and it waits
		if n := len(w.hub.deliveredTo(wakeLead)); n != 0 {
			t.Fatalf("%d letters before the close: %s", n, w.told(wakeLead))
		}
		w.closeAndReopen(t, halt)
		w.at(50 * time.Minute)
		if n, times := countDeliveredContaining(w, wakeLead, "signal=cardless_wait"); n != 0 {
			t.Fatalf("the review of the closed round was told to have no card %d time(s) at %v: %s", n, times, w.told(wakeLead))
		}
	})
	wakeBubble(t, "untried_in_queue", func(t *testing.T, w *wakeWorld) {
		w.config["supervision_batch_minutes"] = 120
		initCleanBaseTask(w)
		seedPendingSignals(t, w.st, stop("old-round", w.now))
		halt := startRestartable(t, w)
		w.at(29 * time.Minute)
		w.lead(true)
		w.at(31 * time.Minute)
		if heads := savedQueueHeads(w.st.setupTestStore, wakeLead); len(heads) != 1 || !strings.Contains(fmt.Sprint(heads[0]["text"]), "old-round-detail") {
			t.Fatalf("the stop does not wait in the lead's queue: %v", heads)
		}
		w.closeAndReopen(t, halt)
		w.at(33 * time.Minute)
		w.lead(false)
		w.at(60 * time.Minute)
		if n, times := countDeliveredContaining(w, wakeLead, "old-round-detail"); n != 0 {
			t.Fatalf("the queued stop of the closed round was told %d time(s) at %v: %s", n, times, w.told(wakeLead))
		}
	})
	wakeBubble(t, "new_round_is_told", func(t *testing.T, w *wakeWorld) {
		w.config["supervision_batch_minutes"] = 120
		initCleanBaseTask(w)
		reopened := w.now.Add(-time.Minute)
		w.st.todos[0].ReopenedAt = &reopened
		seedPendingSignals(t, w.st, stop("new-round", w.now))
		w.run(t)
		w.at(29 * time.Minute)
		if n, times := countDeliveredContaining(w, wakeLead, "new-round-detail"); n != 0 {
			t.Fatalf("the stop of the new round was told %d time(s) at %v, before its 30 minutes", n, times)
		}
		w.at(31 * time.Minute)
		if n, times := countDeliveredContaining(w, wakeLead, "new-round-detail"); n != 1 {
			t.Fatalf("the stop of the new round was told %d time(s) at %v, want once: %s", n, times, w.told(wakeLead))
		}
	})
	t.Run("tried_before_the_close", func(t *testing.T) {
		needsHold(t)
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			seedPendingSignals(t, w.st, stop("old-round", w.now))
			front := &lossyHub{setupTestHub: w.hub}
			w.front = front
			halt := startRestartable(t, w)
			w.at(29 * time.Minute)
			front.set(func() { front.lose, front.unreadable = 1, true })
			w.at(31 * time.Minute)
			heads := savedQueueHeads(w.st.setupTestStore, wakeLead)
			if len(heads) != 1 || !strings.Contains(fmt.Sprint(heads[0]["text"]), "old-round-detail") {
				t.Fatalf("the tried stop does not wait in the lead's queue: %v", heads)
			}
			w.closeAndReopen(t, halt)
			w.at(33 * time.Minute)
			front.set(func() { front.unreadable = false })
			w.at(60 * time.Minute)
			if n, times := countDeliveredContaining(w, wakeLead, "old-round-detail"); n != 1 {
				t.Fatalf("the tried stop was told %d time(s) at %v, want once: %s", n, times, w.told(wakeLead))
			}
			for _, try := range w.hub.attemptsFor(wakeLead) {
				if strings.Contains(try.Text, "old-round-detail") && try.OnceID != fmt.Sprint(heads[0]["once_id"]) {
					t.Errorf("the tried stop went out as %q, it was saved as %v", try.OnceID, heads[0]["once_id"])
				}
			}
		})
	})
}

// TestPrivateSpaceSupervisionIsolatedFromOtherSpacesAndMain verifies that private-space supervision signals
// never batch into the same letter as another space or main, never fall back to main with private title/body/criteria
// when their private lead is unavailable, and remain masked and separate even for main-bound escalations.
func TestPrivateSpaceSupervisionIsolatedFromOtherSpacesAndMain(t *testing.T) {
	t.Run("private_space_isolated_and_unavailable_private_lead_never_leaks_to_main", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			w.config["leaders"] = []string{"other", "priv_lead"}
			initCleanBaseTask(w)
			w.hub.sessions = append(w.hub.sessions, proto.Session{
				SessionID: "priv_lead", MachineID: "server", Assistant: true, Space: "private-vault",
				Status: proto.StatusIdle, State: proto.StateIdle, Title: "Private Lead", UpdatedAt: w.now,
			})
			addSupervisedTask(w, "todo_priv", "priv_lead", "worker_priv", func(todo *db.TodoRow, sup *db.TodoSupervisionRow) {
				todo.Title = "Secret Vault Title"
				sup.SupervisorSource = "" // exercise legacy unassigned fallback boundary too
				sup.DoneWhen = []string{"Secret acceptance criterion"}
			})
			addSupervisedTask(w, "todo_priv_off", "priv_lead", "worker_priv_off", func(todo *db.TodoRow, sup *db.TodoSupervisionRow) {
				todo.Title = "Hidden Offline Title"
				sup.SupervisorSource = ""
				sup.DoneWhen = []string{"Hidden offline criterion"}
			})
			addSupervisedTask(w, "todo_pub_urgent", wakeLead, "worker_pub_u", nil)

			w.run(t)
			w.at(time.Minute)
			w.report(t, "worker", "done", "public-done-body")
			w.report(t, "worker_priv", "done", "Secret private body")

			// Both wait 15m in their own separate buckets and flush independently.
			w.at(16*time.Minute + 20*time.Second)
			if n, _ := countDeliveredContaining(w, "priv_lead", "Secret private body"); n != 1 {
				t.Fatalf("private lead did not receive its own done report once: %s", w.told("priv_lead"))
			}
			if strings.Contains(w.told("priv_lead"), "public-done-body") {
				t.Fatalf("private lead received public space content: %s", w.told("priv_lead"))
			}
			if n, _ := countDeliveredContaining(w, wakeLead, "public-done-body"); n != 1 {
				t.Fatalf("main did not receive public done report once: %s", w.told(wakeLead))
			}
			for _, secret := range []string{"Secret Vault Title", "Secret private body", "Secret acceptance criterion"} {
				if strings.Contains(w.told(wakeLead), secret) {
					t.Fatalf("main leaked private space content %q: %s", secret, w.told(wakeLead))
				}
			}

			// Now priv_lead goes unavailable; a new private done report must NEVER fall back to main or leak anything.
			w.hub.mu.Lock()
			for i := range w.hub.sessions {
				if w.hub.sessions[i].SessionID == "priv_lead" {
					w.hub.sessions = append(w.hub.sessions[:i], w.hub.sessions[i+1:]...)
					break
				}
			}
			w.hub.mu.Unlock()
			w.at(20 * time.Minute)
			w.report(t, "worker_priv_off", "done", "Hidden private body")
			w.question(t, "worker_pub_u", "public-urgent-check?")
			w.at(40 * time.Minute)
			if n, _ := countDeliveredContaining(w, wakeLead, "public-urgent-check?"); n != 1 {
				t.Fatalf("main urgent question blocked while private lead offline: %s", w.told(wakeLead))
			}
			for _, secret := range []string{"Hidden Offline Title", "Hidden private body", "Hidden offline criterion"} {
				if strings.Contains(w.told(wakeLead), secret) {
					t.Fatalf("offline private lead leaked %q to main: %s", secret, w.told(wakeLead))
				}
			}
		})
	})

	t.Run("private_space_main_escalation_never_batches_with_public_or_leaks_content", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			w.config["leaders"] = []string{"other", "priv_lead"}
			initCleanBaseTask(w)
			w.hub.sessions = append(w.hub.sessions, proto.Session{
				SessionID: "priv_lead", MachineID: "server", Assistant: true, Space: "private-vault",
				Status: proto.StatusIdle, State: proto.StateIdle, Title: "Private Lead", UpdatedAt: w.now,
			})
			addSupervisedTask(w, "todo_priv_esc", "priv_lead", "worker_priv_esc", func(todo *db.TodoRow, sup *db.TodoSupervisionRow) {
				todo.Title = "Secret Escalation Title"
				sup.State = "needs_user"
				sup.DoneWhen = []string{"Secret escalation criterion"}
			})
			stop := startRestartable(t, w)
			w.at(time.Minute)
			w.report(t, "worker", "done", "public-waiting-done")
			w.at(2 * time.Minute)
			if len(w.hub.deliveredTo(wakeLead)) != 0 {
				t.Fatalf("public waiting done did not hold before private escalation")
			}

			// Inject a main-bound private-space escalation alongside the pending public done and restart.
			var relayDoc map[string]any
			_ = json.Unmarshal(w.st.rawSetting(relaySettingKey), &relayDoc)
			pending, _ := relayDoc["supervise_pending"].(map[string]any)
			if pending == nil {
				pending = map[string]any{}
			}
			pending["todo_priv_esc|escalated"] = map[string]any{
				"Todo":       "todo_priv_esc",
				"Kind":       "escalated",
				"Key":        "esc-priv-1",
				"To":         wakeLead,
				"raised_by":  "priv_lead",
				"space_slug": "private-vault",
				"At":         w.now.Add(2 * time.Minute),
				"Detail":     "Secret escalation body",
			}
			relayDoc["supervise_pending"] = pending
			w.st.seedSetting(relaySettingKey, relayDoc)
			stop()
			startRestartable(t, w)

			// Private escalation must deliver immediately to main in its own masked letter without merging the waiting public done.
			w.at(4 * time.Minute)
			sent := w.hub.deliveredTo(wakeLead)
			if len(sent) != 1 || !strings.Contains(sent[0].Text, "signal=escalated") {
				t.Fatalf("private escalation to main letters=%d text=%q, want 1 masked escalation letter", len(sent), w.told(wakeLead))
			}
			if strings.Contains(sent[0].Text, "public-waiting-done") {
				t.Fatalf("private escalation merged with public space waiting done in one letter: %s", sent[0].Text)
			}
			for _, secret := range []string{"Secret Escalation Title", "Secret escalation body", "Secret escalation criterion"} {
				if strings.Contains(sent[0].Text, secret) {
					t.Fatalf("private escalation leaked %q into main: %s", secret, sent[0].Text)
				}
			}

			// The public waiting done still flushes independently on its own 15m deadline.
			w.at(16*time.Minute + 20*time.Second)
			if n, times := countDeliveredContaining(w, wakeLead, "public-waiting-done"); n != 1 {
				t.Fatalf("public waiting done delivered %d time(s) at %v, want 1 separate letter", n, times)
			}
		})
	})
}

// TestDecisionReplyNotDelayedOrBlockedByWaitingBatch verifies that later decision replies wake immediately without
// being slowed or blocked by a waiting batch, and that an interjecting decision reply during a busy turn does not
// pull ordinary waiting batch items into the interject turn.
func TestDecisionReplyNotDelayedOrBlockedByWaitingBatch(t *testing.T) {
	t.Run("decision_reply_wakes_immediately_past_waiting_batch", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			addSupervisedTask(w, "todo_dec", wakeLead, "worker_dec", func(_ *db.TodoRow, sup *db.TodoSupervisionRow) {
				sup.State = "needs_user"
			})
			askedAt := w.now.Add(-5 * time.Minute).UTC().Truncate(time.Microsecond)
			w.st.seedSetting("assistant.acceptance", map[string]any{
				"todo_dec": map[string]any{
					"message_id": "msg-dec-1",
					"machine_id": "server",
					"session_id": "worker_dec",
					"asked_at":   askedAt,
					"conclusion": true,
					"outcome":    "decide",
					"reason":     "Pick option A or B",
					"recommend":  "Option A",
				},
			})
			stop := startRestartable(t, w)
			w.at(time.Minute)
			w.report(t, "worker", "done", "waiting-done-before-decision")
			w.at(2 * time.Minute)
			if len(w.hub.deliveredTo(wakeLead)) != 0 {
				t.Fatalf("ordinary done did not hold before decision reply: %s", w.told(wakeLead))
			}

			w.st.seedSetting("assistant.acceptance", map[string]any{
				"todo_dec": map[string]any{
					"message_id": "msg-dec-1",
					"machine_id": "server",
					"session_id": "worker_dec",
					"asked_at":   askedAt,
					"conclusion": true,
					"outcome":    "decide",
					"reason":     "Pick option A or B",
					"recommend":  "Option A",
					"agent_reply": map[string]any{
						"machine_id": "server",
						"session_id": "worker_dec",
						"at":         w.now.Add(2 * time.Minute),
						"text":       "owner-chose-option-A",
					},
				},
			})
			var relayDoc map[string]any
			_ = json.Unmarshal(w.st.rawSetting(relaySettingKey), &relayDoc)
			pending, _ := relayDoc["supervise_pending"].(map[string]any)
			if pending == nil {
				pending = map[string]any{}
			}
			pending["todo_dec|decision_reply"] = map[string]any{
				"Todo":   "todo_dec",
				"Kind":   "decision_reply",
				"Key":    "agent-reply@" + askedAt.Format(time.RFC3339Nano),
				"At":     w.now.Add(2 * time.Minute),
				"Detail": "owner-chose-option-A",
			}
			relayDoc["supervise_pending"] = pending
			w.st.seedSetting(relaySettingKey, relayDoc)
			stop()
			startRestartable(t, w)

			w.at(4 * time.Minute)
			if n, times := countDeliveredContaining(w, wakeLead, "owner-chose-option-A"); n != 1 {
				t.Fatalf("decision_reply delayed or dropped behind waiting batch: n=%d times=%v text=%q", n, times, w.told(wakeLead))
			}
		})
	})

	t.Run("busy_interject_decision_reply_not_blocked_and_keeps_waiting_done_out_of_interject", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			addSupervisedTask(w, "todo_dec_busy", wakeLead, "worker_dec_busy", func(_ *db.TodoRow, sup *db.TodoSupervisionRow) {
				sup.State = "needs_user"
			})
			askedAt := w.now.Add(-5 * time.Minute).UTC().Truncate(time.Microsecond)
			w.st.seedSetting("assistant.acceptance", map[string]any{
				"todo_dec_busy": map[string]any{
					"message_id": "msg-dec-busy",
					"machine_id": "server",
					"session_id": "worker_dec_busy",
					"asked_at":   askedAt,
					"conclusion": true,
					"outcome":    "decide",
					"reason":     "Confirm deploy",
					"recommend":  "Proceed",
				},
			})
			stop := startRestartable(t, w)
			w.at(time.Minute)
			w.report(t, "worker", "done", "waiting-done-stay-out-of-interject")
			w.at(2 * time.Minute)
			if len(w.hub.deliveredTo(wakeLead)) != 0 {
				t.Fatalf("ordinary done did not hold: %s", w.told(wakeLead))
			}

			// Lead is busy working when decision_reply arrives.
			w.lead(true)
			w.st.seedSetting("assistant.acceptance", map[string]any{
				"todo_dec_busy": map[string]any{
					"message_id": "msg-dec-busy",
					"machine_id": "server",
					"session_id": "worker_dec_busy",
					"asked_at":   askedAt,
					"conclusion": true,
					"outcome":    "decide",
					"reason":     "Confirm deploy",
					"recommend":  "Proceed",
					"agent_reply": map[string]any{
						"machine_id": "server",
						"session_id": "worker_dec_busy",
						"at":         w.now.Add(2 * time.Minute),
						"text":       "owner-interject-proceed",
					},
				},
			})
			var relayDoc map[string]any
			_ = json.Unmarshal(w.st.rawSetting(relaySettingKey), &relayDoc)
			pending, _ := relayDoc["supervise_pending"].(map[string]any)
			if pending == nil {
				pending = map[string]any{}
			}
			pending["todo_dec_busy|decision_reply"] = map[string]any{
				"Todo":   "todo_dec_busy",
				"Kind":   "decision_reply",
				"Key":    "agent-reply@" + askedAt.Format(time.RFC3339Nano),
				"At":     w.now.Add(2 * time.Minute),
				"Detail": "owner-interject-proceed",
			}
			relayDoc["supervise_pending"] = pending
			w.st.seedSetting(relaySettingKey, relayDoc)
			stop()
			startRestartable(t, w)

			// Decision reply must interject immediately into busy wakeLead without carrying ordinary waiting done.
			w.at(4 * time.Minute)
			sent := w.hub.deliveredTo(wakeLead)
			if len(sent) != 1 || !strings.Contains(sent[0].Text, "owner-interject-proceed") {
				t.Fatalf("busy interject decision_reply did not deliver immediately: letters=%d text=%q", len(sent), w.told(wakeLead))
			}
			if strings.Contains(sent[0].Text, "waiting-done-stay-out-of-interject") {
				t.Fatalf("busy interject decision_reply expanded interject to ordinary waiting done: %s", sent[0].Text)
			}

			// Once lead becomes idle and the original 15m window matures, the waiting done delivers cleanly once.
			w.lead(false)
			w.at(16*time.Minute + 20*time.Second)
			if n, times := countDeliveredContaining(w, wakeLead, "waiting-done-stay-out-of-interject"); n != 1 {
				t.Fatalf("waiting done after interject delivered %d time(s) at %v, want once at 15m", n, times)
			}
		})
	})
}

// TestDoneBatchThroughNodeRestart verifies the combined behavior of 15-minute ordinary done batching and
// node-restart supervision durability: batched reports hit a node restart / unready launcher around or during
// the 15m window without loss, without duplication, and without stretching delivery far past 15 minutes.
func TestDoneBatchThroughNodeRestart(t *testing.T) {
	t.Run("batched_done_hits_node_restart_at_15m_delivers_once_promptly", func(t *testing.T) {
		needsHold(t)
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			addSupervisedTask(w, "todo_done_2", wakeLead, "worker_2", nil)
			w.run(t)

			w.at(time.Minute)
			w.report(t, "worker", "done", "restart-15m-done-1")
			w.at(5 * time.Minute)
			w.report(t, "worker_2", "done", "restart-15m-done-2")

			// Still held right before the 15m deadline (t=16m); simulate node dropping right as the batch matures.
			w.at(15*time.Minute + 50*time.Second)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("delivered before 15m deadline: %d", got)
			}
			w.hub.setFail(wakeLead, rpc.ErrDropped)

			// First flush at ~16m hits ErrDropped and enters the durable queue; node comes back with an unready
			// launcher for ~1 minute while the task is also edited.
			w.at(16*time.Minute + 15*time.Second)
			w.hub.setFail(wakeLead, launcherNotReady)
			if rec := serveJSONRequest(t, w.svc, http.MethodPatch, "/api/v1/todos/"+wakeTodo, `{"title":"Updated while node restarting"}`); rec.Code >= 300 {
				t.Fatalf("patch todo during restart: %d %s", rec.Code, rec.Body.String())
			}

			w.at(17*time.Minute + 10*time.Second)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("delivered while launcher unready: %d", got)
			}
			if left := len(savedQueueHeads(w.st.setupTestStore, wakeLead)); left != 1 {
				t.Fatalf("queued heads while launcher unready = %d, want 1", left)
			}

			// Launcher finishes starting at 17m15s; the queued batch must deliver promptly within ~1 minute
			// (well under a second 15m cycle), in one combined letter, once and with stable OnceID.
			w.hub.setFail(wakeLead, nil)
			w.at(18*time.Minute + 15*time.Second)
			sent := w.hub.deliveredTo(wakeLead)
			if len(sent) != 1 {
				t.Fatalf("delivered %d letters after node restart recovery, want 1: %s", len(sent), w.told(wakeLead))
			}
			if !strings.Contains(sent[0].Text, "restart-15m-done-1") || !strings.Contains(sent[0].Text, "restart-15m-done-2") {
				t.Fatalf("combined letter missing batched done reports: %s", sent[0].Text)
			}
			if elapsed := sent[0].At.Sub(w.now.Add(time.Minute)); elapsed > 17*time.Minute+15*time.Second {
				t.Fatalf("delivery took %v after first done report, stretched too far past 15m + 1m node restart", elapsed)
			}
			if left := len(savedQueueHeads(w.st.setupTestStore, wakeLead)); left != 0 {
				t.Fatalf("queue not drained after delivery: %d left", left)
			}
			tries := w.hub.attemptsFor(wakeLead)
			if len(tries) == 0 {
				t.Fatalf("expected recorded send attempts")
			}
			for _, try := range tries {
				if try.OnceID != tries[0].OnceID {
					t.Errorf("retry changed OnceID across node restart: got %q, want %q", try.OnceID, tries[0].OnceID)
				}
			}

			// Extra idle time must not duplicate delivery of the batched done reports.
			w.at(45 * time.Minute)
			if n1, t1 := countDeliveredContaining(w, wakeLead, "restart-15m-done-1"); n1 != 1 {
				t.Fatalf("restart-15m-done-1 duplicated after node restart: n=%d times=%v", n1, t1)
			}
			if n2, t2 := countDeliveredContaining(w, wakeLead, "restart-15m-done-2"); n2 != 1 {
				t.Fatalf("restart-15m-done-2 duplicated after node restart: n=%d times=%v", n2, t2)
			}
			if nr, tr := countDeliveredContaining(w, wakeLead, "signal=report"); nr != 1 {
				t.Fatalf("report digest duplicated after node restart: n=%d times=%v", nr, tr)
			}
		})
	})

	t.Run("batched_done_node_offline_then_launcher_unready_at_15m_delivers_once_promptly", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			w.run(t)

			w.at(time.Minute)
			w.report(t, "worker", "done", "offline-then-unready-15m-done")

			// Node goes completely offline right before the 15m deadline so the supervisor session is unlisted.
			w.at(15*time.Minute + 50*time.Second)
			w.away.Store(true)
			var savedLead proto.Session
			w.hub.mu.Lock()
			for i := range w.hub.sessions {
				if w.hub.sessions[i].SessionID == wakeLead {
					savedLead = w.hub.sessions[i]
					w.hub.sessions = append(w.hub.sessions[:i], w.hub.sessions[i+1:]...)
					break
				}
			}
			w.hub.mu.Unlock()
			w.hub.setFail(wakeLead, launcherNotReady)

			// At 16m15s the matured batch must already be persisted in the relay queue instead of dropped.
			w.at(16*time.Minute + 15*time.Second)
			if left := len(savedQueueHeads(w.st.setupTestStore, wakeLead)); left != 1 {
				t.Fatalf("queued heads while node offline at 15m = %d, want 1", left)
			}
			// Node reconnects at 16m30s with launcher still warming up until 17m15s.
			w.at(16*time.Minute + 30*time.Second)
			w.hub.mu.Lock()
			w.hub.sessions = append(w.hub.sessions, savedLead)
			w.hub.mu.Unlock()
			w.away.Store(false)
			w.at(17*time.Minute + 10*time.Second)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("delivered while launcher still warming up: %d", got)
			}
			w.hub.setFail(wakeLead, nil)
			w.at(18*time.Minute + 15*time.Second)
			n, times := countDeliveredContaining(w, wakeLead, "offline-then-unready-15m-done")
			if n != 1 {
				t.Fatalf("delivered %d time(s) at %v after reconnect+ready, want 1", n, times)
			}
			if times[0] > 18*time.Minute+15*time.Second {
				t.Fatalf("delivery time %v stretched too far past 15m + restart", times[0])
			}
			w.at(45 * time.Minute)
			if n, times := countDeliveredContaining(w, wakeLead, "offline-then-unready-15m-done"); n != 1 {
				t.Fatalf("duplicated after reconnect+ready: %d at %v", n, times)
			}
		})
	})

	t.Run("batched_done_hits_launcher_not_ready_and_hub_restart_delivers_promptly", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			stop := startRestartable(t, w)

			w.at(time.Minute)
			w.report(t, "worker", "done", "launcher-unready-15m-done")
			w.at(15*time.Minute + 50*time.Second)
			w.hub.setFail(wakeLead, launcherNotReady)

			// Batch matures at 16m into launcherNotReady, persists in queue, then manager also restarts.
			w.at(16*time.Minute + 25*time.Second)
			if left := len(savedQueueHeads(w.st.setupTestStore, wakeLead)); left != 1 {
				t.Fatalf("queued heads after launcherNotReady = %d, want 1", left)
			}
			stop()
			startRestartable(t, w)

			w.at(17*time.Minute + 10*time.Second)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("delivered while launcher still unready: %d", got)
			}
			if left := len(savedQueueHeads(w.st.setupTestStore, wakeLead)); left != 1 {
				t.Fatalf("queued heads lost after manager restart = %d, want 1", left)
			}

			// Launcher becomes ready at 17m15s -> delivers promptly without starting a new 15m wait.
			w.hub.setFail(wakeLead, nil)
			w.at(18*time.Minute + 15*time.Second)
			n, times := countDeliveredContaining(w, wakeLead, "launcher-unready-15m-done")
			if n != 1 {
				t.Fatalf("delivered %d time(s) at %v after recovery, want 1", n, times)
			}
			if times[0] > 18*time.Minute+15*time.Second {
				t.Fatalf("delivery time %v exceeded 15m + restart recovery budget", times[0])
			}
			w.at(45 * time.Minute)
			if n, times := countDeliveredContaining(w, wakeLead, "launcher-unready-15m-done"); n != 1 {
				t.Fatalf("duplicated after manager+node restart: %d at %v", n, times)
			}
		})
	})

	t.Run("node_restart_mid_window_keeps_15m_deadline_without_early_flush_or_extension", func(t *testing.T) {
		wakeBubble(t, "", func(t *testing.T, w *wakeWorld) {
			w.config["supervision_batch_minutes"] = 120
			initCleanBaseTask(w)
			w.run(t)

			w.at(time.Minute)
			w.report(t, "worker", "done", "mid-window-node-restart")

			// Node goes away and restarts mid-window (t=5m..6m) and recovers well before the 15m deadline.
			w.at(5 * time.Minute)
			w.away.Store(true)
			w.hub.setFail(wakeLead, rpc.ErrDropped)
			w.at(5*time.Minute + 30*time.Second)
			w.away.Store(false)
			w.hub.setFail(wakeLead, launcherNotReady)
			w.at(6 * time.Minute)
			w.hub.setFail(wakeLead, nil)

			// Must neither flush early on reconnect nor extend the 15m window past T1m+15m.
			w.at(15*time.Minute + 45*time.Second)
			if got := len(w.hub.deliveredTo(wakeLead)); got != 0 {
				t.Fatalf("mid-window node restart flushed waiting done early: %s", w.told(wakeLead))
			}
			w.at(16*time.Minute + 20*time.Second)
			if n, times := countDeliveredContaining(w, wakeLead, "mid-window-node-restart"); n != 1 {
				t.Fatalf("after mid-window node restart delivered %d time(s) at %v, want 1 at original 15m deadline", n, times)
			}
			w.at(45 * time.Minute)
			if n, times := countDeliveredContaining(w, wakeLead, "mid-window-node-restart"); n != 1 {
				t.Fatalf("duplicated after mid-window node restart: %d at %v", n, times)
			}
		})
	})
}
