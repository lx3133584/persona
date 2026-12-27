// @vitest-environment jsdom
// Task lists longer than a page (spec/fixtures/task-paging/README.md). The iPhone replays the same cases
// (apple/PersonaTests/TaskPagingFixtureTests.swift).
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../../spec/fixtures/task-paging/cases.json";
import { clearTaskCache, getCachedTaskList, setCachedTaskList, taskID, taskManagerID, type TaskListApiFilter, type TaskSummary } from "../../features/tasks";
import { credentialOwner } from "../../lib/api";
import { useTaskTitleHydration } from "./useTaskTitleHydration";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const task = (n: number, phase: TaskSummary["phase"]): TaskSummary => ({
  id: taskID(`todo_${n}`), manager: taskManagerID("team-mgr"), title: `Task ${n}` as never, phase, updated_at: "2026-12-01T10:00:00Z",
});
const numbers = (n: number) => Array.from({ length: n }, (_, i) => i + 1);

beforeEach(() => clearTaskCache());
afterEach(() => {
  vi.unstubAllGlobals();
  clearTaskCache();
});

describe("spec/fixtures/task-paging/cases.json", () => {
  it("is the task_paging operation", () => expect(fixture.operation).toBe("task_paging"));

  it.each(fixture.list.map((c) => [c.name, c] as const))("list: %s", (_name, { input, expected }) => {
    const filter = input.filter as TaskListApiFilter;
    const all = numbers(input.total).map((n) => task(n, "done"));
    for (let at = 0; at < all.length; at += input.page) {
      const more = at + input.page < all.length;
      setCachedTaskList("team-mgr", {
        tasks: all.slice(at, at + input.page), counts: { open: 0, closed: input.total, needs_you: 0 },
        nextCursor: more ? `after-${at + input.page}` : undefined, revision: "rev-1", fetchedAt: 0,
      }, at === 0 ? "replace" : "append", filter);
    }
    const list = getCachedTaskList("team-mgr", filter)!;
    expect({ rows: list.tasks.length, first: list.tasks[0].id, last: list.tasks.at(-1)!.id }).toEqual(expected);
    expect(list.nextCursor).toBeUndefined();
  });

  it.each(fixture.titles.map((c) => [c.name, c] as const))("titles: %s", async (_name, { input, expected }) => {
    vi.stubGlobal("fetch", vi.fn((url: string) => {
      const n = Number(new URL(url, "http://hub.example.com").pathname.split("todo_").pop());
      return Promise.resolve(Response.json({ task: task(n, "working"), criteria: [], rounds: [], decisions: [], links: [] }));
    }));
    const ids = numbers(input.open).map((n) => `todo_${n}`);
    let titles: string[] = [];
    function Board() {
      const { resolveTaskTitle } = useTaskTitleHydration({ taskIds: ids, manager: "team-mgr", owner: credentialOwner() });
      titles = ids.map((id) => resolveTaskTitle(id, ""));
      return null;
    }
    const root = createRoot(document.createElement("div"));
    await act(async () => root.render(<Board />));
    await vi.waitFor(async () => {
      await act(async () => { await Promise.resolve(); });
      expect(titles.filter(Boolean)).toHaveLength(expected.titled);
    }, { timeout: 5000, interval: 1 });
    expect(titles).toEqual(numbers(input.open).map((n) => `Task ${n}`));
    await act(async () => root.unmount());
  });
});
