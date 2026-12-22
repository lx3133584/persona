import { expect, it, vi } from "vitest";
import { messageWaits } from "./assistant-entries";
import { getFeedState, loadFeed, type FeedItem } from "./feed";
import { credentialOwner } from "./api";

const handlers = vi.hoisted(() => new Map<string, (event: Record<string, unknown>) => void>());
vi.mock("./store", async (original) => ({
  ...await original<typeof import("./store")>(),
  onHubEvent: (type: string, handler: (event: Record<string, unknown>) => void) => handlers.set(type, handler),
}));

it("limits simultaneous conversation catch-ups across repeated reconnects", async () => {
  const ids = Array.from({ length: 12 }, (_, index) => `demo-${index}`);
  credentialOwner();
  Object.assign(getFeedState(), { feeds: Object.fromEntries(ids.map(id => [id, []])) });
  const reads: string[] = [];
  let pending = 0, peak = 0;
  let resume!: () => void;
  const gate = new Promise<void>(resolve => { resume = resolve; });
  vi.stubGlobal("fetch", async (url: string) => {
    reads.push(url);
    peak = Math.max(peak, ++pending);
    await gate;
    pending--;
    return Response.json({ items: [] });
  });
  try {
    handlers.get("hello")!({ resumed: true });
    expect(reads).toHaveLength(0);
    handlers.get("hello")!({});
    handlers.get("hello")!({});
    await vi.waitFor(() => expect(pending).toBeGreaterThan(0));
    resume();
    await vi.waitFor(() => expect(new Set(reads).size).toBe(ids.length));
    expect(peak).toBeLessThanOrEqual(4);
  } finally {
    resume();
    vi.unstubAllGlobals();
  }
});

it("takes away a waiting draft whose message was dealt with while the connection was gone", async () => {
  const card: FeedItem = { id: "demo-draft", conversation: "demo-main", at: "2026-11-10T08:00:00Z", kind: "message", ref: "demo-inbox", body: { draft: "It is ready." } };
  const filed = { ...card, body: { ...card.body, filed_at: "2026-11-10T08:03:00Z" } };
  const reads: string[] = [];
  credentialOwner();
  Object.assign(getFeedState(), { feeds: {} });
  vi.stubGlobal("fetch", async (url: string) => {
    if (url.includes("/feed")) reads.push(new URL(url, "http://hub.test").searchParams.get("since") ?? "");
    return Response.json({ items: reads.length > 1 ? [filed] : [card] });
  });
  try {
    await loadFeed(card.conversation);
    expect(getFeedState().feeds[card.conversation].map((it) => messageWaits(it))).toEqual([true]);
    handlers.get("hello")!({});
    await vi.waitFor(() => expect(getFeedState().feeds[card.conversation]).toEqual([filed]));
    expect(messageWaits(getFeedState().feeds[card.conversation][0])).toBe(false);
    expect(reads).toEqual(["", card.at]); // what changed since, not the whole feed
  } finally {
    vi.unstubAllGlobals();
  }
});
