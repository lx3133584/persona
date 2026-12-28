import { describe, expect, it } from "vitest";
import { foregroundToolPending, foregroundTurnOf, segments } from "./turns";
import type { Item } from "./types";

// Mirrors server/internal/transcript/settled_turns.go (TestSettledTurnMaskAndActiveTurnStartSeq):
// - "wake input settles prior turn while mid-turn queued and tool results do not"
// - "real system-notice and tool-result Wake items settle prior turns and isolate late turn_duration"
// - the trailing queuedWake assertion (a queued wake stays inside the open turn).
const u = (seq: number, text: string, extra: Partial<Item> = {}): Item => ({
  id: `u${seq}#0`, seq, role: "user", kind: "text", text, ...extra,
});
const tool = (seq: number, id: string): Item => ({
  id: `t${seq}#0`, seq, role: "assistant", kind: "tool_use", tool_use_id: id, tool_name: "Bash", tool_input: {},
});
const wake = (seq: number, extra: Partial<Item> = {}): Item => ({
  id: `w${seq}#0`, seq, role: "system", kind: "notice", text: "Background task finished", wake: true, ...extra,
});
const duration = (seq: number, userItemID?: string): Item => ({
  id: `d${seq}#0`,
  seq,
  role: "system",
  kind: "turn_duration" as Item["kind"],
  ...(userItemID ? { turn_duration: { duration_ms: 1000, source: "test", user_item_id: userItemID } } : {}),
} as Item);
const interrupted = (seq: number): Item => ({
  id: `n${seq}#0`, seq, role: "system", kind: "notice", text: "Interrupted",
}); // i18n-ignore: transcript marker

const last = (items: Item[]) => segments(items).at(-1)!;
const hasPendingTool = (items: Item[]) =>
  foregroundTurnOf(last(items))?.steps.some((s) => s.kind === "tool" && !s.result) ?? false;

describe("foreground boundary follows the server's current turn input group (#40722)", () => {
  it("closes the wake turn when its duration names the wake itself", () => {
    const items = [u(1, "first"), wake(2), tool(3, "live-after-wake"), duration(4, "w2#0")];
    const segs = segments(items);
    expect(segs.at(-1)!.foregroundBoundary?.id).toBe("d4#0");
    expect(hasPendingTool(items)).toBe(false);
  });

  it("closes the original turn (including its earlier segment) when a queued message joined it", () => {
    const items = [u(1, "first"), tool(2, "old"), u(3, "steer", { queued: true }), tool(4, "live"), duration(5, "u1#0")];
    const segs = segments(items);
    expect(segs).toHaveLength(2);
    expect(segs[0].foregroundBoundary?.id).toBe("d5#0");
    expect(segs[1].foregroundBoundary?.id).toBe("d5#0");
    expect(hasPendingTool(items)).toBe(false);
  });

  it("also closes when the duration names the queued follow-up block in the same turn", () => {
    const items = [u(1, "first"), tool(2, "old"), u(3, "steer", { queued: true }), tool(4, "live"), duration(5, "u3#0")];
    const segs = segments(items);
    expect(segs[0].foregroundBoundary?.id).toBe("d5#0");
    expect(hasPendingTool(items)).toBe(false);
  });

  it("still ignores a late duration for the previous input after a real new input", () => {
    const items = [u(1, "first"), tool(2, "old"), u(3, "next turn"), tool(4, "new-live"), duration(5, "u1#0")];
    const segs = segments(items);
    expect(segs.at(-1)!.foregroundBoundary).toBeUndefined();
    expect(hasPendingTool(items)).toBe(true);
  });

  it("ignores a late duration naming the previous input after a wake started", () => {
    const items = [u(1, "first"), wake(2), tool(3, "woken-live"), duration(4, "u1#0")];
    expect(last(items).foregroundBoundary?.id).toBe("w2#0");
    expect(hasPendingTool(items)).toBe(true);
  });

  it("does not advance the boundary for a wake that is still queued", () => {
    const items = [u(1, "keep working"), tool(2, "live"), wake(3, { queued: true })];
    expect(last(items).foregroundBoundary).toBeUndefined();
    expect(hasPendingTool(items)).toBe(true);
  });

  it("accepts a named duration on a page that starts mid-turn without its opening input", () => {
    // Server WithoutEarlierTurnEnds: with no real input group observed in the page, the end counts even though
    // it names an id that is not present (a turn longer than one transcript page).
    const items = [tool(1, "orphan-live"), duration(2, "u1#0")];
    expect(last(items).foregroundBoundary?.id).toBe("d2#0");
    expect(hasPendingTool(items)).toBe(false);
  });

  it("accepts a named duration after a queued block when the page never shows the opening input", () => {
    const items = [tool(1, "orphan"), u(2, "steer", { queued: true }), tool(3, "live"), duration(4, "u1#0")];
    const segs = segments(items);
    expect(segs[0].foregroundBoundary?.id).toBe("d4#0");
    expect(segs.at(-1)!.foregroundBoundary?.id).toBe("d4#0");
    expect(hasPendingTool(items)).toBe(false);
  });

  it("accepts a duration without user_item_id from older hubs as a positional close", () => {
    const items = [u(1, "first"), tool(2, "live"), duration(3)];
    expect(last(items).foregroundBoundary?.id).toBe("d3#0");
    expect(hasPendingTool(items)).toBe(false);
  });

  it("keeps the Interrupted boundary and the real wake boundary", () => {
    const closed = [u(1, "go"), tool(2, "old"), interrupted(3)];
    expect(last(closed).foregroundBoundary?.id).toBe("n3#0");
    expect(foregroundTurnOf(last(closed))?.steps).toHaveLength(0);

    const woken = [u(1, "go"), tool(2, "old"), wake(3), tool(4, "new")];
    expect(last(woken).foregroundBoundary?.id).toBe("w3#0");
    expect(hasPendingTool(woken)).toBe(true);
  });
});

