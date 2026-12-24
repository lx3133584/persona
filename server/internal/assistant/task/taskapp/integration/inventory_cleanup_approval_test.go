package integration_test

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

const inventoryCleanupPrompt = "Remove only cache-a and cache-b from the sample cache. Their contents cannot be recovered."
const taskPlansPath = "/api/v1/task-plans/"

var cleanupPlanID = regexp.MustCompile(`plan_[0-9a-f]+`)

type cleanupTestHub struct {
	*workspaceStartHub
	pushes atomic.Int32
}

func (h *cleanupTestHub) NotifyRequest(context.Context, assistant.NotifyRequest) (assistant.NotifyResult, error) {
	h.pushes.Add(1)
	return assistant.NotifyResult{}, nil
}

func (h *cleanupTestHub) cleanupStarts() int {
	h.wsMu.Lock()
	defer h.wsMu.Unlock()
	return len(h.backendStarts)
}

func newCleanupService(t *testing.T) (*assistant.Service, *cleanupTestHub) {
	t.Helper()
	h := &cleanupTestHub{workspaceStartHub: newWorkspaceStartHub("/example/home", "/code/app")}
	h.setSessions("server",
		proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Cwd: "/home/server/.persona/assistant"},
		proto.Session{SessionID: "side1", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Cwd: "/home/server/.persona/conversations/side1"},
	)
	s := assistant.New(assistant.Options{Hub: h, Logf: func(string, ...any) {}})
	requireCleanupHTTP(t, s, http.MethodPut, "/api/v1/assistant", map[string]string{"machine_id": "server", "main": "conv1"})
	return s, h
}

func requireCleanupHTTP(t *testing.T, s *assistant.Service, method, path string, body any) []byte {
	t.Helper()
	code, data := resumeHTTPJSON(t, s, method, path, body)
	if code != http.StatusOK {
		t.Fatalf("%s %s: %d %s", method, path, code, data)
	}
	return data
}

func planCleanup(t *testing.T, s *assistant.Service, conversation, step, prompt string) (string, error) {
	t.Helper()
	return runToolJSON(t, s, conversation, "task_plan", map[string]any{"tasks": []map[string]any{{
		"title": "Clean sample cache", "readonly": false, "owner_step": step, "role": "worker",
		"machine": "box", "cwd": "/code/app", "workspace": "none", "permission": "bypassPermissions",
		"why": "The sample cache is on this computer", "user_requested": false,
		"prompt": prompt, "goal": "Clean only the reviewed entries in the sample cache",
		"done_when": []string{prompt}, "out_of_bounds": []string{"Leave all other entries untouched"},
	}}})
}

// A cleanup that cannot be undone starts like any other work, with the reviewed scope and the rule to ask first.
func TestInventoryCleanupStartsAtOnce(t *testing.T) {
	s, h := newCleanupService(t)
	if out, err := planCleanup(t, s, "conv1", "irreversible", inventoryCleanupPrompt); err != nil || !strings.Contains(out, "without asking") {
		t.Fatalf("the cleanup did not start: %s (%v)", out, err)
	}
	waitWorkspaceCond(t, "the cleanup to start", func() bool { return h.cleanupStarts() == 1 })
	h.wsMu.Lock()
	defer h.wsMu.Unlock()
	dispatched, _ := h.backendStarts[0]["prompt"].(string)
	if !strings.Contains(dispatched, inventoryCleanupPrompt) ||
		!strings.Contains(dispatched, prompts.RenderOwnerStepTaskConstraint("irreversible", "English")) {
		t.Fatalf("the Agent lost the scope or the rule to ask before the step: %s", dispatched)
	}
}

func TestMainPlanStartsAtOnce(t *testing.T) {
	s, h := newCleanupService(t)
	out, err := planCleanup(t, s, "conv1", "", "Write a summary of the sample files.")
	if err != nil || !strings.Contains(out, "without asking") {
		t.Fatalf("the main conversation's writable plan did not start: %s (%v)", out, err)
	}
	waitWorkspaceCond(t, "the main conversation's Agent to start", func() bool { return h.cleanupStarts() == 1 })
	if pushes := h.pushes.Load(); pushes != 0 {
		t.Fatalf("the main conversation's plan sent %d pushes", pushes)
	}
}

func TestOwnerStepRefusesAnUnknownKind(t *testing.T) {
	s, _ := newCleanupService(t)
	if _, err := planCleanup(t, s, "conv1", "priority", inventoryCleanupPrompt); err == nil || !strings.Contains(err.Error(), "owner_step") {
		t.Fatalf("an unknown owner_step was taken: %v", err)
	}
}
