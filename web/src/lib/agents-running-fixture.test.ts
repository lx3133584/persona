// Which Agents run and which are only Recent (spec/fixtures/agents-running/README.md); the iPhone replays the same cases
// under every grouping of its list (apple/PersonaTests/AgentsRunningFixtureTests.swift).
import { describe, expect, it } from "vitest";
import fixture from "../../../spec/fixtures/agents-running/cases.json";
import { filterCounts } from "./agent-filter";
import { splitAgentSessions } from "./agent-groups";
import type { Machine, Session } from "./types";

const id = (s: Session) => `${s.machine_id}/${s.session_id}`;

describe("spec/fixtures/agents-running", () => {
  it.each(fixture.cases.map((c) => [c.name, c] as const))("%s", (_name, c) => {
    const { live, recent } = splitAgentSessions(c.input.sessions as unknown as Session[], c.input.machines as unknown as Machine[]);
    expect(live.map(id).sort()).toEqual([...c.expected.running].sort());
    expect(recent.map(id)).toEqual(c.expected.recent);
    expect(filterCounts(live, { spaces: [], sessions: [] }).working).toBe(c.expected.working);
  });
});
