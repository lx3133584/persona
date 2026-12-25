// @vitest-environment jsdom
// Replays spec/fixtures/task-status/cases.json in the trays: a row of In progress, a step under an opened one, the side
// panel's subtask and a Finished row say the status the hub sends for the task, in the Tasks page's words
// (features/tasks/status.fixture.test.ts), whatever the task's Agents are at. The Apple tray replays the same file
// (TaskStatusFixtureTests.swift).
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../../spec/fixtures/task-status/cases.json";
import { taskStatusLabel, type TaskStatus } from "../../features/tasks/status";
import { currentLanguage, initI18n, t, type Lang } from "../../i18n";
import type { AssistantEntries } from "../../lib/assistant-entries";
import type { BackgroundWork } from "../../lib/background-work";
import { loadPages } from "../../lib/lazy-page";
import { trayTaskRoots } from "../../lib/parked-task-roots";
import { putTodo, refreshTodos, reset, upsertSession } from "../../lib/store";
import type { Todo } from "../../lib/todos";
import type { Session } from "../../lib/types";
import { AssistantTrayContents } from "../shell/overlays/AssistantTrayContents";
import { SubtaskPanelRow } from "./TaskPanel";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

type Case = { name: string; todo: Todo; sessions?: Session[]; steps?: { todo: Todo; sessions?: Session[] }[];
  status: { phase: string; idle?: string }; words: Partial<Record<Lang, string>> };
const cases = fixture.cases as unknown as Case[];
const byName = (name: string) => cases.find((c) => c.name === name)!;
const open = cases.filter((c) => c.status.phase !== "done" && c.status.phase !== "cancelled");
const closed = cases.filter((c) => !open.includes(c));

const statusOf = ({ status }: Case) => ({ phase: status.phase, idle: status.idle && { reason: status.idle } }) as unknown as TaskStatus;
/** The word the Tasks page has for the case, in the language now loaded. */
const pageWord = (c: Case) => c.words[currentLanguage()] ?? taskStatusLabel(statusOf(c));
/** The to-do as a hub from before `task_phase` sends it. */
const older = (todo: Todo): Todo => ({ ...todo, task_phase: undefined, task_idle: undefined });

let host: HTMLDivElement;
let root: Root;

beforeAll(async () => { await loadPages(); }, 60_000);

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"], now: Date.parse(fixture.now) });
  localStorage.clear();
  reset();
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(async () => {
  act(() => root.unmount());
  host.remove();
  vi.unstubAllGlobals();
  vi.useRealTimers();
  await initI18n("zh-Hans");
});

async function serve(todos: Todo[], sessions: Session[]) {
  vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ todos }), { status: 200, headers: { "Content-Type": "application/json" } })));
  await refreshTodos();
  for (const session of sessions) upsertSession(session);
}

const row = (todo: Todo, activity?: BackgroundWork) => ({ kind: "task" as const, key: `task:${todo.id}`, todo, status: "follow_up" as const, countsOpen: true, activity,
  card: { id: `task:${todo.id}`, todo_id: todo.id, state: "followup" as const, at: todo.updated_at, updated_at: todo.updated_at } });

async function draw(tray: "running" | "finished", todos: Todo[], { fresh = false, activity }: { fresh?: boolean; activity?: BackgroundWork } = {}) {
  const rows = todos.map((todo) => row(todo, activity));
  const running = tray === "running" ? rows : [];
  const finished = tray === "finished" ? rows.map((r) => ({ ...r, fresh, at: Date.parse(r.todo.done_at!) })) : [];
  const entries = { needsYou: [], verify: [], running, runningRoots: trayTaskRoots(running, todos), shelved: [], backlog: [], backlogRoots: new Map(),
    backlogCount: 0, parked: [], review: [], finished } as unknown as AssistantEntries;
  await act(async () => root.render(<AssistantTrayContents tray={tray} id="tray" label="Tray" count={rows.length} openTodos={() => {}} close={() => {}}
    conversation="main-chat" entries={entries} directWaiting ownAsks={[]} openRows={new Set()} toggleRow={() => {}} openOwn={() => {}} showShelved toggleShelved={() => {}} />));
}

const slot = (id: string) => host.querySelector<HTMLElement>(`[data-task-slot="task:${id}"]`)!;
const word = (id: string) => slot(id).querySelector("[data-task-status]")!.textContent;
const chip = (id: string) => slot(id).querySelector("[data-task-todo-state]")?.textContent;

