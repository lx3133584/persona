import { draftBlank } from "../../lib/draft-blank";

/** Untouched automatic generations, kept only so closing and reopening the editor does not draft again. Unlike
 *  unsentReplies these never overlay a newer AI draft on its card, and never mark that card as edited. */
export const generatedReplies = new Map<string, string>();

/** The drafts each item's reply box has held, until a reply is sent: a blank of one replaced since is one in its text too. */
export const heldDrafts = new Map<string, Set<string>>();

export function holdDraft(key: string, draft: string | undefined) {
  if (draft) heldDrafts.set(key, (heldDrafts.get(key) ?? new Set()).add(draft));
}

/** The blank `text`, a reply to the item, still has to fill in, which keeps Send off; `draft`: the item's own now. */
export function replyBlank(key: string, text: string, draft: string | undefined): string | undefined {
  return draftBlank(text, draft, ...heldDrafts.get(key) ?? []);
}
