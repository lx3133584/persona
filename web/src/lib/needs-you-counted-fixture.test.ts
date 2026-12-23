import { describe, expect, it } from "vitest";
import fixture from "../../../spec/fixtures/needs-you-counted/cases.json";
import { filterCounts, matchesFilter } from "./agent-filter";
import type { AgentMutes } from "./agent-groups";
import { waitingAgents } from "./manager-attention";
import { stateCounts } from "./sessions";
import type { Interaction, Session } from "./types";

// Every place that shows the Agents needing the user reads the hub's `counted` (spec/fixtures/needs-you-counted/README.md); the
// iPhone replays the same cases in apple/PersonaTests/AgentsNeedsYouFixtureTests.swift.
describe("the Agents the hub counts (spec/fixtures/needs-you-counted)", () => {
  it.each(fixture.cases.map((c) => [c.name, c] as const))("%s", (_name, c) => {
    const sessions = c.input.sessions as Session[];
    const cards = c.input.interactions as unknown as Interaction[];
    const mutes: AgentMutes = c.input.mutes ?? { sessions: [], spaces: [] };
    const known = (c as { known_differences?: { web?: { filter: number } } }).known_differences?.web;
    expect(waitingAgents({ default: "assistant", managers: [] }, sessions, cards, mutes)).toEqual(c.expected.needs_you ? { assistant: c.expected.needs_you } : {});
    if (sessions.every((s) => s.view)) expect(stateCounts(sessions, cards).badge).toBe(c.expected.needs_you);
    expect(filterCounts(sessions, mutes).needs).toBe(known?.filter ?? c.expected.needs_you);
    const listed = sessions.filter((s) => matchesFilter(s, "needs", mutes)).map((s) => `${s.machine_id}/${s.session_id}`);
    if (known) expect(listed).toHaveLength(known.filter);
    else expect(listed).toEqual(c.expected.agents);
  });
});
