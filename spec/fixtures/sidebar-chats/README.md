# Sidebar chats fixtures

Which chats the sidebar has, and which five its Recent lists. A side chat (`origin: "aside"`)
belongs to the chat it was asked beside: it is no chat of the sidebar, open or archived, and takes no place in Recent.

- `{"version": 1, "cases": [...]}`. `input.sessions` are the hub's session objects, `assistant` ones only.
- `expected.chats` lists the open chats, newest first. `expected.recent` is Recent: the first five of them that neither
  wait for the user, run nor are unread.
- `expected.unread`, in some cases: the open chats drawn unread, which keep places of their own beside Recent's five. One a
  usage limit stopped is drawn read (`turn_error_kind`, or the hub's `view`), so it is not among them.
- `expected.sides` has the side chats by the chat they were asked beside (`folded_under`, else `origin_ref`), in the order
  of the web's Side sessions panel, where the web opens them. The phone finds the same ones in All Chats and search,
  marked as side sessions.
- Run: `theSidebarListsTheSharedChats` in `apple/PersonaTests/AssistantListsTests.swift` (`AssistantLists`,
  `AssistantSidebarGroups.recent`, `attention`) and `web/src/lib/sidebar-chats-fixture.test.ts` (`sidebarConversations`,
  `recentConversations`, `alwaysKind`).
- All data is made up.
