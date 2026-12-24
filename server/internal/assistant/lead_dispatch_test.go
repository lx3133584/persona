//go:build !assistant_shard || assistant_conversation

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// A supervisor's identity does not override an isolated track's privacy boundary.
func TestSupervisorSensitiveHandoffStillChecksPrivacyBoundary(t *testing.T) {
	ctx := context.Background()
	s, f, _ := infoUseService(t)
	f.setHello(func(h *Hello) {
		h.Assistant.MachineID, h.Assistant.Machines = "qa-machine", []string{"qa-machine"}
	})
	setSettings(t, s, func(v *Settings) {
		v.Main, v.Leaders, v.MachineID = "qa-main-chat", []string{"qa-health-1"}, "qa-machine"
	})
	f.setSessions("qa-machine", proto.Session{SessionID: "qa-health-1", MachineID: "qa-machine", Assistant: true, Space: SpaceHealth},
		proto.Session{SessionID: "qa-main-chat", MachineID: "qa-machine", Assistant: true})
	if !s.selfPolicy(ctx, "qa-health-1").ConfirmOutbound {
		t.Fatal("the fixture did not install the isolated track policy")
	}
	answerOutboundIn(t, s, "qa-health-1", "agent_send", "summary", "", false)
	ok, _, err := s.confirmOutbound(ctx, "qa-machine", "qa-health-1", "agent_send", "qa: placeholder health data", "summary", nil)
	if err != nil || ok {
		t.Fatalf("isolated track bypassed owner boundary: %v %v", ok, err)
	}
}

// A direction lead's plan starts at once: no card, no push.
func TestLeadPlanStartsAtOnce(t *testing.T) {
	s, f := newQuietService(t)
	ctx := context.Background()
	setSettings(t, s, func(v *Settings) { v.Leaders = []string{"lead1"} })
	f.known["lead1"] = true
	f.setItems(proto.Item{Role: "user", Kind: proto.KindText, Text: "Proceed"})
	res, err := s.toolTaskPlan(ctx, "lead1", planArgs(false))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res, "without asking") {
		t.Fatalf("the lead's plan waits on a card: %s", res)
	}
	waitFor(t, "the lead's task to start", func() bool { return len(onlyTodo(s).Agents) == 1 })
	if got := f.pushed(); len(got) != 0 {
		t.Fatalf("the lead's plan was pushed: %+v", got)
	}
}

func TestLeadPlanAfterPrerequisiteReceiptSaysQueuedWithTitle(t *testing.T) {
	s, f := newQuietService(t)
	ctx := context.Background()
	setSettings(t, s, func(v *Settings) { v.Leaders = []string{"lead1"} })
	f.mu.Lock()
	f.known["lead1"] = true
	f.mu.Unlock()
	f.setItems(proto.Item{Role: "user", Kind: proto.KindText, Text: "Proceed"})
	dep, err := s.createTodo(ctx, "Publish API contract", "first piece", "lead1", "")
	if err != nil {
		t.Fatal(err)
	}
	raw := planArgsWithOverrides(t, map[string]any{
		"title": "Generate client from the published contract", "after": []string{dep.ID}, "user_requested": true,
	})
	res, err := s.toolTaskPlanFrom(ctx, "server", "lead1", raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"queued: waiting for", `"Publish API contract" (` + dep.ID + ")", "no Agent start was initiated"} {
		if !strings.Contains(res, want) {
			t.Errorf("receipt misses %q:\n%s", want, res)
		}
	}
	if strings.Contains(res, "automatic start initiated") || strings.Contains(res, "(dispatching)") {
		t.Fatalf("queued task claimed an initiated start:\n%s", res)
	}
	if got := len(f.started()); got != 0 {
		t.Fatalf("node starts = %d, want 0", got)
	}
}