describe.each(["zh-Hans", "en", "ja"] as const)("the web's trays in %s (spec/fixtures/task-status)", (lang) => {
  beforeEach(async () => { await initI18n(lang); });

  it.each(open.map((c) => [c.name, c] as const))("In progress: %s", async (_name, c) => {
    await serve([c.todo, ...(c.steps ?? []).map((s) => s.todo)], [...(c.sessions ?? []), ...(c.steps ?? []).flatMap((s) => s.sessions ?? [])]);
    await draw("running", [c.todo]);
    expect(word(c.todo.id)).toBe(pageWord(c));
  });

  it.each(closed.map((c) => [c.name, c] as const))("Finished: %s", async (_name, c) => {
    await serve([c.todo], c.sessions ?? []);
    await draw("finished", [c.todo]);
    // the Finished tray has its own Japanese word for a cancelled task
    const ended = c.status.phase === "cancelled" ? t("assistant-tasks.review_cancelled") : pageWord(c);
    if (lang !== "ja") expect(ended).toBe(pageWord(c));
    expect(word(c.todo.id)).toBe(ended);
    // not opened yet, its own word is Just finished; how it ended is the chip's
    await draw("finished", [c.todo], { fresh: true });
    expect(chip(c.todo.id)).toBe(t("assistant-tasks.todo_chip", { state: ended }));
  });

  it("says a subtask's status under its opened parent and in the side panel", async () => {
    for (const c of open) {
      const parent: Todo = { id: "t-parent", title: "Redo the garden", origin: "main-chat", created_at: c.todo.created_at, updated_at: c.todo.updated_at, agents: [] };
      const child = { ...c.todo, part_of: parent.id };
      reset();
      await serve([parent, child], c.sessions ?? []);
      await draw("running", [parent, child]);
      act(() => slot(parent.id).click());
      const step = host.querySelector(`[data-overview-step-task="${child.id}"]`)!;
      const said = document.getElementById(step.getAttribute("aria-describedby")!.split(" ")[0])!;
      expect(said.textContent, c.name).toBe(pageWord(c));
      await act(async () => root.render(<SubtaskPanelRow child={child} />));
      expect([...host.querySelectorAll("[data-task-panel-subtask] > span")].at(-1)!.textContent, c.name).toBe(pageWord(c));
    }
  });
});

describe("the web's tray from a hub before task_phase", () => {
  beforeEach(async () => { await initI18n("zh-Hans"); });

  it.each([
    ["no Agent, only somebody responsible for it", "已停止"],
    ["no Agent, its start is queued", "排队中"],
    ["its Agent finished and stopped", "已停止"],
    ["its Agent finished and is there, quiet", "空闲"],
    ["its Agent was closed", "已停止"],
    ["its Agent works", "进行中"],
    ["its Agent asks", "需要你"],
  ])("says what the task's Agent is at: %s", async (name, said) => {
    const { todo, sessions } = byName(name);
    await serve([older(todo)], sessions ?? []);
    await draw("running", [older(todo)]);
    expect(word(todo.id)).toBe(said);
  });

  it("has a word for every case", async () => {
    for (const c of cases) {
      const todo = older(c.todo);
      reset();
      await serve([todo], c.sessions ?? []);
      await draw(open.includes(c) ? "running" : "finished", [todo]);
      expect(word(todo.id), c.name).toBeTruthy();
    }
  });
});

