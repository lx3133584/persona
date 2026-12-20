import {
  liveAccounts,
  remainingPercent,
  usedPercent,
  windowMinutes,
  type UsageAccount,
  type UsageSeatState,
  type UsageWindow,
  type UsageWindowMissingReason,
} from "./usage-windows";

/** Preferred remaining percentage: honors server-computed `board.remaining_pct` precision
 *  (rounded for Codex/Claude, floored for Antigravity) and falls back to `100 - used_percent`. */
export function windowRemainingPct(w: UsageWindow): number {
  const b = w.board?.remaining_pct;
  if (typeof b === "number" && Number.isFinite(b)) return Math.max(0, Math.min(100, b));
  return remainingPercent(w.used_percent);
}

/** Preferred used percentage paired with `windowRemainingPct` so remaining + used stay exact. */
export function windowUsedPct(w: UsageWindow): number {
  const b = w.board?.remaining_pct;
  if (typeof b === "number" && Number.isFinite(b)) return Math.max(0, Math.min(100, 100 - b));
  return usedPercent(w.used_percent);
}

/** Exact remaining fraction in [0, 1], preferring `board.remaining_fraction` for precision rings. */
export function windowRemainingFraction(w: UsageWindow): number {
  const f = w.board?.remaining_fraction;
  if (typeof f === "number" && Number.isFinite(f)) return Math.max(0, Math.min(1, f));
  return Math.max(0, Math.min(1, windowRemainingPct(w) / 100));
}

export function isFiveHourWindow(w: UsageWindow): boolean {
  if (w.board?.role) return w.board.role === "five_hour";
  return !w.model && windowMinutes(w) === 300;
}

export function isWeeklyWindow(w: UsageWindow): boolean {
  if (w.board?.role) return w.board.role === "weekly";
  return !w.model && windowMinutes(w) === 10080;
}

export function isFableWindow(w: UsageWindow): boolean {
  if (w.board?.role === "weekly_fable" || w.board?.pool_group === "fable") return true;
  return Boolean(w.model && w.model.toLowerCase().includes("fable"));
}

export function hasFiveHourWindow(a: UsageAccount): boolean {
  return a.windows.some(isFiveHourWindow);
}

export function hasFableWindow(a: UsageAccount): boolean {
  return a.windows.some(isFableWindow);
}

export function isFiveHourUnlimited(a: UsageAccount): boolean {
  return a.board?.five_hour_policy === "unlimited";
}

export function boardResetCredits(a: UsageAccount): number | null {
  const n = a.board?.reset_credits;
  return typeof n === "number" && Number.isFinite(n) && n > 0 ? Math.round(n) : null;
}

export function boardFableMissing(a: UsageAccount): UsageWindowMissingReason | null {
  if (hasFableWindow(a)) return null;
  const r = a.board?.fable_missing_reason;
  return r === "none" || r === "unreported" ? r : null;
}

const VALID_SEAT_STATES: ReadonlySet<string> = new Set<UsageSeatState>([
  "active",
  "cooling",
  "five_exhausted",
  "week_exhausted",
  "down",
]);

/** Server-provided 5-state seat classification when `board` metadata is attached; null for plain local accounts. */
export function boardSeatState(a: UsageAccount): UsageSeatState | null {
  const s = a.board?.seat_state;
  return s && VALID_SEAT_STATES.has(s) ? (s as UsageSeatState) : null;
}

export function seatStateLabelKey(state: UsageSeatState): string {
  switch (state) {
    case "down":
      return "usage.seat_state_down";
    case "week_exhausted":
      return "usage.seat_state_week_exhausted";
    case "five_exhausted":
      return "usage.seat_state_five_exhausted";
    case "cooling":
      return "usage.seat_state_cooling";
    case "active":
      return "usage.seat_state_active";
  }
}

export type SeatBadgeTone = "green" | "cool" | "orange" | "red";

export function seatStateBadgeTone(state: UsageSeatState): SeatBadgeTone {
  switch (state) {
    case "active":
      return "green";
    case "cooling":
      return "cool";
    case "five_exhausted":
      return "orange";
    case "week_exhausted":
    case "down":
      return "red";
  }
}

export function formatSelectedMachines(names: readonly string[] | undefined): string {
  if (!names?.length) return "";
  return names
    .map((raw) => raw.trim())
    .filter(Boolean)
    .join(" · ");
}

/** Machine names explicitly reported via Stage 1 `board.selected_on`; empty for plain non-board accounts. */
export function boardSelectedOn(a: UsageAccount): string[] {
  const raw = a.board?.selected_on ?? [];
  return raw.map((s) => s.trim()).filter(Boolean);
}

/** A board row is the gateway's latest snapshot. A cache can legitimately be older than
 *  the local sample cutoff. Keep the reading and its age together until the server retires it. */
export function quotaDisplayAccounts(accounts: UsageAccount[], now: number): UsageAccount[] {
  const board = accounts.filter(a => a.board).map(a =>
    !a.stale && (a.board?.is_stale || (a.stale_at && Date.parse(a.stale_at) <= now))
      ? { ...a, stale: true } : a);
  return [...board, ...liveAccounts(accounts.filter(a => !a.board), now)];
}
