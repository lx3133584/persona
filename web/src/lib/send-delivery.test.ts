// @vitest-environment jsdom
// Was the message delivered? The same cases as the hub and the iPhone app: spec/fixtures/send-delivery (README there).
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import cases from "../../../spec/fixtures/send-delivery/delivery.json";
import { ApiError } from "./api";
import { beginMessageSend, configureMessageFeedback, messageFeedback, observeMessageItems, resetMessageFeedback, resumeMessageHandoff } from "./message-send";
import { deliveryShows, deliveryStays, FAILED_RETENTION_MS, keepFailed, keepOutgoing, outboxEntry, queueToSession, resetRestoredForTests, restoreOutbox, retryOutboxEntry, sentGrace, SENT_GRACE_MS, settleOutbox, startOutboxRechecks } from "./outbox";
import { RECHECK_FOR_SECONDS, RECHECK_SECONDS, recheckGap } from "./send-delivery";
import { getState, setOutbox, subscribe } from "./store";
import type { Item, Session } from "./types";
import { t } from "../i18n";

const heard = vi.hoisted(() => new Map<string, (msg: Record<string, unknown>) => void>());
vi.mock("./store", async (original) => ({
  ...await original<typeof import("./store")>(),
  onHubEvent: (type: string, listener: (msg: Record<string, unknown>) => void) => { heard.set(type, listener); return () => heard.delete(type); },
}));

const id = "123e4567-e89b-42d3-a456-426614174000", path = "/api/v1/sessions/m/s/messages";
const answer = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
const stateOf: Record<string, string> = { yes: "done", queued: "done", later: "done", none: "failed", pending: "pending", unknown: "unknown" };
/** The receipt of a send the computer refused, with its answer. */
const refusal = (op: string) => answer({ id: op, kind: "message", target: { path }, state: "failed", delivered: "none", result: { status: 409, body: btoa(JSON.stringify({ code: "dialog_open", error: "A dialog is open", delivered: "none" })) } });
/** GET /ops/{id}: as this hub answers (`delivered`), or as an older one (the operation's state alone). */
const receipt = (delivered: string, op = id, older = false) =>
  delivered === "refused" ? refusal(op) : answer({ id: op, kind: "message", target: { path }, state: stateOf[delivered], ...(older ? {} : { delivered }) });

let posts: string[], reads: string[], post: (n: number) => Promise<Response>, read: (n: number, op: string) => Response;
let row: Session, stop: () => void;
const shown = (op: string) => outboxEntry("m", "s", op);
const notice = (op: string) => Boolean(shown(op)?.inDoubt) || messageFeedback("m", "s", op) === "unknown";

beforeEach(async () => {
  vi.useFakeTimers();
  localStorage.clear(); localStorage.setItem("persona.token", "fixture-token");
  for (const key of Object.keys(getState().outbox)) setOutbox(key, []);
  resetMessageFeedback(); resetRestoredForTests();
  row = { machine_id: "m", session_id: "s", state: "idle", status: "idle", state_since: "2026-12-23T06:00:00Z", queued: [] } as unknown as Session;
  configureMessageFeedback({ getSession: () => row, send: () => {}, onHubEvent: () => {}, subscribe: () => {}, receiptsAllowed: () => true });
  posts = []; reads = [];
  post = () => Promise.resolve(answer({ ok: true }));
  read = () => answer(null, 404);
  vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if ((init?.method ?? "GET") !== "GET") { posts.push(new Headers(init?.headers).get("X-Persona-Op-Id") ?? ""); return post(posts.length); }
    if (!url.startsWith("/api/v1/ops/")) return Promise.resolve(answer({}));
    reads.push(url); return Promise.resolve(read(reads.length, url.split("/").at(-1)!));
  }));
  stop = startOutboxRechecks();
  await vi.advanceTimersByTimeAsync(250);
});
afterEach(() => { stop(); resetMessageFeedback(); vi.useRealTimers(); vi.unstubAllGlobals(); });

