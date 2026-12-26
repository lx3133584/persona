# Fold routine replies from other chats

`cases.json` says when the setting can be changed, on the web and in the iPhone app. Routine replies fold only where background
rounds do, so with "Fold background rounds" off the switch is dimmed, keeps what was chosen and does nothing when pressed.

- `{"version": 1, "cases": [...]}`. `settings` are the two fields of `GET /api/v1/assistant`, left out where the hub does
  not send them.
- `shown`: the setting is on the page. `on`: what its switch shows. `can_change`: pressing it saves the other value; false:
  it is dimmed, and pressing it sends nothing.
- Run: `web/src/views/settings-v2/RelayFold.fixture.test.tsx` (Settings and the older Assistant page) and
  `apple/PersonaTests/ChatBackgroundRoundsTests.swift`.
- All data is made up.
