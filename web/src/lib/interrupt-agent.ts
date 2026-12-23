import { t } from "../i18n";
import { api, credentialOwner, pastHub, sessionPath } from "./api";
import { uuid } from "./format";
import { managerHeaderFor } from "./manager-choice";
import { stopMessageFeedback } from "./message-send";
import { OP_HEADER } from "./ops";

/** What the hub answered a Stop: a settled turn ends now; "cancelling" means a slow conversation is unwinding in the
 *  background and its next session status ends the wait. Older hubs answer neither. */
export interface InterruptAck {
  settled?: boolean;
  state?: string;
}

const pendingInterrupts = new Map<string, Promise<InterruptAck>>();

/** The row and chat can interrupt the same turn while its first request is still in flight. The hub and node decide
 *  whether this Agent can be stopped: a message or a turn that already ended is refused there, not re-read here.
 *  It is asked once, answered or failed within a minute of the press, and never again by itself (iOS `interrupt`):
 *  another turn may run by then, and only the owner can tell whether that one is to stop. Its op id has the hub carry it
 *  out though the page is gone. */
export function interruptAgent(mid: string, sid: string): Promise<InterruptAck> {
  const path = `${sessionPath(mid, sid)}/interrupt`;
  const requestKey = () => JSON.stringify([credentialOwner(), managerHeaderFor(path), path]);
  const key = requestKey();
  const pending = pendingInterrupts.get(key);
  if (pending) return pending;
  const current = () => requestKey() === key;
  async function send() {
    const result = await api<InterruptAck>(path, { method: "POST", timeout: pastHub(55_000), headers: { [OP_HEADER]: uuid() }, isAuthContextCurrent: current });
    if (!current()) throw new DOMException("Retired interrupt", "AbortError");
    if (result.state === "unknown") throw new Error(t("lib-new-agent.outcome_unknown"));
    stopMessageFeedback(mid, sid);
    return result;
  }
  const request = send().finally(() => pendingInterrupts.delete(key));
  pendingInterrupts.set(key, request);
  return request;
}
