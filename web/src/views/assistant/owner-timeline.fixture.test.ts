// What the owner said or chose stays in the main conversation's timeline while the rounds around it go to Background
// activity, on the examples the apps share (spec/fixtures/owner-timeline/README.md; iOS: OwnerTimelineTests).
import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { displayLines, type FeedItem } from "../../lib/feed";
import { splitBackgroundActivity } from "../../lib/quiet-activity";
import { projectChatLines, type ChatLine } from "../../lib/turns";
import type { Item } from "../../lib/types";
import { groupAssistantLines } from "./Handoff";

interface Sample {
  name: string;
  options?: { live?: boolean };
  items: Item[];
  feed: FeedItem[];
  timeline: string[];
  background: string[];
  folded?: string[];
}
const { cases } = JSON.parse(readFileSync("../spec/fixtures/owner-timeline/cases.json", "utf8")) as { cases: Sample[] };

const base = (id: string) => id.split("#")[0]!;
/** The words a line shows without being opened: its input and its last words. */
const shown = (line: ChatLine): string[] => line.kind === "segment"
  ? [line.seg.user?.id, line.seg.answer?.id].filter((id) => id !== undefined).map(base) : [];
const held = (line: ChatLine): string[] => line.kind === "supervision" ? line.lines.flatMap(held) : shown(line);

/** The main conversation as ChatView draws it: `pushGrading` puts its background rounds in joined rows of the timeline,
 *  else they are only in Background activity. */
function draw({ items, feed, options }: Sample, pushGrading: boolean, main = true) {
  const { lines, inlineBackgroundFold } = projectChatLines(items, { background: main, main, pushGrading, live: options?.live, collaborationRoles: true });
  const split = splitBackgroundActivity(lines, feed);
  const timeline = inlineBackgroundFold ? lines.filter((line) => line.kind !== "supervision" || !line.activity || line.foldCategory !== undefined) : split.timeline;
  const rows = groupAssistantLines(displayLines(timeline, split.timelineFeed), { internalReviews: inlineBackgroundFold, coalesceBackground: inlineBackgroundFold });
  return {
    timeline: rows.flatMap((row): string[] => row.kind === "chat" ? shown(row.line) : row.kind === "feed" ? [row.item.id]
      : row.kind === "handoff_run" || row.kind === "inbox_forward_run" ? row.items.map((item) => item.id) : []),
    background: split.activity.flatMap(({ line, feed: cards }) => [...held(line), ...cards.map((card) => card.id)]),
  };
}

describe.each([["Background activity", false], ["rows in the timeline", true]] as const)("the owner's words in the main conversation (shared examples), rounds in %s", (_where, pushGrading) => {
  it.each(cases.map((sample) => [sample.name, sample] as const))("%s", (_name, sample) => {
    const { timeline, background } = draw(sample, pushGrading);
    const owners = new Set(sample.timeline);
    expect(timeline.filter((id) => owners.has(id))).toEqual(sample.timeline);
    expect(background.filter((id) => sample.background.includes(id)).sort()).toEqual([...sample.background].sort());
    // A card is drawn once, in one place or the other.
    expect([...timeline, ...background].filter((id) => sample.feed.some((card) => card.id === id)).sort()).toEqual(sample.feed.map((card) => card.id).sort());
    expect(timeline.filter((id) => sample.background.includes(id) || sample.folded?.includes(id))).toEqual([]);
  });
});

it("hides nothing of another conversation", () => {
  for (const sample of cases) {
    const { timeline, background } = draw(sample, true, false);
    expect(background).toEqual([]);
    for (const id of [...sample.timeline, ...sample.feed.map((card) => card.id)]) expect(timeline).toContain(id);
  }
});
