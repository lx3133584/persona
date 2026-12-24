import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { getFeedState, loadFeed, setFeedClearFloor } from "./feed";
import { noteConversation } from "./manager-choice";
import { resetRoster, setRoster } from "./managers";
import { getState, reset } from "./store";
import { readTrayContents, subscribeTrayContents, trayContentFailed } from "./tray-contents";

const live = vi.hoisted(() => ({ link: 1 })); // the connection this page has
vi.mock("./store", async (original) => ({ ...await original<typeof import("./store")>(), liveConnection: () => live.link }));

const at = "2026-12-05T10:00:00Z";
let reads: string[] = [];
let answer: (url: URL) => unknown;

beforeEach(() => {
  reset();
  reads = [];
  live.link = 1;
  answer = () => ({});
  vi.useFakeTimers({ now: Date.parse(at), toFake: ["Date"] });
  vi.stubGlobal("localStorage", { getItem: () => "test-token", setItem: () => {}, removeItem: () => {} });
  vi.stubGlobal("fetch", vi.fn(async (path: string) => {
    const url = new URL(path, "http://hub.example");
    reads.push(url.pathname.replace("/api/v1", "") + url.search);
    try {
      return new Response(JSON.stringify(answer(url)), { status: 200, headers: { "Content-Type": "application/json" } });
    } catch (error) {
      const { status, body = {} } = error as { status: number; body?: unknown };
      return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
    }
  }));
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  reset();
  resetRoster();
});

const done = (conversation: string, key: string) => vi.waitFor(() => expect(trayContentFailed(conversation, key)).toBe(true));

it("reads an old message card and plan from the feed's pending lane, page by page, and joins them to the timeline", async () => {
  const draft = { id: "f-reply", conversation: "c-lane", at: "2026-10-01T10:00:00Z", kind: "message", ref: "item-1" };
  answer = (url) => url.searchParams.has("pending_cursor")
    ? { items: [], pending_items: [draft], watermark: at }
    : { items: [{ ...draft, id: "f-new", kind: "notice", at }], pending_items: [], pending_cursor: "next", watermark: at,
      plans: { trip: { id: "trip", conversation: "c-lane", state: "open", tasks: [] } } };
  readTrayContents("c-lane", ["message:f-reply", "plan:trip"]);
  await done("c-lane", "message:f-reply");
  expect(reads).toEqual(["/assistant/conversations/c-lane/feed?tail=1&plans=ref", "/assistant/conversations/c-lane/feed?pending_cursor=next&plans=ref"]);
  expect(getFeedState().feeds["c-lane"]?.map((item) => item.id)).toEqual(["f-reply"]);
  expect(getFeedState().plans.trip?.state).toBe("open");
});

it("reads the pending cards once for every row that lacks one, and leaves the feed alone", async () => {
  answer = () => ({ interactions: [{ id: "card-1", kind: "question", machine_id: "m", session_id: "s", created_at: at }] });
  readTrayContents("c-cards", ["card:card-1", "agent:m/s", "task:garden"]);
  await done("c-cards", "card:card-1");
  expect(reads).toEqual(["/interactions"]);
  expect(getState().interactions.map((card) => card.id)).toEqual(["card-1"]);
});

const card = (id: string) => ({ id, kind: "question", machine_id: "m", session_id: "s", created_at: at });
const fails = (status: number) => () => { throw Object.assign(new Error("refused"), { status }); };

it("finds the newest message card where the hub puts it, in the timeline's one item", async () => {
  const latest = { id: "f-latest", conversation: "c-latest", at, kind: "message", ref: "item-9" };
  setRoster({ managers: [{ id: "tail", name: "Tail", online: true, feed_tail: true }], default: "tail" });
  noteConversation("c-latest", "tail");
  answer = () => ({ items: [], watermark: "2026-12-01T00:00:00Z", older_cursor: "" });
  await loadFeed("c-latest");
  answer = () => ({ items: [latest], pending_items: [latest], watermark: at, older_cursor: "history" });
  readTrayContents("c-latest", ["message:f-latest"]);
  await done("c-latest", "message:f-latest");
  expect(getFeedState().feeds["c-latest"]?.map((item) => item.id)).toEqual(["f-latest"]);
  // the timeline goes on from where it was
  reads = [];
  await loadFeed("c-latest");
  expect(new URL(reads[0], "http://hub.example").searchParams.get("since")).toBe("2026-12-01T00:00:00Z");
});

