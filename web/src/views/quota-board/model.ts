// Pure projection, state derivation, and SVG ring geometry for the 2x2 fullscreen QuotaBoard.
// Keeps all calculations deterministic and testable without DOM dependencies.
import { t } from "../../i18n";
import {
  boardFableMissing,
  boardResetCredits,
  boardSeatState,
  boardSelectedOn,
  isFableWindow,
  isFiveHourUnlimited,
  isFiveHourWindow,
  isWeeklyWindow,
  windowRemainingFraction,
  windowRemainingPct,
} from "../../lib/usage-board-view";
import {
  canonicalUsageProvider,
  isHistoricalCodexReading,
  windowMinutes,
  type UsageAccount,
  type UsageBoardMeta,
  type UsageSeatState,
  type UsageTightestWindow,
  type UsageWindow,
  type UsageWindowMissingReason,
} from "../../lib/usage-windows";

export const AGY_MAX_ACCOUNTS = 3;
export const AGY_TONES = ["blue", "cyan", "indigo"] as const;
export type AgyTone = (typeof AGY_TONES)[number];

export const AGY_RING = {
  center: 110,
  segmentGapDegrees: 18,
  radii: { weekly: 90 },
  specOffset: 4,
  specInset: 2.5,
} as const;

export const FIVE_HOUR_MS = 5 * 3600_000;
export const SEVEN_DAY_MS = 7 * 86400_000;
export const DATA_STALE_MS = 15 * 60_000;

export type BoardHealth = "active" | "stale" | "offline";
export type ClaudeDensity = "regular" | "dense" | "packed";
export type TubeVisualState = "ok" | "low" | "empty" | "unknown" | "na";
export type VesselTone = "ok" | "mid" | "low" | "empty" | "unknown";

export interface BoardWindowMetric {
  remainingPct: number | null;
  fraction: number | null;
  resetsAt: string | null;
  checkedAtMs: number | null;
  expired: boolean;
}

export interface CodexSeatView {
  id: string;
  shortName: string;
  planBadge: string;
  seatState: UsageSeatState;
  weekly: BoardWindowMetric;
  weeklyTone: VesselTone;
  weeklyLevel: number;
  fiveHour: BoardWindowMetric;
  fiveHourUnlimited: boolean;
  fiveHourLow: boolean;
  resetCredits: number | null;
}

export interface TubeView {
  state: TubeVisualState;
  level: number;
  text: string;
}

export interface ClaudeSeatView {
  id: string;
  shortName: string;
  seatState: UsageSeatState;
  weekly: BoardWindowMetric;
  weeklyTube: TubeView;
  gateThresholdPct: number | null;
  gateBreached: boolean;
  fable: BoardWindowMetric & { missing: UsageWindowMissingReason | null };
  fableTube: TubeView;
  fiveHour: BoardWindowMetric;
  fiveHourUnlimited: boolean;
  refillPct: number | null;
  showFableReset: boolean;
}

export interface ClaudePoolSummary {
  weeklyAvgPct: number | null;
  weeklyReported: number;
  weeklyTotal: number;
  fableAvgPct: number | null;
  fableReported: number;
  fableTotal: number;
  fablePlanExcluded: number;
  tightestFable: UsageTightestWindow | null;
  readyCount: number;
  totalCount: number;
  density: ClaudeDensity;
}

export interface AgyAccountView {
  id: string;
  emailPrefix: string;
  tone: AgyTone;
  planShort: "Ultra" | "Pro" | "";
  selectedOn: string[];
  isStale: boolean;
  fetchedAtMs: number | null;
  geminiFiveHour: BoardWindowMetric;
  geminiWeekly: BoardWindowMetric;
  partnerFiveHour: BoardWindowMetric;
  partnerWeekly: BoardWindowMetric;
}

export type AgyVisibleStatus = "ok" | "stale" | "error" | "empty";

export interface AgyBoardView {
  accounts: AgyAccountView[];
  status: AgyVisibleStatus;
  errorText: string;
  authTag: string;
  latestFetchedAtMs: number | null;
  partnerFiveHourText: string | null;
  partnerWeeklyText: string | null;
  readyCount: number;
  totalCount: number;
}

