# The Agents list with nothing running

`stopped.json` says which agents the Agents list shows, and in which order, while no agent is running: the stopped ones.
The web replays it by drawing `AgentsDirectory` (`web/src/views/agents/AgentsDirectory.fixture.test.tsx`), the Apple
apps through the list's projection under every grouping (`apple/PersonaTests/AgentDirectoryFixtureTests.swift`).

Each case has a `name`, the hub's `sessions` as `GET /sessions` lists them, and `listed`: the rows top to bottom, as
`<machine_id>/<session_id>`. The agents with cards waiting come first, the most cards first; then the latest activity
(`updated_at`), and at the same time the computer's id and the session's id. `interactions`: the cards the client has,
as `GET /interactions` lists them. A session has as many as it says or as there are of its own, whichever is more.

`roster`, in some cases: the hub's assistants as `GET /managers` lists them, and `current`, the one picked. With several
installed the list is the current one's alone, by each session's `manager`: none, or one the roster has not installed, is
the default's (`docs/assistant/managers.md`, "Pages"). With one installed, or no `roster`, nothing is left out by it.

The archived ones, the assistant's conversations and the ones a directory hides are left out, and a child session is
its parent's, not a row.

With something running the two differ on purpose, so no case here has a running agent: the web's directory goes on to the
stopped agents below it, the apps' groupings list what runs, and Recently Used and By App list every agent.