it("reads again after a wait while the hub cannot be reached, Retry at once, and tells who draws it", async () => {
  answer = fails(503);
  const told = vi.fn(), stop = subscribeTrayContents(told);
  const ask = (force = false) => readTrayContents("c-wait", ["card:gone"], { force });
  ask();
  ask(); // one read while one is out
  await done("c-wait", "card:gone");
  expect(reads).toHaveLength(1);
  expect(told).toHaveBeenCalled();
  vi.setSystemTime(Date.parse(at) + 14_000);
  ask();
  expect(reads).toHaveLength(1);
  ask(true);
  expect(trayContentFailed("c-wait", "card:gone")).toBe(false); // being read
  await done("c-wait", "card:gone");
  expect(reads).toHaveLength(2);
  vi.setSystemTime(Date.parse(at) + 14_000 + 29_000);
  ask();
  expect(reads).toHaveLength(2);
  vi.setSystemTime(Date.parse(at) + 14_000 + 31_000);
  ask();
  await done("c-wait", "card:gone");
  expect(reads).toHaveLength(3);
  expect(getFeedState().trayOver["c-wait"] ?? []).toEqual([]); // not reached is not over
  stop();
});

it.each([403, 404])("does not read again by itself what the hub refused with %d, and does on Retry", async (status) => {
  answer = fails(status);
  const conversation = `c-refused-${status}`, ask = (force = false, tray = "e:1") => readTrayContents(conversation, ["message:f-1"], { force, tray });
  ask();
  await done(conversation, "message:f-1");
  vi.setSystemTime(Date.parse(at) + 10 * 60_000);
  ask();
  ask(false, "e:2");
  expect(reads).toHaveLength(1);
  expect(getFeedState().trayOver[conversation] ?? []).toEqual([]);
  ask(true);
  await done(conversation, "message:f-1");
  expect(reads).toHaveLength(2);
});

it.each([["conversation_deleted", true], ["gone", false]] as const)("takes a deleted conversation's rows for over, not those of another 410 (%s)", async (code, over) => {
  const conversation = `c-410-${code}`;
  answer = () => { throw Object.assign(new Error(), { status: 410, body: { code } }); };
  readTrayContents(conversation, ["message:f-a", "plan:p-a"], { tray: "e:1" });
  await done(conversation, "message:f-a");
  expect(getFeedState().trayOver[conversation] ?? []).toEqual(over ? ["message:f-a", "plan:p-a"] : []);
  expect(Boolean(getFeedState().trayDeleted[conversation])).toBe(over);
  vi.setSystemTime(Date.parse(at) + 3_600_000);
  readTrayContents(conversation, ["message:f-a", "plan:p-a"], { tray: "e:2" });
  expect(reads).toHaveLength(1);
});

it("does not let an older list of the cards replace a newer one, nor tell what is gone", async () => {
  const held: ((body: unknown) => void)[] = [];
  vi.stubGlobal("fetch", vi.fn(() => new Promise<Response>((resolve) => { held.push((body) => resolve(Response.json(body))); })));
  readTrayContents("c-first", ["card:a"], { tray: "e:1" });
  readTrayContents("c-second", ["card:b"], { tray: "e:1" });
  await vi.waitFor(() => expect(held).toHaveLength(2));
  held[1]({ interactions: [{ id: "b", kind: "question", machine_id: "m", session_id: "s", created_at: at }] });
  await done("c-second", "card:b");
  held[0]({ interactions: [] });
  await done("c-first", "card:a");
  expect(getState().interactions.map((ix) => ix.id)).toEqual(["b"]);
  expect(getFeedState().trayOver["c-first"] ?? []).toEqual([]);
  // so it is read again
  vi.setSystemTime(Date.parse(at) + 60_000);
  readTrayContents("c-first", ["card:a"], { tray: "e:1" });
  await vi.waitFor(() => expect(held).toHaveLength(3));
});

it("does not take in a plan of before the conversation was cleared", async () => {
  let release!: (body: unknown) => void;
  vi.stubGlobal("fetch", vi.fn(() => new Promise<Response>((resolve) => { release = (body) => resolve(Response.json(body)); })));
  readTrayContents("c-cleared", ["plan:old"], { tray: "e:1" });
  setFeedClearFloor("c-cleared", "2026-12-05T11:00:00Z");
  release({ items: [], pending_items: [], watermark: at, plans: { old: { id: "old", conversation: "c-cleared", state: "open", tasks: [] } } });
  await done("c-cleared", "plan:old");
  expect(getFeedState().plans.old).toBeUndefined();
  expect(getFeedState().trayOver["c-cleared"] ?? []).toEqual([]);
});