describe("the cases shared with the hub and the iPhone app", () => {
  it("asks again on the same schedule, and stops", () => {
    expect(RECHECK_SECONDS).toEqual(cases.recheck_seconds);
    expect(RECHECK_FOR_SECONDS).toBe(cases.recheck_for_seconds);
    expect(recheckGap(99, 0)).toBe(cases.recheck_seconds.at(-1)! * 1000);
    expect(recheckGap(0, cases.recheck_for_seconds * 1000)).toBeUndefined();
  });

  it.each(cases.clients.map((c) => [c.name, c] as const))("receipt: %s", (_name, c) => {
    expect(deliveryShows(c.receipt)).toBe(c.shows);
    expect(deliveryStays(c.receipt)).toBe("stays" in c);
  });

  it.each(cases.timelines.flatMap((c) => c.answer === "delivered" ? [[c.name, c, false] as const] : [[c.name, c, false] as const, [`${c.name}, an older hub`, c, true] as const]))("timeline: %s", async (_name, c, older) => {
    if (c.answer === "delivered") {
      const { id: op, sent } = queueToSession("m", "s", { text: "Hello" });
      await vi.advanceTimersByTimeAsync(0); await sent;
      for (let s = 0; s < 3 * cases.quiet_after_seconds; s++) { expect(notice(op)).toBe(false); await vi.advanceTimersByTimeAsync(1000); }
      expect(messageFeedback("m", "s", op)).toBe("");
      expect(shown(op)).toMatchObject({ state: "sent" });
      expect(posts).toHaveLength(1);
      return;
    }
    read = (n) => receipt(c.receipts[Math.min(n, c.receipts.length) - 1], id, older);
    keepFailed("m", "s", { id, text: "Hello", images: [], at: Date.now() }, new ApiError(502, "x", { delivered: "unknown" }));
    expect(notice(id)).toBe(true); // nobody knows yet: it says so
    await vi.advanceTimersByTimeAsync((cases.recheck_for_seconds + 120) * 1000);
    const now = shown(id);
    if (c.shows === "sent") {
      expect(reads).toHaveLength(c.receipts.length);
      expect(notice(id)).toBe(false); // by itself, without Check
    } else if (c.shows === "failed") {
      expect(now).toMatchObject({ state: "failed", inDoubt: false, newId: true });
    } else {
      expect(now).toMatchObject({ state: "failed", inDoubt: true, checkFailed: true, error: t("lib-outbox.delivery_unknown") });
      const asked = reads.length;
      await vi.advanceTimersByTimeAsync(3_600_000);
      expect(reads).toHaveLength(asked); // it stops asking, and the notice stays
    }
    expect(posts).toEqual([]); // no step sends the message again
  });
});

