// @vitest-environment jsdom
// Supervision rounds arriving while a large catch-up page was still being drawn took the whole conversation down with
// React #185. Real transcript, synthetic hub.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { Item } from "../../lib/types";
import { FakeSocket, SyncHub } from "./sync/fake-hub";

const draws = vi.hoisted(() => {
  const g = globalThis as Record<string, unknown>;
  g.matchMedia = (q: string) => ({ matches: /pointer: *fine|hover: *hover/.test(q), addEventListener() {}, removeEventListener() {} });
  g.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  g.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} takeRecords() { return []; } };
  return { chat: 0 };
});
vi.mock("../../lib/team", async (orig) => ({
  ...await orig<typeof import("../../lib/team")>(),
  useTeamReveal: () => { draws.chat++; }, // called once each time the chat is drawn
}));

const store = await import("../../lib/store");
const { setToken } = await import("../../lib/api");
const { ChatView } = await import("../shell/chat/ChatView");
const { resetStalePullsForTests } = await import("./useTranscript");
const { loadPages } = await import("../../lib/lazy-page");
await loadPages();
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const chat = { machine_id: "m1", session_id: "s1" };
const at = (seq: number) => new Date(Date.parse("2026-01-02T03:00:00Z") + seq * 1000).toISOString();
const text = (seq: number, role: "user" | "assistant", words: string): Item =>
  ({ id: `${role[0]}${seq}#0`, seq, role, kind: "text", text: words, ts: at(seq) });
// i18n-ignore: fixed injected protocol markers.
const round = (seq: number): Item[] => [
  text(seq, "user", `📋 督办：你派出去的任务有 1 个要你处理\n<persona-supervision level="triage" />\n这是 Persona 的督办消息\nCheck ${seq}.`),
  text(seq + 1, "assistant", `Checked round ${seq}.`),
];
const talk = (from: number, count: number) => Array.from({ length: count }, (_, n) =>
  text(from + n, n % 2 ? "assistant" : "user", `Line ${from + n}`));

let host: HTMLDivElement;
let root: Root;
let hub: SyncHub;
let catchUp: (() => Response) | undefined;
let pulls = 0;

const settle = async (ms = 0) => {
  for (let i = 0; i < 4; i++) await act(async () => { await vi.advanceTimersByTimeAsync(i === 0 ? ms : 30); });
};
const push = (items: Item[], extra: Record<string, unknown> = {}) => hub.push({
  type: "items", ...chat, history: "h1", items, from_seq: items[0].seq - 1, to_seq: items.at(-1)!.seq, ...extra,
});

beforeEach(async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval", "Date", "requestAnimationFrame", "cancelAnimationFrame"] });
  vi.setSystemTime(new Date("2026-01-02T03:20:00Z"));
  vi.stubGlobal("WebSocket", FakeSocket);
  localStorage.clear();
  setToken("tok");
  catchUp = undefined;
  pulls = 0;
  const lines = talk(1, 4);
  hub = new SyncHub({
    name: "render_loop", description: "", chat: { ...chat, assistant: true }, devices: ["a"], steps: [], end: {},
    start: { hub: { history: "h1", lines, to_seq: 4, interactions: [], event_stream: "e1", event_seq: 0,
      session: { state: "idle" } } },
  }, "a");
  FakeSocket.hub = hub;
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input instanceof Request ? input.url : input);
    if (catchUp && url.includes("after_seq=")) { pulls++; return catchUp(); }
    return hub.fetch(input, init);
  });
  store.connect();
  await settle();
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
  await act(async () => root.render(<ChatView {...{ mid: chat.machine_id, sid: chat.session_id }} assistant />));
  await settle(100);
  await act(async () => { await vi.dynamicImportSettled(); });
  expect(host.textContent).toContain("Line 4");
});

afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
  store.disconnect();
  store.reset();
  resetStalePullsForTests();
  FakeSocket.hub = null;
  vi.unstubAllGlobals();
  vi.useRealTimers();
  localStorage.clear();
});

it("draws a supervision round that arrives while a large batch is still being drawn", async () => {
  await act(async () => {
    push(talk(5, 120));
    push(round(125));
  });
  await settle(100);
  expect(host.textContent).toContain("Line 124");
  expect(host.querySelector("[data-chat-scroll]")).not.toBeNull();
});

it("survives failed catch-up reads, and the large page that follows them", async () => {
  catchUp = () => new Response('{"error":"bad gateway"}', { status: 502 });
  // 5-129 never came as pushes: each push after them shows the gap, and the read for it fails.
  await act(async () => push(round(130)));
  await settle(1600);
  await act(async () => push(round(132)));
  await settle(1600);
  expect(pulls).toBeGreaterThan(0);
  expect(host.querySelector("[data-chat-scroll]")).not.toBeNull();

  catchUp = () => Response.json({ items: [...talk(5, 125), ...round(130), ...round(132)], history: "h1", to_seq: 133 });
  const failed = pulls;
  for (let seq = 134; pulls === failed && seq < 160; seq += 2) {
    await act(async () => {
      push(round(seq), { from_seq: seq });
      await vi.advanceTimersByTimeAsync(10_000);
      push(round(seq + 100), { from_seq: seq + 1 });
    });
  }
  expect(pulls).toBeGreaterThan(failed);
  await settle(100);
  expect(host.querySelector("[data-chat-scroll]")).not.toBeNull();
  expect(host.querySelector("[data-chat-scroll]")!.textContent).toContain("Line 10");
});

it("draws the chat once for a push that leaves the Hide pill as it was", async () => {
  await act(async () => push([text(5, "assistant", "Warm up")]));
  await settle(100);
  draws.chat = 0;
  await act(async () => push([text(6, "assistant", "One more line")]));
  await settle(100);
  expect(host.textContent).toContain("One more line");
  expect(draws.chat).toBe(1);
});