export interface PoolReadiness {
  ready: number;
  total: number;
}

export interface QuotaBoardSnapshot {
  health: BoardHealth;
  shownCheckedAtMs: number | null;
  codexCheckedAtMs: number | null;
  claudeCheckedAtMs: number | null;
  isDataStale: boolean;
  codex: {
    seats: CodexSeatView[];
    totalResetCredits: number;
    readyCount: number;
    totalCount: number;
  };
  claude: {
    seats: ClaudeSeatView[];
    summary: ClaudePoolSummary;
  };
  antigravity: AgyBoardView;
  pools: {
    codex: PoolReadiness;
    claude: PoolReadiness;
    antigravity: PoolReadiness;
  };
  refreshCooldownUntilMs: number | null;
}

function clamp(v: number, min: number, max: number): number {
  return Math.max(min, Math.min(max, v));
}

function parseIsoMs(iso: string | undefined | null): number | null {
  if (!iso) return null;
  const ms = Date.parse(iso);
  return Number.isFinite(ms) ? ms : null;
}

function unixToMs(sec: number | undefined | null): number | null {
  return typeof sec === "number" && Number.isFinite(sec) && sec > 0 ? sec * 1000 : null;
}

function shortAccountName(a: UsageAccount): string {
  const raw = a.board?.email_prefix?.trim() || a.account_label?.trim() || a.name.trim();
  const at = raw.indexOf("@");
  return at > 0 ? raw.slice(0, at) : raw;
}

function toWindowMetric(w: UsageWindow | undefined, floorPct = false): BoardWindowMetric {
  if (!w) {
    return { remainingPct: null, fraction: null, resetsAt: null, checkedAtMs: null, expired: false };
  }
  const frac = windowRemainingFraction(w);
  const rawPct = typeof w.board?.remaining_pct === "number" && Number.isFinite(w.board.remaining_pct)
    ? clamp(w.board.remaining_pct, 0, 100)
    : (floorPct ? Math.floor(frac * 100 + 1e-9) : Math.round(windowRemainingPct(w)));
  const resetsAt = w.resets_at
    || (w.board?.resets_at_unix && w.board.resets_at_unix > 0
      ? new Date(w.board.resets_at_unix * 1000).toISOString()
      : null);
  return {
    remainingPct: rawPct,
    fraction: frac,
    resetsAt,
    checkedAtMs: unixToMs(w.board?.checked_at_unix),
    expired: Boolean(w.board?.expired),
  };
}

function isWindowExpired(m: BoardWindowMetric, now: number): boolean {
  if (m.expired) return true;
  const resetMs = parseIsoMs(m.resetsAt);
  return resetMs !== null && resetMs <= now;
}

/** 5-state priority: down > week_exhausted > five_exhausted > cooling > active. */
export function deriveBoardSeatState(
  a: UsageAccount,
  weekly: BoardWindowMetric,
  fiveHour: BoardWindowMetric,
  fiveHourUnlimited: boolean,
  now: number,
): UsageSeatState {
  const fromBoard = boardSeatState(a);
  if (fromBoard) return fromBoard;
  if (a.problem === "error" || a.problem === "failed" || a.problem === "rejected" || a.problem === "unreachable") {
    return "down";
  }
  if (weekly.remainingPct !== null && weekly.remainingPct <= 0 && !isWindowExpired(weekly, now)) {
    return "week_exhausted";
  }
  if (!fiveHourUnlimited && fiveHour.remainingPct !== null && fiveHour.remainingPct <= 0 && !isWindowExpired(fiveHour, now)) {
    return "five_exhausted";
  }
  if (a.use?.state === "cooling") return "cooling";
  return "active";
}

/** Elapsed fraction of a reset window [0, 100] driving the frozen/exhausted pedestal refill bar. */
export function computeRefillPct(resetsAt: string | null, spanMs: number, now: number): number | null {
  const at = parseIsoMs(resetsAt);
  if (at === null || spanMs <= 0) return null;
  const remaining = clamp(at - now, 0, spanMs);
  return clamp(Math.round((1 - remaining / spanMs) * 100), 0, 100);
}