it("reads the same tray's rows once more when a connection stands, and asks for the tray again", async () => {
  const ask = () => readTrayContents("c-link", ["card:form"], { tray: "e:1" });
  const paths = () => reads.map((url) => url.split("?")[0].split("/").at(-1));
  answer = (url) => url.pathname.endsWith("/interactions") ? { interactions: [] } : { items: [], watermark: at, tray: { epoch: "e", rev: 2, as_of: 0, entries: {} } };
  live.link = 0; // the hub leaves out what this page has not said that it can draw
  ask();
  await done("c-link", "card:form");
  vi.setSystemTime(Date.parse(at) + 20_000);
  ask(); // once more without a connection
  await done("c-link", "card:form");
  vi.setSystemTime(Date.parse(at) + 5 * 60_000);
  ask();
  expect(paths()).toEqual(["interactions", "interactions"]);
  live.link = 1;
  ask(); // at once
  await vi.waitFor(() => expect(getFeedState().trays["c-link"]?.rev).toBe(2));
  expect(paths()).toEqual(["interactions", "interactions", "interactions", "feed"]);
  vi.setSystemTime(Date.parse(at) + 10 * 60_000);
  ask(); // this connection has said it
  expect(reads).toHaveLength(4);
  live.link = 2;
  answer = (url) => url.pathname.endsWith("/interactions") ? { interactions: [card("form")] } : { items: [], watermark: at };
  ask();
  await vi.waitFor(() => expect(getState().interactions.map((ix) => ix.id)).toEqual(["form"]));
  await done("c-link", "card:form");
  expect(reads).toHaveLength(5); // it came: the tray is right
});

it("reads plans and message cards once for a tray, whatever the connection", async () => {
  answer = () => ({ items: [], pending_items: [], watermark: at });
  live.link = 0;
  readTrayContents("c-plan", ["plan:gone"], { tray: "e:1" });
  await done("c-plan", "plan:gone");
  live.link = 1;
  vi.setSystemTime(Date.parse(at) + 5 * 60_000);
  readTrayContents("c-plan", ["plan:gone"], { tray: "e:1" });
  expect(reads).toHaveLength(1);
});

it("does not take an answer without a list for an empty one", async () => {
  answer = () => ({});
  readTrayContents("c-no-list", ["card:one"], { tray: "e:1" });
  await done("c-no-list", "card:one");
  expect(getFeedState().trayOver["c-no-list"] ?? []).toEqual([]);
});

it("says what the whole list does not have, until a later tray lists it and it comes", async () => {
  const over = () => getFeedState().trayOver["c-over"] ?? [];
  const ask = (tray: string) => readTrayContents("c-over", ["card:one", "plan:trip"], { tray });
  answer = (url) => url.pathname.endsWith("/interactions") ? { interactions: [] } : { items: [], pending_items: [], watermark: at };
  ask("e:1");
  await done("c-over", "card:one");
  await done("c-over", "plan:trip");
  await vi.waitFor(() => expect(over()).toEqual(["card:one", "plan:trip"]));
  vi.setSystemTime(Date.parse(at) + 10 * 60_000);
  ask("e:1"); // the same tray, which was asked for again: nothing new to ask
  expect(reads).toHaveLength(3);
  answer = (url) => url.pathname.endsWith("/interactions") ? { interactions: [card("one")] } : { items: [], pending_items: [], watermark: at };
  ask("e:2");
  expect(over()).toEqual(["card:one", "plan:trip"]); // it does not come and go while it is read
  await vi.waitFor(() => expect(getState().interactions.map((ix) => ix.id)).toEqual(["one"]));
  expect(reads).toHaveLength(5);
  readTrayContents("c-over", ["plan:trip"], { tray: "e:2" }); // it is drawn, and no longer looked for
  expect(over()).toEqual(["plan:trip"]);
});

it("reads a row at once when it goes missing again after it came, and another that goes missing meanwhile", async () => {
  live.link = 0; // so the tray is not asked for again too
  answer = () => ({ interactions: [] });
  readTrayContents("c-again", ["card:one"]);
  await done("c-again", "card:one");
  readTrayContents("c-again", []); // it came
  readTrayContents("c-again", ["card:one"]);
  await done("c-again", "card:one");
  expect(reads).toHaveLength(2);
  readTrayContents("c-again", ["card:one", "card:two"]);
  expect(getFeedState().trayOver["c-again"]).toEqual(["card:one"]); // the new one is still to be read
  await done("c-again", "card:two");
  expect(reads).toHaveLength(3);
});
