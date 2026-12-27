# The knowledge selection

`cases.json` says what one change on the page does to the whole document of `/api/v1/kb/selection`
(`docs/assistant/knowledge.md`, "Selection"). A `PUT` replaces it, so a client that drops what it does not know deletes it.

- `document` is what the hub answers. Beside the rules every client shows, it has rules for one source only
  (`messages.sources`), options some clients have no control for (`ignore_bot_senders`, `history.<source>.messages`), and
  members of a newer hub nobody here knows (`labels`, `threads`, `snoozed`).
- `source_rules`: the rules a source has of its own, as the page lists them.
- `edits`: `do` is what the owner changes: a rule turned on or off, `source`'s own where one is named, or `remove`, that
  source following the general rule again. `changes` are the only places the saved document differs in, by path (null: no
  longer there). A member that is null and one left out are the same.
- Run: `web/src/views/settings/KnowledgeSelection.fixture.test.tsx` and
  `apple/PersonaTests/KnowledgeSelectionFixtureTests.swift`.
- All data is made up.
