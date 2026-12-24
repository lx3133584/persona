import { homeKey } from "./folded-rows";
import { cardDismissed, cardFiled, cardSent, startFailure, type FeedItem, type TaskPlan } from "./feed";
import { decisionDismissed, linkedParkInteraction, reviewState, withoutParkInteraction } from "./supervision";
import { byTime } from "./times";
import { activeDecisionLater, todoStatus, type SessionLookup, type Todo, type TodoStatus } from "./todos";
import type { Interaction } from "./types";

// What the first screen asks about one task, card or round, apart from the sorting of a whole tray: the hub sorts it
// (lib/tray-rows.ts), and this page's own sorting (lib/assistant-entries.ts) is only loaded against a hub that does not.

export const sessionKey = (mid: string, sid: string) => `${mid}/${sid}`;

/** A task's status, failed too when only its plan says the start failed (a hub from before #1077). */
export function entryStatus(todo: Todo, lookup: SessionLookup, plans: Record<string, TaskPlan>): TodoStatus {
  const st = todoStatus(todo, lookup);
  return st === "not_started" && startFailure(todo, plans) ? "failed" : st;
}

/** An open task whose supervisor escalated to `needs_user` and whose current round has not been dismissed. */
export function openSupervisorNeedsUser(todo: Todo): boolean {
  return !todo.done_at && !activeDecisionLater(todo) && reviewState(todo) === "needs_user" && !decisionDismissed(todo);
}

/** The message card still waits for Send: not sent, filed, dismissed, or put off. */
export function messageWaits(it: FeedItem, deferred: Record<string, unknown> = {}): boolean {
  return it.kind === "message" && !cardSent(it) && !cardFiled(it) && !cardDismissed(it) && !deferred[it.id];
}

/** The review round, not the task id alone: a later decision must remain visible. */
export function decisionRound(todo: Todo): string {
  return todo.supervision?.reviews?.at(-1)?.at || todo.decision_review?.review_at || todo.ask?.asked_at || "";
}

export function decisionLaterKey(todo: Todo): string {
  return `decision:${todo.manager || ""}:${todo.id}:${decisionRound(todo)}`;
}

/** A request's task home is shared by Needs you and the decision pager. */
export function taskRequestRouting(todos: readonly Todo[], interactions: readonly Interaction[], lookup: SessionLookup, conversation: string, conversationMachine?: string) {
  const activeAgents = (todo: Todo) => (todo.done_at ? [] : (todo.agents ?? []).filter((a) => !a.released_at && !a.dismissed_at));
  const homeAgents = (todo: Todo) => {
    if (todo.done_at) return [];
    const linked = linkedParkInteraction(todo, interactions);
    return (todo.agents ?? []).filter((a) => !a.dismissed_at && (!a.released_at ||
      (linked !== undefined && a.machine_id === linked.machine_id && a.session_id === linked.session_id)));
  };
  // One home per request (docs/design/DESIGN_SYSTEM.md 4.8): an Agent several of these tasks list asks under one of them,
  // the task the hub ties its session to (`todo`), else the first that lists it. The others neither repeat its cards nor
  // wait on the user for them; they are in progress.
  const listing = new Map<string, string[]>();
  for (const todo of todos) {
    for (const a of homeAgents(todo)) {
      const k = sessionKey(a.machine_id, a.session_id);
      const ids = listing.get(k) ?? [];
      if (!ids.includes(todo.id)) listing.set(k, [...ids, todo.id]);
    }
  }
  const homeOf = (mid: string, sid: string): string | undefined => {
    const ids = listing.get(sessionKey(mid, sid));
    const tied = lookup(mid, sid)?.todo?.id;
    return tied && ids?.includes(tied) ? tied : ids?.[0];
  };
  const asksOf = new Map<string, Interaction[]>();
  const conversationKey = conversationMachine ? sessionKey(conversationMachine, conversation) : undefined;
  for (const ix of [...interactions].sort((a, b) => byTime(a.created_at, b.created_at) || a.id.localeCompare(b.id))) {
    // Child requests follow their parent Agent. A task Agent's own request can fold directly under
    // the supervising conversation and still belongs to the task that lists that Agent.
    const home = homeKey(ix);
    const origin = sessionKey(ix.machine_id, ix.session_id);
    const foldedUnderConversation = conversationKey !== undefined && home === conversationKey && origin !== conversationKey;
    const key = foldedUnderConversation && !listing.has(home) && listing.has(origin) ? origin : home;
    asksOf.set(key, [...(asksOf.get(key) ?? []), ix]);
  }
  function requestsFor(sourceTodo: Todo) {
    const candidate = linkedParkInteraction(sourceTodo, interactions);
    const linkedHome = candidate ? homeOf(candidate.machine_id, candidate.session_id) : undefined;
    const todo = linkedHome !== undefined && linkedHome !== sourceTodo.id ? withoutParkInteraction(sourceTodo) : sourceTodo;
    const active = activeAgents(todo);
    const own = active.filter((a) => homeOf(a.machine_id, a.session_id) === todo.id);
    const linked = linkedParkInteraction(todo, interactions);
    // a card the task's supervising conversation holds (delegating) is that conversation's until it passes it up
    const routed = own.flatMap((a) => asksOf.get(sessionKey(a.machine_id, a.session_id)) ?? []);
    const ownAsks = routed.filter((ix) => !ix.delegating);
    const asks = linked && !ownAsks.some((ix) => ix.id === linked.id) ?
      [...ownAsks, linked].sort((a, b) => byTime(a.created_at, b.created_at) || a.id.localeCompare(b.id)) : ownAsks;
    return { todo, active, own, linked, routed, ownAsks, asks };
  }
  return { asksOf, requestsFor };
}
