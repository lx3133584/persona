import { expect, it } from "vitest";
import type { ConversationTray, ConversationTrayRow } from "./conversation-tray-wire";
import { trayRows, type TrayRowsInput } from "./tray-rows";

// What spec/fixtures/entries/tray does not say: what is read, and the place of a step that is still to be read.
const at = "2026-12-03T08:00:00Z", now = Date.parse(at);
const garden = { id: "garden", title: "Plant the garden", origin: "main", created_at: at, updated_at: at, agents: [],
  view: { phase: "needs_you", section: "needs_you", reason: "agent_asks", since: at, rank: 0 } } as unknown as TrayRowsInput["todos"][number];
const draw = (row: Partial<ConversationTrayRow>, over: Partial<TrayRowsInput> = {}) =>
  trayRows({ conversation: "main", main: "main", now, todos: [garden], plans: {}, feed: [], interactions: [], sessions: [], ...over },
    { epoch: "e", rev: 1, as_of: now, entries: { needs_you: { n: 1, rows: [{ key: "task:garden", ...row }] } } } as ConversationTray);

it("keeps a place for a step that is still to be read, and reads it by its id", () => {
  const drawn = draw({ steps: [{ key: "task:seeds" as ConversationTrayRow["key"] }] });
  expect(drawn.entries.needsYou).toMatchObject([{ key: "task:garden", steps: [{ kind: "unread", key: "task:seeds" }] }]);
  expect(drawn.missing.fold).toEqual(["seeds"]);
  expect(drawn.counts.needs).toBe(1);
});

it("takes a row away only by the hub's own word that each of its cards ended", () => {
  const asks = ["card-1", "card-2"] as unknown as ConversationTrayRow["asks"], needs = (over: Partial<TrayRowsInput>, row = {}) => draw({ asks, ...row }, over).counts.needs;
  expect(needs({ ended: () => true })).toBe(0);
  expect(needs({ ended: () => true }, { stays: true })).toBe(1); // it waits for something else too
  // a card that only is not here says nothing, also once the to-do list has the task at work again
  expect(needs({ ended: (id) => id === "card-2" })).toBe(1);
  const working = { ...garden, updated_at: new Date(now + 60_000).toISOString(), view: { ...garden.view, section: "working", reason: "agent_running" } } as TrayRowsInput["todos"][number];
  expect(needs({ todos: [working] })).toBe(1);
  expect(needs({ todos: [{ ...working, done_at: working.updated_at }] })).toBe(0);
});

it("reads a task's card that is not here, and not one that is over", () => {
  const asks = ["card-1"] as unknown as ConversationTrayRow["asks"];
  expect(draw({ asks })).toMatchObject({ toRead: ["task:garden", "card:card-1"], counts: { needs: 1 } });
  expect(draw({ asks }, { ended: (id) => id === "card-1" }).toRead).toEqual([]);
  // here, its answer waiting for the computer: nothing to read
  const sent = { id: "card-1", kind: "question", machine_id: "m", session_id: "s", answer_delivery: "queued" } as TrayRowsInput["interactions"][number];
  expect(draw({ asks }, { interactions: [sent] }).toRead).toEqual([]);
});
