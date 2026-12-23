# Leader conversation timeline fixtures

What a direction's leader conversation shows in its Focused view, the same on the web and on the iPhone: which rounds and
cards join into one row, and which stay out because they are the owner's. The rules are in
[assistant.md](../../../docs/assistant/assistant.md#background-rounds), "Leader conversations: Focused and Full log".
Change a rule on one client and the other client's tests fail until it follows.

| File | What it pins |
| --- | --- |
| `cases.json` | One rule per case: rounds that fold (supervision, relays, patrols, scheduled tasks, done notices), cards the assistant answered or sent, input taken in while the owner's turn runs, and everything that never folds: the owner's words, picks and reminders, replies to them, questions, notifications, review verdicts for them, model errors, refusals and interruptions, and work an older node folded that may hold a notification |
| `conversation.json` | One long conversation with all of these mixed, `name`, `items`, `feed` and `rows` at the top level |
| `notify-receipts.json` | What `notify_user` and `phone_notify` answer for each outcome in each language, and whether the hub kept the notice from the owner (`held`, the answers that end with its mark). Written by `UPDATE_GOLDEN=1 go test ./internal/assistant/notifygate -run TestNotifyReceiptsFixture` in `server`, which fails when the answers change |

## Format

`{"version": 1, "cases": [...]}`; each case is `{name, description, options?, items, feed, rows}`:

- `items`: transcript items, as `GET /items` returns them. `feed`: the conversation's feed items.
- `options`: `live` (the last turn is running), `needs_you` (the session waits for the owner), `attention` (its latest reply
  needs attention).
- `rows`: what is on screen, oldest first, before anything is opened. A string is a visible message, reply, error or card,
  by its item id without `#0` or its feed id. `{"fold": [...]}` is one joined row with the rounds (by their input) and cards
  in it. `{"line": id}` is a round folded on a line of its own, outside every joined row. Work summaries and day lines are not
  listed: they hide none of these.

Full log needs no rows of its own: both tests check that it folds nothing.

All text, names and identifiers are made up.

## Run

```sh
(cd web && npx vitest run src/views/assistant/leader-timeline.fixture.test.ts)
```

The iPhone reads the same files in `apple/PersonaTests/LeaderTimelineTests.swift`, for its main and its other assistant
conversations in the plain template too: a finished round that is not in Background activity follows these rows there.
