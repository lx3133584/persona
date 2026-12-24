import type { AssistantEntries, AssistantEntriesInput, FinishedItem, NeedsYouItem, RunningItem } from "./assistant-entries";
import { backgroundSupervisorTitle } from "./background-supervisor";
import { backgroundWork, taskBackgroundWork } from "./background-work";
import type { ConversationTray, ConversationTrayRow, ConversationTrayStep } from "./conversation-tray-wire";
import { decisionLaterKey, entryStatus, messageWaits } from "./entry-rules";
import { isFinishedCleared } from "./finished-cleared";
import { needsAnswer } from "./format";
import { trayTaskRoots } from "./parked-task-roots";
import type { AnsweredCard } from "./store";
import { decisionDismissed, reviewState } from "./supervision";
import { taskCardSlots, taskInConversation } from "./task-cards";
import { finishedAt, triage } from "./todo-triage";
import { activeDecisionLater, activeSubtaskStatus, heldDelivery, isClosedForHistory, makeSessionLookup, openAsk, type Todo } from "./todos";
import type { Interaction, Session } from "./types";

// A conversation's tray as the hub sorts it (#25810, docs/protocol/protocol.md "Conversation tray"), drawn row by row:
// every entry's rows, their order, their folding and its number are the hub's. This page only looks each row up, and adds
// what the hub cannot have said yet, as it happened since the tray: what the owner answered, put off or opened here, and
// a task just handed out. A hub that does not sort Needs you is drawn by lib/local-tray.ts, loaded only then.

export type TrayName = "needs" | "running" | "verify" | "parked" | "review" | "finished";

/** A tray to draw: each entry's rows and its number. */
export interface DrawnTray {
  /** Each entry's rows; Needs you without the conversation's own cards. */
  entries: AssistantEntries;
  /** The conversation's own cards in Needs you: they are answered in the chat. */
  ownAsks: readonly Interaction[];
  /** Each entry's number, the rows still in `missing` and those past the hub's cap included. */
  counts: Record<TrayName, number>;
  /** The to-dos the hub lists that this page has not got, by entry (`fold`: under In progress's fold): each is read by
   *  id (lib/todo-lookup.ts). */
  missing: Partial<Record<TrayName | "fold", string[]>>;
  /** The Needs you rows whose card, plan or message card this page has not got, by key: each keeps its place. */
  unread: string[];
  /** What lib/tray-contents.ts reads: those rows, the ones that lack a card beside those here, and each card by
   *  `card:<id>`. */
  toRead: string[];
}

export interface TrayRowsInput extends AssistantEntriesInput {
  /** The cards answered here a moment ago, by id. */
  answered?: Readonly<Record<string, AnsweredCard>>;
  /** Whether the hub said it no longer has this to-do. */
  gone?: (id: string) => boolean;
  /** Whether this card is over: answered here, or taken back by the hub. */
  ended?: (id: string) => boolean;
  /** The hub said that the conversation is deleted: its plans and message cards wait no more. */
  deleted?: boolean;
}

/** The groups the counted rows make, by their top row's key: a row whose root went stands alone. */
const groupsOf = (rows: readonly ConversationTrayRow[], dropped?: ReadonlySet<string>) =>
  new Set<string>(rows.flatMap((row) => row.uncounted || dropped?.has(row.key) ? [] : row.root && !dropped?.has(row.root) ? row.root : row.key));

