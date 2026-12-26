# Agents that run

`cases.json` says which Agents a list draws as running and which are only under **Recent (not running)**. An Agent whose
computer is offline does not run, whatever state it was last in; one the hub still counts under Needs you
(`view.counted`) stays where it is.

- `{"version": 1, "cases": [...]}`. `input.sessions` and `input.machines` are the hub's own objects.
- `expected.running`: the Agents listed as running, in any order; `expected.recent`: the others, the latest activity
  first; `expected.working`: what the Working filter counts. Agents are `<machine_id>/<session_id>`.
- Run: `web/src/lib/agents-running-fixture.test.ts` (`splitAgentSessions`, `filterCounts`) and
  `apple/PersonaTests/AgentsRunningFixtureTests.swift` (`AgentListProjection`, under every grouping that lists what runs).
- The two differ on purpose in what no case has: an Agent that ended goes under Recent on the web whatever runs, in the
  apps only while nothing does (`../agent-directory`); and a computer the hub does not list is offline to the web, not to
  the apps, whose list of computers can come after the Agents.
- All data is made up.
