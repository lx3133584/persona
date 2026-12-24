package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/cardpolicy"
	"github.com/nwverse/persona/server/internal/assistant/dbpools/pooltest"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/assistant/sharedelegation"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/taskworkspace"
	"github.com/nwverse/persona/server/internal/workspacenaming"
)

type guidedPgStore struct {
	*repositorystore.Store
	mu            sync.Mutex
	compareErr    error
	onSettingRead func(key string)
	compareHook   func(key string, rev int64)
}

func (s *guidedPgStore) Setting(ctx context.Context, key string, out any) (bool, error) {
	s.mu.Lock()
	hook := s.onSettingRead
	s.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	return s.Store.Setting(ctx, key, out)
}

func (s *guidedPgStore) CompareSetting(ctx context.Context, key string, rev int64, v any) (bool, error) {
	s.mu.Lock()
	err := s.compareErr
	hook := s.compareHook
	s.mu.Unlock()
	if hook != nil {
		hook(key, rev)
	}
	if err != nil {
		return false, err
	}
	return s.Store.CompareSetting(ctx, key, rev, v)
}

type guidedStartCall struct {
	Machine string
	Cwd     string
	Prompt  string
	Session string
}

type guidedPgHub struct {
	*fleetTestHub
	mu               sync.Mutex
	gitStatus        func(machine, cwd string) (proto.RepositoryIdentity, error)
	itemsFn          func(machine, session string) ([]proto.Item, error)
	itemsRawFn       func(machine, session string) (json.RawMessage, error)
	worktreeCreateFn func(machine string, params json.RawMessage) (proto.WorktreeCreateResult, error)
	worktreeRemoveFn func(machine string, params json.RawMessage) error
	worktreeStatusFn func(machine, cwd string) (proto.WorktreeStatus, error)
	workspaceResFn   func(machine, path string) (proto.Workspace, error)
	onSessionStart   func(machine string, params json.RawMessage) (json.RawMessage, error, bool)
	startPrompt      []string
	startCalls       []guidedStartCall
	startedCh        chan struct{}
	nextStartSeq     int
	broadcasts       []json.RawMessage
}

func newGuidedPgHub() *guidedPgHub {
	base := newFleetTestHub(false,
		assistant.Device{ID: "server", Name: "server", Home: "/home/example", Online: true, Reachable: true, ClaudeVersion: "2.1.0"},
		assistant.Device{ID: "box", Name: "box", Home: "/home/example", Online: true, Reachable: true, ClaudeVersion: "2.1.0"},
		assistant.Device{ID: "box2", Name: "box2", Home: "/home/example", Online: true, Reachable: true, ClaudeVersion: "2.1.0"},
	)
	base.launchers["box2"] = base.launchers["box"]
	base.sessions["server"] = []proto.Session{
		{SessionID: "main-1", MachineID: "server", Assistant: true, Status: proto.StatusIdle, PermissionMode: "bypassPermissions"},
		{SessionID: "chat-1", MachineID: "server", Assistant: true, Status: proto.StatusIdle, PermissionMode: "bypassPermissions"},
	}
	base.sessions["box"] = nil
	base.sessions["box2"] = nil
	return &guidedPgHub{
		fleetTestHub: base,
		startedCh:    make(chan struct{}, 16),
		itemsFn: func(string, string) ([]proto.Item, error) {
			return []proto.Item{{Role: "user", Kind: proto.KindText, Text: "Handle this task"}}, nil
		},
	}
}

