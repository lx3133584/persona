import { assistantEntries, type AssistantEntriesInput, type NeedsYouItem } from "./assistant-entries";
import { withTrayFinished, withTrayRunning } from "./conversation-tray";
import type { ConversationTray } from "./conversation-tray-wire";
import { decisionKey } from "./decision-pager";
import { directUserInteraction, hasEscalationContext } from "./direct-waiting";
import { decisionLaterKey, openSupervisorNeedsUser } from "./entry-rules";
import { trayTaskRoots } from "./parked-task-roots";
import { decisionDismissed, reviewState } from "./supervision";
import { heldDelivery, isClosedForHistory, openAsk } from "./todos";
import { hubNeedsYou } from "./todo-triage";
import type { DrawnTray } from "./tray-rows";
import type { Interaction } from "./types";

// The tray against a hub that does not sort Needs you (#25810): this page sorts the entries itself, as every client did,
// and lays what the hub does say over them. Loaded only against such a hub (views/assistant/use-drawn-tray.ts), so
// nothing the first screen reads may import this file, lib/assistant-entries.ts or lib/conversation-tray.ts.

/** Pending cards shown inside a task row whose hub view places it in Needs you. Cards still held by a supervisor
 *  (`delegating`) never show; non-delegating terminal dialogs, permissions and plans stay visible when the hub says
 *  an agent of this task asks (`agent_asks`, or names the card in `view.asks`) so the owner can respond in place. */
function hubTaskInteraction(todo: Extract<NeedsYouItem, { kind: "task" }>["todo"], ix: Interaction): boolean {
  if (ix.delegating) return false;
  if (directUserInteraction(ix)) return true;
  const v = todo.view;
  return v?.section === "needs_you" && (v.reason === "agent_asks" || Boolean(v.asks?.some((a) => a.interaction === ix.id)));
}

/** A current owner decision or an explicit acceptance, not a generic retry, acknowledgement or supervisor review. */
function ownerDecision(item: Extract<NeedsYouItem, { kind: "task" }>, deferred: Record<string, unknown>): boolean {
  const todo = item.todo;
  if (todo.done_at || item.status === "failed") return false;
  // Delivery acceptance is its own explicit owner gate, not the dismissed review round that preceded it.
  if (heldDelivery(todo)?.unblock === "user") return true;
  const supervisorNeedsUser = openSupervisorNeedsUser(todo);
  if ((item.status === "not_started" && !supervisorNeedsUser) || decisionDismissed(todo) || deferred[decisionLaterKey(todo)]) return false;
  const review = reviewState(todo);
  const ask = openAsk(todo);
  if (review === "user_check") {
    return Boolean(ask && (ask.questions?.length || ask.outcome === "decide" || ask.outcome === "cannot"));
  }
  if (ask && (ask.questions?.length || ask.outcome === "decide" || !ask.outcome || ask.why_owner)) return true;
  return review === "needs_user";
}

