import type { FeedItem } from "./feed";
import type { ChatLine } from "./turns";
import { timeOrNaN as time } from "./times";

type QuietRound = Extract<ChatLine, { kind: "supervision" }>;
export interface BackgroundActivityRound {
  line: QuietRound;
  feed: FeedItem[];
}

const ROUND_FEED: ReadonlySet<FeedItem["kind"]> = new Set(["task", "routed", "answered"]);

/** What the owner picked on a card or said to a task, and anything not known to be the assistant's or nobody's. A record from
 *  a hub that does not say (`whose`) tells by who wrote it. iOS `FeedItem.isOwners` (spec/fixtures/owner-timeline). */
const isOwners = (item: FeedItem) =>
  item.kind !== "task" && !/^(assistant|nobody)$/.test(String(item.whose ?? (item.kind === "routed" ? item.body?.from : item.body?.by)));

/** A round in Background activity: quiet supervision, or any round lib/main-chat-fold.ts classified (both mark `activity`). */
function isBackgroundRound(line: ChatLine): line is QuietRound {
  return line.kind === "supervision" && (line.activity === true || line.foldCategory !== undefined);
}

/** Feed written during a background round: [its first input, the next real input). That is long after its work is done, so
 *  what the owner picked or said meanwhile never moves, nor do other cards. */
export function inRound(item: FeedItem, line: QuietRound): boolean {
  if (!ROUND_FEED.has(item.kind) || isOwners(item)) return false;
  const at = time(item.at);
  // Missing boundaries parse as NaN. Only the far boundary may be open.
  return at >= time(line.start) && !(at >= time(line.until));
}

/** Split before disclosure or day dividers: hidden rounds and their cards never create an empty main-timeline row/day.
 *  `feedInPlace` (a leader conversation's Focused view): every card stays at its time, where groupAssistantLines joins the
 *  assistant's to the rounds around them. A round lasts until the next input, so what the owner said or picked meanwhile
 *  was hidden in it. */
export function splitBackgroundActivity(lines: ChatLine[], feed: FeedItem[], from?: number, feedInPlace = false): {
  timeline: ChatLine[];
  timelineFeed: FeedItem[];
  activity: BackgroundActivityRound[];
} {
  const timeline: ChatLine[] = [];
  const activity: BackgroundActivityRound[] = [];
  const hidden = new Set<string>();
  for (const line of lines) {
    if (!isBackgroundRound(line)) {
      timeline.push(line);
      continue;
    }
    const cards = feedInPlace ? [] : feed.filter((item) => (from === undefined || time(item.at) >= from) && inRound(item, line));
    for (const item of cards) hidden.add(item.id);
    activity.push({ line, feed: cards });
  }
  return {
    timeline,
    timelineFeed: hidden.size ? feed.filter((item) => !hidden.has(item.id)) : feed,
    activity,
  };
}
