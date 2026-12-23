# Owner's words in the timeline fixtures

What the owner said or chose never leaves the main conversation's timeline, on the web and on the iPhone, however quietly
the rounds around it are folded: a supervision round lasts until the next message, so most of what the owner does on cards
falls inside one that is long over. The rules are in [assistant.md](../../../docs/assistant/assistant.md#background-rounds),
"Completed silent rounds". Change a rule on one client and the other client's tests fail until it follows.

| File | What it pins |
| --- | --- |
| `cases.json` | One rule per case: cards the owner picked on and words they said to a task during a silent round, between two and while one runs, with the hub's mark (`whose`), without it, with one the app does not know and against what the record looks like; cards nobody answered; replies to them that supervision came in before, also to a message they added to another session's turn or an Inbox update's, and closing words that are not theirs, as in a turn another session, another conversation, a message from the Inbox or a background task opened, also when the owner's message was in the one before; messages they sent during a round, also while the supervisor had a permission card; their words carried by another conversation; a late answer to a question |

## Format

`{"version": 1, "cases": [...]}`; each case is `{name, description, options?, folded?, items, feed, timeline, background}`:

- `items`: transcript items, as `GET /items` returns them. `feed`: the conversation's feed items.
- `options`: `live` (the last turn is running).
- `timeline`: what is the owner's, each once, in the order it is on screen, outside every folded row: messages and replies by
  their item id without `#0`, cards by their feed id.
- `folded`: what is not on screen without opening something, wherever it is.
- `background`: what only Background activity holds, by the same ids. Anything in neither list (narration, supervision shown
  beside an answer) is not pinned here.

All text, names and identifiers are made up.

## Run

```sh
(cd web && npx vitest run src/views/assistant/owner-timeline.fixture.test.ts)
(cd server && go test ./internal/assistant/feedwindow -run TestWhose)
(cd server && go test ./internal/transcript -run TestSilentClosingFold)
```

The iPhone reads the same file in `apple/PersonaTests/OwnerTimelineTests.swift`, in both templates and from its cache, and
checks that another assistant conversation, which has no Background activity, hides none of it.
