import { describe, expect, it } from "vitest";
import cases from "../../../spec/fixtures/entries/cases.json";
import trayCases from "../../../spec/fixtures/entries/tray/cases.json";
import { assistantEntries, type AssistantEntries, type RunningItem } from "./assistant-entries";
import { withTrayRunning } from "./conversation-tray";
import type { ConversationTray, ConversationTrayEntries } from "./conversation-tray-wire";
import { parkedTaskRoots } from "./parked-task-roots";
import type { FeedItem, TaskPlan } from "./feed";
import type { Todo } from "./todos";
import type { Interaction, Session } from "./types";

// The tray of spec/fixtures/entries (#25810, its README "The tray"), which the manager sorts and sends
// (server/internal/assistant/tray replays the same cases; views/assistant/assistant-tray-drawn-fixture.test.tsx draws
// them). Against a hub that does not sort Needs you the web sorts the entries itself (lib/local-tray.ts), so its own
// sorting of the others must agree with the manager's, and the manager's In progress applied to the web's entries must
// give the rows the case expects.

type Input = { conversation: string; main: string; now: string; todos: Todo[]; sessions: Session[]; interactions: Interaction[]; plans: Record<string, TaskPlan>; feed: FeedItem[] };
type Row = { key: string; root?: string; uncounted?: true; fresh?: true };
type Entry = { n: number; rows?: Row[]; shelved?: Row[]; backlog?: Row[]; backlog_n?: number };
type Tray = Record<"running" | "verify" | "parked" | "review" | "finished", Entry>;
type Case = { name: string; input: unknown; expected: { tray: Tray & { needs_you: Entry } } };

/** The tray the web's own entries draw. In progress's number is the manager's (`hubRunning`): the web counts none. */
function trayOf(input: Input, got: AssistantEntries, hubRunning: number): Tray {
  const rooted = (item: RunningItem, roots: ReadonlyMap<string, string>): Row => {
    if (item.kind !== "task") return { key: item.key };
    const root = roots.get(item.todo.id);
    return root && root !== item.todo.id ? { key: item.key, root: `task:${root}` } : { key: item.key };
  };
  const entry = (n: number, rows: Row[], shelved: Row[] = [], backlog: Row[] = [], backlog_n = 0): Entry => ({
    n,
    ...(rows.length ? { rows } : {}),
    ...(shelved.length ? { shelved } : {}),
    ...(backlog.length ? { backlog } : {}),
    ...(backlog_n > 0 ? { backlog_n } : {}),
  });
  const running = got.running.map((item) => rooted(item, got.runningRoots));
  const backlog = got.backlog.map((item) => rooted(item, got.backlogRoots));
  const parkedRoots = parkedTaskRoots(got.parked, input.todos);
  return {
    running: entry(hubRunning, running, got.shelved.map((item) => rooted(item, got.runningRoots)), backlog, got.backlogCount),
    verify: entry(got.verify.length, got.verify.map((item) => ({ key: item.key }))),
    parked: entry(new Set(parkedRoots.values()).size, got.parked.map((item) => rooted(item, parkedRoots))),
    review: entry(got.review.filter((item) => item.kind !== "task" || item.countsOpen).length,
      got.review.map((item) => (item.kind === "task" && !item.countsOpen ? { key: item.key, uncounted: true as const } : { key: item.key }))),
    finished: entry(got.finished.filter((item) => item.fresh).length,
      got.finished.map((item) => (item.fresh ? { key: item.key, fresh: true as const } : { key: item.key }))),
  };
}

/** Unique top-level group count of a row list. */
function groupsOf(rows: readonly Row[] | undefined): number {
  const groups = new Set<string>();
  for (const row of rows ?? []) if (!row.uncounted) groups.add(row.root ?? row.key);
  return groups.size;
}

/** What only the hub places, so this sort is not held to it (assistant-tray-drawn-fixture.test.tsx draws them): against a
 *  hub that does not sort Needs you, the main conversation's page leaves a quiet task's question and an ordinary permission
 *  out of every entry (lib/local-tray.ts directUserWaiting). */
const HUB_ONLY = new Set(["a_quiet_task_asks_its_supervisor_first", "an_agent_opened_by_hand_asks",
  "a_quiet_task_the_owner_must_act_on", "a_look_during_the_review_of_an_older_task", "a_quiet_steps_question_beside_its_parents_approval"]);

/** Where the hub alone tells what goes on from what waits or was put off, so this sort's In progress is not held to it,
 *  only what the tray makes of it. */
const HUB_RUNNING = new Set(["stale_task_folded_not_counted", "external_wait_without_background_keeps_clock",
  "a_decision_put_off_for_later", "only_what_goes_on_is_in_progress"]);

for (const [file, list] of [["cases.json", cases.cases], ["tray/cases.json", trayCases.cases]] as const) {
  describe(`the tray in spec/fixtures/entries/${file}`, () => {
    for (const c of (list as unknown as Case[]).filter((c) => !HUB_ONLY.has(c.name))) {
      it(c.name, () => {
        const input = c.input as Input;
        const { needs_you: _, ...want } = c.expected.tray;
        const own = assistantEntries({ ...input, now: Date.parse(input.now) });
        // the web sorts as the manager does
        const sorted = trayOf(input, own, want.running.n);
        expect(HUB_RUNNING.has(c.name) ? { ...sorted, running: want.running } : sorted).toEqual(want);
        // the case's number and its rows agree, and every root is a row of its section
        expect(groupsOf(want.running.rows)).toBe(want.running.n);
        expect(groupsOf(want.running.backlog)).toBe(want.running.backlog_n ?? 0);
        const activeKeys = [...(want.running.rows ?? []), ...(want.running.shelved ?? [])].map((row) => row.key);
        for (const row of [...(want.running.rows ?? []), ...(want.running.shelved ?? [])]) if (row.root) expect(activeKeys).toContain(row.root);
        const backlogKeys = (want.running.backlog ?? []).map((row) => row.key);
        for (const row of want.running.backlog ?? []) if (row.root) expect(backlogKeys).toContain(row.root);
        // the manager's In progress on the web's entries: its rows, backlog, roots and numbers
        const tray = { epoch: "e", rev: 1, as_of: 0, entries: want as unknown as ConversationTrayEntries } as ConversationTray;
        const { entries, running, backlogCount } = withTrayRunning(own, tray);
        expect(running).toBe(want.running.n);
        expect(backlogCount).toBe(want.running.backlog_n ?? 0);
        expect(trayOf(input, entries, want.running.n).running).toEqual(want.running);
      });
    }
  });
}
