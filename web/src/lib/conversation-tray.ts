import type { AssistantEntries, FinishedItem, NeedsYouItem, RunningItem } from "./assistant-entries";
import type { ConversationTray, ConversationTrayRow } from "./conversation-tray-wire";
import { trayTaskRoots } from "./parked-task-roots";
import { isClosedForHistory, type Todo } from "./todos";

// A conversation's tray as the manager sorts it (#25810, docs/protocol/protocol.md "Conversation tray"): the hub sends
// it with the feed and as assistant_tray, and the web draws In progress from it. The web counts nothing itself: In
// progress's number is the tray's, and against a hub without trays the entry shows no number and still opens
// (#25810 D5). Finished follows (#32793): the hub picks it by close time over every to-do, so a task closed today that
// the bounded list leaves out is still listed. The other entries keep the web's own sorting until they move too.

/** Whether next replaces the tray kept: a new epoch (the manager restarted), or a rev at least as high in the same one. */
export function newerTray(kept: ConversationTray | undefined, next: ConversationTray): boolean {
  return !kept || kept.epoch !== next.epoch || next.rev >= kept.rev;
}

/** What the tray says of In progress, applied to the web's own entries: the rows the hub lists, in its order and folded
 *  under its roots, and its number. A row is drawn from the web's own item for the same key, wherever the web filed it
 *  (In progress, shelved, Parked, Persona reviewing); a row the web files under Needs you or To verify stays there, as a
 *  card the owner just got is newer than the tray, and a task row the web knows nothing of yet is listed in `unknown`
 *  for a single-row read by id (lib/todo-lookup) while keeping the hub's count honest (less top-level rows already
 *  claimed by local Needs you / To verify). A row the web has in In progress that the tray does not list stays at the
 *  foot: the owner just moved it there (an answered card) and the next tray says where it goes. Without a tray, or one
 *  that does not sort In progress, the entries are the web's and the number unknown. */
