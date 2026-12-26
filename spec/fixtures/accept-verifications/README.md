# Accept all in the Needs you tray

`cases.json` says which finished tasks "Accept all" takes for the owner, on the web and in the iPhone app. Both leave out
what the hub would skip anyway (`dismissed` and `owner_approval` in
`server/internal/assistant/todo_accept_verifications.go`), so the number on the button is what gets accepted.

- `{"version": 1, "cases": [...]}`. `todo` is a to-do as `GET /api/v1/todos` lists it, in the main chat's tray.
- `item` is what Accept all sends for it to `POST /api/v1/todos/accept-verifications` (`todo_id`, and `asked_at` when it
  has a round); null: it is left as it is, for the owner to answer by itself.
- Left out: a round the owner chose Don't handle for (`decision_review.dismissal_id` for the latest review), a delivery
  that waits for the owner's approval (`unblock: "user"` on a pull request, a merge or something built and off), another
  conclusion than "done", and a closed task.
- Run: `web/src/lib/accept-verifications.fixture.test.ts` (`acceptAllItems`) and
  `apple/PersonaTests/AcceptAllVerificationsTests.swift` (`AcceptAllVerifications.request`).
- All data is made up.
