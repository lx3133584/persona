import { describe, expect, it } from "vitest";
import type { AssistantEntries, FinishedItem, NeedsYouItem, RunningItem } from "./assistant-entries";
import { withTrayFinished, withTrayRunning } from "./conversation-tray";
import { newerTray } from "./feed";
import type { ConversationTray, ConversationTrayEntry } from "./conversation-tray-wire";
import { directUserWaiting } from "./local-tray";
import type { Todo } from "./todos";
import type { Interaction } from "./types";

const at = "2026-12-08T09:00:00Z";
const task = (id: string, partOf?: string): Extract<RunningItem, { kind: "task" }> => {
  const todo: Todo = { id, title: id, origin: "main", created_at: at, updated_at: at, part_of: partOf };
  return { kind: "task", key: `task:${id}`, card: { id: `task:${id}`, todo_id: id, state: "working", at, updated_at: at }, todo, status: "working", countsOpen: true };
};
const entries = (patch: Partial<AssistantEntries>): AssistantEntries => ({
  needsYou: [], verify: [], running: [], runningRoots: new Map(), shelved: [], backlog: [], backlogRoots: new Map(), backlogCount: 0, parked: [], review: [], finished: [], ...patch,
});
const tray = (running: ConversationTrayEntry, rev = 1, epoch = "e1"): ConversationTray =>
  ({ epoch, rev, as_of: 0, entries: { running } }) as ConversationTray;

