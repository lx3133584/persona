# The scheduled task list

`cases.json` says what a scheduled task is called, how its interval and its end time are said, which tasks a tag keeps on
the list, which ones are listed as coming up, how its last run ended, and what a save leaves a task's tags as
(`docs/assistant/assistant.md`, "Scheduled tasks"). The web replays it through Scheduled tasks and the task editor
(`web/src/views/assistant/Routines.list.fixture.test.tsx`), the Apple apps through the page's model, the editor's state and
their words (`apple/PersonaTests/ScheduleListFixtureTests.swift`), and the hub replays `writes`
(`TestTaskTagsWritesFixture`). Tasks are as `GET /assistant/tasks` lists them, and `says` is in Simplified Chinese where it
is not one of the words below.

- `titles`: the name of a task: its title, else the first line of its prompt with something on it, else what kind of task
  it is. With `prompt_selections` the skills and files picked for it come before its words and are not part of them.
- `intervals`: the rule of an interval task of `every_minutes`.
- `rows`: the lines of a row about when the task runs, in order: `until`, when it ends; then `next`, its next run, or
  `will_skip` or `off` in its place. An end with no run left before it is said once.
- `ends`: an end `days` calendar days from today at 18:00, past ones included.
- `filters`: `offers` are the tags above the list and `choose` the one the owner taps ("" for All, or one a task had when
  it was tapped). `active` is the one in effect and `lists` the ids left, repeating tasks before one-offs.
- `coming_up`: the tasks named as the next Persona does on its own, soonest first: three at most, wherever they are listed.
- `last_runs`: how a task's last run ended, from the task and the `runs` of `GET /assistant/runs`: `quiet` (it had
  nothing to report), `owner_skipped`, `skipped`, `succeeded` or `failed`, and null for a task that never ran. `at` is the
  time shown, and `error`, on a failed one, why. Its newest run in the history says all of it, unless the task itself knows
  a later one. Each client has its own words for them.
- `writes`: the owner writes `typed`, one tag a line, over the `saved` tags (`null`: only something else is changed), and
  the task then has the tags in `keeps`. `refused` says why the hub does not take them: `too_many` or `too_long`.
