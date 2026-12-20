//go:build !assistant_shard || assistant_todo

package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

type routeDecisionStore struct {
	*memStore
	todoStore
	mu        sync.Mutex
	decisions []db.TodoDecisionRow
}

func (st *routeDecisionStore) InsertTodoDecision(_ context.Context, row db.TodoDecisionRow) (bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.decisions = append(st.decisions, row)
	return true, nil
}

func (st *routeDecisionStore) ListTodoDecisions(_ context.Context, todoID string, _ bool) ([]db.TodoDecisionRow, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []db.TodoDecisionRow
	for _, row := range st.decisions {
		if row.TodoID == todoID {
			out = append(out, row)
		}
	}
	return out, nil
}

func attachDecisionStore(t *testing.T, s *Service) *routeDecisionStore {
	t.Helper()
	prev := s.settings(context.Background())
	st := &routeDecisionStore{memStore: &memStore{}}
	s.setStore(func() Store { return st })
	setSettings(t, s, func(v *Settings) { *v = prev })
	return st
}

func waitForSupervisorWakeContaining(t *testing.T, notices func() []string, start int, wants ...string) string {
	t.Helper()
	var matched string
	waitFor(t, "supervisor wake containing "+strings.Join(wants, " & "), func() bool {
		all := notices()
		for i := start; i < len(all); i++ {
			ok := true
			for _, w := range wants {
				if !strings.Contains(all[i], w) {
					ok = false
					break
				}
			}
			if ok {
				matched = all[i]
				return true
			}
		}
		return false
	})
	return matched
}

// newWritableLeaderService sets up a writable coding task (readonly=false, work_mode=execute)
// supervised by direction lead "lead1", backed by an in-memory decision store so every answer route
// (HTTP accept, asks answer text/option, Feishu reply, task_decided) runs end-to-end without skipping.
func newWritableLeaderService(t *testing.T) (*Service, *fakeHub, Todo, *routeDecisionStore) {
	t.Helper()
	s, f, todo := newLeaderService(t)
	s.superviseTimes = superviseTimings{gather: time.Millisecond, every: time.Millisecond, urgent: time.Millisecond}
	// Promote the leader task to writable execute mode so each non-readonly routing guard is tested in isolation.
	s.reports.mu.Lock()
	if s.reports.stages == nil {
		s.reports.stages = map[string]todoStage{}
	}
	s.reports.loaded = true
	stage := s.reports.stages[todo.ID]
	stage.Readonly = false
	s.reports.stages[todo.ID] = stage
	s.reports.mu.Unlock()
	if _, err := runJSON(t, s, "lead1", "task_scope", map[string]any{
		"todo_id": todo.ID, "change": "Switch task to writable execution", "why": "Owner approved code changes", "work_mode": assistantwire.WorkModeExecute,
	}); err != nil {
		t.Fatalf("task_scope execute: %v", err)
	}
	st := attachDecisionStore(t, s)
	return s, f, todoNow(s, todo.ID), st
}