func TestLongPrerequisiteQueueNoticeUsesOneEpisodeKey(t *testing.T) {
	s, _, todo := newSupervisedService(t)
	now := time.Now().UTC()
	task := PlanTask{Title: "Downstream", TodoID: todo.ID, Queue: &TaskQueue{
		Key: blockerWaitQueueKey, QueuedAt: now.Add(-16 * time.Minute), Blockers: []string{"dep_1"},
	}}
	plan := &TaskPlan{ID: "plan_wait"}
	s.noticeLongPrerequisiteQueue(t.Context(), plan, task, now)
	s.noticeLongPrerequisiteQueue(t.Context(), plan, task, now.Add(time.Minute))
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	var keys []string
	for _, signal := range b.pending {
		if signal.Todo == todo.ID && signal.Kind == sigAdmissionWait {
			keys = append(keys, signal.Key)
			if !strings.Contains(signal.Detail, "queued: waiting for") || !strings.Contains(signal.Detail, "dep_1") {
				t.Fatalf("notice detail = %q", signal.Detail)
			}
		}
	}
	if len(keys) != 1 || !strings.HasPrefix(keys[0], "prerequisite-wait:plan_wait@") {
		t.Fatalf("queue notices = %v, want one stable episode key", keys)
	}
}

func setupScheduledTurn(f *fakeHub, s *Service, machine, session, sourceKind string, noteActiveRound bool) {
	now := time.Now().UTC()
	src := &proto.MessageSource{Kind: sourceKind, ConversationID: session, Title: "Scheduled check-in"}
	item := proto.Item{
		Seq:  1,
		Role: "user",
		Kind: proto.KindText,
		Text: prompts.MessageSourceText("Check pending work and dispatch tasks", src),
		TS:   now,
	}
	f.answerNode(DeviceSessionItems, func(string, json.RawMessage) (any, error) {
		return map[string]any{"items": []proto.Item{item}, "has_more": false}, nil
	})
	if noteActiveRound {
		s.schedule().NoteRound(machine, session, "fu_checkin", "", now)
	}
}

// A round the hub started has no message of the owner's: its plan starts at once all the same, in a lead, the main
// conversation or an ordinary one, and user_requested is cleared on it, also after a hub restart when only the
// transcript identifies the scheduled turn.
func TestSupervisorPlanStartsAtOnceInScheduledFollowup(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, session, source string
		round, requested      bool
	}{
		{"lead follow-up", "lead1", proto.SourceFollowup, true, false},
		{"lead follow-up that claims a request", "lead1", proto.SourceFollowup, true, true},
		{"lead follow-up after a restart", "lead1", proto.SourceFollowup, false, false},
		{"lead patrol", "lead1", proto.SourcePatrol, true, false},
		{"main conversation", "conv1", proto.SourceFollowup, true, false},
		{"ordinary conversation", "side1", proto.SourceFollowup, true, false},
		{"ordinary conversation that claims a request", "side1", proto.SourceFollowup, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := newQuietServiceOn(t, &profileTaskStore{memStore: &memStore{}, plans: map[string]db.TaskPlanRow{}})
			s.mainPlansWait = false
			setSettings(t, s, func(v *Settings) { v.Leaders = []string{"lead1"} })
			f.mu.Lock()
			f.known[tc.session] = true
			f.mu.Unlock()
			setupScheduledTurn(f, s, "server", tc.session, tc.source, tc.round)
			if !s.schedule().InScheduledTurn(ctx, "server", tc.session) {
				t.Fatalf("expected %s to be recognized as inScheduledTurn", tc.session)
			}
			res, err := s.toolTaskPlanFrom(ctx, "server", tc.session, planArgsWithOverrides(t, map[string]any{"user_requested": tc.requested}))
			if err != nil || !strings.Contains(res, "without asking") {
				t.Fatalf("expected automatic start, got: %s %v", res, err)
			}
			if saved, err := s.loadPlan(ctx, planIDPattern.FindString(res)); err != nil || saved.Tasks[0].UserRequested {
				t.Fatalf("a scheduled turn must clear user_requested on the saved plan: %+v %v", saved, err)
			}
			waitFor(t, "the task to start", func() bool { return len(onlyTodo(s).Agents) == 1 })
			if got := f.pushed(); len(got) != 0 {
				t.Fatalf("auto-started plan should not push: %+v", got)
			}
		})
	}
}

