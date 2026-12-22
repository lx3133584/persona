import { describe, expect, it } from "vitest";
import { buildTaskChatFallback } from "../lib/conversation-origins";
import { groupPreview } from "../lib/conversation-groups";
import type { AssistantInfo, Session } from "../lib/types";
import { personaChatOrder } from "./sidebar-persona-order";

const EMPTY_MUTES = { spaces: [], sessions: [] };

const at = (minutesAgo: number) => new Date(Date.UTC(2026, 11, 10, 12, 0) - minutesAgo * 60_000).toISOString();

const chat = (id: string, minutesAgo: number, extra: Partial<Session> = {}): Session =>
  ({
    machine_id: "hub",
    session_id: id,
    title: `Chat ${id}`,
    cwd: "/persona",
    status: "idle",
    state: "idle",
    assistant: true,
    origin: "user",
    updated_at: at(minutesAgo),
    ...extra,
  }) as Session;

describe("personaChatOrder with server-backed ordinary pins (#31269)", () => {
  it("resolves pinned conversations before Recent auto-task filters and caps, and renders each conversation at most once", () => {
    const conversations = [
      chat("main", 0),
      chat("dir-1", 40),
      chat("pin-old", 900, { tags: ["Work"] }),
      chat("pin-task", 800, { origin: "task" }),
      chat("pin-wait", 700, { status: "blocked", state: "needs_you" }),
      chat("tag-1", 10, { tags: ["Work"] }),
      chat("wait-1", 15, { status: "blocked", state: "needs_you" }),
      chat("r1", 1),
      chat("r2", 2),
      chat("r3", 3),
    ];
    const assistant: AssistantInfo = {
      machine_id: "hub",
      main: "main",
      leaders: ["dir-1"],
      conversation_groups: [{ tag: "Work", color: "blue" }],
      pinned_conversations: [
        { conversation_id: "pin-task", machine_id: "hub" },
        { conversation_id: "pin-old", machine_id: "hub" },
        { conversation_id: "pin-wait", machine_id: "hub" },
        { conversation_id: "dir-1", machine_id: "hub" },
      ],
      recent_task_chats: false,
      conversations,
    };

    const order = personaChatOrder({
      assistant,
      conversations,
      preview: groupPreview(assistant),
      recentCount: 2,
      mutes: EMPTY_MUTES,
      sections: { showPinnedSection: true, showTagGroups: true, showWaitingSection: true, showRecentSection: true },
    });

    expect(order.directions.map((d) => d.id)).toEqual(["dir-1"]);
    expect(order.pinned.map((s) => s.session_id)).toEqual(["pin-task", "pin-old", "pin-wait"]);
    expect(order.displayedPins.map((s) => s.session_id)).toEqual(["pin-task", "pin-old", "pin-wait"]);
    // Pinned chats never duplicate into tag groups, waiting, or recent when Pinned is shown.
    expect(order.tagGroups.flatMap((g) => g.items.map((s) => s.session_id))).toEqual(["tag-1"]);
    expect(order.plan.waiting.map((s) => s.session_id)).toEqual(["wait-1"]);
    expect(order.plan.recent.map((s) => s.session_id)).toEqual(["r1", "r2"]);
    // Group editor still sees pinned chats so custom tags remain editable.
    expect(order.groupableChats.map((s) => s.session_id)).toContain("pin-old");
  });

  it("falls pinned conversations back to tag groups / waiting / recent when Directions & Pinned section is hidden", () => {
    const conversations = [
      chat("main", 0),
      chat("pin-tagged", 20, { tags: ["Focus"] }),
      chat("pin-wait", 30, { status: "blocked", state: "needs_you" }),
      chat("pin-recent", 1),
      chat("r1", 2),
    ];
    const assistant: AssistantInfo = {
      machine_id: "hub",
      main: "main",
      leaders: [],
      conversation_groups: [{ tag: "Focus", color: "green" }],
      pinned_conversations: [
        { conversation_id: "pin-tagged", machine_id: "hub" },
        { conversation_id: "pin-wait", machine_id: "hub" },
        { conversation_id: "pin-recent", machine_id: "hub" },
      ],
      conversations,
    };

    const order = personaChatOrder({
      assistant,
      conversations,
      preview: groupPreview(assistant),
      recentCount: 5,
      mutes: EMPTY_MUTES,
      sections: { showPinnedSection: false, showTagGroups: true, showWaitingSection: true, showRecentSection: true },
    });

    expect(order.pinned.map((s) => s.session_id)).toEqual(["pin-tagged", "pin-wait", "pin-recent"]);
    expect(order.displayedPins).toEqual([]);
    expect(order.tagGroups.flatMap((g) => g.items.map((s) => s.session_id))).toEqual(["pin-tagged"]);
    expect(order.plan.waiting.map((s) => s.session_id)).toEqual(["pin-wait"]);
    expect(order.plan.recent.map((s) => s.session_id)).toEqual(["pin-recent", "r1"]);
  });

  describe("directions on a Hub whose pins are orthogonal (#32533)", () => {
    const conversations = [
      chat("main", 0),
      chat("dir-quiet", 3),
      chat("dir-pinned", 40),
      chat("dir-needs", 50),
      chat("pin-plain", 80),
      chat("r1", 1),
      chat("r2", 2),
    ];
    const assistant: AssistantInfo = {
      machine_id: "hub",
      main: "main",
      leaders: ["dir-quiet", "dir-pinned", "dir-needs"],
      pinned_conversations: [
        { conversation_id: "dir-pinned", machine_id: "hub" },
        { conversation_id: "pin-plain", machine_id: "hub" },
      ],
      conversation_pins_supported: true,
      conversation_pins_orthogonal: true,
      conversations,
    };
    const orderOf = (over: Partial<AssistantInfo> = {}, showPinnedSection = true) => personaChatOrder({
      assistant: { ...assistant, ...over },
      conversations,
      preview: groupPreview(assistant),
      recentCount: 5,
      mutes: EMPTY_MUTES,
      treeNeedsYouIds: new Set(["dir-needs"]),
      sections: { showPinnedSection, showTagGroups: true, showWaitingSection: true, showRecentSection: true },
    });
    const idsOf = (order: ReturnType<typeof orderOf>) => ({
      directions: order.directions.map((d) => d.id),
      pinned: order.displayedPins.map((s) => s.session_id),
      waiting: order.plan.waiting.map((s) => s.session_id),
      recent: order.plan.recent.map((s) => s.session_id),
    });

    it("lists every direction once, in Directions, pinned or not", () => {
      expect(idsOf(orderOf())).toEqual({
        directions: ["dir-quiet", "dir-pinned", "dir-needs"],
        pinned: ["pin-plain"],
        waiting: [],
        recent: ["r1", "r2"],
      });
    });

    it("keeps Directions full when the Hub pinned them all, as it does on upgrade", () => {
      const pins = [...assistant.leaders!, "pin-plain"].map((conversation_id) => ({ conversation_id, machine_id: "hub" }));
      expect(idsOf(orderOf({ pinned_conversations: pins }))).toEqual({
        directions: ["dir-quiet", "dir-pinned", "dir-needs"],
        pinned: ["pin-plain"],
        waiting: [],
        recent: ["r1", "r2"],
      });
    });

    it("keeps an unpinned direction in Directions, not in Recent", () => {
      const ids = idsOf(orderOf({ pinned_conversations: [{ conversation_id: "pin-plain", machine_id: "hub" }] }));
      expect(ids.directions).toEqual(["dir-quiet", "dir-pinned", "dir-needs"]);
      expect([...ids.pinned, ...ids.waiting, ...ids.recent]).toEqual(["pin-plain", "r1", "r2"]);
    });

    it("lists the same sections as a Hub without the capability", () => {
      const legacy = idsOf(orderOf({ conversation_pins_orthogonal: undefined, pinned_conversations: [{ conversation_id: "pin-plain", machine_id: "hub" }] }));
      const upgraded = idsOf(orderOf());
      expect(legacy).toEqual(upgraded);
    });

    it("puts directions back into the chat lists when the user hides the section", () => {
      const ids = idsOf(orderOf({}, false));
      expect(ids.pinned).toEqual([]);
      expect(ids.waiting).toEqual(["dir-needs"]);
      expect(ids.recent).toEqual(["r1", "r2", "dir-quiet", "dir-pinned", "pin-plain"]);
    });
  });

  it("keeps fallback-identified scheduled task chats out of Recent even when recent_task_chats is enabled", () => {
    const conversations = [
      chat("main", 0, { origin: undefined }),
      chat("task-own", 1, { origin: undefined }),
      chat("plain", 2, { origin: undefined }),
    ];
    const taskChats = buildTaskChatFallback([{ id: "t1", title: "Morning Briefing", run_session_id: "task-own" }], [], "main");
    const assistant: AssistantInfo = { machine_id: "hub", main: "main", conversations };

    const hidden = personaChatOrder({
      assistant,
      conversations,
      preview: groupPreview(assistant),
      recentCount: 5,
      mutes: EMPTY_MUTES,
      taskChats,
    });
    expect(hidden.plan.recent.map((s) => s.session_id)).toEqual(["plain"]);

    const stillHidden = personaChatOrder({
      assistant: { ...assistant, recent_task_chats: true },
      conversations,
      preview: groupPreview(assistant),
      recentCount: 5,
      mutes: EMPTY_MUTES,
      taskChats,
    });
    expect(stillHidden.plan.recent.map((s) => s.session_id)).toEqual(["plain"]);
  });
});
