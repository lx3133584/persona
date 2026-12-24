// @vitest-environment jsdom
import { act, StrictMode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n, t } from "../../i18n";
import { getFeedState, loadFeed, type TaskPlan } from "../../lib/feed";
import { openTask, taskRoute } from "../../lib/handoff";
import { loadPages } from "../../lib/lazy-page";
import { chooseManager, MANAGER_HEADER, resetManagerChoice, setRosterDefault } from "../../lib/manager-choice";
import { resetRoster, setRoster } from "../../lib/managers";
import { closePanel, getPanel } from "../../lib/panel";
import { getState, isTodoGone, putTodo, refresh, refreshTodos, reset } from "../../lib/store";
import type { Todo } from "../../lib/todos";
import type { Interaction, Session } from "../../lib/types";
import { HandoffFeedRun, PlanHandoffs } from "./HandoffGroup";
import RolePipelineMiniRail from "./RolePipelineMiniRail";
import { AssistantActionBar } from "./Tasks";
import { TaskWaitInfo } from "./TaskWaitInfo";
import { loadLocalTray } from "./use-drawn-tray";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
beforeAll(async () => { await loadPages(); await loadLocalTray(); }, 60_000);

const at = "2026-12-22T02:00:00Z";
const now = new Date("2026-12-22T02:14:00Z");
const conversation = "dir-gamerunner";

function makeRunningTodo(id: string): Todo {
  return {
    id,
    title: `GameRunner task ${id}`,
    origin: conversation,
    created_at: at,
    updated_at: at,
    agents: [{ machine_id: "mac", session_id: `sess_${id}`, linked_at: at }],
    supervision: { supervisor: conversation, state: "" },
  };
}

function makeWorkingSession(id: string): Session {
  return {
    machine_id: "mac",
    session_id: `sess_${id}`,
    title: `Agent ${id}`,
    state: "working",
    status: "working",
    updated_at: at,
    todo: { id, title: `GameRunner task ${id}` },
  } as Session;
}

