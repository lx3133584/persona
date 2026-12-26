// Replays spec/fixtures/kb-recent/cases.json: which entries of the knowledge base count as added or changed in the last day.
// The iPhone app replays the same cases (KBStatsTests.swift); Knowledge.fixture.test.tsx has them on the page.
import { describe, expect, it } from "vitest";
import fixture from "../../../spec/fixtures/kb-recent/cases.json";
import { KB_KINDS, recentEntries, type KBEntry } from "./kb";

describe("the knowledge base's last day (spec/fixtures/kb-recent)", () => {
  it.each(fixture.cases)("$name", ({ lists, count, newest }) => {
    expect(Object.keys(lists)).toEqual([...KB_KINDS]);
    const recent = recentEntries(Object.values(lists).flat() as KBEntry[], Date.parse(fixture.now));
    expect(recent).toHaveLength(count);
    expect(recent.map((e) => `${e.kind}/${e.id}`)).toEqual(newest);
  });
});