describe("settled input parity", () => {
  const owner = u(1, "owner");
  const live = tool(4, "live");
  const end = duration(5, owner.id);
  const result: Item = { id: "u1#1", seq: 1, role: "user", kind: "tool_result", tool_use_id: "earlier" };
  const patrol = u(1, "patrol", { id: "u1#2" });

  it.each([
    u(2, "task", { task: { kind: "shell", status: "completed" } }),
    u(2, "output", { tool_use_id: "earlier" }),
    u(2, "", { kind: "image", task: { kind: "shell", status: "completed" } }),
  ])("keeps the opener across $kind with task or tool metadata ($text)", (notice) => {
    expect(hasPendingTool([owner, notice, live, end])).toBe(false);
    expect(hasPendingTool([owner, notice, live, duration(5, notice.id)])).toBe(true);
  });

  it.each([
    result, u(1, "answer", { role: "assistant", id: "u1#1" }),
    u(1, "queued", { queued: true, id: "u1#1" }), interrupted(1), duration(1),
  ])("breaks adjacency at $kind $text before another block", (between) => {
    expect(hasPendingTool([owner, between, patrol, live, end])).toBe(true);
    expect(hasPendingTool([owner, between, patrol, live, duration(5, patrol.id)])).toBe(false);
  });

  it("groups by positive sequence even across different ID prefixes", () => {
    expect(hasPendingTool([owner, u(1, "", { kind: "image", id: "photo#1" }), live, end])).toBe(false);
    expect(hasPendingTool([owner, { ...patrol, seq: 2 }, live, end])).toBe(true);
  });

  it("uses the last nonempty prefix and unique IDs only for adjacent zero sequences", () => {
    const a = u(0, "a", { id: "x#a#0" });
    const b = u(0, "b", { id: "x#a#1" });
    expect(hasPendingTool([a, b, live, duration(5, a.id)])).toBe(false);
    expect(hasPendingTool([a, b, a, live, duration(5, b.id)])).toBe(true);
    expect(hasPendingTool([a, { ...b, id: "x#b#1" }, live, duration(5, a.id)])).toBe(true);
    expect(hasPendingTool([a, { ...b, seq: 1 }, live, duration(5, a.id)])).toBe(true);
  });

  it("allows a queued user tool result to name the current turn without starting one", () => {
    const queued = { ...result, queued: true, wake: true };
    expect(hasPendingTool([owner, live, queued])).toBe(true);
    expect(hasPendingTool([owner, queued, live, duration(5, queued.id)])).toBe(false);
  });

  it("coalesces a wake in the same input record and starts a user wake after a result", () => {
    expect(hasPendingTool([owner, wake(1), live, end])).toBe(false);
    expect(hasPendingTool([owner, result, { ...patrol, wake: true, tool_use_id: "prev" }, live, end])).toBe(true);
  });

  it("closes on compaction and allows work after it", () => {
    const compact = wake(5, { wake: false, compact: { trigger: "auto" } });
    expect(hasPendingTool([owner, live, compact])).toBe(false);
    expect(hasPendingTool([owner, live, compact, tool(6, "later")])).toBe(true);
  });
});

