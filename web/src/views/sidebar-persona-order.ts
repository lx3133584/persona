// The sidebar's Persona chats, top to bottom, as one function (#28723, #31269): the directions, the ordinary pinned
// chats, the tag groups, Waiting for you and Recent, and the chats past Recent's count that only All chats lists.
// Sidebar.tsx draws its block from it, and Forward to (lib/forward-targets.ts) lists Persona's chats from it, so the
// two keep one order when the sidebar changes.
// No DOM, no hooks: what it reads (the count, the mutes, the tags just written) comes in as arguments.
import { awaitsReply, type AgentMutes } from "../lib/agent-groups";
import { conversationPinsOrthogonal, directionsApart, resolveSidebarPinnedConversations } from "../lib/assistant-conversation-pins";
import { isBackgroundSupervisor } from "../lib/background-supervisor";
import { conversationGroups, groupConversations, withPendingTags, type ConversationTagGroup, type GroupPreview } from "../lib/conversation-groups";
import { recentConversations, type TaskChatFallback } from "../lib/conversation-origins";
import { directionExternal } from "../lib/direction-names";
import { activityOf } from "../lib/format";
import { ALWAYS_SHOWN_CAP, planRecent, type ChatKind, type RecentPlan } from "../lib/sidebar-recent";
import type { AssistantInfo, ConversationGroup, Session } from "../lib/types";
import { resolveSidebarDirections, type SidebarDirectionEntry } from "./SidebarDirections";
import { unreadShown } from "./shell/navigation/SidebarRows";
import type { ProjectedSidebarConversations } from "./sidebar-placements";

// Recent's chats that take none of its count's places (#28535), by kind: 等你回复, a question or an approval waiting on
// you (Needs you) or a reply that asked you something you have not answered (Awaiting your reply), which is what needs a
// hand and so gets a subgroup of its own above Recent; one with a task under it at work; one at work itself (its row's
// arc); one holding a reply nobody has read (its row's Unread dot). Just finished's plain dot stays an ordinary chat. The
// rows are the store's, which the seen outbox already holds seen (lib/store.ts).
export const alwaysKind = (c: Session, mutes: AgentMutes, treeRunning = false, treeNeedsYou = false): ChatKind | undefined => {
  const st = activityOf(c);
  if (st === "needs_you" || treeNeedsYou || awaitsReply(c, mutes)) return "waiting";
  if (treeRunning) return "home";
  if (st === "working") return "running";
  if (unreadShown(c)) return "unread";
};

const NO_SESSIONS: Session[] = [];
export const NO_PLAN: RecentPlan<Session> = { waiting: NO_SESSIONS, recent: NO_SESSIONS, folded: { waiting: 0, running: 0, unread: 0 }, foldAt: null };

/** The leaders the sidebar lists as Directions (#4331): never the main chat or the built-in background supervisor. */
export function sidebarLeaders(assistant: Pick<AssistantInfo, "leaders" | "main" | "background_supervisor"> | null | undefined): string[] {
  return (assistant?.leaders ?? []).filter((id) => id !== assistant?.main && !isBackgroundSupervisor(assistant, id));
}

export interface PersonaChatOrder {
  /** Directions (leaders), in the hub's order (their section then puts the pinned ones first, `pinnedDirectionsFirst`); an external one stands for an Agent and has no conversation. */
  directions: SidebarDirectionEntry[];
  /** Pinned ordinary conversations in the hub's order, resolved before Recent filters and caps. A pinned direction is in `directions` alone. */
  pinned: Session[];
  /** Pinned conversations actually rendered in the Pinned section this turn (empty when the section is hidden). */
  displayedPins: Session[];
  /** The other conversations in their order: neither displayed pins nor the directions that have their own section (`directionsApart`). */
  own: Session[];
  /** `own` with the tags just written drawn in. */
  chats: readonly Session[];
  /** All ordinary conversations (`displayedPins` + `own`) with pending tags, for group menus and editors. */
  groupableChats: readonly Session[];
  groupList: ConversationGroup[];
  /** The pinned tag groups, each with its chats. */
  tagGroups: ConversationTagGroup<Session>[];
  /** The chats in no tag group: Waiting for you, Recent, and the ones past its count. */
  ungrouped: Session[];
  plan: RecentPlan<Session>;
}

