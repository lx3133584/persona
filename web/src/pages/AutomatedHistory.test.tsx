// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Session } from "../lib/types";

const hub = vi.hoisted(() => ({
  fetched: [] as unknown[],
  state: { assistant: null as unknown, sessions: {} as Record<string, unknown[]>, features: ["assistant_search"] as string[] },
  searchedUrls: [] as string[],
  searchAnswer: { results: [] as unknown[], partial: false },
}));

vi.mock("../lib/api", async (original) => {
  const real = await original<typeof import("../lib/api")>();
  return {
    ...real,
    api: vi.fn(async (path: string) => {
      if (path === "/assistant?archived=1") return { conversations: hub.fetched };
      if (path.startsWith("/assistant/search?")) {
        hub.searchedUrls.push(path);
        return hub.searchAnswer;
      }
      throw new real.ApiError(404, "not found", {});
    }),
  };
});

vi.mock("../lib/store", async (original) => {
  const real = await original<typeof import("../lib/store")>();
  return {
    ...real,
    refreshAssistant: async () => {},
    useStore: <T,>(select: (s: ReturnType<typeof real.getState>) => T): T =>
      select({ ...real.getState(), ...hub.state } as ReturnType<typeof real.getState>),
  };
});

vi.mock("../ui/atoms", async (original) => ({ ...(await original<typeof import("../ui/atoms")>()), toast: vi.fn() }));
import { AutomatedHistory } from "./AutomatedHistory";

vi.hoisted(() => {
  const g = globalThis as Record<string, unknown>;
  g.IS_REACT_ACT_ENVIRONMENT = true;
  g.matchMedia = (q: string) => ({ matches: q.includes("min-width"), addEventListener() {}, removeEventListener() {} });
});

const conv = (sid: string, p: Partial<Session> = {}): Session => ({
  machine_id: "server",
  session_id: sid,
  title: `对话 ${sid}`,
  cwd: "/home/me/.persona/assistant",
  status: "idle",
  assistant: true,
  updated_at: "2026-11-01T09:00:00Z",
  ...p,
} as Session);

let host: HTMLDivElement;
let root: Root;

const flush = async () => {
  for (let i = 0; i < 8; i++) await act(async () => { await Promise.resolve(); });
};

const mount = async (bucket?: "scheduled" | "inbox") => {
  root = createRoot(host);
  act(() => root.render(<AutomatedHistory bucket={bucket} onToggleSidebar={() => {}} />));
  await flush();
};

const titles = () => [...host.querySelectorAll("a")].map((a) => a.getAttribute("title"));

beforeEach(() => {
  hub.searchedUrls = [];
  hub.searchAnswer = { results: [], partial: false };
  const list = [
    conv("main", { origin: "user" }),
    conv("standard-1", { origin: "user", title: "普通对话" }),
    conv("bg", { origin: "task", list_bucket: "scheduled", title: "后台督办", updated_at: "2026-11-01T12:00:00Z" }),
    conv("sched-active", { origin: "task", list_bucket: "scheduled", title: "每日简报", updated_at: "2026-11-01T11:00:00Z" }),
    conv("sched-archived", { origin: "task", list_bucket: "scheduled", title: "旧定时任务", archived: true, updated_at: "2026-11-01T10:00:00Z" }),
    // Server projects OriginInbox with archived: true for older clients; Inbox tab must still display it.
    conv("inbox-1", { origin: "inbox", list_bucket: "inbox", title: "收件箱处理", archived: true, updated_at: "2026-11-01T09:30:00Z" }),
  ];
  hub.fetched = list;
  hub.state = {
    assistant: { machine_id: "server", main: "main", background_supervisor: "bg", conversations: list.filter((c) => !c.archived) },
    sessions: { server: [] },
    features: ["assistant_search"],
  };
  host = document.createElement("div");
  document.body.append(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
});

describe("AutomatedHistory (/history/automated)", () => {
  it("lists active scheduled and inbox conversations in All while excluding standard conversations", async () => {
    await mount();
    expect(titles()).toEqual(["后台督办", "每日简报", "收件箱处理"]);
    expect(host.textContent).not.toContain("普通对话");
    expect(host.querySelector('[data-testid="built-in"]')?.textContent).toBe("内置");
  });

  it("supports Scheduled Active and Archived switching", async () => {
    await mount("scheduled");
    expect(titles()).toEqual(["后台督办", "每日简报"]);
    const archivedBtn = [...host.querySelectorAll("button")].find((b) => b.textContent?.includes("已归档"))!;
    await act(async () => archivedBtn.click());
    expect(titles()).toEqual(["旧定时任务"]);
  });

  it("keeps All tab showing active scheduled and inbox after viewing Scheduled Archived", async () => {
    await mount("scheduled");
    const archivedBtn = [...host.querySelectorAll("button")].find((b) => b.textContent?.includes("已归档"))!;
    await act(async () => archivedBtn.click());
    expect(titles()).toEqual(["旧定时任务"]);
    // Simulate navigating back to the All tab while keeping the mounted AutomatedHistory instance.
    act(() => root.render(<AutomatedHistory bucket={undefined} onToggleSidebar={() => {}} />));
    await flush();
    expect(titles()).toEqual(["后台督办", "每日简报", "收件箱处理"]);
  });

  it("shows inbox conversations directly on Inbox tab despite legacy archived projection", async () => {
    await mount("inbox");
    expect(titles()).toEqual(["收件箱处理"]);
  });

  it("runs dedicated search with include_automated=1 and excludes standard remote hits", async () => {
    hub.searchAnswer = {
      results: [
        { session_id: "standard-1", machine_id: "server", title: "普通对话", origin: "user", hits: [{ item_id: "i0#0", seq: 1, role: "user", snippet: "Needle normal", ranges: [[0, 6]] }] },
        { session_id: "sched-archived", machine_id: "server", title: "旧定时任务", origin: "task", list_bucket: "scheduled", archived: true, hits: [{ item_id: "i1#0", seq: 1, role: "assistant", snippet: "Needle sched", ranges: [[0, 6]] }] },
      ],
      partial: false,
    };
    await mount();
    const input = host.querySelector("input") as HTMLInputElement;
    const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
    await act(async () => {
      set.call(input, "Needle");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await act(async () => { await new Promise((ok) => setTimeout(ok, 260)); });
    await flush();
    expect(hub.searchedUrls.some((u) => u.includes("include_automated=1"))).toBe(true);
    expect(titles()).toEqual(["旧定时任务"]);
    expect(host.querySelector("mark")?.textContent).toBe("Needle");
  });
});
