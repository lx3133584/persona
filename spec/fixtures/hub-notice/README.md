# The line about a Hub update

`cases.json` says which line stands over the Agents list for what `GET /api/v1/hub/update` answers, and what closing it
remembers (`docs/operations/hub-update.md`, "In the App"). The web's rules are the reference
(`web/src/lib/hub-update.ts`, `hubNotice`).

- `{"version": 1, "timezone": "...", "cases": [...]}`. A case is read at `now`, in `timezone`.
- `status` is the Hub's answer; `dismissed` are the lines closed before (none when left out).
- `shows` is the line: its `kind`, the `version` it is about, and for `client_compat_paused` the `count` of apps that need
  an update first (0: the Hub does not say, and the line has no number) and what the line `says` in Simplified Chinese.
  `null`: no line.
- `closes` is what closing that line remembers. A development build (`web-dev-...`) is closed for the rest of the local
  day, whatever comes out in it; a paused auto-update until the version or the number of apps changes; anything else for
  that version.
- Run: `web/src/lib/hub-notice-fixture.test.ts` and `apple/PersonaTests/HubNoticeFixtureTests.swift`.
- All data is made up.