export function computeTubeView(remainingPct: number | null): TubeView {
  if (remainingPct === null || !Number.isFinite(remainingPct)) {
    return { state: "unknown", level: 0, text: "--" };
  }
  const rounded = Math.round(clamp(remainingPct, 0, 100));
  if (rounded <= 0) return { state: "empty", level: 0, text: "0" };
  if (rounded < 20) return { state: "low", level: Math.max(6, rounded), text: String(rounded) };
  return { state: "ok", level: rounded, text: String(rounded) };
}

export function computeFableTubeView(remainingPct: number | null, missing: UsageWindowMissingReason | null): TubeView {
  if (missing === "none") return { state: "na", level: 0, text: "" };
  if (missing === "unreported" || remainingPct === null || !Number.isFinite(remainingPct)) {
    return { state: "unknown", level: 0, text: "—" };
  }
  return computeTubeView(remainingPct);
}

function vesselToneOf(pct: number | null): VesselTone {
  if (pct === null || !Number.isFinite(pct)) return "unknown";
  if (pct <= 0) return "empty";
  if (pct < 20) return "low";
  if (pct < 50) return "mid";
  return "ok";
}

function codexPlanBadge(a: UsageAccount): string {
  const fam = a.board?.plan_family;
  if (fam && fam !== "unknown") {
    return fam.charAt(0).toUpperCase() + fam.slice(1);
  }
  const raw = a.plan?.trim();
  if (!raw) return "";
  return raw.charAt(0).toUpperCase() + raw.slice(1);
}

function agyPlanShort(a: UsageAccount): "Ultra" | "Pro" | "" {
  const fam = a.board?.plan_family?.toLowerCase() ?? a.plan?.toLowerCase() ?? "";
  if (fam.includes("ultra")) return "Ultra";
  if (fam.includes("pro")) return "Pro";
  return "";
}

function findPrimaryAgyWindow(a: UsageAccount, role: "five_hour" | "weekly"): UsageWindow | undefined {
  const expectedMin = role === "five_hour" ? 300 : 10080;
  return a.windows.find((w) => {
    const primary = w.board?.pool_group === "primary"
      || (!w.board?.pool_group && (w.model?.toLowerCase().includes("gemini") ?? false));
    if (!primary) return false;
    if (w.board?.role) return w.board.role === role;
    return windowMinutes(w) === expectedMin;
  }) ?? a.windows.find((w) => {
    if (w.board?.pool_group === "partner") return false;
    if (w.model && (w.model.toLowerCase().includes("claude") || w.model.toLowerCase().includes("gpt"))) return false;
    if (w.board?.role) return w.board.role === role;
    return windowMinutes(w) === expectedMin;
  });
}

function findPartnerAgyWindow(a: UsageAccount, role: "five_hour" | "weekly"): UsageWindow | undefined {
  const expectedMin = role === "five_hour" ? 300 : 10080;
  return a.windows.find((w) => {
    const partner = w.board?.pool_group === "partner"
      || (!w.board?.pool_group && Boolean(w.model && (w.model.toLowerCase().includes("claude") || w.model.toLowerCase().includes("gpt"))));
    if (!partner) return false;
    if (w.board?.role) return w.board.role === role;
    return windowMinutes(w) === expectedMin;
  });
}

