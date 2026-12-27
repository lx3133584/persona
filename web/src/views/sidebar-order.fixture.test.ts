// The sidebar's order and groups of Persona chats, from the cases the iPhone replays too
// (spec/fixtures/sidebar-chats/README.md, apple/PersonaTests/SidebarOrderFixtureTests.swift).
import { describe, expect, it } from "vitest";
import fixture from "../../../spec/fixtures/sidebar-chats/order.json";
import { tagGroupFoldedCounts } from "../lib/conversation-group-actions";
import { sidebarConversations } from "../lib/direction-conversations";
import type { AssistantInfo, Session } from "../lib/types";
import { unreadShown } from "./shell/navigation/SidebarRows";
import { personaChatOrder } from "./sidebar-persona-order";

interface Case {
  name: string;
  input: { assistant: AssistantInfo; conversations: Session[]; running?: string[]; needs_you?: string[] };
  expected: {
    directions: string[]; pinned: string[]; groups: { tag: string; color: string; chats: string[] }[]; waiting: string[]; recent: string[];
    folded?: Record<string, { needs_you: number; working: number; bg_waiting: number; unread: number }>;
  };
}
const cases = fixture.cases as unknown as Case[];
const RECENT = 5;
const ids = (rows: readonly Session[]) => rows.map((s) => s.session_id);

describe("spec/fixtures/sidebar-chats/order.json", () => {
  it("has the cases", () => {
    expect(fixture.operation).toBe("sidebar_order");
    expect(cases.length).toBeGreaterThanOrEqual(35);
  });
  it.each(cases.map((c) => [c.name, c] as const))("%s", (_name, { input, expected: { folded, ...expected } }) => {
    const order = personaChatOrder({
      assistant: input.assistant,
      conversations: sidebarConversations(input.conversations, []),
      preview: { tags: new Map() },
      recentCount: RECENT,
      mutes: { spaces: [], sessions: [] },
      treeRunningIds: new Set(input.running),
      treeNeedsYouIds: new Set(input.needs_you),
    });
    expect({
      directions: order.directions.map((d) => d.id),
      pinned: ids(order.displayedPins),
      groups: order.tagGroups.map((g) => ({ tag: g.tag, color: g.color, chats: ids(g.items) })),
      waiting: ids(order.plan.waiting),
      recent: ids(order.plan.recent),
    }).toEqual(expected);
    for (const [tag, counts] of Object.entries(folded ?? {})) {
      const group = order.tagGroups.find((g) => g.tag === tag);
      expect(tagGroupFoldedCounts(group?.items ?? [], new Map(), unreadShown), tag).toEqual(counts);
    }
  });
});
