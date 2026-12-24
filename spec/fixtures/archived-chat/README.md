# archived-chat

An archived chat opened on the web and on the iPhone: what it says, and what Restore sends (`docs/web/web.md` "Archived
agents", `docs/protocol/protocol.md` "Agent session archives"). Read by `web/src/ui/ArchivedNotice.test.tsx` and
`apple/PersonaTests/ArchivedConversationTests.swift`.

- `cases`: `expected.notice` is `conversation`, `agent` or null (no notice), from the row's `assistant` and `archived`, and
  for a conversation also `origin` and `list_bucket`: the hub marks the chat that handles an Inbox item archived though
  nobody archived it. `expected.restore` is the path of the one `POST` Restore sends. The two archives are separate ledgers: a
  conversation's id on the Agent route is refused with 400, which is what the web used to send.
- `texts.conversation`: the notice's sentence, the same on both clients. The Agent notice keeps each client's own words.
- `links`: a link that names only a conversation's id, opened before any list is loaded (iPhone; the web route already
  asks for the row). `input.listed` is `conversations` of `GET /api/v1/assistant?archived=1`, answered by `m-1`;
  `input.read_by_id` is what `GET /api/v1/sessions/{machine}/{id}/items` answers on each computer: `items`, `deleted`
  (410 `conversation_deleted`) or, for a computer left out, 404. `expected` is the chat that opens, or `told` when
  none does: `deleted` says it is no longer available, `not_opened` that it could not be opened (a web link opens its
  page instead).
