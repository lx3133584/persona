//go:build !assistant_shard || assistant_task

package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/workspacenaming"
)

func TestTaskWorkspacePreferenceNone(t *testing.T) {
	t.Run("settings accept and persist none", func(t *testing.T) {
		s, f := workspaceTaskService(t)
		f.settings = nil
		s = newTestService(t, f)
		w := request(s, http.MethodPut, "/api/v1/assistant", `{"task_workspace_preference":"none"}`)
		if w.Code != http.StatusOK || s.view(t.Context(), false).TaskWorkspacePreference != "none" {
			t.Fatalf("PUT none: %d %s", w.Code, w.Body.String())
		}
	})
	t.Run("settings tool stages none for approval", func(t *testing.T) {
		s, f := workspaceTaskService(t)
		f.settings = nil
		s = newTestService(t, f)
		change, err := s.setTaskWorkspacePreference(t.Context(), json.RawMessage(`"none"`))
		if err != nil {
			t.Fatal(err)
		}
		if s.taskWorkspacePreference(t.Context()) != "prefer-existing" {
			t.Fatal("setting changed before approval")
		}
		if _, err := change.apply(t.Context()); err != nil || s.taskWorkspacePreference(t.Context()) != "none" {
			t.Fatalf("approved none was not saved: %v", err)
		}
	})
	t.Run("resolve without probing a busy Git directory", func(t *testing.T) {
		s, f := busyCwdService(t, nil)
		setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
		task := PlanTask{Machine: "box", Cwd: "/code/app"}
		if err := s.resolveTaskWorkspace(t.Context(), &task); err != nil {
			t.Fatal(err)
		}
		if task.Workspace.Mode != "none" || task.WorkspaceResolved.Path != "/code/app" || countDeviceCalls(f, "box", "worktree.status") != 0 || len(f.worktrees) != 0 {
			t.Fatalf("wanted cwd and no Git inference: workspace=%+v resolved=%+v status probes=%d worktree calls=%v",
				task.Workspace, task.WorkspaceResolved, countDeviceCalls(f, "box", "worktree.status"), f.worktrees)
		}
	})
	t.Run("busy Git directory still launches", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, f := busyCwdService(t, nil)
			setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
			p := workspacePlan(t, s, "")
			if _, err := s.startPlan(context.Background(), p.ID, nil, false); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if len(f.starts) != 1 || f.starts[0]["cwd"] != "/code/app" || len(f.worktrees) != 0 || len(s.tasks.workspaceClaims) != 0 {
				t.Fatalf("wanted one direct start and no claim: starts=%v worktrees=%v claims=%v", f.starts, f.worktrees, s.tasks.workspaceClaims)
			}
		})
	})
	t.Run("persisted inferred container preview falls back to its source", func(t *testing.T) {
		st := newContainerWorkspaceMemStore()
		h := newWorkspaceTestHarness(t, st)
		s, f := h.s, h.f
		setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
		preview := PlanTask{TodoID: "todo-preview", Machine: "box", Cwd: "/wt/container", Workspace: &TaskWorkspace{Mode: workspaceContainer,
			Container: &ContainerWorkspaceSelection{SelectedRepoIDs: []string{"repo-example"}}}, WorkspaceInferred: true,
			WorkspaceResolved: &TaskWorkspaceResolved{Machine: "box", Path: "/wt/container"}, inferredWorkspaceSource: "/code/app"}
		row := db.TaskPlanRow{Tasks: marshalPlanTasks([]PlanTask{preview})}
		task := planFromRow(row).Tasks[0]
		task.planID = "plan-preview"
		if err := s.admitTaskWorkspace(t.Context(), &task); err != nil {
			t.Fatal(err)
		}
		if task.Cwd != "/code/app" || task.Workspace.Mode != workspaceNone || len(f.worktrees) != 0 || countDeviceCalls(f, "box", "task.workspace.prepare") != 0 {
			t.Fatalf("wanted recorded source cwd and no checkout: cwd=%q workspace=%+v worktrees=%v", task.Cwd, task.Workspace, f.worktrees)
		}
	})
	t.Run("frozen operation survives a crash before receipt", func(t *testing.T) {
		st := newContainerWorkspaceMemStore()
		h := newWorkspaceTestHarness(t, st)
		setSettings(t, h.s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
		task := PlanTask{TodoID: "todo-frozen", planID: "plan-example", Machine: "box", Cwd: "/code/app",
			Workspace: &TaskWorkspace{Mode: workspaceNew}, WorkspaceInferred: true}
		op := task.dispatchedWorkspaceOperationID()
		st.wmu.Lock()
		st.naming[op] = workspacenaming.Plan{RootPath: "/wt/frozen", Source: workspacenaming.Source{TodoID: task.TodoID}}
		st.wmu.Unlock()
		err := h.s.admitTaskWorkspace(t.Context(), &task)
		if err == nil || !strings.Contains(err.Error(), "自行创建") || task.Workspace.Mode != workspaceNew || len(h.f.worktrees) != 0 {
			t.Fatalf("wanted frozen checkout refusal without downgrade: err=%v workspace=%+v", err, task.Workspace)
		}
	})
	t.Run("ready managed retry cannot shed its custody", func(t *testing.T) {
		s, f := workspaceTaskService(t)
		setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
		task := PlanTask{Machine: "box", Cwd: "/wt/app/old", Workspace: &TaskWorkspace{Mode: workspaceNew}, WorkspaceInferred: true,
			WorkspaceResolved: &TaskWorkspaceResolved{Machine: "box", Path: "/wt/app/old", OperationID: "op-example", Created: true}}
		err := s.admitTaskWorkspace(t.Context(), &task)
		if err == nil || !strings.Contains(err.Error(), "自行创建") || task.WorkspaceResolved == nil || task.WorkspaceResolved.OperationID != "op-example" || len(f.worktrees) != 0 {
			t.Fatalf("expected prepared managed retry to be refused with custody intact: err=%v workspace=%+v worktree calls=%v", err, task.WorkspaceResolved, f.worktrees)
		}
	})
	for _, tc := range []struct{ name, workspace string }{
		{"new shorthand", `"new"`},
		{"new branch", `{"new":{"branch":"task/example"}}`},
		{"container", `{"container":{"selected_repo_ids":["repo-example"]}}`},
		{"backend", `{"backend":{"operation_id":"op-example"}}`},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			s, f := workspaceTaskService(t)
			setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
			_, err := s.toolTaskPlan(t.Context(), "workspace-chat", json.RawMessage(`{"tasks":[{"title":"Fix login","prompt":"Fix login and add tests","machine":"box","cwd":"/code/app","workspace":`+tc.workspace+`}]}`))
			if err == nil || !strings.Contains(i18n.Localize(err, "zh-Hans"), "自行创建") || len(f.worktrees) != 0 || len(f.starts) != 0 {
				t.Fatalf("wanted self-managed worktree guidance and no launch: err=%v worktrees=%v starts=%v", err, f.worktrees, f.starts)
			}
		})
	}
}
