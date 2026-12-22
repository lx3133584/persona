// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { chooseManager, MANAGER_HEADER, resetManagerChoice, setRosterDefault } from "./manager-choice";
import { ensureTodo, getState, isTodoGone, refreshTodos, reset } from "./store";
import { deleteTodo } from "./todos";
import { getTodoLookupStatus, lookUpRunningTodos, lookUpTodo, retryRunningTodosList, ROUTE_REFUSED_PROBE_MS } from "./todo-lookup";

describe("lookUpTodo", () => {
  let rowReads: string[] = [];
  // a to-do closed long after it was made: past the list's closed window, still on the hub
  const closedLong = { id: "todo_closed_long", title: "Closed long after it was made", done_at: "2026-12-15T10:00:00Z", done_by: "review", created_at: "2026-11-01T10:00:00Z", agents: [] };
  const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
  const notFound = () => json({ error: "not found", code: "todo_not_found" }, 404);
  let rowAnswer: (id: string) => Response | Promise<Response> = notFound;
  const settle = () => new Promise((resolve) => setTimeout(resolve, 0));

  beforeEach(() => {
    reset();
    rowReads = [];
    rowAnswer = notFound;
    vi.stubGlobal("localStorage", { getItem: () => "mock-token", setItem: () => {}, removeItem: () => {} });
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path.startsWith("/api/v1/todos/")) {
        const id = decodeURIComponent(path.slice("/api/v1/todos/".length));
        rowReads.push(id);
        return rowAnswer(id);
      }
      // the bounded list, caught up, without the rows these tests ask about
      if (path === "/api/v1/todos") return new Response(JSON.stringify({ todos: [], todo_write_seq: 5 }), { status: 200, headers: { "Content-Type": "application/json", "X-Persona-Todo-Write-Seq": "5" } });
      return json({});
    }));
  });

  afterEach(async () => {
    await settle();
    vi.useRealTimers();
    reset();
    resetManagerChoice();
    vi.unstubAllGlobals();
  });

  it("a 404 records the task gone, and a settled id is not asked again", async () => {
    lookUpTodo("todo_missing_a");
    lookUpTodo("todo_missing_a"); // one read while one is out
    await settle();
    expect(rowReads).toEqual(["todo_missing_a"]);
    expect(getState().todoGone.todo_missing_a).toBe(true);
    lookUpTodo("todo_missing_a");
    await settle();
    expect(rowReads).toEqual(["todo_missing_a"]);
  });

  it("brings in a closed row the list's closed window left out, and keeps it across the next list read", async () => {
    rowAnswer = () => json({ todo: closedLong });
    lookUpTodo(closedLong.id);
    await settle();
    expect(getState().todoGone[closedLong.id]).toBeUndefined();
    expect(getState().todos.find((x) => x.id === closedLong.id)?.title).toBe(closedLong.title);
    expect(getState().olderClosedTodos.map((x) => x.id)).toContain(closedLong.id);
    await ensureTodo("todo_missing_b", 5); // another full list read, which again has no closed rows
    await settle();
    expect(getState().todos.some((x) => x.id === closedLong.id)).toBe(true);
  });

  it("a failed read says nothing and is asked again on the next call", async () => {
    rowAnswer = () => json({ error: "unavailable" }, 503);
    lookUpTodo("todo_missing_a");
    await settle();
    expect(getState().todoGone.todo_missing_a).toBeUndefined();
    lookUpTodo("todo_missing_a");
    await settle();
    expect(rowReads).toEqual(["todo_missing_a", "todo_missing_a"]);
  });

  it("caps concurrent running-tray lookups to 4 and recovers all 8 missing tasks without duplicate reads", async () => {
    const ids = Array.from({ length: 8 }, (_, i) => `todo_run_${i + 1}`);
    let inFlight = 0;
    let peakInFlight = 0;
    const resolvers: Array<() => void> = [];
    rowAnswer = (id) => new Promise<Response>((resolve) => {
      inFlight++;
      peakInFlight = Math.max(peakInFlight, inFlight);
      resolvers.push(() => {
        inFlight--;
        resolve(json({
          todo: {
            id,
            title: `Task ${id}`,
            origin: "dir-game",
            created_at: "2026-12-22T01:00:00Z",
            updated_at: "2026-12-22T01:00:00Z",
            agents: [{ machine_id: "mac", session_id: `sess_${id}`, linked_at: "2026-12-22T01:00:00Z" }],
          },
        }));
      });
    });

    lookUpRunningTodos([...ids, ...ids]); // duplicates ignored
    expect(getTodoLookupStatus(ids)).toBe("loading");
    expect(peakInFlight).toBe(4);
    expect(rowReads).toHaveLength(4);

    while (resolvers.length > 0 || getState().todos.length < 8) {
      const next = resolvers.shift();
      if (next) next();
      await settle();
    }

    expect(peakInFlight).toBeLessThanOrEqual(4);
    expect(rowReads).toHaveLength(8);
    expect(new Set(getState().todos.map((t) => t.id))).toEqual(new Set(ids));
    expect(getTodoLookupStatus(ids)).toBe("idle");

    // Re-calling after all 8 exist locally sends zero extra requests.
    lookUpRunningTodos(ids);
    await settle();
    expect(rowReads).toHaveLength(8);
  });

  it("applies failure cooldown on automatic running-tray lookups and allows immediate manual Retry", async () => {
    const ids = ["todo_fail_1", "todo_fail_2"];
    rowAnswer = () => json({ error: "unavailable" }, 503);

    lookUpRunningTodos(ids);
    await settle();
    expect(rowReads).toEqual(ids);
    expect(getTodoLookupStatus(ids)).toBe("failed");

    // Repeated automatic triggers within cooldown do not storm the hub.
    lookUpRunningTodos(ids);
    lookUpRunningTodos(ids);
    await settle();
    expect(rowReads).toEqual(ids);

    // Explicit manual Retry bypasses cooldown and recovers both rows.
    rowAnswer = (id) => json({
      todo: { id, title: `Recovered ${id}`, origin: "dir-game", created_at: "2026-12-22T01:00:00Z", updated_at: "2026-12-22T01:00:00Z", agents: [] },
    });
    lookUpRunningTodos(ids, { force: true });
    expect(getTodoLookupStatus(ids)).toBe("loading");
    await settle();
    expect(rowReads).toEqual([...ids, ...ids]);
    expect(getState().todos.map((t) => t.id).sort()).toEqual(ids);
    expect(getTodoLookupStatus(ids)).toBe("idle");
  });

  it("falls back to list refresh on 405 from older hubs without repeating single-row requests", async () => {
    let listReads = 0;
    const prevFetch = vi.mocked(fetch);
    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path === "/api/v1/todos") listReads++;
      return prevFetch(url, init);
    }));
    rowAnswer = () => json({ error: "method not allowed" }, 405);

    lookUpRunningTodos(["todo_old_1", "todo_old_2"]);
    await settle();
    await settle();
    const afterFirst = rowReads.length;
    expect(listReads).toBeGreaterThanOrEqual(1);

    // Subsequent automatic trigger does not keep hitting the unsupported single-row route.
    lookUpRunningTodos(["todo_old_1", "todo_old_2"]);
    await settle();
    expect(rowReads.length).toBe(afterFirst);
    expect(getTodoLookupStatus(["todo_old_1", "todo_old_2"])).toBe("failed");

    // Manual Retry on a 405 scope re-probes with a single item (not all missing IDs) and falls back to one list read,
    // settling cleanly back to "failed" when the old hub still returns 405 and omits the rows.
    lookUpRunningTodos(["todo_old_1", "todo_old_2"], { force: true });
    expect(getTodoLookupStatus(["todo_old_1", "todo_old_2"])).toBe("loading");
    await settle();
    await settle();
    expect(listReads).toBeGreaterThanOrEqual(2);
    expect(rowReads.length).toBe(afterFirst + 1);
    expect(getTodoLookupStatus(["todo_old_1", "todo_old_2"])).toBe("failed");
  });

  it("recovers via single-item re-probe after a 405 manager upgrades in place (manual Retry and TTL expiry)", async () => {
    let listReads = 0;
    let upgraded = false;
    const ids = ["upg_1", "upg_2", "upg_3"];
    vi.useFakeTimers({ toFake: ["Date"] });
    const start = new Date("2026-12-22T02:00:00Z");
    vi.setSystemTime(start);

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path.startsWith("/api/v1/todos/")) {
        const id = decodeURIComponent(path.slice("/api/v1/todos/".length));
        rowReads.push(id);
        if (!upgraded) return json({ error: "method not allowed" }, 405);
        return json({ todo: { id, title: `Upgraded ${id}`, origin: "dir-game", created_at: "2026-12-22T01:00:00Z", updated_at: "2026-12-22T01:00:00Z", agents: [] } });
      }
      if (path === "/api/v1/todos") {
        listReads++;
        return json({ todos: [], todo_write_seq: 10 });
      }
      return json({});
    }));

    // Initial 405 falls back to list (which still omits ids) and latches unsupported window.
    lookUpRunningTodos(ids, { manager: "work" });
    await settle();
    await settle();
    const afterInitial = rowReads.length;
    expect(listReads).toBe(1);
    expect(getTodoLookupStatus(ids, "work")).toBe("failed");

    // Repeated automatic calls within cooldown/unsupported window send zero single-row GETs.
    lookUpRunningTodos(ids, { manager: "work" });
    await settle();
    expect(rowReads.length).toBe(afterInitial);

    // Same manager upgrades: manual Retry sends 1 probe, clears latch on 200, and recovers all 3 rows.
    upgraded = true;
    lookUpRunningTodos(ids, { force: true, manager: "work" });
    expect(rowReads.length).toBe(afterInitial + 1); // Only 1 probe in flight initially
    await settle();
    await settle();
    expect(new Set(getState().todos.map((t) => t.id))).toEqual(new Set(ids));
    expect(getTodoLookupStatus(ids, "work")).toBe("idle");

    // Verify automatic TTL re-probe without manual Retry on another upgraded batch.
    upgraded = false;
    const ttlIds = ["ttl_1", "ttl_2"];
    lookUpRunningTodos(ttlIds, { manager: "work" });
    await settle();
    await settle();
    expect(getTodoLookupStatus(ttlIds, "work")).toBe("failed");
    const beforeExpiry = rowReads.length;

    upgraded = true;
    vi.setSystemTime(new Date(start.getTime() + ROUTE_REFUSED_PROBE_MS + 1000));
    lookUpRunningTodos(ttlIds, { manager: "work" });
    await settle();
    await settle();
    expect(rowReads.length).toBe(beforeExpiry + 2);
    expect(getState().todos.some((t) => t.id === "ttl_1")).toBe(true);
    expect(getState().todos.some((t) => t.id === "ttl_2")).toBe(true);
  });

  it("sends X-Persona-Manager for a non-default assistant on cold hub and isolates 404 gone across scopes", async () => {
    setRosterDefault("assistant");
    chooseManager("work");
    const ids = Array.from({ length: 8 }, (_, i) => `work_run_${i + 1}`);
    const seenHeaders: Array<{ id: string; manager: string | null }> = [];

    // Cold hub: no todoOwner cache; only responds 200 when X-Persona-Manager === "work".
    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      const path = new URL(url, "http://hub.example").pathname;
      const mgr = new Headers(init?.headers).get(MANAGER_HEADER);
      if (path.startsWith("/api/v1/todos/")) {
        const id = decodeURIComponent(path.slice("/api/v1/todos/".length));
        seenHeaders.push({ id, manager: mgr });
        if (mgr !== "work") return notFound();
        return json({
          todo: {
            id,
            title: `Work task ${id}`,
            origin: "dir-work",
            created_at: "2026-12-22T01:00:00Z",
            updated_at: "2026-12-22T01:00:00Z",
            agents: [],
          },
        });
      }
      if (path === "/api/v1/todos") return json({ todos: [] });
      return json({});
    }));

    // Wrong-scope (unscoped + default manager) lookups get 404 todo_not_found.
    lookUpTodo(ids[0]);
    lookUpRunningTodos(ids.slice(1, 3), { manager: "assistant" });
    await settle();
    expect(getState().todoGone[ids[0]]).toBe(true);
    expect(getState().todoGone[ids[1]]).toBe(true);
    expect(isTodoGone(getState(), ids[1], "assistant")).toBe(true);
    expect(isTodoGone(getState(), ids[1], "work")).toBe(false);
    expect(getTodoLookupStatus(ids.slice(0, 3), "assistant")).toBe("gone");
    expect(getTodoLookupStatus(ids, "work")).toBe("idle");

    // Correct non-default scope ("work") is NOT blocked by default scope's 404 and sends X-Persona-Manager: work.
    seenHeaders.length = 0;
    lookUpRunningTodos(ids, { manager: "work" });
    await settle();
    await settle();
    expect(seenHeaders).toHaveLength(8);
    expect(seenHeaders.every((entry) => entry.manager === "work")).toBe(true);
    expect(new Set(getState().todos.filter((t) => t.manager === "work").map((t) => t.id))).toEqual(new Set(ids));
    expect(isTodoGone(getState(), ids[0], "work")).toBe(false);
    expect(getTodoLookupStatus(ids, "work")).toBe("idle");
  });

  it("prevents an older in-flight list 200 from deleting a detail-recovered open row, and skips queued GETs filled by a concurrent list", async () => {
    let resolveOldList!: (res: Response) => void;
    let listCall = 0;
    const detailResolvers = new Map<string, () => void>();
    const makeTodo = (id: string) => ({
      id,
      title: `Task ${id}`,
      origin: "dir-game",
      created_at: "2026-12-22T01:00:00Z",
      updated_at: "2026-12-22T01:00:00Z",
      agents: [],
    });

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path === "/api/v1/todos") {
        listCall++;
        if (listCall === 1) {
          return new Promise<Response>((resolve) => { resolveOldList = resolve; });
        }
        return json({
          todos: ["open_1", "q_1", "q_2", "q_3", "q_4", "q_5", "q_6", "q_7", "q_8"].map(makeTodo),
        });
      }
      if (path.startsWith("/api/v1/todos/")) {
        const id = decodeURIComponent(path.slice("/api/v1/todos/".length));
        rowReads.push(id);
        if (id === "open_1") return json({ todo: makeTodo(id) });
        return new Promise<Response>((resolve) => {
          detailResolvers.set(id, () => resolve(json({ todo: makeTodo(id) })));
        });
      }
      return json({});
    }));

    // Order 1: start an older list read, recover open_1 via detail GET first, then resolve the older empty list 200.
    const oldListDone = refreshTodos();
    lookUpRunningTodos(["open_1"]);
    await settle();
    expect(getState().todos.map((t) => t.id)).toContain("open_1");

    resolveOldList(json({ todos: [] }));
    await oldListDone;
    expect(getState().todos.map((t) => t.id)).toContain("open_1");

    // Order 2: enqueue 8 missing IDs (4 in flight, 4 queued); concurrent list fills all 8 before the queue drains.
    rowReads.length = 0;
    const batch = Array.from({ length: 8 }, (_, i) => `q_${i + 1}`);
    lookUpRunningTodos(batch);
    expect(rowReads).toEqual(["q_1", "q_2", "q_3", "q_4"]);

    await refreshTodos();
    for (const done of detailResolvers.values()) done();
    await settle();
    await settle();

    // Queued q_5..q_8 were already populated by the concurrent list and must NOT trigger redundant GETs.
    expect(rowReads).toEqual(["q_1", "q_2", "q_3", "q_4"]);
    expect(batch.every((id) => getState().todos.some((t) => t.id === id))).toBe(true);
  });

  it("normalizes malformed fields from single-row detail 200 and rejects corrupted done_at", async () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    rowAnswer = (id) => {
      if (id === "detail_dirty") {
        return json({
          todo: {
            id,
            title: "Dirty detail",
            origin: "dir-game",
            part_of: 7,
            agents: [null, "bad", { machine_id: "mac", session_id: "sess_ok", linked_at: "2026-12-22T01:00:00Z" }],
            created_at: "2026-12-22T01:00:00Z",
            updated_at: "2026-12-22T01:00:00Z",
          },
        });
      }
      return json({ todo: { id, title: "Corrupt done", done_at: 12345 } });
    };

    lookUpRunningTodos(["detail_dirty", "detail_corrupt"]);
    await settle();
    const dirty = getState().todos.find((t) => t.id === "detail_dirty");
    expect(dirty).toBeDefined();
    expect(dirty?.part_of).toBeUndefined();
    expect(dirty?.agents).toHaveLength(1);
    expect(dirty?.agents?.[0].session_id).toBe("sess_ok");
    expect(getState().todos.some((t) => t.id === "detail_corrupt")).toBe(false);
    expect(getTodoLookupStatus(["detail_corrupt"])).toBe("failed");
    warn.mockRestore();
  });

  it("treats route-missing 404 as legacy fallback, 404 no_manager as retryable failure, and keeps lookUpTodo working after 405", async () => {
    let listReads = 0;
    let listPayload: unknown[] = [];
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path.startsWith("/api/v1/todos/")) {
        const id = decodeURIComponent(path.slice("/api/v1/todos/".length));
        rowReads.push(id);
        return rowAnswer(id);
      }
      if (path === "/api/v1/todos") {
        listReads++;
        return json({ todos: listPayload, todo_write_seq: 6 });
      }
      return json({});
    }));

    // 404 with code "no_manager" is retryable and does NOT mark the todo gone or the scope unsupported.
    rowAnswer = () => json({ error: "unknown assistant", code: "no_manager" }, 404);
    lookUpRunningTodos(["todo_no_mgr"]);
    await settle();
    expect(getState().todoGone.todo_no_mgr).toBeUndefined();
    expect(getTodoLookupStatus(["todo_no_mgr"])).toBe("failed");

    rowAnswer = (id) => json({
      todo: { id, title: "Recovered after no_manager", origin: "dir-game", created_at: "2026-12-22T01:00:00Z", updated_at: "2026-12-22T01:00:00Z", agents: [] },
    });
    lookUpRunningTodos(["todo_no_mgr"], { force: true });
    await settle();
    expect(getState().todos.some((t) => t.id === "todo_no_mgr")).toBe(true);
    expect(getTodoLookupStatus(["todo_no_mgr"])).toBe("idle");

    // Plain 404 without code "todo_not_found" or "no_manager" (older hub lacking the route) falls back without setting todoGone.
    rowAnswer = () => new Response("404 page not found\n", { status: 404, headers: { "Content-Type": "text/plain" } });
    lookUpRunningTodos(["todo_route_404"]);
    await settle();
    await settle();
    expect(getState().todoGone.todo_route_404).toBeUndefined();
    expect(listReads).toBe(1);
    expect(getTodoLookupStatus(["todo_route_404"])).toBe("failed");

    // After the scope is marked unsupported, lookUpTodo still recovers via the list fallback instead of dropping the request.
    listPayload = [{ id: "todo_handoff_1", title: "Handoff recovered via list", origin: "dir-game", created_at: "2026-12-22T01:00:00Z", updated_at: "2026-12-22T01:00:00Z", agents: [] }];
    const readsBeforeHandoff = rowReads.length;
    lookUpTodo("todo_handoff_1");
    await settle();
    await settle();
    expect(rowReads.length).toBe(readsBeforeHandoff);
    expect(listReads).toBe(2);
    expect(getState().todos.some((t) => t.id === "todo_handoff_1")).toBe(true);
  });

  it("clears dequeued scope-local gone and failed records when a later list read confirms the row while preserving manager isolation", async () => {
    setRosterDefault("assistant");
    let listPayload: unknown[] = [];
    const seenManagers: Array<{ id: string; manager: string | null }> = [];
    let detailAnswer: (id: string, manager: string | null) => Response = () => json({ error: "not found", code: "todo_not_found" }, 404);

    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      const path = new URL(url, "http://hub.example").pathname;
      const mgr = new Headers(init?.headers).get(MANAGER_HEADER);
      if (path.startsWith("/api/v1/todos/")) {
        const id = decodeURIComponent(path.slice("/api/v1/todos/".length));
        seenManagers.push({ id, manager: mgr });
        return detailAnswer(id, mgr);
      }
      if (path === "/api/v1/todos") {
        return json({ todos: listPayload, todo_write_seq: 10 });
      }
      return json({});
    }));

    // 1. Mark reborn_1 as gone under "work" and retry_1 as failed under "work".
    detailAnswer = (id) => id === "reborn_1"
      ? json({ error: "not found", code: "todo_not_found" }, 404)
      : json({ error: "busy" }, 503);
    lookUpRunningTodos(["reborn_1", "retry_1"], { manager: "work" });
    await settle();
    expect(getTodoLookupStatus(["reborn_1"], "work")).toBe("gone");
    expect(getTodoLookupStatus(["retry_1"], "work")).toBe("failed");

    // 2. A list read containing reborn_1 for a DIFFERENT manager ("assistant") must NOT clear "work"'s gone mark.
    listPayload = [
      { id: "reborn_1", title: "Default assistant row", origin: "dir-main", manager: "assistant", created_at: "2026-12-22T01:00:00Z", updated_at: "2026-12-22T01:00:00Z", agents: [] },
    ];
    await refreshTodos();
    expect(getTodoLookupStatus(["reborn_1"], "work")).toBe("gone");

    // 3. A list read confirming both rows under "work" clears "work"'s dequeued gone and failed records.
    listPayload = [
      { id: "reborn_1", title: "Work reborn", origin: "dir-work", manager: "work", created_at: "2026-12-22T01:00:00Z", updated_at: "2026-12-22T01:00:00Z", agents: [] },
      { id: "retry_1", title: "Work retry", origin: "dir-work", manager: "work", created_at: "2026-12-22T01:00:00Z", updated_at: "2026-12-22T01:00:00Z", agents: [] },
    ];
    await refreshTodos();
    expect(getTodoLookupStatus(["reborn_1", "retry_1"], "work")).toBe("idle");

    // 4. Both rows later disappear from the bounded list; non-forced recovery must fetch both again immediately.
    listPayload = [];
    await refreshTodos();
    seenManagers.length = 0;
    detailAnswer = (id) => json({
      todo: { id, title: `Recovered ${id}`, origin: "dir-work", manager: "work", created_at: "2026-12-22T01:00:00Z", updated_at: "2026-12-22T01:00:00Z", agents: [] },
    });
    lookUpRunningTodos(["reborn_1", "retry_1"], { manager: "work" });
    await settle();

    expect(seenManagers).toEqual([
      { id: "reborn_1", manager: "work" },
      { id: "retry_1", manager: "work" },
    ]);
    expect(getState().todos.some((t) => t.id === "reborn_1" && t.manager === "work")).toBe(true);
    expect(getState().todos.some((t) => t.id === "retry_1" && t.manager === "work")).toBe(true);
    expect(getTodoLookupStatus(["reborn_1", "retry_1"], "work")).toBe("idle");
  });

  it("fences delayed stale detail 200 after a newer merged list confirms remote deletion or local delete, isolated by target, without blocking fresh requests", async () => {
    setRosterDefault("assistant");
    let resolveStaleDetail!: (res: Response) => void;
    let resolveLocalDelDetail!: (res: Response) => void;
    let resolveWorkSameId!: (res: Response) => void;
    let detailCalls = 0;
    let remoteDeleted = false;
    const makeTodo = (id: string, manager?: string) => ({
      id,
      title: `Task ${id}`,
      origin: "dir-game",
      ...(manager ? { manager } : {}),
      created_at: "2026-12-22T01:00:00Z",
      updated_at: "2026-12-22T01:00:00Z",
      agents: [],
    });

    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      const path = new URL(url, "http://hub.example").pathname;
      const method = init?.method ?? "GET";
      const mgr = new Headers(init?.headers).get(MANAGER_HEADER);
      if (path === "/api/v1/todos") {
        return json({ todos: [makeTodo("still_live")] });
      }
      if (method === "DELETE" && path === "/api/v1/todos/local_del") {
        return json({ ok: true });
      }
      if (path === "/api/v1/todos/remote_del") {
        detailCalls++;
        if (detailCalls === 1) {
          return new Promise<Response>((resolve) => { resolveStaleDetail = resolve; });
        }
        return remoteDeleted ? notFound() : json({ todo: makeTodo("remote_del") });
      }
      if (path === "/api/v1/todos/local_del") {
        if (mgr === "work") {
          return new Promise<Response>((resolve) => { resolveWorkSameId = resolve; });
        }
        return new Promise<Response>((resolve) => { resolveLocalDelDetail = resolve; });
      }
      if (path === "/api/v1/todos/fresh_ok") {
        return json({ todo: makeTodo("fresh_ok") });
      }
      return json({});
    }));

    // 1. Start detail GET for remote_del and hold its 200 response.
    lookUpRunningTodos(["remote_del"]);
    expect(detailCalls).toBe(1);

    // 2. Another client deletes remote_del; a newer merged list 200 confirms it is absent.
    remoteDeleted = true;
    await refreshTodos();
    expect(getState().todos.map((t) => t.id)).toEqual(["still_live"]);

    // 3. Release the old stale detail 200: it must NOT resurrect remote_del.
    resolveStaleDetail(json({ todo: makeTodo("remote_del") }));
    await settle();
    await settle();
    expect(getState().todos.some((t) => t.id === "remote_del")).toBe(false);
    expect(getTodoLookupStatus(["remote_del"])).toBe("gone");

    // 4. Target-isolated local delete fence: deleting (assistant, local_del) fences only assistant's stale GET,
    //    NOT work's concurrent GET for the same id.
    lookUpRunningTodos(["local_del"], { manager: "assistant" });
    lookUpRunningTodos(["local_del"], { manager: "work" });
    await deleteTodo("local_del", "assistant");
    resolveLocalDelDetail(json({ todo: makeTodo("local_del", "assistant") }));
    resolveWorkSameId(json({ todo: makeTodo("local_del", "work") }));
    await settle();
    expect(getState().todos.some((t) => t.id === "local_del" && (!t.manager || t.manager === "assistant"))).toBe(false);
    expect(getState().todos.some((t) => t.id === "local_del" && t.manager === "work")).toBe(true);

    // 5. Paired allow-side: a fresh detail request issued after the list & delete is allowed through and inserts normally.
    lookUpRunningTodos(["fresh_ok"]);
    await settle();
    expect(getState().todos.some((t) => t.id === "fresh_ok")).toBe(true);
  });

  it("preserves detail-recovered A while still applying an in-flight initial merged list with unrelated B and todosLoaded, and lets a later list remove deleted A", async () => {
    let resolveInitialList!: (res: Response) => void;
    let listCall = 0;
    const makeTodo = (id: string) => ({
      id,
      title: `Task ${id}`,
      origin: "dir-game",
      created_at: "2026-12-22T01:00:00Z",
      updated_at: "2026-12-22T01:00:00Z",
      agents: [],
    });

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path === "/api/v1/todos") {
        listCall++;
        if (listCall === 1) {
          return new Promise<Response>((resolve) => { resolveInitialList = resolve; });
        }
        return json({ todos: [makeTodo("list_b")], todo_write_seq: 10 });
      }
      if (path === "/api/v1/todos/detail_a") {
        return json({ todo: makeTodo("detail_a") });
      }
      return json({});
    }));

    expect(getState().todosLoaded).toBe(false);
    const initialList = refreshTodos();
    lookUpRunningTodos(["detail_a"]);
    await settle();
    expect(getState().todos.map((t) => t.id)).toContain("detail_a");

    // Initial merged list lands with unrelated task B (omitting detail_a): must apply B + todosLoaded AND preserve A.
    resolveInitialList(json({ todos: [makeTodo("list_b")], todo_write_seq: 9 }));
    await initialList;

    expect(getState().todosLoaded).toBe(true);
    expect(getState().todoWriteSeq).toBe(9);
    const ids = new Set(getState().todos.map((t) => t.id));
    expect(ids.has("detail_a")).toBe(true);
    expect(ids.has("list_b")).toBe(true);

    // A strictly newer list started AFTER detail_a completed confirming detail_a is gone removes detail_a cleanly.
    await refreshTodos();
    expect(getState().todos.map((t) => t.id)).toEqual(["list_b"]);
  });

  it("shares definitive 404 within the same manager scope (default and non-default) without polluting another manager", async () => {
    setRosterDefault("assistant");
    const calls: Array<{ id: string; manager: string | null }> = [];
    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      const path = new URL(url, "http://hub.example").pathname;
      const mgr = new Headers(init?.headers).get(MANAGER_HEADER);
      if (path.startsWith("/api/v1/todos/")) {
        const id = decodeURIComponent(path.slice("/api/v1/todos/".length));
        calls.push({ id, manager: mgr });
        if (id === "gone_default" && mgr === "work") {
          return json({
            todo: {
              id,
              title: "Work alive",
              manager: "work",
              created_at: "2026-12-22T01:00:00Z",
              updated_at: "2026-12-22T01:00:00Z",
              agents: [],
            },
          });
        }
        return notFound();
      }
      return json({ todos: [] });
    }));

    // 1. Default assistant scoped 404 shares into todoGone + isTodoGone("assistant") without polluting "work".
    lookUpRunningTodos(["gone_default"], { manager: "assistant" });
    await settle();
    expect(getTodoLookupStatus(["gone_default"], "assistant")).toBe("gone");
    lookUpTodo("gone_default");
    await settle();
    expect(getState().todoGone.gone_default).toBe(true);
    expect(isTodoGone(getState(), "gone_default", "assistant")).toBe(true);
    expect(isTodoGone(getState(), "gone_default", "work")).toBe(false);
    expect(calls).toHaveLength(1);

    // Another manager ("work") is NOT polluted and can still fetch & recover the same id.
    expect(getTodoLookupStatus(["gone_default"], "work")).toBe("idle");
    lookUpRunningTodos(["gone_default"], { manager: "work" });
    await settle();
    expect(getState().todos.some((t) => t.id === "gone_default" && t.manager === "work")).toBe(true);

    // 2. Non-default manager ("work") scoped 404 marks isTodoGone("work") true WITHOUT setting unscoped default todoGone.
    lookUpRunningTodos(["gone_work_only"], { manager: "work" });
    await settle();
    expect(isTodoGone(getState(), "gone_work_only", "work")).toBe(true);
    expect(isTodoGone(getState(), "gone_work_only", "assistant")).toBe(false);
    expect(getState().todoGone.gone_work_only).toBeUndefined();
  });

  it("anchors coalesced cross-conversation GET /todos seq to the underlying HTTP start so a late follower never wipes a detail-recovered row", async () => {
    let listRequests = 0;
    let resolveSharedList!: (res: Response) => void;
    let resolveDetailA!: (res: Response) => void;
    const makeTodo = (id: string) => ({
      id,
      title: `Task ${id}`,
      origin: "dir-game",
      created_at: "2026-12-22T01:00:00Z",
      updated_at: "2026-12-22T01:00:00Z",
      agents: [],
    });

    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      const path = new URL(url, "http://hub.example").pathname;
      if (path === "/api/v1/todos") {
        listRequests++;
        if (listRequests === 1) {
          return new Promise<Response>((resolve) => { resolveSharedList = resolve; });
        }
        return json({ todos: [makeTodo("B")], todo_write_seq: 12 });
      }
      if (path === "/api/v1/todos/A") {
        return new Promise<Response>((resolve) => { resolveDetailA = resolve; });
      }
      if (path === "/api/v1/sessions") return json({ sessions: [] });
      return json({});
    }));

    // 1. L1 starts the only underlying GET /api/v1/todos.
    const l1 = retryRunningTodosList("conv-1");
    await settle();
    expect(listRequests).toBe(1);

    // 2. Detail lookup D for A begins after L1 started.
    lookUpRunningTodos(["A"]);
    await settle();

    // 3. Another conversation L2 coalesces onto L1's same in-flight GET /api/v1/todos (still 1 HTTP GET).
    const l2 = retryRunningTodosList("conv-2");
    await settle();
    expect(listRequests).toBe(1);

    // 4. Detail D resolves FIRST and writes A into store.todos.
    resolveDetailA(json({ todo: makeTodo("A") }));
    await settle();
    expect(getState().todos.map((t) => t.id)).toContain("A");

    // 5. The single shared pre-D GET /api/v1/todos finally resolves with [B]: L2 must inherit L1's seq and preserve A!
    resolveSharedList(json({ todos: [makeTodo("B")], todo_write_seq: 10 }));
    await Promise.all([l1, l2]);
    await settle();

    const idsAfterShared = new Set(getState().todos.map((t) => t.id));
    expect(idsAfterShared.has("A")).toBe(true);
    expect(idsAfterShared.has("B")).toBe(true);

    // 6. Paired check: a genuinely NEW list GET started AFTER D completed confirming A is absent removes A cleanly.
    await refreshTodos();
    expect(listRequests).toBe(2);
    expect(getState().todos.map((t) => t.id)).toEqual(["B"]);
  });
});