func (h *guidedPgHub) DeviceCall(ctx context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	switch call.Method {
	case "git.status":
		var p struct {
			Cwd string `json:"cwd"`
		}
		_ = json.Unmarshal(call.Params, &p)
		h.mu.Lock()
		fn := h.gitStatus
		h.mu.Unlock()
		if fn == nil {
			return nil, errors.New("git.status unavailable")
		}
		id, err := fn(call.Device, p.Cwd)
		if err != nil {
			return nil, err
		}
		return json.Marshal(id)
	case "session.items":
		var p struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(call.Params, &p)
		h.mu.Lock()
		rawFn := h.itemsRawFn
		fn := h.itemsFn
		h.mu.Unlock()
		if rawFn != nil {
			return rawFn(call.Device, p.SessionID)
		}
		if fn == nil {
			return nil, errors.New("session.items unavailable")
		}
		items, err := fn(call.Device, p.SessionID)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"items": items})
	case "fs.stat":
		var p struct {
			Paths []string `json:"paths"`
		}
		_ = json.Unmarshal(call.Params, &p)
		stats := make([]map[string]string, 0, len(p.Paths))
		for _, dir := range p.Paths {
			stats = append(stats, map[string]string{"path": dir, "kind": "dir"})
		}
		return json.Marshal(map[string]any{"stats": stats})
	case "worktree.prepare":
		return json.Marshal(map[string]any{"path": "/code/app/.worktrees"})
	case "worktree.create":
		h.mu.Lock()
		fn := h.worktreeCreateFn
		h.mu.Unlock()
		if fn != nil {
			res, err := fn(call.Device, call.Params)
			if err != nil {
				return nil, err
			}
			return json.Marshal(res)
		}
		return h.fleetTestHub.DeviceCall(ctx, call)
	case "worktree.status":
		var p struct {
			Cwd string `json:"cwd"`
		}
		_ = json.Unmarshal(call.Params, &p)
		h.mu.Lock()
		fn := h.worktreeStatusFn
		h.mu.Unlock()
		if fn != nil {
			res, err := fn(call.Device, p.Cwd)
			if err != nil {
				return nil, err
			}
			return json.Marshal(res)
		}
		return h.fleetTestHub.DeviceCall(ctx, call)
	case "workspace.resolve":
		var p struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(call.Params, &p)
		h.mu.Lock()
		fn := h.workspaceResFn
		h.mu.Unlock()
		if fn != nil {
			res, err := fn(call.Device, p.Path)
			if err != nil {
				return nil, err
			}
			return json.Marshal(res)
		}
		return h.fleetTestHub.DeviceCall(ctx, call)
	case "workspace.naming.resolve":
		var src workspacenaming.Source
		if err := json.Unmarshal(call.Params, &src); err != nil {
			return nil, err
		}
		return json.Marshal(workspacenaming.Resolve(src, workspacenaming.NodeContext{Home: "/home/example"}))
	case "task.workspace.capabilities":
		return json.Marshal(map[string]any{"capability": taskworkspace.Capability, "start": true})
	case "worktree.remove":
		h.mu.Lock()
		fn := h.worktreeRemoveFn
		h.mu.Unlock()
		if fn != nil {
			if err := fn(call.Device, call.Params); err != nil {
				return nil, err
			}
			return json.RawMessage(`{}`), nil
		}
		return json.RawMessage(`{}`), nil
	case "session.start":
		h.mu.Lock()
		hook := h.onSessionStart
		h.mu.Unlock()
		if hook != nil {
			if raw, err, handled := hook(call.Device, call.Params); handled {
				return raw, err
			}
		}
		var p struct {
			Cwd    string `json:"cwd"`
			Prompt string `json:"prompt"`
		}
		_ = json.Unmarshal(call.Params, &p)
		h.mu.Lock()
		h.nextStartSeq++
		sid := fmt.Sprintf("agent_started_%d", h.nextStartSeq)
		h.startPrompt = append(h.startPrompt, p.Prompt)
		h.startCalls = append(h.startCalls, guidedStartCall{Machine: call.Device, Cwd: p.Cwd, Prompt: p.Prompt, Session: sid})
		h.mu.Unlock()
		h.fleetTestHub.mu.Lock()
		h.fleetTestHub.started = append(h.fleetTestHub.started, call.Device+":"+p.Cwd)
		h.fleetTestHub.sessions[call.Device] = append(h.fleetTestHub.sessions[call.Device], proto.Session{
			SessionID: sid, MachineID: call.Device, Cwd: p.Cwd, Status: proto.StatusWorking, PermissionMode: "bypassPermissions",
		})
		h.fleetTestHub.mu.Unlock()
		select {
		case h.startedCh <- struct{}{}:
		default:
		}
		return json.Marshal(map[string]any{"session": proto.Session{
			SessionID: sid, MachineID: call.Device, Cwd: p.Cwd, Status: proto.StatusWorking, PermissionMode: "bypassPermissions",
		}})
	default:
		return h.fleetTestHub.DeviceCall(ctx, call)
	}
}

func (h *guidedPgHub) starts() []guidedStartCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]guidedStartCall, len(h.startCalls))
	copy(out, h.startCalls)
	return out
}

func (h *guidedPgHub) prompts() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, len(h.startPrompt))
	copy(out, h.startPrompt)
	return out
}

func openGuidedPgStore(t *testing.T) (*guidedPgStore, *db.DB) {
	t.Helper()
	if os.Getenv(dbtest.Env) == "" {
		t.Skip("requires " + dbtest.Env)
	}
	database, _, _ := pooltest.OpenObserved(t, pooltest.Migrated(t, db.ManagerSet, true))
	st := &guidedPgStore{Store: repositorystore.New(database)}
	if err := st.PutSetting(t.Context(), "assistant", map[string]any{
		"main":       "main-1",
		"machine_id": "server",
		"timezone":   "UTC",
	}); err != nil {
		t.Fatal(err)
	}
	seedGuidedOwner(t, st, "chat-1")
	return st, database
}

type guidedPgDevices struct {
	*fleetTestDevices
	pgHub *guidedPgHub
}

func (d *guidedPgDevices) CallNode(ctx context.Context, id, method string, params json.RawMessage) (json.RawMessage, error) {
	return d.pgHub.DeviceCall(ctx, assistant.DeviceCall{Device: id, Method: method, Params: params})
}

func newGuidedPgService(t *testing.T, st *guidedPgStore, hub *guidedPgHub) *assistant.Service {
	t.Helper()
	var ended atomic.Bool
	t.Cleanup(func() { ended.Store(true) })
	s := assistant.New(assistant.Options{
		Hub:     hub,
		Store:   func() assistant.Store { return st },
		Devices: &guidedPgDevices{fleetTestDevices: &fleetTestDevices{hub: hub.fleetTestHub}, pgHub: hub},
		Trust:   &fleetTestTrust{},
		Modules: []modapi.Module{},
		Logf: func(format string, args ...any) {
			if !ended.Load() {
				t.Logf(format, args...)
			}
		},
	})
	return s
}