describe("what the hub's word leaves out of the Agent's state", () => {
  beforeEach(async () => { await initI18n("zh-Hans"); });
  const at = fixture.now;
  const task = (more: Partial<Todo>): Todo => ({ id: "t-more", title: "Sort the photos", origin: "main-chat", created_at: at, updated_at: at,
    agents: [{ machine_id: "mac", session_id: "a", linked_at: at }], ...more });
  const agent = (more: Partial<Session>): Session => ({ machine_id: "mac", session_id: "a", title: "a", cwd: "/home/user/project", status: "idle", state: "idle", updated_at: at, ...more });
  /** The row's second line, "" when it has none. */
  const line = () => host.querySelector("[data-task-slot] .truncate.text-xs:not([data-task-status]), [data-task-slot] [data-step-line]")?.textContent ?? "";
  const mark = () => slot("t-more").querySelector("[data-task-mark]")!.getAttribute("data-task-mark");
  async function show(todo: Todo, session: Session, activity?: BackgroundWork) {
    await serve([todo], [session]);
    await draw("running", [todo], { activity });
  }

  it("keeps a usage limit and when it ends", async () => {
    await show(task({ task_phase: "waiting" }), agent({ turn_error: "You've hit your usage limit.", turn_error_kind: "usage_limit", turn_error_resets_at: "2026-12-25T12:00:00Z" }));
    expect([word("t-more"), mark()]).toEqual(["等待中", "usage_limit"]);
    expect(line()).toMatch(/^用量上限 · .+/);
    expect(line().match(/用量上限/g)).toHaveLength(1);
  });

  it("keeps the background work", async () => {
    await show(task({ task_phase: "working" }), agent({ status: "working", state: "working", waiting: true, background_working: true, background_count: 2, background_tasks_count: 2 }),
      { workflows: 0, tasks: 2, subagents: 0 });
    expect([word("t-more"), mark()]).toEqual(["进行中", "working"]);
    expect(line()).toBe(t("assistant-tasks.background_tasks_running", { count: 2 }));
  });

  it("keeps what it waits for, once", async () => {
    await show(task({ task_phase: "waiting" }), agent({ work: { phase: "blocked", on: "external", wait: "CI on main", line: "Wait for CI on main" } }));
    expect([word("t-more"), mark(), line()]).toEqual(["等待中", "waiting", "等外部 · Wait for CI on main"]);
  });

  it("names the kind of a wait the hub gives only a reason for, and leaves one that names its target to the row's wait line", async () => {
    const view = { phase: "waiting", section: "waiting", reason: "parked", rank: 0 } as Todo["view"];
    const waiting = agent({ work: { phase: "blocked", on: "external", wait: "CI on main", line: "Wait for CI on main" } });
    await show(task({ task_phase: "waiting", view, wait: { kind: "pr_merge", reason: "Two checks still run" } as Todo["wait"] }), waiting);
    expect([word("t-more"), mark(), line()]).toEqual(["等待中", "waiting", "等 PR 合并"]);
    expect(host.querySelector("[data-task-wait-info]")!.textContent).toContain("Two checks still run");
    await show(task({ task_phase: "waiting", view, wait: { kind: "pr_merge", waiting_on: "The importer", reason: "Two checks still run" } as Todo["wait"] }), waiting);
    expect([word("t-more"), mark(), line()]).toEqual(["等待中", "waiting", ""]);
    expect(host.querySelector("[data-task-wait-info]")!.textContent).toContain("The importer");
  });

  it("keeps a turn cut off", async () => {
    await show(task({ task_phase: "needs_you" }), agent({ state: "unread", turn_error: "API Error: 529 overloaded" }));
    expect([word("t-more"), mark()]).toEqual(["需要你", "interrupted"]);
    expect(line()).toMatch(/^已中断/);
  });

  it("keeps Starting until the hub sees the Agent it starts", async () => {
    const started = (more: Partial<Todo>) => task({ agents: [], plan_id: "plan-1", ...more });
    await show(started({ task_phase: "idle", task_idle: "not_started" }), agent({}));
    expect([word("t-more"), mark(), line()]).toEqual(["待开始", "starting", "启动中"]);
    await show(started({ task_phase: "working" }), agent({}));
    expect([word("t-more"), line()]).toEqual(["进行中", "启动中"]);
    await show(task({ agents: [], task_phase: "idle", task_idle: "not_started" }), agent({}));
    expect([word("t-more"), line()]).toEqual(["待开始", ""]);
  });

  it("keeps the whole line on why nobody is working on it", async () => {
    const orphaned = (reason: string): Partial<Todo> => ({ orphaned: { reason, since: at } });
    const gone = agent({ status: "offline", state: "offline" });
    await show(task({ task_phase: "idle", task_idle: "stopped", ...orphaned("closed") }), gone);
    expect([word("t-more"), mark(), line()]).toEqual(["当前无人处理", "stopped", "当前无人处理 · 已关闭"]);
    await show(task({ task_phase: "idle", task_idle: "computer_offline", ...orphaned("offline") }), gone);
    expect([word("t-more"), line()]).toEqual(["电脑离线", "当前无人处理 · 电脑离线"]);
  });

  it("leaves a parked to-do's chip out where the column says the same word, and never says the Agent's state there", async () => {
    const supervision = { state: "parked", supervisor: "main-chat", reviews: [], parked: { reason: "Waiting on review", until: "2026-12-30T00:00:00Z", waiting_on: "someone_else", count: 1 } } as Todo["supervision"];
    await show(task({ task_phase: "waiting", supervision }), agent({ status: "offline", state: "offline" }));
    expect([word("t-more"), chip("t-more")]).toEqual(["等待中", undefined]);
    await show(task({ task_phase: "idle", task_idle: "stopped", supervision }), agent({ status: "offline", state: "offline" }));
    await draw("running", [task({})]);
    expect([word("t-more"), chip("t-more")]).toEqual(["当前无人处理", "待办：等待中"]);
  });
});

describe("a write's reply, which has no task_phase", () => {
  beforeEach(async () => { await initI18n("zh-Hans"); });

  it("leaves the status until the next read, but not across a close or a reopening", async () => {
    const { todo } = byName("its Agent was closed");
    const { task_phase: _phase, task_idle: _idle, ...reply } = todo;
    await serve([todo], []);
    act(() => putTodo({ ...reply, title: "Renamed" }));
    await draw("running", [todo]);
    expect(word(todo.id)).toBe("当前无人处理");
    act(() => putTodo({ ...reply, done_at: fixture.now }));
    expect(word(todo.id)).toBe("已完成");
    act(() => putTodo({ ...reply, done_at: null }));
    expect(word(todo.id)).toBe("已停止");
    act(() => putTodo({ ...reply, task_phase: "working" }));
    expect(word(todo.id)).toBe("进行中");
  });
});
