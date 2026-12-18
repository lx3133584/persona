// @vitest-environment jsdom
// Stored Health conversations stay read-only even without the tracks API.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const hub = vi.hoisted(() => ({
  calls: [] as { path: string; method: string }[],
  composer: 0,
  chatReadOnly: undefined as boolean | undefined,
  chatAt: undefined as string | undefined,
}));

vi.hoisted(() => {
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver;
  window.matchMedia ??= ((query: string) => ({ matches: false, media: query, onchange: null, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, dispatchEvent: () => false })) as typeof window.matchMedia;
});

vi.mock("../../lib/api", async (orig) => {
  const real = await orig<typeof import("../../lib/api")>();
  return {
    ...real,
    api: (path: string, init?: { method?: string }) => {
      const method = init?.method ?? "GET";
      hub.calls.push({ path, method });
      if (path === "/assistant?space=health") return Promise.resolve({ machine_id: "mac", conversations: [{ machine_id: "mac", session_id: "c1", title: "Sleep review", space: "health", updated_at: "2026-11-20T08:00:00Z" }] });
      return Promise.resolve({});
    },
  };
});
vi.mock("../shell/chat/ChatView", () => ({ ChatView: ({ readOnly, headerActions, landAt }: { readOnly?: boolean; headerActions?: React.ReactNode; landAt?: string }) => {
  hub.chatReadOnly = readOnly;
  hub.chatAt = landAt;
  return <><div data-testid="archive-chat" data-readonly={readOnly}>Stored transcript</div>{headerActions}</>;
} }));
vi.mock("../chat/ReadOnlyChatView", () => ({ ReadOnlyChatView: ({ headerActions, landAt }: { headerActions?: React.ReactNode; landAt?: string }) => {
  hub.chatReadOnly = true;
  hub.chatAt = landAt;
  return <><div data-testid="archive-chat" data-readonly>Stored transcript</div>{headerActions}</>;
} }));
vi.mock("../shell/chat/Composer", () => ({ Composer: () => {
  hub.composer++;
  return <div data-testid="composer" />;
} }));

import { resetTracksForTest } from "../../lib/tracks";
import { Space } from "./Space";
import { t } from "../../i18n";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;
const flush = async () => {
  for (let i = 0; i < 10; i++) await act(async () => { await Promise.resolve(); });
};

beforeEach(() => {
  hub.calls.length = 0;
  hub.composer = 0;
  hub.chatReadOnly = undefined;
  hub.chatAt = undefined;
  resetTracksForTest();
  localStorage.clear();
  history.replaceState(null, "", "/");
  host = document.body.appendChild(document.createElement("div"));
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  document.body.innerHTML = "";
  resetTracksForTest();
});

describe("Health's default-panel archive", () => {
  it("keeps the retired space home closed without fetching reports or memory", async () => {
    act(() => root.render(<Space slug="health" fresh onToggleSidebar={() => {}} />));
    await flush();
    expect(hub.composer).toBe(0);
    expect(hub.calls.some(({ path }) => path.includes("/health/") || path.includes("space=health"))).toBe(false);
  });

  it("opens a stored conversation in read-only mode and keeps history navigation but not New or category writes", async () => {
    act(() => root.render(<Space slug="health" sid="c1" at="item-1" onToggleSidebar={() => {}} />));
    await flush();
    expect(hub.chatReadOnly).toBe(true);
    expect(hub.chatAt).toBe("item-1");
    expect(host.querySelector('[data-testid="archive-chat"]')?.textContent).toBe("Stored transcript");
    expect(host.querySelector(`button[aria-label="${t("spaces.history")}"]`)).not.toBeNull();
    expect(host.querySelector(`button[aria-label="${t("spaces.new_chat")}"]`)).toBeNull();
    expect(hub.calls.filter((c) => c.method !== "GET")).toEqual([]);
  });

});
