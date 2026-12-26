# The knowledge base's last day on Overview

`cases.json` says how many entries of the knowledge base Overview counts as added or changed in the last day, on the web and
in the iPhone app.

- `{"version": 1, "now": "…", "cases": [...]}`. `lists` are the answers of `GET /api/v1/kb/{kind}` by kind, all of them:
  recordings too, which the Knowledge page lists under meetings.
- An entry counts when it changed in the 24 hours up to `now`, both ends included. It changed at `modified_at`, else at
  `updated`: a recording's, a document's, a meeting's and an event's `updated` is when it happened.
- `count` is the number shown. `newest` has the counted entries as `kind/id`, the latest change first; the web lists the
  first three, the phone shows the number alone.
- Run: `web/src/lib/kb-recent.fixture.test.ts` (`recentEntries`), `web/src/views/overview/Knowledge.fixture.test.tsx` (the
  section itself) and `apple/Packages/PersonaWire/Tests/PersonaWireTests/KBStatsTests.swift` (`KBStats.RecentActivity`).
- All data is made up.
