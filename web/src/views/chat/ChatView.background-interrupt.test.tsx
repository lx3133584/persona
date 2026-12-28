// @vitest-environment jsdom
// Stop and Esc while a foreground command runs beside background work (#40410, #40491, #40722, #41053): they stay for as
// long as the command has no result, and go once its turn is interrupted, closed or answered.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n } from "../../i18n";
import type { BackgroundTask, Item, Session } from "../../lib/types";

await initI18n("zh-Hans");

const media = vi.hoisted(() => new Set<string>());
const confirmMock = vi.hoisted(() => vi.fn<(req: { title: string; message?: string; confirmLabel: string }) => Promise<boolean>>());
const toastMock = vi.hoisted(() => vi.fn<(msg: string, tone?: "ok" | "error") => void>());

vi.hoisted(() => {
  const g = globalThis as Record<string, unknown>;
  g.matchMedia = (query: string) => ({
    get matches() { return media.has(query); },
    addEventListener() {},
    removeEventListener() {},
  });
  g.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  g.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} takeRecords() { return []; } };
});

const captured = vi.hoisted(() => ({
  sessions: {} as Record<string, Session>,
  conn: "online" as "online" | "connecting" | "offline",
  readOnlySession: false,
}));
const transcript = vi.hoisted(() => ({
  items: [] as Item[],
  loading: false,
  error: "",
  hasMore: false,
  streaming: "",
  streamEnded: false,
  streamEndedThrough: undefined as number | undefined,
}));

vi.mock("../../lib/panel", async (importOriginal) => ({ ...await importOriginal<typeof import("../../lib/panel")>(), usePanel: () => null }));
vi.mock("../../lib/router", async (importOriginal) => ({ ...await importOriginal<typeof import("../../lib/router")>(), useRoute: () => ({ name: "session", mid: "hub", id: "c1" }) }));
vi.mock("../assistant/Persona", () => ({ usePersona: () => ({ name: "Persona" }) }));
vi.mock("../../ui/confirm", () => ({ askConfirm: confirmMock }));
vi.mock("../../ui/atoms", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../ui/atoms")>();
  return { ...actual, toast: toastMock };
});

const store = await import("../../lib/store");
const feed = await import("./useTranscript");
const { ChatView } = await import("../shell/chat/ChatView");
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;

const flush = async () => {
  await act(() => vi.dynamicImportSettled());
  for (let i = 0; i < 6; i++) {
    await act(async () => { await Promise.resolve(); });
  }
  if (!vi.isFakeTimers()) {
    for (let i = 0; i < 4; i++) {
      await act(async () => { await new Promise((r) => setTimeout(r, 0)); });
    }
  }
};

const timerTask: BackgroundTask = {
  id: "timer-1",
  kind: "monitor",
  description: "Timer: 30m",
  started_at: "2026-12-23T06:35:26Z",
};

const shellTask: BackgroundTask = {
  id: "shell-1",
  kind: "shell",
  description: "Build release",
  command: "make release",
  started_at: "2026-12-23T06:40:00Z",
};

const sessionKey = (mid: string, sid: string) => `${mid}/${sid}`;
const setSession = (s: Session) => {
  captured.sessions[sessionKey(s.machine_id, s.session_id)] = s;
};
const stopBtn = () => host.querySelector<HTMLButtonElement>('[data-testid="composer-stop"]');
const visible = (el: Element | null) => el !== null && !el.closest('[hidden], [aria-hidden="true"]');
const pressEscape = (target: EventTarget = window) => act(() => {
  target.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
});

