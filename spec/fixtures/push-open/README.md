# push-open

What a tap on a push opens: the page it names, else its conversation, the card of no conversation, the to-do, else only
the app. The web's service worker (`pushUrl`, `web/src/lib/sw-push.ts`) and the iPhone (`PushTap`,
`apple/Persona/App/PushTap.swift`) replay every case.

`cases.json` is `{"version": 1, "cases": [...]}`. A case:

| Key | Meaning |
| --- | --- |
| `name` | What it shows, unique |
| `push` | The push's own fields, as both clients read them. An absent field and an empty one are the same |
| `opens` | The page's path in the web app (`docs/protocol/deep-links.md`; a card of no conversation is `/requests/<id>`); `/`: only the app |
| `web_opens` | Only when the web adds a view to the same page: a conversation that waits for an answer opens in its chat, not in the terminal it last showed (`view=chat`). The iPhone opens `opens` and does not read it |
| `next` | What the iPhone goes on to, in order, when it has no page for `opens`. The web has them all and does not read it |

A `link` is read only when it is an app path: one leading `/`, at most 200 characters of letters, digits and `/-_.~`, and
no empty, `.` or `..` segment.

Not here: an urgent call (`kind: call`), which each client answers in its own way, and the iPhone's modules, which are
offered a link before the app opens it. All ids are made up.
