// Was my message delivered? The hub decides (GET /ops/{id}, `delivered`), the page shows it: one set of cases with the
// hub and the iPhone app, spec/fixtures/send-delivery. Loaded only once a send is in doubt.
import { api, ApiError, credentialOwner, getToken } from "./api";
import { t } from "../i18n";
import { deliveryShows, operationOutcome, type ClientOperation, type OutboxCheck } from "./outbox";

/** When the page asks the hub again by itself (the last gap repeats), and for how long. */
export const RECHECK_SECONDS = [2, 4, 8, 15, 30, 60];
export const RECHECK_FOR_SECONDS = 600;

/** The wait before check `n` (0-based), `elapsed` ms after the send came in doubt; nothing once it is time to stop. */
export function recheckGap(n: number, elapsed: number): number | undefined {
  return elapsed >= RECHECK_FOR_SECONDS * 1000 ? undefined : RECHECK_SECONDS[Math.min(n, RECHECK_SECONDS.length - 1)] * 1000;
}

const sleep = (ms: number) => new Promise<void>((done) => setTimeout(done, ms));
const following = new Set<string>();

/** Reads an uncertain send again until the hub knows, the entry is gone or its time is up. Only reads: nothing is sent
 *  again. `check` answers "stale" once the entry settled or left. `next`: the wait before check `n`, for one that is not
 *  in doubt (recheckGap). */
export async function followDelivery(name: string, check: () => Promise<OutboxCheck>, stopped: () => boolean, next: typeof recheckGap = recheckGap): Promise<void> {
  if (following.has(name)) return;
  following.add(name);
  try {
    const since = Date.now();
    for (let n = 0; ; n++) {
      const gap = next(n, Date.now() - since);
      if (gap === undefined) return;
      await sleep(gap);
      if (stopped()) return;
      if (document.visibilityState !== "visible" || navigator.onLine === false) continue; // coming back asks at once
      const result = await check();
      if (result !== "unknown" && result !== "unavailable") return;
    }
  } finally {
    following.delete(name);
  }
}

/** The answer of a send the hub still works on (202 `pending`: this request came while the first one runs), read from
 *  its receipt. Throws what the send ended with, in doubt when nobody learns it. */
export async function awaitOutcome<T>(id: string, current: () => boolean): Promise<T | undefined> {
  const token = getToken(), tokenOwner = credentialOwner(), since = Date.now();
  let state = "pending";
  for (let n = 0; ; n++) {
    const gap = recheckGap(n, Date.now() - since);
    if (gap === undefined || !current()) break;
    await sleep(gap);
    let op: ClientOperation;
    try {
      op = await api<ClientOperation>(`/ops/${encodeURIComponent(id)}`, { token, tokenOwner, isAuthContextCurrent: current });
    } catch {
      continue; // the hub is away for a moment: its receipt stays
    }
    const shows = deliveryShows(op), outcome = operationOutcome(op);
    if (shows === "waiting") continue;
    // the hub's word goes before the first answer's: one the manager kept may have been delivered since
    if (shows === "sent") return { ...(outcome && outcome.status < 300 ? outcome.body : { ok: true }), ...(op.delivered === "queued" && { queued: true }), delivered: "yes" } as T;
    if (shows === "kept") return { ...outcome?.body, delivered: "later" } as T;
    if (shows === "failed") throw outcome && outcome.status >= 400 ? outcome : new ApiError(409, t("lib-outbox.delivery_failed"), { delivered: "none", user_message: t("lib-outbox.delivery_failed") });
    state = op.state ?? "unknown";
    break;
  }
  throw new ApiError(202, "delivery unknown", { delivered: "unknown", state });
}