func seedStandingRow(t *testing.T, st *guidedPgStore, rev int64, grants ...assistant.StandingAuthorization) {
	t.Helper()
	if err := st.PutSetting(t.Context(), "assistant.standing_authorizations", assistant.StandingAuthorizations{
		Revision:       rev,
		Authorizations: grants,
	}); err != nil {
		t.Fatal(err)
	}
}

func deleteStandingHTTP(t *testing.T, s *assistant.Service, id string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/assistant/standing-authorizations/"+id, nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w
}

// startedText is in the task_plan receipt of work that started without a card.
const startedText = "for dispatch without asking"

func callTaskPlan(t *testing.T, s *assistant.Service, session string, task map[string]any) (proto.ToolResult, string) {
	t.Helper()
	if _, ok := task["role"]; !ok {
		task["role"] = "worker"
	}
	if _, ok := task["done_when"]; !ok {
		task["done_when"] = []string{"checks pass"}
	}
	raw, err := json.Marshal(map[string]any{"tasks": []map[string]any{task}})
	if err != nil {
		t.Fatal(err)
	}
	res := s.Tool(t.Context(), assistant.ToolCall{
		Name:      "task_plan",
		MachineID: "server",
		SessionID: session,
		Arguments: raw,
	})
	return res, toolText(res)
}

func waitForStarts(t *testing.T, hub *guidedPgHub, want int) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for len(hub.prompts()) < want {
		select {
		case <-hub.startedCh:
		case <-timer.C:
			t.Fatalf("timed out waiting for %d start(s), got %d", want, len(hub.prompts()))
		}
	}
}

// Item 1: taking a standing authorization back says what the Agent may no longer do unasked, not that work may not
// start: the directory it covered starts like any other, and its Agent is not handed the authorization.
func TestGuidedRevokedStandingAuthStartsWithoutTheGrantPostgres(t *testing.T) {
	st, _ := openGuidedPgStore(t)
	hub := newGuidedPgHub()
	hub.gitStatus = func(machine, cwd string) (proto.RepositoryIdentity, error) {
		if machine != "box" {
			return proto.RepositoryIdentity{}, errors.New("offline")
		}
		switch cwd {
		case "/code/app":
			return proto.RepositoryIdentity{Version: 1, IsRepo: true, Cwd: "/code/app", Root: "/code/app", CommonDir: "/code/app/.git"}, nil
		case "/code/other":
			return proto.RepositoryIdentity{Version: 1, IsRepo: true, Cwd: "/code/other", Root: "/code/other", CommonDir: "/code/other/.git"}, nil
		}
		return proto.RepositoryIdentity{}, errors.New("unknown path")
	}
	grant := assistant.StandingAuthorization{
		ID: "sa_last", MachineID: "box", Directory: "/code/app",
		Actions: []string{"merge"}, Conditions: []string{}, Quote: "Merge after green CI", Source: "Main", Reversible: true,
	}
	seedStandingRow(t, st, 1, grant)
	s := newGuidedPgService(t, st, hub)

	if w := deleteStandingHTTP(t, s, grant.ID); w.Code != http.StatusOK {
		t.Fatalf("DELETE last grant = %d %s", w.Code, w.Body)
	}
	// Recreate Service on the same Postgres DB to prove persistence across restart.
	s2 := newGuidedPgService(t, st, hub)

	if res, text := callTaskPlan(t, s2, "chat-1", map[string]any{
		"title": "Touch revoked repo", "prompt": "Fix bug", "machine": "box", "cwd": "/code/app",
	}); res.IsError || !strings.Contains(text, startedText) {
		t.Fatalf("work in the revoked scope waited: err=%v text=%s", res.IsError, text)
	}
	waitForStarts(t, hub, 1)
	if got := hub.prompts()[0]; strings.Contains(got, grant.ID) || strings.Contains(got, grant.Quote) {
		t.Fatalf("the Agent was handed the revoked authorization:\n%s", got)
	}
	// Disjoint directory on the same machine still auto-starts even though registry is empty with Revision > 0.
	if res, text := callTaskPlan(t, s2, "chat-1", map[string]any{
		"title": "Touch other repo", "prompt": "Fix bug", "machine": "box", "cwd": "/code/other",
	}); res.IsError || !strings.Contains(text, startedText) {
		t.Fatalf("disjoint dir on same machine blocked after revoking last grant: err=%v text=%s", res.IsError, text)
	}
	// Unrelated machine still auto-starts even when git.status is unavailable there.
	if res, text := callTaskPlan(t, s2, "chat-1", map[string]any{
		"title": "Touch other machine", "prompt": "Fix bug", "machine": "box2", "cwd": "/code/anywhere",
	}); res.IsError || !strings.Contains(text, startedText) {
		t.Fatalf("unrelated machine blocked after revoking last grant: err=%v text=%s", res.IsError, text)
	}

	// Revoking a message-only last grant must also leave all directories auto-startable.
	stMsg, _ := openGuidedPgStore(t)
	hubMsg := newGuidedPgHub()
	msgGrant := assistant.StandingAuthorization{
		ID: "sa_msg", Actions: []string{"send"}, Conditions: []string{}, Quote: "Send status", Source: "Main", Reversible: true,
		Messages: &assistant.MessageAuthorization{Channel: "lark", Target: "oc_123"},
	}
	seedStandingRow(t, stMsg, 1, msgGrant)
	sMsg := newGuidedPgService(t, stMsg, hubMsg)
	if w := deleteStandingHTTP(t, sMsg, msgGrant.ID); w.Code != http.StatusOK {
		t.Fatalf("DELETE message grant = %d %s", w.Code, w.Body)
	}
	if res, text := callTaskPlan(t, sMsg, "chat-1", map[string]any{
		"title": "Work after msg revoke", "prompt": "Run tests", "machine": "box2", "cwd": "/code/anywhere",
	}); res.IsError || !strings.Contains(text, startedText) {
		t.Fatalf("message-only revocation blocked directory dispatch: err=%v text=%s", res.IsError, text)
	}
}

