import { useEffect, useMemo, useState, useSyncExternalStore } from "react";
import { useClearedFinished } from "../../lib/finished-cleared";
import { useFeed } from "../../lib/feed";
import { sameManager } from "../../lib/manager-choice";
import { cardEnded, isTodoGone, taskSessionLookup, useStore } from "../../lib/store";
import { useStoreRows } from "../../lib/store-rows";
import type { TaskCardMetadata } from "../../lib/task-cards";
import { useRestoredTodos } from "../../lib/todo-restore";
import { trayRows, type DrawnTray } from "../../lib/tray-rows";
import type { Interaction, Session } from "../../lib/types";
import { answeredLookup, answeredSessions } from "./answered-lookup";

// This page's own sorting, for a hub that does not sort Needs you (#25810): off the first screen, and loaded only once
// such a hub answered with the conversation's feed.
let local: typeof import("../../lib/local-tray") | undefined;
const listeners = new Set<() => void>();
const subscribe = (listener: () => void) => {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
};
export async function loadLocalTray() {
  local ??= await import("../../lib/local-tray");
  listeners.forEach((listener) => listener());
}

const NO_CARDS: TaskCardMetadata[] = [];
const NOTHING: DrawnTray = {
  entries: { needsYou: [], verify: [], running: [], runningRoots: new Map(), shelved: [], backlog: [], backlogRoots: new Map(), backlogCount: 0, parked: [], review: [], finished: [] },
  ownAsks: [], counts: { needs: 0, running: 0, verify: 0, parked: 0, review: 0, finished: 0 }, missing: {}, unread: [], toRead: [],
};

/** A task's Agents as the lists show them, cards answered here applied. */
export function useTaskLookup() {
  const sessions = useStore((s) => s.sessions);
  const sessionSummaries = useStore((s) => s.sessionSummaries);
  const taskRows = useStore((s) => s.taskRows);
  const interactions = useStore((s) => s.interactions);
  const answered = useStore((s) => s.answered);
  return useMemo(() => answeredLookup(taskSessionLookup({ sessions, sessionSummaries, taskRows }), interactions, answered),
    [sessions, sessionSummaries, taskRows, interactions, answered]);
}

/** A clock that moves once a minute: the time-based rows move while nothing else changes. */
export function useMinute(): number {
  const [tick, setTick] = useState(0);
  useEffect(() => {
    const id = window.setInterval(() => setTick((n) => n + 1), 60_000);
    return () => window.clearInterval(id);
  }, []);
  return tick;
}

/** The conversation's tray, as the entries above its composer and the sidebar's row both read it: the hub's rows
 *  (lib/tray-rows.ts) or, against a hub that does not sort Needs you, this page's own (lib/local-tray.ts), where
 *  `ownAsks` are the conversation's own cards. Empty until the hub said which of the two it is. */
export function useDrawnTray({ conversation, conversationMachine, manager, main, backgroundSupervisor, ownAsks, tick }: {
  conversation: string; conversationMachine?: string; manager?: string; main?: string; backgroundSupervisor?: string;
  ownAsks: readonly Interaction[]; tick: number;
}): DrawnTray {
  const hub = useFeed((s) => s.trays[conversation]);
  const feed = useFeed((s) => s.feeds[conversation]);
  const cards = useFeed((s) => s.taskCards[conversation] ?? NO_CARDS);
  const plans = useFeed((s) => s.plans);
  const deferred = useFeed((s) => s.later);
  const deleted = useFeed((s) => s.trayDeleted[conversation]);
  const todos = useStore((s) => s.todos);
  const todoGone = useStore((s) => s.todoGone);
  const todoGoneByScope = useStore((s) => s.todoGoneByScope);
  const sessions = useStoreRows<Session>((s) => s.features.includes("sessions_list") ? s.sessionSummaries : Object.values(s.sessions).flat());
  const interactions = useStore((s) => s.interactions);
  const answered = useStore((s) => s.answered);
  const lookup = useTaskLookup();
  const [restored] = useRestoredTodos();
  const clearedFinished = useClearedFinished();
  const sorted = Boolean(hub?.entries.needs_you), fallback = useSyncExternalStore(subscribe, () => local, () => undefined);
  const known = Boolean(feed || hub), load = known && !sorted && !fallback;
  useEffect(() => { if (load) void loadLocalTray().catch(() => {}); }, [load, tick]);
  return useMemo(() => {
    if (!known || !(sorted || fallback)) return NOTHING;
    const mine = <T extends { manager?: string }>(rows: T[]) => manager ? rows.filter((row) => sameManager(row.manager, manager)) : rows;
    const input = {
      conversation, conversationMachine, main, backgroundSupervisor, manager, todos: mine(todos), interactions: mine(interactions),
      sessions: answeredSessions(sessions, interactions, answered), plans, feed: feed ?? [], cards, deferred, lookup, restored, clearedFinished, now: Date.now(),
    };
    return sorted ? trayRows({ ...input, answered, gone: (id) => isTodoGone({ todoGone, todoGoneByScope }, id, manager), ended: cardEnded, deleted }, hub)
      : fallback!.localTray(input, hub, ownAsks);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- tick: re-read the clock once a minute
  }, [hub, known, sorted, fallback, conversation, conversationMachine, main, backgroundSupervisor, manager, todos, todoGone, todoGoneByScope, sessions, interactions, answered, plans, feed, cards, deferred, deleted, lookup, restored, clearedFinished, ownAsks, tick]);
}