/** Polar-to-cartesian 3-segment ring geometry with slot 0 centered at 12 o'clock (270 deg), eliminating any top gap. */
export function agyRingGeometry(radius: number, index: number, totalSegments: number): {
  trackPath: string;
  specPath: string;
  startDegrees: number;
  endDegrees: number;
} {
  const count = clamp(Math.floor(totalSegments) || 1, 1, AGY_MAX_ACCOUNTS);
  const slot = clamp(Math.floor(index) || 0, 0, count - 1);
  const sectorDegrees = 360 / count;
  const centerDegrees = 270 + slot * sectorDegrees;
  const halfGap = AGY_RING.segmentGapDegrees / 2;
  const startDegrees = centerDegrees - sectorDegrees / 2 + halfGap;
  const endDegrees = centerDegrees + sectorDegrees / 2 - halfGap;
  const largeArc = endDegrees - startDegrees > 180 ? 1 : 0;

  const arcPath = (r: number) => {
    const startRad = (startDegrees * Math.PI) / 180;
    const endRad = (endDegrees * Math.PI) / 180;
    const sx = AGY_RING.center + r * Math.cos(startRad);
    const sy = AGY_RING.center + r * Math.sin(startRad);
    const ex = AGY_RING.center + r * Math.cos(endRad);
    const ey = AGY_RING.center + r * Math.sin(endRad);
    return `M ${sx.toFixed(3)} ${sy.toFixed(3)} A ${r} ${r} 0 ${largeArc} 1 ${ex.toFixed(3)} ${ey.toFixed(3)}`;
  };

  return {
    trackPath: arcPath(radius),
    specPath: arcPath(radius + AGY_RING.specOffset),
    startDegrees,
    endDegrees,
  };
}

/** Shared pathLength=100 stroke fill length. Returns 0 when floored pct <= 0 so zero-quota leaves an empty track with no cap dot. */
export function agyFillLength(metric: BoardWindowMetric): number | null {
  if (metric.fraction === null || !Number.isFinite(metric.fraction)) return null;
  if (metric.remainingPct !== null && metric.remainingPct <= 0) return 0;
  return Math.round(clamp(metric.fraction, 0, 1) * 10000) / 100;
}

/** Specular highlight dash inset slightly at both ends of the active liquid arc. */
export function agySpecDash(fillLength: number | null): { array: string; offset: number } | null {
  if (fillLength === null || !Number.isFinite(fillLength) || fillLength <= AGY_RING.specInset * 3) {
    return null;
  }
  const len = Math.round((fillLength - AGY_RING.specInset * 2) * 100) / 100;
  return { array: `${len} 100`, offset: -AGY_RING.specInset };
}

export function deriveAgyVisibleStatus(
  meta: UsageBoardMeta | undefined,
  visibleAccounts: readonly AgyAccountView[],
): AgyVisibleStatus {
  if (meta?.antigravity_status === "error") return "error";
  if (visibleAccounts.length === 0) return "empty";
  if (meta?.antigravity_status === "stale" || visibleAccounts.some((a) => a.isStale)) return "stale";
  return "ok";
}

export function formatAgyAuthTag(
  visibleAccounts: readonly AgyAccountView[],
  status: AgyVisibleStatus,
): string {
  if (status === "error") return "ERROR";
  if (status === "stale") return "CACHE";
  if (visibleAccounts.length === 0) return "CONSUMER";
  if (visibleAccounts.length >= 2 && visibleAccounts.every((a) => a.planShort === "Ultra")) {
    return `ULTRA × ${visibleAccounts.length}`;
  }
  if (visibleAccounts.length >= 3) return `${visibleAccounts.length} ACCOUNTS`;
  if (visibleAccounts.length === 2) return "DUAL";
  return "CONSUMER";
}

/** Compact partner (Claude / GPT) summary across visible Antigravity accounts:
 *  dedupes identical values; exposes missing seats explicitly as "—". */
export function formatAgyPartnerSeries(values: readonly (number | null)[]): string | null {
  if (values.length === 0 || values.every((v) => v === null)) return null;
  const anyMissing = values.some((v) => v === null);
  if (!anyMissing) {
    const nums = values as number[];
    if (nums.every((v) => v === nums[0])) return `${nums[0]}%`;
    return `${nums.join("/")}%`;
  }
  return values.map((v) => (v === null ? "—" : `${v}%`)).join(" / ");
}

/** Ring labels and the partner series must describe the same visible rows. */
export function summarizeAgy(rows: AgyAccountView[], meta?: UsageBoardMeta) {
  const status = deriveAgyVisibleStatus(meta, rows);
  const latestFetchedAtMs = unixToMs(meta?.antigravity_latest_fetched_at_unix)
    ?? rows.reduce<number | null>((best, a) =>
      a.fetchedAtMs !== null && (best === null || a.fetchedAtMs > best) ? a.fetchedAtMs : best, null);
  return {
    status,
    authTag: formatAgyAuthTag(rows, status),
    latestFetchedAtMs,
    partnerFiveHourText: formatAgyPartnerSeries(rows.map(a => a.partnerFiveHour.remainingPct)),
    partnerWeeklyText: formatAgyPartnerSeries(rows.map(a => a.partnerWeekly.remainingPct)),
  };
}

