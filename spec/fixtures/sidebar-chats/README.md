# Sidebar chats fixtures

Which chats the sidebar has, and which five its Recent lists. A side chat (`origin: "aside"`)
belongs to the chat it was asked beside: it is no chat of the sidebar, open or archived, and takes no place in Recent.

- `{"version": 1, "cases": [...]}`. `input.sessions` are the hub's session objects, `assistant` ones only.
- `expected.chats` lists the open chats, newest first. `expected.recent` is Recent: the first five of them that neither
  wait for the user, run nor are unread.
- `expected.unread`, in some cases: the open chats drawn unread, which keep places of their own beside Recent's five. One a
  usage limit stopped is drawn read (`turn_error_kind`, or the hub's `view`), so it is not among them.
- `input.running_homes`, in some cases: the chats with a task under them at work, whatever the chat itself is at.
  `expected.always` are the ones that show however many chats are folded away, and they take none of the places the
  waiting, running and unread chats share. How many places there are is each client's own (12 on the web, 5 on the phone).
- `expected.sides` has the side chats by the chat they were asked beside (`folded_under`, else `origin_ref`), in the order
  of the web's Side sessions panel, where the web opens them. The phone finds the same ones in All Chats and search,
  marked as side sessions.
- Run: `theSidebarListsTheSharedChats` in `apple/PersonaTests/AssistantListsTests.swift` (`AssistantLists`,
  `AssistantSidebarGroups.recent`, `sections`, `attention`) and `web/src/lib/sidebar-chats-fixture.test.ts` (`sidebarConversations`,
  `recentConversations`, `alwaysKind`, `planRecent`).
- All data is made up.

## order.json

The sidebar's chats top to bottom: directions, pinned chats, the owner's conversation groups, Waiting for you and Recent, so
a change to the order or the groups of the same chats in one client shows. Most cases come from upstream's
(nwverse/persona#40506), with what this app's web draws where the two differ.

- `{schema_version: 1, operation: "sidebar_order", cases: [...]}`. `input.assistant` has the fields of `GET /api/v1/assistant`
  the order reads, `input.conversations` the session rows, and `input.running` / `input.needs_you` the chats with work running,
  or something waiting on the owner, under them in the direction tree.
- `expected` has the session ids of `directions`, `pinned`, `waiting` and `recent`, and `groups` as `{tag, color, chats}` in the
  list's order, empty ones included. A chat that carries several groups' tags is in the first of them in the list's order,
  and one in a group is in no list below it, also while it waits on the owner.
- `expected.folded`, in some cases: what a group's title says of its chats while it is folded, by its tag.
- Not here, because the clients differ on purpose: how many waiting, running and unread chats show before a row folds the
  rest (twelve on the web, five on the iPhone, #28606), and the web's own Recent count, sorting and hidden sections.
- Run: `SidebarOrderFixtureTests` in `apple/PersonaTests` (`AssistantSidebarGroups.arrange`) and
  `web/src/views/sidebar-order.fixture.test.ts` (`personaChatOrder`).
