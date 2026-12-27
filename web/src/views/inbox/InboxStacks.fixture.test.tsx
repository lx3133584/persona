// @vitest-environment jsdom
// The page's drawing of spec/fixtures/inbox/stacks.json: one row for a chat's open items, its group's number over all of them, and the
// line over an opened item that names each. Which items stack is lib/inbox-stacks-fixture.test.ts; the iPhone replays both in
// apple/PersonaTests/InboxStacksFixtureTests.swift.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import fixture from "../../../../spec/fixtures/inbox/stacks.json";
vi.hoisted(() => {
  window.matchMedia ??= ((query: string) => ({ matches: false, media: query, onchange: null, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, dispatchEvent: () => false })) as typeof window.matchMedia;
});

const hub = vi.hoisted(() => ({ items: [] as InboxItem[] }));
vi.mock("../../lib/api", async (orig) => ({
  ...(await orig<typeof import("../../lib/api")>()),
  api: (path: string) => Promise.resolve(path.startsWith("/inbox?") ? { items: hub.items } : path === "/mail/accounts" ? { accounts: [] } : {}),
}));
vi.mock("../../lib/store", async (orig) => {
  const m = await orig<typeof import("../../lib/store")>();
  return { ...m, useStore: <T,>(sel: (s: ReturnType<typeof m.getState>) => T) => m.useStore((s) => sel({ ...s, loaded: true })) };
});
vi.mock("../../lib/extension-slots", () => ({ useInboxItemPlace: () => undefined }));
vi.mock("../../lib/translate", () => ({ useTranslatePrefs: () => ({ enabled: false }), hubTranslation: () => undefined }));
vi.mock("./LarkThread", () => ({ LarkThread: () => null, chatOfItem: () => ({}) }));

import { reloadInbox, resetInboxForTests, type InboxItem } from "../../lib/inbox";
import { settleRosterDefault } from "../../lib/manager-choice";
import { Inbox } from "./Inbox";

settleRosterDefault();
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;
const flush = async () => {
  for (let i = 0; i < 8; i++) await act(async () => { await Promise.resolve(); });
};
const open = async (items: unknown, id?: string) => {
  hub.items = items as InboxItem[];
  await act(async () => root.render(<Inbox id={id} onToggleSidebar={() => {}} />));
  await act(() => reloadInbox());
  await flush();
};

beforeEach(() => {
  localStorage.clear();
  resetInboxForTests();
  vi.stubGlobal("CSS", { escape: (v: string) => v });
  Element.prototype.scrollIntoView = vi.fn();
  history.pushState(null, "", "/inbox");
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});
afterEach(() => {
  act(() => root.unmount());
  host.remove();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  localStorage.clear();
  history.replaceState(null, "", "/");
});

const rowsIn = (el: Element) => [...el.querySelectorAll("[data-item]")].map((row) => row.getAttribute("data-item"));

it("draws a chat's items as one row that says how many, and names each over the opened one", async () => {
  const c = fixture.cases.find((one) => one.name === "five_from_one_chat_are_one_row")!;
  await open(c.input.items);
  expect(rowsIn(host.querySelector('[data-section="action"]')!)).toEqual(c.expected.sections.action.rows.map((row) => row[0]));
  expect([...host.querySelectorAll("[data-chat-open-count]")].map((el) => el.textContent)).toEqual(["5 条未处理事项"]);
  history.pushState(null, "", "/inbox/a5");
  await open(c.input.items, "a5");
  const named = Object.fromEntries([...host.querySelectorAll<HTMLAnchorElement>("[data-inbox-chat-switcher] a")].map((a) => {
    const parts = [...a.querySelectorAll("[title]:not(time)")].map((el) => el.getAttribute("title"));
    const sender = a.textContent!.includes("·") ? parts.shift()! : null;
    return [a.getAttribute("href")!.replace("/inbox/", ""), { sender, subject: parts[0] ?? null }];
  }));
  expect(named).toEqual(c.expected.labels);
});

it("puts a chat in its newest item's group, whose number covers all of it", async () => {
  const c = fixture.cases.find((one) => one.name === "a_stack_is_in_its_newest_items_group")!;
  vi.useFakeTimers({ toFake: ["Date"], now: Date.parse(c.input.now!) });
  localStorage.setItem("inbox.grouping", c.input.grouping!);
  await open(c.input.items);
  const groups = [...host.querySelectorAll('[data-section="action"] [data-group]')].map((el) => ({
    key: el.getAttribute("data-group")!.split("|").pop(),
    count: Number(el.querySelector("button[aria-expanded] .tabular-nums")!.textContent),
    rows: rowsIn(el),
  }));
  expect(groups).toEqual(c.expected.groups!.map((g) => ({ ...g, rows: g.rows.map((row) => row[0]) })));
});
