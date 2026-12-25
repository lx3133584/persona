// @vitest-environment jsdom
// A message sent just before the page is loaded again stays in its chat the whole time: beside the cached page, before
// the hub's first one comes (a computer can take seconds to answer), and until the transcript has its copy. It is there
// once, after what was written before it, and a chat that is loaded again sends nothing twice.
// The real page against a fake hub (sync/fake-hub.ts), as the sync scenarios run it.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Item } from "../../lib/types";
import { FakeSocket, SyncHub, type SyncCase } from "./sync/fake-hub";
import { project } from "./sync/project";

vi.hoisted(() => {
  const g = globalThis as Record<string, unknown>;
  g.matchMedia = (q: string) => ({ matches: /pointer: *fine|hover: *hover|prefers-reduced-motion/.test(q), addEventListener() {}, removeEventListener() {} });
  g.CSS = { escape: (value: string) => value };
  Element.prototype.scrollIntoView = () => {};
  g.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  g.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} takeRecords() { return []; } };
});

vi.mock("../../lib/panel", async (importOriginal) => ({ ...await importOriginal<typeof import("../../lib/panel")>(), usePanel: () => null }));
vi.mock("../assistant/Persona", () => ({ usePersona: () => ({ name: "Persona" }), PersonaAvatar: () => null }));
vi.mock("../assistant/AssistantChat", () => ({
  AssistantFace: () => null,
  CompactionStrip: () => null,
  useAssistantMenu: () => ({ items: [], dialogs: null }),
}));
vi.mock("../assistant/Readiness", () => ({
  useReadinessGate: () => ({ readiness: null, step: null, blocked: undefined, dialog: null, help() {}, confirm() {} }),
  ReadinessCard: () => null,
  ChatOnlyNote: () => null,
  FailureCard: () => null,
}));
vi.mock("../assistant/Tasks", () => ({
  DayLine: () => null,
  FeedLineView: () => null,
  QuickResultCard: () => null,
  RouteChip: () => null,
  AssistantActionBar: () => null,
}));

const store = await import("../../lib/store");
const { setToken } = await import("../../lib/api");
const { clearFeedCache, feedCacheScope, writeFeedCache, writeMemoryPage } = await import("../../lib/feed-cache");
const { resetMessageFeedback } = await import("../../lib/message-send");
const { resetOutboxClaimsForTests, resetRestoredForTests, startOutboxRechecks } = await import("../../lib/outbox");
const { ChatView } = await import("../shell/chat/ChatView");
const { resetStalePullsForTests } = await import("./useTranscript");
const { t } = await import("../../i18n");
const { preloadQueuePanel } = await import("../shell/chat/QueueStrip");
const { loadPages } = await import("../../lib/lazy-page");
await loadPages();
await preloadQueuePanel();
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const MID = "m1", SID = "s1", WORDS = "Is the museum open on Sunday?";
const before: Item[] = [
  { id: "l1#0", seq: 1, role: "user", kind: "text", text: "Plan a weekend trip.", ts: "2026-01-02T03:00:00Z" },
  { id: "l2#0", seq: 2, role: "assistant", kind: "text", text: "Saturday hike, Sunday museum.", ts: "2026-01-02T03:00:10Z" },
];
const copy: Item = { id: "l3#0", seq: 3, role: "user", kind: "text", text: WORDS, ts: "2026-01-02T03:05:01Z", client_msg_id: "m1" };
/** The message as the computer worded it, which nothing ties to what was sent, and its answer. */
const reworded: Item[] = [
  { id: "l3#0", seq: 3, role: "user", kind: "text", text: "Opening hours?", ts: "2026-01-02T03:05:01Z" },
  { id: "l4#0", seq: 4, role: "assistant", kind: "text", text: "It is open.", ts: "2026-01-02T03:05:09Z" },
];
const wroteOn = [{ from: "user", text: "Opening hours?", state: "shown" }, { from: "agent", text: "It is open." }];
const said = [{ from: "user", text: "Plan a weekend trip.", state: "shown" }, { from: "agent", text: "Saturday hike, Sunday museum." }];
const mine = (state: "pending" | "failed" | "shown") => ({ from: "user", text: WORDS, state });

