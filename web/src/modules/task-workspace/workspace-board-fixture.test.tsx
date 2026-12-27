// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../../spec/fixtures/todo-board/workspace.json";
import { clearTaskCache, taskID, taskManagerID, type TaskSummary } from "../../features/tasks";
import { reset } from "../../lib/store";
import { clearWorkspaceCache } from "./api";
import { TaskWorkspaceBoard } from "./TaskWorkspaceBoard";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const PHASES: Record<string, TaskSummary["phase"]> = { needs_you: "needs_you", in_progress: "working", waiting: "waiting", done: "done", cancelled: "cancelled" };

// Where the board puts each open task (spec/fixtures/todo-board/README.md, "workspace.json"); the iPhone replays the same
// cases in apple/PersonaTests/TaskWorkspaceBoardTests.swift, and the server's test writes `input.board`.
describe("the task board (spec/fixtures/todo-board/workspace.json)", () => {
  let host: HTMLDivElement;
  let root: Root;
  beforeEach(() => {
    localStorage.clear();
    clearTaskCache();
    clearWorkspaceCache();
    host = document.createElement("div");
    document.body.append(host);
    root = createRoot(host);
  });
  afterEach(async () => {
    await act(async () => root.unmount());
    host.remove();
    reset();
    vi.unstubAllGlobals();
    localStorage.clear();
  });

  const board = async (c: (typeof fixture.cases)[number]) => {
    const answer = (body: unknown) => Promise.resolve(Response.json(body));
    vi.stubGlobal("fetch", vi.fn((input: string) => {
      const url = new URL(input, "http://hub.example.com");
      // The case's board is the one with open children: a board asked for without them is not it.
      if (url.pathname.endsWith("/board")) return answer(url.searchParams.get("include_open_children") === "true" ? c.input.board : { status_groups: [], direction_groups: [] });
      if (url.pathname.endsWith("/write-conflicts")) return answer({ conflicts: [] });
      if (url.pathname.endsWith("/history")) return answer({ items: [], total_count: 0 });
      return answer({});
    }));
    const tasks: TaskSummary[] = c.input.tasks.map((task) => ({
      id: taskID(task.id), manager: taskManagerID("team-mgr"), title: task.title as never, phase: PHASES[task.section] ?? "todo", updated_at: "2026-12-01T10:00:00Z",
    }));
    await act(async () => {
      root.render(<TaskWorkspaceBoard manager="team-mgr" detailManager="team-mgr" tasks={tasks} canWrite narrow={false} refreshTick={0}
        onSelectTask={() => {}} onSwitchToBasic={() => {}} onRefresh={() => {}} detailPane={null} />);
    });
    for (let i = 0; i < 8; i++) await act(async () => { await Promise.resolve(); });
  };
  const tasksIn = (el: Element) => [...el.querySelectorAll("[data-tw-task]")].map((row) => row.getAttribute("data-tw-task")!).sort();

  it.each(fixture.cases.map((c) => [c.name, c] as const))("by direction: %s", async (_name, c) => {
    await board(c);
    const sections = [...host.querySelectorAll('[data-testid="tw-direction-section"]')];
    const got = Object.fromEntries(sections.map((el) => {
      const id = el.getAttribute("data-direction-id")!;
      return [id === "__uncategorized__" ? "" : id, { open: tasksIn(el), count: el.querySelector('[data-testid="tw-direction-open-count"]')?.textContent }];
    }));
    expect(got).toEqual(Object.fromEntries(c.expected.directions.map((d) => [d.id, { open: [...d.open].sort(), count: String(d.open.length) }])));
  });

  it.each(fixture.cases.map((c) => [c.name, c] as const))("in order, subtasks under their parents: %s", async (_name, c) => {
    await board(c);
    const got = [...host.querySelectorAll('[data-testid="tw-direction-section"]')].map((el) => {
      const id = el.getAttribute("data-direction-id")!;
      const rows = [...el.querySelectorAll("[data-tw-task]")].map((row) => ({ id: row.getAttribute("data-tw-task"), depth: Number(row.closest("[data-depth]")?.getAttribute("data-depth")) }));
      return { id: id === "__uncategorized__" ? "" : id, rows };
    });
    expect(got).toEqual(c.expected.outline);
  });

  it.each(fixture.cases.map((c) => [c.name, c] as const))("by status: %s", async (_name, c) => {
    localStorage.setItem("persona.task-workspace.grouping", "status");
    await board(c);
    const got = [...host.querySelectorAll("[data-tw-bucket]")]
      .map((el) => ({ key: el.getAttribute("data-tw-bucket")!, tasks: tasksIn(el) }))
      .filter((s) => s.tasks.length && s.key !== "done" && s.key !== "cancelled");
    expect(got).toEqual(c.expected.sections.map((s) => ({ key: s.key, tasks: [...s.tasks].sort() })));
  });
});