// A Codex App chat's turn can take hours, and what is sent to it meanwhile waits on its computer.
describe("a message its computer still holds", () => {
  const says = (name: string, op: string) => answer({ id: op, kind: "message", target: { path }, ...cases.clients.find((c) => c.name === name)!.receipt });
  const hours = (n: number) => vi.advanceTimersByTimeAsync(n * 3_600_000);
  const queue = async () => {
    post = () => Promise.resolve(answer({ ok: true, queued: true }));
    const { id: op, sent } = queueToSession("m", "s", { text: "Behind the turn" });
    await vi.advanceTimersByTimeAsync(1_000);
    expect(await sent).toBe(true);
    return op;
  };
  /** What the chat's page does all along: drop what is over. */
  const settled = (op: string) => { settleOutbox("m", "s", []); return shown(op); };

  it.each([["queued_and_dropped", { state: "failed", inDoubt: false, newId: true, error: t("lib-outbox.delivery_failed") }],
    ["nobody_knows", { state: "failed", inDoubt: true, error: t("lib-outbox.delivery_unknown") }]] as const)("stays for hours, and says so once the hub hears: %s", async (end, want) => {
    read = (_, op) => says("held_by_its_computer", op);
    const op = await queue();
    await hours(3);
    expect(settled(op)).toMatchObject({ state: "sent" });
    expect(reads.length).toBeLessThanOrEqual(180); // once a minute
    read = (_, op) => says(end, op);
    await vi.advanceTimersByTimeAsync(SENT_GRACE_MS);
    expect(settled(op)).toMatchObject(want); // no notice came: the page asked
    expect(posts).toEqual([op]);
  });

  it.each([
    ["the answer of its send", () => answer({ ok: true, queued: true })],
    ["a receipt, its send still on its way", () => answer({ id, state: "pending" }, 202)],
    ["a receipt, its send in doubt", () => answer({ error: "lost", delivered: "unknown" }, 502)],
  ])("stays, whatever said that it waits: %s", async (_, first) => {
    post = () => Promise.resolve(first());
    read = (_, op) => says("held_by_its_computer", op);
    const { id: op } = queueToSession("m", "s", { text: "Behind the turn" });
    for (let minute = 0; minute < 18; minute++) {
      await vi.advanceTimersByTimeAsync(SENT_GRACE_MS + 5_000);
      expect(settled(op)).toMatchObject({ state: "sent" });
    }
    const asked = reads.length;
    expect(asked).toBeGreaterThanOrEqual(17);
    read = (_, op) => says("delivered", op);
    await vi.advanceTimersByTimeAsync(SENT_GRACE_MS);
    expect(settled(op)).toBeUndefined();
    await hours(1);
    expect(reads).toHaveLength(asked + 1); // it is asked about no more
  });

  it.each(["queued_behind_a_turn", "delivered"])("leaves with its minute once the receipt says no more than %s", async (end) => {
    read = (_, op) => says(end, op);
    const op = await queue();
    await vi.advanceTimersByTimeAsync(SENT_GRACE_MS - 2_000);
    expect(settled(op)).toMatchObject({ state: "sent" });
    await vi.advanceTimersByTimeAsync(3_000);
    expect(settled(op)).toBeUndefined();
    expect(reads).toHaveLength(1);
    expect(localStorage.getItem(`outbox-msg:m/s/${op}`)).toBeNull();
  });

  it.each([["held_by_its_computer", { state: "sent" }], ["queued_and_dropped", { state: "failed", inDoubt: false }], ["nobody_knows", { state: "failed", inDoubt: true }], ["delivered", undefined]] as const)("comes back with a page opened hours later: %s", async (now, want) => {
    const at = Date.now() - 5 * 3_600_000, kept = crypto.randomUUID();
    keepOutgoing("m/s", { id: kept, text: "Behind the turn", images: [], at, acceptedAt: at, state: "sent", queued: true });
    read = (_, op) => says(now, op);
    restoreOutbox("m", "s");
    await vi.advanceTimersByTimeAsync(1_000);
    const entry = settled(kept);
    if (want) expect(entry).toMatchObject(want); else expect(entry).toBeUndefined();
    expect(reads).toHaveLength(1);
  });

  it.each([["delivered"], ["queued_behind_a_turn"], ["an older hub", {}]] as const)("never comes back as a bubble when it has gone on: %s", async (now, older?: object) => {
    const at = Date.now() - 5 * 3_600_000, kept = crypto.randomUUID();
    keepOutgoing("m/s", { id: kept, text: "Behind the turn", images: [], at, acceptedAt: at, state: "sent", queued: true });
    read = (_, op) => older ? answer({ ...older, id: op, kind: "message", target: { path }, state: "done" }) : says(now, op);
    let drawn = 0;
    const off = subscribe(() => { if (shown(kept)) drawn++; });
    restoreOutbox("m", "s");
    await vi.advanceTimersByTimeAsync(1_000);
    off();
    expect(drawn).toBe(0);
    expect(reads).toHaveLength(1);
    expect(localStorage.getItem(`outbox-msg:m/s/${kept}`)).toBeNull();
  });

  it("says that its pictures are gone when it was not delivered and the page was reloaded", async () => {
    const at = Date.now() - 5 * 3_600_000, kept = crypto.randomUUID();
    keepOutgoing("m/s", { id: kept, text: "Behind the turn", images: [{ data: "aGk=", media_type: "image/png" }] as never, at, acceptedAt: at, state: "sent", queued: true });
    resetRestoredForTests(); // the page's own copy of the pictures goes with it
    read = (_, op) => says("queued_and_dropped", op);
    restoreOutbox("m", "s");
    await vi.advanceTimersByTimeAsync(1_000);
    expect(settled(kept)).toMatchObject({ state: "failed", lostImages: true, error: t("lib-outbox.not_confirmed_images") });
  });

  it("is asked about when the page is looked at again, and kept while the hub cannot be reached", async () => {
    read = (_, op) => says("held_by_its_computer", op);
    const op = await queue();
    const visible = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    await hours(2);
    expect(reads).toEqual([]);
    read = () => answer({ error: "away" }, 502);
    visible.mockReturnValue("visible");
    document.dispatchEvent(new Event("visibilitychange"));
    await vi.advanceTimersByTimeAsync(300);
    expect(reads).toHaveLength(1);
    expect(settled(op)).toMatchObject({ state: "sent" });
    read = (_, op) => says("queued_and_dropped", op);
    window.dispatchEvent(new Event("online"));
    await vi.advanceTimersByTimeAsync(300);
    expect(settled(op)).toMatchObject({ state: "failed", newId: true });
    visible.mockRestore();
  });

  it.each([["the page opens", 0], ["the page has been asking about it", 10]])("is forgotten a week after it was taken: %s", async (_, minutes) => {
    const at = Date.now() - FAILED_RETENTION_MS + minutes * 60_000, kept = crypto.randomUUID();
    keepOutgoing("m/s", { id: kept, text: "Behind the turn", images: [], at, acceptedAt: at, state: "sent", queued: true });
    read = (_, op) => says("held_by_its_computer", op);
    restoreOutbox("m", "s");
    for (let minute = 1; minute < minutes; minute++) {
      await vi.advanceTimersByTimeAsync(60_000);
      expect(shown(kept)).toMatchObject({ state: "sent" });
    }
    await vi.advanceTimersByTimeAsync(minutes * 60_000);
    expect(shown(kept)).toBeUndefined();
    expect(localStorage.length).toBe(1); // the token
    const asked = reads.length;
    await hours(1);
    expect(reads).toHaveLength(asked);
  });
});