// Guardrails remain intact during a supervisor's scheduled follow-up round: a health-track lead still waits for the
// owner's Start, while read-only launcher refusals and unavailable machines or launchers are refused before creating a
// plan.
func TestSupervisorFollowupPlanPreservesGuardrails(t *testing.T) {
	ctx := context.Background()

	t.Run("health track leader still waits for Start", func(t *testing.T) {
		s, f := newQuietService(t)
		setSettings(t, s, func(v *Settings) { v.Leaders = []string{"lead-health"} })
		f.setSessions("server",
			proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
			proto.Session{SessionID: "lead-health", MachineID: "server", Assistant: true, Space: SpaceHealth, Status: proto.StatusIdle},
		)
		f.mu.Lock()
		f.known["lead-health"] = true
		f.mu.Unlock()
		setupScheduledTurn(f, s, "server", "lead-health", proto.SourceFollowup, true)

		res, err := s.toolTaskPlanFrom(ctx, "server", "lead-health", planArgsWithOverrides(t, nil))
		if err != nil {
			t.Fatalf("health leader followup task_plan: %v", err)
		}
		if strings.Contains(res, "without asking") || !strings.Contains(res, "needs the user's Start") {
			t.Fatalf("health leader followup must wait for Start, got: %s", res)
		}
		s.todos.mu.RLock()
		started := len(s.todos.todos)
		s.todos.mu.RUnlock()
		if started != 0 {
			t.Fatalf("health leader started %d task(s) without Start", started)
		}
	})

	t.Run("readonly unsupported launcher refused", func(t *testing.T) {
		s, f := newQuietService(t)
		setSettings(t, s, func(v *Settings) { v.Leaders = []string{"lead1"} })
		f.mu.Lock()
		f.known["lead1"] = true
		f.launcherList = []proto.Launcher{{Name: "pi", Agent: "pi"}}
		f.mu.Unlock()
		setupScheduledTurn(f, s, "server", "lead1", proto.SourceFollowup, true)

		args := planArgsWithOverrides(t, map[string]any{
			"readonly":   true,
			"launcher":   "pi",
			"permission": "",
			"goal":       "inspect repository",
		})
		_, err := s.toolTaskPlanFrom(ctx, "server", "lead1", args)
		var re *rpc.Error
		if !errors.As(err, &re) || re.Code != "readonly_unsupported" {
			t.Fatalf("expected readonly_unsupported refusal, got: %v", err)
		}
		s.todos.mu.RLock()
		started := len(s.todos.todos)
		s.todos.mu.RUnlock()
		if started != 0 {
			t.Fatalf("refused readonly plan started %d task(s)", started)
		}
	})

	t.Run("unavailable machine and launcher refused", func(t *testing.T) {
		s, f := newQuietService(t)
		setSettings(t, s, func(v *Settings) { v.Leaders = []string{"lead1"} })
		f.mu.Lock()
		f.known["lead1"] = true
		f.launcherList = []proto.Launcher{{Name: "claude", Agent: "claude"}}
		f.mu.Unlock()
		setupScheduledTurn(f, s, "server", "lead1", proto.SourceFollowup, true)

		if _, err := s.toolTaskPlanFrom(ctx, "server", "lead1", planArgsWithOverrides(t, map[string]any{"machine": "missing-box"})); err == nil || !strings.Contains(err.Error(), "unknown machine") {
			t.Fatalf("expected unknown machine error, got: %v", err)
		}
		if _, err := s.toolTaskPlanFrom(ctx, "server", "lead1", planArgsWithOverrides(t, map[string]any{"launcher": "missing-launcher"})); err == nil {
			t.Fatal("expected unavailable launcher error, got nil")
		}
		s.todos.mu.RLock()
		started := len(s.todos.todos)
		s.todos.mu.RUnlock()
		if started != 0 {
			t.Fatalf("refused plans started %d task(s)", started)
		}
	})
}
