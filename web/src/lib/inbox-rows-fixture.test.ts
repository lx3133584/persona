// What an Inbox row is filed under and tagged with (spec/fixtures/inbox/rows.json): a mention keeps its tag once it is
// read, and what lark-cli sent is Lark's. The iPhone replays the same cases (apple/PersonaTests/InboxCountsFixtureTests.swift).
import { describe, expect, it } from "vitest";
import fixture from "../../../spec/fixtures/inbox/rows.json";
import { t } from "../i18n";
import type { InboxItem } from "./inbox";
import { groupBySource } from "./inbox-groups";
import { kindLabel } from "./inbox-list";
import { connectorSources } from "./inbox-page";

const TAGS: Record<string, string> = { at_me: t("lib-inbox.kind_at_me"), at_all: t("lib-inbox.kind_at_all") };

describe("spec/fixtures/inbox/rows.json", () => {
  it("is the inbox_rows operation", () => expect(fixture.operation).toBe("inbox_rows"));
  it.each(fixture.cases.map((c) => [c.name, c] as const))("%s", (_name, c) => {
    const items = c.input.items as unknown as InboxItem[];
    for (const [id, tag] of Object.entries(c.expected.tags)) {
      expect(kindLabel(items.find((it) => it.id === id)!), id).toBe(tag ? TAGS[tag] : undefined);
    }
    expect(groupBySource(items, [], (account) => account).map((g) => ({ key: g.key, ids: g.items.map((it) => it.id) }))).toEqual(c.expected.groups);
    expect(connectorSources(items).map((s) => s.id)).toEqual(c.expected.connectors);
  });
});