// Item 2: work under an active standing authorization starts, and its Agent is handed the authorization.
func TestGuidedActiveStandingAuthIsHandedToTheAgentPostgres(t *testing.T) {
	st, _ := openGuidedPgStore(t)
	hub := newGuidedPgHub()
	hub.gitStatus = func(machine, cwd string) (proto.RepositoryIdentity, error) {
		return proto.RepositoryIdentity{Version: 1, PathResolved: true, IsRepo: true, Cwd: cwd, Root: "/code/app", CommonDir: "/code/app/.git"}, nil
	}
	grant := assistant.StandingAuthorization{
		ID: "sa_active", MachineID: "box", Directory: "/code/app",
		Actions: []string{"merge"}, Conditions: []string{"CI green"}, Quote: "Merge after CI", Source: "Main", Reversible: true,
	}
	seedStandingRow(t, st, 1, grant)
	s := newGuidedPgService(t, st, hub)

	res, text := callTaskPlan(t, s, "chat-1", map[string]any{
		"title": "Fix bug with active grant", "prompt": "Fix the bug", "machine": "box", "cwd": "/code/app",
	})
	if res.IsError || !strings.Contains(text, startedText) {
		t.Fatalf("work under an active grant waited: err=%v text=%s", res.IsError, text)
	}
	waitForStarts(t, hub, 1)
	if !strings.Contains(hub.prompts()[0], grant.ID) {
		t.Fatalf("dispatched prompt omitted active standing authorization %s:\n%s", grant.ID, hub.prompts()[0])
	}
}

