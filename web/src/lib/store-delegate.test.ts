// The socket's side of the assistant answering questions first: a card it is still looking at is replaced by id, a
// question it answered stays with what it answered and why, and a changed answer follows it.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
const op = vi.hoisted(() => vi.fn());
vi.mock("./ops", async (orig) => ({ ...(await orig<typeof import("./ops")>()), apiOp: (...args: unknown[]) => op(...args) }));
import { answerCard } from "./card-answer";
import { connect, dropDelegated, flushPushes, getState, noteReanswer, reset } from "./store";
import type { Interaction } from "./types";

class FakeSocket {
  static all: FakeSocket[] = [];
  readyState = 0;
  onopen: (() => void) | null = null;
  onmessage: ((ev: { data: string }) => void) | null = null;
  onclose: ((ev: { code: number }) => void) | null = null;
  constructor() {
    FakeSocket.all.push(this);
  }
  send() {}
  close() {
    this.readyState = 3;
  }
  open() {
    this.readyState = 1;
    this.onopen?.();
  }
  push(msg: Record<string, unknown>) {
    this.onmessage?.({ data: JSON.stringify(msg) });
    flushPushes();
  }
}

beforeEach(() => {
  vi.useFakeTimers();
  FakeSocket.all = [];
  vi.stubGlobal("WebSocket", FakeSocket);
  vi.stubGlobal("location", { protocol: "http:", host: "hub" });
  vi.stubGlobal("localStorage", { getItem: () => "tok", setItem: () => {}, removeItem: () => {} });
  vi.stubGlobal("window", { setTimeout: (f: () => void, ms: number) => setTimeout(f, ms), clearTimeout: (t: number) => clearTimeout(t) });
  vi.stubGlobal("fetch", vi.fn().mockImplementation(() => Promise.resolve(new Response("{}", { status: 200 }))));
});

