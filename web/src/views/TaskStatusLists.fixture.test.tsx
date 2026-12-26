// @vitest-environment jsdom
// The smaller lists that say a task's status say the hub's, in the Tasks page's words (spec/fixtures/task-status/cases.json):
// the sidebar's By to-do rows, a space's to-dos, the pickers that link a chat or a message to a task, Overview's follow-ups,
// a draft's task, a hand-over's tasks and the Needs you rows. The trays and the side panel are TaskStatusPlaces.fixture's.
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

vi.hoisted(() => {
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver;
  globalThis.IntersectionObserver ??= class { observe() {} unobserve() {} disconnect() {} takeRecords() { return []; } } as unknown as typeof IntersectionObserver;
  window.matchMedia ??= ((query: string) => ({ matches: false, media: query, onchange: null, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, dispatchEvent: () => false })) as typeof window.matchMedia;
});

import fixture from "../../../spec/fixtures/task-status/cases.json";
import { consumeBoardSidebarTree } from "../features/tasks/board-sidebar-tree";
import { clearTaskCache } from "../features/tasks";
import { taskStatusLabel, type TaskStatus } from "../features/tasks/status";
import { currentLanguage, initI18n, t, type Lang } from "../i18n";
import type { AssistantEntries } from "../lib/assistant-entries";
import type { FeedItem } from "../lib/feed";
import { todoID } from "../lib/ids-wire";
import type { InboxItem } from "../lib/inbox";
import { loadPages } from "../lib/lazy-page";
import { settleRosterDefault } from "../lib/manager-choice";
import { setRoster } from "../lib/managers";
import { trayTaskRoots } from "../lib/parked-task-roots";
import { waitName } from "../lib/state-labels";
import { getState, refreshTodos, reset, upsertSession } from "../lib/store";
import { TODO_STATUS_INFO, type Todo, type TodoBoardProjection, type TodoStatus } from "../lib/todos";
import type { Session } from "../lib/types";
import { FailedTaskRow } from "./assistant/FailedTaskRow";
import { HandoffFeedRun } from "./assistant/Handoff";
import MessageDraft from "./assistant/MessageDraft";
import { draftTasks } from "./assistant/Tasks";
import { NeedsYouBody } from "./assistant/TaskRows";
import WaitingTaskRow from "./assistant/WaitingTaskRow";
import { InboxLinkTaskDialog } from "./inbox/InboxLinkTaskDialog";
import { LinkTodoDialog } from "./LinkTodoDialog";
import { FollowUps } from "./overview/MorningStory";
import { AssistantTrayContents } from "./shell/overlays/AssistantTrayContents";
import { TodoTreeView } from "./SidebarTree";
import { SpacePage } from "./SpacePage";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

type Case = { name: string; todo: Todo; sessions?: Session[]; status: { phase: string; idle?: string }; words: Partial<Record<Lang, string>> };
const cases = fixture.cases as unknown as Case[];
const open = cases.filter((c) => c.status.phase !== "done" && c.status.phase !== "cancelled");
const byName = (name: string) => cases.find((c) => c.name === name)!;

/** The word the Tasks page has for the case, in the language now loaded. */
const pageWord = (c: Case) => c.words[currentLanguage()]
  ?? taskStatusLabel({ phase: c.status.phase, idle: c.status.idle && { reason: c.status.idle } } as unknown as TaskStatus);

let host: HTMLDivElement;
let root: Root;
let serial = 0;

beforeAll(async () => { await loadPages(); }, 60_000);