// Item 4: Revocation commits registry + revoked_scopes atomically in one versioned CAS write,
// propagates write errors (DELETE never returns 200 on failure), and reads one consistent snapshot.
func TestGuidedStandingRevocationAtomicWritePostgres(t *testing.T) {
	st, _ := openGuidedPgStore(t)
	hub := newGuidedPgHub()
	hub.gitStatus = func(machine, cwd string) (proto.RepositoryIdentity, error) {
		return proto.RepositoryIdentity{Version: 1, IsRepo: true, Cwd: cwd, Root: cwd, CommonDir: cwd + "/.git"}, nil
	}
	g1 := assistant.StandingAuthorization{
		ID: "sa_app", MachineID: "box", Directory: "/code/app",
		Actions: []string{"merge"}, Conditions: []string{}, Quote: "Merge app", Source: "Main", Reversible: true,
	}
	g2 := assistant.StandingAuthorization{
		ID: "sa_other", MachineID: "box", Directory: "/code/other",
		Actions: []string{"merge"}, Conditions: []string{}, Quote: "Merge other", Source: "Main", Reversible: true,
	}
	seedStandingRow(t, st, 1, g1, g2)
	s := newGuidedPgService(t, st, hub)

	// Fault the atomic CAS write: DELETE must fail (503, never 200) and leave Postgres untouched.
	st.mu.Lock()
	st.compareErr = errors.New("simulated db write error")
	st.mu.Unlock()
	if w := deleteStandingHTTP(t, s, g1.ID); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("DELETE with failed write returned %d %s, want 503", w.Code, w.Body)
	}
	var saved assistant.StandingAuthorizations
	if _, err := st.Store.Setting(t.Context(), "assistant.standing_authorizations", &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Revision != 1 || len(saved.Authorizations) != 2 || len(saved.RevokedScopes) != 0 {
		t.Fatalf("failed DELETE mutated registry: %+v", saved)
	}

	// Clear fault: DELETE commits both removal and revoked scope in revision 2.
	st.mu.Lock()
	st.compareErr = nil
	st.mu.Unlock()
	if w := deleteStandingHTTP(t, s, g1.ID); w.Code != http.StatusOK {
		t.Fatalf("DELETE after recovery = %d %s", w.Code, w.Body)
	}
	saved = assistant.StandingAuthorizations{}
	if _, err := st.Store.Setting(t.Context(), "assistant.standing_authorizations", &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Revision != 2 || len(saved.Authorizations) != 1 || len(saved.RevokedScopes) != 1 {
		t.Fatalf("atomic DELETE did not commit both registry and revoked scope: %+v", saved)
	}
}

// Item 6: whether the hub can tell who the current turn came from (read error, empty, truncated, the user's message
// arriving mid-turn, a patrol) decides only whether the work counts as the user's own request; it starts either way.
func TestGuidedTurnProvenanceThreeStatePostgres(t *testing.T) {
	patrolText := prompts.MessageSourceText("Run scheduled dependency check", &proto.MessageSource{Kind: proto.SourcePatrol})
	truncatedCap := make([]proto.Item, sharedelegation.HandoffTurnMost)
	truncatedCap[0] = proto.Item{Role: "user", Kind: proto.KindText, Text: "Huge turn"}
	for i := 1; i < len(truncatedCap); i++ {
		truncatedCap[i] = proto.Item{Role: "assistant", Kind: proto.KindText, Text: fmt.Sprintf("step %d", i)}
	}

	cases := []struct {
		name          string
		itemsFn       func(string, string) ([]proto.Item, error)
		userRequested bool
	}{
		{
			name:          "read_error",
			itemsFn:       func(string, string) ([]proto.Item, error) { return nil, errors.New("node offline") },
			userRequested: true,
		},
		{
			name:          "empty_turn",
			itemsFn:       func(string, string) ([]proto.Item, error) { return []proto.Item{}, nil },
			userRequested: true,
		},
		{
			name: "truncated_missing_user_prompt",
			itemsFn: func(string, string) ([]proto.Item, error) {
				return []proto.Item{
					{Role: "assistant", Kind: proto.KindText, Text: "continuing work"},
					{Role: "user", Kind: proto.KindToolResult, Text: "ok"},
				}, nil
			},
			userRequested: true,
		},
		{
			name: "truncated_page_cap",
			itemsFn: func(string, string) ([]proto.Item, error) {
				return truncatedCap, nil
			},
			userRequested: true,
		},
		{
			name: "forgotten_patrol_turn",
			itemsFn: func(string, string) ([]proto.Item, error) {
				return []proto.Item{{Role: "user", Kind: proto.KindText, Text: patrolText}}, nil
			},
			userRequested: true,
		},
		{
			name: "ordinary_owner_turn_after_patrol",
			itemsFn: func(string, string) ([]proto.Item, error) {
				return []proto.Item{
					{Role: "user", Kind: proto.KindText, Text: patrolText},
					{Role: "assistant", Kind: proto.KindText, Text: "Patrol finished."},
					{Role: "user", Kind: proto.KindText, Text: "Please run the unit tests now"},
				}, nil
			},
			userRequested: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := openGuidedPgStore(t)
			hub := newGuidedPgHub()
			hub.itemsFn = tc.itemsFn
			s := newGuidedPgService(t, st, hub)

			res, text := callTaskPlan(t, s, "chat-1", map[string]any{
				"title":          "Check turn provenance",
				"prompt":         "Run tests",
				"machine":        "box",
				"cwd":            "/code/other",
				"user_requested": tc.userRequested,
			})
			if res.IsError {
				t.Fatalf("unexpected tool error: %s", text)
			}
			if !strings.Contains(text, startedText) {
				t.Fatalf("work waited because its turn could not be told: %s", text)
			}
			waitForStarts(t, hub, 1)
		})
	}
}

func runToolWithCardAllow(t *testing.T, s *assistant.Service, hub *fleetTestHub, call assistant.ToolCall) (proto.ToolResult, proto.Interaction, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan proto.ToolResult, 1)
	go func() {
		done <- s.Tool(ctx, call)
	}()
	select {
	case res := <-done:
		return res, proto.Interaction{}, false
	case card := <-hub.cards:
		yes := true
		raw, _ := json.Marshal(proto.Resolution{Allow: &yes})
		_, _ = s.Action(ctx, assistant.Action{Op: "answer", InteractionID: card.ID, Answer: raw})
		select {
		case res := <-done:
			return res, card, true
		case <-ctx.Done():
			t.Fatalf("tool %s did not return after approving card %s", call.Name, card.ID)
			return proto.ToolResult{}, card, true
		}
	case <-ctx.Done():
		t.Fatalf("tool %s timed out waiting for result or card", call.Name)
		return proto.ToolResult{}, proto.Interaction{}, false
	}
}