describe("a conversation's tray", () => {
  it("keeps the highest rev of an epoch, and a new epoch whatever its rev", () => {
    expect(newerTray(undefined, tray({ n: 0 }, 1))).toBe(true);
    expect(newerTray(tray({ n: 0 }, 3), tray({ n: 0 }, 2))).toBe(false);
    expect(newerTray(tray({ n: 0 }, 3), tray({ n: 0 }, 3))).toBe(true);
    expect(newerTray(tray({ n: 0 }, 3), tray({ n: 0 }, 1, "e2"))).toBe(true);
  });

  it("has no In progress number without a tray, and the web's rows", () => {
    const own = entries({ running: [task("a")] });
    const got = withTrayRunning(own, undefined);
    expect(got.running).toBeUndefined();
    expect(got.entries).toBe(own);
    expect(withTrayRunning(own, { epoch: "e", rev: 1, as_of: 0, entries: {} } as ConversationTray).running).toBeUndefined();
  });

  it("draws the manager's rows, order, roots and number from the web's items", () => {
    const a = task("a"), b = task("b", "a"), old = task("old");
    const own = entries({ running: [b, a], shelved: [old], runningRoots: new Map([["a", "a"], ["b", "b"], ["old", "old"]]) });
    const got = withTrayRunning(own, tray({ n: 1, rows: [{ key: "task:a" }, { key: "task:b", root: "task:a" }] as ConversationTrayEntry["rows"] }));
    expect(got.running).toBe(1);
    expect(got.entries.running.map((item) => item.key)).toEqual(["task:a", "task:b"]);
    expect(got.entries.runningRoots.get("b")).toBe("a");
    // the tray shelves nothing: the stale task is no longer folded under In progress
    expect(got.entries.shelved).toEqual([]);
  });

  it("takes a row the web parked or put under review, and leaves Needs you's rows where the web has them", () => {
    const parked = task("parked"), reviewed = task("reviewed"), asking = task("asking");
    const own = entries({ parked: [parked], review: [reviewed], needsYou: [{ ...asking, asks: [] } as unknown as AssistantEntries["needsYou"][number]] });
    const got = withTrayRunning(own, tray({ n: 2, rows: [{ key: "task:parked" }, { key: "task:reviewed" }, { key: "task:asking" }, { key: "task:unknown" }] as ConversationTrayEntry["rows"] }));
    expect(got.entries.running.map((item) => item.key)).toEqual(["task:parked", "task:reviewed"]);
    expect(got.entries.parked).toEqual([]);
    expect(got.entries.review).toEqual([]);
    expect(got.entries.needsYou).toHaveLength(1);
  });

  it("keeps a row the web just moved to In progress at the foot until the next tray says where it goes", () => {
    const a = task("a"), answered = task("answered");
    const got = withTrayRunning(entries({ running: [answered, a] }), tray({ n: 1, rows: [{ key: "task:a" }] as ConversationTrayEntry["rows"] }));
    expect(got.entries.running.map((item) => item.key)).toEqual(["task:a", "task:answered"]);
    expect(got.running).toBe(1);
  });

  const done = (id: string, fresh: boolean): FinishedItem => {
    const todo: Todo = { id, title: id, origin: "main", created_at: at, updated_at: at, done_at: at };
    return { kind: "task", key: `task:${id}`, card: { id: `task:${id}`, todo_id: id, state: "accepted", at, updated_at: at }, todo, status: "done", fresh, at: Date.parse(at) };
  };
  const finishedTray = (finished: ConversationTrayEntry) => ({ epoch: "e1", rev: 1, as_of: 0, entries: { finished } }) as ConversationTray;

  it("materializes server-reclassified review rows and avoids dropping local rows before verify/finished arrive", () => {
    const a = task("a"), b = task("b"), c = task("c"), d = task("d");
    const fullTray = {
      epoch: "e1",
      rev: 2,
      as_of: 0,
      entries: {
        running: { n: 0, rows: [] },
        review: { n: 1, rows: [{ key: "task:a" }] },
        verify: { n: 1, rows: [{ key: "task:b" }] },
        finished: { n: 2, rows: [{ key: "task:c" }, { key: "task:d" }] },
      },
    } as unknown as ConversationTray;
    const own = entries({
      running: [a, b, c, d],
      finished: [done("d", true)],
    });
    const got = withTrayRunning(own, fullTray);
    expect(got.entries.review.map((item) => item.key)).toEqual(["task:a"]);
    // b (verify not yet in local entries.verify) and c (finished not yet in local entries.finished) stay visible instead of vanishing;
    // d is already present in local entries.finished, so it is suppressed from running without duplication.
    expect(got.entries.running.map((item) => item.key)).toEqual(["task:b", "task:c"]);
  });

  it("keeps the web's Finished and no number without a tray that sorts Finished", () => {
    const own = entries({ finished: [done("a", true)] });
    expect(withTrayFinished(own, undefined)).toEqual({ entries: own, unknown: [] });
    expect(withTrayFinished(own, tray({ n: 0 })).finished).toBeUndefined();
  });

  it("draws Finished's rows, order and number from the tray, and names the to-dos the web cannot draw yet (#32793)", () => {
    const own = entries({ finished: [done("recent", true), done("seen", false), done("dropped", true)] });
    const got = withTrayFinished(own, finishedTray({ n: 3, rows: [{ key: "task:long", fresh: true }, { key: "task:seen", fresh: true }, { key: "task:recent", fresh: true }] as ConversationTrayEntry["rows"] }));
    // the hub's order; a row the hub no longer lists is gone; opened here, a row is no longer new
    expect(got.entries.finished.map((item) => [item.key, item.fresh])).toEqual([["task:seen", false], ["task:recent", true]]);
    // the to-do the bounded list lacks is read by id; the number counts only the new rows drawn till it arrives
    expect(got.unknown).toEqual(["long"]);
    expect(got.finished).toBe(1);
    const arrived = withTrayFinished(entries({ finished: [done("long", true), ...own.finished] }), finishedTray({ n: 2, rows: [{ key: "task:long", fresh: true }, { key: "task:recent", fresh: true }] as ConversationTrayEntry["rows"] }));
    expect(arrived.entries.finished.map((item) => item.key)).toEqual(["task:long", "task:recent"]);
    expect(arrived.finished).toBe(2);
    expect(arrived.unknown).toEqual([]);
  });

  it("collects unknown running task IDs when all 8 are missing and recovers 8 rows once fetched", () => {
    const ids = Array.from({ length: 8 }, (_, i) => `run_${i + 1}`);
    const hub = tray({ n: 8, rows: ids.map((id) => ({ key: `task:${id}` })) as ConversationTrayEntry["rows"] });
    const missing = withTrayRunning(entries({}), hub);
    expect(missing.running).toBe(8);
    expect(missing.entries.running).toEqual([]);
    expect(missing.unknown).toEqual(ids);

    const recovered = withTrayRunning(entries({ running: ids.map((id) => task(id)) }), hub);
    expect(recovered.running).toBe(8);
    expect(recovered.entries.running.map((item) => item.key)).toEqual(ids.map((id) => `task:${id}`));
    expect(recovered.unknown).toEqual([]);
  });

  it("returns empty unknown list and zero count when running tray is genuinely empty", () => {
    const got = withTrayRunning(entries({}), tray({ n: 0, rows: [] }));
    expect(got.running).toBe(0);
    expect(got.entries.running).toEqual([]);
    expect(got.unknown).toEqual([]);
  });

  it("deducts top-level running keys moved into local Needs you or To verify without duplicating rows", () => {
    const needs = task("needs_1"), verify = task("verify_1"), active = task("run_1"), uncountedNeeds = task("uncounted_needs");
    const own = entries({
      running: [active],
      needsYou: [
        { ...needs, asks: [] } as unknown as AssistantEntries["needsYou"][number],
        { ...uncountedNeeds, asks: [] } as unknown as AssistantEntries["needsYou"][number],
      ],
      verify: [{ ...verify, asks: [] } as unknown as AssistantEntries["verify"][number]],
    });
    const hub = tray({
      n: 4,
      rows: [
        { key: "task:needs_1" },
        { key: "task:verify_1" },
        { key: "task:run_1" },
        { key: "task:missing_1" },
        { key: "task:uncounted_needs", uncounted: true },
      ] as ConversationTrayEntry["rows"],
    });
    const got = withTrayRunning(own, hub);
    expect(got.entries.running.map((item) => item.key)).toEqual(["task:run_1"]);
    expect(got.entries.needsYou).toHaveLength(2);
    expect(got.entries.verify).toHaveLength(1);
    expect(got.running).toBe(2);
    expect(got.unknown).toEqual(["missing_1"]);
  });

  it("only deducts running count for owners that remain visible after directUserWaiting (ordinary vs escalated permission)", () => {
    const t1 = task("perm_1");
    const ordinaryPerm: Interaction = {
      id: "ix_ord",
      machine_id: "mac",
      session_id: "sess_1",
      kind: "permission",
      title: "Run ls",
      status: "pending",
      created_at: at,
    } as Interaction;
    const escalatedPerm: Interaction = {
      ...ordinaryPerm,
      id: "ix_esc",
      delegate: { summary: "Needs owner approval" },
    } as Interaction;

    const rawOrdinary: NeedsYouItem = {
      kind: "task",
      key: "task:perm_1",
      card: t1.kind === "task" ? t1.card : undefined,
      todo: t1.kind === "task" ? t1.todo : ({} as Todo),
      status: "needs_you",
      asks: [ordinaryPerm],
      countsOpen: true,
    };
    const rawEscalated: NeedsYouItem = { ...rawOrdinary, asks: [escalatedPerm] };
    const hub = tray({ n: 1, rows: [{ key: "task:perm_1" }] as ConversationTrayEntry["rows"] });

    // Ordinary unescalated permission: directUserWaiting hides it from main Needs you, so In progress keeps both count and row.
    const visibleOrdinary = directUserWaiting([rawOrdinary]);
    expect(visibleOrdinary).toEqual([]);
    const keptInRunning = withTrayRunning(entries({ needsYou: [rawOrdinary] }), hub, visibleOrdinary);
    expect(keptInRunning.running).toBe(1);
    expect(keptInRunning.entries.running.map((item) => item.key)).toEqual(["task:perm_1"]);
    expect(keptInRunning.unknown).toEqual([]);

    // Escalated permission: directUserWaiting claims it in Needs you, so In progress deducts count to 0 without duplication.
    const visibleEscalated = directUserWaiting([rawEscalated]);
    expect(visibleEscalated.map((item) => item.key)).toEqual(["task:perm_1"]);
    const movedToNeeds = withTrayRunning(entries({ needsYou: [rawEscalated] }), hub, visibleEscalated);
    expect(movedToNeeds.running).toBe(0);
    expect(movedToNeeds.entries.running).toEqual([]);
    expect(movedToNeeds.unknown).toEqual([]);
  });

  it("re-parents surviving running children and preserves count when only parent moves to Needs you/Verify, and deducts when whole group moves", () => {
    const parent = task("parent_p");
    const child = task("child_c", "parent_p");
    const hub = tray({
      n: 1,
      rows: [
        { key: "task:parent_p" },
        { key: "task:child_c", root: "task:parent_p" },
      ] as ConversationTrayEntry["rows"],
    });
    const parentInNeeds: NeedsYouItem = {
      kind: "task",
      key: "task:parent_p",
      card: parent.kind === "task" ? parent.card : undefined,
      todo: parent.kind === "task" ? parent.todo : ({} as Todo),
      status: "needs_you",
      asks: [],
      countsOpen: true,
    };

    // Case 1: only parent P migrated to Needs you while child C is still running.
    const onlyParentMoved = withTrayRunning(entries({ running: [child], needsYou: [parentInNeeds] }), hub);
    expect(onlyParentMoved.running).toBe(1);
    expect(onlyParentMoved.entries.running.map((item) => item.key)).toEqual(["task:child_c"]);
    expect(onlyParentMoved.entries.runningRoots.get("child_c")).toBe("child_c");

    // Case 2: entire group (both P and C) migrated to Needs you / Verify -> deducted to 0, empty running.
    const childInVerify: NeedsYouItem = {
      kind: "task",
      key: "task:child_c",
      card: child.kind === "task" ? child.card : undefined,
      todo: child.kind === "task" ? child.todo : ({} as Todo),
      status: "needs_you",
      asks: [],
      countsOpen: true,
    };
    const wholeGroupMoved = withTrayRunning(entries({ needsYou: [parentInNeeds], verify: [childInVerify] }), hub);
    expect(wholeGroupMoved.running).toBe(0);
    expect(wholeGroupMoved.entries.running).toEqual([]);
  });

  it("excludes uncounted promoted children from running badge count when parent migrates to To verify", () => {
    const parent = task("parent_p");
    const countedChild = task("child_counted", "parent_p");
    const uncountedChild = task("child_uncounted", "parent_p");
    const parentInVerify: NeedsYouItem = {
      kind: "task",
      key: "task:parent_p",
      card: parent.kind === "task" ? parent.card : undefined,
      todo: parent.kind === "task" ? parent.todo : ({} as Todo),
      status: "needs_you",
      asks: [],
      countsOpen: true,
    };

    // Case 1: Hub n=1, parent P moves to To verify with 2 drawable children (1 counted, 1 uncounted) -> badge stays 1 (not 2).
    const mixedHub = tray({
      n: 1,
      rows: [
        { key: "task:parent_p" },
        { key: "task:child_counted", root: "task:parent_p" },
        { key: "task:child_uncounted", root: "task:parent_p", uncounted: true },
      ] as ConversationTrayEntry["rows"],
    });
    const mixedRes = withTrayRunning(entries({ running: [countedChild, uncountedChild], verify: [parentInVerify] }), mixedHub);
    expect(mixedRes.running).toBe(1);
    expect(mixedRes.entries.running.map((item) => item.key)).toEqual(["task:child_counted", "task:child_uncounted"]);

    // Case 2 (paired): Both promoted children are counted -> badge expands accurately to 2.
    const bothCountedHub = tray({
      n: 1,
      rows: [
        { key: "task:parent_p" },
        { key: "task:child_counted", root: "task:parent_p" },
        { key: "task:child_uncounted", root: "task:parent_p" },
      ] as ConversationTrayEntry["rows"],
    });
    const bothCountedRes = withTrayRunning(entries({ running: [countedChild, uncountedChild], verify: [parentInVerify] }), bothCountedHub);
    expect(bothCountedRes.running).toBe(2);

    // Case 3: Only uncounted children survive after counted parent migrates -> badge deducts to 0 while keeping uncounted rows visible.
    const onlyUncountedHub = tray({
      n: 1,
      rows: [
        { key: "task:parent_p" },
        { key: "task:child_uncounted", root: "task:parent_p", uncounted: true },
      ] as ConversationTrayEntry["rows"],
    });
    const onlyUncountedRes = withTrayRunning(entries({ running: [uncountedChild], verify: [parentInVerify] }), onlyUncountedHub);
    expect(onlyUncountedRes.running).toBe(0);
    expect(onlyUncountedRes.entries.running.map((item) => item.key)).toEqual(["task:child_uncounted"]);

    // Case 4: Uncounted child has a counted grandchild folded under it -> promoted group has a counted row so badge stays 1.
    const countedGrand = task("grand_counted", "child_uncounted");
    const grandHub = tray({
      n: 1,
      rows: [
        { key: "task:parent_p" },
        { key: "task:child_uncounted", root: "task:parent_p", uncounted: true },
        { key: "task:grand_counted", root: "task:parent_p" },
      ] as ConversationTrayEntry["rows"],
    });
    const grandRes = withTrayRunning(
      entries({ running: [uncountedChild, countedGrand], verify: [parentInVerify] }),
      grandHub,
      undefined,
      [uncountedChild.todo, countedGrand.todo],
    );
    expect(grandRes.running).toBe(1);
  });
});
