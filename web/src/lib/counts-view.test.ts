// @vitest-environment jsdom
// Replay the shared kept-view contract and check the Web surface scope and old-hub fallback.
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { beforeEach, describe, expect, it } from "vitest";
import { agentsNeedsYouCountState, currentCountsHub, parseCountsView, readCountsViews, reduceCountsViews, writeCountsViews, type CountsViewEvent, type KeptCountsViews } from "./counts-view";
import { countsEpoch, type CountsView } from "./counts-wire";

interface KeptRow { hub: string; manager: string; view: CountsView }
interface FixtureCase {
  name: string;
  given: { kept: KeptRow[] };
  when: { event: string; hub: string; manager?: string; view?: CountsView };
  then: { kept: KeptRow[]; totals: Record<string, number> };
}
const fixture = JSON.parse(readFileSync(join(__dirname, "../../../spec/fixtures/counts/views.json"), "utf8")) as { cases: FixtureCase[] };

const keepRows = (rows: readonly KeptRow[]): KeptCountsViews => {
  const kept: KeptCountsViews = {};
  for (const row of rows) (kept[row.hub] ??= {})[row.manager] = row.view;
  return kept;
};
const rowsOf = (kept: KeptCountsViews): KeptRow[] => Object.entries(kept).flatMap(([hub, managers]) =>
  Object.entries(managers).map(([manager, view]) => ({ hub, manager, view }))).sort((a, b) => a.hub.localeCompare(b.hub) || a.manager.localeCompare(b.manager));

const view = (n: number, rev = 1, epoch = "epoch"): CountsView => ({
  epoch: countsEpoch(epoch), rev, as_of: 1795593605000, build: "test", counts: { agents_needs_you: { n, more: n } }, totals: { agents_needs_you: n },
});
const hub = currentCountsHub();
const kept = (entries: Record<string, CountsView>): KeptCountsViews => ({ [hub]: entries });
const managers = [
  { id: "assistant", online: true, counts_view: true },
  { id: "m-two", online: true, counts_view: true },
  { id: "m-offline", online: false, counts_view: true },
];
const views = kept({ assistant: view(2), "m-two": view(3), "m-offline": view(4) });

describe("the shared kept counts views", () => {
  it("replays every views.json case, including its totals", () => {
    expect(fixture.cases.length).toBeGreaterThan(0);
    for (const c of fixture.cases) {
      const event = (c.when.event === "arrived" ? { ...c.when, view: c.when.view! } : c.when) as CountsViewEvent;
      const actual = reduceCountsViews(keepRows(c.given.kept), event);
      expect(rowsOf(actual), c.name).toEqual(c.then.kept);
      const totals: Record<string, number> = {};
      for (const { view: keptView } of rowsOf(actual)) {
        for (const id of ["agents_needs_you", "todos_needs_you", "persona_cards"] as const) {
          const n = keptView.counts[id]?.n;
          if (n !== undefined) totals[id] = (totals[id] ?? 0) + n;
        }
      }
      expect(totals, c.name).toEqual(c.then.totals);
    }
  });

  it("drops an explicitly unavailable manager without treating a null view as zero", () => {
    expect(reduceCountsViews(views, { event: "arrivedEmpty", hub, manager: "assistant" })).toBe(views);
    expect(reduceCountsViews(views, { event: "unavailable", hub, manager: "assistant" })).toEqual(kept({ "m-two": view(3), "m-offline": view(4) }));
  });
});

describe("Agents badge scope and fallback", () => {
  it("adds every manager for the unscoped badge and one manager for a scoped badge", () => {
    expect(agentsNeedsYouCountState(views, hub, ["counts_view"], { managers })).toBe(9);
    expect(agentsNeedsYouCountState(views, hub, ["counts_view"], { managers }, "m-two")).toBe(3);
    expect(agentsNeedsYouCountState(views, hub, ["counts_view"], { managers }, "m-offline")).toBe(4);
  });

  it("uses the fallback for an old hub, an old manager, an unknown roster, or a missing view", () => {
    expect(agentsNeedsYouCountState(views, hub, [], { managers })).toBeUndefined();
    expect(agentsNeedsYouCountState(views, hub, ["counts_view"], null)).toBe("pending");
    const old = managers.map((m) => m.id === "m-two" ? { ...m, counts_view: undefined } : m);
    expect(agentsNeedsYouCountState(views, hub, ["counts_view"], { managers: old })).toBeUndefined();
    expect(agentsNeedsYouCountState(views, hub, ["counts_view"], { managers: old }, "m-two")).toBeUndefined();
    expect(agentsNeedsYouCountState(views, hub, ["counts_view"], { managers: old }, "assistant")).toBe(2);
    expect(agentsNeedsYouCountState(kept({ assistant: view(2) }), hub, ["counts_view"], { managers })).toBeUndefined();
    expect(agentsNeedsYouCountState(kept({ assistant: view(2) }), hub, ["counts_view"], { managers }, "assistant")).toBe(2);
  });
});

describe("browser persistence", () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem("persona.token", "synthetic-counts-token");
  });

  it("restores only valid views, scoped to the credential, and removes an empty record", () => {
    writeCountsViews(views);
    expect(readCountsViews()).toEqual(views);
    const keys = Array.from({ length: localStorage.length }, (_, i) => localStorage.key(i)!).filter(Boolean);
    const key = keys.find((k) => k.endsWith(":counts-view-v1"))!;
    expect(key).not.toContain("synthetic-counts-token");
    localStorage.setItem(key, JSON.stringify({ [hub]: { good: view(5), bad: { epoch: "", rev: -1 } } }));
    expect(readCountsViews()).toEqual(kept({ good: view(5) }));
    writeCountsViews({});
    expect(localStorage.getItem(key)).toBeNull();
  });

  it("rejects malformed socket values", () => {
    expect(parseCountsView(view(1))).toEqual(view(1));
    expect(parseCountsView(null)).toBeUndefined();
    expect(parseCountsView({ ...view(1), rev: -1 })).toBeUndefined();
    expect(parseCountsView({ ...view(1), counts: { agents_needs_you: { n: -1 } } })).toBeUndefined();
    expect(parseCountsView({ ...view(1), counts: { persona_cards: { n: "2" } } })).toBeUndefined();
  });
});
