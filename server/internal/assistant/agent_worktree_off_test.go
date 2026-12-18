//go:build !assistant_shard || assistant_task

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/toolfold"
)

func TestWorktreeOffDispatchEntrypoints(t *testing.T) {
	const direct = `{"machine":"box","cwd":"/code/app","prompt":"Inspect"}`
	const branch = `{"machine":"box","cwd":"/code/app","prompt":"Inspect","worktree":{"branch":"fix/login"}}`
	t.Run("agent_start", func(t *testing.T) {
		s, f := newTaskService(t)
		setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
		ctx := i18n.With(t.Context(), "zh-Hans")
		_, err := s.runTool(ctx, "server", "conv9", "agent_start", json.RawMessage(branch))
		if err == nil || !strings.Contains(err.Error(), "自行创建") || len(f.worktrees) != 0 || len(f.starts) != 0 {
			t.Fatalf("wanted worktree refusal before launch: err=%v worktrees=%v starts=%v", err, f.worktrees, f.starts)
		}
		if _, err := s.runTool(ctx, "server", "conv9", "agent_start", json.RawMessage(direct)); err != nil {
			t.Fatal(err)
		}
		if len(f.starts) != 1 || f.starts[0]["cwd"] != "/code/app" || len(f.worktrees) != 0 {
			t.Fatalf("wanted direct launch: starts=%v worktrees=%v", f.starts, f.worktrees)
		}
	})
	t.Run("dispatch_start", func(t *testing.T) {
		s, f, _ := newDispatchService(t, true)
		setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
		r := dispatchCall(s, "mac", "caller-0001", "dispatch_start", branch)
		if !r.IsError || !strings.Contains(resultText(r), "自行创建") || len(f.worktrees) != 0 || len(f.starts) != 0 {
			t.Fatalf("wanted worktree refusal before launch: result=%s worktrees=%v starts=%v", resultText(r), f.worktrees, f.starts)
		}
		r = dispatchCall(s, "mac", "caller-0001", "dispatch_start", direct)
		if r.IsError || len(f.starts) != 1 || f.starts[0]["cwd"] != "/code/app" || len(f.worktrees) != 0 {
			t.Fatalf("wanted direct launch: result=%s starts=%v worktrees=%v", resultText(r), f.starts, f.worktrees)
		}
	})
	t.Run("dispatch_start replays an already recorded worktree receipt", func(t *testing.T) {
		_, f, _ := newDispatchService(t, true)
		store := newMemA2AStore()
		s := newServiceOn(t, f, store)
		const args = `{"machine":"box","cwd":"/code/app","prompt":"Inspect","worktree":{"branch":"fix/login"},"message_id":"dispatch-worktree"}`
		first := dispatchCall(s, "mac", "caller-0001", "dispatch_start", args)
		if first.IsError || !strings.Contains(resultText(first), "A2A task") || len(f.starts) != 1 {
			t.Fatalf("fixture must record a dispatch: %s, starts=%d", resultText(first), len(f.starts))
		}
		worktreeCalls := len(f.worktrees)
		setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
		again := dispatchCall(s, "mac", "caller-0001", "dispatch_start", args)
		if again.IsError || !strings.Contains(resultText(again), "A2A task") || len(f.starts) != 1 || len(f.worktrees) != worktreeCalls {
			t.Fatalf("expected existing receipt without new checkout: %s, starts=%d worktree calls=%d", resultText(again), len(f.starts), len(f.worktrees))
		}
	})
	t.Run("task_dispatch", func(t *testing.T) {
		s, f := workspaceTaskService(t)
		setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
		args, err := toolfold.DispatchPlan(json.RawMessage(`{"title":"Fix login","prompt":"Fix login","machine":"box","cwd":"/code/app","readonly":false,"user_requested":false,"workspace":"new"}`))
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.toolTaskPlan(t.Context(), "workspace-chat", args)
		if err == nil || !strings.Contains(err.Error(), "自行创建") || len(f.worktrees) != 0 || len(f.starts) != 0 {
			t.Fatalf("wanted refusal of compact workspace new: err=%v worktrees=%v starts=%v", err, f.worktrees, f.starts)
		}
	})
	t.Run("task_retry rechecks current preference", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			s, f := workspaceTaskService(t)
			setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "prefer-new" })
			f.failWorktree = errors.New("branch already checked out")
			p := workspacePlan(t, s, "")
			if _, err := s.startPlan(ctx, p.ID, nil, false); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			todo := onlyTodo(s)
			if !todo.failedStart() || len(f.worktrees) == 0 {
				t.Fatalf("fixture did not try to make the inferred checkout: start_error=%q worktrees=%v", todo.StartError, f.worktrees)
			}
			worktreeCalls := len(f.worktrees)
			setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
			f.failWorktree = nil
			if _, err := s.retryTask(ctx, todo.ID); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if len(f.worktrees) != worktreeCalls || len(f.starts) != 1 || f.starts[0]["cwd"] != "/code/app" {
				t.Fatalf("wanted retry in cwd without further worktree RPCs: starts=%v worktrees=%v (before retry %d)", f.starts, f.worktrees, worktreeCalls)
			}
		})
	})
	t.Run("continues reuses the given directory", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			s, f := workspaceTaskService(t)
			f.failStart = errors.New("launcher failed")
			p := workspacePlan(t, s, `"none"`)
			if _, err := s.startPlan(ctx, p.ID, nil, false); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			todo := onlyTodo(s)
			f.failStart = nil
			setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
			args, _ := json.Marshal(map[string]any{"tasks": []map[string]any{{
				"title": "Fix login again", "prompt": "Carry on fixing login", "machine": "box", "cwd": "/code/app",
				"permission": "bypassPermissions", "why": "the repository is on box", "continues": todo.ID,
				"continues_why": "The first start failed", "goal": "login works", "done_when": []string{"a test covers it"}, "expect_minutes": 20,
			}}})
			if _, err := s.toolTaskPlan(ctx, "workspace-chat", args); err != nil {
				t.Fatal(err)
			}
			_, plans, err := s.feed(ctx, "workspace-chat", time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			p = nil
			for _, candidate := range plans {
				if candidate.State == planOpen {
					p = candidate
					break
				}
			}
			if p == nil {
				t.Fatal("missing open continuation plan")
			}
			if p.Tasks[0].Workspace == nil || p.Tasks[0].Workspace.Mode != "none" {
				t.Fatalf("continuation did not keep the provided cwd: %+v", p.Tasks[0].Workspace)
			}
			if _, err := s.startPlan(ctx, p.ID, nil, false); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if len(f.worktrees) != 0 || len(f.starts) != 2 || f.starts[1]["cwd"] != "/code/app" {
				t.Fatalf("wanted continuation in cwd: starts=%v worktrees=%v", f.starts, f.worktrees)
			}
		})
	})
	t.Run("role handoff changes runtime without creating a tree", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newServiceOn(t, f, newPipelineTestStore())
		enablePipeline(t, s, map[string]assistantwire.ModelTier{
			"dev": {Launcher: "claude", DisplayName: "Developer", Description: "Implements the change."},
		})
		setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
		todo := roleTestTodo(t, s, "Fix login", "server", "s9", "codex", "/code/app")
		p, err := s.createRolePipelineDocument(t.Context(), todo, assistantwire.RolePipelineStartRequest{
			Stages: []assistantwire.RolePipelineStage{{Role: "@dev", Prompt: "Fix login"}},
		}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		s.handoffRoleStage(t.Context(), todo, p, 0)
		waitFor(t, "role handoff start in current cwd", func() bool {
			return len(startsOf(f)) == 1
		})
		starts := startsOf(f)
		if len(f.worktrees) != 0 || len(starts) != 1 || starts[0]["cwd"] != "/code/app" {
			t.Fatalf("wanted role handoff in current cwd: starts=%v worktrees=%v", starts, f.worktrees)
		}
	})
	t.Run("managed prepare does not reach the node", func(t *testing.T) {
		s, f := workspaceTaskService(t)
		setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
		w := request(s, http.MethodPost, "/api/v1/todos/todo-example/backend-workspace/prepare", `{"operation_id":"op-example","machine_id":"box","layout":"container"}`)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "自行创建") || countDeviceCalls(f, "box", "task.workspace.prepare") != 0 {
			t.Fatalf("wanted managed prepare to be refused by preference: HTTP %d %s", w.Code, w.Body.String())
		}
	})
}
