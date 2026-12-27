# Machine status fixtures

What a computer's card says when something is wrong with it, and which cards come first, on the web's and the iPhone app's
Machines page. The web's rules are the reference (`web/src/lib/machine-alerts.ts`, `machine-connection-state.ts`,
`machine-deploy.ts`).

- `{"version": 1, "now": "…", "cards": [...], "order": {...}}`. `now` is the time the records are read at.
- A card's input: `machine` (an object of `GET /api/v1/machines`), and where the case needs them `metrics` (its entry of
  `GET /api/v1/metrics`; `online: false` beside `latest` is a node that stopped sending values), `launchers` (records of
  `GET /api/v1/launchers/health`), `needs_you` (Agents there that wait for the user) and `manager_offline` (its assistant
  is away).
- `want.returning`: the card says it is waiting for the computer to come back, not that it is offline. `want.reconnect`:
  it offers Reconnect. `want.update_row`: the update has its row; `want.update_failed`: the row says the update failed.
- `want.awaits_you`, only where it is true: the computer has joined and waits for the owner to say it is theirs, and the
  card's state says that, not Online.
- `want.memory`, where there is one: the percent the memory tag says (`mem_used` of `mem_total`, or of the computer's
  memory where the values have no total). `want.chips`: the alert tags' kinds, in order. `want.launchers_failing`: how many launchers count as failing at `now`.
- `want.concern`: what ranks the card (`pending`, `offline`, `critical`, `warning`, `needs_you`, `mismatch`, null).
  `order.hub` names the cards in the hub's order, `order.page` in the page's.
- An update that never ends: the server gives it up after its wait for the node, clears the stage and sets
  `deploy_error`, so the card is offline with a failed update (`it never came back, and the hub gave the update up`).
  Neither client keeps a time of its own.
- Run: `web/src/views/Machines.fixture.test.tsx` (the page itself), `web/src/views/MachineStatusPlaces.fixture.test.tsx`
  (`want.returning` in every other place of the web that says a computer's state) and
  `apple/PersonaTests/MachineStatusFixtureTests.swift`.
- All data is made up.
