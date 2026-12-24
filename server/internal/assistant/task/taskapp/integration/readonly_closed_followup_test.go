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
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

type readonlyFollowupHub struct {
	*cleanupTestHub
	itemsMu sync.Mutex
	items   map[string][]proto.Item
}

func newReadonlyFollowupService(t *testing.T) (*assistant.Service, *readonlyFollowupHub) {
	t.Helper()
	h := &readonlyFollowupHub{
		cleanupTestHub: &cleanupTestHub{workspaceStartHub: newWorkspaceStartHub("/example/home", "/code/app")},
		items:          map[string][]proto.Item{"conv1": {{Role: "user", Kind: proto.KindText, Text: "Proceed"}}},
	}
	h.setSessions("server",
		proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Cwd: "/home/server/.persona/assistant"},
	)
	s := assistant.New(assistant.Options{Hub: h, Logf: func(string, ...any) {}})
	requireCleanupHTTP(t, s, http.MethodPut, "/api/v1/assistant", map[string]string{"machine_id": "server", "main": "conv1"})
	return s, h
}

func (h *readonlyFollowupHub) setConvItems(sessionID string, items ...proto.Item) {
	h.itemsMu.Lock()
	h.items[sessionID] = append([]proto.Item(nil), items...)
	h.itemsMu.Unlock()
}

func (h *readonlyFollowupHub) DeviceCall(ctx context.Context, p assistant.DeviceCall) (json.RawMessage, error) {
	if p.Method == assistantwire.DeviceSessionItems {
		var in struct {
			SessionID string `json:"session_id"`
		}
		b, _ := json.Marshal(p.Params)
		_ = json.Unmarshal(b, &in)
		h.itemsMu.Lock()
		items := append([]proto.Item(nil), h.items[in.SessionID]...)
		h.itemsMu.Unlock()
		return json.Marshal(map[string]any{"items": items})
	}
	if p.Method == assistantwire.DeviceSessionGet {
		var in struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(p.Params, &in)
		h.resumeFakeHub.mu.Lock()
		sessions := append([]proto.Session(nil), h.resumeFakeHub.sessions[p.Device]...)
		h.resumeFakeHub.mu.Unlock()
		for _, sess := range sessions {
			if sess.SessionID == in.SessionID {
				return json.Marshal(map[string]any{"session": sess, "ok": true})
			}
		}
	}
	return h.cleanupTestHub.DeviceCall(ctx, p)
}

// startReadonlyAudit dispatches a read-only audit to-do, marks its Agent done/reusable, and optionally closes the to-do.
func startReadonlyAudit(t *testing.T, s *assistant.Service, h *readonlyFollowupHub, title string, closeTodo bool) (todoID string, sessionID string) {
	t.Helper()
	return startReadonlyAuditFrom(t, s, h, "conv1", title, closeTodo)
}

func startReadonlyAuditFrom(t *testing.T, s *assistant.Service, h *readonlyFollowupHub, conversation, title string, closeTodo bool) (todoID string, sessionID string) {
	t.Helper()
	startsBefore := h.cleanupStarts()
	out, err := runToolJSON(t, s, conversation, "task_plan", map[string]any{"tasks": []map[string]any{{
		"title":      title,
		"goal":       "Audit the target without modifying files",
		"role":       "worker",
		"machine":    "box",
		"cwd":        "/code/app",
		"workspace":  "none",
		"why":        "box has the repository",
		"prompt":     "Inspect the repository read-only and summarize findings.",
		"done_when":  []string{"Audit summary reported"},
		"readonly":   true,
		"capability": "readonly",
	}}})
	if err != nil {
		t.Fatalf("readonly audit task_plan failed: %v (%s)", err, out)
	}
	waitWorkspaceCond(t, "readonly audit Agent to start and link", func() bool {
		if h.cleanupStarts() <= startsBefore {
			return false
		}
		code, body := resumeHTTPJSON(t, s, http.MethodGet, "/api/v1/todos", nil)
		if code != http.StatusOK {
			return false
		}
		var resp struct {
			Todos []struct {
				ID     string `json:"id"`
				Title  string `json:"title"`
				Agents []struct {
					SessionID string `json:"session_id"`
				} `json:"agents"`
			} `json:"todos"`
		}
		if json.Unmarshal(body, &resp) != nil {
			return false
		}
		for _, td := range resp.Todos {
			if td.Title == title && len(td.Agents) == 1 && td.Agents[0].SessionID != "" {
				todoID = td.ID
				sessionID = td.Agents[0].SessionID
				return true
			}
		}
		return false
	})

	// Mark the audit Agent completed & reusable (within dispatchRecentClose).
	h.resumeFakeHub.mu.Lock()
	for i := range h.resumeFakeHub.sessions["box"] {
		if h.resumeFakeHub.sessions["box"][i].SessionID == sessionID {
			h.resumeFakeHub.sessions["box"][i].Status = proto.StatusDone
			h.resumeFakeHub.sessions["box"][i].State = proto.StateIdle
			h.resumeFakeHub.sessions["box"][i].Capabilities = &proto.SessionCapabilities{
				Read: true, Send: true, StopCause: proto.StopTaskCompleted,
			}
		}
	}
	h.resumeFakeHub.mu.Unlock()

	if closeTodo {
		requireCleanupHTTP(t, s, http.MethodPatch, "/api/v1/todos/"+todoID, map[string]any{"done": true})
	}
	return todoID, sessionID
}