func TestOutwardNeedsUserRoutesToSupervisorNotWorker(t *testing.T) {
	s, f, todo, _ := newWritableLeaderService(t)
	agentAtWork(f, todo)
	waitsForReview(t, s, f, todo.ID, "Found the root cause; awaiting owner decision on contacting external stakeholder.")

	reviewArgs, err := json.Marshal(map[string]any{
		"todo_id":         todo.ID,
		"verdict":         reviewNeedsUser,
		"why_owner":       whyVisible,
		"headline":        "Contact the external stakeholder as you?",
		"recommend":       "Message them as me",
		"cost_of_waiting": "Stakeholder stays unnotified.",
		"prior_decision":  fixturePriorDecision,
		"new_context":     fixtureNewContext,
		"options": []map[string]any{
			{"label": "Message them as me", "leads_to": "Send a direct message under the owner's identity"},
			{"label": "Do not message", "leads_to": "Keep findings internal and close out"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", reviewArgs); err != nil {
		t.Fatalf("task_review: %v", err)
	}
	agentAtWork(f, todo)
	sentBefore := len(sentToAgent(f))
	noticesBefore := len(f.noticesTo("lead1"))

	rec := answerAsk(s, todo.ID, map[string]string{"option": "Message them as me"})
	if rec.Code != http.StatusOK {
		t.Fatalf("accept status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
		t.Fatalf("outward needs_user answer was relayed directly to remote worker: %q", got)
	}
	waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("lead1") }, noticesBefore, "Message them as me", "visible_to_others")
	var reply acceptRouteReply
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Delivered != "none" {
		t.Fatalf("accept reply delivered = %q, want %q (%s)", reply.Delivered, "none", rec.Body.String())
	}
	gotAsk := askOf(s, todo.ID)
	if gotAsk == nil || gotAsk.TextDelivery != decisionTextRecorded {
		t.Fatalf("answered ask text_delivery = %+v, want %q", gotAsk, decisionTextRecorded)
	}
	// Idempotent replay via asks answer route returns delivered=none without re-relaying to the worker.
	replayBody, _ := json.Marshal(map[string]string{"option": "Message them as me"})
	replay := answerTodoAsk(s, todo.ID, askDecisionPrefix+gotAsk.AskedAt.Format(timeKeyLayout), string(replayBody))
	if replay.Code != http.StatusOK {
		t.Fatalf("replay status = %d, body = %s", replay.Code, replay.Body.String())
	}
	var answered assistantwire.TodoAskAnswered
	if err := json.Unmarshal(replay.Body.Bytes(), &answered); err != nil {
		t.Fatal(err)
	}
	if answered.Delivered != "none" {
		t.Fatalf("replay delivered = %q, want %q", answered.Delivered, "none")
	}
	if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
		t.Fatalf("replay relayed outward choice to worker: %q", got)
	}
}

func TestNeedsUserExplicitOptionRouteSuppressionAndAllowPair(t *testing.T) {
	t.Run("explicit route=supervisor intercepts internal priority option and wakes lead", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Two implementation paths available.")

		reviewArgs, _ := json.Marshal(map[string]any{
			"todo_id":         todo.ID,
			"verdict":         reviewNeedsUser,
			"why_owner":       whyPriority,
			"headline":        "Choose implementation path or escalate to lead?",
			"recommend":       "Continue local refactor",
			"cost_of_waiting": "Work pauses.",
			"prior_decision":  fixturePriorDecision,
			"new_context":     fixtureNewContext,
			"options": []map[string]any{
				{"label": "Continue local refactor", "leads_to": "Implement cache patch in local repo", "route": "agent"},
				{"label": "Escalate to direction lead", "leads_to": "Have lead coordinate cross-team rollout", "route": "supervisor"},
			},
		})
		if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", reviewArgs); err != nil {
			t.Fatalf("task_review: %v", err)
		}
		agentAtWork(f, todo)
		sentBefore := len(sentToAgent(f))
		noticesBefore := len(f.noticesTo("lead1"))

		rec := answerAsk(s, todo.ID, map[string]string{"option": "Escalate to direction lead"})
		if rec.Code != http.StatusOK {
			t.Fatalf("accept status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
			t.Fatalf("supervisor-routed option was sent to worker: %q", got)
		}
		waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("lead1") }, noticesBefore, "Escalate to direction lead", "route=supervisor")
	})

	t.Run("ordinary writable internal option still relays directly to worker", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Two implementation paths available.")

		reviewArgs, _ := json.Marshal(map[string]any{
			"todo_id":         todo.ID,
			"verdict":         reviewNeedsUser,
			"why_owner":       whyPriority,
			"headline":        "Choose implementation path or escalate to lead?",
			"recommend":       "Continue local refactor",
			"cost_of_waiting": "Work pauses.",
			"prior_decision":  fixturePriorDecision,
			"new_context":     fixtureNewContext,
			"options": []map[string]any{
				{"label": "Continue local refactor", "leads_to": "Implement cache patch in local repo", "route": "agent"},
				{"label": "Escalate to direction lead", "leads_to": "Have lead coordinate cross-team rollout", "route": "supervisor"},
			},
		})
		if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", reviewArgs); err != nil {
			t.Fatalf("task_review: %v", err)
		}
		agentAtWork(f, todo)
		sentBefore := len(sentToAgent(f))

		rec := answerAsk(s, todo.ID, map[string]string{"option": "Continue local refactor"})
		if rec.Code != http.StatusOK {
			t.Fatalf("accept status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 1 || !strings.Contains(got[0], "Continue local refactor") {
			t.Fatalf("ordinary internal option was not relayed to worker: %q", got)
		}
		var reply acceptRouteReply
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Delivered != "" {
			t.Fatalf("ordinary internal relay delivered = %q, want empty (normal agent delivery)", reply.Delivered)
		}
	})

	t.Run("free text reply on card with any route=supervisor option fails closed to supervisor", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Two implementation paths available.")

		reviewArgs, _ := json.Marshal(map[string]any{
			"todo_id":         todo.ID,
			"verdict":         reviewNeedsUser,
			"why_owner":       whyPriority,
			"headline":        "Choose implementation path or escalate to lead?",
			"recommend":       "Continue local refactor",
			"cost_of_waiting": "Work pauses.",
			"prior_decision":  fixturePriorDecision,
			"new_context":     fixtureNewContext,
			"options": []map[string]any{
				{"label": "Continue local refactor", "leads_to": "Implement cache patch in local repo"},
				{"label": "Escalate to direction lead", "leads_to": "Have lead coordinate cross-team rollout", "route": "supervisor"},
			},
		})
		if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", reviewArgs); err != nil {
			t.Fatalf("task_review: %v", err)
		}
		a := askOf(s, todo.ID)
		agentAtWork(f, todo)
		sentBefore := len(sentToAgent(f))
		noticesBefore := len(f.noticesTo("lead1"))

		raw, _ := json.Marshal(map[string]string{"text": "Handle this carefully with the external group"})
		rec := answerTodoAsk(s, todo.ID, askDecisionPrefix+a.AskedAt.Format(timeKeyLayout), string(raw))
		if rec.Code != http.StatusOK {
			t.Fatalf("asks answer status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
			t.Fatalf("free text reply on card with supervisor option leaked to worker: %q", got)
		}
		waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("lead1") }, noticesBefore, "route=supervisor")
	})

	t.Run("ordinary internal free text reply on writable task still relays to worker", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Two implementation paths available.")
		reviewArgs := rolloutDecision()
		reviewArgs["todo_id"] = todo.ID
		rawReview, _ := json.Marshal(reviewArgs)
		if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", rawReview); err != nil {
			t.Fatalf("task_review: %v", err)
		}
		a := askOf(s, todo.ID)
		agentAtWork(f, todo)
		sentBefore := len(sentToAgent(f))

		raw, _ := json.Marshal(map[string]string{"text": "Run the unit tests locally first, then proceed"})
		rec := answerTodoAsk(s, todo.ID, askDecisionPrefix+a.AskedAt.Format(timeKeyLayout), string(raw))
		if rec.Code != http.StatusOK {
			t.Fatalf("asks answer status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 1 || !strings.Contains(got[0], "Run the unit tests locally first") {
			t.Fatalf("ordinary internal free text reply was not relayed to worker: %q", got)
		}
	})
}

