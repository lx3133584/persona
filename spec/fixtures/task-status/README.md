# A task's status

`cases.json` says what one task's status is and the words for it: the hub's answer, the web's Tasks page, and the trays over the
composer on the web and in the Apple apps.

| Who | What it checks | Test |
| --- | --- | --- |
| Hub | `status` is what the Tasks API sends for the to-do (`phaseOf`, `idleOf`); `todo.view`, `todo.wait`, and the same status in `todo.task_phase` and `todo.task_idle`, what the to-do lists carry | `server/internal/assistant/task/projection` `TestTheTaskStatusCases` |
| Web | `words` are the Tasks page's (`taskStatusLabel`) in each language | `web/src/features/tasks/status.fixture.test.ts` |
| Web | the In progress tray's rows and their steps, the side panel's subtasks, and how a Finished row says it ended, have the same `words` from `todo.task_phase` and `todo.task_idle` (`todoTaskStatus`); without the two, from an older hub, a row says what the task's Agent is at | `web/src/views/assistant/TaskRows.status.fixture.test.tsx` |
| Web | so do the Persona reviewing and Finished trays, the side panel's tasks of a conversation and the title of a task's side panel | `web/src/views/assistant/TaskStatusPlaces.fixture.test.tsx` |
| Web | and the smaller lists: the sidebar's By to-do rows, a space's to-dos, the pickers that link to a task, Overview's follow-ups, a draft's task, a hand-over's tasks and the Needs you rows | `web/src/views/TaskStatusLists.fixture.test.tsx` |
| Web | the task board's overview rows and direction cards, which read `status` from the Tasks API | `web/src/modules/task-workspace/TaskWorkspaceStatus.fixture.test.tsx` |
| Apple apps | the tray over the composer, its subtasks and the to-do's page, which have the to-do, say the same `status` and `words` as the Tasks pages, which have `status` itself (`CoreTaskStatus`) | `apple/PersonaTests/TaskStatusFixtureTests.swift` |

- Each case has a `name`, the `todo` and the `sessions` of its Agents as the lists carry them, `status` (`phase`, and
  `idle` on an idle task when the hub says why) and `words` by language.
- `stored`: the execution state the hub keeps for the to-do. Without it the to-do is from before the hub kept one, and
  its status comes from its Agents alone.
- `clients`: cases of the same shape that no hub of this version sends, for the clients alone: a `task_phase` from a newer
  hub, which reads Unknown everywhere a status does.
- `steps`: the to-do's subtasks, each a `todo` with its `sessions` and `stored`. The hub reads the family once: `todo.view`
  is then the subtask's that leads the row, `status` the task's own, which a client cannot read from the view.
- `words.ja` is left out where the web's own pages have two Japanese words for the state (needs you, waiting): the apps
  say the one in docs/protocol/i18n.md "Agent states".
- A cancellation from before the hub stored when has no `cancelled_at`; its status is `cancelled` all the same, also
  while nobody has looked at it (`view.reason` is then `closed_unseen`).
- What the word leaves out of the Agent's state (a usage limit, a turn cut off, what a wait is for) is each client's own
  second line and mark, not here.
