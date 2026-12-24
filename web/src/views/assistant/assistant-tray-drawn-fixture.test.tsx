// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import entryCases from "../../../../spec/fixtures/entries/cases.json";
import trayCases from "../../../../spec/fixtures/entries/tray/cases.json";
import drawnCases from "../../../../spec/fixtures/entries/tray/drawn.json";
import { decisionCards, taskDecisionCards } from "../../lib/decision-pager";
import { getFeedState, loadFeed, type FeedItem, type TaskPlan } from "../../lib/feed";
import { t } from "../../i18n";
import { loadPages } from "../../lib/lazy-page";
import { resetManagerChoice } from "../../lib/manager-choice";
import { resetRoster } from "../../lib/managers";
import { endInteraction, getState, refresh, refreshTodos, reset, taskSessionLookup } from "../../lib/store";
import type { Todo } from "../../lib/todos";
import type { Interaction, Session } from "../../lib/types";
import { AssistantActionBar } from "./Tasks";

// The tray over a conversation's composer as the owner sees it: the numbers on the entries, and the rows each opens
// onto. iOS replays the same cases (AssistantEntriesFixtureTests). spec/fixtures/entries (`cases.json`, `tray/cases.json`)
// give the hub's tray, which the entries must draw as it is; `tray/drawn.json` what a device adds to it, and what it
// does without it. Everything runs for real but fetch: the feed and list stores, the entries and the open tray.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
type Row = { key: string; root?: string; uncounted?: boolean; fresh?: boolean };
type Entry = { n: number; rows?: Row[] };
type Drawn = { n: number; rows: string[]; unread?: string[]; fresh?: string[]; reads?: string[] };
type Input = { conversation: string; main?: string; now: string; todos: Todo[]; sessions: Session[]; interactions: Interaction[]; plans: Record<string, TaskPlan>; feed: FeedItem[] };
type Case = { name: string; input: Input; here?: { answered?: string[]; absent?: string[]; deleted?: boolean }; tray: unknown; expected: Record<string, Drawn> & { composer?: string[] } };

const ENTRIES = { needs_you: "needs", running: "running", verify: "verify", parked: "parked", review: "review", finished: "finished" } as const;

/** A case of the sorted trays as what this page is to draw: the tray's own numbers and top-level rows. */
function ofTray(file: string, list: unknown): [string, Case][] {
  return (list as { name: string; input: Input; expected: { tray: Record<string, Entry> } }[]).map((c) => {
    const expected = Object.fromEntries(Object.entries(c.expected.tray).map(([name, entry]) => [name,
      { n: entry.n, rows: (entry.rows ?? []).filter((row) => !row.root).map((row) => row.key) }]));
    return [`${file} ${c.name}`, { ...c, expected, tray: { epoch: "e1", rev: 1, as_of: Date.parse(c.input.now), entries: c.expected.tray } }];
  });
}

const CASES: [string, Case][] = [
  ...ofTray("cases.json", entryCases.cases), ...ofTray("tray/cases.json", trayCases.cases),
  ...(drawnCases.cases as unknown as Case[]).map((c): [string, Case] => [`tray/drawn.json ${c.name}`, c]),
];

let host: HTMLDivElement;
let root: Root;
let current: Case;
/** What lib/tray-contents.ts was asked for; its reads fail unless the case says what the whole lists did not have. */
const asked = vi.hoisted(() => new Set<string>());
let loaded = false;

vi.mock("../../lib/tray-contents", async (original) => {
  const contents = await original<typeof import("../../lib/tray-contents")>();
  return { ...contents, readTrayContents: (...args: Parameters<typeof contents.readTrayContents>) => {
    args[1].forEach((key) => asked.add(key));
    contents.readTrayContents(...args);
  } };
});

beforeAll(() => loadPages(), 60_000);
beforeEach(() => {
  asked.clear();
  loaded = false;
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.stubGlobal("fetch", vi.fn(async (url: string) => {
    const path = String(url), { input, tray } = current;
    if (/\/todos\/[^/?]+(\?|$)/.test(path)) return new Promise<Response>(() => {}); // a row read by its id is still out
    if (loaded && current.here?.deleted && path.includes("/feed?tail=1&")) return Response.json({ error: "deleted", code: "conversation_deleted" }, { status: 410 });
    if (loaded && !current.here?.absent && /\/feed\?tail=1&|\/interactions/.test(path)) return new Response("{}", { status: 503 });
    const body = path.includes("/feed") ? { items: path.includes(`/${encodeURIComponent(input.conversation)}/`) ? input.feed : [], plans: input.plans, watermark: input.now, ...(tray ? { tray } : {}) }
      : path.includes("/todos") ? { todos: input.todos }
      : path.includes("/sessions") ? { sessions: input.sessions }
      : path.includes("/interactions") ? { interactions: input.interactions }
      : /\/assistant(\?|$)/.test(path) ? { machine_id: "mac", main: input.main } : {};
    return new Response(JSON.stringify(body), { headers: { "Content-Type": "application/json" } });
  }));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});