/** Draws the tray of a hub that sorts Needs you. The to-dos, cards and plans of `input` are that hub's. */
export function trayRows(input: TrayRowsInput, tray: ConversationTray): DrawnTray {
  const { conversation, todos, plans, feed, deferred = {}, answered = {} } = input;
  const hub = tray.entries, now = input.now ?? Date.now(), isMain = input.main === conversation;
  const lookup = input.lookup ?? makeSessionLookup(input.sessions);
  const byId = new Map(todos.map((todo) => [todo.id, todo]));
  const pending = new Map(input.interactions.filter(needsAnswer).map((ix) => [ix.id, ix]));
  const held = new Set(input.interactions.map((ix) => ix.id));
  const slots = new Map(taskCardSlots(conversation, input.cards ?? [], feed, plans, todos).map((card) => [card.todo_id, card]));
  const missing: DrawnTray["missing"] = {}, unread: string[] = [], toRead = new Set<string>();
  const since = (at?: string | null) => Date.parse(at ?? "") > tray.as_of;

  const taskRow = (key: string, todo: Todo, countsOpen = true) => {
    const own = entryStatus(todo, lookup, plans);
    return {
      kind: "task" as const, key, todo, countsOpen,
      status: (own === "not_started" && activeSubtaskStatus(todo.id, todos, lookup)) || own,
      card: slots.get(todo.id) ?? { id: key, todo_id: todo.id, at: todo.created_at, updated_at: todo.updated_at, state: "not_started" },
    };
  };
  /** The row's to-do. Null: still to be read, and its row counts. Undefined: the hub has it no more. */
  const todoOf = (name: TrayName | "fold", key: string) => {
    const id = key.slice(5), todo = byId.get(id);
    if (todo || input.gone?.(id)) return todo;
    (missing[name] ??= []).push(id);
    return null;
  };
  const sessionOf = (key: string) => {
    const at = key.indexOf("/");
    return lookup(key.slice(6, at), key.slice(at + 1));
  };
  /** An entry's rows without those over since the tray (`draw` gives undefined), and its number less them. */
  const drawn = <T,>(rows: readonly ConversationTrayRow[] = [], n = 0, draw: (row: ConversationTrayRow) => T | null | undefined) => {
    const kept: T[] = [], dropped = new Set<string>();
    for (const row of rows) {
      const item = draw(row);
      if (item) kept.push(item);
      else if (item === undefined) dropped.add(row.key);
    }
    return { items: kept, dropped, n: n - groupsOf(rows).size + groupsOf(rows, dropped).size };
  };

  const asksOf = (row: ConversationTrayStep) => (row.asks ?? []).flatMap((id) => pending.get(id) ?? []);
  // Everything the row asks was answered here, or ended by the hub's own word for each card. A card this page only has
  // not got, or that a list it read leaves out, says nothing: the row and its number stay until the hub's next tray.
  const asksOver = (row: ConversationTrayStep) =>
    (row.asks ?? []).every((id) => !pending.has(id) && (answered[id] ? !answered[id].handedBack : Boolean(input.ended?.(id))));
  /** The cards the row asks with that this page has never got, to be read: not here, even with the answer on the way, and
   *  not over. Whether there are any. */
  const lacks = (key: string, ...rows: ConversationTrayStep[]) => {
    const cards = rows.flatMap((row) => row.asks ?? []).filter((id) => !held.has(id) && !answered[id] && !input.ended?.(id));
    if (cards.length) [key, ...cards.map((id) => `card:${id}`)].forEach((wanted) => toRead.add(wanted));
    return cards.length > 0;
  };
  /** The place of a row whose content is still to be read; none once `over`, though still named, so that the read that
   *  said so is kept. */
  const unreadRow = (key: string, over = false) => {
    toRead.add(key);
    if (over) return undefined;
    unread.push(key);
    return null;
  };
  // Closed as far as this page knows, however late the hub sorted an older list. A start that failed is not, whenever it
  // failed last: it stays for its retry.
  const over = isClosedForHistory;
  // the supervisor's review also asks the owner to look: theirs, though the view of an older to-do does not say so
  const look = (todo: Todo) => { const ask = openAsk(todo); return Boolean(ask && !ask.outcome && reviewState(todo) === "pending_review"); };
  const putOff = (todo: Todo) => Date.parse(activeDecisionLater(todo)?.later_until ?? "") > now || Boolean(deferred[decisionLaterKey(todo)]) || decisionDismissed(todo);
  // closed, or a decision put off here
  const settled = (row: ConversationTrayStep, todo: Todo) => over(todo) || (!row.asks && !todo.start_error &&
    (todo.view?.reason === "owner_decides" || look(todo)) && heldDelivery(todo)?.unblock !== "user" && putOff(todo));

  const moved: ConversationTrayRow[] = [], ownAsks: Interaction[] = [];
  const needs = drawn<NeedsYouItem>(hub.needs_you?.rows, hub.needs_you?.n, (row) => {
    const { key } = row, asks = asksOf(row), id = key.slice(key.indexOf(":") + 1);
    if (key.startsWith("task:")) {
      const todo = todoOf("needs", key);
      if (!todo) return todo;
      const steps = row.steps?.flatMap((step): NonNullable<Extract<NeedsYouItem, { kind: "task" }>["steps"]> => {
        const child = todoOf("fold", step.key);
        if (child === null) return [{ kind: "unread", key: step.key }]; // it may be all the row waits for
        return !child || settled(step, child) || (step.asks && !step.stays && asksOver(step)) ? [] : [{ ...taskRow(step.key, child), asks: asksOf(step) }];
      });
      if (!steps?.length) {
        if ((row.asks || steps) && !row.stays && asksOver(row)) {
          moved.push(row);
          return undefined;
        }
        if (settled(row, todo)) return undefined;
      }
      const lacking = lacks(key, row, ...(row.steps ?? []));
      return { ...taskRow(key, todo), asks, ...(steps && { steps }), ...(lacking && { lacking }) };
    }
    if (key.startsWith("agent:")) {
      const first = asks[0];
      if (!first && asksOver(row)) {
        moved.push(row);
        return undefined;
      }
      lacks(key, row);
      if (!first) return unreadRow(key);
      const { machine_id, session_id, manager, cwd = "", session_title = "" } = first, background = session_id === input.backgroundSupervisor;
      const session: Session = sessionOf(key) ?? { machine_id, session_id, manager, cwd, state: "needs_you", status: "blocked",
        title: background ? backgroundSupervisorTitle() : session_title };
      return { kind: "agent", key, session: background ? { ...session, assistant: true } : session, asks };
    }
    if (key.startsWith("plan:")) return !plans[id] ? unreadRow(key, input.deleted) : plans[id].state === "open" ? { kind: "plan", key, plan: plans[id] } : undefined;
    if (key.startsWith("message:")) {
      const item = feed.find((it) => it.id === id);
      if (!item && !deferred[id]) return unreadRow(key, input.deleted);
      return item && messageWaits(item, deferred) ? { kind: "message", key, item } : undefined;
    }
    const card = asks[0];
    if (!card) {
      if (asksOver(row)) return undefined;
      lacks(key, row);
      return unreadRow(key);
    }
    if (!card.session_id) return { kind: "card", key, card, asks };
    ownAsks.push(card);
    return null;
  });

  const open = (name: TrayName | "fold") => (row: ConversationTrayRow): RunningItem | null | undefined => {
    if (!row.key.startsWith("task:")) {
      const session = sessionOf(row.key);
      return session && { kind: "agent", key: row.key, session, activity: backgroundWork(session) };
    }
    const todo = todoOf(name, row.key);
    return todo && (over(todo) ? undefined : { ...taskRow(row.key, todo, !row.uncounted), activity: taskBackgroundWork(todo, lookup) });
  };
  const verify = drawn(hub.verify?.rows, hub.verify?.n, (row) => {
    const todo = todoOf("verify", row.key);
    return todo && (over(todo) || putOff(todo) || (since(todo.updated_at) && reviewState(todo) !== "user_check") ? undefined : { ...taskRow(row.key, todo), asks: [] });
  });
  const parked = drawn(hub.parked?.rows, hub.parked?.n, open("parked"));
  const review = drawn(hub.review?.rows, hub.review?.n, open("review"));
  // a row is new until it is opened, here too; its number is the hub's less the ones opened or taken off here since
  let opened = 0;
  const finished = drawn(hub.finished?.rows, 0, (row): FinishedItem | null | undefined => {
    const todo = todoOf("finished", row.key);
    const at = todo ? finishedAt(todo, triage(todo, lookup, now)) : 0;
    const off = todo === undefined || (todo && isFinishedCleared(input.clearedFinished, todo.id, at));
    const fresh = !!row.fresh && !off && !(Date.parse(todo?.seen_at ?? "") >= at);
    if (row.fresh && !fresh) opened++;
    return off ? undefined : todo && { ...taskRow(row.key, todo), at, fresh };
  });

  // In progress: the hub's rows, then what came to it here since: tasks just answered, and tasks just handed out.
  const atWork = (row: RunningItem) => (row.kind === "agent" ? row.session.state === "working" : row.status === "working" || row.status === "waiting");
  const handedOut = (todo: Todo) => since(todo.updated_at) && !todo.done_at && todo.view?.section === "working" && todo.view.reason !== "queued";
  const ran = drawn(hub.running?.rows, hub.running?.n, open("running"));
  const added = moved.flatMap((row) => open("running")(row) ?? []).filter(atWork);
  const backlog = drawn(hub.running?.backlog, hub.running?.backlog_n, (row) => {
    const item = open("fold")(row);
    if (item?.kind !== "task" || !handedOut(item.todo) || !atWork(item)) return item;
    added.push(item);
    return undefined;
  });
  const shelved = drawn(hub.running?.shelved, 0, open("fold"));
  if (!hub.running?.more) {
    const listed = new Set(Object.values(hub).flatMap((entry) => [entry.rows, entry.shelved, entry.backlog].flatMap((rows) =>
      (rows ?? []).flatMap((row: ConversationTrayRow) => [row.key, ...(row.steps ?? []).map((step) => step.key)]))) as string[]);
    for (const todo of todos) {
      const key = `task:${todo.id}`;
      if (!listed.has(key) && handedOut(todo) && taskInConversation(todo, conversation, isMain)) added.push(taskRow(key, todo));
    }
  }
  const running = [...ran.items, ...added];
  const rootsOf = (items: readonly RunningItem[], rows: readonly ConversationTrayRow[] = [], dropped: ReadonlySet<string>) => {
    const hubRoot = new Map(rows.map((row) => [row.key as string, row.root && !dropped.has(row.root) ? row.root.slice(5) : undefined]));
    return new Map(items.flatMap((item) => (item.kind === "task" ? [[item.todo.id, hubRoot.get(item.key) ?? item.todo.id]] : [])));
  };
  const runningRoots = rootsOf(running, [...hub.running?.rows ?? [], ...hub.running?.shelved ?? []], ran.dropped);
  let n = ran.n;
  if (added.length) {
    const before = groupsOf(hub.running?.rows ?? [], ran.dropped), after = new Set(before);
    const here = new Set(added.map((item) => item.key)), local = trayTaskRoots(running, todos);
    for (const item of running) {
      if (item.kind !== "task") {
        after.add(item.key);
        continue;
      }
      const root = local.get(item.todo.id)!, mine = here.has(`task:${root}`);
      if (!mine && !here.has(item.key)) continue;
      after.delete(item.key); // its row folds under one that just came
      runningRoots.set(item.todo.id, mine ? root : runningRoots.get(root) ?? root);
      after.add(`task:${runningRoots.get(item.todo.id)}`);
    }
    n += after.size - before.size;
  }
  return {
    entries: {
      needsYou: needs.items, verify: verify.items, running, runningRoots, shelved: shelved.items,
      backlog: backlog.items, backlogRoots: rootsOf(backlog.items, hub.running?.backlog, backlog.dropped), backlogCount: backlog.n,
      parked: parked.items, review: review.items, finished: finished.items,
    },
    ownAsks,
    counts: { needs: needs.n, running: n, verify: verify.n, parked: parked.n, review: review.n, finished: Math.max(0, (hub.finished?.n ?? 0) - opened) },
    missing, unread, toRead: [...toRead],
  };
}