// planFrom adds plan1, a conversation in permission mode mode: writable work it plans in plan mode waits for the owner.
func (h *readonlyFollowupHub) planFrom(mode string) {
	h.setSessions("server",
		proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Cwd: "/home/server/.persona/assistant"},
		proto.Session{SessionID: "plan1", MachineID: "server", Assistant: true, Status: proto.StatusIdle, PermissionMode: mode,
			Cwd: "/home/server/.persona/conversations/plan1"})
	h.setConvItems("plan1", proto.Item{Role: "user", Kind: proto.KindText, Text: "Proceed"})
}

func TestClosedReadonlyAuditFollowupStartAndRefusals(t *testing.T) {
	const auditTitle = "Audit sample cache"

	t.Run("closed read-only audit with distinct_from starts (same title)", func(t *testing.T) {
		s, h := newReadonlyFollowupService(t)
		auditID, _ := startReadonlyAudit(t, s, h, auditTitle, true)

		out, err := runToolJSON(t, s, "conv1", "task_plan", map[string]any{"tasks": []map[string]any{{
			"title":         auditTitle,
			"goal":          "Implement the owner-approved cache cleanup",
			"role":          "worker",
			"machine":       "box",
			"cwd":           "/code/app",
			"workspace":     "none",
			"permission":    "bypassPermissions",
			"readonly":      false,
			"owner_step":    "irreversible",
			"why":           "box has the repository",
			"prompt":        inventoryCleanupPrompt,
			"done_when":     []string{"Only cache-a and cache-b removed"},
			"out_of_bounds": []string{"Leave all other entries untouched"},
			"distinct_from": []map[string]string{{
				"todo_id": auditID,
				"reason":  "Closed read-only audit; separate owner-approved writable implementation",
			}},
		}}})
		planID := cleanupPlanID.FindString(out)
		if err != nil || planID == "" {
			t.Fatalf("follow-up task_plan failed: err=%v out=%s", err, out)
		}

		waitWorkspaceCond(t, "writable follow-up Agent to start", func() bool { return h.cleanupStarts() == 2 })
		h.wsMu.Lock()
		perm, _ := h.backendStarts[1]["permission_mode"].(string)
		h.wsMu.Unlock()
		if perm != "bypassPermissions" {
			t.Fatalf("follow-up Agent permission_mode = %q, want bypassPermissions", perm)
		}
	})

	t.Run("closed read-only audit matched by explicit todo token starts", func(t *testing.T) {
		s, h := newReadonlyFollowupService(t)
		auditID, _ := startReadonlyAudit(t, s, h, "Audit auth middleware", true)
		h.setConvItems("conv1", proto.Item{
			ID: "msg_approve", TS: time.Now().UTC(), Role: "user", Kind: proto.KindText,
			Text: "Please implement the fixes from " + auditID,
		})

		out, err := runToolJSON(t, s, "conv1", "task_plan", map[string]any{"tasks": []map[string]any{{
			"title":         "Apply auth middleware fix",
			"goal":          "Implement the owner-approved middleware fix",
			"role":          "worker",
			"machine":       "box",
			"cwd":           "/code/app",
			"workspace":     "none",
			"permission":    "bypassPermissions",
			"readonly":      false,
			"owner_step":    "irreversible",
			"why":           "box has the repository",
			"prompt":        "Apply the approved auth middleware fix and verify tests.",
			"done_when":     []string{"Fix applied and tests pass"},
			"out_of_bounds": []string{"Do not modify unrelated packages"},
			"distinct_from": []map[string]string{{
				"todo_id": auditID,
				"reason":  "Follow-up writable implementation after closed read-only audit",
			}},
		}}})
		planID := cleanupPlanID.FindString(out)
		if err != nil || planID == "" {
			t.Fatalf("follow-up task_plan failed: err=%v out=%s", err, out)
		}

		waitWorkspaceCond(t, "writable follow-up Agent to start", func() bool { return h.cleanupStarts() == 2 })
	})

	t.Run("agent_start needs distinct_from for a closed read-only audit", func(t *testing.T) {
		s, h := newReadonlyFollowupService(t)
		auditID, _ := startReadonlyAudit(t, s, h, auditTitle, true)
		h.setConvItems("conv1", proto.Item{
			ID: "msg_direct", TS: time.Now().UTC(), Role: "user", Kind: proto.KindText,
			Text: "Implement fixes from " + auditID,
		})
		start := map[string]any{"machine": "box", "cwd": "/code/app", "prompt": "Apply the fix directly"}
		_, err := runToolJSON(t, s, "conv1", "agent_start", start)
		if err == nil || !strings.Contains(err.Error(), auditID) || !strings.Contains(err.Error(), "distinct_from") || strings.Contains(err.Error(), "continues=") {
			t.Fatalf("unexpected agent_start refusal for a closed read-only audit: %v", err)
		}
		if got := h.cleanupStarts(); got != 1 {
			t.Fatalf("refused agent_start launched an Agent: starts=%d", got)
		}
		start["distinct_from"] = []map[string]string{{"todo_id": auditID, "reason": "The audit is closed; this applies its fix"}}
		if out, err := runToolJSON(t, s, "conv1", "agent_start", start); err != nil {
			t.Fatalf("agent_start with distinct_from: %s (%v)", out, err)
		}
	})
}

