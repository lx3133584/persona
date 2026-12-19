// @vitest-environment jsdom
// "All chats" lists the background supervisor (#5082) with the scheduled tasks' chats, marked built in, and its menu only
// copies its id: it is not renamed, archived or made 常驻. And it opens on All, each chat the hub opened by itself with its
// origin's mark, decided as its filter is (#5195).
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Session } from "../../lib/types";

const hub = vi.hoisted(() => ({
  fetched: [] as unknown[],
  tasks: [] as unknown[],
  runs: [] as unknown[],
  state: { assistant: null as unknown, sessions: {} as Record<string, unknown[]>, conn: "connecting" as "connecting" | "online" },
}));
vi.mock("../../lib/api", async (original) => {
  const real = await original<typeof import("../../lib/api")>();
  return {
    ...real,
    api: vi.fn(async (path: string) => {
      if (path === "/assistant?archived=1") return { conversations: hub.fetched };
      if (path === "/assistant/tasks") return { tasks: hub.tasks };
      if (path === "/assistant/runs") return { runs: hub.runs };
      throw new real.ApiError(404, "not found", {});
    }),
  };
});
vi.mock("../../lib/store", async (original) => {
  const real = await original<typeof import("../../lib/store")>();
  return {
    ...real,
    refreshAssistant: async () => {},
    useStore: <T,>(select: (s: ReturnType<typeof real.getState>) => T): T => select({ ...real.getState(), ...hub.state } as ReturnType<typeof real.getState>),
  };
});
vi.mock("../../ui/atoms", async (original) => ({ ...(await original<typeof import("../../ui/atoms")>()), toast: vi.fn() }));
import { History } from "./History";
import { forgetTaskChatFallback } from "../../lib/task-chat-fallback";

vi.hoisted(() => {
  const g = globalThis as Record<string, unknown>;
  g.IS_REACT_ACT_ENVIRONMENT = true;
  g.matchMedia = (q: string) => ({ matches: q.includes("min-width"), addEventListener() {}, removeEventListener() {} });
});

const conv = (sid: string, p: Partial<Session> = {}): Session => ({
  machine_id: "server", session_id: sid, title: `对话 ${sid}`, cwd: "/home/me/.persona/assistant", status: "idle", assistant: true,
  updated_at: "2026-11-01T09:00:00Z", ...p,
} as Session);

let host: HTMLDivElement;
let root: Root;
const flush = async () => {
  for (let i = 0; i < 8; i++) await act(async () => { await Promise.resolve(); });
};
const mount = async (origin?: string) => {
  root = createRoot(host);
  act(() => root.render(<History origin={origin} onToggleSidebar={() => {}} />));
  await flush();
};
const titles = () => [...host.querySelectorAll("a")].map((a) => a.getAttribute("title")?.split("\n")[0]);

beforeEach(() => {
  forgetTaskChatFallback();
  const list = [conv("main"), conv("bg", { title: "后台督办", origin: "task" }), conv("morning", { origin: "task" }), conv("mine", { origin: "user" })];
  hub.fetched = list;
  hub.tasks = [];
  hub.runs = [];
  hub.state = { assistant: { machine_id: "server", main: "main", background_supervisor: "bg", conversations: list }, sessions: { server: list }, conn: "connecting" };
  host = document.createElement("div");
  document.body.append(host);
});
afterEach(() => {
  act(() => root.unmount());
  host.remove();
  forgetTaskChatFallback();
});

describe("全部对话 hides scheduled, inbox, and background supervisor chats by default", () => {
  it("excludes background supervisor, scheduled task, and inbox chats from All chats and Archived view", async () => {
    const list = [
      conv("main"),
      conv("bg", { title: "后台督办", origin: "task", list_bucket: "scheduled" }),
      conv("morning", { origin: "task", list_bucket: "scheduled" }),
      conv("archived-task", { origin: "task", list_bucket: "scheduled", archived: true }),
      conv("inbox-1", { origin: "inbox", list_bucket: "inbox", archived: true }),
      conv("lark-1", { origin: "lark_agent" }),
      conv("mine", { origin: "user" }),
      conv("archived-mine", { origin: "user", archived: true }),
    ];
    hub.fetched = list;
    hub.state = { assistant: { machine_id: "server", main: "main", background_supervisor: "bg", conversations: list.filter((c) => !c.archived) }, sessions: { server: list }, conn: "connecting" };
    await mount();
    expect(titles()).toEqual(["主对话", "对话 lark-1", "对话 mine", "对话 archived-mine"]);
    const chipLabels = [...host.querySelectorAll('[role="group"] button')].map((b) => b.textContent?.trim());
    expect(chipLabels.some((l) => l?.startsWith("定时任务"))).toBe(false);
    expect(chipLabels.some((l) => l?.startsWith("收件箱"))).toBe(false);

    act(() => root.unmount());
    await mount("archived");
    expect(titles()).toEqual(["对话 archived-mine"]);
  });

  it("keeps pinned or leader scheduled chats visible in standard All chats", async () => {
    const list = [
      conv("main"),
      conv("pinned-task", { origin: "task", list_bucket: "standard" }),
      conv("hidden-task", { origin: "task", list_bucket: "scheduled" }),
    ];
    hub.fetched = list;
    hub.state = {
      assistant: {
        machine_id: "server",
        main: "main",
        pinned_conversations: [{ conversation_id: "pinned-task", machine_id: "server" }],
        conversations: list,
      },
      sessions: { server: list },
      conn: "connecting",
    };
    await mount();
    expect(titles()).toEqual(["主对话", "对话 pinned-task"]);
  });

  it("hides fallback-identified scheduled task chats on older hubs while keeping continued and explicit user chats visible", async () => {
    const list = [
      conv("main"),
      conv("own-morning", { title: "晨间简报" }),
      conv("run-old", { title: "早报历史" }),
      conv("titled-old", { title: "1101 | 定时 | 每日巡检" }), // i18n-ignore
      conv("continued", { title: "我自己的续聊" }),
      conv("explicit-user", { title: "1102 | 定时 | 每日巡检", origin: "user" }), // i18n-ignore
    ];
    hub.fetched = list;
    hub.tasks = [
      { id: "t-morning", title: "每日巡检", run_session_id: "own-morning" },
      { id: "t-cont", title: "续聊提醒", session_id: "continued", last_session_id: "continued" },
    ];
    hub.runs = [
      { ref_id: "t-morning", session_id: "run-old" },
      { ref_id: "t-cont", session_id: "continued" },
    ];
    hub.state = {
      assistant: { machine_id: "server", main: "main", conversations: list },
      sessions: { server: list },
      conn: "online",
    };
    await mount();
    expect(titles()).toEqual(["主对话", "我自己的续聊", "1102 | 定时 | 每日巡检"]); // i18n-ignore
  });
});