func TestNeedsUserIrreversibleAndReadOnlyAndLegacyFailClosedToSupervisor(t *testing.T) {
	t.Run("irreversible recommendation routes to supervisor and updates card truthfully", func(t *testing.T) {
		s, f, todo := newSupervisedService(t)
		s.superviseTimes = superviseTimings{gather: time.Millisecond, every: time.Millisecond, urgent: time.Millisecond}
		waitsForReview(t, s, f, todo.ID, "Ready to drop legacy production table.")
		if _, err := reviewErr(s, todo.ID, dropTableDecision()); err != nil {
			t.Fatal(err)
		}
		agentAtWork(f, todo)
		sentBefore := len(sentToAgent(f))
		noticesBefore := len(f.notices())

		rec := answerAsk(s, todo.ID, map[string]string{})
		if rec.Code != http.StatusOK {
			t.Fatalf("accept recommendation status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
			t.Fatalf("irreversible recommendation was relayed directly to worker: %q", got)
		}
		waitForSupervisorWakeContaining(t, f.notices, noticesBefore, "irreversible")
		lang := s.botLang(context.Background())
		if note := acceptedNote(lang, askOf(s, todo.ID)); note != i18n.T(lang, "assistant-reports.decision_chosen_for_supervisor", i18n.Args{"option": "删掉旧表"}) &&
			note != i18n.T(lang, "assistant-reports.verdict_taken_supervisor") {
			t.Fatalf("unexpected acceptedNote for supervisor-routed irreversible choice: %q", note)
		}
	})

	t.Run("read-only live worker on writable task blocks direct relay and wakes supervisor", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Investigation finished; ready for owner decision.")
		reviewArgs := rolloutDecision()
		reviewArgs["todo_id"] = todo.ID
		rawReview, _ := json.Marshal(reviewArgs)
		if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", rawReview); err != nil {
			t.Fatalf("task_review: %v", err)
		}
		// Put the bound worker session into plan (read-only) mode.
		ag := todo.Agents[0]
		f.setSessions(ag.MachineID, proto.Session{
			MachineID:      ag.MachineID,
			SessionID:      ag.SessionID,
			Status:         proto.StatusIdle,
			PermissionMode: "plan",
			Cwd:            "/code/app",
		})
		sentBefore := len(sentToAgent(f))
		noticesBefore := len(f.noticesTo("lead1"))

		rec := answerAsk(s, todo.ID, map[string]string{"option": "先灰度 10%"})
		if rec.Code != http.StatusOK {
			t.Fatalf("accept status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
			t.Fatalf("decision answer was relayed to read-only plan-mode worker: %q", got)
		}
		waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("lead1") }, noticesBefore, "worker is read-only")
	})

	t.Run("read-only dispatched task intercepts decision, preserves grants_execute, and wakes lead", func(t *testing.T) {
		s, f, todo := newLeaderService(t) // dispatches with readonly=true
		st := attachDecisionStore(t, s)
		s.superviseTimes = superviseTimings{gather: time.Millisecond, every: time.Millisecond, urgent: time.Millisecond}
		waitsForReview(t, s, f, todo.ID, "Read-only research completed.")
		reviewArgs, _ := json.Marshal(map[string]any{
			"todo_id":         todo.ID,
			"verdict":         reviewNeedsUser,
			"why_owner":       whyPriority,
			"headline":        "Upgrade this read-only investigation to writable execution?",
			"recommend":       "Authorize writable fix",
			"cost_of_waiting": "Fix stays deferred.",
			"prior_decision":  fixturePriorDecision,
			"new_context":     fixtureNewContext,
			"options": []map[string]any{
				{"label": "Authorize writable fix", "leads_to": "Continue with a writable coding worker", "grants_execute": true},
				{"label": "Keep read-only", "leads_to": "Stay in investigation mode"},
			},
		})
		if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", reviewArgs); err != nil {
			t.Fatalf("task_review: %v", err)
		}
		// Remove live worker sessions to also prove resumeForOwnerAnswer is not triggered on a read-only task.
		f.setSessions("box")
		sentBefore := len(sentToAgent(f))
		noticesBefore := len(f.noticesTo("lead1"))

		rec := answerAsk(s, todo.ID, map[string]string{"option": "Authorize writable fix"})
		if rec.Code != http.StatusOK {
			t.Fatalf("accept status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
			t.Fatalf("read-only task decision was relayed to worker: %q", got)
		}
		waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("lead1") }, noticesBefore, "Authorize writable fix", "read-only/non-execute task")
		rows, err := st.ListTodoDecisions(context.Background(), todo.ID, true)
		if err != nil || len(rows) != 1 || rows[0].Choice != "Authorize writable fix" {
			t.Fatalf("recorded decisions = (%+v, %v), want Authorize writable fix recorded", rows, err)
		}
	})

	t.Run("legacy ask with empty why_owner on writable task fails closed to supervisor", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Legacy card waiting.")
		if _, _, err := s.updateSupervision(context.Background(), todo.ID, func(v *Supervision) bool {
			v.State = reviewNeedsUser
			return true
		}); err != nil {
			t.Fatal(err)
		}
		s.askConclusion(context.Background(), todoNow(s, todo.ID), conclusionInput{
			Outcome:   outcomeDecide,
			Reason:    "Proceed with legacy change?",
			Recommend: "Proceed",
			Reviewer:  "lead1",
			Decision: reviewDecision{
				WhyOwner:  "",
				Reason:    "Proceed with legacy change?",
				Recommend: "Proceed",
				Options: []DecisionOption{
					{Label: "Proceed", LeadsTo: "Continue"},
					{Label: "Stop", LeadsTo: "Hold"},
				},
			},
		})
		agentAtWork(f, todo)
		sentBefore := len(sentToAgent(f))
		noticesBefore := len(f.noticesTo("lead1"))

		rec := answerAsk(s, todo.ID, map[string]string{"option": "Proceed"})
		if rec.Code != http.StatusOK {
			t.Fatalf("accept status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
			t.Fatalf("legacy ask without why_owner was relayed directly to worker: %q", got)
		}
		waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("lead1") }, noticesBefore, "legacy or unspecified why_owner")
	})

	t.Run("misclassified priority ask with send-as-me option on writable task fails closed to supervisor", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Prepared options.")
		reviewArgs, _ := json.Marshal(map[string]any{
			"todo_id":         todo.ID,
			"verdict":         reviewNeedsUser,
			"why_owner":       whyPriority,
			"headline":        "How should we follow up on the incident?",
			"recommend":       "以我名义私聊对方确认",
			"cost_of_waiting": "Follow-up delayed.",
			"prior_decision":  fixturePriorDecision,
			"new_context":     fixtureNewContext,
			"options": []map[string]any{
				{"label": "以我名义私聊对方确认", "leads_to": "发飞书私聊给对方确认原因"},
				{"label": "仅本地补单测", "leads_to": "只改本地测试代码"},
			},
		})
		if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", reviewArgs); err != nil {
			t.Fatalf("task_review: %v", err)
		}
		agentAtWork(f, todo)
		sentBefore := len(sentToAgent(f))
		noticesBefore := len(f.noticesTo("lead1"))

		rec := answerAsk(s, todo.ID, map[string]string{"option": "以我名义私聊对方确认"})
		if rec.Code != http.StatusOK {
			t.Fatalf("accept status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
			t.Fatalf("misclassified outward send-as-me option reached worker: %q", got)
		}
		waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("lead1") }, noticesBefore, "outward send or external permission action")
	})
}

