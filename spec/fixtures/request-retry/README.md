# Asking again through a gap

How often a client asks the hub again while it restarts, the same on the web and iOS ([hub-restart.md](../../../docs/operations/hub-restart.md), "Clients tolerate short disconnects" and "Queued writes, idempotent replay"). All data is made up.

`cases.json`: each case lists what its tries meet, in order, and how it ends. A try meets `"unreachable"` (no connection) or an answer (`{"status", "body"}`; a body that is a string is not the hub's JSON).

- `read`: a GET. It waits `read_waits_ms` before its second and third try, inside its own time limit. `tries` is how many requests go out; `ok` whether the caller gets an answer.
- `stop`: Stop on a running turn: what its request meets (`meet`; `"silence"` is no answer ever), after how many seconds (`after_s`, else at once), and whether it `stopped` the turn or `failed`, which the user is told. It is asked once. It ends within `stop_limit_s` of the tap, and nothing more goes out after that: by then another turn may run, which only the user can tell to stop.
- `older_page`: an older page that does not come, on iOS while the list's far end is on screen: when it is asked for again by itself (`asked_after_s`, since the last try ended; each takes `takes_s`, else no time) and whether it comes. A refusal is final. It is over `older_page_limit_s` after the first request, one still under way included. The web asks again as the user scrolls.

Consumers: `web/src/lib/request-retry.fixture.test.ts`, `apple/PersonaTests/RequestRetryTests.swift`.
