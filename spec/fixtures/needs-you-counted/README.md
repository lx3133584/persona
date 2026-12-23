# Agents the hub counts

On a hub that sends each Agent's view (`agent_view`), whether an Agent counts under Needs you is the hub's to say
(`Session.view.counted`), and no client works it out again. These cases pin that every place on a client reads it: the
list under the Needs you filter, the filter's number, the section and the Agents badge. What makes an Agent count is
`spec/fixtures/needs-you`, which the hub's own tests replay.

A hub from before `agent_view` sends no `view`. The client then decides, and every place still decides alike: a muted
Agent (or one in a muted space) and a quiet task's do not count, and one whose mute the client cannot see does. A waiting
Agent that does not count keeps its row in the list, where it is opened and answered.

- `{"version": 1, "cases": [...]}`. `input` has the hub's wire objects, `sessions` (each with its `view`) and
  `interactions` (the pending cards), and `mutes` as the hub's pins give them.
- `expected.needs_you` is the number each place shows; `expected.agents` the Agents each lists,
  `<machine id>/<session id>` in the input's order (compare the section without its order: it goes oldest first).
- `mutes` is `null` where the client has not read them. `known_differences.web.filter` is what the web's Needs you filter
  shows today on a hub without views, where it differs from its badge.
- Run: `testEveryPlaceReadsTheHubsCount` in `apple/PersonaTests/AgentsNeedsYouFixtureTests.swift` and
  `web/src/lib/needs-you-counted-fixture.test.ts`.
- All data is made up.