describe("a send the hub answers late or never", () => {
  it("never says 'not confirmed' while a 15 s answer is on its way, nor after it", async () => {
    post = () => new Promise((done) => setTimeout(() => done(answer({ ok: true })), 15_000));
    const { id: op, sent } = queueToSession("m", "s", { text: "Slow" });
    for (let s = 0; s < 15; s++) { expect(shown(op)?.state).toBe("sending"); expect(notice(op)).toBe(false); await vi.advanceTimersByTimeAsync(1000); }
    expect(await sent).toBe(true);
    for (let s = 0; s < 300; s++) { expect(notice(op)).toBe(false); await vi.advanceTimersByTimeAsync(1000); }
    expect(posts).toHaveLength(1);
    expect(reads).toEqual([]);
  });

  it("reads the receipt while the first try still runs after a broken connection, and never posts for the answer", async () => {
    post = (n) => n === 1
      ? new Promise((_, fail) => setTimeout(() => fail(new TypeError("connection lost")), 5_000))
      : Promise.resolve(answer({ id, state: "pending" }, 202));
    read = (n, op) => receipt(n < 3 ? "pending" : "yes", op);
    const { id: op, sent } = queueToSession("m", "s", { text: "Cut off" });
    let warned = false;
    for (let s = 0; s < 40; s++) { warned ||= notice(op); await vi.advanceTimersByTimeAsync(1000); }
    expect(await sent).toBe(true);
    expect(warned).toBe(false);
    expect(shown(op)?.state).toBe("sent");
    expect(posts).toEqual([op, op]); // the request that broke and its one repeat under the same operation id
    expect(reads).toHaveLength(3);
  });

  it("offers the resend, under the same id, once the computer let go of a message it had queued", async () => {
    post = () => Promise.resolve(answer({ ok: true, queued: true }));
    const { id: op, sent } = queueToSession("m", "s", { text: "Behind the turn" });
    await vi.advanceTimersByTimeAsync(1_000);
    expect(await sent).toBe(true);
    const { receipt: dropped } = cases.clients.find((c) => c.name === "queued_and_dropped")!;
    read = (_, op) => answer({ id: op, kind: "message", target: { path }, ...dropped });
    heard.get("message_send_state")!({ type: "message_send_state", machine_id: "m", session_id: "s", client_msg_id: op, state: "failed" });
    await vi.advanceTimersByTimeAsync(1_000);
    expect(shown(op)).toMatchObject({ state: "failed", inDoubt: false, error: t("lib-outbox.delivery_failed") });
    const again = retryOutboxEntry("m", "s", op);
    await vi.advanceTimersByTimeAsync(1_000);
    expect(await again.sent).toBe(true);
    expect(posts).toEqual([op, op]);
    expect(reads).toHaveLength(1);
  });

  it("shows a message the manager kept and delivered since as sent, whatever the first answer said", async () => {
    post = () => Promise.resolve(answer({ id, state: "pending" }, 202));
    const { receipt: since } = cases.clients.find((c) => c.name === "kept_and_delivered_since")!;
    read = (_, op) => answer({ id: op, kind: "message", target: { path }, ...since });
    const { id: op, sent } = queueToSession("m", "s", { text: "Kept, then delivered" });
    await vi.advanceTimersByTimeAsync(3_000);
    expect(await sent).toBe(true);
    expect(shown(op)?.state).toBe("sent");
  });

  it("says so when the first try ends refused, or when nobody learns it", async () => {
    post = () => Promise.resolve(answer({ id, state: "pending" }, 202));
    read = (_, op) => refusal(op);
    const refused = queueToSession("m", "s", { text: "Refused" });
    await vi.advanceTimersByTimeAsync(3_000);
    expect(await refused.sent).toBe(false);
    expect(shown(refused.id)).toMatchObject({ state: "failed", code: "dialog_open", newId: true });
    expect(shown(refused.id)?.inDoubt).toBeFalsy();

    read = (_, op) => receipt("none", op, true); // an older hub, and no answer kept
    const failed = queueToSession("m", "s", { text: "Failed" });
    for (let ms = 0; ms < 3_000; ms += 50) { expect(notice(failed.id)).toBe(false); await vi.advanceTimersByTimeAsync(50); }
    expect(await failed.sent).toBe(false);
    expect(shown(failed.id)).toMatchObject({ state: "failed", inDoubt: false, newId: true, error: t("lib-outbox.delivery_failed") });

    read = (_, op) => receipt("unknown", op);
    const lost = queueToSession("m", "s", { text: "Lost" });
    await vi.advanceTimersByTimeAsync(3_000);
    expect(await lost.sent).toBe(false);
    expect(shown(lost.id)).toMatchObject({ state: "failed", inDoubt: true, error: t("lib-outbox.delivery_unknown") });
    expect(posts).toHaveLength(3);
  });

  it("asks what became of a message whose page closed before the answer, and shows it as sent", async () => {
    keepOutgoing("m/s", { id, text: "Page closed", images: [], at: Date.now(), state: "sending" });
    read = (n) => receipt(n < 2 ? "unknown" : "yes");
    restoreOutbox("m", "s");
    expect(shown(id)).toMatchObject({ state: "failed", unsure: true });
    await vi.advanceTimersByTimeAsync(250);
    expect(shown(id)).toMatchObject({ state: "failed", inDoubt: true });
    await vi.advanceTimersByTimeAsync(5_000);
    expect(shown(id)?.state).toBe("sent");
    expect(posts).toEqual([]);
  });

  it.each([
    ["sent", "yes", 60, { state: "sent" }],
    ["refused", "none", 60, { state: "failed", newId: true, inDoubt: false }],
    ["refused, with the computer's answer", "refused", 60, { state: "failed", code: "dialog_open", newId: true, inDoubt: false, unsure: undefined }],
    ["still running after ten minutes", "pending", 700, { state: "failed", inDoubt: true, error: t("lib-outbox.delivery_unknown") }],
  ] as const)("shows a message whose page closed while the hub still sends it as on its way, then as %s", async (_, end, seconds, shows) => {
    keepOutgoing("m/s", { id, text: "Page closed", images: [], at: Date.now(), state: "sending" });
    read = (n) => receipt(n < 4 ? "pending" : end);
    restoreOutbox("m", "s");
    await vi.advanceTimersByTimeAsync(250);
    for (let s = 0; s < 5; s++) { expect(shown(id)).toMatchObject({ state: "sending", error: undefined }); expect(notice(id)).toBe(false); await vi.advanceTimersByTimeAsync(1000); }
    await vi.advanceTimersByTimeAsync(seconds * 1000);
    expect(shown(id)).toMatchObject(shows);
    const asked = reads.length;
    await vi.advanceTimersByTimeAsync(3_600_000);
    expect(reads).toHaveLength(asked);
    expect(posts).toEqual([]);
  });
});