beforeEach(async () => {
  vi.useFakeTimers({ toFake: ["Date"], now: Date.parse(fixture.now) });
  localStorage.clear();
  reset();
  clearTaskCache();
  settleRosterDefault();
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(async () => {
  act(() => root.unmount());
  host.remove();
  setRoster(null);
  vi.unstubAllGlobals();
  vi.useRealTimers();
  await initI18n("zh-Hans");
});

const flush = async () => { for (let i = 0; i < 8; i++) await act(async () => { await Promise.resolve(); }); };
const draw = async (node: ReactNode) => { await act(async () => root.render(<div key={++serial}>{node}</div>)); };
const text = (selector: string) => document.querySelector(selector)?.textContent ?? "";

async function serve(c: Case) {
  reset();
  vi.stubGlobal("fetch", vi.fn(async (input: string) => {
    const { pathname } = new URL(String(input), "http://hub.example.com");
    if (pathname === "/api/v1/tasks") {
      const { phase, idle } = c.status;
      return Response.json({ tasks: [{ id: c.todo.id, manager: "assistant", title: c.todo.title, phase, idle: idle && { reason: idle }, updated_at: fixture.now }], counts: { open: 1, closed: 0, needs_you: 0 } });
    }
    return Response.json(pathname.endsWith(`/todos/${c.todo.id}`) ? { todo: c.todo } : { todos: [c.todo], items: [] });
  }));
  await refreshTodos();
  for (const session of c.sessions ?? []) upsertSession(session);
}

/** The sidebar's By to-do row of the case; `needing`: how many of its folded subtasks need the owner. */
async function sidebarRow({ todo, sessions = [] }: Case, needing = 0, section: "needs_you" | "in_progress" | "waiting" = needing ? "needs_you" : "in_progress") {
  const board: TodoBoardProjection = {
    status_groups: [], direction_groups: [],
    sidebar_tree: [{ todo_id: todoID(todo.id), section, item_type: "task", folded_count: needing, needs_you_count: needing, active_count: 0 }],
    counts: { can_wait: 0, todo: 0, cancelled: 0, needs_you: 0, in_progress: 1, pending_review: 0, waiting: 0, someday: 0, done: 0, open_total: 1 },
  };
  // the grouping lists only tasks that have an Agent
  const linked = { machine_id: "mac", session_id: "linked", title: "linked", cwd: "/home/user/app", status: "idle", state: "idle", updated_at: fixture.now } as Session;
  const row = { ...todo, agents: [...todo.agents ?? [], { machine_id: "mac", session_id: "linked", linked_at: fixture.now }] };
  const tree = consumeBoardSidebarTree([...sessions, linked], [{ id: "mac", name: "Mac", online: true }], [row], board, { spaces: [], sessions: [] }, Date.now(), { keepEmpty: true });
  await draw(<TodoTreeView tree={tree} activeKey="" reg={() => () => {}} hover={() => {}} go={() => () => {}} onRowMenu={() => {}} />);
  return text(`[data-tree-branch="todo:${todo.id}"] [data-tree-branch-row] .text-\\[11px\\].font-semibold`);
}

/** The task's line of a draft of a message. */
async function draftLine({ todo }: Case) {
  const item = { id: "draft-1", conversation: "c1", at: fixture.now, kind: "message", ref: "chat:1", todo: todo.id, body: { draft: "Yes.", text: "Ready?", todo: todo.id, todo_id: todo.id } } as unknown as FeedItem;
  await draw(<MessageDraft tasks={draftTasks} item={item} />);
  return text("button.bg-field .flex-1.truncate.text-ink-2");
}

const rowAttrs = {};
/** Each list's word for a case the store holds; undefined where the list does not hold it. */
const lists: Record<string, (c: Case) => Promise<string | undefined>> = {
  "the sidebar's By to-do rows": (c) => sidebarRow(c),
  "a space's to-dos": async ({ todo }) => {
    Object.assign(getState(), { loaded: true, spacesSupported: true, todosSupported: true, machines: [{ id: "mac", name: "Mac", online: true }],
      todos: [{ ...todo, spaces: [{ machine_id: "mac", space: "app", linked_at: fixture.now }] }] });
    upsertSession({ machine_id: "mac", session_id: "in-space", title: "in-space", cwd: "/home/user/app", status: "idle", state: "idle", updated_at: fixture.now, space_kind: "herdr", space_id: "w1", space_name: "app", slot_id: "w1:t1", slot_index: 1 } as Session);
    await draw(<SpacePage mid="mac" space="app" onToggleSidebar={() => {}} />);
    return text(`a[href="/todos?id=${todo.id}"] .rounded-full`);
  },
  "the to-do picker": async () => {
    await draw(<LinkTodoDialog open session={{ machine_id: "mac", session_id: "other", title: "other", cwd: "/home/user/project", status: "idle" } as Session} onClose={() => {}} />);
    await flush();
    return text("[data-link-todos] button .text-xs > span");
  },
  "the Inbox's task picker": async () => {
    setRoster({ default: "assistant", managers: [{ id: "assistant", name: "Home", online: true, tasks_contracts_v1: true, tasks_write_routes_v1: true }] });
    const item = { id: "chat:1", manager: "assistant", source: "chat", kind: "mention", account: "chat", account_name: "Chat", title: "A message", preview: "", count: 1, version: "v1", tier: "action" } as unknown as InboxItem;
    await draw(<InboxLinkTaskDialog open items={[item]} onClose={() => {}} />);
    await flush();
    return text('[data-testid="inbox-link-task-option"] .text-submeta > span:last-child');
  },
  "Overview's follow-ups": async ({ todo }) => {
    await draw(<FollowUps rows={[{ todo, status: "follow_up" }]} />);
    return text("p.text-tree-row");
  },
  // what the word leaves out follows it
  "a draft's task": async (c) => (await draftLine(c)).split(" · ")[0],
  "a hand-over's tasks": async ({ todo }) => {
    const item = { id: "carried-1", conversation: "c1", at: fixture.now, kind: "task", ref: todo.id, body: { reason: "handover", wake: "active" } } as unknown as FeedItem;
    await draw(<HandoffFeedRun items={[item]} />);
    await flush();
    act(() => document.querySelector<HTMLButtonElement>("[data-handoff-group-toggle]")?.click());
    await flush();
    return text("[data-handoff-state]");
  },
  "a task that waits for the owner": async ({ todo }) => {
    await draw(<WaitingTaskRow rowKey="r" todo={todo} status="needs_you" countsOpenAttr={rowAttrs} />);
    return text('[data-needs-row="r"] .shrink-0.text-xs');
  },
  "a task that did not start": async ({ todo }) => {
    await draw(<FailedTaskRow rowKey="r" todo={todo} countsOpenAttr={rowAttrs} />);
    return text('[data-needs-row="r"] .shrink-0.text-xs');
  },
};

async function folded(todo: Todo, status: TodoStatus) {
  const row = { kind: "task" as const, key: `task:${todo.id}`, todo, status, asks: [], countsOpen: true };
  const entries = { needsYou: [row, { ...row, key: "task:second", todo: { ...todo, id: "second" } }], verify: [], running: [], runningRoots: trayTaskRoots([], [todo]), shelved: [], backlog: [], backlogRoots: new Map(),
    backlogCount: 0, parked: [], review: [], finished: [] } as unknown as AssistantEntries;
  await draw(<AssistantTrayContents tray="needs" id="tray" label="Tray" count={2} openTodos={() => {}} close={() => {}}
    conversation="main-chat" entries={entries} directWaiting ownAsks={[]} openRows={new Set()} toggleRow={() => {}} openOwn={() => {}} showShelved toggleShelved={() => {}} />);
  const at = `button[data-needs-row="task:${todo.id}"]`;
  return { word: text(`${at} .text-right.text-xs`), all: text(at) };
}

describe.each(["zh-Hans", "en", "ja"] as const)("the smaller lists in %s say the Tasks page's status", (lang) => {
  beforeEach(async () => { await initI18n(lang); });

  it.each(Object.keys(lists))("%s", async (name) => {
    const said: [string, string | undefined][] = [];
    for (const c of open) {
      await serve(c);
      said.push([c.name, await lists[name](c)]);
    }
    expect(said).toEqual(open.map((c) => [c.name, pageWord(c)]));
  });

  it("the sidebar's row of a task with a folded subtask that needs the owner, which it speaks for", async () => {
    const c = byName("its Agent works");
    await serve(c);
    expect(await sidebarRow(c, 1)).toBe(TODO_STATUS_INFO.needs_you.label);
  });

  it("with what the word leaves out beside it, where the row has a line for it", async () => {
    const { todo, sessions } = byName("its Agent finished and is there, quiet");
    const waiting = { name: "waits", status: { phase: "waiting" }, words: {}, todo: { ...todo, task_phase: "waiting", task_idle: undefined, wait: undefined },
      sessions: sessions!.map((s) => ({ ...s, work: { phase: "blocked", on: "external", wait: "CI on main", line: "Wait for CI on main" } })) } as unknown as Case;
    await serve(waiting);
    const cue = waitName("external");
    await lists["a space's to-dos"](waiting);
    expect(text(`a[href="/todos?id=${todo.id}"]`)).toContain(`${cue} · `);
    await lists["the to-do picker"](waiting);
    expect(text("[data-link-todos] button .text-xs")).toContain(`${pageWord(waiting)} · ${cue} · `);
    await draw(<FollowUps rows={[{ todo: waiting.todo, status: "waiting", wait: "external" }]} />);
    expect(text("p.text-tree-row")).toBe(`${pageWord(waiting)} · ${cue}`);
    expect(await draftLine(waiting)).toBe(`${pageWord(waiting)} · ${cue}`);
  });

  it("in the sidebar as a tooltip, whose row has no such line", async () => {
    const { todo, sessions } = byName("its Agent finished and is there, quiet");
    const at = `[data-tree-branch="todo:${todo.id}"] [data-tree-branch-row] .text-\\[11px\\].font-semibold`;
    const waits = (reason: string, session?: object) => ({ name: "waits", status: { phase: "waiting" }, words: {},
      todo: { ...todo, task_phase: "waiting", task_idle: undefined, wait: undefined, view: { ...todo.view, section: "waiting", reason } }, sessions: sessions!.map((s) => ({ ...s, ...session })) }) as unknown as Case;
    const limited = waits("usage_limit");
    await serve(limited);
    expect(await sidebarRow(limited, 0, "waiting")).toBe(pageWord(limited));
    expect(document.querySelector(at)!.getAttribute("title")).toBe(t("lib-usage-limit.short"));
    const external = waits("agent_waiting", { work: { phase: "blocked", on: "external", wait: "CI on main", line: "Wait for CI on main" } });
    await serve(external);
    expect(await sidebarRow(external, 0, "waiting")).toBe(pageWord(external));
    expect(document.querySelector(at)!.getAttribute("title")).toBe(waitName("external"));
  });

  it("a row to verify that went back to its supervisor", async () => {
    const c = byName("to verify by the owner");
    const back = { ...c.todo, supervision: { ...c.todo.supervision!, acceptance_recheck: { reason: "delivery", requested_at: fixture.now, queued: true } } } as Todo;
    await serve(c);
    const why = t("assistant-brief.recheck_returned", { reason: t("assistant-brief.recheck_reason_delivery") });
    await draw(<NeedsYouBody item={{ kind: "task", key: "r", todo: back, status: "needs_you", asks: [], countsOpen: true } as never} />);
    expect(text('[data-needs-row="r"]')).toBe(`${back.title} · ${why}${pageWord(c)}`);
  });

  it("a folded Needs you row", async () => {
    const c = byName("before the hub kept states: its supervisor left the decision to the owner");
    await serve(c);
    expect((await folded(c.todo, "needs_you")).word).toBe(pageWord(c));
    // under the title: what of it needs the owner, never where its Agents rest
    const { supervision: _, ...plain } = c.todo;
    expect((await folded(plain, "not_started")).all).toBe(`${c.todo.title}${pageWord(c)}`);
    expect((await folded(plain, "interrupted")).all).toBe(`${c.todo.title}${TODO_STATUS_INFO.interrupted.label}${pageWord(c)}`);
  });
});
