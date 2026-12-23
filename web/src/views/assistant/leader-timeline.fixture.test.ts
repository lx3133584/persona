// The direction leader conversation's Focused view, row by row, on the examples the apps share
// (spec/fixtures/leader-timeline/README.md; iOS: LeaderTimelineTests).
import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { displayLines, type FeedItem } from "../../lib/feed";
import type { LeaderTimelineMode } from "../../lib/main-chat-fold";
import { splitBackgroundActivity } from "../../lib/quiet-activity";
import { projectChatLines, type ChatLine } from "../../lib/turns";
import type { Item } from "../../lib/types";
import { groupAssistantLines, type GroupedDisplayLine } from "./Handoff";

type Row = string | { fold: string[] } | { line: string };
interface Sample {
  name: string;
  options?: { live?: boolean; needs_you?: boolean; attention?: boolean };
  items: Item[];
  feed: FeedItem[];
  rows: Row[];
}
const read = <T,>(file: string) => JSON.parse(readFileSync(`../spec/fixtures/leader-timeline/${file}`, "utf8")) as T;
const { cases } = read<{ cases: Sample[] }>("cases.json");
const conversation = { name: "conversation", ...read<Omit<Sample, "name">>("conversation.json") };

const base = (id: string) => id.split("#")[0]!;
/** The items a line shows at the top level: its input and its last words. */
function shown(line: ChatLine): Row[] {
  if (line.kind === "supervision") return [{ line: base(line.lines.flatMap(inputs)[0]!) }];
  if (line.kind === "segment") return [line.seg.user?.id, line.seg.answer?.id].filter((id) => id !== undefined).map(base);
  return line.kind === "recaps" ? line.items.map((it) => base(it.id)) : [base(line.item.id)];
}
const inputs = (line: ChatLine): string[] => (line.kind === "segment" && line.seg.user ? [line.seg.user.id] : []);

function rows({ items, feed, options }: Sample, mode: LeaderTimelineMode): Row[] {
  const { lines, leaderFold } = projectChatLines(items, {
    background: true, leaderTimelineMode: mode, collaborationRoles: true,
    live: options?.live, needsYou: options?.needs_you, latestReplyNeedsAttention: options?.attention,
  });
  const split = splitBackgroundActivity(lines, feed, undefined, leaderFold);
  const timeline = leaderFold ? lines : split.timeline;
  return groupAssistantLines(displayLines(timeline, split.timelineFeed), {
    internalReviews: leaderFold, coalesceBackground: leaderFold, leaderFocused: leaderFold,
  }).flatMap((row: GroupedDisplayLine): Row[] => {
    switch (row.kind) {
      case "background_group": return [{ fold: (row.entries ?? row.lines.map((line) => ({ kind: "chat" as const, id: line.id, line })))
        .map((entry) => (entry.kind === "chat" ? base((entry.line as ChatLine & { lines: ChatLine[] }).lines.flatMap(inputs)[0]!) : entry.kind === "feed" ? entry.item.id : entry.id)) }];
      case "chat": return shown(row.line);
      case "feed": return [row.item.id];
      case "handoff_run": case "inbox_forward_run": return row.items.map((item) => item.id);
      default: return [];
    }
  });
}

describe("leader conversation, Focused view (shared examples)", () => {
  it.each([...cases, conversation].map((sample) => [sample.name, sample] as const))("%s", (_name, sample) => {
    expect(rows(sample, "focused")).toEqual(sample.rows);
  });
  it("covers what must never fold", () => expect(cases.length).toBeGreaterThanOrEqual(25));
});

describe("leader conversation, Full log (shared examples)", () => {
  it.each([...cases, conversation].map((sample) => [sample.name, sample] as const))("%s: shows every input and card, none folded", (_name, sample) => {
    const full = rows(sample, "full");
    expect(full.filter((row) => typeof row !== "string")).toEqual([]);
    for (const it of sample.items) if (it.role === "user" && it.kind === "text") expect(full).toContain(base(it.id));
    for (const it of sample.feed) expect(full).toContain(it.id);
  });
});

// What notify_user and phone_notify answer in every language, as the server writes it (server/internal/assistant/notifygate).
const { receipts } = read<{ receipts: { tool: string; outcome: string; lang: string; held: boolean; text: string }[] }>("notify-receipts.json");

describe("a background notice in a leader conversation (shared receipts)", () => {
  it.each(receipts.map((r) => [`${r.tool} ${r.outcome} ${r.lang}`, r] as const))("%s", (_name, { tool, held, text }) => {
    const item = (seq: number, fields: Partial<Item>): Item => ({ id: `i${seq}#0`, seq, role: "user", kind: "text", ...fields });
    const items = (failed: boolean) => [
      item(1, { text: "Example supervision digest.", source: { kind: "supervision" }, injected: { kind: "system", state: "supervise", level: "triage", line: "Supervision" } }),
      item(2, { role: "assistant", kind: "tool_use", tool_name: `mcp__persona__${tool}`, tool_use_id: "call", tool_input: { title: "Example", body: "Example news.", push_level: "P1" } }),
      item(3, { kind: "tool_result", tool_use_id: "call", text, is_error: failed }),
      item(4, { role: "assistant", text: "Example reply." }),
    ];
    const seen = (failed: boolean) => rows({ name: "receipt", items: items(failed), feed: [], rows: [] }, "focused");
    expect(seen(false)).toEqual(held ? [{ fold: ["i1"] }] : ["i1", "i4"]);
    expect(seen(true)).toEqual(["i1", "i4"]);
  });
});
