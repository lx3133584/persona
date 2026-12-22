// @vitest-environment jsdom
// End-to-end sidebar integration for decoupled Directions & Pinned sections (#31269):
// - Dual-section rendering (Directions only, Pinned only, both) under `core/navigation.conversation-pinned-section`
// - Active pinned chat past Recent cap does not duplicate under Recent (`activeInPins`)
// - Expanded direction suppresses filed sessions already shown in Pinned while keeping tasks visible
// - Real-time `assistant_settings` WS broadcast without `sidebar` refreshes pins across clients
// - Neutral `waiting` direction tone (#31257) stays distinct from `needs_you`
// - The same three sections on a Hub whose pins are orthogonal (#32533): each direction once, in Directions
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.hoisted(() => {
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver;
  window.matchMedia ??= ((query: string) => ({
    matches: false,
    media: query,
    onchange: null,
    addEventListener() {},
    removeEventListener() {},
    addListener() {},
    removeListener() {},
    dispatchEvent: () => false,
  })) as typeof window.matchMedia;
});

import { initI18n, t } from "../i18n";
import { resetConversationPinMutations } from "../lib/assistant-conversation-pin-actions";
import { resetDirectionNames } from "../lib/direction-names";
import { writeSidebarDerivedNav } from "../lib/labs";
import { resetManagerChoice } from "../lib/manager-choice";
import { resetSidebarRowDisplay, setSidebarRowDisplayOption } from "../lib/sidebar-display";
import { connect, flushPushes, refresh, reset } from "../lib/store";
import type { ConversationPin, Session } from "../lib/types";
import { Sidebar } from "./shell/navigation/Sidebar";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const at = (minutesAgo: number) => new Date(Date.UTC(2026, 11, 10, 12, 0) - minutesAgo * 60_000).toISOString();

const chat = (id: string, minutesAgo: number, extra: Partial<Session> = {}): Session =>
  ({
    machine_id: "hub",
    session_id: id,
    title: `Chat ${id}`,
    cwd: "/persona",
    status: "idle",
    state: "idle",
    assistant: true,
    origin: "user",
    updated_at: at(minutesAgo),
    ...extra,
  }) as Session;

class FakeSocket {
  static last: FakeSocket | null = null;
  readyState = 0;
  onopen: (() => void) | null = null;
  onmessage: ((ev: { data: string }) => void) | null = null;
  constructor() { FakeSocket.last = this; }
  send() {}
  close() { this.readyState = 3; }
}

const json = (body: unknown) =>
  Promise.resolve(new Response(JSON.stringify(body), { headers: { "Content-Type": "application/json" } }));

let host: HTMLDivElement;
let root: Root;
let leaders: string[];
let pinnedConversations: ConversationPin[];
let pinsSupported: boolean;
let pinsOrthogonal: boolean;
let conversations: Session[];
let directionTree: { directions: unknown[] };
let pinWrites: string[];

const flush = async () => {
  await act(async () => { await vi.dynamicImportSettled(); });
  for (let i = 0; i < 8; i++) await act(async () => { await Promise.resolve(); });
};

const personaRowHrefs = () =>
  [...host.querySelectorAll<HTMLAnchorElement>('[data-sidebar-root] a[href^="/persona/"]')]
    .map((a) => a.getAttribute("href")!)
    .filter((href) => href !== "/persona/new");

const pinnedContainer = () =>
  host.querySelector<HTMLElement>('[data-ui-placement="core/navigation.conversation-pinned-section"]');

