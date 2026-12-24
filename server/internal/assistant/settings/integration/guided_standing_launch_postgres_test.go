package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/relaypriority"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func reportReadonlyDone(t *testing.T, s *assistant.Service, database *db.DB, todoID, machine, session string) {
	t.Helper()
	if !pollGuidedUntil(5*time.Second, func() bool {
		agents, err := database.ListAllTodoAgents(t.Context())
		if err != nil {
			return false
		}
		for _, a := range agents {
			if a.TodoID == todoID && a.MachineID == machine && a.SessionID == session {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("timed out waiting for agent %s/%s to link to todo %s", machine, session, todoID)
	}
	raw, err := json.Marshal(map[string]any{
		"session_id": session,
		"name":       "report_to_supervisor",
		"args":       json.RawMessage(`{"kind":"done","text":"Both samples have the same checksum.","findings":[]}`),
		"assistant":  false,
	})
	if err != nil {
		t.Fatal(err)
	}
	out, handled, err := s.NodeRequest(t.Context(), machine, "mcp.call", raw)
	if err != nil || !handled {
		t.Fatalf("NodeRequest mcp.call(report_to_supervisor): handled=%v err=%v", handled, err)
	}
	if res, ok := out.(proto.ToolResult); !ok || res.IsError {
		t.Fatalf("report_to_supervisor failed: %+v", out)
	}
}

func pollGuidedUntil(timeout time.Duration, cond func() bool) bool {
	tick := time.NewTicker(15 * time.Millisecond)
	defer tick.Stop()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		<-tick.C
	}
}

func waitForStart(t *testing.T, hub *guidedPgHub, want int) {
	t.Helper()
	if !pollGuidedUntil(5*time.Second, func() bool { return len(hub.starts()) >= want }) {
		t.Fatalf("timed out waiting for %d start(s), got %d (%+v)", want, len(hub.starts()), hub.starts())
	}
}

// waitForStartedAgentsLinked waits until every launched session recorded on hub has finished linking
// to its to-do in PostgreSQL (and at least want agents are linked), replacing fixed post-start sleeps.
func waitForStartedAgentsLinked(t *testing.T, database *db.DB, hub *guidedPgHub, want int) {
	t.Helper()
	waitForStart(t, hub, want)
	if !pollGuidedUntil(5*time.Second, func() bool {
		starts := hub.starts()
		if len(starts) < want {
			return false
		}
		agents, err := database.ListAllTodoAgents(t.Context())
		if err != nil {
			return false
		}
		linked := make(map[[2]string]bool, len(agents))
		for _, a := range agents {
			linked[[2]string{a.MachineID, a.SessionID}] = true
		}
		for _, st := range starts {
			if !linked[[2]string{st.Machine, st.Session}] {
				return false
			}
		}
		return true
	}) {
		t.Fatalf("timed out waiting for %d started agent(s) to link in Postgres (starts=%+v)", want, hub.starts())
	}
}

// Item A: an inline retry after a definite refusal (e.g. CodeStartGoalUnsupported) is a new launch attempt: it
// rebuilds the prompt from the standing authorizations in force then, so one revoked meanwhile is not handed over.
func TestGuidedInlineRetryRechecksRevocationAndRebuildsPromptPostgres(t *testing.T) {
	st, _ := openGuidedPgStore(t)
	hub := newGuidedPgHub()
	hub.gitStatus = func(machine, cwd string) (proto.RepositoryIdentity, error) {
		return proto.RepositoryIdentity{
			Version: 1, PathResolved: true, IsRepo: true,
			Cwd: cwd, Root: cwd, CommonDir: cwd + "/.git",
		}, nil
	}
	gA := assistant.StandingAuthorization{
		ID: "sa_a", MachineID: "box", Directory: "/code/app",
		Actions: []string{"merge"}, Conditions: []string{}, Quote: "Merge app", Source: "Main", Reversible: true,
	}
	gB := assistant.StandingAuthorization{
		ID: "sa_b", MachineID: "box", Directory: "/code/other",
		Actions: []string{"merge"}, Conditions: []string{}, Quote: "Merge other", Source: "Main", Reversible: true,
	}
	seedStandingRow(t, st, 1, gA, gB)
	s := newGuidedPgService(t, st, hub)
	if w := deleteStandingHTTP(t, s, gB.ID); w.Code != http.StatusOK {
		t.Fatalf("DELETE sa_b = %d %s", w.Code, w.Body)
	}

	var attempts atomic.Int32
	var deletedOnFirst atomic.Bool
	hub.onSessionStart = func(machine string, params json.RawMessage) (json.RawMessage, error, bool) {
		if attempts.Add(1) == 1 {
			if w := deleteStandingHTTP(t, s, gA.ID); w.Code != http.StatusOK {
				t.Errorf("DELETE sa_a during inline refusal = %d %s", w.Code, w.Body)
			} else {
				deletedOnFirst.Store(true)
			}
			return nil, &rpc.Error{Code: proto.CodeStartGoalUnsupported, Message: "goal unsupported"}, true
		}
		return nil, nil, false
	}

	res, text := callTaskPlan(t, s, "chat-1", map[string]any{
		"title": "Fix app with codex", "prompt": "Fix the bug", "machine": "box", "cwd": "/code/app",
		"launcher": "codex", "done_when": []string{"checks pass"},
	})
	if res.IsError {
		t.Fatalf("task_plan error: %s", text)
	}

	waitForStart(t, hub, 1)
	if !deletedOnFirst.Load() {
		t.Fatalf("first start attempt did not run or DELETE sa_a failed (attempts=%d)", attempts.Load())
	}
	if got := hub.prompts(); len(got) != 1 || strings.Contains(got[0], "sa_a") {
		t.Fatalf("the retried start carried the revoked sa_a: %+v", got)
	}
}

// Item D: a message another of the user's conversations sent is not the user's own request: work planned on it starts
// without user_requested, and a settings change on it still asks.
func TestGuidedConversationRelayStartsWithoutTheRequestPostgres(t *testing.T) {
	t.Run("conversation_relay_starts_and_settings_ask", func(t *testing.T) {
		st, database := openGuidedPgStore(t)
		hub := newGuidedPgHub()
		hub.itemsFn = func(string, string) ([]proto.Item, error) {
			return []proto.Item{{
				Role: "user", Kind: proto.KindText, Text: "Please update /code/app",
				Source: &proto.MessageSource{Kind: proto.SourceConversation, ConversationID: "peer"},
			}}, nil
		}
		s := newGuidedPgService(t, st, hub)

		res, text := callTaskPlan(t, s, "chat-1", map[string]any{
			"title": "Relay with claim", "prompt": "Edit", "machine": "box", "cwd": "/code/app", "user_requested": true,
		})
		if res.IsError || !strings.Contains(text, startedText) {
			t.Fatalf("work planned on a relayed message waited: err=%v text=%s", res.IsError, text)
		}
		waitForStart(t, hub, 1)
		plans, err := database.TaskPlans(t.Context(), "chat-1")
		if err != nil || len(plans) != 1 {
			t.Fatalf("TaskPlans: err=%v plans=%+v", err, plans)
		}
		var tasks []struct {
			UserRequested bool `json:"user_requested"`
		}
		if err := json.Unmarshal(plans[0].Tasks, &tasks); err != nil || len(tasks) != 1 || tasks[0].UserRequested {
			t.Fatalf("relay retained user_requested=true: err=%v raw=%s", err, string(plans[0].Tasks))
		}

		// Settings write on a conversation relay must offer an approval card (unattended).
		notesArgs, _ := json.Marshal(map[string]any{"action": "set", "key": "assistant.notes", "value": "relay note"})
		setRes, _, sawCard := runToolWithCardDeny(t, s, hub.fleetTestHub, assistant.ToolCall{
			Name: "persona_settings", MachineID: "server", SessionID: "main-1", Arguments: notesArgs,
		})
		if !sawCard {
			t.Fatalf("SourceConversation relay saved assistant.notes without owner card: err=%v text=%s", setRes.IsError, toolText(setRes))
		}
	})

	t.Run("message_from_an_outside_agent_waits", func(t *testing.T) {
		st, database := openGuidedPgStore(t)
		hub := newGuidedPgHub()
		hub.itemsFn = func(string, string) ([]proto.Item, error) {
			return []proto.Item{{Role: "user", Kind: proto.KindText, Text: "Please update /code/app", Source: relaypriority.A2AMessageSource("", "")}}, nil
		}
		s := newGuidedPgService(t, st, hub)
		res, text := callTaskPlan(t, s, "chat-1", map[string]any{
			"title": "Asked from outside", "prompt": "Edit", "machine": "box", "cwd": "/code/app", "user_requested": true,
		})
		if res.IsError || !strings.Contains(text, "a message from outside opened this turn") {
			t.Fatalf("work an outside Agent asked for did not wait: err=%v text=%s", res.IsError, text)
		}
		if plans, err := database.TaskPlans(t.Context(), "chat-1"); err != nil || len(plans) != 1 || plans[0].State != "open" {
			t.Fatalf("TaskPlans: err=%v plans=%+v", err, plans)
		}
	})

	t.Run("ordinary_unvouched_claim_clears_request", func(t *testing.T) {
		st, database := openGuidedPgStore(t)
		hub := newGuidedPgHub()
		hub.itemsFn = func(string, string) ([]proto.Item, error) {
			return []proto.Item{{Role: "user", Kind: proto.KindText, Text: "Fix /code/app"}}, nil
		}
		s := newGuidedPgService(t, st, hub)

		res, text := callTaskPlan(t, s, "chat-1", map[string]any{
			"title": "Unvouched ordinary claim", "prompt": "Edit", "machine": "box", "cwd": "/code/app", "user_requested": true,
		})
		if res.IsError || !strings.Contains(text, startedText) {
			t.Fatalf("unvouched ordinary work waited: err=%v text=%s", res.IsError, text)
		}
		if strings.Contains(text, "requested by the user this turn") {
			t.Fatalf("unvouched text used unverified user_requested shortcut: %s", text)
		}
		waitForStart(t, hub, 1)
		plans, err := database.TaskPlans(t.Context(), "chat-1")
		if err != nil || len(plans) != 1 {
			t.Fatalf("TaskPlans: err=%v plans=%+v", err, plans)
		}
		var tasks []struct {
			UserRequested          bool `json:"user_requested"`
			OwnerRequestedVerified bool `json:"owner_requested_verified"`
		}
		if err := json.Unmarshal(plans[0].Tasks, &tasks); err != nil || len(tasks) != 1 {
			t.Fatalf("unmarshal tasks: err=%v raw=%s", err, string(plans[0].Tasks))
		}
		if tasks[0].UserRequested || tasks[0].OwnerRequestedVerified {
			t.Fatalf("unvouched turn retained user_requested/verified: %+v", tasks[0])
		}
	})
}

func TestGuidedOwnerResultExplicitHumanGatesHoldOnUnknownProvenancePostgres(t *testing.T) {
	for _, verdict := range []string{"user_check", "needs_user"} {
		t.Run(verdict, func(t *testing.T) {
			st, database := openGuidedPgStore(t)
			hub := newGuidedPgHub()
			// Unknown provenance at dispatch time -> clears unverified UserRequested and defaults audience to autonomous.
			hub.itemsFn = func(string, string) ([]proto.Item, error) { return nil, errors.New("offline") }
			s := newGuidedPgService(t, st, hub)

			res, text := callTaskPlan(t, s, "chat-1", map[string]any{
				"title": "Compare two samples", "prompt": "Compare checksums", "machine": "box", "cwd": "/code/app",
				"readonly": true, "permission": "plan", "goal": "Compare samples", "user_requested": true,
			})
			if res.IsError {
				t.Fatalf("readonly task_plan failed: %s", text)
			}
			waitForStart(t, hub, 1)
			todos, err := database.ListTodos(t.Context())
			if err != nil || len(todos) != 1 {
				t.Fatalf("ListTodos: err=%v todos=%+v", err, todos)
			}
			todoID := todos[0].ID
			if todos[0].Audience != "" {
				t.Fatalf("owner-facing read-only task downgraded to audience=%q", todos[0].Audience)
			}
			plans, err := database.TaskPlans(t.Context(), "chat-1")
			if err != nil || len(plans) != 1 {
				t.Fatalf("TaskPlans: err=%v plans=%+v", err, plans)
			}
			var savedTasks []struct {
				UserRequested          bool `json:"user_requested"`
				OwnerRequestedVerified bool `json:"owner_requested_verified"`
				OwnerDelivery          bool `json:"owner_delivery"`
			}
			if err := json.Unmarshal(plans[0].Tasks, &savedTasks); err != nil || len(savedTasks) != 1 || savedTasks[0].UserRequested || savedTasks[0].OwnerRequestedVerified || !savedTasks[0].OwnerDelivery {
				t.Fatalf("unexpected dispatch/delivery fields on unknown-turn task: err=%v tasks=%+v", err, savedTasks)
			}

			// Establish explicit human gate (either user_check or needs_user).
			checks := []map[string]any{{"criterion": "checks pass", "met": true, "evidence": "Both checksums match"}}
			var reviewFields map[string]any
			if verdict == "user_check" {
				reportReadonlyDone(t, s, database, todoID, "box", hub.starts()[0].Session)
				reviewFields = map[string]any{
					"todo_id": todoID, "verdict": "accepted", "user_check": true,
					"checks": checks, "note": "Both samples have the same checksum.",
				}
			} else {
				reviewFields = map[string]any{
					"todo_id": todoID, "verdict": "needs_user",
					"prior_decision": "none", "new_context": "new comparison result",
					"why_owner": "priority", "reason": "Keep or compare again?", "recommend": "Keep",
					"options":         []map[string]any{{"label": "Keep", "leads_to": "Finish"}, {"label": "Compare again", "leads_to": "Check next"}},
					"cost_of_waiting": "Stays open.",
				}
			}
			raw1, _ := json.Marshal(reviewFields)
			r1 := s.Tool(t.Context(), assistant.ToolCall{Name: "task_review", MachineID: "server", SessionID: "main-1", Arguments: raw1})
			if r1.IsError {
				t.Fatalf("first task_review (%s) failed: %s", verdict, toolText(r1))
			}

			// Second bare acceptance without owner answer MUST be refused!
			raw2, _ := json.Marshal(map[string]any{"todo_id": todoID, "verdict": "accepted", "checks": checks})
			r2 := s.Tool(t.Context(), assistant.ToolCall{Name: "task_review", MachineID: "server", SessionID: "main-1", Arguments: raw2})
			if !r2.IsError || !strings.Contains(toolText(r2), "bare accepted refused") {
				t.Fatalf("second bare acceptance closed explicit %s gate on unknown-turn task: err=%v text=%s", verdict, r2.IsError, toolText(r2))
			}
			row, err := database.GetTodo(t.Context(), todoID)
			if err != nil || row == nil || row.DoneAt != nil {
				t.Fatalf("explicit %s gate was closed: err=%v row=%+v", verdict, err, row)
			}
		})
	}
}

// Separate owner regrant path ("Always" rule suggestion): granting via rule-suggestions/{id}/always
// must run verified regrant reconciliation so the prior revocation for box:/code/app is cleared.
func TestGuidedRuleGrantAlwaysClearsRevocationPostgres(t *testing.T) {
	st, database := openGuidedPgStore(t)
	hub := newGuidedPgHub()
	hub.gitStatus = func(machine, cwd string) (proto.RepositoryIdentity, error) {
		return proto.RepositoryIdentity{
			Version: 1, PathResolved: true, IsRepo: true,
			Cwd: cwd, Root: cwd, CommonDir: cwd + "/.git",
		}, nil
	}
	g := assistant.StandingAuthorization{
		ID: "sa_rule_rev", MachineID: "box", Directory: "/code/app",
		Actions: []string{"merge"}, Conditions: []string{}, Quote: "Merge app", Source: "Main", Reversible: true,
	}
	seedStandingRow(t, st, 1, g)
	s := newGuidedPgService(t, st, hub)
	if w := deleteStandingHTTP(t, s, g.ID); w.Code != http.StatusOK {
		t.Fatalf("DELETE sa_rule_rev = %d %s", w.Code, w.Body)
	}

	// Seed a to-do with 3 manual merge approvals on box:/code/app so rule suggestions offer Always.
	now := time.Now().UTC()
	if err := database.CreateTodo(t.Context(), db.TodoRow{
		ID: "todo_rule_1", Title: "Ship app", Origin: "chat-1", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.LinkTodoAgent(t.Context(), "todo_rule_1", "box", "agent-1", "Ship app", "/code/app", "claude", "", now); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		at := now.Add(-time.Duration(10-i) * time.Hour)
		decID := fmt.Sprintf("dec_rule_%d", i)
		if _, err := database.InsertTodoDecision(t.Context(), db.TodoDecisionRow{
			ID: decID, TodoID: "todo_rule_1", Question: "The PR is green. What next?",
			Choice: "Merge", Source: db.DecisionManual, CreatedAt: at,
		}); err != nil {
			t.Fatal(err)
		}
		if err := database.AddWorkEvent(t.Context(), db.WorkEvent{
			At: at, Kind: "owner_decided",
			Detail: map[string]any{"todo": "todo_rule_1", "decision": decID, "why_owner": "priority"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Compute the rule suggestion ID for standing_authorization box:/code/app/merge and invoke Always over HTTP.
	sum := sha256.Sum256([]byte("standing_authorization\x00box\x00/code/app\x00merge"))
	sugID := "rs_" + hex.EncodeToString(sum[:8])
	alwaysReq := httptest.NewRequest(http.MethodPost, "/api/v1/assistant/rule-suggestions/"+sugID+"/always", nil)
	alwaysW := httptest.NewRecorder()
	s.ServeHTTP(alwaysW, alwaysReq)
	if alwaysW.Code != http.StatusOK {
		t.Fatalf("POST rule-suggestions/%s/always = %d %s", sugID, alwaysW.Code, alwaysW.Body)
	}

	var saved assistant.StandingAuthorizations
	if _, err := st.Store.Setting(t.Context(), "assistant.standing_authorizations", &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Authorizations) != 1 || len(saved.RevokedScopes) != 0 {
		t.Fatalf("Always rule grant left stale revocation: active=%d revoked=%d (%+v)", len(saved.Authorizations), len(saved.RevokedScopes), saved)
	}
	res, text := callTaskPlan(t, s, "chat-1", map[string]any{
		"title": "Work after Always regrant", "prompt": "Edit", "machine": "box", "cwd": "/code/app",
	})
	if res.IsError || !strings.Contains(text, startedText) {
		t.Fatalf("work in the regranted scope waited: err=%v text=%s", res.IsError, text)
	}
	waitForStart(t, hub, 1)
	if got := hub.prompts(); len(got) != 1 || !strings.Contains(got[0], saved.Authorizations[0].ID) {
		t.Fatalf("launched prompt omitted Always-regranted standing authorization %s: %+v", saved.Authorizations[0].ID, got)
	}
}

// Item 2: Explicit human gates (user_check and needs_user) on a read-only task started from a
// conversation relay or followup turn must reject a second bare acceptance without an owner answer.
func TestGuidedOwnerResultExplicitHumanGatesHoldOnRelayAndFollowupPostgres(t *testing.T) {
	sources := []struct {
		name string
		src  *proto.MessageSource
	}{
		{"conversation_relay", &proto.MessageSource{Kind: proto.SourceConversation, ConversationID: "peer"}},
		{"followup", &proto.MessageSource{Kind: proto.SourceFollowup, Title: "Follow-up"}},
	}
	for _, sc := range sources {
		for _, verdict := range []string{"user_check", "needs_user"} {
			t.Run(sc.name+"/"+verdict, func(t *testing.T) {
				st, database := openGuidedPgStore(t)
				hub := newGuidedPgHub()
				hub.itemsFn = func(string, string) ([]proto.Item, error) {
					return []proto.Item{{Role: "user", Kind: proto.KindText, Text: "Follow up", Source: sc.src}}, nil
				}
				s := newGuidedPgService(t, st, hub)

				res, text := callTaskPlan(t, s, "chat-1", map[string]any{
					"title": "Compare two samples", "prompt": "Compare checksums", "machine": "box", "cwd": "/code/app",
					"readonly": true, "permission": "plan", "goal": "Compare samples", "user_requested": true,
				})
				if res.IsError {
					t.Fatalf("readonly task_plan failed: %s", text)
				}
				waitForStart(t, hub, 1)
				todos, err := database.ListTodos(t.Context())
				if err != nil || len(todos) != 1 || todos[0].Audience != "" {
					t.Fatalf("ListTodos: err=%v todos=%+v", err, todos)
				}
				todoID := todos[0].ID
				checks := []map[string]any{{"criterion": "checks pass", "met": true, "evidence": "Both checksums match"}}
				var reviewFields map[string]any
				if verdict == "user_check" {
					reportReadonlyDone(t, s, database, todoID, "box", hub.starts()[0].Session)
					reviewFields = map[string]any{"todo_id": todoID, "verdict": "accepted", "user_check": true, "checks": checks, "note": "Both checksums match."}
				} else {
					reviewFields = map[string]any{
						"todo_id": todoID, "verdict": "needs_user", "prior_decision": "none", "new_context": "comparison ready",
						"why_owner": "priority", "reason": "Keep or compare again?", "recommend": "Keep",
						"options":         []map[string]any{{"label": "Keep", "leads_to": "Finish"}, {"label": "Compare again", "leads_to": "Check next"}},
						"cost_of_waiting": "Stays open.",
					}
				}
				raw1, _ := json.Marshal(reviewFields)
				if r1 := s.Tool(t.Context(), assistant.ToolCall{Name: "task_review", MachineID: "server", SessionID: "main-1", Arguments: raw1}); r1.IsError {
					t.Fatalf("first task_review failed: %s", toolText(r1))
				}
				raw2, _ := json.Marshal(map[string]any{"todo_id": todoID, "verdict": "accepted", "checks": checks})
				r2 := s.Tool(t.Context(), assistant.ToolCall{Name: "task_review", MachineID: "server", SessionID: "main-1", Arguments: raw2})
				if !r2.IsError || !strings.Contains(toolText(r2), "bare accepted refused") {
					t.Fatalf("bare accept closed %s on %s: err=%v text=%s", verdict, sc.name, r2.IsError, toolText(r2))
				}
				if row, err := database.GetTodo(t.Context(), todoID); err != nil || row == nil || row.DoneAt != nil {
					t.Fatalf("explicit %s gate closed: err=%v row=%+v", verdict, err, row)
				}
			})
		}
	}
}

// Item 4 (B1 + B2): a plan slot whose to-do changed refuses the launch, and a standing authorization revoked while the
// prompt was being built is caught by the launch claim: the prompt is built again without it.
func TestGuidedStaleClaimAndPromptFreezeBeforeClaimPostgres(t *testing.T) {
	t.Run("stale_slot_todo_mismatch_refused", func(t *testing.T) {
		st, database := openGuidedPgStore(t)
		hub := newGuidedPgHub()
		hub.gitStatus = func(machine, cwd string) (proto.RepositoryIdentity, error) {
			return proto.RepositoryIdentity{Version: 1, PathResolved: true, IsRepo: true, Cwd: cwd, Root: cwd, CommonDir: cwd + "/.git"}, nil
		}
		s := newGuidedPgService(t, st, hub)

		var attempts atomic.Int32
		hub.onSessionStart = func(machine string, params json.RawMessage) (json.RawMessage, error, bool) {
			if attempts.Add(1) == 1 {
				plans, err := database.TaskPlans(t.Context(), "chat-1")
				if err == nil && len(plans) == 1 {
					var tasks []map[string]any
					if json.Unmarshal(plans[0].Tasks, &tasks) == nil && len(tasks) == 1 {
						tasks[0]["todo_id"] = "todo_mutated_concurrently"
						delete(tasks[0], "launch_claim_id")
						rawTasks, _ := json.Marshal(tasks)
						_, _ = database.UpdateTaskPlan(t.Context(), plans[0].ID, "started", "started", rawTasks, time.Now().UTC())
					}
				}
				return nil, &rpc.Error{Code: proto.CodeStartGoalUnsupported, Message: "goal unsupported"}, true
			}
			return nil, nil, false
		}

		res, text := callTaskPlan(t, s, "chat-1", map[string]any{
			"title": "Stale slot test", "prompt": "Fix", "machine": "box", "cwd": "/code/app",
			"launcher": "codex", "done_when": []string{"checks pass"},
		})
		if res.IsError {
			t.Fatalf("task_plan error: %s", text)
		}
		if !pollGuidedUntil(5*time.Second, func() bool {
			todos, err := database.ListTodos(t.Context())
			return err == nil && len(todos) == 1 && (todos[0].StartError != "" || len(hub.starts()) > 0)
		}) {
			t.Fatal("timed out waiting for stale claim refusal")
		}
		if len(hub.starts()) != 0 {
			t.Fatalf("stale slot claim mismatch still launched node: %+v", hub.starts())
		}
	})

	t.Run("delete_during_prompt_grant_lookup_rebuilds_the_prompt", func(t *testing.T) {
		st, _ := openGuidedPgStore(t)
		hub := newGuidedPgHub()
		hub.worktreeStatusFn = func(machine, cwd string) (proto.WorktreeStatus, error) {
			return proto.WorktreeStatus{Path: cwd, Branch: "main"}, nil
		}
		hub.workspaceResFn = func(machine, p string) (proto.Workspace, error) {
			return proto.Workspace{ID: p, Cwd: p, Available: true}, nil
		}
		var wtCreated atomic.Bool
		hub.worktreeCreateFn = func(machine string, params json.RawMessage) (proto.WorktreeCreateResult, error) {
			wtCreated.Store(true)
			return proto.WorktreeCreateResult{Path: "/engine/actual-checkout", Branch: "feat/freeze"}, nil
		}
		gRepo := assistant.StandingAuthorization{
			ID: "sa_engine_freeze", MachineID: "box", Directory: "/engine/repo",
			Actions: []string{"merge"}, Conditions: []string{}, Quote: "Merge engine repo", Source: "Main", Reversible: true,
		}
		seedStandingRow(t, st, 1, gRepo)
		s := newGuidedPgService(t, st, hub)

		var inHook atomic.Bool
		var deletedDuringPrompt atomic.Bool
		hub.gitStatus = func(machine, cwd string) (proto.RepositoryIdentity, error) {
			if cwd == "/engine/actual-checkout" && wtCreated.Load() && !deletedDuringPrompt.Load() && inHook.CompareAndSwap(false, true) {
				defer inHook.Store(false)
				// Trigger DELETE during prompt grant matching (before DB launch claim commits).
				if w := deleteStandingHTTP(t, s, gRepo.ID); w.Code == http.StatusOK {
					deletedDuringPrompt.Store(true)
				}
			}
			if cwd == "/engine/repo" || cwd == "/engine/actual-checkout" {
				return proto.RepositoryIdentity{Version: 1, PathResolved: true, IsRepo: true, Cwd: cwd, Root: cwd, CommonDir: "/engine/repo/.git"}, nil
			}
			return proto.RepositoryIdentity{Version: 1, PathResolved: true, IsRepo: true, Cwd: cwd, Root: cwd, CommonDir: cwd + "/.git"}, nil
		}

		res, text := callTaskPlan(t, s, "chat-1", map[string]any{
			"title": "Prompt freeze race", "prompt": "Edit", "machine": "box", "cwd": "/code/app",
			"workspace": map[string]any{"new": map[string]any{"branch": "feat/freeze"}},
		})
		if res.IsError {
			t.Fatalf("task_plan error: %s", text)
		}
		waitForStart(t, hub, 1)
		if !deletedDuringPrompt.Load() {
			t.Fatal("DELETE did not run during prompt grant lookup")
		}
		if got := hub.prompts(); len(got) != 1 || strings.Contains(got[0], gRepo.ID) {
			t.Fatalf("launched with the grant revoked while its prompt was built: %+v", got)
		}
	})
}

type writeBackHookStore struct {
	*guidedPgStore
	mu             sync.Mutex
	unversionedCnt atomic.Int32
	versionedCnt   atomic.Int32
	onVersioned    func(ctx context.Context, id, from, to string, tasks json.RawMessage, at, previous time.Time) (bool, error, bool)
}

func (w *writeBackHookStore) UpdateTaskPlan(ctx context.Context, id, from, to string, tasks json.RawMessage, at time.Time) (bool, error) {
	if from == "open" && to == "open" {
		w.unversionedCnt.Add(1)
	}
	return w.guidedPgStore.UpdateTaskPlan(ctx, id, from, to, tasks, at)
}

func (w *writeBackHookStore) UpdateTaskPlanIfUnchanged(ctx context.Context, id, from, to string, tasks json.RawMessage, at, previous time.Time) (bool, error) {
	if from == "open" && to == "open" {
		w.versionedCnt.Add(1)
		w.mu.Lock()
		fn := w.onVersioned
		w.mu.Unlock()
		if fn != nil {
			if moved, err, handled := fn(ctx, id, from, to, tasks, at, previous); handled {
				return moved, err
			}
		}
	}
	return w.guidedPgStore.UpdateTaskPlanIfUnchanged(ctx, id, from, to, tasks, at, previous)
}

// Item 6: Approval cards removing an identity_only revoked scope show the physical target path (box:/real/A)
// rather than "box:/code/app (/real/A)" so the card does not imply the re-granted alias is still blocked.
func TestGuidedIdentityOnlyCardLabelShowsPhysicalPathPostgres(t *testing.T) {
	st, _ := openGuidedPgStore(t)
	hub := newGuidedPgHub()
	var moved atomic.Bool
	hub.gitStatus = func(machine, cwd string) (proto.RepositoryIdentity, error) {
		if cwd == "/code/app" {
			if moved.Load() {
				return proto.RepositoryIdentity{Version: 1, PathResolved: true, IsRepo: true, Cwd: "/real/B", Root: "/real/B", CommonDir: "/real/B/.git"}, nil
			}
			return proto.RepositoryIdentity{Version: 1, PathResolved: true, IsRepo: true, Cwd: "/real/A", Root: "/real/A", CommonDir: "/real/A/.git"}, nil
		}
		return proto.RepositoryIdentity{Version: 1, PathResolved: true, IsRepo: true, Cwd: cwd, Root: cwd, CommonDir: cwd + "/.git"}, nil
	}
	s := newGuidedPgService(t, st, hub)

	// Step 1: Grant /code/app -> A.
	args1, _ := json.Marshal(map[string]any{
		"action": "set", "key": "assistant.standing_authorizations",
		"value": map[string]any{"revision": 0, "authorizations": []map[string]any{{
			"machine_id": "box", "directory": "/code/app", "actions": []string{"merge"}, "conditions": []string{},
			"quote": "A", "source": "Main", "reversible": true,
		}}},
	})
	if res, _, saw := runToolWithCardAllow(t, s, hub.fleetTestHub, assistant.ToolCall{Name: "persona_settings", MachineID: "server", SessionID: "main-1", Arguments: args1}); res.IsError || !saw {
		t.Fatalf("grant A failed: saw=%v text=%s", saw, toolText(res))
	}

	// Step 2: Repoint /code/app -> B and replace in one edit -> records A as identity_only.
	moved.Store(true)
	args2, _ := json.Marshal(map[string]any{
		"action": "set", "key": "assistant.standing_authorizations",
		"value": map[string]any{"revision": 1, "authorizations": []map[string]any{{
			"machine_id": "box", "directory": "/code/app", "actions": []string{"merge"}, "conditions": []string{"CI green"},
			"quote": "B", "source": "Main", "reversible": true,
		}}},
	})
	if res, _, saw := runToolWithCardAllow(t, s, hub.fleetTestHub, assistant.ToolCall{Name: "persona_settings", MachineID: "server", SessionID: "main-1", Arguments: args2}); res.IsError || !saw {
		t.Fatalf("same-edit repoint A->B failed: saw=%v text=%s", saw, toolText(res))
	}

	// Step 3: Selectively remove the identity_only entry and inspect the approval card text.
	var cur assistant.StandingAuthorizations
	_, _ = st.Store.Setting(t.Context(), "assistant.standing_authorizations", &cur)
	args3, _ := json.Marshal(map[string]any{
		"action": "set", "key": "assistant.standing_authorizations",
		"value": map[string]any{
			"revision":              cur.Revision,
			"authorizations":        cur.Authorizations,
			"remove_revoked_scopes": []map[string]any{{"machine_id": "box", "directory": "/code/app", "resolved_cwd": "/real/A"}},
		},
	})
	res3, card, saw3 := runToolWithCardAllow(t, s, hub.fleetTestHub, assistant.ToolCall{Name: "persona_settings", MachineID: "server", SessionID: "main-1", Arguments: args3})
	if res3.IsError || !saw3 {
		t.Fatalf("remove identity_only scope failed: saw=%v text=%s", saw3, toolText(res3))
	}
	if !strings.Contains(card.Summary, "box:/real/A") || strings.Contains(card.Summary, "box:/code/app (/real/A)") {
		t.Fatalf("identity_only approval card summary should show box:/real/A without alias: %q", card.Summary)
	}
}

var _ = prompts.MessageSourceText