beforeEach(() => {
  media.clear();
  localStorage.clear();
  confirmMock.mockReset();
  toastMock.mockReset();
  captured.conn = "online";
  captured.readOnlySession = false;
  captured.sessions = {};
  setSession({
    machine_id: "hub",
    session_id: "c1",
    title: "Conversation",
    cwd: "/code",
    status: "idle",
    state: "idle",
  } as Session);
  transcript.items = [
    { id: "u1#0", seq: 1, role: "user", kind: "text", text: "Schedule a 30m check", ts: "2026-12-23T06:35:00Z" },
    { id: "a1#0", seq: 2, role: "assistant", kind: "text", text: "Scheduled a 30m timer.", ts: "2026-12-23T06:35:27Z" },
  ];
  transcript.loading = false;
  transcript.streaming = "";
  transcript.streamEnded = false;
  transcript.streamEndedThrough = undefined;
  vi.spyOn(feed, "useTranscript").mockReturnValue(transcript as ReturnType<typeof feed.useTranscript>);
  vi.spyOn(store, "getSession").mockImplementation((mid, sid) => captured.sessions[sessionKey(mid, sid)]);
  // The interrupt callback gates on the live connection state, not on a render's snapshot: read it through the same knob.
  const realGetState = store.getState;
  vi.spyOn(store, "getState").mockImplementation(() => ({ ...realGetState(), conn: captured.conn }));
  vi.spyOn(store, "useStore").mockImplementation((select) =>
    select({
      ...store.getState(),
      conn: captured.conn,
      readOnlySession: captured.readOnlySession,
      sessions: { hub: Object.values(captured.sessions) },
    }));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(async () => {
  await act(async () => root.unmount());
  await flush();
  host.remove();
  vi.useRealTimers();
  vi.restoreAllMocks();
  store.reset();
  vi.unstubAllGlobals();
});

describe("a foreground tool call beside background work", () => {
  it("keeps the foreground Stop while a tool call is unresolved even when background_working is set (#40410)", async () => {
    const interrupts: string[] = [];
    vi.stubGlobal("fetch", vi.fn(async (input: string | URL | Request) => {
      const url = String(input);
      if (url.endsWith("/interrupt")) {
        interrupts.push(url);
        return Response.json({ ok: true });
      }
      return Response.json({});
    }));

    setSession({
      machine_id: "hub",
      session_id: "c1",
      title: "Assistant",
      cwd: "/code",
      assistant: true,
      status: "working",
      state: "working",
      state_since: "2026-12-24T07:40:52Z",
      background_working: true,
      background: [shellTask],
      capabilities: { send: true, interrupt: true },
    } as Session);

    // The last segment streams an interim sentence and then a long Bash call whose result has not arrived yet.
    transcript.items = [
      { id: "u1#0", seq: 1, role: "user", kind: "text", text: "Trace the lineage", ts: "2026-12-24T07:39:48Z" },
      { id: "a1#0", seq: 2, role: "assistant", kind: "text", text: "能查血缘。先看宽表的返回结构。", ts: "2026-12-24T07:40:28Z" },
      { id: "a1#1", seq: 3, role: "assistant", kind: "tool_use", tool_use_id: "call-long-bash", tool_name: "Bash",
        tool_input: { command: "python3 crawl.py" }, ts: "2026-12-24T07:40:52Z" },
    ] as Item[];

    await act(async () => root.render(<ChatView mid="hub" sid="c1" assistant />));
    await flush();

    // The turn is still foreground work: the composer Stop stays and Esc interrupts, instead of the finished-row action bar.
    expect(stopBtn()).not.toBeNull();
    pressEscape();
    await flush();
    expect(interrupts).toEqual(["/api/v1/sessions/hub/c1/interrupt"]);

    // Once the tool result lands, the same hub flag folds the turn as background-only and Stop disappears.
    transcript.items = [
      ...transcript.items,
      { id: "u2#0", seq: 4, role: "user", kind: "tool_result", tool_use_id: "call-long-bash",
        content: "Exit code 1\nDone", ts: "2026-12-24T07:43:43Z" } as Item,
    ];
    await act(async () => root.render(<ChatView mid="hub" sid="c1" assistant />));
    await flush();
    expect(stopBtn()).toBeNull();
  });

  it("hides Stop and does not interrupt when an interrupted turn leaves a resultless tool while background work runs (#40411 follow-up)", async () => {
    const interrupts: string[] = [];
    vi.stubGlobal("fetch", vi.fn(async (input: string | URL | Request) => {
      const url = String(input);
      if (url.endsWith("/interrupt")) {
        interrupts.push(url);
        return Response.json({ ok: true });
      }
      return Response.json({});
    }));

    setSession({
      machine_id: "hub",
      session_id: "c1",
      title: "Assistant",
      cwd: "/code",
      assistant: true,
      status: "working",
      state: "working",
      state_since: "2026-12-24T08:05:00Z",
      background_working: true,
      background: [shellTask],
      capabilities: { send: true, interrupt: true },
    } as Session);

    // The user interrupted the turn while the Bash call was unresolved; the hub records the canonical Interrupted
    // notice and closes the turn, but the tool_use stays without a result (share_projection_test.go).
    transcript.items = [
      { id: "u1#0", seq: 1, role: "user", kind: "text", text: "Run the long suite", ts: "2026-12-24T08:04:00Z" },
      { id: "a1#0", seq: 2, role: "assistant", kind: "text", text: "Starting the tests.", ts: "2026-12-24T08:04:10Z" },
      { id: "a1#1", seq: 3, role: "assistant", kind: "tool_use", tool_use_id: "call-interrupted-bash", tool_name: "Bash",
        tool_input: { command: "npm test -- --run" }, ts: "2026-12-24T08:04:12Z" },
      { id: "n1#0", seq: 4, role: "system", kind: "notice", text: "Interrupted", ts: "2026-12-24T08:05:00Z" }, // i18n-ignore: transcript marker
    ] as Item[];

    await act(async () => root.render(<ChatView mid="hub" sid="c1" assistant />));
    await flush();

    // The closing notice wins over the missing tool result: only the background task is running, so no Stop and Esc
    // must not POST /interrupt (the hub rejects a plain interrupt of a background-only turn with turn_over_background).
    expect(stopBtn()).toBeNull();
    pressEscape();
    await flush();
    expect(interrupts).toEqual([]);
  });

  it("keeps Stop for a genuinely running foreground tool with background work and no closing record (#40411 follow-up)", async () => {
    const interrupts: string[] = [];
    vi.stubGlobal("fetch", vi.fn(async (input: string | URL | Request) => {
      const url = String(input);
      if (url.endsWith("/interrupt")) {
        interrupts.push(url);
        return Response.json({ ok: true });
      }
      return Response.json({});
    }));

    setSession({
      machine_id: "hub",
      session_id: "c1",
      title: "Assistant",
      cwd: "/code",
      assistant: true,
      status: "working",
      state: "working",
      state_since: "2026-12-24T08:10:00Z",
      background_working: true,
      background: [shellTask],
      capabilities: { send: true, interrupt: true },
    } as Session);

    transcript.items = [
      { id: "u1#0", seq: 1, role: "user", kind: "text", text: "Keep watching the build", ts: "2026-12-24T08:09:00Z" },
      { id: "a1#0", seq: 2, role: "assistant", kind: "tool_use", tool_use_id: "call-live-bash", tool_name: "Bash",
        tool_input: { command: "tail -f build.log" }, ts: "2026-12-24T08:10:00Z" },
    ] as Item[];

    await act(async () => root.render(<ChatView mid="hub" sid="c1" assistant />));
    await flush();

    expect(stopBtn()).not.toBeNull();
    pressEscape();
    await flush();
    expect(interrupts).toEqual(["/api/v1/sessions/hub/c1/interrupt"]);
  });

  it("shows Stop again when a new foreground turn starts after the interrupted resultless tool (#40411 follow-up)", async () => {
    const interrupts: string[] = [];
    vi.stubGlobal("fetch", vi.fn(async (input: string | URL | Request) => {
      const url = String(input);
      if (url.endsWith("/interrupt")) {
        interrupts.push(url);
        return Response.json({ ok: true });
      }
      return Response.json({});
    }));

    setSession({
      machine_id: "hub",
      session_id: "c1",
      title: "Assistant",
      cwd: "/code",
      assistant: true,
      status: "working",
      state: "working",
      state_since: "2026-12-24T08:15:00Z",
      background_working: true,
      background: [shellTask],
      capabilities: { send: true, interrupt: true },
    } as Session);

    // The interrupted turn stays in the transcript, then the user starts a new turn whose tool is genuinely running.
    transcript.items = [
      { id: "u1#0", seq: 1, role: "user", kind: "text", text: "Run the long suite", ts: "2026-12-24T08:04:00Z" },
      { id: "a1#0", seq: 2, role: "assistant", kind: "tool_use", tool_use_id: "call-interrupted-bash", tool_name: "Bash",
        tool_input: { command: "npm test -- --run" }, ts: "2026-12-24T08:04:12Z" },
      { id: "n1#0", seq: 3, role: "system", kind: "notice", text: "Interrupted", ts: "2026-12-24T08:05:00Z" }, // i18n-ignore: transcript marker
      { id: "u2#0", seq: 4, role: "user", kind: "text", text: "Now inspect the hang instead", ts: "2026-12-24T08:14:00Z" },
      { id: "a2#0", seq: 5, role: "assistant", kind: "tool_use", tool_use_id: "call-new-bash", tool_name: "Bash",
        tool_input: { command: "ps aux | grep node" }, ts: "2026-12-24T08:15:00Z" },
    ] as Item[];

    await act(async () => root.render(<ChatView mid="hub" sid="c1" assistant />));
    await flush();

    expect(stopBtn()).not.toBeNull();
    pressEscape();
    await flush();
    expect(interrupts).toEqual(["/api/v1/sessions/hub/c1/interrupt"]);
  });
});

describe("foreground work after a background task wakes the Assistant", () => {
  const wakeAt = "2026-12-24T08:20:00Z";
  const interruptPath = "/api/v1/sessions/hub/c1/interrupt";
  const interrupts = vi.fn();
  const oldTool: Item = {
    id: "a1#1", seq: 3, role: "assistant", kind: "tool_use", tool_use_id: "old-bash", tool_name: "Bash",
    tool_input: { command: "sleep 30" },
  };
  const interrupted: Item = { id: "n1#0", seq: 4, role: "system", kind: "notice", text: "Interrupted" }; // i18n-ignore: transcript marker
  const duration: Item = { id: "d1#0", seq: 4, role: "system", kind: "turn_duration" as Item["kind"] };
  const wake: Item = {
    id: "w1#0", seq: 5, role: "system", kind: "notice", wake: true, ts: wakeAt,
    text: "Background timer completed.",
    task: { kind: "shell", task_id: timerTask.id, status: "completed" },
  };
  const checking: Item = {
    id: "a2#0", seq: 6, role: "assistant", kind: "text", text: "Checking the timer output.",
  };
  const newTool: Item = {
    id: "a2#1", seq: 7, role: "assistant", kind: "tool_use", tool_use_id: "new-bash", tool_name: "Bash",
    tool_input: { command: "sleep 60" },
  };
  const thinking: Item = { id: "a2#0", seq: 6, role: "assistant", kind: "thinking", text: "Reviewing the result." };

  beforeEach(() => {
    interrupts.mockClear();
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith("/interrupt")) interrupts(String(input), init?.method);
      return Response.json({ ok: true });
    }));
    setSession({
      ...captured.sessions["hub/c1"]!,
      assistant: true,
      status: "working",
      state: "working",
      background_working: true,
      background: [shellTask],
      capabilities: { send: true, interrupt: true },
    });
  });

  const draw = async (...items: Item[]) => {
    transcript.items = [...transcript.items, ...items];
    await act(async () => root.render(<ChatView mid="hub" sid="c1" assistant />));
    await flush();
  };

  it.each([
    { ending: "turn_duration", prior: [duration] },
    { ending: "Interrupted with an unresolved tool", prior: [oldTool, interrupted] },
  ])("keeps Stop and Esc for a new tool after $ending", async ({ prior }) => {
    await draw(...prior, wake, checking, newTool);

    expect.soft(visible(stopBtn())).toBe(true);
    const liveWork = host.querySelector('[data-work-group="live"]');
    expect.soft(liveWork?.querySelector(":scope > button")?.getAttribute("aria-expanded")).toBe("false");
    const interimAnswer = host.querySelector('[data-answer][data-items~="a2#0"]');
    expect.soft(interimAnswer?.closest("[data-segment]")?.querySelector("[data-reply-bar]") ?? null).toBeNull();
    pressEscape();
    await flush();
    expect(interrupts.mock.calls).toEqual([[interruptPath, "POST"]]);
  });

  it("hides Stop after the woken turn answers and closes, even with an old unresolved tool", async () => {
    const reply = { ...checking, text: "The timer finished successfully." };
    await draw(oldTool, interrupted, wake, reply);
    expect(stopBtn()).toBeNull();

    await draw({ ...duration, id: "d2#0", seq: 7 });
    expect(stopBtn()).toBeNull();
    expect(host.querySelector('[data-work-group="live"]')).toBeNull();
    pressEscape();
    await flush();
    expect(interrupts).not.toHaveBeenCalled();
  });

  it("keeps the foreground live when the woken turn starts thinking while background work remains", async () => {
    await draw(duration, wake, thinking);

    expect(visible(stopBtn())).toBe(true);
    expect(host.querySelector('[data-work-group="live"]')).not.toBeNull();
  });

  it("hides Stop and ignores Esc after a task notice before the opener's duration", async () => {
    await draw({ ...wake, role: "user", kind: "text", wake: false }, newTool,
      { ...duration, seq: 8, turn_duration: { user_item_id: "u1#0" } } as Item);
    expect(stopBtn()).toBeNull();
    pressEscape();
    await flush();
    expect(interrupts).not.toHaveBeenCalled();
  });

  it("keeps Stop and Esc for a same-record patrol after a tool result and late owner duration", async () => {
    await draw(
      { id: "entry#0", seq: 5, role: "user", kind: "text", text: "Owner" },
      { id: "entry#1", seq: 5, role: "user", kind: "tool_result", tool_use_id: "previous" },
      { id: "entry#2", seq: 5, role: "user", kind: "text", text: "Patrol" },
      newTool, { ...duration, seq: 8, turn_duration: { user_item_id: "entry#0" } } as Item,
    );
    expect(visible(stopBtn())).toBe(true);
    pressEscape();
    await flush();
    expect(interrupts.mock.calls).toEqual([[interruptPath, "POST"]]);
  });

  it("keeps Stop and Esc for the live tool when a late duration names the previous input", async () => {
    const lateDuration: Item = {
      id: "d0#0", seq: 8, role: "system", kind: "turn_duration" as Item["kind"],
      turn_duration: { duration_ms: 1000, source: "test", user_item_id: "u1#0" },
    } as Item;
    await draw(wake, newTool, lateDuration);

    expect.soft(visible(stopBtn())).toBe(true);
    expect(host.querySelector('[data-work-group="live"]')).not.toBeNull();
    pressEscape();
    await flush();
    expect(interrupts.mock.calls).toEqual([[interruptPath, "POST"]]);
  });

  it("keeps Stop and Esc when a wake is still queued inside the running turn", async () => {
    const queuedWake: Item = { ...wake, id: "wq#0", seq: 8, queued: true };
    await draw(newTool, queuedWake);

    expect.soft(visible(stopBtn())).toBe(true);
    expect(host.querySelector('[data-work-group="live"]')).not.toBeNull();
    pressEscape();
    await flush();
    expect(interrupts.mock.calls).toEqual([[interruptPath, "POST"]]);
  });

  it.each([1, 2])("keeps Stop and Esc for a running tool after %i queued follow-ups", async (count) => {
    const followUps = [8, 9].slice(0, count).map((seq): Item =>
      ({ id: `q${seq}#0`, seq, role: "user", kind: "text", text: "Also check the logs", queued: true }));
    await draw(newTool, ...followUps);

    expect.soft(visible(stopBtn())).toBe(true);
    pressEscape();
    await flush();
    expect(interrupts.mock.calls).toEqual([[interruptPath, "POST"]]);
  });

  it("hides Stop when the turn a follow-up joined was interrupted with its tool unresolved", async () => {
    await draw({ ...oldTool }, { ...interrupted, id: "q4#0", role: "user", kind: "text", text: "Also", queued: true },
      { ...interrupted, seq: 5 });
    expect(stopBtn()).toBeNull();
    pressEscape();
    await flush();
    expect(interrupts).not.toHaveBeenCalled();
  });

  it("uses the wake time to wait for a lagging session status", async () => {
    vi.spyOn(Date, "now").mockReturnValue(Date.parse(wakeAt) + 1_000);
    transcript.streamEnded = true;
    transcript.streamEndedThrough = interrupted.seq;
    setSession({
      ...captured.sessions["hub/c1"]!,
      state: "idle",
      status: "idle",
      background_working: false,
    });
    await draw(oldTool, interrupted, wake, thinking);

    expect(visible(stopBtn())).toBe(true);
    expect(host.querySelector('[data-work-group="live"]')).not.toBeNull();
  });
});
