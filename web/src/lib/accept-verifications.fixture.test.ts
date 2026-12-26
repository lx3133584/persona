// Replays spec/fixtures/accept-verifications/cases.json: which finished tasks Accept all takes for the owner. The iPhone app
// replays the same cases (AcceptAllVerificationsTests.swift).
import { describe, expect, it } from "vitest";
import fixture from "../../../spec/fixtures/accept-verifications/cases.json";
import { acceptAllItems, type AcceptVerificationItem } from "./accept-verifications";
import type { Todo } from "./todos";

const cases = fixture.cases as unknown as { name: string; todo: Todo; item: AcceptVerificationItem | null }[];

describe("what Accept all takes (spec/fixtures/accept-verifications)", () => {
  it.each(cases)("$name", ({ todo, item }) => {
    expect(acceptAllItems([{ todo }])).toEqual(item ? [item] : []);
  });

  it("takes the same ones from a whole tray, in its order", () => {
    expect(cases.filter((c) => c.item).length).toBeGreaterThan(4);
    expect(cases.filter((c) => !c.item).length).toBeGreaterThan(5);
    expect(acceptAllItems(cases)).toEqual(cases.flatMap((c) => c.item ?? []));
  });
});
