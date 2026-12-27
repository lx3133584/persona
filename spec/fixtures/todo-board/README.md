# To-do v2 read fixtures

Go and Web read the same `cases.json` (#18465). Each case captures the parts of the HTTP response the v2 consumers need.
Timestamps, identifiers and repository names are synthetic and fixed.

- `folded_goal` includes a goal, two direct children and one nested child. The manager supplies the display order and
  the goal's direct-child progress. Go builds the board from the projected rows and Web renders the same membership.
- `closed_history` contains the bounded list, a continuation page and the final eligible row. The complete board
  counts all three closed rows while the client walks the per-manager cursor.
- `merged_managers` supplies each manager's reply and the expected combined response. Each input board is also the
  expected value under `boards_by_manager`. Two repositories have pull request 123. The case also pins a decision
  group response and a signed count delta with its base revision.
- `future_enums` feeds a newer manager's enum values to both clients. Go preserves their strings and Web uses its
  existing fallback presentation. The schema checker validates current producer samples.

The wire definitions are in [todo-board.schema.json](../../../schema/wire/todo-board.schema.json) and
[todo-wait.schema.json](../../../schema/wire/todo-wait.schema.json).

## workspace.json

Where the task board puts each open task, by direction and by status, from the board the hub answers with
`include_open_children=true`. An open child is an entry of its own in its own section; a finished or cancelled child is
only among its direction's `todo_ids` and its parent's `folded_child_ids`, and is no open task.

- `input.tasks` are the tasks (`section` is the board's section key); `input.board` is what the hub answers for them,
  held to the projection by `TestProjectWritesTheSharedWorkspaceBoards`
  (`server/internal/assistant/task/workspace/shared_board_test.go`), which prints the board when it differs.
- `expected.directions` lists each direction with an open task and its open tasks in the hub's order (`id` is empty for
  tasks in no direction); `expected.sections` the same by status.
- `expected.outline` is the board by direction as both clients draw it: tasks in no direction first, then the directions in
  the hub's order, each task under its open parent in the same direction (`depth` 1, 2, …), siblings in the hub's order.
- Run: `theBoardShowsTheSharedCases` in `apple/PersonaTests/TaskWorkspaceBoardTests.swift` and
  `web/src/modules/task-workspace/workspace-board-fixture.test.tsx`. Both answer the case's board only to a request that
  asks for open children.
