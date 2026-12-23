import { describe, expect, it } from "vitest";
import fixture from "../../../spec/fixtures/sidebar-chats/cases.json";
import { isAside, recentConversations } from "./conversation-origins";
import { sidebarConversations } from "./direction-conversations";
import { sideOrder } from "./side-fold";
import type { Session } from "./types";

// The sidebar's chats and its Recent (spec/fixtures/sidebar-chats/README.md); the iPhone replays the same cases in
// apple/PersonaTests/AssistantListsTests.swift.
describe("the sidebar's chats (spec/fixtures/sidebar-chats)", () => {
  it.each(fixture.cases.map((c) => [c.name, c] as const))("%s", (_name, c) => {
    const sessions = c.input.sessions as Session[];
    const chats = sidebarConversations(sessions, sessions);
    expect(recentConversations(chats, undefined, []).map((s) => s.session_id)).toEqual(c.expected.chats);
    // Sidebar.tsx draws the running, unread and waiting chats apart, and five of the others
    const idle = recentConversations(chats, undefined, []).filter((s) => s.state === "idle");
    expect(idle.slice(0, 5).map((s) => s.session_id)).toEqual(c.expected.recent);
    // where a side chat is found instead: its parent's Side sessions panel (App.tsx opens it there)
    const sides: Record<string, string[]> = {};
    for (const s of sessions.filter(isAside).sort(sideOrder)) (sides[s.folded_under || s.origin_ref || ""] ??= []).push(s.session_id);
    expect(sides).toEqual(c.expected.sides);
  });
});