describe("tools of the open turn across its segments", () => {
  const owner = u(1, "owner");
  const live = tool(2, "live");
  const steer = u(3, "steer", { queued: true });
  const again = u(4, "again", { queued: true });
  const pending = (...items: Item[]) => foregroundToolPending(segments(items));

  it.each([
    { joined: "one queued follow-up", items: [steer] },
    { joined: "several queued follow-ups", items: [steer, again] },
    { joined: "a task notice", items: [u(3, "task", { task: { kind: "shell", status: "completed" } })] },
    { joined: "a queued follow-up and a late duration of an earlier turn", items: [steer, duration(5, "u0#0")] },
    { joined: "a queued follow-up that was withdrawn", items: [{ ...steer, withdrawn: true }] },
    { joined: "one kept and one withdrawn follow-up", items: [steer, { ...again, withdrawn: true }] },
  ])("keeps a running tool after $joined", ({ items }) => {
    expect(pending(owner, live, ...items)).toBe(true);
  });

  it("keeps it on a page without the turn's opener", () => {
    expect(pending(live, steer)).toBe(true);
  });

  it.each([
    { end: "the tool's result", items: [{ id: "r5#0", seq: 5, role: "user", kind: "tool_result", tool_use_id: "live" } as Item] },
    { end: "the opener's duration", items: [duration(5, owner.id)] },
    { end: "the follow-up's duration", items: [duration(5, steer.id)] },
    { end: "an unbound duration", items: [duration(5)] },
    { end: "an interruption", items: [interrupted(5)] },
    { end: "compaction", items: [wake(5, { wake: false, compact: { trigger: "auto" } })] },
    { end: "a wake", items: [wake(5)] },
    { end: "a new input", items: [u(5, "next")] },
    { end: "a new input with its own follow-up", items: [u(5, "next"), u(6, "more", { queued: true })] },
    { end: "an interruption before another follow-up", items: [interrupted(5), u(6, "more", { queued: true })] },
  ])("drops an old tool after a queued follow-up and $end", ({ items }) => {
    expect(pending(owner, live, steer, ...items)).toBe(false);
  });

  it("drops the old tool once the follow-up starts its own turn, and follows that turn's tool", () => {
    const started = { ...steer, queued: undefined };
    expect(pending(owner, live, started)).toBe(false);
    expect(pending(owner, live, started, tool(5, "own"))).toBe(true);
  });

  it("counts only tools after a wake when a follow-up joins the woken turn", () => {
    expect(pending(owner, live, steer, wake(5), u(6, "more", { queued: true }))).toBe(false);
    expect(pending(owner, live, steer, wake(5), tool(6, "woken"), u(7, "more", { queued: true }))).toBe(true);
  });

  it("leaves the input and steps of the latest segment as they were", () => {
    const turn = foregroundTurnOf(last([owner, live, steer]));
    expect(turn?.input?.id).toBe(steer.id);
    expect(turn?.steps).toHaveLength(0);
  });
});