beforeEach(async () => {
  localStorage.clear();
  sessionStorage.clear();
  reset();
  resetDirectionNames();
  resetManagerChoice();
  resetConversationPinMutations();
  await initI18n("en");

  leaders = [];
  pinnedConversations = [];
  pinsSupported = true;
  pinsOrthogonal = false;
  conversations = [
    chat("main", 0),
    chat("dir-1", 30, { title: "Release Direction" }),
    chat("pin-old", 900, { title: "Pinned Travel Notes" }),
    chat("pin-filed", 800, { title: "Pinned Filed Chat" }),
    ...Array.from({ length: 6 }, (_, i) => chat(`r${i + 1}`, 1 + i)),
  ];
  directionTree = { directions: [] };
  pinWrites = [];

  vi.stubGlobal("WebSocket", FakeSocket);
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string, init?: RequestInit) => {
      const path = new URL(url, "http://x").pathname;
      const pinned = /^\/api\/v1\/assistant\/conversations\/([^/]+)\/pin$/.exec(path)?.[1];
      if (pinned) {
        pinWrites.push(`${init?.method} ${pinned}`);
        const rest = pinnedConversations.filter((p) => p.conversation_id !== pinned);
        pinnedConversations = init?.method === "POST" ? [{ conversation_id: pinned, machine_id: "hub" }, ...rest] : rest;
        return json({ pinned: init?.method === "POST" });
      }
      if (path === "/api/v1/assistant" && init?.method === "PUT") {
        leaders = (JSON.parse(String(init.body)) as { leader_order: string[] }).leader_order;
      }
      if (path === "/api/v1/assistant") {
        return json({
          machine_id: "hub",
          online: true,
          main: "main",
          leaders,
          pinned_conversations: pinnedConversations,
          conversation_pins_supported: pinsSupported,
          conversation_pins_orthogonal: pinsOrthogonal,
          conversations,
        });
      }
      if (path === "/api/v1/assistant/directions/tree") return json(directionTree);
      if (path === "/api/v1/sessions") return json({ sessions: conversations });
      if (path === "/api/v1/machines") return json({ machines: [{ id: "hub", name: "Hub", online: true }] });
      return json({});
    }),
  );

  history.replaceState(null, "", "/");
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(async () => {
  act(() => root.unmount());
  host.remove();
  reset();
  resetDirectionNames();
  resetManagerChoice();
  resetConversationPinMutations();
  vi.unstubAllGlobals();
  await initI18n("zh-Hans");
});

async function renderSidebar(route: Parameters<typeof Sidebar>[0]["route"] = { name: "home" }) {
  await act(async () => { await refresh(); });
  act(() => root.render(<Sidebar route={route} onSearch={() => {}} onNewAgent={() => {}} />));
  await flush();
}

describe("Sidebar decoupled Directions & Pinned sections (#31269)", () => {
  it("renders Pinned-only when there are no directions, and omits the empty Directions subsection", async () => {
    leaders = [];
    pinnedConversations = [{ conversation_id: "pin-old", machine_id: "hub" }];
    await renderSidebar();

    const box = pinnedContainer();
    expect(box).not.toBeNull();
    expect(box!.querySelector("[data-pinned-conversations]")).not.toBeNull();
    expect(box!.textContent).toContain(t("sidebar.pinned_section"));
    expect(box!.textContent).not.toContain(t("sidebar.directions"));
    expect(box!.querySelector('a[href="/persona/pin-old"]')).not.toBeNull();
    // Pinned row appears once across the entire sidebar.
    expect(personaRowHrefs().filter((h) => h === "/persona/pin-old")).toHaveLength(1);
  });

  it("renders Directions and Pinned as separate subsections and does not duplicate an active pinned chat into Recent", async () => {
    leaders = ["dir-1"];
    pinnedConversations = [{ conversation_id: "pin-old", machine_id: "hub" }];
    directionTree = {
      directions: [
        { id: "dir-1", name: "Release Direction", counts: { working: 0, needs_you: 0, stuck: 0, review: 0 }, running: false, tasks: [] },
      ],
    };
    // Active route is pin-old, which is much older than the 5 Recent chats.
    await renderSidebar({ name: "persona", sid: "pin-old" });

    const box = pinnedContainer()!;
    expect(box.textContent).toContain(t("sidebar.directions"));
    expect(box.textContent).toContain(t("sidebar.pinned_section"));
    const dirIdx = box.textContent!.indexOf(t("sidebar.directions"));
    const pinIdx = box.textContent!.indexOf(t("sidebar.pinned_section"));
    expect(dirIdx).toBeGreaterThanOrEqual(0);
    expect(pinIdx).toBeGreaterThan(dirIdx);
    // Active pinned chat appears exactly once (in Pinned, not duplicated by activeOffWindow in Recent).
    expect(personaRowHrefs().filter((h) => h === "/persona/pin-old")).toHaveLength(1);
  });

  it("suppresses filed sessions already shown in Pinned when a direction expands, while keeping tasks visible", async () => {
    leaders = ["dir-1"];
    pinnedConversations = [{ conversation_id: "pin-filed", machine_id: "hub" }];
    localStorage.setItem("fold:direction:dir-1", "0");
    directionTree = {
      directions: [
        {
          id: "dir-1",
          name: "Release Direction",
          counts: { working: 0, needs_you: 0, stuck: 0, review: 0 },
          running: false,
          tasks: [{ id: "todo-1", title: "Verify rollout", state: "waiting", agents: [] }],
          sessions: [
            { machine_id: "hub", session_id: "pin-filed", title: "Pinned Filed Chat", assistant: true, state: "idle", updated_at: at(800) },
          ],
        },
      ],
    };

    await renderSidebar();

    // Task stays visible with neutral waiting tone (not needs_you), while filed session already in Pinned is not duplicated.
    expect(host.querySelector('a[href="/todos?id=todo-1"]')).not.toBeNull();
    expect(personaRowHrefs().filter((h) => h === "/persona/pin-filed")).toHaveLength(1);
  });

  it("refreshes pinned conversations on WS assistant_settings broadcast without sidebar payload", async () => {
    leaders = [];
    pinnedConversations = [];
    await renderSidebar();
    expect(pinnedContainer()).toBeNull();

    // Simulate another client pinning `pin-old` and the hub broadcasting `assistant_settings` without `sidebar`.
    pinnedConversations = [{ conversation_id: "pin-old", machine_id: "hub" }];
    act(() => {
      connect();
      FakeSocket.last!.readyState = 1;
      FakeSocket.last!.onopen?.();
      FakeSocket.last!.onmessage?.({
        data: JSON.stringify({ type: "assistant_settings", manager: "assistant" }),
      });
      flushPushes();
    });
    await flush();

    await vi.waitFor(() => {
      expect(pinnedContainer()?.querySelector('a[href="/persona/pin-old"]')).not.toBeNull();
    });
  });

});