export type PersonaChatSectionVisibility = Pick<
  ProjectedSidebarConversations,
  "showPinnedSection" | "showTagGroups" | "showWaitingSection" | "showRecentSection"
>;

/** The Persona chats block. `conversations`: the sidebar's (SidebarDirections.tsx sidebarConversations); `preview`:
 *  the list and tags this page just wrote (lib/conversation-groups.ts); `recentCount`: Recent's count with its Show more's;
 *  `alwaysOpen`: the cap's fold opened; `codeProjects`: the chats are under their projects in the Agents block. */
export function personaChatOrder(o: {
  assistant: AssistantInfo | null | undefined;
  conversations: readonly Session[];
  preview: GroupPreview;
  recentCount: number;
  mutes: AgentMutes;
  alwaysOpen?: boolean;
  codeProjects?: boolean;
  treeRunningIds?: ReadonlySet<string>;
  treeNeedsYouIds?: ReadonlySet<string>;
  sections?: PersonaChatSectionVisibility;
  /** While the sidebar holds the block still (use-held-persona-chats.ts): each chat's time and kind as of the hold. */
  timeOf?: (c: Session) => string | undefined;
  kindOf?: (c: Session) => ChatKind | undefined;
  /** Optional stabilized comparator for Recent chats when opt-in time-bucket sorting is enabled. */
  compareRecent?: (a: Session, b: Session) => number;
  /** Older-hub scheduled-task fallback when `Session.origin` is absent (#25038). */
  taskChats?: TaskChatFallback;
}): PersonaChatOrder {
  const a = o.assistant;
  const showPinnedSection = o.sections?.showPinnedSection ?? true;
  const showTagGroups = o.sections?.showTagGroups ?? true;
  const showWaiting = o.sections?.showWaitingSection ?? true;
  const leaders = sidebarLeaders(a);
  const directions = resolveSidebarDirections({
    leaders,
    main: a?.main,
    backgroundSupervisor: a?.background_supervisor,
    conversations: o.conversations,
    externalOf: directionExternal,
  });
  // Resolve pinned conversations before Recent's automatic-task filter, manual order window, and Recent cap.
  const pinned = resolveSidebarPinnedConversations({
    pins: a?.pinned_conversations,
    main: a?.main,
    backgroundSupervisor: a?.background_supervisor,
    leaders,
    conversations: o.conversations,
  });
  // Only pins actually presented in the Pinned section this turn deduplicate downstream navigation sections.
  // If the user hid `core/navigation.conversation-pinned-section`, pinned chats fall back cleanly to their normal groups/Recent.
  const displayedPins = showPinnedSection ? pinned : NO_SESSIONS;
  const displayedPinIds = displayedPins.map((c) => c.session_id);
  const allPinIds = (a?.pinned_conversations ?? []).map((p) => p.conversation_id).filter(Boolean);
  const own = recentConversations(
    o.conversations,
    a?.main,
    directionsApart(conversationPinsOrthogonal(a), showPinnedSection) ? leaders : [],
    a?.background_supervisor,
    false,
    a?.conversation_order,
    o.timeOf,
    displayedPinIds,
    o.compareRecent,
    o.taskChats,
    allPinIds,
  );
  const chats = withPendingTags(own, o.preview.tags);
  const groupableChats = displayedPins.length > 0 ? withPendingTags([...displayedPins, ...own], o.preview.tags) : chats;
  const groupList = o.preview.groups ?? conversationGroups(a);
  const { groups: tagGroups, ungrouped } = showTagGroups ? groupConversations(chats, groupList) : { groups: [], ungrouped: [...chats] };
  const kindOf = o.kindOf ?? ((c: Session) => alwaysKind(c, o.mutes, o.treeRunningIds?.has(c.session_id), o.treeNeedsYouIds?.has(c.session_id)));
  const plan = o.codeProjects ? NO_PLAN : planRecent(ungrouped, o.recentCount, ALWAYS_SHOWN_CAP, kindOf, o.alwaysOpen ?? false, showWaiting);
  return {
    directions,
    pinned,
    displayedPins,
    own,
    chats,
    groupableChats,
    groupList,
    tagGroups,
    ungrouped,
    plan,
  };
}
