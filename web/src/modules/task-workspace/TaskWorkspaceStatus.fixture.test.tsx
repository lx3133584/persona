// @vitest-environment jsdom
// The task board says a task's status as the Tasks page does (spec/fixtures/task-status/cases.json), on the overview's rows
// and the direction board's cards. The board's groups are the hub's too, but a group is where a task is filed: To do holds
// tasks nobody started, tasks to follow up and tasks nobody is on.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../../spec/fixtures/task-status/cases.json";
import { clearTaskCache, taskID, taskManagerID, taskStatusLabel, type TaskDetailsResponse, type TaskSummary } from "../../features/tasks";
import { byLanguage, currentLanguage, initI18n, t, type CatalogModule, type Lang } from "../../i18n";
import { reset } from "../../lib/store";
import { clearWorkspaceCache } from "./api";
import { TaskWorkspaceBoard } from "./TaskWorkspaceBoard";
import { TaskWorkspaceDetailContext } from "./TaskWorkspaceDetailContext";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const moduleCatalogs = byLanguage(import.meta.glob<CatalogModule>("../../i18n/locales/*/_meta.json", { query: "?catalog=modules" }));

type Case = { name: string; todo: { id: string; title: string }; status: { phase: string; idle?: string }; words: Partial<Record<Lang, string>> };
const BUCKET: Record<string, string> = { idle: "todo", working: "in_progress", waiting: "waiting", needs_you: "needs_you", pending_review: "pending_review" };
/** One open case for each status. */
const cases = [...new Map((fixture.cases as unknown as Case[]).filter((c) => c.status.phase in BUCKET).map((c) => [`${c.status.phase}/${c.status.idle ?? ""}`, c])).values()];
const statusOf = (c: Case) => ({ phase: c.status.phase, idle: c.status.idle && { reason: c.status.idle } }) as unknown as Pick<TaskSummary, "phase" | "idle">;
const pageWord = (c: Case) => c.words[currentLanguage()] ?? taskStatusLabel(statusOf(c));

describe.each(["zh-Hans", "en", "ja"] as const)("the task board in %s", (lang) => {
  let host: HTMLDivElement;
  let root: Root;
  beforeEach(async () => {
    await initI18n(lang, moduleCatalogs);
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
    await initI18n("zh-Hans", moduleCatalogs);
  });

  const flush = async () => { for (let i = 0; i < 8; i++) await act(async () => { await Promise.resolve(); }); };
  async function show(listed: boolean) {
    const ids = cases.map((c) => c.todo.id);
    const groups = [...new Set(cases.map((c) => BUCKET[c.status.phase]))].map((key) => [key, cases.filter((c) => BUCKET[c.status.phase] === key)] as const);
    const board = {
      status_groups: groups.map(([key, of]) => ({ key, total_count: of.length, visible_count: of.length, entries: of.map((c) => ({ todo_id: c.todo.id })) })),
      direction_groups: [{ direction_id: "", counts: { needs_you: 0, in_progress: 0, pending_review: 0, waiting: 0, done: 0, total: ids.length }, todo_ids: ids }],
      counts: { open_total: ids.length, done: 0, cancelled: 0, needs_you: 0, in_progress: 0, pending_review: 0, waiting: 0, todo: 0, can_wait: 0, someday: 0 },
    };
    vi.stubGlobal("fetch", vi.fn(async (input: string) => {
      const { pathname } = new URL(input, "http://hub.example.com");
      return Response.json(pathname.endsWith("/board") ? board : pathname.endsWith("/write-conflicts") ? { conflicts: [] } : pathname.endsWith("/history") ? { items: [], total_count: 0 } : {}, { status: pathname.includes("/tasks/") ? 404 : 200 });
    }));
    const tasks: TaskSummary[] = cases.map((c) => ({ id: taskID(c.todo.id), manager: taskManagerID("team-mgr"), title: c.todo.title as never, ...statusOf(c), updated_at: fixture.now }));
    await act(async () => {
      root.render(<TaskWorkspaceBoard manager="team-mgr" detailManager="team-mgr" tasks={listed ? tasks : []} canWrite narrow={false} refreshTick={0}
        onSelectTask={() => {}} onSwitchToBasic={() => {}} onRefresh={() => {}} detailPane={null} />);
    });
    await flush();
  }
  const overviewWord = (c: Case) => host.querySelector(`[data-testid="tw-overview-task-${c.todo.id}"] > .text-submeta.whitespace-nowrap`)?.textContent;
  const cardWord = (c: Case) => host.querySelector(`[data-testid="tw-kanban-card"][data-task-id="${c.todo.id}"] .text-submeta > .whitespace-nowrap`)?.textContent;
  const toDirections = () => act(() => host.querySelector<HTMLButtonElement>('[data-testid="tw-overview-mode-board"]')!.click());

  it("says the status on the overview's rows and the direction board's cards", async () => {
    expect(cases.length).toBeGreaterThan(7);
    await show(true);
    expect(cases.map((c) => [c.name, overviewWord(c)])).toEqual(cases.map((c) => [c.name, pageWord(c)]));
    toDirections();
    expect(cases.map((c) => [c.name, cardWord(c)])).toEqual(cases.map((c) => [c.name, pageWord(c)]));
  });

  it("says it on a task's subtasks", async () => {
    const children = cases.map((c, i) => ({ id: c.todo.id, manager: "team-mgr", title: `Subtask ${i}.`, ...statusOf(c), updated_at: fixture.now }));
    vi.stubGlobal("fetch", vi.fn(async (input: string) => Response.json(
      input.includes("/hierarchy/") ? { task_id: "parent", children: children.map((c) => c.id), child_items: children } : {})));
    const detail = { task: { id: "parent", manager: "team-mgr", title: "Parent", notes: "", phase: "working", created_at: fixture.now, updated_at: fixture.now, done_at: null, quiet: false, agents: [] },
      criteria: [], rounds: [], decisions: [], links: [] } as unknown as TaskDetailsResponse;
    await act(async () => root.render(<TaskWorkspaceDetailContext taskId="parent" manager="team-mgr" detail={detail} canWrite onOpenTask={() => {}} onMutated={() => {}} />));
    await flush();
    const rows = [...host.querySelectorAll<HTMLElement>('[data-testid="tw-detail-subtask-row"]')];
    expect(rows).toHaveLength(cases.length);
    cases.forEach((c, i) => expect(rows.find((row) => row.textContent!.includes(`Subtask ${i}.`))?.textContent, c.name).toContain(pageWord(c)));
  });

  it("names the group a task is in until the task itself is read", async () => {
    await show(false);
    const idle = cases.find((c) => c.status.phase === "idle")!;
    expect(overviewWord(idle)).toBe(t("task-workspace.bucket_todo"));
    toDirections();
    expect(cardWord(idle)).toBe(t("task-workspace.bucket_todo"));
  });
});
