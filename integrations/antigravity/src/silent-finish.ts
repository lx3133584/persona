/** A call of one agy reply by the tool it was made for, with its result as the transcript last recorded it. */
export interface BatchCall {
  tool: string;
  input: Record<string, unknown>;
  /** The result's text without agy's own header. */
  text: string;
}

const PERSONA = "mcp__persona__";

function record(text: string): Record<string, unknown> | null {
  if (!text.trimStart().startsWith("{")) return null;
  try {
    return JSON.parse(text) as Record<string, unknown>;
  } catch {
    return null;
  }
}

/** The card went up inside the custody chain; any other answer of ask_escalate means that the owner has it. */
function staysInside(text: string): boolean {
  const answer = record(text);
  if (!answer) {
    return /^The card went one level up its custody chain, to [^\s.]+\.$/.test(text) ||
      /^[1-9]\d* card\(s\) of task [^\s,]+ went one level up, to [^\s,]+, with your reason; the owner is not asked\. Tell the main conversation how it ends with conversation_send when that matters\.$/.test(text);
  }
  const { background, message = "", ...rest } = answer;
  return background === true && typeof message === "string" && !Object.keys(rest).length;
}

function reachedOwner(tool: string, input: Record<string, unknown>, text: string): boolean {
  switch (tool) {
    case "notify_user":
    case "ask_user":
      return true;
    case "ask_escalate":
      return !staysInside(text);
    case "supervision_finish":
      return record(text)?.visibility === "user";
    case "task_review":
      return input.verdict === "needs_user" ||
        input.verdict === "accepted" && (input.user_check === true || record(text)?.background !== true);
  }
  return false;
}

/**
 * Whether the successful calls of a reply leave the model nothing to do: they finished silently, and none reached the
 * owner. This is the rule Persona's PreInvocation hook stops agy by (AgyEndsTurn, server/internal/transcript/silentfinish);
 * both sides are held to its testdata/agy_batches.jsonl. Such a batch ends the turn only as the last thing in it: when a
 * notice or an input is recorded before agy asks the hook, the model goes on in the same turn.
 */
export function finishesSilently(calls: readonly BatchCall[]): boolean {
  let silent = false;
  for (const { tool: name, input, text } of calls) {
    const tool = name.startsWith(PERSONA) ? name.slice(PERSONA.length) : name;
    if (name === PERSONA + "supervision_finish") {
      if (record(text)?.visibility !== "silent") return false;
      silent = true;
    } else if (reachedOwner(tool, input, text)) return false;
  }
  return silent;
}
