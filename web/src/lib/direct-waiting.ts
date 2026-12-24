import { needsAnswer } from "./format";
import type { Interaction } from "./types";

/** A supervisor (`ask_escalate`) or the assistant (`agents.delegate`) explicitly passed this card to the owner with
 *  context (`server/internal/assistant/ask_route.go` `ringAsks`). */
export function hasEscalationContext(ix: Interaction): boolean {
  return Boolean(ix.delegate && Object.values(ix.delegate).some((v) => typeof v === "string" && v.trim()));
}

/** Current cards only its user can answer, or explicitly escalated to them (`ask_escalate`, non-delegating with
 *  `delegate` context). Unescalated Agent plan/permission approvals and terminal dialogs, and cards still held by a
 *  supervisor (`delegating`), stay out. */
export function directUserInteraction(ix: Interaction): boolean {
  return needsAnswer(ix) && !ix.delegating && (
    // An unattributed, non-mirror card has no asking session and is owned by the person at the hub.
    (!ix.session_id && !ix.mirror_of) ||
    ix.kind === "question" ||
    ix.kind === "elicitation" ||
    (ix.kind === "permission" && (
      ix.owner_proposal === true ||
      ix.detachable === true ||
      Boolean(ix.decision_class?.trim()) ||
      ix.outward_write === true ||
      ix.secret === true ||
      Boolean(ix.fields?.length)
    )) ||
    hasEscalationContext(ix)
  );
}

let requested = "";

/** A sidebar click survives navigation: the main chat consumes this when its existing action bar mounts. */
export function requestDirectWaiting(conversation: string): void {
  requested = conversation;
  window.dispatchEvent(new CustomEvent("persona:task-pending", { detail: conversation }));
}

export function takeDirectWaitingRequest(conversation: string): boolean {
  if (requested !== conversation) return false;
  requested = "";
  return true;
}

/** Opens the In progress tray over this conversation's composer (the Today card's "N tasks in progress", S16): the one
 *  way to the list of running work. */
export function requestRunningTray(conversation: string): void {
  window.dispatchEvent(new CustomEvent("persona:task-running", { detail: conversation }));
}
