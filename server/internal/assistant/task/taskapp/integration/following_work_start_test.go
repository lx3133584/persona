package integration_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// followed is a hub where conversation's read-only Agent on box has finished with its to-do still open, and mini is
// another computer.
func followed(t *testing.T, conversation string) (*startFixture, string) {
	t.Helper()
	f := newStartFixture(t)
	hub := f.hub
	hub.resumeFakeHub.mu.Lock()
	hub.devices = append(hub.devices, assistant.Device{ID: "mini", Name: "Mini", Home: "/example/home", Online: true, Reachable: true, ClaudeVersion: "2.1.0"})
	hub.resumeFakeHub.mu.Unlock()
	id, _ := startReadonlyAuditFrom(t, f.s, hub, conversation, "Look at the sample files", false)
	return f, id
}

// Work that goes on from earlier work of the owner's starts like new work: another Agent on the same to-do, a writable
// task after a read-only one, on the same computer or another.
func TestFollowingWorkStartsWithoutACard(t *testing.T) {
	for _, conversation := range []string{"conv1", "lead1", "side1"} {
		for name, more := range map[string]map[string]any{
			"writable after read-only":                      {},
			"writable after read-only, on another computer": {"machine": "mini"},
			"with a last step the owner decides":            {"owner_step": "irreversible"},
			"read-only again":                               {"readonly": true, "permission": ""},
		} {
			t.Run(conversation+" "+name, func(t *testing.T) {
				f, id := followed(t, conversation)
				task := map[string]any{"continues": id, "continues_why": "Carry out what the first Agent found", "permission": proto.ModeBypass}
				for k, v := range more {
					task[k] = v
				}
				out := f.plan(conversation, task)
				if plans := f.waiting(); len(plans) != 0 || strings.Contains(out, "needs the user's Start") {
					t.Fatalf("the following work waits for a Start card: %s", out)
				}
				waitWorkspaceCond(t, "the next Agent to start", func() bool { return f.hub.cleanupStarts() == 2 })
				if pushes := f.hub.pushes.Load(); pushes != 0 {
					t.Fatalf("starting work sent %d pushes", pushes)
				}
			})
		}
	}
}

// instructions is what the nth Agent started was told.
func (f *startFixture) instructions(n int) string {
	f.t.Helper()
	waitWorkspaceCond(f.t, "the next Agent to start", func() bool { return f.hub.cleanupStarts() >= n })
	f.hub.wsMu.Lock()
	defer f.hub.wsMu.Unlock()
	start := f.hub.backendStarts[n-1]
	return fmt.Sprint(start["prompt"], "\n", start["task_instructions"])
}

