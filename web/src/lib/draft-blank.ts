// The blanks a reply draft leaves to fill in, 【…】 or {{…}} (spec/fixtures/reply-draft, the hub's inboxsend.CheckBlank,
// iOS ReplyDraftText). Only the drafts tell what is one: a pair of brackets in the reply that says no more than a part of
// what a blank of theirs says, spaces aside, is that blank, not filled in. The owner's own brackets go out otherwise.

const pairs = (text = "") => text.match(/【[^【】]*】|\{\{[^{}]*\}\}/g) ?? [];
const says = (pair: string) => pair.replace(/[\p{White_Space}【】{}]/gu, "");

/** The first blank of `drafts` still in `text`, as `text` has it; undefined when none is. */
export function draftBlank(text: string, ...drafts: (string | undefined)[]): string | undefined {
  // over more than one line a draft's are words, or code
  const blanks = drafts.flatMap((draft) => pairs(draft)).filter((pair) => !pair.includes("\n")).map(says);
  return pairs(text).find((pair) => blanks.some((blank) => blank.includes(says(pair))));
}