func TestNeedsUserFeishuTextReplyAndTaskDecidedAndValidation(t *testing.T) {
	t.Run("Feishu card free-text reply to visible_to_others routes to supervisor not worker", func(t *testing.T) {
		needsLarkLayer(t)
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Ready for outward confirmation.")
		reviewArgs, _ := json.Marshal(map[string]any{
			"todo_id":         todo.ID,
			"verdict":         reviewNeedsUser,
			"why_owner":       whyVisible,
			"headline":        "Send update to external channel as you?",
			"recommend":       "Send update",
			"cost_of_waiting": "Channel stays outdated.",
			"prior_decision":  fixturePriorDecision,
			"new_context":     fixtureNewContext,
			"options": []map[string]any{
				{"label": "Send update", "leads_to": "Post message to external group"},
				{"label": "Skip", "leads_to": "Do not post"},
			},
		})
		if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", reviewArgs); err != nil {
			t.Fatalf("task_review: %v", err)
		}
		s.accept.mu.Lock()
		a := s.accept.asks[todo.ID]
		a.MessageID = "om_outward_card_1"
		a.Messages = []string{"om_outward_card_1"}
		s.saveAcceptLocked(context.Background())
		s.accept.mu.Unlock()

		agentAtWork(f, todo)
		sentBefore := len(sentToAgent(f))
		noticesBefore := len(f.noticesTo("lead1"))

		handled := s.acceptReply(context.Background(), "om_reply_1", "Please send a softer version as me", false, "om_outward_card_1")
		if !handled {
			t.Fatal("acceptReply did not handle reply to outward decision card")
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
			t.Fatalf("Feishu text reply to outward card bypassed routing and reached worker: %q", got)
		}
		waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("lead1") }, noticesBefore, "Please send a softer version as me", "visible_to_others")
		gotAsk := askOf(s, todo.ID)
		if gotAsk == nil || gotAsk.AcceptedAt.IsZero() || gotAsk.TextDelivery != decisionTextRecorded {
			t.Fatalf("ask after Feishu text reply = %+v, want recorded_for_supervisor", gotAsk)
		}
	})

	t.Run("task_decided tool reports supervisor routing truthfully for visible_to_others", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Ready for outward confirmation.")
		reviewArgs, _ := json.Marshal(map[string]any{
			"todo_id":         todo.ID,
			"verdict":         reviewNeedsUser,
			"why_owner":       whyVisible,
			"headline":        "Reply to external contact?",
			"recommend":       "Reply now",
			"cost_of_waiting": "Contact waits.",
			"prior_decision":  fixturePriorDecision,
			"new_context":     fixtureNewContext,
			"options": []map[string]any{
				{"label": "Reply now", "leads_to": "Send external reply as owner"},
				{"label": "Wait", "leads_to": "Hold reply"},
			},
		})
		if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", reviewArgs); err != nil {
			t.Fatalf("task_review: %v", err)
		}
		agentAtWork(f, todo)
		sentBefore := len(sentToAgent(f))

		decidedArgs, _ := json.Marshal(map[string]any{
			"todo_id":    todo.ID,
			"option":     "Reply now",
			"said":       "Reply now",
			"told_agent": false,
		})
		out, err := s.runTool(context.Background(), "server", "lead1", "task_decided", decidedArgs)
		if err != nil {
			t.Fatalf("task_decided: %v", err)
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
			t.Fatalf("task_decided relayed visible_to_others choice to worker: %q", got)
		}
		if !strings.Contains(out, "routed to the task's supervisor") {
			t.Fatalf("task_decided output did not report supervisor routing: %q", out)
		}
	})

	t.Run("task_review rejects contradictory route=agent declarations at creation time", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Ready for decision.")

		badCalls := []struct {
			name string
			args map[string]any
			want string
		}{
			{
				name: "invalid enum",
				args: map[string]any{
					"todo_id": todo.ID, "verdict": reviewNeedsUser, "why_owner": whyPriority,
					"headline": "Pick?", "recommend": "A", "cost_of_waiting": "Delay.",
					"prior_decision": fixturePriorDecision, "new_context": fixtureNewContext,
					"options": []map[string]any{
						{"label": "A", "leads_to": "Do A", "route": "worker"},
						{"label": "B", "leads_to": "Do B"},
					},
				},
				want: `must be "supervisor" or "agent"`,
			},
			{
				name: "visible_to_others with route=agent",
				args: map[string]any{
					"todo_id": todo.ID, "verdict": reviewNeedsUser, "why_owner": whyVisible,
					"headline": "Post?", "recommend": "Post", "cost_of_waiting": "Delay.",
					"prior_decision": fixturePriorDecision, "new_context": fixtureNewContext,
					"options": []map[string]any{
						{"label": "Post", "leads_to": "Post externally", "route": "agent"},
						{"label": "Skip", "leads_to": "Skip"},
					},
				},
				want: `forbidden when why_owner="visible_to_others"`,
			},
			{
				name: "reversible=false with route=agent",
				args: map[string]any{
					"todo_id": todo.ID, "verdict": reviewNeedsUser, "why_owner": whyPriority,
					"headline": "Apply?", "recommend": "Apply", "cost_of_waiting": "Delay.",
					"deadline": "2h", "reversible": false,
					"prior_decision": fixturePriorDecision, "new_context": fixtureNewContext,
					"options": []map[string]any{
						{"label": "Apply", "leads_to": "Apply change", "route": "agent"},
						{"label": "Hold", "leads_to": "Hold"},
					},
				},
				want: "reversible=false",
			},
		}
		for _, tc := range badCalls {
			raw, _ := json.Marshal(tc.args)
			if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", raw); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s: err = %v, want substring %q", tc.name, err, tc.want)
			}
		}

		// Also reject route=agent on a read-only dispatched task.
		roS, roF, roTodo := newLeaderService(t)
		waitsForReview(t, roS, roF, roTodo.ID, "Read-only investigation ready.")
		roRaw, _ := json.Marshal(map[string]any{
			"todo_id": roTodo.ID, "verdict": reviewNeedsUser, "why_owner": whyPriority,
			"headline": "Next step?", "recommend": "Edit", "cost_of_waiting": "Delay.",
			"prior_decision": fixturePriorDecision, "new_context": fixtureNewContext,
			"options": []map[string]any{
				{"label": "Edit", "leads_to": "Apply edit", "route": "agent"},
				{"label": "Keep", "leads_to": "Keep reading"},
			},
		})
		if _, err := roS.runTool(context.Background(), "server", "lead1", "task_review", roRaw); err == nil || !strings.Contains(err.Error(), "read-only task") {
			t.Fatalf("read-only task with route=agent: err = %v, want read-only task refusal", err)
		}
	})
}

