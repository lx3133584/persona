import { useEffect, useMemo } from "react";
import { isBackgroundSupervisorInteraction } from "../../lib/background-supervisor";
import { directUserInteraction } from "../../lib/direct-waiting";
import { directionCounts } from "../../lib/direction-names";
import { agentRef, leaderDirections, taskAgents, type Direction, type DirectionTree } from "../../lib/direction-tree";
import { loadFeed, retainFeedConversation, useFeed } from "../../lib/feed";
import { useShownManager } from "../../lib/manager-choice";
import { useStore } from "../../lib/store";
import type { Interaction, Session } from "../../lib/types";
import { useDrawnTray, useMinute } from "./use-drawn-tray";

const EMPTY_ASKS: Interaction[] = [];

/** The main conversation's own waiting list, shared by its sidebar row and the in-chat tray. */
export function useMainWaiting(main?: Session) {
  const conversation = main?.session_id ?? "";
  const manager = useShownManager();
  const interactions = useStore((s) => s.interactions);
  const assistantInfo = useStore((s) => s.assistant);
  const tick = useMinute();
  useEffect(() => {
    if (!conversation) return;
    const release = retainFeedConversation(conversation);
    void loadFeed(conversation);
    return release;
  }, [conversation]);
  const ownInteractions = useMemo(() => {
    if (!main) return EMPTY_ASKS;
    return interactions.filter((ix) =>
      (ix.machine_id === main.machine_id && (ix.session_id === main.session_id || ix.folded_side === main.session_id)) ||
      ((ix.folded_under_machine_id || ix.machine_id) === main.machine_id && ix.folded_under === main.session_id) ||
      isBackgroundSupervisorInteraction(assistantInfo, ix, manager));
  }, [main, interactions, assistantInfo, manager]);
  const own = useMemo(() => ownInteractions.filter(directUserInteraction), [ownInteractions]);
  const { entries, ownAsks, counts, missing, unread } = useDrawnTray({
    conversation, conversationMachine: main?.machine_id, manager, main: assistantInfo?.main, backgroundSupervisor: assistantInfo?.background_supervisor, ownAsks: own, tick,
  });
  // Older hubs and the first snapshot may expose only a scalar. Once cards are
  // available, never let that scalar override the direct-user projection.
  const sorted = useFeed((s) => Boolean(s.trays[conversation]?.entries.needs_you));
  const count = counts.needs || sorted || ownInteractions.length ? counts.needs : main?.pending_interactions ?? 0;
  // rows the hub lists that this page has not read yet: counted like the ones it has
  const unreadRows = useMemo(() => [...missing.needs ?? [], ...unread], [missing, unread]);
  return { waiting: entries.needsYou, ownAsks, count, unreadRows };
}

/** Only rows the sidebar lists can take a request out of Main. A leader without a chat or
 *  an external row may still be in the tree, and ordinary homes only exist in tree mode. */
export function sidebarHomes(tree: DirectionTree | null | undefined, conversations: readonly Direction[], visible: ReadonlySet<string>, background?: string) {
  return [...leaderDirections(tree), ...conversations].filter((home) => home.id !== background && visible.has(home.id));
}

/** The sidebar shows the union of the chat's direct requests and the tasks behind its disclosure. */
export function mainDirectionCounts(node: Direction | undefined, { waiting, ownAsks, count, unreadRows = [] }: Omit<ReturnType<typeof useMainWaiting>, "unreadRows"> & { unreadRows?: readonly string[] }, conversations: readonly Direction[] = []) {
  const counts = directionCounts(node);
  const tasks = node?.tasks?.filter((task) => task.state === "needs_you") ?? [];
  const todoIds = new Set(tasks.map((task) => task.id));
  const agentIds = new Set(tasks.flatMap(taskAgents).map(agentRef));
  const directAsks = ownAsks.filter(directUserInteraction);
  // An older snapshot may have only a scalar; its anonymous requests can be the same ones as the tree's.
  if (!(waiting.length || directAsks.length || unreadRows.length)) {
    return { ...counts, needs_you: Math.max(counts.needs_you, count) };
  }

  // The main tray gathers requests from across Assistant. Sidebar requests with their own conversation home appear there.
  const conversationTasks = conversations.flatMap((home) => home.tasks ?? []);
  conversationTasks.forEach((task) => todoIds.add(task.id));
  conversationTasks.flatMap(taskAgents).forEach((agent) => agentIds.add(agentRef(agent)));
  conversations.flatMap((home) => home.sessions ?? []).forEach((session) => agentIds.add(agentRef(session)));
  const outsideTree = waiting.filter((item) => {
    if (item.kind === "task") return !todoIds.has(item.todo.id) &&
      !(item.asks.length && item.asks.every((ask) => agentIds.has(agentRef(ask))));
    if (item.kind === "agent") return !agentIds.has(agentRef(item.session)) && !todoIds.has(item.session.todo?.id ?? "");
    if (item.kind === "plan") return !conversations.some((home) => home.id === item.plan.conversation);
    return true;
  });
  const uniqueKey = (ask: Interaction) => JSON.stringify([ask.manager ?? "", ask.mirror_of || ask.id]);
  const seenAsks = new Set(waiting.flatMap((item) => "asks" in item ? item.asks.map(uniqueKey) : []));
  for (const ask of directAsks) {
    if (agentIds.has(agentRef(ask))) seenAsks.add(uniqueKey(ask));
  }
  const countedAsks = seenAsks.size;
  directAsks.forEach((ask) => seenAsks.add(uniqueKey(ask)));
  const remaining = outsideTree.length + unreadRows.filter((id) => !todoIds.has(id)).length + seenAsks.size - countedAsks;
  return { ...counts, needs_you: tasks.length ? counts.needs_you + remaining : Math.max(counts.needs_you, remaining) };
}