describe("a delivered message in a silent conversation", () => {
  const item = (seq: number, patch: Partial<Item> = {}) => ({ id: `i${seq}`, seq, role: "assistant", kind: "text", text: "x", ...patch }) as Item;
  it("keeps its bubble until the conversation says something, not only for a minute", async () => {
    observeMessageItems("m", "s", [item(3)]);
    const { id: op, sent } = queueToSession("m", "s", { text: "Hello" });
    await vi.advanceTimersByTimeAsync(0); await sent;
    await vi.advanceTimersByTimeAsync(SENT_GRACE_MS + 1000);
    settleOutbox("m", "s", []);
    expect(shown(op)?.state).toBe("sent");
    observeMessageItems("m", "s", [item(4)]); // it went on, and the transcript words the message its own way
    expect(sentGrace("m", "s", op)).toBe(SENT_GRACE_MS);
    settleOutbox("m", "s", []);
    expect(shown(op)).toBeUndefined();
  });

  it("says nothing of another transcript, whose lines number from the start again, nor of one with no name", async () => {
    observeMessageItems("m", "s", [item(12)], "a");
    const { id: op, sent } = queueToSession("m", "s", { text: "Hello" });
    await vi.advanceTimersByTimeAsync(0); await sent;
    expect(sentGrace("m", "s", op)).toBeGreaterThan(SENT_GRACE_MS);
    observeMessageItems("m", "s", [item(2)], "b");
    expect(sentGrace("m", "s", op)).toBe(SENT_GRACE_MS);
    resetMessageFeedback(); // a page loaded again
    const kept = (after?: { history?: string; seq: number }) => sentGrace("m", "s", op, { text: "Hello", after });
    observeMessageItems("m", "s", [item(12)], "a");
    expect(kept({ history: "a", seq: 12 })).toBeGreaterThan(SENT_GRACE_MS);
    for (const after of [undefined, { seq: 12 }, { history: "b", seq: 12 }, { history: "a", seq: 11 }]) expect(kept(after)).toBe(SENT_GRACE_MS);
  });

  it("counts from when a queued message was taken, not from what the turn before it wrote", async () => {
    row = { ...row, state: "working" } as Session;
    observeMessageItems("m", "s", [item(3)]);
    beginMessageSend("m", "s", id, "After this turn").finish("queued");
    observeMessageItems("m", "s", [item(4)]); // the turn before it goes on
    expect(sentGrace("m", "s", id)).toBe(SENT_GRACE_MS);
    resumeMessageHandoff("m", "s", id, "After this turn");
    expect(sentGrace("m", "s", id)).toBeGreaterThan(SENT_GRACE_MS);
    for (let s = 0; s < 300; s++) { expect(messageFeedback("m", "s", id)).not.toBe("unknown"); await vi.advanceTimersByTimeAsync(1000); }
  });
});
