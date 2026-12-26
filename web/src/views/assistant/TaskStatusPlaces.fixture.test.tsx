// @vitest-environment jsdom
// One task, one status (spec/fixtures/task-status/cases.json): the Persona reviewing and Finished trays, the side panel's
// tasks of a conversation and the title of a task's side panel say what the hub sends for it, in the Tasks page's words.
// The In progress tray is TaskRows.status.fixture.test.tsx's, the task board TaskWorkspaceStatus.fixture.test.tsx's.
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

vi.hoisted(() => {
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver;
  window.matchMedia ??= ((query: string) => ({ matches: false, media: query, onchange: null, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, dispatchEvent: () => false })) as typeof window.matchMedia;
});
// the Agent's own chat under the panel's title: only what the panel hands it is read here
vi.mock("../shell/chat/ChatView", async (original) => ({
  ...(await original<typeof import("../shell/chat/ChatView")>()),
  ChatView: ({ panel }: { panel: { sub?: string; beside?: ReactNode } }) => <div data-panel-chat><div data-panel-beside>{panel.beside}</div><div data-panel-sub>{panel.sub}</div></div>,
}));

import fixture from "../../../../spec/fixtures/task-status/cases.json";
import { taskStatusLabel, type TaskStatus } from "../../features/tasks/status";
import { currentLanguage, initI18n, t, type Lang } from "../../i18n";
import type { AssistantEntries } from "../../lib/assistant-entries";
import { loadPages } from "../../lib/lazy-page";
import { defaultManager } from "../../lib/manager-choice";
import { trayTaskRoots } from "../../lib/parked-task-roots";
import { stateName } from "../../lib/state-labels";
import { refreshTodos, reset, upsertSession } from "../../lib/store";
import type { Todo } from "../../lib/todos";
import type { Session } from "../../lib/types";
import { ConversationTasksPanel } from "../chat/ConversationTasksPanel";
import { AssistantTrayContents } from "../shell/overlays/AssistantTrayContents";
import { TaskPanel } from "./TaskPanel";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

type Case = { name: string; todo: Todo; sessions?: Session[]; status: { phase: string; idle?: string }; words: Partial<Record<Lang, string>> };
const cases = fixture.cases as unknown as Case[];
const byName = (name: string) => cases.find((c) => c.name === name)!;
const closed = cases.filter((c) => c.status.phase === "done" || c.status.phase === "cancelled");
/** What the Persona reviewing tray lists: the Agent's work is judged finished and with its supervisor. */
const reviewed = cases.filter((c) => c.todo.supervision?.state === "pending_review" && c.status.phase === "working");
const LANGS = ["zh-Hans", "en", "ja"] as const;

/** The word the Tasks page has for the case, in the language now loaded. */
const pageWord = (c: Case) => c.words[currentLanguage()]
  ?? taskStatusLabel({ phase: c.status.phase, idle: c.status.idle && { reason: c.status.idle } } as unknown as TaskStatus);
/** The to-do as a hub from before `task_phase` sends it. */
const older = (todo: Todo): Todo => ({ ...todo, task_phase: undefined, task_idle: undefined });

let host: HTMLDivElement;
let root: Root;

beforeAll(async () => { await loadPages(); }, 60_000);