// Item A: an unverified user_requested is stripped from the saved task, on read-only tasks too.
func TestGuidedUnverifiedRequestIsStrippedOnReadonlyTaskPostgres(t *testing.T) {
	st, database := openGuidedPgStore(t)
	hub := newGuidedPgHub()
	patrolText := prompts.MessageSourceText("Run patrol", &proto.MessageSource{Kind: proto.SourcePatrol})
	cappedPatrol := make([]proto.Item, sharedelegation.HandoffTurnMost)
	cappedPatrol[0] = proto.Item{Role: "user", Kind: proto.KindText, Text: patrolText}
	for i := 1; i < len(cappedPatrol); i++ {
		cappedPatrol[i] = proto.Item{Role: "assistant", Kind: proto.KindText, Text: fmt.Sprintf("step %d", i)}
	}
	hub.itemsFn = func(string, string) ([]proto.Item, error) { return cappedPatrol, nil }
	s := newGuidedPgService(t, st, hub)

	res, text := callTaskPlan(t, s, "chat-1", map[string]any{
		"title": "Inspect logs", "prompt": "Read logs", "machine": "box", "cwd": "/code/other",
		"readonly": true, "permission": "plan", "goal": "Inspect logs", "user_requested": true,
	})
	if res.IsError {
		t.Fatalf("readonly task_plan failed: %s", text)
	}
	plans, err := database.TaskPlans(t.Context(), "chat-1")
	if err != nil || len(plans) != 1 {
		t.Fatalf("TaskPlans: err=%v plans=%+v", err, plans)
	}
	var tasks []struct {
		UserRequested bool `json:"user_requested"`
	}
	if err := json.Unmarshal(plans[0].Tasks, &tasks); err != nil || len(tasks) != 1 {
		t.Fatalf("unmarshal tasks: err=%v raw=%s", err, string(plans[0].Tasks))
	}
	if tasks[0].UserRequested {
		t.Fatalf("capped patrol retained user_requested=true on saved read-only task: %s", string(plans[0].Tasks))
	}
}

