// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import mainNumber from "../../../../spec/fixtures/entries/tray/main_number.json";
import number from "../../../../spec/fixtures/entries/tray/number.json";
import { loadFeed } from "../../lib/feed";
import { loadPages } from "../../lib/lazy-page";
import { setRoster } from "../../lib/managers";
import { getState, refresh, refreshTodos, reset } from "../../lib/store";
import type { Interaction } from "../../lib/types";
import { AssistantActionBar } from "./Tasks";
import { loadLocalTray } from "./use-drawn-tray";

// spec/fixtures/entries/tray/number.json, which iOS replays too (RunningTrayNumberTests): the In progress number over the
// composer is the hub's while trays arrive with the feed and as pushes, across a dropped connection, a restarted hub,
// answers and pushes that arrive late, and a hub without trays. tray/main_number.json is the same for the main
// conversation's Needs you, the number iOS's sidebar writes on Main Chat as well. Everything runs for real but fetch: the
// feed store, its hello and assistant_tray handlers, the entry and the open tray's header.

const handlers = vi.hoisted(() => new Map<string, Array<(event: Record<string, unknown>) => void>>());
vi.mock("../../lib/store", async (original) => {
  const actual = await original<typeof import("../../lib/store")>();
  return {
    ...actual,
    onHubEvent: (type: Parameters<typeof actual.onHubEvent>[0], handler: Parameters<typeof actual.onHubEvent>[1]) => {
      handlers.set(type, [...(handlers.get(type) ?? []), handler as (event: Record<string, unknown>) => void]);
      return actual.onHubEvent(type, handler);
    },
  };
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
type Step = { feed?: unknown; push?: unknown; offline?: boolean; reconnect?: unknown; race?: { push: unknown; answer: unknown }; hub?: unknown; fails?: number; resumed?: boolean; number: number | null };
type Case = { name: string; todos: unknown[]; sessions: unknown[]; interactions?: unknown[]; steps: Step[] };
const files = [
  { file: "number.json", fixture: number, entryId: "running", main: undefined },
  { file: "main_number.json", fixture: mainNumber, entryId: "needs", main: mainNumber.conversation },
];

let host: HTMLDivElement;
let root: Root;
let current: Case;
let feedPath: string; // the case's own conversation: a hello has the others kept in the feed store read too
let tray: unknown;
let fails = 0; // how many of the next feed reads the hub cannot answer
let asked = 0;
let held: { answer: unknown; asked: () => void; sent: Promise<void> } | undefined; // the next feed answer, kept back

beforeAll(async () => { await loadPages(); await loadLocalTray(); }, 60_000);
beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.setSystemTime(new Date(number.now));
  vi.stubGlobal("fetch", vi.fn(async (url: string) => {
    const path = String(url);
    let answer = tray;
    const mine = path.includes(feedPath);
    if (mine) asked++;
    if (mine && held) {
      const { asked: out, sent } = held;
      answer = held.answer;
      held = undefined;
      out();
      await sent;
    } else if (mine && fails > 0) {
      fails--;
      return new Response("", { status: 503 });
    }
    const body = path.includes("/feed") ? { items: [], watermark: number.now, ...(answer ? { tray: answer } : {}) }
      : path.includes("/todos") ? { todos: current.todos }
      : path.includes("/sessions") ? { sessions: current.sessions }
      : path.includes("/interactions") ? { interactions: current.interactions ?? [] } : {};
    return new Response(JSON.stringify(body), { headers: { "Content-Type": "application/json" } });
  }));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});
afterEach(() => {
  act(() => root.unmount());
  host.remove();
  reset();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

const send = (type: string, event: object) => act(async () => handlers.get(type)!.forEach((h) => h({ type, ...event })));

/** Reads of the feed the client starts by itself end some tasks later; each asks the hub, so none is left once it stays quiet. */
const settled = () => act(async () => {
  for (let before = -1; before !== asked;) {
    before = asked;
    for (let i = 0; i < 20; i++) await new Promise((done) => setTimeout(done));
  }
});

for (const { file, fixture, entryId, main } of files) describe(`spec/fixtures/entries/tray/${file}`, () => {
  // the whole feed, as an older manager answers it, and its tail
  for (const feedTail of [false, true]) for (const [index, c] of (fixture.cases as Case[]).entries()) {
    it(`${c.name}${feedTail ? " (feed tail)" : ""}`, async () => {
      // a conversation of its own per case: the feed store keeps each one's tray
      const conversation = `${fixture.conversation}-${feedTail ? "tail" : "whole"}-${index}`;
      current = JSON.parse(JSON.stringify(c).replaceAll(`"${fixture.conversation}"`, `"${conversation}"`)) as Case;
      feedPath = `/${conversation}/feed`;
      tray = undefined;
      fails = 0;
      setRoster({ default: "assistant", managers: [{ id: "assistant", name: "Assistant", online: true, feed_tail: feedTail }] });
      await act(async () => { await refresh(); await refreshTodos(); });
      // the chat hands the bar the conversation's own cards
      const ownAsks = ((current.interactions ?? []) as Interaction[]).filter((ix) => ix.session_id === conversation);
      if (main) Object.assign(getState(), { assistant: { main: conversation } });
      act(() => root.render(<AssistantActionBar conversation={conversation} ownAsks={ownAsks} />));
      const push = (pushed: unknown) => send("assistant_tray", { conversation, tray: pushed });
      for (const [i, step] of current.steps.entries()) {
        fails = step.fails ?? 0;
        const before = asked;
        if ("feed" in step) {
          tray = step.feed;
          await act(async () => loadFeed(conversation));
        } else if (step.push) {
          tray = "hub" in step ? step.hub : step.push; // what a read after it gets
          await push(step.push);
        } else if ("reconnect" in step) {
          // nobody asks for the feed here: the hello of a connection that missed events does
          tray = step.reconnect;
          await send("hello", { resumed: step.resumed ?? false });
        } else if (step.race) {
          tray = step.hub;
          let answer = () => {};
          const sent = new Promise<void>((done) => { answer = done; });
          const out = new Promise<void>((done) => { held = { answer: step.race!.answer, asked: done, sent }; });
          const read = loadFeed(conversation);
          await out;
          await push(step.race.push);
          await act(async () => { answer(); await read; });
        }
        await settled();
        // a hub that stays away is asked a few times more, not for ever
        if (step.fails) expect(asked - before, `step ${i + 1}: reads`).toBeGreaterThan(1);
        expect(asked - before, `step ${i + 1}: reads`).toBeLessThan(10);
        const entry = host.querySelector<HTMLElement>(`[data-tray-entry="${entryId}"]`)!;
        const digits = step.number ? String(step.number) : null;
        expect(entry.querySelector("[data-tray-entry-count]")?.textContent ?? null, `step ${i + 1}: the entry`).toBe(digits);
        await act(async () => entry.click());
        await vi.waitFor(() => expect(host.querySelector("[data-tray-header]")).not.toBeNull());
        expect(host.querySelector("[data-tray-count]")?.textContent ?? null, `step ${i + 1}: the open tray's header`).toBe(digits && ` · ${digits}`);
        await act(async () => entry.click());
      }
    });
  }
});