describe("In progress tray missing-row recovery and honest sync states", () => {
  let host: HTMLDivElement;
  let root: Root;
  let trayRev = 0;

  beforeEach(async () => {
    await initI18n("en");
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(now);
    localStorage.clear();
    reset();
    trayRev = 0;
    host = document.createElement("div");
    document.body.append(host);
    root = createRoot(host);
  });

  afterEach(() => {
    vi.useRealTimers();
    act(() => root.unmount());
    host.remove();
    closePanel();
    reset();
    resetRoster();
    resetManagerChoice();
    delete getFeedState().feeds[conversation];
    delete getFeedState().trays[conversation];
    delete getFeedState().taskCards[conversation];
    vi.unstubAllGlobals();
  });

  const json = (body: unknown, status = 200) =>
    new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

  const openRunningTray = async () => {
    const button = host.querySelector<HTMLButtonElement>('[data-assistant-actionbar] [data-tray-entry="running"]')!;
    await act(async () => button.click());
  };

  it("shows syncing state while all 8 running rows are missing, fetches each by ID, and recovers all 8 rows", async () => {
    const ids = Array.from({ length: 8 }, (_, i) => `gr_${i + 1}`);
    const sessions = ids.map(makeWorkingSession);
    const resolvers = new Map<string, () => void>();
    const detailCalls: string[] = [];

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path.includes("/feed")) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "e1",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: { running: { n: 8, rows: ids.map((id) => ({ key: `task:${id}` })) } },
          },
        });
      }
      if (path === "/api/v1/todos") return json({ todos: [] });
      if (path.startsWith("/api/v1/todos/")) {
        const id = decodeURIComponent(path.slice("/api/v1/todos/".length));
        detailCalls.push(id);
        return new Promise<Response>((resolve) => {
          resolvers.set(id, () => resolve(json({ todo: makeRunningTodo(id) })));
        });
      }
      if (path.includes("/sessions")) return json({ sessions });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(conversation);
      await refreshTodos();
    });
    act(() => root.render(<StrictMode><AssistantActionBar conversation={conversation} /></StrictMode>));
    await openRunningTray();

    // While all 8 rows are missing and lookups are in flight, show syncing (never false empty state).
    await expect.poll(() => host.querySelector("[data-tray-running-syncing]")?.textContent ?? "").toContain(t("assistant-tasks.tray_syncing_progress"));
    expect(host.textContent).not.toContain(t("assistant-tasks.tray_empty_progress"));
    expect(host.querySelector('[data-tray-entry="running"] [data-tray-entry-count]')?.textContent).toBe("8");

    // Resolve all single-todo lookups as the bounded queue drains.
    await expect.poll(async () => {
      for (const [id, done] of [...resolvers.entries()]) {
        resolvers.delete(id);
        await act(async () => done());
      }
      return host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length;
    }).toBe(8);

    expect(new Set(detailCalls)).toEqual(new Set(ids));
    expect(host.querySelector("[data-tray-running-syncing]")).toBeNull();
    expect(host.querySelector("[data-tray-running-failed]")).toBeNull();
    expect(host.textContent).not.toContain(t("assistant-tasks.tray_empty_progress"));
  });

  it("shows the real empty state when the hub running tray is genuinely empty (n=0)", async () => {
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path.includes("/feed")) {
        return json({
          items: [],
          plans: {},
          tray: { epoch: "e1", rev: ++trayRev, as_of: now.getTime(), entries: { running: { n: 0, rows: [] } } },
        });
      }
      if (path === "/api/v1/todos") return json({ todos: [] });
      if (path.includes("/sessions")) return json({ sessions: [] });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(conversation);
      await refreshTodos();
    });
    act(() => root.render(<StrictMode><AssistantActionBar conversation={conversation} /></StrictMode>));
    await openRunningTray();

    await expect.poll(() => host.querySelector('[data-assistant-tray="running"]')?.textContent ?? "").toContain(t("assistant-tasks.tray_empty_progress"));
    expect(host.querySelector("[data-tray-running-syncing]")).toBeNull();
    expect(host.querySelector("[data-tray-running-failed]")).toBeNull();
  });

  it("keeps tasks moved into Needs you or To verify out of In progress without duplication and deducts their count", async () => {
    const needsTodo: Todo = {
      ...makeRunningTodo("t_needs"),
      ask: { outcome: "decide", verdict: "Pick rollout", asked_at: at },
      supervision: { supervisor: conversation, state: "needs_user" },
    };
    const verifyTodo: Todo = {
      ...makeRunningTodo("t_verify"),
      supervision: { supervisor: conversation, state: "user_check" },
    };
    const runningTodo = makeRunningTodo("t_active");

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path.includes("/feed")) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "e1",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: {
              // Stale hub rev still lists all 3 in running
              running: { n: 3, rows: [{ key: "task:t_needs" }, { key: "task:t_verify" }, { key: "task:t_active" }] },
            },
          },
        });
      }
      if (path === "/api/v1/todos") return json({ todos: [needsTodo, verifyTodo, runningTodo] });
      if (path.includes("/sessions")) return json({ sessions: [makeWorkingSession("t_active")] });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(conversation);
      await refreshTodos();
    });
    act(() => root.render(<StrictMode><AssistantActionBar conversation={conversation} /></StrictMode>));
    await openRunningTray();

    await expect.poll(() => host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(1);
    expect(host.querySelector('[data-tray-entry="running"] [data-tray-entry-count]')?.textContent).toBe("1");
    expect(host.querySelector('[data-assistant-tray="running"]')?.textContent).toContain("GameRunner task t_active");
    expect(host.querySelector('[data-assistant-tray="running"]')?.textContent).not.toContain("GameRunner task t_needs");
    expect(host.querySelector('[data-assistant-tray="running"]')?.textContent).not.toContain("GameRunner task t_verify");
  });

  it("shows failed retry state without storming on repeated tray pushes and recovers on manual Retry", async () => {
    const ids = Array.from({ length: 8 }, (_, i) => `retry_${i + 1}`);
    const sessions = ids.map(makeWorkingSession);
    let shouldFail = true;
    const detailCalls: string[] = [];

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path.includes("/feed")) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "e1",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: { running: { n: 8, rows: ids.map((id) => ({ key: `task:${id}` })) } },
          },
        });
      }
      if (path === "/api/v1/todos") return json({ todos: [] });
      if (path.startsWith("/api/v1/todos/")) {
        const id = decodeURIComponent(path.slice("/api/v1/todos/".length));
        detailCalls.push(id);
        return shouldFail ? json({ error: "temporary error" }, 503) : json({ todo: makeRunningTodo(id) });
      }
      if (path.includes("/sessions")) return json({ sessions });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(conversation);
      await refreshTodos();
    });
    act(() => root.render(<StrictMode><AssistantActionBar conversation={conversation} /></StrictMode>));
    await openRunningTray();

    await expect.poll(() => host.querySelector("[data-tray-running-failed]")?.textContent ?? "").toContain(t("assistant-tasks.tray_failed_progress"));
    expect(host.textContent).not.toContain(t("assistant-tasks.tray_empty_progress"));
    expect(detailCalls).toHaveLength(8);

    // Pushing newer tray revs during failure cooldown must not trigger a retry storm.
    await act(async () => { await loadFeed(conversation); await loadFeed(conversation); });
    expect(detailCalls).toHaveLength(8);

    // Clicking Retry recovers all 8 rows.
    shouldFail = false;
    const retryBtn = host.querySelector<HTMLButtonElement>('[data-testid="tray-running-retry"]')!;
    expect(retryBtn).not.toBeNull();
    await act(async () => retryBtn.click());

    await expect.poll(() => host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(8);
    expect(host.querySelector("[data-tray-running-failed]")).toBeNull();
    expect(detailCalls).toHaveLength(16);
  });

  it("automatically retries the same missing IDs when a new tray rev arrives after failure cooldown expires", async () => {
    const ids = Array.from({ length: 8 }, (_, i) => `cool_${i + 1}`);
    const sessions = ids.map(makeWorkingSession);
    let shouldFail = true;
    const detailCalls: string[] = [];

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path.includes("/feed")) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "e1",
            rev: ++trayRev,
            as_of: Date.now(),
            entries: { running: { n: 8, rows: ids.map((id) => ({ key: `task:${id}` })) } },
          },
        });
      }
      if (path === "/api/v1/todos") return json({ todos: [] });
      if (path.startsWith("/api/v1/todos/")) {
        const id = decodeURIComponent(path.slice("/api/v1/todos/".length));
        detailCalls.push(id);
        return shouldFail ? json({ error: "temporary error" }, 503) : json({ todo: makeRunningTodo(id) });
      }
      if (path.includes("/sessions")) return json({ sessions });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(conversation);
      await refreshTodos();
    });
    act(() => root.render(<StrictMode><AssistantActionBar conversation={conversation} /></StrictMode>));
    await openRunningTray();

    await expect.poll(() => host.querySelector("[data-tray-running-failed]")?.textContent ?? "").toContain(t("assistant-tasks.tray_failed_progress"));
    expect(detailCalls).toHaveLength(8);

    // Still within cooldown (10s < 15s): new tray rev with the same IDs must not storm.
    vi.setSystemTime(new Date(now.getTime() + 10_000));
    await act(async () => { await loadFeed(conversation); });
    expect(detailCalls).toHaveLength(8);

    // Past cooldown (16s > 15s): new tray rev with the SAME 8 IDs automatically retries and recovers without clicking Retry.
    shouldFail = false;
    vi.setSystemTime(new Date(now.getTime() + 16_000));
    await act(async () => { await loadFeed(conversation); });

    await expect.poll(() => host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(8);
    expect(host.querySelector("[data-tray-running-failed]")).toBeNull();
    expect(detailCalls).toHaveLength(16);
  });

  it("ignores malformed todo entries (including non-string part_of and corrupted detail agents) so the remaining 8 running tasks render normally", async () => {
    const ids = Array.from({ length: 8 }, (_, i) => `ok_${i + 1}`);
    const validTodos = ids.map(makeRunningTodo);
    const sessions = ids.map(makeWorkingSession);
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path.includes("/feed")) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "e1",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: { running: { n: 8, rows: ids.map((id) => ({ key: `task:${id}` })) } },
          },
        });
      }
      if (path === "/api/v1/todos") {
        const corruptedAgentsRow = {
          ...validTodos[0],
          agents: [null, "bad-agent", { machine_id: "mac" }, ...(validTodos[0].agents ?? [])],
          spaces: [null, { machine_id: "mac", space: "repo" }],
        };
        const nonArrayAgentsRow = {
          ...validTodos[1],
          agents: "unexpected-string",
          spaces: "unexpected-spaces",
        };
        const badPartOfRow = {
          id: "bad_part_of",
          title: "Bad part_of row",
          origin: conversation,
          part_of: 7,
          created_at: at,
          updated_at: at,
        };
        const badDoneAtRow = {
          id: "bad_done_at",
          title: "Bad done_at row",
          origin: conversation,
          done_at: 12345,
          created_at: at,
          updated_at: at,
        };
        // Omit ok_8 from the list so it is recovered via GET /api/v1/todos/ok_8 with malformed agents/part_of.
        return json({
          todos: [
            corruptedAgentsRow,
            null,
            { title: "missing id" },
            badPartOfRow,
            badDoneAtRow,
            nonArrayAgentsRow,
            ...validTodos.slice(2, 7),
          ],
        });
      }
      if (path === "/api/v1/todos/ok_8") {
        return json({
          todo: {
            ...validTodos[7],
            part_of: 7,
            agents: [null, ...(validTodos[7].agents ?? [])],
          },
        });
      }
      if (path.includes("/sessions")) return json({ sessions });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(conversation);
      await refreshTodos();
    });
    expect(getState().todos.some((todo) => todo.id === "bad_done_at")).toBe(false);
    expect(getState().todos.find((todo) => todo.id === "bad_part_of")?.part_of).toBeUndefined();
    expect(getState().todos[0].agents).toHaveLength(1);
    expect(getState().todos.find((todo) => todo.id === "ok_2")?.agents).toEqual([]);
    expect(getState().todos.find((todo) => todo.id === "ok_2")?.spaces).toBeUndefined();
    expect(warn).toHaveBeenCalled();

    act(() => root.render(<StrictMode><AssistantActionBar conversation={conversation} /></StrictMode>));
    await openRunningTray();

    await expect.poll(() => host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(8);
    expect(getState().todos.find((todo) => todo.id === "ok_8")?.part_of).toBeUndefined();
    expect(getState().todos.find((todo) => todo.id === "ok_8")?.agents).toHaveLength(1);
    warn.mockRestore();
  });

  it("sends X-Persona-Manager on detail lookups for a non-default assistant on cold hub and recovers all 8 rows", async () => {
    setRosterDefault("assistant");
    chooseManager("work");
    const ids = Array.from({ length: 8 }, (_, i) => `wk_${i + 1}`);
    const sessions = ids.map((id) => ({ ...makeWorkingSession(id), manager: "work" } as Session));
    const detailHeaders: Array<string | null> = [];

    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      const path = new URL(url, "http://hub.example").pathname;
      const mgr = new Headers(init?.headers).get(MANAGER_HEADER);
      if (path.includes("/feed")) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "e1",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: { running: { n: 8, rows: ids.map((id) => ({ key: `task:${id}` })) } },
          },
        });
      }
      if (path === "/api/v1/todos") return json({ todos: [] });
      if (path.startsWith("/api/v1/todos/")) {
        const id = decodeURIComponent(path.slice("/api/v1/todos/".length));
        detailHeaders.push(mgr);
        if (mgr !== "work") return json({ error: "not found", code: "todo_not_found" }, 404);
        return json({ todo: { ...makeRunningTodo(id), manager: "work" } });
      }
      if (path.includes("/sessions")) return json({ sessions });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(conversation);
      await refreshTodos();
    });
    act(() => root.render(<StrictMode><AssistantActionBar conversation={conversation} /></StrictMode>));
    await openRunningTray();

    await expect.poll(() => host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(8);
    expect(detailHeaders).toHaveLength(8);
    expect(detailHeaders.every((mgr) => mgr === "work")).toBe(true);
  });

  it("keeps an unescalated ordinary permission task in main In progress while deducting an escalated permission to Needs you", async () => {
    const mainConv = "main-conv";
    const taskId = "perm_main_1";
    const todo: Todo = {
      ...makeRunningTodo(taskId),
      origin: mainConv,
      supervision: { supervisor: mainConv, state: "" },
    };
    const session: Session = {
      ...makeWorkingSession(taskId),
      state: "needs_you",
      status: "needs_you",
    } as Session;
    let currentInteraction: Interaction = {
      id: "ix_perm_1",
      machine_id: "mac",
      session_id: `sess_${taskId}`,
      kind: "permission",
      title: "Run ls",
      status: "pending",
      created_at: at,
    } as Interaction;

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path === "/api/v1/assistant") {
        return json({ main: mainConv, conversations: [{ session_id: mainConv, title: "Persona" }] });
      }
      if (path.includes("/feed")) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "e1",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: { running: { n: 1, rows: [{ key: `task:${taskId}` }] } },
          },
        });
      }
      if (path === "/api/v1/todos") return json({ todos: [todo] });
      if (path.includes("/sessions")) return json({ sessions: [session] });
      if (path.includes("/interactions")) return json({ interactions: [currentInteraction] });
      return json({});
    }));

    // Side 1: unescalated ordinary permission -> hidden from main Needs you, so In progress keeps count=1 and the row.
    await act(async () => {
      await refresh();
      await loadFeed(mainConv);
      await refreshTodos();
    });
    act(() => root.render(<StrictMode><AssistantActionBar conversation={mainConv} /></StrictMode>));
    await openRunningTray();

    expect(host.querySelector('[data-tray-entry="needs"] [data-tray-entry-count]')).toBeNull();
    expect(host.querySelector('[data-tray-entry="running"] [data-tray-entry-count]')?.textContent).toBe("1");
    await expect.poll(() => host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(1);
    expect(host.querySelector('[data-assistant-tray="running"]')?.textContent).toContain(`GameRunner task ${taskId}`);

    // Side 2: escalated permission -> claimed by main Needs you (count=1), deducted from In progress (count=0, empty).
    currentInteraction = {
      ...currentInteraction,
      id: "ix_perm_esc",
      delegate: { summary: "Needs owner approval" },
    } as Interaction;
    await act(async () => { await refresh(); });

    await expect.poll(() => host.querySelector('[data-tray-entry="needs"] [data-tray-entry-count]')?.textContent).toBe("1");
    expect(host.querySelector('[data-tray-entry="running"] [data-tray-entry-count]')).toBeNull();
    expect(host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(0);
    expect(host.querySelector('[data-assistant-tray="running"]')?.textContent).toContain(t("assistant-tasks.tray_empty_progress"));

    delete getFeedState().feeds[mainConv];
    delete getFeedState().trays[mainConv];
    delete getFeedState().taskCards[mainConv];
  });

  it("uses the conversation's actual manager (B) for projection, lookup header, and Retry while sidebar stays on A", async () => {
    setRosterDefault("assistant");
    // Sidebar deliberately stays on A ("assistant") — do NOT call chooseManager("work").
    const convA = "conv-default-a";
    const convB = "conv-work-b";
    const idsB = Array.from({ length: 8 }, (_, i) => `b_run_${i + 1}`);
    const todoA: Todo = { ...makeRunningTodo("a_run_1"), origin: convA, manager: "assistant", supervision: { supervisor: convA, state: "" } };
    const sessions: Session[] = [
      { ...makeWorkingSession("a_run_1"), manager: "assistant" } as Session,
      { machine_id: "mac-b", session_id: convB, title: "Work chat", assistant: true, manager: "work", state: "idle", status: "idle", updated_at: at } as Session,
      ...idsB.map((id) => ({ ...makeWorkingSession(id), manager: "work" } as Session)),
    ];
    let failFirstWave = true;
    const detailCalls: Array<{ id: string; manager: string | null }> = [];

    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      const path = new URL(url, "http://hub.example").pathname;
      const mgr = new Headers(init?.headers).get(MANAGER_HEADER);
      if (path.includes(`/conversations/${convA}/feed`)) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "eA",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: { running: { n: 1, rows: [{ key: "task:a_run_1" }] } },
          },
        });
      }
      if (path.includes(`/conversations/${convB}/feed`)) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "eB",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: { running: { n: 8, rows: idsB.map((id) => ({ key: `task:${id}` })) } },
          },
        });
      }
      if (path === "/api/v1/todos") return json({ todos: [todoA] });
      if (path.startsWith("/api/v1/todos/")) {
        const id = decodeURIComponent(path.slice("/api/v1/todos/".length));
        detailCalls.push({ id, manager: mgr });
        if (mgr !== "work") return json({ error: "not found", code: "todo_not_found" }, 404);
        if (failFirstWave) return json({ error: "temporary failure" }, 503);
        return json({ todo: { ...makeRunningTodo(id), origin: convB, manager: "work", supervision: { supervisor: convB, state: "" } } });
      }
      if (path.includes("/sessions")) return json({ sessions });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(convA);
      await loadFeed(convB);
      await refreshTodos();
    });

    // Open B's conversation while sidebar remains on A.
    act(() => root.render(<StrictMode><AssistantActionBar key={convB} conversation={convB} /></StrictMode>));
    await openRunningTray();

    // First wave fails transiently with 503 -> Retry button must also send X-Persona-Manager: work.
    await expect.poll(() => host.querySelector('[data-tray-running-failed]')).not.toBeNull();
    expect(detailCalls.length).toBeGreaterThan(0);
    expect(detailCalls.every((c) => c.manager === "work")).toBe(true);

    failFirstWave = false;
    const retryBtn = host.querySelector<HTMLButtonElement>('[data-testid="tray-running-retry"]')!;
    await act(async () => retryBtn.click());

    await expect.poll(() => host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(8);
    expect(detailCalls.every((c) => c.manager === "work")).toBe(true);

    // Paired check: switching to A's conversation keeps A's 1 running row completely unaffected.
    act(() => root.render(<StrictMode><AssistantActionBar key={convA} conversation={convA} /></StrictMode>));
    await openRunningTray();
    await expect.poll(() => host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(1);
    expect(host.querySelector('[data-assistant-tray="running"]')?.textContent).toContain("GameRunner task a_run_1");

    // Reverse direction: sidebar switches to "work", opening default-manager conversation A via explicit manager prop
    // still sends X-Persona-Manager: assistant and renders A cleanly without mixing in "work"'s rows.
    chooseManager("work");
    act(() => root.render(<StrictMode><AssistantActionBar key={`${convA}-rev`} conversation={convA} manager="assistant" /></StrictMode>));
    await openRunningTray();
    await expect.poll(() => host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(1);
    expect(host.querySelector('[data-assistant-tray="running"]')?.textContent).toContain("GameRunner task a_run_1");

    for (const c of [convA, convB]) {
      delete getFeedState().feeds[c];
      delete getFeedState().trays[c];
      delete getFeedState().taskCards[c];
    }
  });

  it("keeps surviving running child visible and preserves count when only parent moves to Needs you/Verify, and deducts when whole group moves", async () => {
    const parentId = "grp_parent";
    const childId = "grp_child";
    const parentTodo: Todo = {
      ...makeRunningTodo(parentId),
      supervision: { supervisor: conversation, state: "user_check" },
    };
    const childTodo: Todo = {
      ...makeRunningTodo(childId),
      part_of: parentId,
      supervision: { supervisor: conversation, state: "" },
    };
    const sessions = [makeWorkingSession(parentId), makeWorkingSession(childId)];

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path.includes("/feed")) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "e1",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: {
              running: {
                n: 1,
                rows: [
                  { key: `task:${parentId}` },
                  { key: `task:${childId}`, root: `task:${parentId}` },
                ],
              },
            },
          },
        });
      }
      if (path === "/api/v1/todos") return json({ todos: [parentTodo, childTodo] });
      if (path.includes("/sessions")) return json({ sessions });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(conversation);
      await refreshTodos();
    });

    act(() => root.render(<StrictMode><AssistantActionBar key="grp" conversation={conversation} /></StrictMode>));
    await openRunningTray();

    // Side 1: only parent migrated to To verify while child continues running -> count stays 1, child renders in Running!
    expect(host.querySelector('[data-tray-entry="verify"] [data-tray-entry-count]')?.textContent).toBe("1");
    expect(host.querySelector('[data-tray-entry="running"] [data-tray-entry-count]')?.textContent).toBe("1");
    await expect.poll(() => host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(1);
    expect(host.querySelector('[data-assistant-tray="running"]')?.textContent).toContain(`GameRunner task ${childId}`);
    expect(host.querySelector('[data-assistant-tray="running"]')?.textContent).not.toContain(`GameRunner task ${parentId}`);

    // Side 2: child also moves to To verify (whole group migrated) -> In progress deducts to 0 and shows genuine empty state.
    act(() => {
      putTodo({ ...childTodo, supervision: { supervisor: conversation, state: "user_check" } });
    });
    await expect.poll(() => host.querySelector('[data-tray-entry="running"] [data-tray-entry-count]')).toBeNull();
    expect(host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(0);
    expect(host.querySelector('[data-assistant-tray="running"]')?.textContent).toContain(t("assistant-tasks.tray_empty_progress"));
  });

  it("shares scoped default-assistant 404 with PlanHandoffs so deleted handoffs never stay checking, while isolating other managers", async () => {
    setRosterDefault("assistant");
    const deletedId = "todo_deleted_handoff";
    const planDefault: TaskPlan = {
      id: "plan_def",
      conversation,
      manager: "assistant",
      state: "started",
      tasks: [{ title: "Deleted default task", todo_id: deletedId, todo_write_seq: 1 }],
    } as TaskPlan;
    const planWork: TaskPlan = {
      id: "plan_work",
      conversation: "conv-work-handoff",
      manager: "work",
      state: "started",
      tasks: [{ title: "Work task still live", todo_id: deletedId, todo_write_seq: 1 }],
    } as TaskPlan;

    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      const path = new URL(url, "http://hub.example").pathname;
      const mgr = new Headers(init?.headers).get(MANAGER_HEADER);
      if (path.includes("/feed")) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "e1",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: { running: { n: 1, rows: [{ key: `task:${deletedId}` }] } },
          },
        });
      }
      if (path === "/api/v1/todos") {
        return new Response(JSON.stringify({ todos: [], todo_write_seq: 5 }), {
          status: 200,
          headers: { "Content-Type": "application/json", "X-Persona-Todo-Write-Seq": "5" },
        });
      }
      if (path === `/api/v1/todos/${deletedId}`) {
        if (mgr === "work") {
          return json({
            todo: {
              ...makeRunningTodo(deletedId),
              title: "Work task closed earlier",
              done_at: "2026-12-10T01:00:00Z",
              manager: "work",
            },
          });
        }
        return json({ error: "not found", code: "todo_not_found" }, 404);
      }
      if (path.includes("/sessions")) return json({ sessions: [] });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(conversation);
      await refreshTodos();
    });

    // 1. Default assistant's running tray gets 404 for deletedId.
    await act(async () => {
      root.render(
        <StrictMode>
          <AssistantActionBar key="def" conversation={conversation} />
          <PlanHandoffs plan={planDefault} since={at} groupKey="g-def" />
        </StrictMode>,
      );
    });
    await openRunningTray();

    // Handoff card in default assistant must settle as ended/deleted — NOT stuck checking.
    await expect.poll(() => host.querySelector('[data-tray-running-failed]')).not.toBeNull();
    expect(host.querySelector('[data-handoff-cards]')?.textContent).not.toContain(t("assistant-tasks.handoff_checking"));
    expect(getState().todoGone[deletedId]).toBe(true);

    // 2. Paired check: "work" manager's PlanHandoffs for the same ID is NOT poisoned and recovers the live task.
    await act(async () => {
      root.render(
        <StrictMode>
          <PlanHandoffs plan={planWork} since={at} groupKey="g-work" />
        </StrictMode>,
      );
    });
    await expect.poll(() => getState().todos.some((td) => td.id === deletedId && td.manager === "work")).toBe(true);
  });

  it("sanitizes malformed subtask active_blockers ({target_title: 7}) across both list and detail paths so expanding 8 running roots never throws", async () => {
    const ids = Array.from({ length: 8 }, (_, i) => `safe_${i + 1}`);
    const roots = ids.map((id) => makeRunningTodo(id));
    const sessions = ids.map(makeWorkingSession);
    const badListSubtask = {
      id: "sub_bad_list",
      title: "Bad blocker subtask from list",
      origin: conversation,
      part_of: "safe_1",
      created_at: at,
      updated_at: at,
      agents: [],
      active_blockers: [
        { target_title: 7 },
        { id: "b1", kind: "todo_done", target_ref: "safe_2", state: "active", target_title: 7 },
      ],
    };
    const badDetailSubtask = {
      id: "sub_bad_detail",
      title: "Bad blocker subtask from detail",
      origin: conversation,
      part_of: "safe_8",
      created_at: at,
      updated_at: at,
      agents: [],
      active_blockers: [{ target_title: 7 }],
    };
    const badDetailRoot = {
      ...roots[7],
      active_blockers: [{ target_title: 7 }],
      wait: { kind: "external_event", reason: 42 },
      supervision: { supervisor: conversation, state: "", progress: { text: 99 } },
    };

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path.includes("/feed")) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "e1",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: {
              running: {
                n: 8,
                rows: [
                  ...ids.map((id) => ({ key: `task:${id}` })),
                  { key: "task:sub_bad_detail", root: "task:safe_8" },
                ],
              },
            },
          },
        });
      }
      if (path === "/api/v1/todos") {
        // 7 valid roots + 1 bad subtask via list; 8th root and its bad subtask come via detail endpoint.
        return json({ todos: [...roots.slice(0, 7), badListSubtask] });
      }
      if (path === "/api/v1/todos/safe_8") {
        return json({ todo: badDetailRoot });
      }
      if (path === "/api/v1/todos/sub_bad_detail") {
        return json({ todo: badDetailSubtask });
      }
      if (path.includes("/sessions")) return json({ sessions });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(conversation);
      await refreshTodos();
    });

    act(() => root.render(<StrictMode><AssistantActionBar conversation={conversation} /></StrictMode>));
    await openRunningTray();

    await expect.poll(() => host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(8);
    await expect.poll(() => getState().todos.some((td) => td.id === "sub_bad_detail")).toBe(true);
    expect(getState().todos.find((td) => td.id === "sub_bad_list")?.active_blockers).toEqual([
      { id: "b1", kind: "todo_done", target_ref: "safe_2", state: "active", target_title: undefined },
    ]);
    expect(getState().todos.find((td) => td.id === "sub_bad_detail")?.active_blockers).toEqual([]);
  });

  it("shows syncing feedback, coalesces duplicate Retry clicks, refreshes missing sessions for the same agent row, and settles honestly on failure vs real recovery", async () => {
    const mainConv = "main-agent-retry";
    let listRequests = 0;
    let sessionRequests = 0;
    let resolveList!: (res: Response) => void;
    let resolveSessions!: (res: Response) => void;
    let holdRetry = false;
    let sessionsMode: "empty" | "fail" | "recovered" = "empty";
    const missingAgentSession: Session = {
      machine_id: "mac",
      session_id: "orphan_agent_1",
      title: "Recovered Agent",
      state: "working",
      status: "working",
      updated_at: at,
    } as Session;

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path === "/api/v1/assistant") {
        return json({ machine_id: "mac", manager: "assistant", main: mainConv, conversations: [] });
      }
      if (path.includes(`/conversations/${mainConv}/feed`)) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "e1",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: {
              running: {
                n: 1,
                // Standalone agent row (not task:*) -> missingRunningIds is empty!
                rows: [{ key: "agent:mac/orphan_agent_1" }],
              },
            },
          },
        });
      }
      if (path === "/api/v1/todos") {
        listRequests++;
        if (holdRetry) {
          return new Promise<Response>((resolve) => { resolveList = resolve; });
        }
        return json({ todos: [] });
      }
      if (path === "/api/v1/sessions") {
        sessionRequests++;
        if (holdRetry) {
          return new Promise<Response>((resolve) => { resolveSessions = resolve; });
        }
        if (sessionsMode === "fail") return json({ error: "sessions unavailable" }, 503);
        return json({ sessions: sessionsMode === "recovered" ? [missingAgentSession] : [] });
      }
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(mainConv);
      await refreshTodos();
    });

    act(() => root.render(<StrictMode><AssistantActionBar conversation={mainConv} /></StrictMode>));
    await openRunningTray();

    // Initial load finished with 0 drawable rows -> failed + Retry button.
    await expect.poll(() => host.querySelector('[data-tray-running-failed]')).not.toBeNull();
    const listBefore = listRequests;
    const sessionsBefore = sessionRequests;
    holdRetry = true;

    // Rapidly click Retry multiple times while /todos and /sessions hang.
    const retryBtn = host.querySelector<HTMLButtonElement>('[data-testid="tray-running-retry"]')!;
    await act(async () => {
      retryBtn.click();
      retryBtn.click();
      retryBtn.click();
    });

    // Must immediately show syncing state AND coalesce into 1 GET /todos + 1 GET /sessions.
    expect(host.querySelector('[data-tray-running-syncing]')).not.toBeNull();
    expect(host.querySelector('[data-tray-running-failed]')).toBeNull();
    expect(listRequests - listBefore).toBe(1);
    expect(sessionRequests - sessionsBefore).toBe(1);

    // Side 1: session refresh fails (503) -> honestly settles back to failed state with Retry button.
    await act(async () => {
      resolveList(json({ todos: [] }));
      resolveSessions(json({ error: "sessions unavailable" }, 503));
    });
    await expect.poll(() => host.querySelector('[data-tray-running-failed]')).not.toBeNull();
    expect(host.querySelector('[data-tray-running-syncing]')).toBeNull();

    // Side 2: next Retry keeps the EXACT SAME agent:mac/orphan_agent_1 tray row (no tray replacement)
    // and genuinely recovers the missing session from GET /sessions!
    holdRetry = true;
    const retryBtn2 = host.querySelector<HTMLButtonElement>('[data-testid="tray-running-retry"]')!;
    await act(async () => { retryBtn2.click(); });
    expect(host.querySelector('[data-tray-running-syncing]')).not.toBeNull();
    sessionsMode = "recovered";
    await act(async () => {
      resolveList(json({ todos: [] }));
      resolveSessions(json({ sessions: [missingAgentSession] }));
    });
    await expect.poll(() => host.querySelector('[data-assistant-tray="running"]')?.textContent ?? "").toContain("Recovered Agent");
    expect(host.querySelector('[data-tray-running-failed]')).toBeNull();
    expect(host.querySelector('[data-tray-running-syncing]')).toBeNull();

    delete getFeedState().feeds[mainConv];
    delete getFeedState().trays[mainConv];
    delete getFeedState().taskCards[mainConv];
  });

  it("projects another assistant's main conversation (cross-direction tasks and standalone agents) while sidebar remains on assistant A without polluting A", async () => {
    setRosterDefault("assistant");
    setRoster({
      default: "assistant",
      managers: [
        { id: "assistant", name: "Personal", online: true, default: true, main: "main-a", main_machine_id: "mac-a" },
        { id: "work", name: "Work", online: true, main: "main-b", main_machine_id: "mac-b" },
      ],
    });
    const mainA = "main-a";
    const mainB = "main-b";
    const bgA = "bg-a";
    const bgB = "bg-b";

    const todoA: Todo = {
      ...makeRunningTodo("a_dir_task"),
      title: "Personal direction task",
      origin: "dir-a",
      manager: "assistant",
      agents: [{ machine_id: "mac-a", session_id: "sess_a_dir", linked_at: at }],
      supervision: { supervisor: "dir-a", state: "" },
    };
    const todoB: Todo = {
      ...makeRunningTodo("b_dir_task"),
      title: "Work cross-direction task",
      origin: "dir-b",
      manager: "work",
      agents: [{ machine_id: "mac-b", session_id: "sess_b_dir", linked_at: at }],
      supervision: { supervisor: "dir-b", state: "" },
    };
    const sessions: Session[] = [
      { machine_id: "mac-a", session_id: mainA, title: "Main A", assistant: true, manager: "assistant", state: "idle", updated_at: at } as Session,
      { machine_id: "mac-b", session_id: mainB, title: "Main B", assistant: true, manager: "work", state: "idle", updated_at: at } as Session,
      { machine_id: "mac-a", session_id: "sess_a_dir", title: "A Worker", manager: "assistant", state: "working", status: "working", updated_at: at, todo: { id: "a_dir_task", title: todoA.title } } as Session,
      { machine_id: "mac-b", session_id: "sess_b_dir", title: "B Worker", manager: "work", state: "working", status: "working", updated_at: at, todo: { id: "b_dir_task", title: todoB.title } } as Session,
      { machine_id: "mac-a", session_id: "standalone_a", title: "Personal Standalone Agent", manager: "assistant", state: "working", status: "working", updated_at: at } as Session,
      { machine_id: "mac-b", session_id: "standalone_b", title: "Work Standalone Agent", manager: "work", state: "working", status: "working", updated_at: at } as Session,
      { machine_id: "mac-b", session_id: bgB, title: "Work Background Supervisor", manager: "work", state: "working", status: "working", updated_at: at } as Session,
    ];

    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      const path = new URL(url, "http://hub.example").pathname;
      const mgr = new Headers(init?.headers).get(MANAGER_HEADER);
      if (path === "/api/v1/assistant") {
        if (mgr === "work") {
          return json({ machine_id: "mac-b", manager: "work", main: mainB, background_supervisor: bgB, conversations: [] });
        }
        return json({ machine_id: "mac-a", manager: "assistant", main: mainA, background_supervisor: bgA, conversations: [] });
      }
      if (path.includes(`/conversations/${mainB}/feed`)) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "eB",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: {
              running: {
                n: 2,
                rows: [{ key: "task:b_dir_task" }, { key: "agent:mac-b/standalone_b" }],
              },
            },
          },
        });
      }
      if (path.includes(`/conversations/${mainA}/feed`)) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "eA",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: {
              running: {
                n: 2,
                rows: [{ key: "task:a_dir_task" }, { key: "agent:mac-a/standalone_a" }],
              },
            },
          },
        });
      }
      // Initial list omits b_dir_task so it must also be recovered by detail GET and still projected into B's main chat.
      if (path === "/api/v1/todos") return json({ todos: [todoA] });
      if (path === "/api/v1/todos/b_dir_task" && mgr === "work") return json({ todo: todoB });
      if (path === "/api/v1/sessions") return json({ sessions });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(mainA);
      await loadFeed(mainB);
      await refreshTodos();
    });

    // Sidebar stays on assistant A ("assistant"); open assistant B's main conversation.
    act(() => root.render(<StrictMode><AssistantActionBar key={mainB} conversation={mainB} manager="work" /></StrictMode>));
    await openRunningTray();

    await expect.poll(() => host.querySelector('[data-assistant-tray="running"]')?.textContent ?? "").toContain("Work cross-direction task");
    const trayTextB = host.querySelector('[data-assistant-tray="running"]')?.textContent ?? "";
    expect(trayTextB).toContain("Work Standalone Agent");
    expect(trayTextB).not.toContain("Work Background Supervisor");
    expect(trayTextB).not.toContain("Personal direction task");
    expect(trayTextB).not.toContain("Personal Standalone Agent");
    expect(host.querySelector('[data-tray-running-failed]')).toBeNull();
    // Sidebar's global state.assistant must stay on A without being clobbered by B.
    expect(getState().assistant?.main).toBe(mainA);
    expect(getState().assistant?.manager).toBe("assistant");

    // Paired check: opening A's main conversation renders A's cross-direction task & standalone agent without B's rows.
    act(() => root.render(<StrictMode><AssistantActionBar key={mainA} conversation={mainA} /></StrictMode>));
    await openRunningTray();
    await expect.poll(() => host.querySelector('[data-assistant-tray="running"]')?.textContent ?? "").toContain("Personal direction task");
    const trayTextA = host.querySelector('[data-assistant-tray="running"]')?.textContent ?? "";
    expect(trayTextA).toContain("Personal Standalone Agent");
    expect(trayTextA).not.toContain("Work cross-direction task");
    expect(trayTextA).not.toContain("Work Standalone Agent");

    for (const c of [mainA, mainB]) {
      delete getFeedState().feeds[c];
      delete getFeedState().trays[c];
      delete getFeedState().taskCards[c];
    }
  });

  it("isolates same-ID tasks across managers in Running tray, TaskRows, and openTask", async () => {
    setRosterDefault("assistant");
    const convA = "dir-same-a";
    const convB = "dir-same-b";
    const sharedId = "shared_x";

    const todoA: Todo = {
      ...makeRunningTodo(sharedId),
      title: "Assistant A Secret Title",
      origin: convA,
      manager: "assistant",
      agents: [{ machine_id: "mac-a", session_id: "sess_a_x", linked_at: at }],
      supervision: { supervisor: convA, state: "" },
    };
    const todoB: Todo = {
      ...makeRunningTodo(sharedId),
      title: "Work B Real Title",
      origin: convB,
      manager: "work",
      // No active worker so clicking the row exercises openTask(id, manager) into the task side panel.
      agents: [],
      supervision: { supervisor: convB, state: "" },
    };
    const sessions: Session[] = [
      { machine_id: "mac-a", session_id: convA, title: "Conv A", assistant: true, manager: "assistant", state: "idle", updated_at: at } as Session,
      { machine_id: "mac-b", session_id: convB, title: "Conv B", assistant: true, manager: "work", state: "idle", updated_at: at } as Session,
      { machine_id: "mac-a", session_id: "sess_a_x", title: "A Worker", manager: "assistant", state: "working", status: "working", updated_at: at, todo: { id: sharedId, title: todoA.title } } as Session,
    ];

    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      const path = new URL(url, "http://hub.example").pathname;
      const mgr = new Headers(init?.headers).get(MANAGER_HEADER);
      if (path === "/api/v1/assistant") {
        if (mgr === "work") return json({ machine_id: "mac-b", manager: "work", main: "main-b", conversations: [] });
        return json({ machine_id: "mac-a", manager: "assistant", main: "main-a", conversations: [] });
      }
      if (path.includes(`/conversations/${convB}/feed`)) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "eB",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: { running: { n: 1, rows: [{ key: `task:${sharedId}` }] } },
          },
        });
      }
      // Initial list contains A's shared_x and B's shared_x, with A's shared_x first in array order.
      if (path === "/api/v1/todos") {
        return new Response(JSON.stringify({ todos: [todoA, todoB], todo_write_seq: 5 }), {
          status: 200,
          headers: { "Content-Type": "application/json", "X-Persona-Todo-Write-Seq": "5" },
        });
      }
      if (path === "/api/v1/sessions") return json({ sessions });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(convB);
      await refreshTodos();
    });

    // 1. Open B's Running tray while A's same-ID task is earlier in store.todos:
    //    B must render B's title ("Work B Real Title") and clicking must open B's task (manager: "work"), NOT A's!
    act(() => root.render(<StrictMode><AssistantActionBar key={convB} conversation={convB} manager="work" /></StrictMode>));
    await openRunningTray();

    const rowB = host.querySelector<HTMLButtonElement>(`[data-assistant-tray="running"] [data-task-slot="task:${sharedId}"]`);
    expect(rowB).not.toBeNull();
    expect(rowB?.textContent).toContain("Work B Real Title");
    expect(rowB?.textContent).not.toContain("Assistant A Secret Title");

    closePanel();
    await act(async () => rowB!.click());
    expect(getPanel()).toEqual({ kind: "task", todo: sharedId, manager: "work" });
    // Explicit manager stamp on openTask is preserved even before another manager's same-ID todo exists in store.
    closePanel();
    openTask("only_on_a_yet", "assistant");
    expect(getPanel()).toEqual({ kind: "task", todo: "only_on_a_yet", manager: "assistant" });
    // Full-page handoff route also respects manager ownership and never routes B to A's active worker session.
    expect(taskRoute(sharedId, "work")).toEqual({ name: "todos", id: sharedId, manager: "work" });
    expect(taskRoute(sharedId, "assistant")).toEqual({ name: "session", mid: "mac-a", sid: "sess_a_x" });

    delete getFeedState().feeds[convB];
    delete getFeedState().trays[convB];
    delete getFeedState().taskCards[convB];
  });

  it("isolates same-ID Handoff cards and 404 gone cache across managers in PlanHandoffs and HandoffFeedRun", async () => {
    setRosterDefault("assistant");
    const convA = "dir-ho-a";
    const convB = "dir-ho-b";
    const sharedId = "shared_ho_x";
    const goneSharedId = "shared_ho_404";

    const todoA: Todo = {
      ...makeRunningTodo(sharedId),
      title: "Assistant A Handoff Secret",
      origin: convA,
      manager: "assistant",
      agents: [],
      supervision: { supervisor: convA, state: "" },
    };
    const todoB: Todo = {
      ...makeRunningTodo(sharedId),
      title: "Work B Handoff Real",
      origin: convB,
      manager: "work",
      agents: [],
      supervision: { supervisor: convB, state: "" },
    };
    const todoBGoneRecovery: Todo = {
      ...makeRunningTodo(goneSharedId),
      title: "Work B Alive After A 404",
      origin: convB,
      manager: "work",
      agents: [],
      supervision: { supervisor: convB, state: "" },
    };
    const planA: TaskPlan = {
      id: "plan-ho-a",
      conversation: convA,
      manager: "assistant",
      state: "started",
      tasks: [{ title: "A Deleted Task", todo_id: goneSharedId, todo_write_seq: 1 }],
    } as TaskPlan;
    const planB: TaskPlan = {
      id: "plan-ho-b",
      conversation: convB,
      manager: "work",
      state: "started",
      tasks: [
        { title: "B Shared Task", todo_id: sharedId, todo_write_seq: 1 },
        { title: "B Live Task", todo_id: goneSharedId, todo_write_seq: 1 },
      ],
    } as TaskPlan;
    const sessions: Session[] = [
      { machine_id: "mac-a", session_id: convA, title: "Conv A", assistant: true, manager: "assistant", state: "idle", updated_at: at } as Session,
      { machine_id: "mac-b", session_id: convB, title: "Conv B", assistant: true, manager: "work", state: "idle", updated_at: at } as Session,
    ];
    const standaloneFeedA = [{ id: "feed-ho-a-404", conversation: convA, at, kind: "task" as const, ref: goneSharedId, todo_write_seq: 1 }];
    const standaloneFeedB = [{ id: "feed-ho-b-shared", conversation: convB, at, kind: "task" as const, ref: sharedId, todo_write_seq: 1 }];
    const carriedOverFeedA = [{ id: "feed-ho-a-carry", conversation: convA, at, kind: "task" as const, ref: goneSharedId, body: { wake: "active", handover: true }, todo_write_seq: 1 }];

    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      const path = new URL(url, "http://hub.example").pathname;
      const mgr = new Headers(init?.headers).get(MANAGER_HEADER);
      if (path === "/api/v1/assistant") {
        return json({ machine_id: "mac-a", manager: "assistant", main: "main-a", conversations: [] });
      }
      if (path === "/api/v1/todos") {
        return new Response(JSON.stringify({ todos: [todoA, todoB], todo_write_seq: 5 }), {
          status: 200,
          headers: { "Content-Type": "application/json", "X-Persona-Todo-Write-Seq": "5" },
        });
      }
      if (path === `/api/v1/todos/${goneSharedId}`) {
        if (mgr === "work") return json({ todo: todoBGoneRecovery });
        return json({ error: "not found", code: "todo_not_found" }, 404);
      }
      if (path === "/api/v1/sessions") return json({ sessions });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await refreshTodos();
    });

    await act(async () => {
      root.render(
        <StrictMode>
          <div data-handoff-scope="A">
            <PlanHandoffs plan={planA} since={at} groupKey="ho-plan-a" />
            <HandoffFeedRun items={standaloneFeedA} />
            <HandoffFeedRun items={carriedOverFeedA} />
          </div>
          <div data-handoff-scope="B">
            <PlanHandoffs plan={planB} since={at} groupKey="ho-plan-b" />
            <HandoffFeedRun items={standaloneFeedB} />
          </div>
        </StrictMode>,
      );
    });

    await expect.poll(() => isTodoGone(getState(), goneSharedId, "assistant")).toBe(true);
    await expect.poll(() => getState().todos.some((td) => td.id === goneSharedId && td.manager === "work")).toBe(true);

    const scopeA = host.querySelector('[data-handoff-scope="A"]')!;
    const scopeB = host.querySelector('[data-handoff-scope="B"]')!;
    // A's handoffs must NOT display B's recovered title "Work B Alive After A 404"; A stays 404/gone!
    expect(scopeA.textContent).not.toContain("Work B Alive After A 404");
    expect(isTodoGone(getState(), goneSharedId, "assistant")).toBe(true);
    expect(isTodoGone(getState(), goneSharedId, "work")).toBe(false);
    // B's standalone feed handoff for shared_ho_x must show B's title, NOT A's "Assistant A Handoff Secret"!
    expect(scopeB.textContent).toContain("Work B Handoff Real");
    expect(scopeB.textContent).not.toContain("Assistant A Handoff Secret");

    // Clicking B's standalone handoff card opens B's task with manager: "work".
    closePanel();
    const bCardBtn = scopeB.querySelector<HTMLButtonElement>('[data-handoff-cards="1"] button');
    expect(bCardBtn).not.toBeNull();
    await act(async () => bCardBtn!.click());
    expect(getPanel()).toEqual({ kind: "task", todo: sharedId, manager: "work" });
  });

  it("sanitizes malformed role_pipeline (missing or non-array stages) across list and detail reads so collaboration_roles never crashes the Running tray", async () => {
    const ids = Array.from({ length: 8 }, (_, i) => `rp_${i + 1}`);
    const sessions = ids.map(makeWorkingSession);
    const listTodos = ids.slice(0, 7).map((id, idx) => {
      const base = makeRunningTodo(id);
      if (idx === 0) {
        return { ...base, role_pipeline: { state: "running" } }; // Missing `stages`!
      }
      return base;
    });
    const detailMalformed = {
      ...makeRunningTodo(ids[7]!),
      role_pipeline: { state: "running", stages: "not-an-array" }, // Non-array `stages`!
    };

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path === "/api/v1/assistant") {
        return json({ machine_id: "mac", manager: "assistant", main: "main", collaboration_roles: true, conversations: [] });
      }
      if (path.includes("/feed")) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "e1",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: { running: { n: 8, rows: ids.map((id) => ({ key: `task:${id}` })) } },
          },
        });
      }
      if (path === "/api/v1/todos") return json({ todos: listTodos });
      if (path === `/api/v1/todos/${ids[7]}`) return json({ todo: detailMalformed });
      if (path === "/api/v1/sessions") return json({ sessions });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(conversation);
      await refreshTodos();
    });

    expect(getState().assistant?.collaboration_roles).toBe(true);
    act(() => root.render(<StrictMode><AssistantActionBar conversation={conversation} /></StrictMode>));
    await openRunningTray();

    await expect.poll(() => host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(8);
    expect(getState().todos.find((td) => td.id === ids[0])?.role_pipeline).toBeUndefined();
    expect(getState().todos.find((td) => td.id === ids[7])?.role_pipeline).toBeUndefined();

    // Direct defensive fallback check on RolePipelineMiniRail itself with malformed raw input.
    const miniHost = document.createElement("div");
    const miniRoot = createRoot(miniHost);
    act(() => {
      miniRoot.render(
        <RolePipelineMiniRail
          todo={{ id: "bad_direct", role_pipeline: { state: "running" } as never }}
        />,
      );
    });
    expect(miniHost.textContent).toBe("");
    act(() => miniRoot.unmount());
  });

  it("preserves manager on superseded/coveredBy Handoff cards so cross-assistant covered target renders and opens B:x while sidebar stays on A", async () => {
    setRosterDefault("assistant");
    const convA = "dir-cov-a";
    const convB = "dir-cov-b";
    const sharedTargetId = "cov_shared_x";

    const targetA: Todo = {
      ...makeRunningTodo(sharedTargetId),
      title: "Assistant A Secret Covered Target",
      origin: convA,
      manager: "assistant",
      agents: [],
      supervision: { supervisor: convA, state: "" },
    };
    const targetB: Todo = {
      ...makeRunningTodo(sharedTargetId),
      title: "Work B Real Covered Target",
      origin: convB,
      manager: "work",
      agents: [],
      supervision: { supervisor: convB, state: "" },
    };
    const supersededB: Todo = {
      id: "b_superseded_failed",
      title: "Work B Failed Start",
      origin: convB,
      manager: "work",
      created_at: at,
      updated_at: at,
      done_at: at,
      start_error: "computer offline",
      agents: [],
      supervision: { supervisor: convB, state: "" },
      view: {
        phase: "done",
        section: "done",
        reason: "superseded",
        rank: 0,
        line: { key: "superseded", args: { todo_id: sharedTargetId } },
      } as unknown as Todo["view"],
    };

    const planB: TaskPlan = {
      id: "plan-cov-b",
      conversation: convB,
      manager: "work",
      state: "started",
      created_at: at,
      tasks: [{ title: "Work B Failed Start", todo_id: supersededB.id, todo_write_seq: 1 }],
    } as TaskPlan;
    const standaloneSupersededB = [
      { id: "feed-cov-b-1", conversation: convB, at, kind: "task" as const, ref: supersededB.id, todo_write_seq: 1 },
    ];
    const sessions: Session[] = [
      { machine_id: "mac-a", session_id: convA, title: "Conv A", assistant: true, manager: "assistant", state: "idle", updated_at: at } as Session,
      { machine_id: "mac-b", session_id: convB, title: "Conv B", assistant: true, manager: "work", state: "idle", updated_at: at } as Session,
    ];

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path === "/api/v1/assistant") {
        return json({ machine_id: "mac-a", manager: "assistant", main: "main-a", conversations: [] });
      }
      // Put A's same-ID target before B's in the merged list while sidebar stays on A.
      if (path === "/api/v1/todos") {
        return new Response(JSON.stringify({ todos: [targetA, targetB, supersededB], todo_write_seq: 5 }), {
          status: 200,
          headers: { "Content-Type": "application/json", "X-Persona-Todo-Write-Seq": "5" },
        });
      }
      if (path === "/api/v1/sessions") return json({ sessions });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await refreshTodos();
    });

    // Sidebar stays on assistant A ("assistant") while rendering assistant B's covered handoff cards.
    await act(async () => {
      root.render(
        <StrictMode>
          <div data-covered-plan-b>
            <PlanHandoffs plan={planB} since={at} groupKey="cov-plan-b" />
          </div>
          <div data-covered-feed-b>
            <HandoffFeedRun items={standaloneSupersededB} />
          </div>
        </StrictMode>,
      );
    });

    const planBox = host.querySelector("[data-covered-plan-b]")!;
    const feedBox = host.querySelector("[data-covered-feed-b]")!;
    for (const box of [planBox, feedBox]) {
      expect(box.textContent).toContain("Work B Real Covered Target");
      expect(box.textContent).not.toContain("Assistant A Secret Covered Target");
      closePanel();
      const btn = box.querySelector<HTMLButtonElement>("button");
      expect(btn).not.toBeNull();
      await act(async () => btn!.click());
      expect(getPanel()).toEqual({ kind: "task", todo: sharedTargetId, manager: "work" });
    }
  });

  it("sanitizes malformed wait.step ({}) and nested wait fields so expanding TaskWaitInfo Details renders safely alongside 8 healthy rows", async () => {
    const healthyIds = Array.from({ length: 8 }, (_, i) => `wait_ok_${i + 1}`);
    const badId = "wait_bad_step";
    const healthyTodos = healthyIds.map((id) => makeRunningTodo(id));
    const malformedWaitRow = {
      ...makeRunningTodo(badId),
      title: "Waiting task with malformed step",
      wait: {
        kind: "external_event",
        waiting_on: "CI pipeline",
        reason: "Waiting for checks",
        step: {},
        wake_condition: { unexpected: true },
        pr_blockers: {},
        contact: { channel: {}, sender: 123, request: {} },
      },
    };
    const allIds = [...healthyIds, badId];
    const sessions = allIds.map(makeWorkingSession);

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path === "/api/v1/assistant") {
        return json({ machine_id: "mac", manager: "assistant", main: "main", conversations: [] });
      }
      if (path.includes("/feed")) {
        return json({
          items: [],
          plans: {},
          tray: {
            epoch: "e1",
            rev: ++trayRev,
            as_of: now.getTime(),
            entries: {
              running: {
                n: allIds.length,
                rows: allIds.map((id) => ({ key: `task:${id}` })),
              },
            },
          },
        });
      }
      if (path === "/api/v1/todos") return json({ todos: [...healthyTodos, malformedWaitRow] });
      if (path === "/api/v1/sessions") return json({ sessions });
      if (path.includes("/interactions")) return json({ interactions: [] });
      return json({});
    }));

    await act(async () => {
      await refresh();
      await loadFeed(conversation);
      await refreshTodos();
    });

    act(() => root.render(<StrictMode><AssistantActionBar conversation={conversation} /></StrictMode>));
    await openRunningTray();

    await expect.poll(() => host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(9);
    const toggle = host.querySelector<HTMLButtonElement>(`[data-task-wait-info="${badId}"] [data-wait-toggle]`);
    expect(toggle).not.toBeNull();

    // Expanding Details on the malformed row must never throw or unmount the tray; all 8 healthy rows remain visible.
    await act(async () => toggle!.click());
    const details = host.querySelector(`[data-task-wait-info="${badId}"] [data-wait-details]`);
    expect(details).not.toBeNull();
    expect(details?.textContent).toContain("Waiting for checks");
    expect(host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(9);
    for (const id of healthyIds) {
      expect(host.querySelector('[data-assistant-tray="running"]')?.textContent).toContain(`GameRunner task ${id}`);
    }
    expect(getState().todos.find((td) => td.id === badId)?.wait?.step).toBeUndefined();

    // Direct defensive check on TaskWaitInfo with unnormalized malformed wait.step = {}.
    const directHost = document.createElement("div");
    const directRoot = createRoot(directHost);
    const rawTodo = malformedWaitRow as unknown as Todo;
    expect(() => {
      act(() => {
        directRoot.render(<TaskWaitInfo todo={rawTodo} expanded />);
      });
    }).not.toThrow();
    expect(directHost.querySelector("[data-wait-details]")?.textContent).toContain("Waiting for checks");
    act(() => directRoot.unmount());
  });

  it("aligns tray header pulse and TaskRows/RolePipelineMiniRail collaboration_roles toggle per manager in both directions (A off/B on and A on/B off)", async () => {
    const runDirection = async (aRolesOn: boolean, bRolesOn: boolean) => {
      reset();
      resetManagerChoice();
      resetRoster();
      setRosterDefault("assistant");
      setRoster({
        default: "assistant",
        managers: [
          { id: "assistant", name: "Personal", online: true, default: true, main: "main-a", main_machine_id: "mac-a" },
          { id: "work", name: "Work", online: true, main: "main-b", main_machine_id: "mac-b" },
        ],
      });

      const convB = `dir-pipe-b-${aRolesOn ? "1" : "0"}-${bRolesOn ? "1" : "0"}`;
      const pipeTodoB: Todo = {
        ...makeRunningTodo("pipe_b_task"),
        title: "Work Pipeline Task",
        origin: convB,
        manager: "work",
        agents: [{ machine_id: "mac-b", session_id: "sess_pipe_b", linked_at: at }],
        supervision: { supervisor: convB, state: "" },
        role_pipeline: {
          state: "running",
          current: 0,
          total: 2,
          rework_rounds: 0,
          max_rework_rounds: 2,
          stages: [
            { id: "s1", kind: "implement", role: "@dev", current: true },
            { id: "s2", kind: "review", role: "@review" },
          ],
          updated_at: at,
        } as unknown as Todo["role_pipeline"],
      };
      const sessions: Session[] = [
        { machine_id: "mac-b", session_id: convB, title: "Work Conv", assistant: true, manager: "work", state: "idle", updated_at: at } as Session,
        { machine_id: "mac-b", session_id: "sess_pipe_b", title: "Work Dev", manager: "work", state: "working", status: "working", updated_at: at, todo: { id: pipeTodoB.id, title: pipeTodoB.title } } as Session,
      ];

      let workAssistantFetched = false;
      vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
        const path = new URL(url, "http://hub.example").pathname;
        const mgr = new Headers(init?.headers).get(MANAGER_HEADER);
        if (path === "/api/v1/assistant") {
          if (mgr === "work") {
            workAssistantFetched = true;
            return json({ machine_id: "mac-b", manager: "work", main: "main-b", collaboration_roles: bRolesOn, conversations: [] });
          }
          return json({ machine_id: "mac-a", manager: "assistant", main: "main-a", collaboration_roles: aRolesOn, conversations: [] });
        }
        if (path.includes(`/conversations/${convB}/feed`)) {
          return json({
            items: [],
            plans: {},
            tray: {
              epoch: "ePipe",
              rev: ++trayRev,
              as_of: now.getTime(),
              entries: { running: { n: 1, rows: [{ key: `task:${pipeTodoB.id}` }] } },
            },
          });
        }
        if (path === "/api/v1/todos") return json({ todos: [pipeTodoB] });
        if (path === "/api/v1/sessions") return json({ sessions });
        if (path.includes("/interactions")) return json({ interactions: [] });
        return json({});
      }));

      await act(async () => {
        await refresh();
        await loadFeed(convB);
        await refreshTodos();
      });

      // Sidebar stays on assistant A while inspecting assistant B's Running tray.
      expect(getState().assistant?.manager).toBe("assistant");
      expect(getState().assistant?.collaboration_roles).toBe(aRolesOn);

      act(() => root.render(<StrictMode><AssistantActionBar key={convB} conversation={convB} manager="work" /></StrictMode>));
      await openRunningTray();
      await expect.poll(() => host.querySelectorAll('[data-assistant-tray="running"] [data-task-slot]').length).toBe(1);

      if (bRolesOn) {
        await expect.poll(() => host.querySelector('[data-assistant-tray="running"] [data-pipeline-pulse]')).not.toBeNull();
        await expect.poll(() => host.querySelector('[data-assistant-tray="running"] [data-role-pipeline-mini="running"]')).not.toBeNull();
        expect(host.querySelector('[data-assistant-tray="running"] [data-mini-stage="0"]')?.textContent).toContain("@dev");
      } else {
        // Wait for B's assistant profile fetch to complete, then assert BOTH header pulse and row mini rail stay hidden.
        await expect.poll(() => workAssistantFetched).toBe(true);
        await expect.poll(() => host.querySelector('[data-assistant-tray="running"] [data-pipeline-pulse]')).toBeNull();
        expect(host.querySelector('[data-assistant-tray="running"] [data-role-pipeline-mini]')).toBeNull();
      }

      delete getFeedState().feeds[convB];
      delete getFeedState().trays[convB];
      delete getFeedState().taskCards[convB];
    };

    // Direction 1: A off, B on -> B header pulse AND B row mini rail must both appear.
    await runDirection(false, true);
    // Direction 2: A on, B off -> B header pulse AND B row mini rail must both stay hidden.
    await runDirection(true, false);
  });
});