export function withTrayRunning(
  entries: AssistantEntries,
  tray: ConversationTray | undefined,
  visibleNeedsYou: readonly NeedsYouItem[] = entries.needsYou,
  allTodos: readonly Todo[] = [],
): { entries: AssistantEntries; running?: number; backlogCount?: number; unknown: string[] } {
  const hub = tray?.entries.running;
  if (!hub) return { entries, unknown: [] };
  const owners = new Set<string>([...visibleNeedsYou, ...entries.verify].map((item) => item.key));
  const items = new Map<string, RunningItem>();
  for (const item of [...entries.running, ...entries.shelved, ...entries.backlog, ...entries.parked, ...entries.review]) items.set(item.key, item);
  // Items in raw `entries.needsYou` that did not claim visible ownership (e.g. an unescalated ordinary permission
  // filtered out by `directUserWaiting` on the main chat) remain renderable under In progress so neither count nor row vanishes.
  for (const item of entries.needsYou) {
    if (owners.has(item.key) || items.has(item.key)) continue;
    if (item.kind === "task" && !isClosedForHistory(item.todo)) {
      const card = item.card ?? {
        id: item.key,
        todo_id: item.todo.id,
        state: item.status,
        at: item.todo.created_at,
        updated_at: item.todo.updated_at,
      };
      items.set(item.key, { kind: "task", key: item.key, card, todo: item.todo, status: item.status, countsOpen: item.countsOpen });
    } else if (item.kind === "agent") {
      items.set(item.key, { kind: "agent", key: item.key, session: item.session });
    }
  }
  const localFinished = new Set<string>(entries.finished.map((item) => item.key));
  const wireRows = hub.rows ?? [];
  const excludedRoots = new Set<string>();
  const excludedCountedGroups = new Set<string>();
  const survivorsByExcludedRoot = new Map<string, ConversationTrayRow[]>();
  const unknownTop: string[] = [];
  const unknownNested: string[] = [];
  const seenUnknown = new Set<string>();
  for (const row of wireRows) {
    if (owners.has(row.key)) {
      if (!row.root) {
        excludedRoots.add(row.key);
        if (!row.uncounted) excludedCountedGroups.add(row.key);
      } else if (owners.has(row.root) && !row.uncounted) {
        excludedCountedGroups.add(row.root);
      }
      continue;
    }
    const isTask = row.key.startsWith("task:");
    const hasItem = items.has(row.key);
    const doneLocally = localFinished.has(row.key);
    if (row.root && owners.has(row.root)) {
      if (!row.uncounted) excludedCountedGroups.add(row.root);
      if (!doneLocally && (hasItem || isTask)) {
        const list = survivorsByExcludedRoot.get(row.root);
        if (list) list.push(row);
        else survivorsByExcludedRoot.set(row.root, [row]);
      }
    }
    if (!hasItem && !doneLocally && isTask) {
      const id = row.key.slice(5);
      if (id && !seenUnknown.has(id)) {
        seenUnknown.add(id);
        (!row.root || owners.has(row.root) ? unknownTop : unknownNested).push(id);
      }
    }
  }
  const reparentedRoots = new Map<string, string>();
  let countDelta = 0;
  for (const [rootKey, survivors] of survivorsByExcludedRoot) {
    const drawable = survivors.map((row) => items.get(row.key)).filter((item): item is RunningItem => Boolean(item));
    const localRoots = trayTaskRoots(drawable, allTodos);
    for (const [id, root] of localRoots) reparentedRoots.set(id, root);
    if (excludedRoots.has(rootKey) && excludedCountedGroups.has(rootKey)) {
      // Only promoted groups that contain at least one counted row count toward n (conversation-tray-wire.ts).
      const countedPromoted = new Set<string>();
      let hasUnknownCountedSurvivor = false;
      for (const row of survivors) {
        if (row.uncounted) continue;
        const item = items.get(row.key);
        if (item) {
          countedPromoted.add(item.kind === "agent" ? item.key : `task:${localRoots.get(item.todo.id) ?? item.todo.id}`);
        } else {
          hasUnknownCountedSurvivor = true;
        }
      }
      if (countedPromoted.size === 0 && !hasUnknownCountedSurvivor) countDelta -= 1;
      else if (countedPromoted.size > 1) countDelta += countedPromoted.size - 1;
    }
  }
  for (const rootKey of excludedCountedGroups) {
    if (excludedRoots.has(rootKey) && !survivorsByExcludedRoot.has(rootKey)) countDelta -= 1;
  }
  const unknown = [...unknownTop, ...unknownNested];
  // Only suppress a local running/backlog item when another entry in this pass actually renders it
  // (running, shelved, backlog, parked, review, or an already-present local Needs you / To verify / Finished item).
  const listed = new Set<string>([
    ...wireRows,
    ...(hub.shelved ?? []),
    ...(hub.backlog ?? []),
    ...(tray.entries.parked?.rows ?? []),
    ...(tray.entries.review?.rows ?? []),
    ...(tray.entries.verify?.rows ?? []).filter((row) => owners.has(row.key)),
    ...(tray.entries.finished?.rows ?? []).filter((row) => localFinished.has(row.key)),
  ].map((row) => row.key));
  const roots = new Map<string, string>();
  const backlogRoots = new Map<string, string>();
  const pick = (rows: readonly ConversationTrayRow[] = [], targetRoots: Map<string, string>, allowReparent = false) => rows.flatMap((row) => {
    const item = owners.has(row.key) ? undefined : items.get(row.key);
    if (!item) return [];
    if (item.kind === "task") {
      if (row.root && owners.has(row.root)) {
        targetRoots.set(item.todo.id, allowReparent ? (reparentedRoots.get(item.todo.id) ?? item.todo.id) : item.todo.id);
      } else {
        targetRoots.set(item.todo.id, row.root?.startsWith("task:") ? row.root.slice("task:".length) : item.todo.id);
      }
    }
    return [item];
  });
  const running = pick(hub.rows, roots, true);
  const shelved = pick(hub.shelved, roots, false);
  const backlog = pick(hub.backlog, backlogRoots, false);
  for (const item of entries.running) {
    if (listed.has(item.key)) continue;
    running.push(item);
    if (item.kind === "task") roots.set(item.todo.id, entries.runningRoots.get(item.todo.id) ?? item.todo.id);
  }
  let addedBacklog = false;
  for (const item of entries.backlog) {
    if (listed.has(item.key)) continue;
    backlog.push(item);
    addedBacklog = true;
    if (item.kind === "task") backlogRoots.set(item.todo.id, entries.backlogRoots.get(item.todo.id) ?? item.todo.id);
  }
  const taken = new Set([...running, ...shelved, ...backlog].map((item) => item.key));
  const parked = tray.entries.parked
    ? (tray.entries.parked.rows ?? []).flatMap((row) => {
      if (owners.has(row.key) || taken.has(row.key)) return [];
      const item = items.get(row.key);
      return item ? [item] : [];
    })
    : entries.parked.filter((item) => !taken.has(item.key));
  const parkedKeys = new Set(parked.map((item) => item.key));
  const seenReview = new Set<string>();
  const review = tray.entries.review
    ? [
      ...(tray.entries.review.rows ?? []).flatMap((row) => {
        if (owners.has(row.key) || taken.has(row.key) || parkedKeys.has(row.key) || seenReview.has(row.key)) return [];
        const item = items.get(row.key);
        if (!item) return [];
        seenReview.add(item.key);
        return [item];
      }),
      ...entries.review.filter((item) => {
        if (listed.has(item.key) || taken.has(item.key) || parkedKeys.has(item.key) || seenReview.has(item.key)) return false;
        seenReview.add(item.key);
        return true;
      }),
    ]
    : entries.review.filter((item) => !taken.has(item.key) && !parkedKeys.has(item.key));
  const backlogTop = new Set<string>();
  for (const item of backlog) {
    if (item.kind === "task") backlogTop.add(backlogRoots.get(item.todo.id) ?? item.todo.id);
  }
  const backlogCount = addedBacklog ? Math.max(hub.backlog_n ?? 0, backlogTop.size) : (hub.backlog_n ?? backlogTop.size);
  return {
    entries: {
      ...entries, running, shelved, backlog, runningRoots: roots, backlogRoots, backlogCount,
      parked,
      review,
    },
    running: Math.max(0, hub.n + countDelta),
    backlogCount,
    unknown,
  };
}