beforeEach(async () => {
  vi.useFakeTimers({ toFake: ["Date"], now: Date.parse(fixture.now) });
  await initI18n("zh-Hans");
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

async function serve(todo: Todo, sessions: Session[] = []) {
  reset();
  vi.stubGlobal("fetch", vi.fn(async (input: string) => {
    const { pathname } = new URL(String(input), "http://hub.example.com");
    return Response.json(pathname.endsWith(`/todos/${todo.id}`) ? { todo } : { todos: [todo] });
  }));
  await refreshTodos();
  for (const session of sessions) upsertSession(session);
}

const text = (selector: string) => host.querySelector(selector)?.textContent ?? "";

async function tray(kind: "review" | "finished", todo: Todo, fresh = false) {
  const row = { kind: "task" as const, key: `task:${todo.id}`, todo, status: "follow_up" as const, countsOpen: kind === "review", fresh, at: Date.parse(todo.done_at ?? todo.updated_at),
    card: { id: `task:${todo.id}`, todo_id: todo.id, state: "followup" as const, at: todo.updated_at, updated_at: todo.updated_at } };
  const entries = { needsYou: [], verify: [], running: [], runningRoots: trayTaskRoots([], [todo]), shelved: [], backlog: [], backlogRoots: new Map(),
    backlogCount: 0, parked: [], review: kind === "review" ? [row] : [], finished: kind === "finished" ? [row] : [] } as unknown as AssistantEntries;
  await act(async () => root.render(<AssistantTrayContents key={`${kind}/${todo.id}/${fresh}`} tray={kind} id="tray" label="Tray" count={1} openTodos={() => {}} close={() => {}}
    conversation="main-chat" entries={entries} directWaiting ownAsks={[]} openRows={new Set()} toggleRow={() => {}} openOwn={() => {}} showShelved toggleShelved={() => {}} />));
  return { word: text("[data-task-slot] [data-task-status]"), chip: text("[data-task-slot] [data-task-todo-state]"),
    line: text("[data-task-slot] .truncate.text-xs:not([data-task-status])"), mark: host.querySelector("[data-task-slot] [data-task-mark]")?.getAttribute("data-task-mark") };
}

async function sidePanelList(todo: Todo) {
  const row = { ...todo, origin: "c1", conversation_id: "c1" };
  await act(async () => root.render(<ConversationTasksPanel key={todo.id} sid="c1" manager={defaultManager()} onClose={() => {}} />));
  return { word: text(`[data-conversation-task="${row.id}"] [data-task-status]`), line: text(`[data-conversation-task="${row.id}"] .truncate.text-xs:not([data-task-status])`) };
}

/** The words after the title of a task's side panel: beside it over an Agent's chat, else at the start of its second line. */
async function panelTitle(todo: Todo) {
  await act(async () => root.render(<TaskPanel key={`${todo.id}/${todo.task_phase}`} todoId={todo.id} onClose={() => {}} />));
  const beside = host.querySelector("[data-task-panel-status]");
  if (beside) return { word: beside.textContent, sub: text("[data-panel-sub]") };
  const sub = text(".text-submeta.leading-tight");
  return { word: sub.split(" · ")[0], sub };
}

const inC1 = (todo: Todo): Todo => ({ ...todo, origin: "c1" });

describe.each(LANGS)("one task says one status in %s (spec/fixtures/task-status)", (lang) => {
  beforeEach(async () => { await initI18n(lang); });

  it("in the Persona reviewing tray", async () => {
    expect(reviewed.length).toBeGreaterThan(1);
    for (const c of reviewed) {
      await serve(c.todo, c.sessions);
      const row = await tray("review", c.todo);
      expect(row.word, c.name).toBe(pageWord(c));
      // whose turn it is stays, at the start of the second line
      expect(row.line.startsWith(t("assistant-tasks.review_supervisor")), c.name).toBe(true);
    }
  });

  it("in the Finished tray, looked at or not", async () => {
    for (const c of closed) {
      await serve(c.todo, c.sessions);
      expect((await tray("finished", c.todo)).word, c.name).toBe(pageWord(c));
      const fresh = await tray("finished", c.todo, true);
      expect([fresh.word, fresh.mark], c.name).toEqual([pageWord(c), "just_finished"]);
      expect(fresh.line.startsWith(stateName("just_finished")), c.name).toBe(true);
    }
  });

  it("in the side panel's tasks of a conversation", async () => {
    for (const c of cases) {
      await serve(inC1(c.todo), c.sessions);
      const { word } = await sidePanelList(c.todo);
      // the ones that need the owner are drawn above the list as in the Needs you tray, by what they ask
      if (word) expect(word, c.name).toBe(pageWord(c));
      else expect(host.querySelector("[data-needs-row]"), c.name).not.toBeNull();
    }
  });

  it("beside the title of the task's side panel", async () => {
    for (const c of cases) {
      if (c.todo.supervision?.state === "user_check") continue; // its panel is the verification report, which has no status
      await serve(c.todo, c.sessions);
      expect((await panelTitle(c.todo)).word, c.name).toBe(pageWord(c));
    }
  });
});

describe("a hub from before task_phase", () => {
  it("leaves each place with its own words", async () => {
    const review = older(byName("its delivery waits for its supervisor's review").todo);
    await serve(review);
    expect((await tray("review", review)).word).toBe(t("assistant-tasks.review_supervisor"));

    const done = older(byName("done").todo);
    await serve(done);
    expect((await tray("finished", done)).word).toBe("已完成");
    expect((await tray("finished", done, true)).word).toBe(stateName("just_finished"));

    const rest = older(byName("its Agent was closed").todo);
    await serve(inC1(rest));
    expect((await sidePanelList(rest)).word).toBe("待跟进");
    await serve(rest);
    expect((await panelTitle(rest)).word).toBe("待跟进");
  });
});

describe("what the hub's word leaves out", () => {
  const at = fixture.now;
  const task = (more: Partial<Todo>): Todo => ({ id: "t-more", title: "Sort the photos", origin: "c1", created_at: at, updated_at: at,
    agents: [{ machine_id: "mac", session_id: "a", linked_at: at }], ...more });
  const agent = (more: Partial<Session>): Session => ({ machine_id: "mac", session_id: "a", title: "a", cwd: "/home/user/project", status: "idle", state: "idle", updated_at: at, ...more });

  it("starts the second line of the side panel's tasks, once", async () => {
    await serve(task({ task_phase: "waiting" }), [agent({ turn_error: "You've hit your usage limit.", turn_error_kind: "usage_limit", turn_error_resets_at: "2026-12-25T12:00:00Z" })]);
    expect(await sidePanelList(task({}))).toEqual({ word: "等待中", line: "用量上限" });
    await serve(task({ task_phase: "waiting" }), [agent({ work: { phase: "blocked", on: "external", wait: "CI on main", line: "Wait for CI on main" } })]);
    expect((await sidePanelList(task({}))).line).toMatch(/^等外部/);
    // the hub's own reason for a wait says it already
    await serve(task({ task_phase: "waiting", wait: { kind: "pr_merge", reason: "Two checks still run" } as Todo["wait"] }), [agent({})]);
    expect(await sidePanelList(task({}))).toEqual({ word: "等待中", line: "Two checks still run" });
    await serve(task({ task_phase: "working" }), [agent({ status: "working", state: "working" })]);
    expect(await sidePanelList(task({}))).toEqual({ word: "进行中", line: "" });
  });

  it("follows the status on the panel's second line", async () => {
    await serve(task({ agents: [], plan_id: "plan-1", task_phase: "idle", task_idle: "not_started" }));
    expect((await panelTitle(task({ task_phase: "idle" }))).sub).toMatch(/^待开始 · 启动中/);
    await serve(task({ task_phase: "waiting" }), [agent({ work: { phase: "blocked", on: "external", wait: "CI on main", line: "Wait for CI on main" } })]);
    const waiting = await panelTitle(task({ task_phase: "waiting" }));
    expect(waiting.word).toBe("等待中");
    expect(waiting.sub).toMatch(/^等待中 · 等外部/);
  });

  it("keeps Accepted as the Finished row's chip", async () => {
    const accepted = task({ done_at: at, task_phase: "done", supervision: { state: "accepted", supervisor: "main-chat", reviews: [] } as unknown as Todo["supervision"] });
    await serve(accepted);
    const row = await tray("finished", accepted);
    expect([row.word, row.chip]).toEqual(["已完成", "待办：已验收"]);
  });
});