/** The one projection behind both the Needs-you number and the rows that number opens. */
export function directUserWaiting(items: NeedsYouItem[], deferred: Record<string, unknown> = {}): NeedsYouItem[] {
  const waiting: NeedsYouItem[] = [];
  for (const item of items) {
    // A plan waiting for Start is the owner's decision (one is carded only when it needs the owner); a message draft
    // still needs its owner's explicit Send authorization.
    if (item.kind === "plan") { waiting.push(item); continue; }
    if (item.kind === "message") { waiting.push(item); continue; }
    // A sessionless owner card follows the same asks projection as other owner decisions (D20).
    // a to-do the hub sent a view of is the owner's exactly when the hub counts it in needs_you (assistant-entries
    // already left out a step its parent carries): the tray, the To-dos badge and the hub say one number
    // A closed task is never an open request, even if its cached hub view or cards still say Needs you. A failed start
    // remains actionable until it is cancelled.
    if (item.kind === "task" && isClosedForHistory(item.todo)) continue;
    const hub = item.kind === "task" ? hubNeedsYou(item.todo, () => false) : undefined;
    if (item.kind === "task" && hub !== undefined) {
      // assistantEntries already selects the explicit review asks that belong in this tray.
      const quietOwnerAsk = item.todo.quiet && item.todo.view?.section === "needs_you" &&
        (reviewState(item.todo) === "user_check" ||
          (openSupervisorNeedsUser(item.todo) && !deferred[decisionLaterKey(item.todo)]));
      if (hub || quietOwnerAsk) {
        waiting.push({ ...item, asks: item.asks.filter((ix) => hubTaskInteraction(item.todo, ix)) });
        continue;
      }
      // A quiet main-chat task is left out of the global To-dos badge (`hubNeedsYou` returns false), and a cached
      // `todo.view` may briefly lag a live `ask_escalate` push: still surface cards explicitly escalated to the owner.
      // Unescalated Agent permissions, plans and terminal dialogs on quiet tasks stay with the supervisor (D19).
      const asks = item.asks.filter((ix) => !ix.delegating && hasEscalationContext(ix));
      if (asks.length) waiting.push({ ...item, asks });
      continue;
    }
    if (item.kind === "task" && (item.status === "failed" || (item.status === "not_started" && !openSupervisorNeedsUser(item.todo) && heldDelivery(item.todo)?.unblock !== "user"))) continue;
    const asks = item.kind === "agent" && item.session.assistant === true
      ? item.asks.filter((ix) => !ix.delegating)
      : item.asks.filter(directUserInteraction);
    if (asks.length) waiting.push({ ...item, asks });
    else if (item.kind === "task" && ownerDecision(item, deferred)) waiting.push({ ...item, asks: [] });
  }
  return waiting;
}

/** A request surfaced in chat can already have a home in a waiting row. Keep one entry for it in Needs you. */
export function projectDirectWaiting(items: readonly NeedsYouItem[], ownAsks: readonly Interaction[]) {
  const listed = new Set(items.flatMap((item) => "asks" in item ? item.asks.map(decisionKey) : []));
  const ownRows = ownAsks.filter((ix) => directUserInteraction(ix) && !listed.has(decisionKey(ix)));
  return { ownAsks: ownRows, count: items.length + ownRows.length };
}

export function directWaitingCount(items: readonly NeedsYouItem[], ownAsks: readonly Interaction[]): number {
  return projectDirectWaiting(items, ownAsks).count;
}

/** The groups In progress's rows make, for a hub that sends no number (#25810). */
const groupCount = (items: readonly { kind: string; key: string; todo?: { id: string } }[], roots: ReadonlyMap<string, string>) =>
  new Set(items.map((item) => (item.todo ? roots.get(item.todo.id) ?? item.todo.id : item.key))).size;

/** The tray this page sorts itself; `ownAsks` are the conversation's own cards, answered in the chat. */
export function localTray(input: AssistantEntriesInput, tray: ConversationTray | undefined, ownAsks: readonly Interaction[]): DrawnTray {
  const own = assistantEntries(input), isMain = input.main === input.conversation;
  const waiting = isMain ? directUserWaiting(own.needsYou, input.deferred) : own.needsYou;
  const ran = withTrayRunning(own, tray, waiting, input.todos);
  const fin = withTrayFinished(ran.entries, tray);
  const direct = isMain ? projectDirectWaiting(waiting, ownAsks) : undefined;
  const entries = { ...fin.entries, needsYou: waiting };
  const known = new Set(input.todos.map((todo) => todo.id)), unread = (id: string) => !known.has(id);
  const counted = (items: readonly { kind: string; countsOpen?: boolean }[]) => items.filter((item) => item.kind !== "task" || item.countsOpen).length;
  return {
    entries,
    ownAsks: direct?.ownAsks ?? ownAsks,
    counts: {
      needs: direct?.count ?? ownAsks.length + counted(waiting),
      running: ran.running ?? groupCount(entries.running, entries.runningRoots),
      verify: entries.verify.length,
      parked: new Set(trayTaskRoots(entries.parked, input.todos).values()).size,
      review: counted(entries.review),
      finished: fin.finished ?? entries.finished.filter((item) => item.fresh).length,
    },
    missing: { running: ran.unknown.filter(unread), finished: fin.unknown.filter(unread) }, unread: [], toRead: [],
  };
}
