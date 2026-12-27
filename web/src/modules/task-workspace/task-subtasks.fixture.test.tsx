// @vitest-environment jsdom
// How a task's page says its subtasks stand (`subtasks` in spec/fixtures/task-detail/cases.json). The iPhone replays the
// same cases (apple/PersonaTests/TaskDetailFixtureTests.swift).
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../../spec/fixtures/task-detail/cases.json";
import { clearTaskCache, type TaskDetailsResponse } from "../../features/tasks";
import { TaskDetailHeaderContext, type TaskDetailBreadcrumbData } from "../../views/tasks/TaskDetailHeaderContext";
import { clearWorkspaceCache } from "./api";
import { TaskWorkspaceDetailContext } from "./TaskWorkspaceDetailContext";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const detail = {
  task: { id: "todo_0", manager: "assistant", title: "The task", phase: "working", updated_at: "2026-12-25T09:30:00Z" },
  criteria: [], rounds: [], decisions: [], links: [],
} as unknown as TaskDetailsResponse;

beforeEach(() => {
  clearTaskCache();
  clearWorkspaceCache();
});
afterEach(() => {
  vi.unstubAllGlobals();
  clearTaskCache();
  clearWorkspaceCache();
});

describe("spec/fixtures/task-detail/cases.json, subtasks", () => {
  it.each(fixture.subtasks.map((c) => [c.name, c] as const))("%s", async (_name, c) => {
    vi.stubGlobal("fetch", vi.fn((input: string) => {
      const path = new URL(input, "http://hub.example.com").pathname;
      if (path.endsWith("/hierarchy/todo_0")) {
        return Promise.resolve(Response.json({ task_id: "todo_0", part_of: "", children: c.child_items.map((x) => x.id), child_items: c.child_items }));
      }
      return Promise.resolve(Response.json(path.endsWith("/board") ? { status_groups: [], direction_groups: [] } : {}));
    }));
    let shown: TaskDetailBreadcrumbData | null = null;
    const root = createRoot(document.createElement("div"));
    await act(async () => {
      root.render(
        <TaskDetailHeaderContext.Provider value={{ setBreadcrumb: (data) => { shown = data; }, setTools: () => {} }}>
          <TaskWorkspaceDetailContext taskId="todo_0" manager="assistant" detail={detail} canWrite onOpenTask={() => {}} onMutated={() => {}} />
        </TaskDetailHeaderContext.Provider>,
      );
    });
    for (let i = 0; i < 8; i++) await act(async () => { await Promise.resolve(); });
    const progress = (shown as TaskDetailBreadcrumbData | null)?.childProgress;
    await act(async () => root.unmount());
    expect(progress ? { done: progress.done, total: progress.total, needs_you: progress.needsYou ?? 0 } : null).toEqual(c.shows);
  });
});
