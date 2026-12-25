# A task's page: its linked Agents and a question put off

`cases.json` says what the page of one task shows of the Agents linked to it, when it offers Hand to Agent, and when it says that
its question was put off with Later.

| Who | What it checks | Test |
| --- | --- | --- |
| Web | the task's page: the rows of the linked Agents and their state words, Hand to Agent, the notice and what its Show now sends | `web/src/views/tasks/TaskDetailView.fixture.test.tsx` |
| Apple app | what the task's page and the to-do's page are drawn from (`TaskLinkedAgents`, `CoreTaskDetailView.offersHandOff`, `TodoItem.activeDecisionLater`, `TasksDiscovery.keepsLater`) | `apple/PersonaTests/TaskDetailFixtureTests.swift` |

`agents`: each case has the `task` as the Tasks API sends it, the `sessions` the client has and the pending `cards`, and

- `active`: the Agents still there, each with its `state`, in the order they were linked, which is the web's. The app puts the
  ones that wait for the owner first; the rest keep this order.
- `past`: the ones let go of, stopped, or (on a closed task) not at work any more.
- `first`: the one the web's Open goes to.
- `hand_over`: whether a client that may write offers Hand to Agent.

`later`: each case has what the Tasks API sends of the task's question, and `shows`: whether the page says it was put off. The
hub decides when a Later is over, by leaving `decision_later` out; a client does not compare the time.

`show_now`: whether the notice on the Tasks page has Show now for a task of the manager `assistant`, by the hub's `features` and
the `managers` roster. The task's own manager says it (`tasks_decision_later_v1`), not the hub's word for all of them.

Not here, because the web does not do it yet: an Agent that stopped on a model error, and one that was archived or that the hub no
longer has, stand in the way of Hand to Agent on the web although the hub says that nobody is on the task (`idle.reason`
`stopped`). The app goes by the hub's word (`TaskLinkedAgents.attended`, `anAgentThatIsGoneDoesNotStandInTheWay`).