func TestNeedsUserRoutingHardeningRegressions(t *testing.T) {
	t.Run("stopped writable worker still resumes on ordinary internal choice", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Two implementation paths available.")
		reviewArgs := rolloutDecision()
		reviewArgs["todo_id"] = todo.ID
		rawReview, _ := json.Marshal(reviewArgs)
		if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", rawReview); err != nil {
			t.Fatalf("task_review: %v", err)
		}
		ag := todo.Agents[0]
		f.setSessions(ag.MachineID, stoppedBoxAgent(ag.SessionID))
		resumingNode(f)
		startsBefore := len(startCalls(f))

		rec := answerAsk(s, todo.ID, map[string]string{"option": "先灰度 10%"})
		if rec.Code != http.StatusOK {
			t.Fatalf("accept status = %d, body = %s", rec.Code, rec.Body.String())
		}
		resumes := startCalls(f)[startsBefore:]
		if len(resumes) != 1 || resumes[0]["resume_session_id"] != ag.SessionID {
			t.Fatalf("stopped writable worker did not resume %s: %v", ag.SessionID, resumes)
		}
		if prompt, _ := resumes[0]["prompt"].(string); !strings.Contains(prompt, "先灰度 10%") {
			t.Fatalf("resumed prompt = %q, want decision choice", prompt)
		}
	})

	t.Run("released read-only plan worker cannot be resumed for owner answer", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Two implementation paths available.")
		reviewArgs := rolloutDecision()
		reviewArgs["todo_id"] = todo.ID
		rawReview, _ := json.Marshal(reviewArgs)
		if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", rawReview); err != nil {
			t.Fatalf("task_review: %v", err)
		}
		ag := todo.Agents[0]
		now := time.Now().UTC()
		s.todos.mu.Lock()
		s.todos.todos[todo.ID].Agents[0].ReleasedAt = &now
		s.todos.mu.Unlock()
		f.setSessions(ag.MachineID, proto.Session{
			MachineID:      ag.MachineID,
			SessionID:      ag.SessionID,
			Status:         proto.StatusOffline,
			PermissionMode: "plan",
			ReadOnlyReason: "stopped",
			Cwd:            "/code/app",
			Capabilities:   &proto.SessionCapabilities{Read: true, Send: false, Terminal: true, StopCause: proto.StopIdle},
		})
		resumingNode(f)
		startsBefore := len(startCalls(f))
		sentBefore := len(sentToAgent(f))
		noticesBefore := len(f.noticesTo("lead1"))

		rec := answerAsk(s, todo.ID, map[string]string{"option": "先灰度 10%"})
		if rec.Code != http.StatusOK {
			t.Fatalf("accept status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := len(startCalls(f)) - startsBefore; got != 0 {
			t.Fatalf("released read-only plan worker was resumed: %d start calls", got)
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
			t.Fatalf("released read-only plan worker received decision: %q", got)
		}
		waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("lead1") }, noticesBefore, "worker is read-only")
	})

	t.Run("free text reply on card with attests_delivery or misclassified outward option fails closed", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			options []map[string]any
			rec     string
			want    string
		}{
			{
				name: "attests_delivery card",
				options: []map[string]any{
					{"label": "Confirm delivered", "leads_to": "Record owner delivery attestation", "attests_delivery": true},
					{"label": "Not yet", "leads_to": "Keep waiting"},
				},
				rec:  "Confirm delivered",
				want: "delivery attestation",
			},
			{
				name: "misclassified outward card",
				options: []map[string]any{
					{"label": "以我名义私聊对方确认", "leads_to": "发飞书私聊给对方"},
					{"label": "仅本地补单测", "leads_to": "只改本地代码"},
				},
				rec:  "以我名义私聊对方确认",
				want: "outward send or external permission action",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, f, todo, _ := newWritableLeaderService(t)
				waitsForReview(t, s, f, todo.ID, "Ready for decision.")
				reviewArgs, _ := json.Marshal(map[string]any{
					"todo_id":         todo.ID,
					"verdict":         reviewNeedsUser,
					"why_owner":       whyPriority,
					"headline":        "How should we proceed?",
					"recommend":       tc.rec,
					"cost_of_waiting": "Stays paused.",
					"prior_decision":  fixturePriorDecision,
					"new_context":     fixtureNewContext,
					"options":         tc.options,
				})
				if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", reviewArgs); err != nil {
					t.Fatalf("task_review: %v", err)
				}
				a := askOf(s, todo.ID)
				agentAtWork(f, todo)
				sentBefore := len(sentToAgent(f))
				noticesBefore := len(f.noticesTo("lead1"))

				raw, _ := json.Marshal(map[string]string{"text": "Go ahead with the first option"})
				rec := answerTodoAsk(s, todo.ID, askDecisionPrefix+a.AskedAt.Format(timeKeyLayout), string(raw))
				if rec.Code != http.StatusOK {
					t.Fatalf("asks answer status = %d, body = %s", rec.Code, rec.Body.String())
				}
				if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
					t.Fatalf("%s: free text bypassed routing and reached worker: %q", tc.name, got)
				}
				waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("lead1") }, noticesBefore, tc.want)
			})
		}
	})

	t.Run("explicit reversible=false without deadline routes to supervisor", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Ready for decision.")
		reviewArgs, _ := json.Marshal(map[string]any{
			"todo_id":         todo.ID,
			"verdict":         reviewNeedsUser,
			"why_owner":       whyPriority,
			"reversible":      false,
			"headline":        "Proceed with permanent cleanup?",
			"recommend":       "Clean now",
			"cost_of_waiting": "Old artifacts remain.",
			"prior_decision":  fixturePriorDecision,
			"new_context":     fixtureNewContext,
			"options": []map[string]any{
				{"label": "Clean now", "leads_to": "Delete old state permanently"},
				{"label": "Keep", "leads_to": "Retain old state"},
			},
		})
		if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", reviewArgs); err != nil {
			t.Fatalf("task_review: %v", err)
		}
		agentAtWork(f, todo)
		sentBefore := len(sentToAgent(f))
		noticesBefore := len(f.noticesTo("lead1"))

		rec := answerAsk(s, todo.ID, map[string]string{"option": "Clean now"})
		if rec.Code != http.StatusOK {
			t.Fatalf("accept status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
			t.Fatalf("explicit reversible=false without deadline reached worker: %q", got)
		}
		waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("lead1") }, noticesBefore, "irreversible")
	})

	t.Run("Feishu OK reply to outward card reports supervisor handoff truthfully", func(t *testing.T) {
		needsLarkLayer(t)
		s, f, todo, _, notes := conclusionService(t, false)
		s.superviseTimes = superviseTimings{gather: time.Millisecond, every: time.Millisecond, urgent: time.Millisecond}
		waitsForReview(t, s, f, todo.ID, "Ready for outward confirmation.")
		reviewTask(t, s, todo.ID, map[string]any{
			"verdict":         reviewNeedsUser,
			"why_owner":       whyVisible,
			"reason":          "Send status update externally?",
			"recommend":       "Send update",
			"cost_of_waiting": "Stakeholder waits.",
			"options": []map[string]string{
				{"label": "Send update", "leads_to": "Post update externally"},
				{"label": "Skip", "leads_to": "Do not post"},
			},
		})
		a := askOf(s, todo.ID)
		sentBefore := len(sentToAgent(f))
		if !s.acceptReply(context.Background(), "om_ok_outward", "OK", false, a.MessageID) {
			t.Fatal("OK reply to outward card was not handled")
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
			t.Fatalf("Feishu OK reply relayed outward choice to worker: %q", got)
		}
		lang := s.botLang(context.Background())
		wantNote := i18n.T(lang, "assistant-reports.decision_chosen_for_supervisor", i18n.Args{"option": "Send update"})
		if got := notes(); len(got) == 0 || got[len(got)-1] != wantNote {
			t.Fatalf("Feishu OK reply note = %q, want %q", got, wantNote)
		}
	})

	t.Run("unledgered todo with Reviewer still wakes supervisor on supervisor-routed decision", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		s.todos.mu.Lock()
		s.todos.todos[todo.ID].Supervision = nil
		s.todos.mu.Unlock()
		a := &acceptAsk{
			AskedAt:    time.Now().UTC(),
			Conclusion: true,
			Outcome:    outcomeDecide,
			Reviewer:   "lead1",
			WhyOwner:   whyVisible,
			Reason:     "Message external contact?",
			Recommend:  "Message now",
		}
		noticesBefore := len(f.noticesTo("lead1"))
		s.signalSupervisorDecision(context.Background(), todoNow(s, todo.ID), a, "Message now", "visible_to_others")
		waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("lead1") }, noticesBefore, "Message now", "visible_to_others")
	})

	t.Run("agent-supervised todo without parent conversation falls back to Main instead of coding task_leader", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		setSettings(t, s, func(v *Settings) { v.Main = "conv1" })
		s.todos.mu.Lock()
		td := s.todos.todos[todo.ID]
		td.Origin = ""
		td.Supervision.Supervisor = leaderRef("box", "leader_agent_1")
		s.todos.mu.Unlock()
		a := &acceptAsk{
			AskedAt:    time.Now().UTC(),
			Conclusion: true,
			Outcome:    outcomeDecide,
			WhyOwner:   whyVisible,
			Reason:     "Message external contact?",
			Recommend:  "Message now",
		}
		sentBefore := len(sentToAgent(f))
		noticesBefore := len(f.noticesTo("conv1"))
		s.signalSupervisorDecision(context.Background(), todoNow(s, todo.ID), a, "Message now", "visible_to_others")
		waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("conv1") }, noticesBefore, "Message now", "visible_to_others")
		if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
			t.Fatalf("agent-supervised outward decision leaked to coding leader/worker agent: %q", got)
		}
	})

	t.Run("multi-agent stopped writable predecessor does not bypass active plan-mode successor guard", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Two implementation paths available.")
		reviewArgs := rolloutDecision()
		reviewArgs["todo_id"] = todo.ID
		rawReview, _ := json.Marshal(reviewArgs)
		if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", rawReview); err != nil {
			t.Fatalf("task_review: %v", err)
		}
		ag1 := todo.Agents[0]
		succID := "succ_plan_01"
		s.todos.mu.Lock()
		s.todos.todos[todo.ID].Agents = append(s.todos.todos[todo.ID].Agents, TodoAgent{
			MachineID: ag1.MachineID, SessionID: succID, Title: "Successor", Cwd: "/code/app", Agent: "claude", LinkedAt: time.Now().UTC(),
		})
		s.todos.mu.Unlock()
		stoppedPred := stoppedBoxAgent(ag1.SessionID)
		stoppedPred.State = proto.StateNeedsYou // higher pickTaskAgent priority than active idle successor
		activePlanSucc := proto.Session{
			MachineID:      ag1.MachineID,
			SessionID:      succID,
			Status:         proto.StatusIdle,
			State:          proto.StateIdle,
			PermissionMode: "plan",
			Cwd:            "/code/app",
			Capabilities:   &proto.SessionCapabilities{Read: true, Send: true, Terminal: true},
		}
		f.setSessions(ag1.MachineID, stoppedPred, activePlanSucc)
		sentBefore := len(sentToAgent(f))
		noticesBefore := len(f.noticesTo("lead1"))

		rec := answerAsk(s, todo.ID, map[string]string{"option": "先灰度 10%"})
		if rec.Code != http.StatusOK {
			t.Fatalf("accept status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 0 {
			t.Fatalf("stopped predecessor bypassed plan-mode successor guard and sent: %q", got)
		}
		waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("lead1") }, noticesBefore, "worker is read-only")
	})

	t.Run("multi-agent stopped plan-mode predecessor does not false-block active writable successor", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		waitsForReview(t, s, f, todo.ID, "Two implementation paths available.")
		reviewArgs := rolloutDecision()
		reviewArgs["todo_id"] = todo.ID
		rawReview, _ := json.Marshal(reviewArgs)
		if _, err := s.runTool(context.Background(), "server", "lead1", "task_review", rawReview); err != nil {
			t.Fatalf("task_review: %v", err)
		}
		ag1 := todo.Agents[0]
		succID := "succ_write_01"
		s.todos.mu.Lock()
		s.todos.todos[todo.ID].Agents = append(s.todos.todos[todo.ID].Agents, TodoAgent{
			MachineID: ag1.MachineID, SessionID: succID, Title: "Successor", Cwd: "/code/app", Agent: "claude", LinkedAt: time.Now().UTC(),
		})
		s.todos.mu.Unlock()
		stoppedPlanPred := stoppedBoxAgent(ag1.SessionID)
		stoppedPlanPred.State = proto.StateNeedsYou
		stoppedPlanPred.PermissionMode = "plan"
		activeWritableSucc := proto.Session{
			MachineID:    ag1.MachineID,
			SessionID:    succID,
			Status:       proto.StatusIdle,
			State:        proto.StateIdle,
			Cwd:          "/code/app",
			Capabilities: &proto.SessionCapabilities{Read: true, Send: true, Terminal: true},
		}
		f.setSessions(ag1.MachineID, stoppedPlanPred, activeWritableSucc)
		sentBefore := len(sentToAgent(f))

		rec := answerAsk(s, todo.ID, map[string]string{"option": "先灰度 10%"})
		if rec.Code != http.StatusOK {
			t.Fatalf("accept status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := sentToAgent(f)[sentBefore:]; len(got) != 1 || !strings.Contains(got[0], "先灰度 10%") {
			t.Fatalf("active writable successor was blocked by stopped plan predecessor: %q", got)
		}
	})

	t.Run("unledgered legacy ask without Reviewer still wakes origin or Main supervisor", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		s.todos.mu.Lock()
		s.todos.todos[todo.ID].Supervision = nil
		s.todos.mu.Unlock()
		a := &acceptAsk{
			AskedAt:    time.Now().UTC(),
			Conclusion: true,
			Outcome:    outcomeDecide,
			Reviewer:   "",
			WhyOwner:   "",
			Reason:     "Legacy decision?",
			Recommend:  "Proceed",
		}
		noticesBefore := len(f.noticesTo("lead1"))
		s.signalSupervisorDecision(context.Background(), todoNow(s, todo.ID), a, "Proceed", "legacy_unspecified_why_owner")
		waitForSupervisorWakeContaining(t, func() []string { return f.noticesTo("lead1") }, noticesBefore, "Proceed", "legacy or unspecified why_owner")
	})

	t.Run("non-decision verification feedback resume is not blocked by decision read-only guard", func(t *testing.T) {
		s, f, todo, _ := newWritableLeaderService(t)
		ag := todo.Agents[0]
		planStopped := proto.Session{
			MachineID:      ag.MachineID,
			SessionID:      ag.SessionID,
			Status:         proto.StatusOffline,
			PermissionMode: "plan",
			ReadOnlyReason: "stopped",
			Cwd:            "/code/app",
			Capabilities:   &proto.SessionCapabilities{Read: true, Send: false, Terminal: true, StopCause: proto.StopIdle},
		}
		f.setSessions(ag.MachineID, planStopped)
		resumingNode(f)
		// Non-decision context (carries ownerAnswerContext, NOT taskDecisionSend) mirrors routeVerificationFeedback
		// and non-decision acceptReply: must not trigger errOwnerAnswerReadOnlyCandidate / errOwnerAnswerPolicyBlocked.
		nonDecisionCtx := withOwnerDecisionAnswer(context.Background())
		_, _, err := s.resumeForOwnerAnswer(nonDecisionCtx, todoNow(s, todo.ID), planStopped, "Please fix the spacing", nil, &ownerDecisionAnswer{})
		if reason, blocked := decisionRelaySupervisorReason(err); blocked {
			t.Fatalf("non-decision resume was blocked by decision guard (%s): %v", reason, err)
		}
		// Symmetric check: the exact same candidate WITH taskDecisionSend MUST be blocked by errOwnerAnswerReadOnlyCandidate.
		decisionCtx := withTaskDecisionSend(withOwnerDecisionAnswer(context.Background()), time.Now().UTC())
		_, _, decErr := s.resumeForOwnerAnswer(decisionCtx, todoNow(s, todo.ID), planStopped, "Proceed", nil, &ownerDecisionAnswer{})
		if reason, blocked := decisionRelaySupervisorReason(decErr); !blocked || reason != "readonly_agent" {
			t.Fatalf("decision resume of plan-mode candidate = (%q, %v, %v), want readonly_agent block", reason, blocked, decErr)
		}
	})
}