afterEach(async () => {
  act(() => root.unmount());
  (await import("../../lib/tray-contents")).readTrayContents(current.input.conversation, []); // forgets what it read
  host.remove();
  reset();
  resetRoster();
  resetManagerChoice();
  const feed = getFeedState();
  for (const kept of [feed.feeds, feed.trays, feed.trayOver, feed.trayDeleted, feed.taskCards, feed.plans]) for (const id of Object.keys(kept)) delete kept[id];
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

const entry = (name: string) => host.querySelector<HTMLElement>(`[data-tray-entry="${name}"]`);
const number = (name: string) => Number(entry(name)?.querySelector("[data-tray-entry-count]")?.textContent ?? 0);

/** The rows the open tray draws, by key, in order. */
function drawnRows(): string[] {
  const list = host.querySelector("[data-tray-list]")!;
  const rows = [...list.querySelectorAll<HTMLElement>("[data-needs-row],[data-own-ask],[data-task-slot],[data-running-agent],[data-parked-group],[data-parked-task-row],[data-finished-row]")]
    .filter((el) => !el.parentElement!.closest("[data-needs-row],[data-task-slot],[data-parked-group],[data-finished-row]"));
  // a task handed out by a plan has the plan's slot
  const slot = (id: string) => id.startsWith("plan:") ? `task:${current.input.plans[id.split(":")[1]].tasks[Number(id.split(":")[2])].todo_id}` : id;
  return rows.map(({ dataset: d }) => d.needsRow ?? (d.ownAsk ? `card:${d.ownAsk}` : d.runningAgent ? `agent:${d.runningAgent}`
    : d.parkedGroup || d.parkedTaskRow ? `task:${d.parkedGroup || d.parkedTaskRow}` : d.finishedRow ? `task:${d.finishedRow}` : slot(d.taskSlot!)));
}

describe("the tray over the composer", () => {
  it.each(CASES)("%s", async (_, c) => {
    current = c;
    const { conversation, main, interactions } = c.input;
    vi.setSystemTime(new Date(c.input.now));
    await act(async () => { await refresh(); await refreshTodos(); });
    loaded = true;
    act(() => root.render(<AssistantActionBar conversation={conversation} />));
    await act(async () => loadFeed(conversation));
    if (c.here?.absent) {
      const { readTrayContents } = await import("../../lib/tray-contents"), { epoch, rev } = c.tray as { epoch: string; rev: number };
      act(() => readTrayContents(conversation, c.here!.absent!, { tray: `${epoch}:${rev}` }));
      await act(async () => { await vi.waitFor(() => expect(getFeedState().trayOver[conversation]).toEqual(expect.arrayContaining(c.here!.absent!))); });
    }
    for (const id of c.here?.answered ?? []) {
      act(() => endInteraction(id, { ix: interactions.find((ix) => ix.id === id)!, resolution: { behavior: "allow" } as never }));
    }
    await act(async () => { await vi.dynamicImportSettled(); });
    const { composer, ...expected } = c.expected;
    // the number on every entry first, as they stand side by side
    const numbers = Object.fromEntries(Object.keys(expected).map((name) => [name, number(ENTRIES[name as keyof typeof ENTRIES])]));
    expect(numbers).toEqual(Object.fromEntries(Object.entries(expected).map(([name, { n }]) => [name, n])));
    for (const [name, want] of Object.entries(expected) as [keyof typeof ENTRIES, Drawn][]) {
      const button = entry(ENTRIES[name]);
      if (!button) {
        expect([name, want.rows]).toEqual([name, []]);
        continue;
      }
      await act(async () => button.click());
      await act(async () => { await vi.dynamicImportSettled(); });
      await vi.waitFor(() => expect(host.querySelector("[data-tray-list]")).not.toBeNull());
      expect([name, drawnRows()]).toEqual([name, want.rows]);
      expect([name, [...host.querySelectorAll<HTMLElement>("[data-tray-unread]")].map((el) => el.dataset.trayUnread)]).toEqual([name, want.unread ?? []]);
      if (want.reads) await vi.waitFor(() => expect([...asked].sort()).toEqual([...want.reads!].sort()));
      await act(async () => button.click());
    }
    if (composer) {
      const s = getState(), feed = getFeedState();
      expect(decisionCards([], taskDecisionCards({ conversation, main, todos: s.todos, interactions: s.interactions, lookup: taskSessionLookup(s), feed: feed.feeds[conversation] ?? [], plans: feed.plans }))
        .map((card) => card.interaction.id)).toEqual(composer);
    }
  });

  it.each([
    ["tasks_whose_cards_the_hubs_list_leaves_out", "task:t-gone", "data-tray-lacking"],
    ["cards_plans_and_messages_the_hubs_lists_leave_out", "agent:mac/w-gone", "data-tray-unread"],
  ])("says that a row of %s may be handled already, and reads it again on Refresh", async (name, key, mark) => {
    current = CASES.find(([title]) => title === `tray/drawn.json ${name}`)![1];
    const { conversation } = current.input;
    vi.setSystemTime(new Date(current.input.now));
    await act(async () => { await refresh(); await refreshTodos(); });
    act(() => root.render(<AssistantActionBar conversation={conversation} />));
    await act(async () => loadFeed(conversation));
    await act(async () => { await vi.dynamicImportSettled(); });
    await act(async () => entry("needs")!.click());
    await act(async () => { await vi.dynamicImportSettled(); });
    if (mark === "data-tray-lacking") await act(async () => host.querySelector<HTMLElement>(`[data-needs-row="${key}"]`)!.click());
    const row = () => host.querySelector<HTMLElement>(`[${mark}="${key}"]`)!;
    await vi.waitFor(() => expect(row().textContent).toContain(t("assistant-tasks.tray_item_over")));
    expect(number("needs")).toBe(current.expected.needs_you.n);
    const reads = () => vi.mocked(fetch).mock.calls.filter(([url]) => String(url).includes("/interactions")).length, before = reads();
    await act(async () => row().querySelector("button")!.click());
    await vi.waitFor(() => expect(reads()).toBe(before + 1));
    // a task that waits for more than such a card says only that
    if (mark === "data-tray-lacking") {
      await act(async () => host.querySelector<HTMLElement>('[data-needs-row="task:t-gate"]')!.click());
      expect(host.querySelector('[data-tray-lacking="task:t-gate"]')).toBeNull();
    }
  });
});
