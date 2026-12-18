import type { AssistantEntries, FinishedItem, RunningItem } from "./assistant-entries";
import type { ConversationTray, ConversationTrayRow } from "./conversation-tray-wire";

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
 *  card the owner just got is newer than the tray, and a row the web knows nothing of yet is left out until it does.
 *  A row the web has in In progress that the tray does not list stays at the foot: the owner just moved it there (an
 *  answered card) and the next tray says where it goes. Without a tray, or one that does not sort In progress, the
 *  entries are the web's and the number unknown. */
export function withTrayRunning(entries: AssistantEntries, tray: ConversationTray | undefined): { entries: AssistantEntries; running?: number; backlogCount?: number } {
  const hub = tray?.entries.running;
  if (!hub) return { entries };
  const items = new Map<string, RunningItem>();
  for (const item of [...entries.running, ...entries.shelved, ...entries.backlog, ...entries.parked, ...entries.review]) items.set(item.key, item);
  const owners = new Set<string>([...entries.needsYou, ...entries.verify].map((item) => item.key));
  const localFinished = new Set<string>(entries.finished.map((item) => item.key));
  // Only suppress a local running/backlog item when another entry in this pass actually renders it
  // (running, shelved, backlog, parked, review, or an already-present local Needs you / To verify / Finished item).
  const listed = new Set<string>([
    ...(hub.rows ?? []),
    ...(hub.shelved ?? []),
    ...(hub.backlog ?? []),
    ...(tray.entries.parked?.rows ?? []),
    ...(tray.entries.review?.rows ?? []),
    ...(tray.entries.verify?.rows ?? []).filter((row) => owners.has(row.key)),
    ...(tray.entries.finished?.rows ?? []).filter((row) => localFinished.has(row.key)),
  ].map((row) => row.key));
  const roots = new Map<string, string>();
  const backlogRoots = new Map<string, string>();
  const pick = (rows: readonly ConversationTrayRow[] = [], targetRoots: Map<string, string>) => rows.flatMap((row) => {
    const item = owners.has(row.key) ? undefined : items.get(row.key);
    if (!item) return [];
    if (item.kind === "task") targetRoots.set(item.todo.id, row.root?.startsWith("task:") ? row.root.slice("task:".length) : item.todo.id);
    return [item];
  });
  const running = pick(hub.rows, roots);
  const shelved = pick(hub.shelved, roots);
  const backlog = pick(hub.backlog, backlogRoots);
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
    running: hub.n,
    backlogCount,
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
