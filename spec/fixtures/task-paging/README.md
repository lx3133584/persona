# Task lists longer than a page

What a client still has of a long task list after paging to its end, and that every open task on the board has its title.

| Who | What it checks | Test |
| --- | --- | --- |
| Web | the list's cache as its pages are appended, and the titles the board reads for tasks no list has | `web/src/modules/task-workspace/task-paging.fixture.test.tsx` |
| Apple app | `CoreTasksStore` paged to the end, that the list stays where it stands while it reads on, and `TasksKernelSession.hydrateWorkspaceTasksIfNeeded` | `apple/PersonaTests/TaskPagingFixtureTests.swift` |

The cases say how many tasks there are, not the tasks: `todo_1`, `todo_2`, … in the hub's order, titled "Task 1", "Task 2", ….

- `list`: `total` tasks of `filter`, `page` at a time. `expected.rows` is how many the client has once no page is left, `first`
  and `last` the two ends. No row leaves the list for having been read long ago.
- `titles`: a board of `open` tasks while the client's own list has none of them. `expected.titled` is how many have a title
  once the client has read what it needs. The web asks for each task, the app for the open list, `page` at a time (the most the
  hub gives, `server/internal/assistant/todolist/page_cursor.go`).
