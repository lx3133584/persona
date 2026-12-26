import { describe, expect, it } from "vitest";
import fixture from "../../../spec/fixtures/needs-you/cases.json";
import { foldRows } from "./folded-rows";
import { waitingAgents } from "./manager-attention";
import type { Interaction, Session } from "./types";

// A child session's card goes under the agent the hub folds it under, and that agent's mute settles it
// (spec/fixtures/needs-you/README.md): the web's own count, for a hub that sends none. The hub's manager and the iPhone
// replay the same cases (fleetcountadapt/needs_you_test.go, apple/PersonaTests/AgentsNeedsYouFixtureTests.swift). A side
// session's cards are left to them: the store folds sides before it counts (lib/side-fold.ts).
const cases = fixture.cases.filter((c) => c.input.interactions.some((ix) => "folded_under" in ix)
  && !c.input.sessions.some((s) => "folded_as" in s && s.folded_as === "side"));

describe("a child session's card counts for its parent (spec/fixtures/needs-you)", () => {
  it("has the muted parent's and the unmuted one's cases", () => {
    expect(cases.map((c) => c.name)).toEqual(expect.arrayContaining([
      "a_muted_agents_childs_card_is_a_row_but_not_on_the_badge",
      "childrens_cards_count_once_under_an_agent_that_does_not_wait",
    ]));
  });

  it.each(cases.map((c) => [c.name, c] as const))("%s", (_name, c) => {
    const sessions = foldRows(c.input.sessions as unknown as Session[]);
    const cards = c.input.interactions as unknown as Interaction[];
    const waiting = waitingAgents({ default: "assistant", managers: [] }, sessions, cards, c.input.mutes);
    expect(waiting).toEqual(c.expected.badge ? { assistant: c.expected.badge } : {});
  });
});
