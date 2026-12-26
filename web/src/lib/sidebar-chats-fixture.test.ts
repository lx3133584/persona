import { describe, expect, it } from "vitest";
import fixture from "../../../spec/fixtures/sidebar-chats/cases.json";
import { isAside, recentConversations } from "./conversation-origins";
import { sidebarConversations } from "./direction-conversations";
import { sideOrder } from "./side-fold";
import { ALWAYS_SHOWN_CAP, planRecent } from "./sidebar-recent";
import type { Session } from "./types";
import { alwaysKind } from "../views/sidebar-persona-order";

// The sidebar's chats and its Recent (spec/fixtures/sidebar-chats/README.md); the iPhone replays the same cases in
// apple/PersonaTests/AssistantListsTests.swift.
describe("the sidebar's chats (spec/fixtures/sidebar-chats)", () => {
  it.each(fixture.cases.map((c) => [c.name, c] as const))("%s", (_name, c) => {
    const sessions = c.input.sessions as Session[];
    const chats = sidebarConversations(sessions, sessions);
    expect(recentConversations(chats, undefined, []).map((s) => s.session_id)).toEqual(c.expected.chats);
    // Sidebar.tsx keeps places apart for the running, unread and waiting chats, and draws five of the others
    const homes = new Set(c.input.running_homes);
    const kind = (s: Session) => alwaysKind(s, { spaces: [], sessions: [] }, homes.has(s.session_id));
    const open = recentConversations(chats, undefined, []);
    expect(open.filter((s) => !kind(s)).slice(0, 5).map((s) => s.session_id)).toEqual(c.expected.recent);
    if ("unread" in c.expected) expect(open.filter((s) => kind(s) === "unread").map((s) => s.session_id)).toEqual(c.expected.unread);
    // a chat with a task under it at work shows however many are folded away, and takes none of their places
    if ("always" in c.expected) {
      const plan = planRecent(open, 5, ALWAYS_SHOWN_CAP, kind, false);
      const unread = open.filter((s) => s.state === "unread");
      expect(plan.recent.filter((s) => homes.has(s.session_id)).map((s) => s.session_id)).toEqual(c.expected.always);
      expect(plan.recent.filter((s) => s.state === "unread")).toEqual(unread.slice(0, ALWAYS_SHOWN_CAP));
      expect(plan.folded).toEqual({ waiting: 0, running: 0, unread: unread.length - ALWAYS_SHOWN_CAP });
      expect(plan.folded.unread).toBeGreaterThan(0);
    }
    // where a side chat is found instead: its parent's Side sessions panel (App.tsx opens it there)
    const sides: Record<string, string[]> = {};
    for (const s of sessions.filter(isAside).sort(sideOrder)) (sides[s.folded_under || s.origin_ref || ""] ??= []).push(s.session_id);
    expect(sides).toEqual(c.expected.sides);
  });
});