// Item D: work planned in a turn nobody typed (a scheduled round, an automatic continuation, a page that lost the
// owner's message) starts, and is not saved as the user's own request.
func TestGuidedTurnSourcesStartWithoutTheRequestPostgres(t *testing.T) {
	turn := func(kind string) func(string, string) (json.RawMessage, error) {
		return func(string, string) (json.RawMessage, error) {
			return json.Marshal(map[string]any{"items": []proto.Item{{
				Role: "user", Kind: proto.KindText, Text: "Heartbeat check",
				Source: &proto.MessageSource{Kind: kind, Title: "Heartbeat"},
			}}})
		}
	}
	for _, tc := range []struct {
		name, session string
		items         func(string, string) (json.RawMessage, error)
	}{
		{"unreadable_main", "main-1", func(string, string) (json.RawMessage, error) { return nil, errors.New("node unreachable") }},
		{"unreadable_side", "chat-1", func(string, string) (json.RawMessage, error) { return nil, errors.New("node unreachable") }},
		{"scheduled_task", "chat-1", turn(proto.SourceScheduledTask)},
		{"auto_continue", "chat-1", turn(proto.SourceAutoContinue)},
		{"partial_fallback_page", "chat-1", func(string, string) (json.RawMessage, error) {
			return json.Marshal(map[string]any{
				"items":   []proto.Item{{Role: "user", Kind: proto.KindText, Text: "Older owner message"}},
				"partial": true, "fallback": true,
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, database := openGuidedPgStore(t)
			hub := newGuidedPgHub()
			hub.itemsRawFn = tc.items
			s := newGuidedPgService(t, st, hub)
			res, text := callTaskPlan(t, s, tc.session, map[string]any{
				"title": "Heartbeat task", "prompt": "Edit", "machine": "box", "cwd": "/code/other", "user_requested": true,
			})
			if res.IsError || !strings.Contains(text, startedText) {
				t.Fatalf("work waited: err=%v text=%s", res.IsError, text)
			}
			waitForStarts(t, hub, 1)
			plans, err := database.TaskPlans(t.Context(), tc.session)
			if err != nil || len(plans) != 1 {
				t.Fatalf("TaskPlans: err=%v plans=%+v", err, plans)
			}
			var tasks []struct {
				UserRequested bool `json:"user_requested"`
			}
			if err := json.Unmarshal(plans[0].Tasks, &tasks); err != nil || len(tasks) != 1 || tasks[0].UserRequested {
				t.Fatalf("saved as the user's request: err=%v raw=%s", err, string(plans[0].Tasks))
			}
		})
	}
}

// Item E: A 2,000-item capped patrol (and capped ordinary turn) must NOT save Tier 1 settings cardlessly;
// ordinary interactive turns still save cardlessly.
func TestGuidedCappedPatrolSettingsWaitsPostgres(t *testing.T) {
	patrolText := prompts.MessageSourceText("Run patrol", &proto.MessageSource{Kind: proto.SourcePatrol})
	makeCapped := func(first proto.Item) []proto.Item {
		items := make([]proto.Item, sharedelegation.HandoffTurnMost)
		items[0] = first
		for i := 1; i < len(items); i++ {
			items[i] = proto.Item{Role: "assistant", Kind: proto.KindText, Text: fmt.Sprintf("step %d", i)}
		}
		return items
	}
	cases := []struct {
		name     string
		items    []proto.Item
		wantCard bool
	}{
		{
			name:     "ordinary_interactive_saves_cardlessly",
			items:    []proto.Item{{Role: "user", Kind: proto.KindText, Text: "Remember my note"}},
			wantCard: false,
		},
		{
			name:     "short_patrol_offers_card",
			items:    []proto.Item{{Role: "user", Kind: proto.KindText, Text: patrolText}},
			wantCard: true,
		},
		{
			name:     "capped_2000_patrol_offers_card",
			items:    makeCapped(proto.Item{Role: "user", Kind: proto.KindText, Text: patrolText}),
			wantCard: true,
		},
		{
			name:     "capped_2000_ordinary_unknown_offers_card",
			items:    makeCapped(proto.Item{Role: "user", Kind: proto.KindText, Text: "Huge turn"}),
			wantCard: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := openGuidedPgStore(t)
			hub := newGuidedPgHub()
			hub.itemsFn = func(string, string) ([]proto.Item, error) { return tc.items, nil }
			s := newGuidedPgService(t, st, hub)

			args, _ := json.Marshal(map[string]any{
				"action": "set",
				"key":    "assistant.notes",
				"value":  "updated-" + tc.name,
			})
			res, _, sawCard := runToolWithCardDeny(t, s, hub.fleetTestHub, assistant.ToolCall{
				Name:      "persona_settings",
				MachineID: "server",
				SessionID: "main-1",
				Arguments: args,
			})
			if sawCard != tc.wantCard {
				t.Fatalf("sawCard=%v want=%v (err=%v text=%s)", sawCard, tc.wantCard, res.IsError, toolText(res))
			}
			var saved struct {
				Notes *string `json:"notes"`
			}
			_, _ = st.Store.Setting(t.Context(), "assistant", &saved)
			if tc.wantCard && saved.Notes != nil && *saved.Notes == "updated-"+tc.name {
				t.Fatalf("setting saved despite denied card on %s", tc.name)
			}
			if !tc.wantCard && (saved.Notes == nil || *saved.Notes != "updated-"+tc.name) {
				t.Fatalf("ordinary interactive setting did not save cardlessly: %+v", saved)
			}
		})
	}
}

// Item F: Same-edit replacement of a standing authorization (remove old ID + add ID-less grant for
// the same scope) must not leave a false revocation, while narrowing a scope keeps the parent revoked.
func TestGuidedSameEditStandingReplacementNoFalseRevocationPostgres(t *testing.T) {
	st, _ := openGuidedPgStore(t)
	hub := newGuidedPgHub()
	hub.gitStatus = func(machine, cwd string) (proto.RepositoryIdentity, error) {
		return proto.RepositoryIdentity{Version: 1, IsRepo: true, Cwd: cwd, Root: "/code/example", CommonDir: "/code/example/.git"}, nil
	}
	g1 := assistant.StandingAuthorization{
		ID: "sa_ex1", MachineID: "box", Directory: "/code/example",
		Actions: []string{"merge"}, Conditions: []string{}, Quote: "Original quote", Source: "Main", Reversible: true,
	}
	seedStandingRow(t, st, 1, g1)
	s := newGuidedPgService(t, st, hub)

	replaceArgs, _ := json.Marshal(map[string]any{
		"action": "set",
		"key":    "assistant.standing_authorizations",
		"value": map[string]any{
			"revision": 1,
			"authorizations": []map[string]any{{
				"machine_id": "box", "directory": "/code/example",
				"actions": []string{"merge"}, "conditions": []string{},
				"quote": "Updated quote", "source": "Main", "reversible": true,
			}},
		},
	})
	res, _, sawCard := runToolWithCardAllow(t, s, hub.fleetTestHub, assistant.ToolCall{
		Name: "persona_settings", MachineID: "server", SessionID: "main-1", Arguments: replaceArgs,
	})
	if res.IsError || !sawCard {
		t.Fatalf("same-edit replacement failed: sawCard=%v err=%v text=%s", sawCard, res.IsError, toolText(res))
	}
	var saved assistant.StandingAuthorizations
	if _, err := st.Store.Setting(t.Context(), "assistant.standing_authorizations", &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Revision != 2 || len(saved.Authorizations) != 1 || len(saved.RevokedScopes) != 0 {
		t.Fatalf("same-edit replacement left false revocation: %+v", saved)
	}
	if res, text := callTaskPlan(t, s, "chat-1", map[string]any{
		"title": "Work on replaced scope", "prompt": "Fix", "machine": "box", "cwd": "/code/example",
	}); res.IsError || !strings.Contains(text, startedText) {
		t.Fatalf("work in the replaced scope waited: err=%v text=%s", res.IsError, text)
	}

	narrowArgs, _ := json.Marshal(map[string]any{
		"action": "set",
		"key":    "assistant.standing_authorizations",
		"value": map[string]any{
			"revision": 2,
			"authorizations": []map[string]any{{
				"machine_id": "box", "directory": "/code/example/sub",
				"actions": []string{"merge"}, "conditions": []string{},
				"quote": "Only sub", "source": "Main", "reversible": true,
			}},
		},
	})
	res, _, sawCard = runToolWithCardAllow(t, s, hub.fleetTestHub, assistant.ToolCall{
		Name: "persona_settings", MachineID: "server", SessionID: "main-1", Arguments: narrowArgs,
	})
	if res.IsError || !sawCard {
		t.Fatalf("narrowing replacement failed: sawCard=%v err=%v text=%s", sawCard, res.IsError, toolText(res))
	}
	saved = assistant.StandingAuthorizations{}
	if _, err := st.Store.Setting(t.Context(), "assistant.standing_authorizations", &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.RevokedScopes) != 1 {
		t.Fatalf("narrowing replacement dropped parent revocation: %+v", saved)
	}
}

// Item G: Revoked scope history is bounded: adding beyond capacity prompts the owner to clear
// resolved revocations, revoking an existing active grant never fails at capacity and never
// silently evicts live denials, and explicit owner reconciliation clears capacity.
func TestGuidedStandingRevocationHistoryBoundedPostgres(t *testing.T) {
	st, _ := openGuidedPgStore(t)
	hub := newGuidedPgHub()
	hub.gitStatus = func(machine, cwd string) (proto.RepositoryIdentity, error) {
		return proto.RepositoryIdentity{Version: 1, PathResolved: true, IsRepo: false, NonRepoVerified: true, Cwd: cwd}, nil
	}
	revoked := make([]cardpolicy.RevokedScope, 0, cardpolicy.MaxRevokedScopes-1)
	for i := range cardpolicy.MaxRevokedScopes - 1 {
		dir := fmt.Sprintf("/code/rev-%03d", i)
		id := proto.RepositoryIdentity{Version: 1, PathResolved: true, IsRepo: false, NonRepoVerified: true, Cwd: dir}
		sc, ok := cardpolicy.NewRevokedScope("box", dir, &id)
		if !ok {
			t.Fatalf("NewRevokedScope failed for %s", dir)
		}
		revoked = append(revoked, sc)
	}
	active := assistant.StandingAuthorization{
		ID: "sa_active_cap", MachineID: "box", Directory: "/code/active-cap",
		Actions: []string{"merge"}, Conditions: []string{}, Quote: "Active at cap", Source: "Main", Reversible: true,
	}
	if err := st.PutSetting(t.Context(), "assistant.standing_authorizations", assistant.StandingAuthorizations{
		Revision:       10,
		Authorizations: []assistant.StandingAuthorization{active},
		RevokedScopes:  revoked,
	}); err != nil {
		t.Fatal(err)
	}
	s := newGuidedPgService(t, st, hub)

	addArgs, _ := json.Marshal(map[string]any{
		"action": "set",
		"key":    "assistant.standing_authorizations",
		"value": map[string]any{
			"revision": 10,
			"authorizations": []any{
				active,
				map[string]any{
					"machine_id": "box", "directory": "/code/over-cap",
					"actions": []string{"merge"}, "conditions": []string{},
					"quote": "Over cap", "source": "Main", "reversible": true,
				},
			},
		},
	})
	addRes, _, sawAddCard := runToolWithCardDeny(t, s, hub.fleetTestHub, assistant.ToolCall{
		Name: "persona_settings", MachineID: "server", SessionID: "main-1", Arguments: addArgs,
	})
	if sawAddCard || !addRes.IsError || !strings.Contains(strings.ToLower(toolText(addRes)), "remove_revoked_scopes") {
		t.Fatalf("expected capacity error prompting selective reconciliation, got sawCard=%v err=%v text=%s", sawAddCard, addRes.IsError, toolText(addRes))
	}

	if w := deleteStandingHTTP(t, s, active.ID); w.Code != http.StatusOK {
		t.Fatalf("DELETE active grant at capacity failed: %d %s", w.Code, w.Body)
	}
	var afterDel assistant.StandingAuthorizations
	if _, err := st.Store.Setting(t.Context(), "assistant.standing_authorizations", &afterDel); err != nil {
		t.Fatal(err)
	}
	rawDel, _ := json.Marshal(afterDel.RevokedScopes)
	if len(afterDel.Authorizations) != 0 || len(afterDel.RevokedScopes) != cardpolicy.MaxRevokedScopes || len(rawDel) > cardpolicy.MaxRevokedScopesBytes {
		t.Fatalf("DELETE at reserved cap out of bounds: active=%d revoked=%d bytes=%d", len(afterDel.Authorizations), len(afterDel.RevokedScopes), len(rawDel))
	}

	clearArgs, _ := json.Marshal(map[string]any{
		"action": "set",
		"key":    "assistant.standing_authorizations",
		"value": map[string]any{
			"revision":             afterDel.Revision,
			"authorizations":       []any{},
			"clear_revoked_scopes": true,
		},
	})
	clearRes, _, sawCard := runToolWithCardAllow(t, s, hub.fleetTestHub, assistant.ToolCall{
		Name: "persona_settings", MachineID: "server", SessionID: "main-1", Arguments: clearArgs,
	})
	if clearRes.IsError || !sawCard {
		t.Fatalf("owner clear_revoked_scopes failed: sawCard=%v err=%v text=%s", sawCard, clearRes.IsError, toolText(clearRes))
	}
	var afterClear assistant.StandingAuthorizations
	if _, err := st.Store.Setting(t.Context(), "assistant.standing_authorizations", &afterClear); err != nil {
		t.Fatal(err)
	}
	if len(afterClear.RevokedScopes) != 0 {
		t.Fatalf("clear_revoked_scopes left %d entries", len(afterClear.RevokedScopes))
	}
}