export function formatCompactCountdown(resetsAt: string | null, now: number, mode: "normal" | "dense" | "ring"): string {
  const at = parseIsoMs(resetsAt);
  if (at === null) return mode === "ring" ? t("usage.board_reset_missing") : "--";
  const total = Math.floor((at - now) / 60_000);
  if (at <= now || (total === 0 && mode !== "ring")) {
    return mode === "ring" ? t("usage.board_ring_soon") : t("usage.board_reset_soon");
  }
  const days = Math.floor(total / 1440);
  const hours = Math.floor((total % 1440) / 60);
  const mins = total % 60;
  const h = t("usage.board_hours", { hours });
  const m = t("usage.board_minutes", { mins: Math.max(1, mins) });
  if (days) return t("usage.board_days", { days }) + (mode !== "dense" && hours ? h : "");
  if (hours) return h + (mode === "normal" && mins ? t("usage.board_minutes_short", { mins }) : "");
  return m;
}

export function formatResetMonthDayTime(resetsAt: string | null): string {
  const at = parseIsoMs(resetsAt);
  if (at === null) return "";
  const d = new Date(at);
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

function seatCheckedAtMs(
  seat: { weekly: BoardWindowMetric },
  raw: UsageAccount,
): number | null {
  if (seat.weekly.checkedAtMs !== null) return seat.weekly.checkedAtMs;
  return raw.board ? null : parseIsoMs(raw.sampled_at);
}

function deriveChannelCheckedAtMs(
  seats: readonly { seatState: UsageSeatState; weekly: BoardWindowMetric }[],
  raw: readonly UsageAccount[],
): number | null {
  let hasActive = false;
  let activeOldest: number | null = null;
  let fallbackNewest: number | null = null;
  for (let i = 0; i < seats.length; i++) {
    const state = seats[i].seatState;
    const ms = seatCheckedAtMs(seats[i], raw[i]);
    if (state === "active") {
      hasActive = true;
      if (ms !== null && (activeOldest === null || ms < activeOldest)) {
        activeOldest = ms;
      }
    } else if (state !== "down") {
      if (ms !== null && (fallbackNewest === null || ms > fallbackNewest)) {
        fallbackNewest = ms;
      }
    }
  }
  return hasActive ? activeOldest : fallbackNewest;
}

export function projectQuotaBoard(
  accounts: readonly UsageAccount[],
  meta: UsageBoardMeta | undefined,
  now: number,
): QuotaBoardSnapshot {
  // Local launcher samples and gateway snapshots can coexist. Mixing them doubles
  // seats and makes the hub's averages disagree with the visible account list.
  const seatsFor = (provider: string) => {
    const rows = accounts.filter(a => canonicalUsageProvider(a.provider) === provider && !isHistoricalCodexReading(a));
    const board = rows.filter(a => a.board);
    return board.length ? board : rows;
  };
  const codexRaw = seatsFor("codex");
  const claudeRaw = seatsFor("claude");
  const agyRows = seatsFor("antigravity");
  // The dedicated feed and generic provider rows can both carry board metadata.
  const agyRaw = meta?.antigravity_status ? agyRows.filter(a => a.board && (
    a.board.plan_family || a.windows.some(w => w.board?.pool_group === "primary" || w.board?.pool_group === "partner")
  )) : agyRows;

  const codexSeats: CodexSeatView[] = codexRaw.map((a) => {
    const weekly = toWindowMetric(a.windows.find(isWeeklyWindow));
    const fiveHour = toWindowMetric(a.windows.find(isFiveHourWindow));
    const fiveHourUnlimited = isFiveHourUnlimited(a);
    const seatState = deriveBoardSeatState(a, weekly, fiveHour, fiveHourUnlimited, now);
    const weeklyTone = vesselToneOf(weekly.remainingPct);
    const weeklyLevel = weekly.remainingPct ?? 0;
    return {
      id: a.id,
      shortName: shortAccountName(a),
      planBadge: codexPlanBadge(a),
      seatState,
      weekly,
      weeklyTone,
      weeklyLevel,
      fiveHour,
      fiveHourUnlimited,
      fiveHourLow: !fiveHourUnlimited && fiveHour.remainingPct !== null && fiveHour.remainingPct < 20,
      resetCredits: boardResetCredits(a),
    };
  });
  const totalResetCredits = codexSeats.reduce((sum, s) => sum + (s.seatState === "active" ? (s.resetCredits ?? 0) : 0), 0);
  const codexReady = codexSeats.filter((s) => s.seatState === "active").length;

  // --- Claude ---
  const claudeSeats: ClaudeSeatView[] = claudeRaw.map((a) => {
    const weeklyWin = a.windows.find(isWeeklyWindow);
    const fiveHourWin = a.windows.find(isFiveHourWindow);
    const fableWin = a.windows.find(isFableWindow);
    const weekly = toWindowMetric(weeklyWin);
    const fiveHour = toWindowMetric(fiveHourWin);
    const fableMetric = toWindowMetric(fableWin);
    const fableMissing = boardFableMissing(a);
    const fiveHourUnlimited = isFiveHourUnlimited(a);
    const seatState = deriveBoardSeatState(a, weekly, fiveHour, fiveHourUnlimited, now);

    const gateFromBoard = a.board?.quota_gate_enabled && typeof a.board.quota_gate_threshold_pct === "number"
      ? clamp(a.board.quota_gate_threshold_pct, 0, 100)
      : null;
    const gateFromWin = typeof weeklyWin?.protect_percent === "number" && Number.isFinite(weeklyWin.protect_percent)
      ? clamp(weeklyWin.protect_percent, 0, 100)
      : null;
    const gateThresholdPct = gateFromBoard ?? gateFromWin;
    const gateReservePct = gateThresholdPct !== null ? Math.max(0, 100 - gateThresholdPct) : null;
    const gateBreached = !isWindowExpired(weekly, now) && Boolean(
      weeklyWin?.board?.threshold_breached
      || (gateReservePct !== null && weekly.remainingPct !== null && weekly.remainingPct <= gateReservePct),
    );

    let refillPct: number | null = null;
    if (seatState === "five_exhausted") {
      refillPct = computeRefillPct(fiveHour.resetsAt, FIVE_HOUR_MS, now);
    } else if (seatState === "week_exhausted") {
      refillPct = computeRefillPct(weekly.resetsAt, SEVEN_DAY_MS, now);
    }

    const weeklyResetMs = parseIsoMs(weekly.resetsAt);
    const fableResetMs = parseIsoMs(fableMetric.resetsAt);
    const showFableReset = fableResetMs !== null
      && (weeklyResetMs === null || Math.abs(fableResetMs - weeklyResetMs) > 3600_000);

    return {
      id: a.id,
      shortName: shortAccountName(a),
      seatState,
      weekly,
      weeklyTube: computeTubeView(weekly.remainingPct),
      gateThresholdPct: gateReservePct,
      gateBreached,
      fable: { ...fableMetric, missing: fableMissing },
      fableTube: computeFableTubeView(fableMetric.remainingPct, fableMissing),
      fiveHour,
      fiveHourUnlimited,
      refillPct,
      showFableReset,
    };
  });

  const claudeDensity: ClaudeDensity = claudeSeats.length >= 6 ? "packed" : claudeSeats.length === 5 ? "dense" : "regular";
  const claudeReady = claudeSeats.filter((s) => s.seatState === "active").length;

  // Header paired weekly / Fable summary: prefer authoritative Stage 1 BoardMeta, derive locally when absent.
  const eligible = claudeSeats.filter(s => s.seatState !== "down");
  const localWeeklyReported = eligible.filter((s) => s.weekly.remainingPct !== null);
  const localWeeklyAvg = localWeeklyReported.length > 0
    ? Math.round(localWeeklyReported.reduce((acc, s) => acc + (s.weekly.remainingPct ?? 0), 0) / localWeeklyReported.length)
    : null;
  const localFableExcluded = eligible.filter((s) => s.fable.missing === "none").length;
  const localFableEligible = eligible.length - localFableExcluded;
  const localFableReported = eligible.filter((s) => s.fable.missing !== "none" && s.fable.remainingPct !== null);
  const localFableAvg = localFableReported.length > 0
    ? Math.round(localFableReported.reduce((acc, s) => acc + (s.fable.remainingPct ?? 0), 0) / localFableReported.length)
    : null;
  let localTightest: UsageTightestWindow | null = null;
  for (const s of localFableReported) {
    const pct = s.fable.remainingPct!;
    if (!localTightest || pct < localTightest.remaining_pct) {
      localTightest = { account_id: s.id, email_prefix: s.shortName, remaining_pct: pct };
    }
  }

  const hasMetaClaude = meta !== undefined && (meta.weekly_total !== undefined || meta.fable_total !== undefined);
  const claudeSummary: ClaudePoolSummary = {
    weeklyAvgPct: hasMetaClaude ? (meta.weekly_avg_remaining_pct ?? null) : localWeeklyAvg,
    weeklyReported: hasMetaClaude ? (meta.weekly_reported ?? localWeeklyReported.length) : localWeeklyReported.length,
    weeklyTotal: hasMetaClaude ? (meta.weekly_total ?? eligible.length) : eligible.length,
    fableAvgPct: hasMetaClaude ? (meta.fable_avg_remaining_pct ?? null) : localFableAvg,
    fableReported: hasMetaClaude ? (meta.fable_reported ?? localFableReported.length) : localFableReported.length,
    fableTotal: hasMetaClaude ? (meta.fable_total ?? localFableEligible) : localFableEligible,
    fablePlanExcluded: hasMetaClaude ? (meta.fable_plan_excluded ?? localFableExcluded) : localFableExcluded,
    tightestFable: meta?.tightest_fable ?? localTightest,
    readyCount: claudeReady,
    totalCount: claudeSeats.length,
    density: claudeDensity,
  };

  // --- Antigravity ---
  const agyAccounts: AgyAccountView[] = agyRaw.map((a, idx) => {
    const g5 = toWindowMetric(findPrimaryAgyWindow(a, "five_hour"), true);
    const g7 = toWindowMetric(findPrimaryAgyWindow(a, "weekly"), true);
    const p5 = toWindowMetric(findPartnerAgyWindow(a, "five_hour"), true);
    const p7 = toWindowMetric(findPartnerAgyWindow(a, "weekly"), true);
    const fetchedAtMs = a.board ? unixToMs(a.board.fetched_at_unix) : parseIsoMs(a.sampled_at);
    const selectedOn = boardSelectedOn(a);
    return {
      id: a.id,
      emailPrefix: shortAccountName(a),
      tone: AGY_TONES[idx % AGY_TONES.length],
      planShort: agyPlanShort(a),
      selectedOn,
      isStale: Boolean(a.board?.is_stale || a.stale),
      fetchedAtMs,
      geminiFiveHour: g5,
      geminiWeekly: g7,
      partnerFiveHour: p5,
      partnerWeekly: p7,
    };
  });
  const summary = summarizeAgy(agyAccounts, meta);
  const agyStatus = summary.status;
  const agyReady = agyStatus === "error"
    ? 0
    : agyAccounts.filter((a, i) => {
      const raw = agyRaw[i];
      if (raw?.board?.seat_state === "down" || raw?.problem) return false;
      const hasPrimary = a.geminiWeekly.remainingPct !== null || a.geminiFiveHour.remainingPct !== null;
      if (!hasPrimary) return false;
      return (a.geminiWeekly.remainingPct === null || a.geminiWeekly.remainingPct > 0)
        && (a.geminiFiveHour.remainingPct === null || a.geminiFiveHour.remainingPct > 0);
    }).length;
  const antigravity: AgyBoardView = {
    ...summary,
    accounts: agyAccounts,
    errorText: meta?.antigravity_error?.trim() ?? "",
    readyCount: agyReady,
    totalCount: agyAccounts.length,
  };

  // --- Unified Data Age & Health ---
  const codexCheckedAtMs = meta
    ? unixToMs(meta.codex_checked_at_unix)
    : deriveChannelCheckedAtMs(codexSeats, codexRaw);
  const claudeCheckedAtMs = unixToMs(meta?.claude_checked_at_unix)
    ?? deriveChannelCheckedAtMs(claudeSeats, claudeRaw);

  let shownCheckedAtMs = unixToMs(meta?.shown_checked_at_unix);
  if (shownCheckedAtMs === null && !meta) {
    const hasBoardPool = codexSeats.length > 0 || claudeSeats.length > 0;
    if (hasBoardPool) {
      const recordActiveOldest = (
        seats: readonly { seatState: UsageSeatState; weekly: BoardWindowMetric }[],
        raw: readonly UsageAccount[],
      ) => {
        for (let i = 0; i < seats.length; i++) {
          if (seats[i].seatState !== "active") continue;
          const ms = seatCheckedAtMs(seats[i], raw[i]);
          if (ms !== null && (shownCheckedAtMs === null || ms < shownCheckedAtMs)) {
            shownCheckedAtMs = ms;
          }
        }
      };
      recordActiveOldest(codexSeats, codexRaw);
      recordActiveOldest(claudeSeats, claudeRaw);
    } else {
      for (const a of agyRaw) {
        const state = boardSeatState(a);
        if (state ? state !== "active" : Boolean(a.problem) || a.use?.state === "cooling") continue;
        const ms = parseIsoMs(a.sampled_at);
        if (ms !== null && (shownCheckedAtMs === null || ms < shownCheckedAtMs)) {
          shownCheckedAtMs = ms;
        }
      }
    }
  }
  const isDataStale = shownCheckedAtMs !== null && now - shownCheckedAtMs > DATA_STALE_MS;
  const totalAccounts = codexSeats.length + claudeSeats.length + agyAccounts.length;
  const allDown = totalAccounts > 0
    && codexSeats.every((s) => s.seatState === "down")
    && claudeSeats.every((s) => s.seatState === "down")
    && (agyAccounts.length === 0 || agyStatus === "error");

  const activeBoardPool: UsageAccount[] = [];
  const nonDownBoardPool: UsageAccount[] = [];
  for (let i = 0; i < codexSeats.length; i++) {
    if (codexSeats[i].seatState === "active") activeBoardPool.push(codexRaw[i]);
    if (codexSeats[i].seatState !== "down") nonDownBoardPool.push(codexRaw[i]);
  }
  for (let i = 0; i < claudeSeats.length; i++) {
    if (claudeSeats[i].seatState === "active") activeBoardPool.push(claudeRaw[i]);
    if (claudeSeats[i].seatState !== "down") nonDownBoardPool.push(claudeRaw[i]);
  }
  const isGatewayProblem = (p: string | undefined) =>
    p === "rejected" || p === "unreachable" || p === "failed";
  const hasLinkIssue = activeBoardPool.some((a) => Boolean(a.stale) || Boolean(a.problem))
    || nonDownBoardPool.some((a) => isGatewayProblem(a.problem));

  let health: BoardHealth = "active";
  if (totalAccounts === 0 || allDown) health = "offline";
  else if (isDataStale || hasLinkIssue) health = "stale";

  return {
    health,
    shownCheckedAtMs,
    codexCheckedAtMs,
    claudeCheckedAtMs,
    isDataStale,
    codex: {
      seats: codexSeats,
      totalResetCredits,
      readyCount: codexReady,
      totalCount: codexSeats.length,
    },
    claude: {
      seats: claudeSeats,
      summary: claudeSummary,
    },
    antigravity,
    pools: {
      codex: { ready: codexReady, total: codexSeats.length },
      claude: { ready: claudeReady, total: claudeSeats.length },
      antigravity: { ready: agyReady, total: agyAccounts.length },
    },
    refreshCooldownUntilMs: unixToMs(meta?.refresh_cooldown_until_unix),
  };
}