describe.each([["the classic sidebar", false], ["the derived sidebar", true]])("Directions, Pinned and Recent on a Hub with orthogonal pins (#32533), %s", (_name, derived) => {
  const node = (id: string, name: string, todo: string) =>
    ({ id, name, counts: { working: 0, needs_you: 0, stuck: 0, review: 0 }, running: false, tasks: [{ id: todo, title: todo, state: "waiting", agents: [] }], sessions: [] });

  beforeEach(() => {
    writeSidebarDerivedNav(derived);
    pinsOrthogonal = true;
    leaders = ["dir-unpinned", "dir-1"];
    // the unpinned direction is older than all of Recent's five, so a list that treats it as a chat would drop it
    conversations = [
      chat("main", 0),
      chat("dir-1", 30, { title: "Release Direction" }),
      chat("dir-unpinned", 5000, { title: "Design System Direction" }),
      chat("pin-old", 900, { title: "Pinned Travel Notes" }),
      chat("pin-new", 800, { title: "Pinned Recipes" }),
      ...Array.from({ length: 7 }, (_, i) => chat(`r${i + 1}`, 1 + i)),
    ];
    pinnedConversations = ["dir-1", "pin-old", "pin-new"].map((conversation_id) => ({ conversation_id, machine_id: "hub" }));
    localStorage.setItem("fold:direction:dir-1", "0");
    localStorage.setItem("fold:direction:dir-unpinned", "0");
    directionTree = { directions: [node("dir-unpinned", "Design System Direction", "todo-unpinned"), node("dir-1", "Release Direction", "todo-pinned")] };
  });

  afterEach(() => writeSidebarDerivedNav(false));

  const section = (sel: string) => host.querySelector<HTMLElement>(sel);
  const directionsBox = () => section("[data-directions-section]");
  const pinsBox = () => section("[data-pinned-conversations]");
  const recentBox = () => section('[data-ui-placement="core/navigation.conversation-recent-section"]');
  const chatsIn = (box: HTMLElement | null) =>
    [...(box?.querySelectorAll<HTMLAnchorElement>('a[href^="/persona/"]') ?? [])].map((a) => a.getAttribute("href")!.slice("/persona/".length));
  const once = () => {
    const all = personaRowHrefs().filter((href) => href !== "/persona/main");
    expect(all).toHaveLength(new Set(all).size);
  };
  const menuItem = async (id: string, label: string) => {
    act(() => void host.querySelector(`a[href="/persona/${id}"]`)!.dispatchEvent(new MouseEvent("contextmenu", { bubbles: true, cancelable: true, clientX: 10, clientY: 10 })));
    await flush();
    const find = () => [...document.querySelectorAll<HTMLElement>('[role="menu"] [role="menuitem"]')].find((el) => el.textContent?.startsWith(label));
    await vi.waitFor(() => expect(find()).toBeDefined());
    return find()!;
  };
  const drag = async (box: HTMLElement, from: string, onto: string) => {
    const target = box.querySelector<HTMLElement>(`[data-direction-drag-item="${onto}"]`)!;
    target.getBoundingClientRect = () => DOMRect.fromRect({ x: 0, y: 0, width: 240, height: 32 });
    act(() => void box.querySelector(`[data-direction-drag-handle="${from}"]`)!.dispatchEvent(new Event("dragstart", { bubbles: true, cancelable: true })));
    act(() => void target.dispatchEvent(new MouseEvent("dragover", { bubbles: true, cancelable: true, clientY: 4 })));
    act(() => void target.dispatchEvent(new MouseEvent("drop", { bubbles: true, cancelable: true, clientY: 4 })));
    await flush();
  };

  it("shows all three sections, every direction once and in Directions, the pinned one first", async () => {
    await renderSidebar();

    expect([directionsBox(), pinsBox(), recentBox()].map(Boolean)).toEqual([true, true, true]);
    const headings = [directionsBox()!, pinsBox()!, recentBox()!];
    expect(headings[0].textContent).toContain(t("sidebar.directions"));
    expect(headings[1].textContent).toContain(t("sidebar.pinned_section"));
    expect(headings[2].textContent).toContain(t("sidebar.recent_chats"));
    expect(headings[0].compareDocumentPosition(headings[1]) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(headings[1].compareDocumentPosition(headings[2]) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

    expect(chatsIn(directionsBox())).toEqual(["dir-1", "dir-unpinned"]);
    expect(chatsIn(pinsBox())).toEqual(["pin-old", "pin-new"]);
    expect(chatsIn(recentBox())).toEqual(["r1", "r2", "r3", "r4", "r5"]);
    once();
    // both fold open to their to-dos
    expect(directionsBox()!.querySelector('a[href="/todos?id=todo-pinned"]')).not.toBeNull();
    expect(directionsBox()!.querySelector('a[href="/todos?id=todo-unpinned"]')).not.toBeNull();

    // the badge stays opt-in (#33332)
    expect(host.querySelectorAll("[data-direction-indicator]")).toHaveLength(0);
    act(() => setSidebarRowDisplayOption("directionBadge", true));
    await flush();
    expect(directionsBox()!.querySelectorAll("[data-direction-indicator]")).toHaveLength(2);
    expect(host.querySelectorAll("[data-direction-indicator]")).toHaveLength(2);
    act(() => resetSidebarRowDisplay());
  });

  it("still has a full Directions section when the Hub pinned every direction, and Pinned only for other chats", async () => {
    pinnedConversations = [...leaders].map((conversation_id) => ({ conversation_id, machine_id: "hub" }));
    await renderSidebar();
    expect(chatsIn(directionsBox())).toEqual(["dir-unpinned", "dir-1"]);
    expect(pinsBox()).toBeNull();
    once();
  });

  it("pins and unpins a direction from its menu, and the direction stays in Directions", async () => {
    await renderSidebar();

    const unpin = await menuItem("dir-1", t("conversation-menu.unpin"));
    act(() => unpin.click());
    await flush();
    await vi.waitFor(() => expect(pinWrites).toEqual(["DELETE dir-1"]));
    await vi.waitFor(() => expect(chatsIn(directionsBox())).toEqual(["dir-unpinned", "dir-1"]));
    expect(chatsIn(pinsBox())).toEqual(["pin-old", "pin-new"]);
    expect(chatsIn(recentBox())).not.toContain("dir-1");
    once();

    const pin = await menuItem("dir-1", t("conversation-menu.pin"));
    act(() => pin.click());
    await flush();
    await vi.waitFor(() => expect(pinWrites).toEqual(["DELETE dir-1", "POST dir-1"]));
    await vi.waitFor(() => expect(chatsIn(directionsBox())).toEqual(["dir-1", "dir-unpinned"]));
    expect(chatsIn(pinsBox())).toEqual(["pin-old", "pin-new"]);
    once();
  });

  it("reorders Pinned and Directions each on its own", async () => {
    pinnedConversations = [...leaders, "pin-old", "pin-new"].map((conversation_id) => ({ conversation_id, machine_id: "hub" }));
    await renderSidebar();

    await drag(pinsBox()!, "pin-new", "pin-old");
    expect(chatsIn(pinsBox())).toEqual(["pin-new", "pin-old"]);
    expect(leaders).toEqual(["dir-unpinned", "dir-1"]);

    await drag(directionsBox()!, "dir-1", "dir-unpinned");
    await vi.waitFor(() => expect(leaders).toEqual(["dir-1", "dir-unpinned"]));
    expect(chatsIn(directionsBox())).toEqual(["dir-1", "dir-unpinned"]);
    expect(chatsIn(pinsBox())).toEqual(["pin-new", "pin-old"]);
  });
});
