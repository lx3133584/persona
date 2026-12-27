# A task's page: its linked Agents and a question put off

`cases.json` says what the page of one task shows of the Agents linked to it, when it offers Hand to Agent, when it says that its
question was put off with Later, and how its subtasks stand.

| Who | What it checks | Test |
| --- | --- | --- |
| Web | the task's page: the rows of the linked Agents and their state words, Hand to Agent, the notice and what its Show now sends | `web/src/views/tasks/TaskDetailView.fixture.test.tsx` |
| Web | the subtasks' progress over the task's title | `web/src/modules/task-workspace/task-subtasks.fixture.test.tsx` |
| Apple app | what the task's page and the to-do's page are drawn from (`TaskLinkedAgents`, `CoreTaskDetailView.offersHandOff`, `TodoItem.activeDecisionLater`, `TasksDiscovery.keepsLater`, `SubtaskProgress`) | `apple/PersonaTests/TaskDetailFixtureTests.swift` |

`agents`: each case has the `task` as the Tasks API sends it, the `sessions` the client has and the pending `cards`, and

- `active`: the Agents still there, each with its `state`, in the order they were linked, which is the web's. The app puts the
  ones that wait for the owner first; the rest keep this order.
- `ended`: those whose session was archived (its row in `sessions` says so) or that the hub no longer has. Neither client has a
  row of them: both ask the hub by id (`web/src/views/tasks/ended-agents.ts`, `LinkedAgentRows.swift`) and list them with the
  past ones. An Agent with no row that is not here was not read, or the read failed: it stays in `active`, as `unknown`.
- `past`: the ones let go of, stopped, ended, or (on a closed task) not at work any more.
- `first`: the one the web's Open goes to.
- `hand_over`: whether a client that may write offers Hand to Agent: on an open task with no Agent still there, or once the hub
  says that nobody is on it (`idle.reason` `stopped`) and none works or waits for the owner (`attended`,
  `web/src/views/tasks/task-linked-agents.ts`; `TaskLinkedAgents.attended`). So an Agent that stopped on a model error does not
  stand in the way then, and one that ended never does. The web has Open in its place while somebody is on the task.

`later`: each case has what the Tasks API sends of the task's question, and `shows`: whether the page says it was put off. The
hub decides when a Later is over, by leaving `decision_later` out; a client does not compare the time.

`show_now`: whether the notice on the Tasks page has Show now for a task of the manager `assistant`, by the hub's `features` and
the `managers` roster. The task's own manager says it (`tasks_decision_later_v1`), not the hub's word for all of them.

`subtasks`: each case has the task's direct subtasks as `GET /api/v1/modules/task-workspace/hierarchy/{id}` sends them
(`child_items`), and `shows`: how many ended, done or cancelled (`done`), of how many (`total`), and how many of the others need
the owner; null for a task without any, whose page says nothing. The hub has no such count on that route, so each client makes it.
