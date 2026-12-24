# A task's status

`cases.json` says what one task's status is and the words for it: the hub's answer and the web's Tasks page.

| Who | What it checks | Test |
| --- | --- | --- |
| Hub | `status` is what the Tasks API sends for the to-do (`phaseOf`, `idleOf`); `todo.view`, `todo.wait`, and the same status in `todo.task_phase` and `todo.task_idle`, what the to-do lists carry | `server/internal/assistant/task/projection` `TestTheTaskStatusCases` |
| Web | `words` are the Tasks page's (`taskStatusLabel`) in each language | `web/src/features/tasks/status.fixture.test.ts` |
| Apple apps | the tray over the composer, its subtasks and the to-do's page, which have the to-do, say the same `status` and `words` as the Tasks pages, which have `status` itself (`CoreTaskStatus`) | `apple/PersonaTests/TaskStatusFixtureTests.swift` |

- Each case has a `name`, the `todo` and the `sessions` of its Agents as the lists carry them, `status` (`phase`, and
  `idle` on an idle task when the hub says why) and `words` by language.
- `stored`: the execution state the hub keeps for the to-do. Without it the to-do is from before the hub kept one, and
  its status comes from its Agents alone.
- `steps`: the to-do's subtasks, each a `todo` with its `sessions` and `stored`. The hub reads the family once: `todo.view`
  is then the subtask's that leads the row, `status` the task's own, which a client cannot read from the view.
- `words.ja` is left out where the web's own pages have two Japanese words for the state (needs you, waiting): the apps
  say the one in docs/protocol/i18n.md "Agent states".
- The web's tray is not here: its status column says what the task's Agent is doing, not the task's status.