// Another Agent that takes over unfinished work asks before the same step as the first, however it came to take over,
// until a plan names another step.
func TestAnotherAgentKeepsTheOwnersStep(t *testing.T) {
	step := map[string]string{"money": "spending money", "outward": "speaking to other people as the user", "irreversible": "something that cannot be undone"}
	asks := func(t *testing.T, got, kind string) {
		t.Helper()
		for each, words := range step {
			if want := each == kind; strings.Contains(got, "This task ends in a step only the user may decide: "+words) != want {
				t.Fatalf("the Agent is told to ask before %s = %v, want %v: %s", words, !want, want, got)
			}
		}
	}
	begin := func(t *testing.T, kind string, task map[string]any) (*startFixture, string) {
		t.Helper()
		_, store := openTerminalTestDB(t)
		f := newStartFixtureOn(t, store)
		first := map[string]any{"owner_step": kind}
		maps.Copy(first, task)
		f.plan("side1", first)
		asks(t, f.instructions(1), kind)
		var id string
		waitWorkspaceCond(t, "the Agent to be linked", func() bool { id = onlyTodoWithAgent(t, f.s); return id != "" })
		finishAgents(f.hub)
		return f, id
	}
	takeOver := func(t *testing.T, f *startFixture, id string, n int, more map[string]any) string {
		t.Helper()
		task := map[string]any{"continues": id, "continues_why": "Finish the same work", "permission": proto.ModeDefault}
		maps.Copy(task, more)
		if out := f.plan("side1", task); strings.Contains(out, "needs the user's Start") {
			t.Fatalf("taking over waits for a Start card: %s", out)
		}
		return f.instructions(n)
	}
	linked := func(t *testing.T, f *startFixture, n int) {
		t.Helper()
		waitWorkspaceCond(t, "the next Agent to be linked", func() bool {
			agents, _ := json.Marshal(listedTodos(t, f.s))
			return strings.Contains(string(agents), fmt.Sprintf(`"sess-fresh-%d"`, n))
		})
		finishAgents(f.hub)
	}
	for kind := range step {
		t.Run(kind+" by a plan", func(t *testing.T) {
			f, id := begin(t, kind, nil)
			asks(t, takeOver(t, f, id, 2, nil), kind)
			linked(t, f, 2)
			asks(t, takeOver(t, f, id, 3, nil), kind) // and by the next one
		})
		t.Run(kind+" read-only", func(t *testing.T) {
			f, id := begin(t, kind, map[string]any{"readonly": true})
			asks(t, takeOver(t, f, id, 2, map[string]any{"readonly": true, "permission": ""}), kind)
		})
		t.Run(kind+" by the owner's choice of another Agent", func(t *testing.T) {
			f, id := begin(t, kind, nil)
			f.handOff(id)
			asks(t, f.instructions(2), kind)
		})
		t.Run(kind+" by a message once the first has stopped", func(t *testing.T) {
			f, id := begin(t, kind, nil)
			f.hub.resumeFakeHub.mu.Lock()
			for i := range f.hub.resumeFakeHub.sessions["box"] {
				c := &f.hub.resumeFakeHub.sessions["box"][i]
				c.Status, c.Capabilities = proto.StatusOffline, &proto.SessionCapabilities{Read: true}
			}
			f.hub.resumeFakeHub.mu.Unlock()
			requireCleanupHTTP(t, f.s, http.MethodPost, "/api/v1/assistant/conversations/side1/route", map[string]any{"todo_id": id, "text": "Go on with it"})
			asks(t, f.instructions(2), kind)
		})
	}
	t.Run("a plan names another step", func(t *testing.T) {
		f, id := begin(t, "money", nil)
		asks(t, takeOver(t, f, id, 2, map[string]any{"owner_step": "irreversible"}), "irreversible")
		linked(t, f, 2)
		asks(t, takeOver(t, f, id, 3, nil), "irreversible")
		var list struct {
			Todos []struct{ Notes string }
		}
		if err := json.Unmarshal(requireCleanupHTTP(t, f.s, http.MethodGet, "/api/v1/todos", nil), &list); err != nil {
			t.Fatal(err)
		}
		if notes := list.Todos[0].Notes; !strings.HasPrefix(notes, "Before the step that cannot be undone") || strings.Contains(notes, "Before it spends money") {
			t.Fatalf("the to-do names the wrong step: %q", notes)
		}
	})
	t.Run("work without such a step", func(t *testing.T) {
		f, id := begin(t, "", nil)
		asks(t, takeOver(t, f, id, 2, nil), "")
	})
}

// A visitor's conversation does not get further with a to-do of its own than with new work.
func TestFollowingWorkOfAVisitorStillAsks(t *testing.T) {
	f := newStartFixture(t)
	out := f.plan("visitor1", nil)
	card := f.held(out)
	requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+card.ID+"/start", nil)
	waitWorkspaceCond(t, "the allowed work to start", func() bool { return f.hub.cleanupStarts() == 1 })
	var id string
	waitWorkspaceCond(t, "the Agent to be linked", func() bool { id = onlyTodoWithAgent(t, f.s); return id != "" })
	finishAgents(f.hub)
	out = f.plan("visitor1", map[string]any{"continues": id, "continues_why": "Go on", "permission": proto.ModeBypass, "title": "Tidy the rest"})
	if plans := f.waiting(); len(plans) != 1 || !strings.Contains(out, "needs the user's Start") || f.hub.cleanupStarts() != 1 {
		t.Fatalf("a visitor's following work did not wait for the owner: %s", out)
	}
}

// A start that failed is retried by its supervisor without the owner, whatever its last step is.
func TestFailedStartIsRetriedWithoutACard(t *testing.T) {
	for _, step := range []string{"", "money", "outward", "irreversible"} {
		t.Run("owner step "+step, func(t *testing.T) {
			_, store := openTerminalTestDB(t)
			f := newStartFixtureOn(t, store)
			f.hub.setStartErr(&rpc.Error{Code: proto.CodeStartLineRejected, Message: "the new tab did not take the start line"})
			f.plan("side1", map[string]any{"owner_step": step})
			var id string
			waitWorkspaceCond(t, "the start to fail", func() bool { id = onlyFailedTodo(t, f.s); return id != "" })
			f.hub.setStartErr(nil)
			if out, err := runToolJSON(t, f.s, "side1", "task_retry", map[string]any{"todo_id": id, "reason": "The computer is back"}); err != nil {
				t.Fatalf("task_retry: %s (%v)", out, err)
			}
			waitWorkspaceCond(t, "the retried Agent to start", func() bool { return f.hub.cleanupStarts() == 1 })
			if plans := f.waiting(); len(plans) != 0 {
				t.Fatalf("the retry waits for a Start card: %+v", plans)
			}
		})
	}
}