afterEach(() => {
  reset();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

function online() {
  connect();
  const s = FakeSocket.all[FakeSocket.all.length - 1];
  s.open();
  s.push({ type: "hello", server_version: "v1", event_stream: "s1", event_seq: 1 });
  return s;
}

const question: Interaction = {
  id: "ix1",
  machine_id: "m1",
  session_id: "s1",
  kind: "question",
  questions: [{ question: "Which driver?", header: "", multi_select: false, options: [{ label: "pgx", description: "" }, { label: "lib/pq", description: "" }] }],
  created_at: "2025-01-01T00:00:00Z",
};

describe("questions the assistant answers first", () => {
  it("replaces the card it was looking at by id when it leaves the question to the user", () => {
    const s = online();
    s.push({ type: "interaction", interaction: { ...question, delegating: true } });
    expect(getState().interactions).toEqual([{ ...question, delegating: true }]);
    s.push({ type: "interaction", interaction: { ...question, delegate: { recommend: "pgx", reason: "Needs your call" } } });
    expect(getState().interactions).toEqual([{ ...question, delegate: { recommend: "pgx", reason: "Needs your call" } }]);
  });

  it("keeps a question the assistant answered, with its answers and reason, and follows a changed answer", () => {
    const s = online();
    s.push({ type: "interaction", interaction: { ...question, delegating: true } });
    s.push({ type: "interaction_resolved", id: "ix1", answered_by: "assistant", reason: "The repo uses pgx", answers: { "Which driver?": "pgx" } });
    expect(getState().interactions).toEqual([]);
    expect(getState().delegated.ix1).toMatchObject({ ix: { ...question, delegating: true }, answers: { "Which driver?": "pgx" }, reason: "The repo uses pgx" });
    expect(getState().delegated.ix1.at).toBeGreaterThan(0);

    s.push({ type: "interaction_reanswered", id: "ix1", resolution: { answers: { "Which driver?": "lib/pq" } } });
    expect(getState().reanswered.ix1.answers).toEqual({ "Which driver?": "lib/pq" });

    dropDelegated("ix1");
    expect(getState().delegated.ix1).toBeUndefined();
    expect(getState().reanswered.ix1).toBeDefined(); // the session's history still shows the change
  });

  it("keeps a card its Agent took back, of any kind, with the reason and nothing answered", () => {
    const s = online();
    const { questions: _, ...rest } = question;
    const confirm: Interaction = { ...rest, id: "ix2", kind: "permission", summary: "Send to Alex" };
    s.push({ type: "interaction", interaction: question });
    s.push({ type: "interaction", interaction: confirm });
    s.push({ type: "interaction_resolved", id: "ix1", withdrawn_reason: "The release moved to Friday" });
    s.push({ type: "interaction_resolved", id: "ix2", withdrawn_reason: "Wrong recipient" });
    expect(getState().interactions).toEqual([]);
    expect(getState().delegated.ix1).toMatchObject({ ix: question, answers: {}, withdrawn: "The release moved to Friday" });
    expect(getState().delegated.ix2).toMatchObject({ ix: confirm, answers: {}, withdrawn: "Wrong recipient" });
    expect(getState().answered).toEqual({});
  });

  it("does not keep a card the user answered, or one it never saw", () => {
    const s = online();
    s.push({ type: "interaction", interaction: { ...question, delegating: true } });
    s.push({ type: "interaction_resolved", id: "ix1" });
    s.push({ type: "interaction_resolved", id: "gone", answered_by: "assistant", reason: "r", answers: {} });
    expect(getState().delegated).toEqual({});
  });

  it("does not attach an older assistant answer to a newer answered occurrence", async () => {
    const s = online();
    const first = { ...question, created_at: "2026-01-02T03:04:05.000000001Z" };
    const replacement = { ...first, created_at: "2026-01-02T03:04:05.000000002Z", summary: "replacement" };
    s.push({ type: "sessions", machine_id: "m1", sessions: [{ machine_id: "m1", session_id: "s1" }] });
    s.push({ type: "interaction", interaction: replacement });
    op.mockResolvedValue({ ok: true });
    expect((await answerCard(replacement, { answers: { "Which driver?": "Mine" } })).ok).toBe(true);
    s.push({ type: "interaction_resolved", id: first.id, created_at: first.created_at, answered_by: "assistant", answers: { "Which driver?": "Old" } });
    expect(getState().delegated.ix1).toBeUndefined();
    expect(getState().answered.ix1.ix).toEqual(replacement);
  });

  it("replaces a delegated answer with its newer occurrence and ignores the older one afterward", () => {
    const s = online();
    const first = { ...question, created_at: "2026-01-02T03:04:05.000000001Z", delegating: true };
    const replacement = { ...first, created_at: "2026-01-02T03:04:05.000000002Z" };
    s.push({ type: "interaction", interaction: first });
    s.push({ type: "interaction_resolved", id: first.id, created_at: first.created_at, answered_by: "assistant", reason: "first", answers: { "Which driver?": "First" } });
    expect(getState().delegated.ix1.ix.created_at).toBe(first.created_at);
    s.push({ type: "interaction", interaction: replacement });
    s.push({ type: "interaction_resolved", id: replacement.id, created_at: replacement.created_at, answered_by: "assistant", reason: "replacement", answers: { "Which driver?": "Replacement" } });
    expect(getState().delegated.ix1).toMatchObject({ ix: replacement, reason: "replacement", answers: { "Which driver?": "Replacement" } });
    s.push({ type: "interaction_resolved", id: first.id, created_at: first.created_at, answered_by: "assistant", reason: "late first", answers: { "Which driver?": "Late first" } });
    expect(getState().delegated.ix1).toMatchObject({ ix: replacement, reason: "replacement", answers: { "Which driver?": "Replacement" } });
  });

  it("notes this page's own change of answer, and a login forgets them all", () => {
    const s = online();
    s.push({ type: "interaction", interaction: question });
    s.push({ type: "interaction_resolved", id: "ix1", answered_by: "assistant", reason: "r", answers: { "Which driver?": "pgx" } });
    noteReanswer("ix1", { "Which driver?": "lib/pq" });
    expect(getState().reanswered.ix1.answers).toEqual({ "Which driver?": "lib/pq" });
    noteReanswer("ix1", { "Which port?": "5433" }); // the hub sends only what changed
    expect(getState().reanswered.ix1.answers).toEqual({ "Which driver?": "lib/pq", "Which port?": "5433" });
    reset();
    expect(getState().delegated).toEqual({});
    expect(getState().reanswered).toEqual({});
  });
});

describe("the user and the assistant answer the same question at once", () => {
  const theirs = { "Which driver?": "pgx" };
  const assistantWon = { ok: true, already: true, status: "resolved", resolution: { answers: theirs, answered_by: "assistant", reason: "The repo uses pgx" } };
  const resolvedByAssistant = { type: "interaction_resolved", id: "ix1", answered_by: "assistant", reason: "The repo uses pgx", answers: theirs };
  function looking() {
    const s = online();
    s.push({ type: "sessions", machine_id: "m1", sessions: [{ machine_id: "m1", session_id: "s1" }] });
    s.push({ type: "interaction", interaction: { ...question, delegating: true } });
    return s;
  }
  const mine = () => answerCard(getState().interactions[0], { answers: { "Which driver?": "lib/pq" } });
  const onlyTheAssistants = () => {
    expect(getState().interactions).toEqual([]);
    expect(getState().answered).toEqual({});
    expect(Object.keys(getState().delegated)).toEqual(["ix1"]);
    expect(getState().delegated.ix1).toMatchObject({ answers: theirs, reason: "The repo uses pgx" });
  };

  it("the assistant's answer comes before the hub's reply: one card, the assistant's", async () => {
    const s = looking();
    let reply!: (v: unknown) => void;
    op.mockReturnValue(new Promise((r) => (reply = r)));
    const sent = mine();
    s.push(resolvedByAssistant);
    reply(assistantWon);
    expect(await sent).toEqual({ ok: true, already: true });
    onlyTheAssistants();
  });

  it("the hub's reply comes first: the assistant's answer, which can be changed, not this page's", async () => {
    const s = looking();
    op.mockResolvedValue(assistantWon);
    expect(await mine()).toEqual({ ok: true, already: true });
    onlyTheAssistants();
    s.push(resolvedByAssistant);
    onlyTheAssistants();
  });

  it("a card this page shows answered becomes the assistant's when the push says the assistant answered it", async () => {
    const s = looking();
    op.mockResolvedValue({ ok: true, already: true, status: "resolved", resolution: { answers: theirs } });
    await mine();
    expect(getState().answered.ix1).toBeDefined();
    s.push(resolvedByAssistant);
    onlyTheAssistants();
  });
});
