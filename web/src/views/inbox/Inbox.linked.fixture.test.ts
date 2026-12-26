// @vitest-environment jsdom
// spec/fixtures/inbox/linked_item.json: the item a link opens, listed or not, the same on the web and the iPhone.
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { beforeEach, describe, expect, it, vi } from "vitest";
vi.hoisted(() => {
  window.matchMedia ??= ((query: string) => ({ matches: false, media: query, onchange: null, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, dispatchEvent: () => false })) as typeof window.matchMedia;
});

interface Ref {
  id: string;
  manager?: string;
}
interface LinkedCase {
  name: string;
  link: Ref;
  list: Ref[];
  history: Ref[];
  hub?: { item?: Ref; status?: number };
  opens: Ref | null;
}

const hub = vi.hoisted(() => ({ answer: undefined as { item?: unknown; status?: number } | undefined, list: [] as unknown[], done: [] as unknown[], asked: [] as { path: string; manager?: string }[] }));
vi.mock("../../lib/api", async (orig) => ({
  ...(await orig<typeof import("../../lib/api")>()),
  api: (path: string, init?: { headers?: Record<string, string> }) => {
    if (path.startsWith("/inbox?")) return Promise.resolve({ items: hub.list });
    if (path.startsWith("/inbox/done")) return Promise.resolve({ items: hub.done });
    hub.asked.push({ path, manager: init?.headers?.["X-Persona-Manager"] });
    return hub.answer?.item ? Promise.resolve(hub.answer.item) : Promise.reject(new Error(`status ${hub.answer?.status}`));
  },
}));

import { getInbox, loadOlderDone, loadRoutedItem, reloadInbox, resetInboxForTests, type InboxItem } from "../../lib/inbox";
import { routedItem } from "./Inbox";

const fixture = JSON.parse(readFileSync(resolve(process.cwd(), "../spec/fixtures/inbox/linked_item.json"), "utf8")) as { operation: string; cases: LinkedCase[] };
const item = (ref: Ref, done: boolean): InboxItem => ({
  ...ref, source: "lark", kind: "dm", account: "feishu", account_name: "Lark", title: ref.id, preview: "text", count: 1, updated_at: "2026-11-01T09:00:00Z", tier: "action",
  ...(done && { done_at: "2026-11-01T10:00:00Z" }),
});

describe("spec/fixtures/inbox/linked_item.json", () => {
  beforeEach(() => {
    resetInboxForTests();
    hub.asked = [];
  });

  it("is the inbox_linked_item operation", () => expect(fixture.operation).toBe("inbox_linked_item"));

  for (const c of fixture.cases) {
    it(c.name, async () => {
      hub.list = c.list.map((x) => item(x, false));
      hub.done = c.history.map((x) => item(x, true));
      hub.answer = c.hub && { ...c.hub, item: c.hub.item && item(c.hub.item, true) };
      await reloadInbox();
      if (c.history.length) await loadOlderDone([undefined]);
      const { id, manager } = c.link;
      const held = () => routedItem(getInbox().items, id, manager) ?? routedItem(getInbox().history, id, manager);
      if (!held()) await loadRoutedItem(id, manager);
      expect(hub.asked).toEqual(c.hub ? [{ path: `/inbox/${id}`, manager }] : []);
      const opened = held();
      expect(opened ? { id: opened.id, ...(opened.manager && { manager: opened.manager }) } : null).toEqual(c.opens);
    });
  }
});
