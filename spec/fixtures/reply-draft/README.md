# Reply drafts

What a reply draft's Send does and where its card is, the same on the hub, the web and iOS ([unified-entry.md](../../../docs/assistant/unified-entry.md), "Message cards link to tasks"). All data is made up.

`cases.json`:

- `send`: the draft as the AI wrote it (`draft`), the text after each of the owner's edits (`edits`, absent while untouched; `""` once cleared), and either the text that goes out (`sends`) or why nothing does: `empty`, or the first blank left to fill in (`blank`, as the text has it). `earlier`: drafts the reply box held before this one. A blank is judged by the drafts alone ([inbox.md](../../../docs/assistant/inbox.md), "Blanks a draft leaves"), so the way there makes no difference: `edits` are the ways it was got wrong before. The same cases hold for a reply from the Inbox, one from a message card and Confirm on a reply suggestion; the hub reads the text a client would post and answers a blank with `409 draft_blank`.
- `shown`: a message card's `body` marks and where it is drawn: `needs_you`, and the conversation (`chat`).

Consumers: `server/internal/assistant/inboxsend/service_blank_test.go`, `web/src/views/assistant/reply-draft.fixture.test.tsx`, `web/src/views/inbox/InboxDialogs.drafts.test.tsx`, `apple/PersonaTests/ReplyDraftTests.swift`.
