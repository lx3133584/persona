// Which items each kind filter shows (spec/fixtures/inbox/kinds.json, and the `inbox_filter_` cases of filters.json): a bot in a group is
// a bot, not a group chat. The iPhone replays the same cases (apple/PersonaTests/InboxCountsFixtureTests.swift).
import { describe, expect, it } from "vitest";
import filters from "../../../spec/fixtures/inbox/filters.json";
import fixture from "../../../spec/fixtures/inbox/kinds.json";
import type { InboxItem } from "./inbox";
import { matches } from "./inbox-list";
import { KIND_FILTERS } from "./inbox-page";

const shown = (items: InboxItem[], f: { source: string; kind: string; query: string }) => items.filter((it) => matches(it, f)).map((it) => it.id);

describe("spec/fixtures/inbox/kinds.json", () => {
  it("is the inbox_kinds operation", () => expect(fixture.operation).toBe("inbox_kinds"));
  it.each(fixture.cases.map((c) => [c.name, c] as const))("%s", (_name, c) => {
    const items = c.input.items as unknown as InboxItem[];
    expect(KIND_FILTERS.map((f) => f.key)).toEqual(c.expected.order);
    for (const [kind, ids] of Object.entries(c.expected.ids)) expect(shown(items, { source: "", kind, query: "" }), kind).toEqual(ids);
  });
});

describe("spec/fixtures/inbox/filters.json", () => {
  it.each(filters.cases.filter((c) => c.name.startsWith("inbox_filter_")).map((c) => [c.name, c] as const))("%s", (_name, c) => {
    const { source, kind, query } = c.input.settings;
    expect(shown(c.input.items as unknown as InboxItem[], { source, kind, query }).sort())
      .toEqual(c.expected.groups.flatMap((g) => g.rows.map((r) => r.id)).sort());
  });
});
