// @vitest-environment jsdom
// A large batch commits in a transition. Until it lands, React runs every later items update again on each render of the
// chat. An update that built another array each time made the chat look changed on every render, so one effect setting
// state was enough to draw it forever (React #185).
import { act, useLayoutEffect, useState } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { ItemsEvent, listenSession } from "../../lib/store";
import type { Item, ItemsPage } from "../../lib/types";

type Listener = Parameters<typeof listenSession>[2];
let listener: Listener | undefined;
const row = (seq: number, role: "user" | "assistant" = "assistant") =>
  ({ id: `i${seq}`, seq, role, kind: "text", text: `row ${seq}`, ts: "2026-11-06T00:00:00Z" }) as Item;

vi.mock("../../lib/api", async (orig) => ({
  ...(await orig<typeof import("../../lib/api")>()),
  api: vi.fn(async (): Promise<ItemsPage> => ({ items: [row(100)], to_seq: 100 })),
}));
vi.mock("../../lib/store", async (orig) => ({
  ...(await orig<typeof import("../../lib/store")>()),
  send: vi.fn(),
  listenSession: (_mid: string, _sid: string, l: Listener) => {
    listener = l;
    return () => (listener = undefined);
  },
}));

const { useTranscript } = await import("./useTranscript");
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const KICKS = 6;
let drawn: Item[][] = [];
let kicks = 0;
// Any reader of the items that sets state from a layout effect, stopped well before React's own limit.
function Probe() {
  const { items } = useTranscript("m1", "s1", {});
  const [, setTick] = useState(0);
  useLayoutEffect(() => {
    drawn.push(items);
    if (kicks < KICKS) setTick(++kicks);
  }, [items]);
  return null;
}

let root: Root;
beforeEach(async () => {
  vi.useFakeTimers();
  root = createRoot(document.createElement("div"));
  kicks = KICKS;
  act(() => root.render(<Probe />));
  await act(async () => {});
  expect(drawn.at(-1)?.map((i) => i.seq)).toEqual([100]);
});
afterEach(() => {
  act(() => root.unmount());
  vi.useRealTimers();
});

it("keeps one array for a push that waits on a large batch still being drawn", () => {
  const large = Array.from({ length: 120 }, (_, n) => row(101 + n));
  drawn = [];
  kicks = 0;
  act(() => {
    listener!.items!({ from_seq: 100, to_seq: 220, items: large } as ItemsEvent);
    listener!.items!({ from_seq: 220, to_seq: 221, items: [row(221, "user")] } as ItemsEvent);
  });
  // The push alone, then both: two lists, however often the chat was drawn in between.
  expect(drawn.map((items) => items.length)).toEqual([2, 122]);
  expect(drawn.at(-1)!.at(-1)!.seq).toBe(221);
});