let host: HTMLDivElement, root: Root, hub: SyncHub, stop: (() => void) | undefined;
let main = true;

async function settle(ms = 0) {
  for (let i = 0; i < 4; i++) await act(async () => { await vi.advanceTimersByTimeAsync(i === 0 ? ms : 17); await vi.dynamicImportSettled(); });
}
const shown = () => project(host, []).messages;
/** The messages this browser keeps for a reload. */
const kept = () => Object.keys(localStorage).filter((name) => name.includes("outbox-msg:"));
const posts = () => hub.seen.filter((s) => s.post === "messages");

/** The page: its connection, then the chat. */
async function open(cached?: Item[]) {
  FakeSocket.hub = hub;
  store.connect();
  stop = startOutboxRechecks(); // as App does once signed in
  await settle();
  const scope = feedCacheScope()!;
  if (cached) {
    const page = { machineID: MID, sessionID: SID, items: cached, hasMore: false, history: "h1" };
    if (main) expect(writeFeedCache(scope, page)).toBe(true);
    else writeMemoryPage(scope, page);
  }
  host = document.body.appendChild(document.createElement("div"));
  root = createRoot(host);
  await act(async () => root.render(<ChatView mid={MID} sid={SID} assistant={main} mainCache={main ? { scope } : undefined} />));
  await settle(100);
}

/** The page goes, and with it all that only lived in it; localStorage stays. */
async function leave() {
  await act(async () => root.unmount());
  host.remove();
  stop?.();
  store.disconnect();
  store.reset();
  for (const key of Object.keys(store.getState().outbox)) store.setOutbox(key, []);
  resetOutboxClaimsForTests();
  resetRestoredForTests();
  resetMessageFeedback();
  resetStalePullsForTests();
  hub.socket = null;
  hub.accepting = true;
  hub.seen = hub.seen.filter((s) => s.post); // a new page's first subscription is answered as the first one's
}

/** Loads the page again over the cached chat, with the hub's newest page held until `hub.release("/items")`. */
async function reload(cached: Item[] | null = before) {
  await leave();
  hub.hold("/items");
  hub.seen.push({ ws: "subscribe" }); // the subscription's replay is the same read of the computer: it comes no sooner
  await open(cached ?? undefined);
}
/** The hub's newest page is in. */
const read = async () => {
  act(() => hub.release("/items"));
  await settle();
};

async function send(words = WORDS, id = "m1") {
  hub.expectSend(id, words);
  await act(async () => {
    const box = host.querySelector<HTMLTextAreaElement>("[data-chat-dock] textarea")!;
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!.call(box, words);
    box.dispatchEvent(new Event("input", { bubbles: true }));
    box.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
  });
  await settle();
}
const answer = async (status = 200, body: unknown = { ok: true }, write = "m1") => {
  act(() => hub.reply({ device: "a", write, status, body }));
  await settle();
};
const arrives = async (items: Item[]) => {
  hub.apply({ append: items });
  act(() => hub.push({ type: "items", machine_id: MID, session_id: SID, history: "h1", items }));
  await settle();
};

async function start(state = "idle", lines = before) {
  const c: SyncCase = {
    name: "sent_reload", description: "", chat: { machine_id: MID, session_id: SID, assistant: main }, devices: ["a"],
    start: { hub: { history: "h1", lines, to_seq: lines.length, interactions: [], session: { state }, event_stream: "e1", event_seq: 0 } },
    steps: [], end: {},
  };
  hub = new SyncHub(c, "a");
  vi.stubGlobal("fetch", vi.fn((...call: Parameters<SyncHub["fetch"]>) => hub.fetch(...call)));
  await open();
  expect(shown()).toEqual(lines.length ? said : []);
}

beforeEach(() => {
  history.replaceState(null, "", "/");
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval", "Date", "requestAnimationFrame", "cancelAnimationFrame"] });
  vi.setSystemTime(new Date("2026-01-02T03:05:00Z"));
  vi.stubGlobal("WebSocket", FakeSocket);
  localStorage.clear();
  setToken("tok");
  clearFeedCache();
  main = true;
});

