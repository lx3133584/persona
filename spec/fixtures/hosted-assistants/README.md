# The assistants on a computer

`cases.json` says which assistants run on a computer and which of them need a look there: one that waits to restart, or one
that is older than Persona on that computer (`docs/assistant/managers.md`). The web's rules are the reference
(`web/src/lib/managers.ts`, `hostedManagersForMachine` and `hostedManagerAttention`).

- `machine` is an object of `GET /api/v1/machines`, `roster` the answer of `GET /api/v1/managers`.
- `says`: the assistants on that computer, in the order they are listed, and what each needs: `pending_restart` (the hub says
  so), `version_lag` (the clients compare the two versions) or null. The web lists every one; the iPhone app only the ones
  that need something.
- Run: `web/src/lib/hosted-assistants-fixture.test.ts` and `apple/PersonaTests/HostedAssistantsFixtureTests.swift`.
- All data is made up.