/** What the tray says of Finished, applied to the web's own entries: the rows the hub lists, in its order, each drawn
 *  from the web's own Finished item for the same key; a row the hub no longer lists is gone. A row is new while both
 *  say so (opening it here marks it seen before the next tray). A row the web cannot draw is left out: one this
 *  browser took off with its × (lib/finished-cleared), or a to-do the bounded list lacks, whose id is in `unknown` for
 *  one read by id (lib/todo-lookup); once it arrives the web files it under Finished. The number is the hub's, less
 *  the new rows not drawn. Without a tray, or one that does not sort Finished, the entries are the web's and the
 *  number unknown. */
export function withTrayFinished(entries: AssistantEntries, tray: ConversationTray | undefined): { entries: AssistantEntries; finished?: number; unknown: string[] } {
  const hub = tray?.entries.finished;
  if (!hub) return { entries, unknown: [] };
  const items = new Map<string, FinishedItem>(entries.finished.map((item) => [item.key, item]));
  const finished: FinishedItem[] = [];
  const unknown: string[] = [];
  let notNew = 0; // new rows the hub counts that are not drawn new here
  for (const row of hub.rows ?? []) {
    const item = items.get(row.key);
    if (!item) {
      if (row.fresh) notNew++;
      if (row.key.startsWith("task:")) unknown.push(row.key.slice("task:".length));
      continue;
    }
    const fresh = !!row.fresh && item.fresh;
    if (row.fresh && !fresh) notNew++;
    finished.push(fresh === item.fresh ? item : { ...item, fresh });
  }
  return { entries: { ...entries, finished }, finished: Math.max(0, hub.n - notNew), unknown };
}