afterEach(async () => {
  // a POST still open would hold back the next test's sends (inSendOrder), which no page after a reload has
  for (const id of ["m1", "m2"]) if (hub.inFlight("messages", id)) await answer(200, { ok: true }, id);
  await leave();
  FakeSocket.hub = null;
  vi.unstubAllGlobals();
  vi.useRealTimers();
  localStorage.clear();
});

describe.each([true, false])("a message sent just before the page loads again (main chat: %s)", (isMain) => {
  beforeEach(() => { main = isMain; });

  it("stays from the cached page until its copy comes, once and in place", async () => {
    await start();
    await send();
    await answer();
    expect(shown()).toEqual([...said, mine("pending")]);
    await reload();
    expect(shown()).toEqual([...said, mine("pending")]); // the hub's page is still on its way
    await read();
    expect(shown()).toEqual([...said, mine("pending")]); // it does not have the copy yet
    await arrives([copy]);
    expect(shown()).toEqual([...said, mine("shown")]);
    expect(posts()).toHaveLength(1);
  });

  it("is the transcript's own line, once, when the hub's page has the copy", async () => {
    await start();
    await send();
    await answer();
    hub.apply({ append: [copy] });
    await reload();
    expect(shown()).toEqual([...said, mine("pending")]);
    await read();
    expect(shown()).toEqual([...said, mine("shown")]);
    expect(kept()).toEqual([]);
  });

  it("stays as sending when the hub had not answered, offers no Retry before the hub can tell, and goes once", async () => {
    await start();
    await send();
    await reload();
    expect(shown()).toEqual([...said, mine("pending")]);
    expect(host.querySelector("[data-outbox] button")?.textContent ?? "").toBe("");
    await read();
    expect(shown().filter((m) => m.text === WORDS)).toHaveLength(1);
    await settle(1000);
    expect(shown()).toEqual([...said, mine("pending")]); // its receipt: still on its way
    await answer();
    await arrives([copy]);
    expect(shown()).toEqual([...said, mine("shown")]);
    expect(posts()).toHaveLength(1);
  });

  it("keeps two messages in the order they were written, the first answered and the second not", async () => {
    const second = { from: "user", text: "And on Monday?", state: "pending" };
    await start();
    await send();
    await answer();
    await send(second.text, "m2");
    expect(shown()).toEqual([...said, mine("pending"), second]);
    await reload();
    expect(shown()).toEqual([...said, mine("pending"), second]);
    await read();
    await settle(1000);
    expect(shown()).toEqual([...said, mine("pending"), second]);
    await arrives([copy]);
    expect(shown()).toEqual([...said, mine("shown"), second]);
    expect(posts()).toHaveLength(2);
  });

  it("stays past its minute while the chat is silent, as on a page that was not loaded again", async () => {
    await start();
    await send();
    await answer();
    await reload();
    await read();
    await settle(90_000); // an Agent that is still starting has written nothing
    expect(shown()).toEqual([...said, mine("pending")]);
    await reload(); // more than a minute after it was sent
    expect(shown()).toEqual([...said, mine("pending")]);
    await read();
    expect(shown()).toEqual([...said, mine("pending")]);
    await arrives([copy]);
    expect(shown()).toEqual([...said, mine("shown")]);
  });

  it("stays when the hub's page takes more than its minute and nothing was cached, while the chat is silent", async () => {
    await start();
    await send();
    await answer();
    await reload(null);
    expect(shown()).toEqual([mine("pending")]);
    await settle(90_000);
    expect(shown()).toEqual([mine("pending")]);
    await read();
    expect(shown()).toEqual([...said, mine("pending")]);
    expect(kept()).toHaveLength(1);
  });

  it("goes after its minute once the chat wrote on, as its copy may be there in other words", async () => {
    await start();
    await send();
    await answer();
    await reload();
    await read();
    await arrives(reworded);
    expect(shown().filter((m) => m.text === WORDS)).toHaveLength(1);
    await settle(90_000);
    expect(shown()).toEqual([...said, ...wroteOn]);
    expect(kept()).toEqual([]);
  });

  it("does not bring one back over a cached page that wrote on, past its minute", async () => {
    await start();
    await send();
    await answer();
    await leave();
    await settle(90_000);
    hub.apply({ append: reworded });
    await reload([...before, ...reworded]);
    expect(shown()).toEqual([...said, ...wroteOn]);
    await read();
    expect(shown()).toEqual([...said, ...wroteOn]);
    expect(kept()).toEqual([]);
  });

  it("leaves a refused one as it was: failed with its Retry once the chat is read, and never sent by itself", async () => {
    await start();
    await send();
    await answer(409, { error: "refused", delivered: "none" });
    expect(shown()).toEqual([...said, mine("failed")]);
    await reload();
    expect(shown()).toEqual(said); // a failure belongs to the history: with the hub's page, as before (#33448)
    await read();
    await settle(5000);
    expect(shown()).toEqual([...said, mine("failed")]);
    expect(posts()).toHaveLength(1);
    expect([...host.querySelectorAll("[data-outbox] button")].map((b) => b.textContent)).toContain(t("chat-outboxbubbles.retry"));
  });

  it("is one queue row, not a bubble as well, while the Agent is busy", async () => {
    await start("working");
    await send();
    await answer(200, { ok: true, queued: true });
    hub.apply({ session: { queued: [WORDS] } });
    await reload();
    expect(shown().filter((m) => m.text === WORDS)).toEqual([mine("pending")]);
    expect(host.querySelectorAll("[data-queue-row]")).toHaveLength(1);
    await read();
    expect(shown().filter((m) => m.text === WORDS)).toEqual([mine("pending")]);
    hub.apply({ session: { queued: [] } });
    act(() => hub.push({ type: "sessions", machine_id: MID, sessions: [hub.truth.row(hub.c.chat)] }));
    await arrives([copy]);
    expect(shown().filter((m) => m.text === WORDS)).toEqual([mine("shown")]);
    expect(posts()).toHaveLength(1);
  });

  it("is one bubble when the hub kept it to send later (its computer went away before it answered)", async () => {
    await start();
    await send();
    const row = hub.truth.row.bind(hub.truth), id = posts()[0].op!;
    hub.truth.row = (chat) => ({ ...row(chat), undelivered: [{ id, text: WORDS, at: "2026-01-02T03:05:00Z", state: "waiting", error: "away" }] });
    const bubbles = () => host.querySelectorAll(`[data-outbox="${id}"], [data-undelivered="${id}"]`);
    await reload();
    expect(bubbles()).toHaveLength(1);
    await read();
    expect(bubbles()).toHaveLength(1);
    await answer(202, { delivered: "later" });
    const answers = hub.fetch;
    hub.fetch = async (input, init) => String(input).includes("/ops/")
      ? new Response(JSON.stringify({ id, kind: "message", target: { path: `/api/v1/sessions/${MID}/${SID}/messages` }, state: "done", delivered: "later" }), { headers: { "Content-Type": "application/json" } })
      : answers(input, init);
    await settle(60_000); // its receipt says so: the row's bubble has it from here on
    expect(bubbles()).toHaveLength(1);
    expect(host.querySelector("[data-outbox]")).toBeNull();
    expect(posts()).toHaveLength(1);
  });

  it("is the hub's bubble when the hub keeps it to send later, and does not come back once deleted there", async () => {
    await start();
    await send();
    const row = hub.truth.row.bind(hub.truth), id = posts()[0].op!;
    let held = [{ id, text: WORDS, at: "2026-01-02T03:05:00Z", state: "waiting", error: "away" }];
    hub.truth.row = (chat) => ({ ...row(chat), undelivered: held });
    const answers = hub.fetch.bind(hub), deleted: string[] = [];
    hub.fetch = async (input, init) => {
      if (init?.method !== "DELETE") return answers(input, init);
      deleted.push(String(input));
      held = [];
      return new Response("{}", { headers: { "Content-Type": "application/json" } });
    };
    await reload(); // neither the send nor the hub's page was answered
    expect(host.querySelectorAll(`[data-undelivered="${id}"]`)).toHaveLength(1);
    expect(host.querySelector("[data-outbox]")).toBeNull();
    const button = [...host.querySelectorAll<HTMLButtonElement>(`[data-undelivered="${id}"] button`)].find((b) => b.textContent === t("chat-outboxbubbles.delete"))!;
    await act(async () => button.click());
    await settle();
    expect(deleted).toHaveLength(1);
    expect(shown()).toEqual(said);
    await read();
    await settle(5000);
    expect(shown()).toEqual(said);
    expect(kept()).toEqual([]);
    await reload();
    await read();
    await settle(5000);
    expect(shown()).toEqual(said);
    expect(posts()).toHaveLength(1);
  });

  describe("once the hub's row, which kept it to send later, lets go of it", () => {
    let id: string, held: object[];
    const bubbles = () => ({ hub: host.querySelectorAll(`[data-undelivered="${id}"]`).length, own: host.querySelectorAll(`[data-outbox="${id}"]`).length });
    const letGo = async () => {
      held = [];
      act(() => hub.push({ type: "sessions", machine_id: MID, sessions: [hub.truth.row(hub.c.chat)] }));
      await settle();
    };
    beforeEach(async () => {
      await start();
      await send();
      const row = hub.truth.row.bind(hub.truth);
      id = posts()[0].op!;
      held = [{ id, text: WORDS, at: "2026-01-02T03:05:00Z", state: "waiting", error: "away" }];
      hub.truth.row = (chat) => ({ ...row(chat), undelivered: held });
    });

    it.each(["read", "not read yet"])("shows from here until its line is in (the chat %s)", async (when) => {
      await reload();
      if (when === "read") await read();
      expect(bubbles()).toEqual({ hub: 1, own: 0 });
      await letGo();
      expect(bubbles()).toEqual({ hub: 0, own: 1 });
      await settle(6000);
      expect(shown()).toEqual([...said, mine("pending")]);
      expect(host.textContent).not.toContain(t("chat-outboxbubbles.retry"));
      if (when !== "read") await read();
      expect(shown()).toEqual([...said, mine("pending")]);
      await arrives([{ ...copy, client_msg_id: id }]);
      expect(shown()).toEqual([...said, mine("shown")]);
      expect(kept()).toEqual([]);
      expect(posts()).toHaveLength(1);
    });

    it("does so on the page that sent it too", async () => {
      await answer(202, { delivered: "later", undelivered: held[0] });
      expect(bubbles()).toEqual({ hub: 1, own: 0 });
      await letGo();
      expect(shown()).toEqual([...said, mine("pending")]);
      await arrives([{ ...copy, client_msg_id: id }]);
      expect(shown()).toEqual([...said, mine("shown")]);
      expect(kept()).toEqual([]);
    });

    it("goes within a minute when it was taken back on another device, a reload in between or not, and is never sent again", async () => {
      await reload();
      await read();
      await letGo();
      await settle(30_000);
      expect(shown()).toEqual([...said, mine("pending")]);
      await reload();
      await read();
      await settle(20_000);
      expect(shown()).toEqual([...said, mine("pending")]);
      await settle(10_000);
      expect(shown()).toEqual(said);
      expect(kept()).toEqual([]);
      await reload();
      await read();
      await settle(5000);
      expect(shown()).toEqual(said);
      expect(posts()).toHaveLength(1);
    });
  });

  it("is not taken for an older line with its words, neither a cached one nor one the hub's page still has", async () => {
    const same: Item = { id: "l3#0", seq: 3, role: "user", kind: "text", text: WORDS, ts: "2026-01-02T03:04:30Z" }; // typed at the computer
    const told = { id: "l4#0", seq: 4, role: "assistant", kind: "text", text: "Yes, until six.", ts: "2026-01-02T03:04:40Z" } as Item;
    const earlier = [...said, mine("shown"), { from: "agent", text: "Yes, until six." }];
    await start();
    await arrives([same, told]);
    await send();
    await answer();
    expect(shown()).toEqual([...earlier, mine("pending")]);
    await reload([...before, same, told]);
    expect(shown()).toEqual([...earlier, mine("pending")]);
    expect(kept()).toHaveLength(1);
    await read();
    expect(shown()).toEqual([...earlier, mine("pending")]);
    await arrives([{ ...copy, id: "l5#0", seq: 5 }]);
    expect(shown()).toEqual([...earlier, mine("shown")]);
    expect(kept()).toEqual([]);
    expect(posts()).toHaveLength(1);
  });

  it.each(["before", "after"])("sent over the cached page, goes for its own copy %s the hub's page, not for an older line with its words", async (when) => {
    const same: Item = { id: "l3#0", seq: 3, role: "user", kind: "text", text: WORDS, ts: "2026-01-02T03:04:30Z" }; // typed at the computer
    await start();
    await arrives([same]);
    await reload([...before, same]);
    await send();
    await answer();
    if (when === "after") await read();
    expect(shown()).toEqual([...said, mine("shown"), mine("pending")]);
    expect(kept()).toHaveLength(1);
    await arrives([{ ...copy, id: "l4#0", seq: 4, client_msg_id: undefined }]); // the hub could not tie it
    expect(shown()).toEqual([...said, mine("shown"), mine("shown")]);
    expect(kept()).toEqual([]);
    if (when === "before") await read();
    expect(shown()).toEqual([...said, mine("shown"), mine("shown")]);
    expect(posts()).toHaveLength(1);
  });

  it("is a cached line already tied to it, once, and stays kept until the hub's page says so", async () => {
    await start();
    await send();
    await answer();
    hub.apply({ append: [copy] });
    await reload([...before, { ...copy, client_msg_id: posts()[0].op }]);
    expect(shown()).toEqual([...said, mine("shown")]);
    expect(kept()).toHaveLength(1);
    await read();
    expect(shown()).toEqual([...said, mine("shown")]);
    expect(kept()).toEqual([]);
  });

  it("goes after its minute when another transcript took the chat's place, though its lines number lower", async () => {
    await start();
    await send();
    await answer();
    await leave();
    const other = before.map((line, i) => ({ ...line, id: `n${i}#0`, seq: i, text: i ? "It is open." : "Opening hours?" }));
    hub.apply({ rewrite: { history: "h2", lines: other, to_seq: 1 } });
    await settle(50_000);
    await reload();
    expect(shown()).toEqual([...said, mine("pending")]);
    await read();
    expect(shown()).toEqual([...wroteOn, mine("pending")]); // less than a minute: its copy may still come
    await settle(20_000);
    expect(shown()).toEqual(wroteOn);
    expect(kept()).toEqual([]);
  });

  it("stays past its minute in a chat that was empty when it was sent and still is (an Agent starting)", async () => {
    await start("idle", []);
    await send();
    await answer();
    await reload([]);
    await read();
    await settle(90_000);
    expect(shown()).toEqual([mine("pending")]);
    await arrives(reworded);
    await settle(20_000);
    expect(shown()).toEqual(wroteOn);
  });

  it("does not come back when it was taken back meanwhile", async () => {
    await start("working");
    await send();
    await answer(200, { ok: true, queued: true });
    const row = hub.truth.row.bind(hub.truth), id = posts()[0].op!;
    hub.truth.row = (chat) => ({ ...row(chat), withdrawn_queued_ids: [id] });
    await reload();
    expect(shown().filter((m) => m.text === WORDS)).toEqual([]);
    await read();
    expect(shown().filter((m) => m.text === WORDS)).toEqual([]);
    expect(posts()).toHaveLength(1);
  });

  it("is only the transcript's line on another device", async () => {
    await start();
    await send();
    await answer();
    hub.apply({ append: [copy] });
    for (const name of kept()) localStorage.removeItem(name); // that browser never had it
    await reload();
    expect(shown()).toEqual(said);
    await read();
    expect(shown()).toEqual([...said, mine("shown")]);
    expect(posts()).toHaveLength(1);
  });
});

it("sends nothing to a chat the hub no longer has", async () => {
  main = false;
  await start();
  await send();
  hub.started = false; // no row for it
  await reload();
  await read();
  await settle(5000);
  expect(host.querySelector("[data-outbox] button")).toBeNull();
  expect(posts()).toHaveLength(1);
});
