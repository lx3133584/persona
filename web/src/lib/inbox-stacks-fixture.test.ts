// Which open items share a row (spec/fixtures/inbox/stacks.json): the filters first, then one row per chat in Needs you and FYI. The page's
// own drawing of the same cases is in views/inbox/InboxStacks.fixture.test.tsx, and the iPhone replays them in
// apple/PersonaTests/InboxStacksFixtureTests.swift.
import { describe, expect, it } from "vitest";
import fixture from "../../../spec/fixtures/inbox/stacks.json";
import type { InboxItem } from "./inbox";
import { chatStacks } from "./inbox-groups";
import { sections } from "./inbox-list";

describe("spec/fixtures/inbox/stacks.json", () => {
  it("is the inbox_stacks operation", () => expect(fixture.operation).toBe("inbox_stacks"));
  it.each(fixture.cases.map((c) => [c.name, c] as const))("%s", (_name, c) => {
    const { tiers } = sections(c.input.items as unknown as InboxItem[], c.input.filter);
    const got = Object.fromEntries(Object.entries(tiers).filter(([, list]) => list.length).map(([tier, list]) => {
      const stacks = tier === "action" || tier === "fyi" ? chatStacks(list) : undefined;
      const rows = list.filter((it) => (stacks?.get(it)?.items[0] ?? it) === it).map((it) => (stacks?.get(it)?.items ?? [it]).map((m) => m.id));
      return [tier, { count: list.length, rows }];
    }));
    expect(got).toEqual(c.expected.sections);
  });
});
