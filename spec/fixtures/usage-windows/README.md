# Subscription usage fixtures: Remaining / Used

`percent-scale.json` pins what one hub answer looks like on the two scales the quota views offer (#14690, #26051;
`docs/server/usage-windows.md`, "Provider cards and the reset timeline"), so the web and iOS show the same number, colour
and bar for the same account.

- `accounts` is a `GET /api/v1/usage/windows` answer read at `now`. All names and numbers are made up.
- A case names an account's window. `tone` is the colour of its bar and number (`calm`, `caution`, `danger`): it follows the
  headroom above the protection line, so it is the same on both scales. `paused`: what is left has reached that line, and
  the row says Paused, on both scales, beside whatever it says of the pace. `stale`: the reading is out of date; the
  number is drawn neutral, not in the tone, and no pace is judged from it.
- `remaining` and `used` give, for each scale, the number written (`shown`) and, as percentages from the bar's leading edge,
  where the fill ends (`fill`), where an even pace is marked (`pace`) and where the protection line is (`protect`, absent
  without one).
- An account with no window (a prepaid balance) has no case: it has an amount, never a percentage.
- Run: `cd web && npx vitest run src/views/usage-percent-scale-fixture.test.tsx` and, on Apple, `UsagePercentScaleTests` in
  `PersonaTests`. `MOCK_USAGE=scale python3 scripts/mock/mock_hub.py` serves the accounts, moved to the present.