// A retry runs in what was left of the permission the call named, whatever its launcher would give the work by itself.
func TestARetryKeepsTheLoweredPermission(t *testing.T) {
	const writes, reads, readsByCapability, onlyReads, promptOnly = "writes", "reads", "reads by capability", "names only that it reads", "reads, told only in words"
	for _, tc := range []struct{ kind, first, launcher, want string }{
		{writes, "", "", proto.ModeDefault}, {writes, "", "claude", proto.ModeDefault}, {writes, "", "codex", proto.ModeDefault},
		{writes, "codex", "claude", proto.ModeDefault},
		{reads, "", "", proto.ModeDefault}, {reads, "", "claude", proto.ModeDefault}, {reads, "", "codex", proto.ModePlan},
		{reads, "codex", "claude", proto.ModeDefault}, {readsByCapability, "codex", "claude", proto.ModeDefault},
		{promptOnly, "", "codex", proto.ModeDefault}, {promptOnly, "codex", "claude", proto.ModeDefault},
		{onlyReads, "codex", "claude", proto.ModeBypass}, // the owner's own setting for the launcher
	} {
		t.Run(fmt.Sprintf("%s, %q then %q", tc.kind, tc.first, tc.launcher), func(t *testing.T) {
			_, store := openTerminalTestDB(t)
			f := newStartFixtureOn(t, store)
			more := map[string]any{"permission": "auto", "readonly": tc.kind != writes, "launcher": tc.first}
			switch tc.kind {
			case readsByCapability:
				more["readonly"], more["capability"] = false, "readonly"
			case onlyReads:
				more["permission"] = proto.ModePlan
			case promptOnly:
				f.restart(store, map[string]any{"readonly_mode": "prompt", "default_permission_mode": proto.ModeBypass}, nil)
			}
			f.hub.setStartErr(&rpc.Error{Code: proto.CodeStartLineRejected, Message: "the new tab did not take the start line"})
			f.plan("asks1", more)
			var id string
			waitWorkspaceCond(t, "the start to fail", func() bool { id = onlyFailedTodo(t, f.s); return id != "" })
			f.hub.setStartErr(nil)
			requireCleanupHTTP(t, f.s, http.MethodPost, "/api/v1/todos/"+id+"/retry", map[string]any{"launcher": tc.launcher})
			waitWorkspaceCond(t, "the retried Agent to start", func() bool { return f.hub.cleanupStarts() == 1 })
			f.hub.wsMu.Lock()
			defer f.hub.wsMu.Unlock()
			if got, _ := f.hub.backendStarts[0]["permission_mode"].(string); got != tc.want {
				t.Fatalf("the retry started in %q, want %q", got, tc.want)
			}
		})
	}
}

type listedTodo struct {
	ID         string
	StartError string `json:"start_error"`
	Agents     []struct {
		SessionID string `json:"session_id"`
	}
}

func listedTodos(t *testing.T, s *assistant.Service) []listedTodo {
	t.Helper()
	return request[struct{ Todos []listedTodo }](t, s, http.MethodGet, "/api/v1/todos", "full", nil, http.StatusOK).Todos
}

func onlyTodoWithAgent(t *testing.T, s *assistant.Service) string {
	t.Helper()
	for _, todo := range listedTodos(t, s) {
		if len(todo.Agents) == 1 && todo.Agents[0].SessionID != "" {
			return todo.ID
		}
	}
	return ""
}

func onlyFailedTodo(t *testing.T, s *assistant.Service) string {
	t.Helper()
	if i := slices.IndexFunc(listedTodos(t, s), func(todo listedTodo) bool { return todo.StartError != "" }); i >= 0 {
		return listedTodos(t, s)[i].ID
	}
	return ""
}

// finishAgents ends the turn of every Agent on box.
func finishAgents(h *readonlyFollowupHub) {
	h.resumeFakeHub.mu.Lock()
	defer h.resumeFakeHub.mu.Unlock()
	for i := range h.resumeFakeHub.sessions["box"] {
		c := &h.resumeFakeHub.sessions["box"][i]
		c.Status, c.State = proto.StatusDone, proto.StateIdle
		c.Capabilities = &proto.SessionCapabilities{Read: true, Send: true, StopCause: proto.StopTaskCompleted}
	}
}
