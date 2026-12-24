import { api, ApiError, credentialOwner, enc } from "./api";
import { loadFeed, pendingFeedReader, setTrayRead, type FeedPage } from "./feed";
import { getState, liveConnection, readPendingCards } from "./store";

// Reads what a conversation's tray lists in Needs you and this page has not got (lib/tray-rows.ts `toRead`), in two lanes:
// cards from the hub's pending list, plans and message cards from the feed's pending lane, which has every open one however
// old. Each lane is read whole, so one read tells of all its rows:
// - it failed: again within 15, 30 and then 60 seconds, as long as a row is missing;
// - it was refused: not again by itself, only on Retry;
// - the hub said that the conversation is deleted (`trayDeleted`): what it was read for is over with it;
// - it came whole without a row: that one keeps its place and its count, which are the tray's alone, and says that it may
//   be handled already (`trayOver`). It is read once more for a tray sent later. Until a connection said what this page
//   can draw the hub leaves some cards out, so for the same tray cards are also read once more after a read without one,
//   and once on another connection; then the hub is asked for its tray again.
// Loaded only when a row needs it.

const RETRY_MS = [15_000, 30_000, 60_000];
const REFUSED = [401, 403, 404, 410];

interface Lane {
  /** The keys the last read was for, and those of the one that is out. */
  known: Set<string>;
  asking?: readonly string[];
  tries: number;
  next: number;
  end?: "whole" | "refused";
  /** The tray the last read was for, and the connection it was asked on. */
  tray?: string;
  link: number;
  /** The tray for which a read came whole, on whatever connection. */
  whole?: { tray?: string };
  over: Set<string>;
  deleted?: boolean;
}
const NAMES = ["cards", "feed"] as const;
type LaneName = (typeof NAMES)[number];
const lanes = new Map<string, Lane>();
const listeners = new Set<() => void>();
const laneOf = (key: string): LaneName => /^(plan|message):/.test(key) ? "feed" : "cards";
const laneKey = (conversation: string, name: LaneName) => JSON.stringify([credentialOwner(), conversation, name]);
const tell = () => listeners.forEach((listener) => listener());
const show = (conversation: string) => {
  const read = NAMES.flatMap((name) => lanes.get(laneKey(conversation, name)) ?? []);
  setTrayRead(conversation, read.flatMap((lane) => [...lane.over]), read.some((lane) => lane.deleted));
};

export function subscribeTrayContents(listener: () => void) {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

/** Whether a read came back without this row's content. */
export function trayContentFailed(conversation: string, key: string): boolean {
  const lane = lanes.get(laneKey(conversation, laneOf(key)));
  return Boolean(lane && !lane.asking && lane.known.has(key));
}

/** The feed's pending lane; whether it was read to its end. The newest item is only in `items`, as the timeline's: it is
 *  kept when it is a message card, and the timeline and its cursors stay where they are. */
async function readPendingFeed(conversation: string): Promise<boolean> {
  const { endpoint, headers, current, revision, apply, applyTray } = pendingFeedReader(conversation);
  const seen = new Set<string>();
  let readingAt = revision(), page = await api<FeedPage>(`${endpoint}?tail=1&plans=ref`, { headers });
  if (!page.watermark) { // a manager without the feed's tail
    await loadFeed(conversation);
    return false;
  }
  if (current()) applyTray(page, readingAt);
  while (current()) {
    const newest = (page.items ?? []).filter((item) => item.kind === "message");
    apply({ items: newest.concat(page.pending_items ?? []), plans: page.plans }, readingAt);
    const cursor = page.pending_cursor;
    if (!cursor) return true;
    if (seen.has(cursor)) return false;
    seen.add(cursor);
    readingAt = revision();
    page = await api<FeedPage>(`${endpoint}?pending_cursor=${enc(cursor)}&plans=ref`, { headers });
  }
  return false;
}

/** Has the hub's tray once more, for a card the hub's whole list does not have. */
async function readTray(conversation: string) {
  const { endpoint, headers, current, revision, applyTray } = pendingFeedReader(conversation), readingAt = revision();
  const page = await api<FeedPage>(`${endpoint}?tail=1&plans=ref`, { headers });
  if (current()) applyTray(page, readingAt);
}

async function readLane(conversation: string, name: LaneName, lane: Lane, asking: readonly string[], tray?: string) {
  lane.asking = asking;
  lane.tray = tray;
  lane.link = liveConnection();
  tell();
  let end: Lane["end"], whole = false;
  try {
    whole = await (name === "cards" ? readPendingCards() : readPendingFeed(conversation));
    const linked = lane.link > 0 && lane.link === liveConnection(), again = lane.whole && lane.whole.tray === tray;
    if (whole && (name === "feed" || linked || again)) end = "whole";
    if (whole) lane.whole = { tray };
  } catch (error) {
    if (error instanceof ApiError && REFUSED.includes(error.status)) end = "refused";
    lane.deleted = error instanceof ApiError && error.status === 410 && error.code === "conversation_deleted";
  }
  lane.asking = undefined;
  lane.known = new Set(asking);
  lane.end = end;
  lane.next = Date.now() + RETRY_MS[Math.min(lane.tries++, RETRY_MS.length - 1)];
  if (whole || lane.deleted) lane.over = new Set(asking); // what came is here now, and no longer looked for
  show(conversation);
  tell();
  if (end !== "whole" || name !== "cards" || !lane.link) return;
  const here = new Set(getState().interactions.map((ix) => `card:${ix.id}`));
  if (asking.some((key) => key.startsWith("card:") && !here.has(key))) await readTray(conversation).catch(() => {});
}

/** Reads the rows `keys` of a conversation's tray that are due; `force` (Retry) reads them now. `tray`: which tray lists
 *  them. */
export function readTrayContents(conversation: string, keys: readonly string[], { force = false, tray }: { force?: boolean; tray?: string } = {}) {
  const now = Date.now(), link = liveConnection();
  for (const name of NAMES) {
    const id = laneKey(conversation, name), wanted = keys.filter((key) => laneOf(key) === name);
    let lane = lanes.get(id);
    if (lane?.asking || (force && !wanted.length)) continue;
    if (!wanted.length) { // they came: read at once if one goes missing again
      lanes.delete(id);
      continue;
    }
    if (!lane) lanes.set(id, lane = { known: new Set(), tries: 0, next: 0, link, over: new Set() });
    if (!force) for (const set of [lane.known, lane.over]) set.forEach((key) => { if (!wanted.includes(key)) set.delete(key); });
    const due = force || wanted.some((key) => !lane.known.has(key)) ||
      (lane.end !== "refused" && ((name === "cards" && link && link !== lane.link) || (now >= lane.next && (!lane.end || lane.tray !== tray))));
    if (due) void readLane(conversation, name, lane, force ? [...new Set([...lane.known, ...wanted])] : wanted, tray);
  }
  show(conversation);
}
