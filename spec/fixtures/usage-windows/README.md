# Subscription usage fixtures

All names, numbers and times are made up. Each file is replayed by every side that has a rule of its own.

## Remaining / Used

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

## Which accounts and which window

`accounts.json` pins what each place shows of an answer read at `now` (`docs/server/usage-windows.md`, "The window to look
at"). A scene's `accounts` are the answer; the rest is what must come of it, by account ID:

- `tightest`: the one window to look at (its index, what is left, its tone, whether it is paused, its reset); null when the
  account has none now. The hub marks it. The clients are checked with the mark and without it, as an older hub answers.
- `sidebar`: what the foot of the sidebar says when it shows only what needs a look, in order.
- `resources`: the accounts of the Resources page, the tightest first and out-of-date ones last. `overview`: the first
  account Overview names, with the reset of the window its percentage is of.
- `cards`: the provider cards, their accounts in order, and the saved readings that are not counted. `shown`: the windows a
  card lists where that is the point of the scene.
- `resets` (outside the scenes): how the time to a reset is written in Simplified Chinese, and the numbers of the timeline's
  short label. Times without a zone are the reader's own.

Run: `cd server && go test ./internal/devices/ -run TestUsageAccountsFixture`, `cd web && npx vitest run
src/views/usage-accounts-fixture.test.tsx` and, on Apple, `UsageAccountsFixtureTests` in `PersonaTests`.

## How an account is used, and its seat

`seats.json` pins what a card says of an account beside its windows, read at `now` in `timezone`, in Simplified Chinese
(`docs/server/usage-windows.md`, "Antigravity accounts in use" and the quota board). A scene's `accounts` are the answer;
`says` is what each one's card has, by account ID, and what is left out there must not be on it:

- `use`: the state its dot shows and the line beside it. `seat`: the state and the words of its badge. `credits`: the badge
  of the resets it has left. `selected`: the computers its seat is picked on.
- `missing`: a row, with why, for each window the board says the account does not have.

Run: `cd web && npx vitest run src/views/usage-seats-fixture.test.tsx` and, on Apple, `UsageSeatsFixtureTests` in
`PersonaTests`.

## A launcher's one number

`launchers.json` pins the window picked for a launcher (`docs/integrations/launchers.md`, "Quota"):

- `reports`: gateway reports with their `weekly` (beside a launcher where one is chosen) and `tightest` (Settings) window.
- `subscriptions`: the week of a launcher without a gateway, from `accounts` as read on `machine`; null when it could be
  more than one account's, or none.
- `models`: a launcher's model list with quotas used up, and the words beside each model that cannot be picked. `typed`:
  whether a model ID typed for a new agent can be started: one the list has as used up can't, one it lacks can.

Run: `go test ./internal/quota/ -run TestShownFixture`, `go test ./internal/devices/ -run TestLauncherSubscriptionFixture`,
`npx vitest run src/views/launcher-quota-fixture.test.tsx` and, on Apple, `LauncherQuotaFixtureTests`.