func TestOpenReadonlyAuditPreservesStartGateAndUpgradesDistinctFromOverride(t *testing.T) {
	const auditTitle = "Audit live auth"
	s, h := newReadonlyFollowupService(t)
	h.planFrom(proto.ModeBypass)
	openID, _ := startReadonlyAuditFrom(t, s, h, "plan1", auditTitle, false)

	// Non-owner auto-start against an OPEN read-only to-do still emits the open readonly_overlap guidance.
	_, autoErr := runToolJSON(t, s, "plan1", "task_plan", map[string]any{"tasks": []map[string]any{{
		"title":         auditTitle,
		"goal":          "Implement auth fix automatically",
		"role":          "worker",
		"machine":       "box",
		"cwd":           "/code/app",
		"workspace":     "none",
		"permission":    "bypassPermissions",
		"readonly":      false,
		"why":           "box has the repository",
		"prompt":        "Implement auth fix.",
		"done_when":     []string{"Fix implemented"},
		"distinct_from": []map[string]string{{"todo_id": openID, "reason": "separate scope"}},
	}}})
	if autoErr == nil || !strings.Contains(autoErr.Error(), "continues="+openID) {
		t.Fatalf("open read-only auto-start error = %v, want continues=%s", autoErr, openID)
	}

	h.planFrom(proto.ModePlan)
	// A waiting writable plan with distinct_from against an OPEN read-only to-do still needs explicit override on Start.
	out, err := runToolJSON(t, s, "plan1", "task_plan", map[string]any{"tasks": []map[string]any{{
		"title":         auditTitle,
		"goal":          "Implement auth fix",
		"role":          "worker",
		"machine":       "box",
		"cwd":           "/code/app",
		"workspace":     "none",
		"permission":    "bypassPermissions",
		"readonly":      false,
		"owner_step":    "irreversible",
		"why":           "box has the repository",
		"prompt":        "Implement auth fix.",
		"done_when":     []string{"Fix implemented"},
		"distinct_from": []map[string]string{{"todo_id": openID, "reason": "separate implementation"}},
	}}})
	planID := cleanupPlanID.FindString(out)
	if err != nil || planID == "" {
		t.Fatalf("Start-gated plan against open read-only failed: err=%v out=%s", err, out)
	}

	// Plain Start without allow_overlap_indices MUST still return 409 plan_overlap while the read-only audit is open.
	code, body := resumeHTTPJSON(t, s, http.MethodPost, taskPlansPath+planID+"/start", map[string]any{})
	if code != http.StatusConflict || !strings.Contains(string(body), "plan_overlap") {
		t.Fatalf("plain Start against OPEN read-only todo returned %d %s, want 409 plan_overlap", code, body)
	}

	// Retrying with allow_overlap_indices:[0] succeeds AND upgrades the existing DistinctFrom reason to the owner override wording.
	code, body = resumeHTTPJSON(t, s, http.MethodPost, taskPlansPath+planID+"/start", map[string]any{"allow_overlap_indices": []int{0}})
	if code != http.StatusOK {
		t.Fatalf("override Start against OPEN read-only todo returned %d, want 200; body=%s", code, body)
	}
	var resp struct {
		Plan assistant.TaskPlan `json:"plan"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode override start response: %v", err)
	}
	var upgraded bool
	for _, df := range resp.Plan.Tasks[0].DistinctFrom {
		if df.TodoID == openID && df.Reason == "Owner confirmed separate start" {
			upgraded = true
		}
	}
	if !upgraded {
		t.Fatalf("allow_overlap_indices did not upgrade existing DistinctFrom reason for %s: %+v", openID, resp.Plan.Tasks[0].DistinctFrom)
	}
	waitWorkspaceCond(t, "override writable Agent to start", func() bool { return h.cleanupStarts() == 2 })
}

func TestClosedReadonlyWithoutDistinctFromStillBlocksPlainOwnerStart(t *testing.T) {
	const title = "Audit sample cache"
	s, h := newReadonlyFollowupService(t)

	h.planFrom(proto.ModePlan)
	// Draw the waiting writable plan BEFORE the read-only audit exists, so it has no distinct_from declaration.
	out, err := runToolJSON(t, s, "plan1", "task_plan", map[string]any{"tasks": []map[string]any{{
		"title":      title,
		"goal":       "Clean sample cache",
		"role":       "worker",
		"machine":    "box",
		"cwd":        "/code/app",
		"workspace":  "none",
		"permission": "bypassPermissions",
		"readonly":   false,
		"owner_step": "irreversible",
		"why":        "box has the repository",
		"prompt":     inventoryCleanupPrompt,
		"done_when":  []string{"Cache cleaned"},
	}}})
	planID := cleanupPlanID.FindString(out)
	if err != nil || planID == "" {
		t.Fatalf("plan before audit failed: err=%v out=%s", err, out)
	}

	// Now run and close a read-only audit with the same title.
	auditID, _ := startReadonlyAudit(t, s, h, title, true)

	// Plain owner Start without distinct_from or allow_overlap_indices must still surface 409 plan_overlap.
	code, body := resumeHTTPJSON(t, s, http.MethodPost, taskPlansPath+planID+"/start", map[string]any{})
	if code != http.StatusConflict || !strings.Contains(string(body), "plan_overlap") {
		t.Fatalf("plain Start without distinct_from returned %d %s, want 409 plan_overlap", code, body)
	}

	// Explicit owner override succeeds and records the override provenance against auditID.
	code, body = resumeHTTPJSON(t, s, http.MethodPost, taskPlansPath+planID+"/start", map[string]any{"allow_overlap_indices": []int{0}})
	if code != http.StatusOK {
		t.Fatalf("override Start returned %d, want 200; body=%s", code, body)
	}
	var resp struct {
		Plan assistant.TaskPlan `json:"plan"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode start response: %v", err)
	}
	var recorded bool
	for _, df := range resp.Plan.Tasks[0].DistinctFrom {
		if df.TodoID == auditID && df.Reason == "Owner confirmed separate start" {
			recorded = true
		}
	}
	if !recorded {
		t.Fatalf("override Start did not record DistinctFrom for %s: %+v", auditID, resp.Plan.Tasks[0].DistinctFrom)
	}
	waitWorkspaceCond(t, "override writable Agent to start", func() bool { return h.cleanupStarts() == 2 })
}
