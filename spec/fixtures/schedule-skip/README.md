# Skipping a scheduled task's next run

`cases.json` says when **Skip next run** and **Cancel skip** are offered, what a task's row says about its next run, and
what a tap on either sends and tells the owner (`docs/assistant/assistant.md`, "Skip one occurrence"). The web replays it
through Scheduled tasks (`web/src/views/assistant/Routines.skip.fixture.test.tsx`), the Apple apps through the page's
model and its words (`apple/PersonaTests/ScheduleSkipFixtureTests.swift`). Tasks are as `GET /assistant/tasks` lists them.

`states`: one task each.

- `offers`: `skip`, `cancel` or neither (`null`), and `at`, the occurrence it is about. `at` is the hub's own string: a
  time parsed and written again loses what is past the millisecond, and the hub takes the exact occurrence only.
- `says`: the row's line about the next run. `next`: when it runs. `will_skip`: the marked run, not a next run. `until`:
  when it ends, since the hub has no run before that. `off`, or `null` for no line.
- `coming_up`: whether it is listed under Up next.

`taps`: the owner opens the task's actions on `listed` and taps `tap`. With `meanwhile`, the page read the list again
while they were open. `answer` is the hub's reply (`unreachable`: none; `null`: it is never asked), and `after` is the
task it lists from then on (`null`: gone).

- `sent`: every request that changes a skip. There is never a second one, and never one for another occurrence.
- `notice`: `outdated` when the occurrence is no longer the one the owner saw, because its time came or it was changed
  elsewhere; `failed` when the change did not go through; `null` when it did.
- `offers` and `says`: the row afterwards.
