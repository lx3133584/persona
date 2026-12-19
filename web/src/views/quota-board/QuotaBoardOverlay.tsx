import { useCallback, useEffect, useMemo, useRef, useState, type CSSProperties } from "react";
import { createPortal } from "react-dom";
import { formatDate, t } from "../../i18n";
import { formatSelectedMachines } from "../../lib/usage-board-view";
import { refreshUsageWindows } from "../../lib/usage-refresh";
import {
  liveAccounts,
  SAMPLE_MAX_AGE_MS,
  subscribeFastUsagePolling,
  useUsageBoardMeta,
  useUsageWindows,
  type UsageAccount,
  type UsageBoardMeta,
} from "../../lib/usage-windows";
import { Icon } from "../../ui/icons";
import {
  AGY_RING,
  agyFillLength,
  agyRingGeometry,
  agySpecDash,
  formatCompactCountdown,
  formatResetMonthDayTime,
  projectQuotaBoard,
  type AgyAccountView,
  type ClaudeSeatView,
  type CodexSeatView,
} from "./model";
import "./quota-board.css";

export type QuotaBoardTheme = "dark" | "light";

export const QUOTA_BOARD_THEME_STORAGE_KEY = "persona.quotaBoard.theme";
const FAST_POLL_MS = 15_000;
const HUD_IDLE_MS = 3_000;
const MANUAL_REFRESH_TIMEOUT_MS = 90_000;
const LOCAL_COOLDOWN_MS = 60_000;

const CODEX_WAVE_BACK_D = "M0 12 Q25 0 50 12 T100 12 T150 12 T200 12 T250 12 T300 12 T350 12 T400 12 V24 H0 Z";
const CODEX_WAVE_FRONT_D = "M0 12 Q25 24 50 12 T100 12 T150 12 T200 12 T250 12 T300 12 T350 12 T400 12 V24 H0 Z";
const CLAUDE_WAVE_BACK_D = "M 0 12 C 100 24, 150 0, 250 12 C 350 24, 400 0, 400 12 L 400 24 L 0 24 Z";
const CLAUDE_WAVE_FRONT_D = "M 0 12 C 80 0, 160 24, 240 12 C 320 0, 400 24, 400 12 L 400 24 L 0 24 Z";
const AGY_G_SHAPE_D = "M 139.726 83.235 A 40 40 0 1 0 149.468 103.5 L 111.5 103.5 L 111.5 117.5 L 133.848 117.5 A 25 25 0 1 1 128.579 93.272 Z";

interface WakeLockSentinelLike {
  release: () => Promise<void>;
  addEventListener?: (type: string, listener: () => void) => void;
  removeEventListener?: (type: string, listener: () => void) => void;
}

interface WakeLockApiLike {
  request: (type: "screen") => Promise<WakeLockSentinelLike>;
}

function readStoredTheme(initial?: QuotaBoardTheme): QuotaBoardTheme {
  if (initial === "dark" || initial === "light") return initial;
  try {
    const saved = typeof localStorage !== "undefined" ? localStorage.getItem(QUOTA_BOARD_THEME_STORAGE_KEY) : null;
    if (saved === "dark" || saved === "light") return saved;
  } catch {
    // ignore storage access errors
  }
  if (typeof document !== "undefined") {
    return document.documentElement.classList.contains("dark") ? "dark" : "light";
  }
  return "dark";
}

function selectBoardAccounts(accounts: UsageAccount[], now: number): UsageAccount[] {
  const plain: UsageAccount[] = [];
  const board: UsageAccount[] = [];
  for (const a of accounts) {
    if (a.board) {
      const sampled = Date.parse(a.sampled_at);
      if (Number.isFinite(sampled) && now - sampled > SAMPLE_MAX_AGE_MS) continue;
      const staleAt = a.stale_at ? Date.parse(a.stale_at) : NaN;
      const stale = Boolean(a.stale) || (Number.isFinite(staleAt) && now >= staleAt);
      board.push(stale && !a.stale ? { ...a, stale } : a);
    } else {
      plain.push(a);
    }
  }
  return [...board, ...liveAccounts(plain, now)];
}

function formatAgeLabel(timestampMs: number | null, now: number): string {
  if (timestampMs === null) return "—";
  const diffSec = Math.max(0, Math.floor((now - timestampMs) / 1000));
  if (diffSec < 60) return t("usage.board_just_now");
  const mins = Math.floor(diffSec / 60);
  if (mins < 60) return t("usage.board_ago_minutes", { m: mins });
  const hours = Math.floor(mins / 60);
  if (hours < 24) return t("usage.board_ago_hours", { h: hours });
  return t("usage.board_ago_days", { d: Math.floor(hours / 24) });
}

function formatClockParts(now: number): { hm: string; sec: string; dateText: string; weekday: string } {
  const d = new Date(now);
  const pad = (n: number) => String(n).padStart(2, "0");
  const hm = `${pad(d.getHours())}:${pad(d.getMinutes())}`;
  const sec = pad(d.getSeconds());
  const dateText = formatDate(d.toISOString(), { year: "numeric", month: "long", day: "numeric" });
  const weekday = formatDate(d.toISOString(), { weekday: "long" });
  return { hm, sec, dateText, weekday };
}

function formatTimeHM(now: number): string {
  const d = new Date(now);
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

function cssVarStyle(vars: Record<string, string>): CSSProperties {
  return vars as unknown as CSSProperties;
}

export interface QuotaBoardOverlayProps {
  onClose: () => void;
  /** Optional controlled accounts (isolated tests/previews); defaults to live usage-windows store. */
  accounts?: UsageAccount[];
  /** Optional controlled board meta (isolated tests/previews); defaults to live usage-windows store. */
  boardMeta?: UsageBoardMeta;
  /** Optional fixed clock timestamp in ms (isolated tests); live mode ticks every second. */
  now?: number;
  /** Optional initial theme override; persists subsequent toggles to localStorage. */
  initialTheme?: QuotaBoardTheme;
  /** Render through document.body Portal (default true). */
  usePortal?: boolean;
}

export function QuotaBoardOverlay({
  onClose,
  accounts: controlledAccounts,
  boardMeta: controlledMeta,
  now: fixedNow,
  initialTheme,
  usePortal = true,
}: QuotaBoardOverlayProps) {
  const storeAccounts = useUsageWindows();
  const storeMeta = useUsageBoardMeta();
  const [tick, setTick] = useState(() => Date.now());
  const [theme, setTheme] = useState<QuotaBoardTheme>(() => readStoredTheme(initialTheme));
  const [hudVisible, setHudVisible] = useState(false);
  const [refreshing, setRefreshing] = useState(false);
  const [refreshFailed, setRefreshFailed] = useState(false);
  const [localCooldownUntilMs, setLocalCooldownUntilMs] = useState<number>(0);
  const [wakeActive, setWakeActive] = useState(false);
  const [lastSyncedMs, setLastSyncedMs] = useState<number>(() => fixedNow ?? Date.now());

  const mountedRef = useRef(true);
  const hudTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const hudHoverRef = useRef(false);
  const hudFocusRef = useRef(false);
  const refreshingRef = useRef(false);
  refreshingRef.current = refreshing;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  // Live 1s stopwatch & countdown clock
  useEffect(() => {
    if (fixedNow !== undefined) return;
    const id = setInterval(() => setTick(Date.now()), 1000);
    return () => clearInterval(id);
  }, [fixedNow]);

  const now = fixedNow ?? tick;
  const activeAccounts = useMemo(
    () => (controlledAccounts ?? selectBoardAccounts(storeAccounts, now)),
    [controlledAccounts, storeAccounts, now],
  );
  const activeMeta = controlledMeta ?? storeMeta;

  // Track latest store update timestamp for footer sync indicator
  useEffect(() => {
    if (fixedNow === undefined) setLastSyncedMs(Date.now());
  }, [storeAccounts, storeMeta, fixedNow]);

  // 15s fast usage polling while fullscreen overlay is mounted; automatically restores 60s on unmount
  useEffect(() => {
    if (controlledAccounts !== undefined) return;
    return subscribeFastUsagePolling(FAST_POLL_MS);
  }, [controlledAccounts]);

  // Lock background page scrolling while overlay is mounted
  useEffect(() => {
    if (typeof document === "undefined") return;
    const prev = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      document.body.style.overflow = prev;
    };
  }, []);

  const closingRef = useRef(false);
  useEffect(() => {
    closingRef.current = false;
  }, []);
  const requestClose = useCallback(() => {
    if (closingRef.current) return;
    closingRef.current = true;
    onClose();
  }, [onClose]);

  // Sync Escape key and browser native fullscreen exit (single Esc closes both native fullscreen & overlay)
  useEffect(() => {
    let wasFullscreen = typeof document !== "undefined" && Boolean(document.fullscreenElement);
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        requestClose();
      }
    };
    const onFullscreenChange = () => {
      const active = Boolean(document.fullscreenElement);
      if (wasFullscreen && !active) {
        requestClose();
      }
      wasFullscreen = active;
    };
    window.addEventListener("keydown", onKeyDown);
    document.addEventListener("fullscreenchange", onFullscreenChange);
    return () => {
      window.removeEventListener("keydown", onKeyDown);
      document.removeEventListener("fullscreenchange", onFullscreenChange);
    };
  }, [requestClose]);

  // Screen Wake Lock: serialized acquire, re-acquire on visibilitychange, release previous sentinel & on unmount
  useEffect(() => {
    if (typeof navigator === "undefined" || typeof document === "undefined") return;
    const wakeLock = (navigator as unknown as { wakeLock?: WakeLockApiLike }).wakeLock;
    if (!wakeLock?.request) return;
    let alive = true;
    let acquiring = false;
    let sentinel: WakeLockSentinelLike | null = null;
    const onRelease = () => {
      sentinel = null;
      if (alive) setWakeActive(false);
    };
    const acquire = async () => {
      if (!alive || acquiring || sentinel !== null || document.visibilityState !== "visible") return;
      acquiring = true;
      try {
        const next = await wakeLock.request("screen");
        if (!alive) {
          void next.release().catch(() => {});
          return;
        }
        if (sentinel) {
          const prev = sentinel as WakeLockSentinelLike;
          prev.removeEventListener?.("release", onRelease);
          void prev.release().catch(() => {});
        }
        sentinel = next;
        sentinel.addEventListener?.("release", onRelease);
        setWakeActive(true);
      } catch {
        if (alive) setWakeActive(false);
      } finally {
        acquiring = false;
      }
    };
    const onVis = () => {
      if (document.visibilityState === "visible") void acquire();
    };
    void acquire();
    document.addEventListener("visibilitychange", onVis);
    return () => {
      alive = false;
      document.removeEventListener("visibilitychange", onVis);
      sentinel?.removeEventListener?.("release", onRelease);
      void sentinel?.release().catch(() => {});
      sentinel = null;
    };
  }, []);

  // Zero-layout-height top HUD auto-fade after 3s idle
  const clearHudTimer = useCallback(() => {
    if (hudTimerRef.current !== null) {
      clearTimeout(hudTimerRef.current);
      hudTimerRef.current = null;
    }
  }, []);

  const scheduleHudHide = useCallback(() => {
    clearHudTimer();
    hudTimerRef.current = setTimeout(() => {
      if (hudHoverRef.current || hudFocusRef.current || refreshingRef.current) {
        scheduleHudHide();
        return;
      }
      setHudVisible(false);
    }, HUD_IDLE_MS);
  }, [clearHudTimer]);

  const revealHud = useCallback(() => {
    setHudVisible(true);
    scheduleHudHide();
  }, [scheduleHudHide]);

  useEffect(() => () => clearHudTimer(), [clearHudTimer]);

  const snapshot = useMemo(
    () => projectQuotaBoard(activeAccounts, activeMeta, now),
    [activeAccounts, activeMeta, now],
  );

  const effectiveCooldownUntilMs = Math.max(snapshot.refreshCooldownUntilMs ?? 0, localCooldownUntilMs);
  const cooldownSeconds = effectiveCooldownUntilMs > now ? Math.ceil((effectiveCooldownUntilMs - now) / 1000) : 0;

  const toggleTheme = useCallback(() => {
    setTheme((prev) => {
      const next: QuotaBoardTheme = prev === "dark" ? "light" : "dark";
      try {
        localStorage.setItem(QUOTA_BOARD_THEME_STORAGE_KEY, next);
      } catch {
        // ignore storage failures
      }
      return next;
    });
    revealHud();
  }, [revealHud]);

  const handleRefresh = useCallback(() => {
    if (refreshing || cooldownSeconds > 0) return;
    setRefreshing(true);
    setRefreshFailed(false);
    revealHud();
    let serverCooldownUntilMs = 0;
    void refreshUsageWindows((result) => {
      const unix = result.board_meta?.refresh_cooldown_until_unix;
      if (typeof unix === "number" && unix > 0) {
        serverCooldownUntilMs = unix * 1000;
      }
    }, MANUAL_REFRESH_TIMEOUT_MS)
      .then(() => {
        if (!mountedRef.current) return;
        setRefreshFailed(false);
        const finishedAt = Date.now();
        if (serverCooldownUntilMs <= finishedAt) {
          setLocalCooldownUntilMs(finishedAt + LOCAL_COOLDOWN_MS);
        }
      })
      .catch(() => {
        if (!mountedRef.current) return;
        setRefreshFailed(true);
      })
      .finally(() => {
        if (!mountedRef.current) return;
        setRefreshing(false);
        scheduleHudHide();
      });
  }, [refreshing, cooldownSeconds, revealHud, scheduleHudHide]);

  const clock = formatClockParts(now);
  const dataAgeText = formatAgeLabel(snapshot.shownCheckedAtMs, now);
  const agyDegraded = snapshot.antigravity.status === "stale" || snapshot.antigravity.status === "error"
    ? snapshot.antigravity.status
    : null;

  const overlay = (
    <div
      data-qb-root
      data-theme={theme}
      role="dialog"
      aria-modal="true"
      aria-label={t("usage.board_dialog_label")}
      onMouseMove={(e) => {
        if (e.clientY <= 64) revealHud();
      }}
      onTouchStart={(e) => {
        const touch = e.touches[0];
        if (touch && touch.clientY <= 72) revealHud();
      }}
    >
      {/* Calm ambient frosted aura orbs */}
      <div className="qb-aura-bg" aria-hidden="true">
        <div className="qb-aura-orb qb-orb-1" />
        <div className="qb-aura-orb qb-orb-2" />
        <div className="qb-aura-orb qb-orb-3" />
      </div>

      {/* Zero-layout-height top edge trigger + floating HUD bar */}
      <div
        className="qb-hud-trigger"
        data-qb-hud-trigger
        onMouseEnter={revealHud}
        onClick={revealHud}
        aria-hidden="true"
      />
      <div
        className="qb-hud"
        data-qb-hud
        data-visible={hudVisible ? "true" : "false"}
        onMouseEnter={() => {
          hudHoverRef.current = true;
          clearHudTimer();
        }}
        onMouseLeave={() => {
          hudHoverRef.current = false;
          scheduleHudHide();
        }}
        onFocus={() => {
          hudFocusRef.current = true;
          setHudVisible(true);
          clearHudTimer();
        }}
        onBlur={(e) => {
          if (!e.currentTarget.contains(e.relatedTarget as Node | null)) {
            hudFocusRef.current = false;
            scheduleHudHide();
          }
        }}
      >
        {/* Control 1: Unified data age + Agy degraded badge */}
        <span className="qb-hud-meta" data-qb-hud-age data-stale={snapshot.isDataStale ? "true" : "false"}>
          <span>{t("usage.board_data_age", { age: dataAgeText })}</span>
          {agyDegraded && (
            <span className="qb-hud-agy-badge" data-qb-hud-agy-degraded data-status={agyDegraded}>
              {agyDegraded === "error" ? "AGY ERROR" : "AGY CACHE"}
            </span>
          )}
        </span>

        {/* Control 2: Manual refresh with loading + 60s cooldown countdown */}
        <button
          type="button"
          className="qb-hud-btn"
          data-qb-refresh
          data-error={refreshFailed ? "true" : "false"}
          disabled={refreshing || cooldownSeconds > 0}
          onClick={handleRefresh}
          aria-label={t("usage.refresh_now")}
        >
          <Icon name="retry" size={13} className={refreshing ? "qb-spin" : undefined} />
          <span>
            {refreshing
              ? t("usage.refresh_loading")
              : cooldownSeconds > 0
                ? t("usage.board_refresh_cooldown", { seconds: cooldownSeconds })
                : refreshFailed
                  ? t("usage.board_refresh_error")
                  : t("usage.refresh_now")}
          </span>
        </button>

        {/* Control 3: Dark / Light theme toggle */}
        <button
          type="button"
          className="qb-hud-btn"
          data-qb-theme-toggle
          onClick={toggleTheme}
          aria-label={theme === "dark" ? t("usage.board_theme_to_light") : t("usage.board_theme_to_dark")}
        >
          <Icon name={theme === "dark" ? "sun" : "moon"} size={13} />
          <span>{theme === "dark" ? t("usage.board_theme_light") : t("usage.board_theme_dark")}</span>
        </button>

        {/* Control 4: Exit fullscreen */}
        <button
          type="button"
          className="qb-hud-btn"
          data-qb-exit
          onClick={requestClose}
          aria-label={t("usage.board_exit")}
        >
          <Icon name="x" size={13} />
          <span>{t("usage.board_exit")}</span>
        </button>
      </div>

      {/* 2x2 Bento Grid Viewport */}
      <main className="qb-shell">
        <div className="qb-bento" data-qb-bento>
          {/* Quadrant 1 (Top-Left): Stopwatch Clock & 3-Pool Readiness */}
          <section className="qb-card" data-qb-card="clock">
            <header className="qb-card-head">
              <span className="qb-status-pill" data-health={snapshot.health}>
                <span className="qb-status-dot" aria-hidden="true" />
                <span>
                  {snapshot.health === "offline"
                    ? t("usage.board_status_offline")
                    : snapshot.health === "stale"
                      ? t("usage.board_status_stale")
                      : t("usage.board_status_active")}
                </span>
              </span>
              <span className={snapshot.isDataStale ? "qb-tag qb-tag-warn" : "qb-tag"} data-qb-clock-age>
                {t("usage.board_data_age", { age: dataAgeText })}
              </span>
            </header>

            <div className="qb-clock-body">
              <div className="qb-clock-time" data-qb-clock-time>
                <span className="qb-clock-hm">{clock.hm}</span>
                <span className="qb-clock-sec">{clock.sec}</span>
              </div>
              <div className="qb-clock-date-col">
                <div className="qb-clock-date">{clock.dateText}</div>
                <span className="qb-clock-weekday">{clock.weekday}</span>
              </div>
            </div>

            <div className="qb-pool-pod" data-qb-pools>
              <div className="qb-pool-chip">
                <span className="qb-pool-label">
                  <span className="qb-pool-dot" data-pool="codex" aria-hidden="true" />
                  <span>Codex</span>
                </span>
                <span className="qb-pool-ratio" data-zero={snapshot.pools.codex.total > 0 && snapshot.pools.codex.ready === 0 ? "true" : "false"}>
                  {snapshot.pools.codex.ready}/{snapshot.pools.codex.total}
                </span>
              </div>
              <div className="qb-pool-chip">
                <span className="qb-pool-label">
                  <span className="qb-pool-dot" data-pool="claude" aria-hidden="true" />
                  <span>Claude</span>
                </span>
                <span className="qb-pool-ratio" data-zero={snapshot.pools.claude.total > 0 && snapshot.pools.claude.ready === 0 ? "true" : "false"}>
                  {snapshot.pools.claude.ready}/{snapshot.pools.claude.total}
                </span>
              </div>
              <div className="qb-pool-chip">
                <span className="qb-pool-label">
                  <span className="qb-pool-dot" data-pool="antigravity" aria-hidden="true" />
                  <span>Antigravity</span>
                </span>
                <span className="qb-pool-ratio" data-zero={snapshot.pools.antigravity.total > 0 && snapshot.pools.antigravity.ready === 0 ? "true" : "false"}>
                  {snapshot.pools.antigravity.ready}/{snapshot.pools.antigravity.total}
                </span>
              </div>
            </div>
          </section>

          {/* Quadrant 2 (Top-Right): OpenAI Codex Equal-Width Multi-Vessel */}
          <section className="qb-card" data-qb-card="codex">
            <header className="qb-card-head">
              <div className="qb-card-title">
                <span>OpenAI Codex</span>
              </div>
              <span className="qb-tag">
                {t("usage.provider_accounts", { count: snapshot.codex.totalCount })}
              </span>
            </header>

            {snapshot.codex.seats.length > 0 ? (
              <div className="qb-codex-grid" data-qb-codex-grid>
                {snapshot.codex.seats.map((seat) => (
                  <CodexSeatColumn key={seat.id} seat={seat} now={now} />
                ))}
              </div>
            ) : (
              <div className="qb-empty-slot">{t("usage.board_codex_empty")}</div>
            )}

            <footer className="qb-card-foot">
              <span className="qb-card-foot-left">
                {t("usage.board_probe_freshness", { age: formatAgeLabel(snapshot.codexCheckedAtMs, now) })}
              </span>
              {snapshot.codex.totalResetCredits > 0 && (
                <span className="qb-credit-badge" data-qb-codex-credits>
                  {t("usage.board_reset_credits_available", { count: snapshot.codex.totalResetCredits })}
                </span>
              )}
            </footer>
          </section>

          {/* Quadrant 3 (Bottom-Left): Anthropic Claude Dual Liquid Tubes */}
          <section className="qb-card" data-qb-card="claude">
            <ClaudeCardHeader snapshot={snapshot} />

            {snapshot.claude.seats.length > 0 ? (
              <div
                className={
                  snapshot.claude.summary.density === "packed"
                    ? "qb-claude-shelf is-packed"
                    : snapshot.claude.summary.density === "dense"
                      ? "qb-claude-shelf is-dense"
                      : "qb-claude-shelf"
                }
                data-qb-claude-shelf
                data-density={snapshot.claude.summary.density}
              >
                {snapshot.claude.seats.map((seat) => (
                  <ClaudeSeatColumn key={seat.id} seat={seat} now={now} />
                ))}
              </div>
            ) : (
              <div className="qb-empty-slot">{t("usage.board_claude_empty")}</div>
            )}

            <footer className="qb-card-foot">
              <span className="qb-card-foot-left">
                <span>{t("usage.board_probe_freshness", { age: dataAgeText })}</span>
                <span>·</span>
                <span>{t("usage.board_synced_at", { time: formatTimeHM(lastSyncedMs) })}</span>
                {snapshot.claude.seats.some((s) => s.seatState === "down") && (
                  <span className="qb-foot-warn">· {t("usage.board_probe_warning")}</span>
                )}
              </span>
              <span className="qb-card-foot-right" data-qb-wake={wakeActive ? "active" : "inactive"}>
                {wakeActive ? t("usage.board_wake_active") : t("usage.board_wake_inactive")}
              </span>
            </footer>
          </section>

          {/* Quadrant 4 (Bottom-Right): Google Antigravity (<=3 accounts) */}
          <section className="qb-card" data-qb-card="antigravity">
            <header className="qb-card-head">
              <div className="qb-card-title">
                <span className="qb-agy-g-badge" aria-hidden="true">G</span>
                <span>Google Antigravity</span>
              </div>
              <span
                className={
                  snapshot.antigravity.status === "error"
                    ? "qb-tag qb-tag-error"
                    : snapshot.antigravity.status === "stale"
                      ? "qb-tag qb-tag-warn"
                      : "qb-tag"
                }
                data-qb-agy-tag
              >
                {snapshot.antigravity.authTag}
              </span>
            </header>

            <AntigravityBody view={snapshot.antigravity} now={now} />

            <footer className="qb-card-foot">
              <span className="qb-card-foot-left">
                {t("usage.board_latest_updated", { age: formatAgeLabel(snapshot.antigravity.latestFetchedAtMs, now) })}
              </span>
              <span className="qb-card-foot-right" data-qb-agy-partner>
                {snapshot.antigravity.partnerFiveHourText || snapshot.antigravity.partnerWeeklyText
                  ? t("usage.board_agy_partner_summary", {
                    five: snapshot.antigravity.partnerFiveHourText ?? "—",
                    week: snapshot.antigravity.partnerWeeklyText ?? "—",
                  })
                  : t("usage.board_agy_partner_unreported")}
              </span>
            </footer>
          </section>
        </div>
      </main>
    </div>
  );

  if (usePortal && typeof document !== "undefined") {
    return createPortal(overlay, document.body);
  }
  return overlay;
}

function CodexSeatColumn({ seat, now }: { seat: CodexSeatView; now: number }) {
  const weeklyResetText = seat.weekly.resetsAt
    ? t("usage.board_weekly_reset", { time: formatResetMonthDayTime(seat.weekly.resetsAt) })
    : t("usage.board_weekly_reset_unknown");
  const fiveCountdown = formatCompactCountdown(seat.fiveHour.resetsAt, now, t("usage.board_reset_soon"));
  const statusSuffix = seat.seatState === "cooling"
    ? ` · ${t("usage.seat_state_cooling")}`
    : seat.seatState === "down"
      ? ` · ${t("usage.seat_state_down")}`
      : "";

  return (
    <div className="qb-codex-seat" data-codex-seat={seat.id} data-state={seat.seatState}>
      <div className="qb-codex-head">
        {seat.planBadge && <span className="qb-plan-pill">{seat.planBadge}</span>}
        <span className="qb-codex-name" title={`${seat.shortName}${statusSuffix}`}>
          {seat.shortName}{statusSuffix}
        </span>
      </div>

      <div className="qb-vessel" data-tone={seat.weeklyTone}>
        <div className="qb-vessel-liquid" style={cssVarStyle({ "--level": `${seat.weeklyLevel}%` })}>
          <svg className="qb-vessel-wave qb-vessel-wave-back" viewBox="0 0 400 24" preserveAspectRatio="none" aria-hidden="true">
            <path d={CODEX_WAVE_BACK_D} />
          </svg>
          <svg className="qb-vessel-wave qb-vessel-wave-front" viewBox="0 0 400 24" preserveAspectRatio="none" aria-hidden="true">
            <path d={CODEX_WAVE_FRONT_D} />
          </svg>
        </div>
        <div className="qb-vessel-scales" aria-hidden="true">
          <span className="qb-vessel-scale qb-vessel-scale-75" />
          <span className="qb-vessel-scale qb-vessel-scale-50" />
          <span className="qb-vessel-scale qb-vessel-scale-25" />
        </div>
        <div className="qb-vessel-shine" aria-hidden="true" />
        <div className="qb-vessel-value">
          {seat.weekly.remainingPct !== null ? (
            <>
              <span>{Math.round(seat.weekly.remainingPct)}</span>
              <span className="qb-pct-sign">%</span>
            </>
          ) : (
            <span>—</span>
          )}
        </div>
      </div>

      <div className="qb-codex-reset">{weeklyResetText}</div>

      <div className="qb-codex-short">
        {seat.fiveHourUnlimited ? (
          <>
            <div className="qb-codex-short-row" data-qb-codex-unlimited>
              <span>{t("usage.five_hour_unlimited")}</span>
            </div>
            <div className="qb-codex-short-track" data-hidden="true" />
          </>
        ) : seat.fiveHour.remainingPct === null ? (
          <>
            <div className="qb-codex-short-row">
              <span>{t("usage.board_5h_unreported")}</span>
            </div>
            <div className="qb-codex-short-track" data-missing="true" />
          </>
        ) : (
          <>
            <div className="qb-codex-short-row" data-low={seat.fiveHourLow ? "true" : "false"}>
              <span>5h {Math.round(seat.fiveHour.remainingPct)}%</span>
              {fiveCountdown && <span>{t("usage.board_reset_suffix", { countdown: fiveCountdown })}</span>}
            </div>
            <div className="qb-codex-short-track">
              <div
                className="qb-codex-short-fill"
                data-low={seat.fiveHourLow ? "true" : "false"}
                style={cssVarStyle({ "--short-level": `${Math.max(0, Math.min(100, seat.fiveHour.remainingPct))}%` })}
              />
            </div>
          </>
        )}
      </div>
    </div>
  );
}

function ClaudeCardHeader({ snapshot }: { snapshot: ReturnType<typeof projectQuotaBoard> }) {
  const { summary } = snapshot.claude;
  const weeklyStr = summary.weeklyAvgPct !== null ? `${summary.weeklyAvgPct}%` : "—";
  const fableStr = summary.fableAvgPct !== null ? `${summary.fableAvgPct}%` : "—";
  const excludedStr = summary.fablePlanExcluded > 0
    ? t("usage.board_claude_fable_excluded", { count: summary.fablePlanExcluded })
    : "";
  const tightestStr = summary.tightestFable
    ? t("usage.board_claude_tightest_fable", {
      name: summary.tightestFable.email_prefix || summary.tightestFable.account_id || "",
      pct: Math.round(summary.tightestFable.remaining_pct),
    })
    : "";
  const tooltip = t("usage.board_claude_avg_tooltip", {
    wReported: summary.weeklyReported,
    wTotal: summary.weeklyTotal,
    fReported: summary.fableReported,
    fTotal: summary.fableTotal,
    excluded: excludedStr,
    tightest: tightestStr,
  });

  return (
    <header className="qb-card-head">
      <div className="qb-card-title">
        <span>Anthropic Claude</span>
      </div>
      <div className="qb-card-meta-group">
        {summary.totalCount > 0 && (
          <span className="qb-claude-avg" data-qb-claude-avg title={tooltip}>
            {t("usage.board_claude_avg", { weekly: weeklyStr, fable: fableStr })}
          </span>
        )}
        <span className="qb-tag qb-tag-amber" data-qb-claude-ready>
          {t("usage.board_dispatchable_count", { ready: summary.readyCount, total: summary.totalCount })}
        </span>
      </div>
    </header>
  );
}

function ClaudeSeatColumn({ seat, now }: { seat: ClaudeSeatView; now: number }) {
  const soonLabel = t("usage.board_reset_soon");
  const weeklyCountdown = formatCompactCountdown(seat.weekly.resetsAt, now, soonLabel);
  const fiveCountdown = formatCompactCountdown(seat.fiveHour.resetsAt, now, soonLabel);
  const fableCountdown = formatCompactCountdown(seat.fable.resetsAt, now, soonLabel);

  const renderPedestal = () => {
    switch (seat.seatState) {
      case "cooling":
        return (
          <div className="qb-seat-meta" data-state="cooling">
            <span className="qb-snowflake" aria-hidden="true" />
            <span className="qb-seat-meta-text">{t("usage.seat_state_cooling")}</span>
          </div>
        );
      case "five_exhausted":
        return (
          <div className="qb-seat-meta" data-state="five_exhausted">
            <span className="qb-refill-fill" style={cssVarStyle({ "--refill": `${seat.refillPct ?? 0}%` })} aria-hidden="true" />
            <span className="qb-seat-meta-text">5h · {fiveCountdown || soonLabel}</span>
          </div>
        );
      case "week_exhausted":
        return (
          <div className="qb-seat-meta" data-state="week_exhausted">
            <span className="qb-refill-fill" style={cssVarStyle({ "--refill": `${seat.refillPct ?? 0}%` })} aria-hidden="true" />
            <span className="qb-seat-meta-text">
              {t("usage.board_tube_weekly_label")} · {weeklyCountdown || soonLabel}
            </span>
          </div>
        );
      case "down":
        return (
          <div className="qb-seat-meta" data-state="down">
            <span className="qb-seat-meta-text">{t("usage.seat_state_down")}</span>
          </div>
        );
      case "active": {
        const fivePart = seat.fiveHourUnlimited
          ? t("usage.board_five_unlimited_short")
          : seat.fiveHour.remainingPct !== null
            ? `5h ${Math.round(seat.fiveHour.remainingPct)}%`
            : t("usage.board_no_data");
        return (
          <div className="qb-seat-meta" data-state="active">
            <span className="qb-seat-meta-text">
              {fivePart}{weeklyCountdown ? ` · ${weeklyCountdown}` : ""}
            </span>
            {seat.showFableReset && fableCountdown && (
              <span className="qb-seat-meta-sub">
                {t("usage.board_fable_reset_line", { countdown: fableCountdown })}
              </span>
            )}
          </div>
        );
      }
    }
  };

  return (
    <div className="qb-claude-seat" data-seat-id={seat.id} data-state={seat.seatState}>
      <div className="qb-seat-name" title={seat.shortName}>{seat.shortName}</div>

      <div className="qb-tube-pair-nums">
        <span className="qb-tube-num" data-kind="weekly" data-visual={seat.weeklyTube.state}>
          {seat.weeklyTube.state === "unknown" ? (
            <span>—</span>
          ) : (
            <>
              <span>{seat.weeklyTube.text}</span>
              <span className="qb-pct-sign">%</span>
            </>
          )}
        </span>
        <span className="qb-tube-num" data-kind="fable" data-visual={seat.fableTube.state}>
          {seat.fableTube.state === "na" ? (
            <span>{t("usage.board_fable_na_short")}</span>
          ) : seat.fableTube.state === "unknown" ? (
            <span>—</span>
          ) : (
            <>
              <span>{seat.fableTube.text}</span>
              <span className="qb-pct-sign">%</span>
            </>
          )}
        </span>
      </div>

      <div className="qb-tube-pair">
        {/* Weekly amber liquid tube */}
        <div className="qb-tube" data-kind="weekly" data-visual={seat.weeklyTube.state}>
          <div className="qb-tube-liquid" style={cssVarStyle({ "--level": `${seat.weeklyTube.level}%` })}>
            <svg className="qb-tube-wave qb-tube-wave-back" viewBox="0 0 400 24" preserveAspectRatio="none" aria-hidden="true">
              <path d={CLAUDE_WAVE_BACK_D} />
            </svg>
            <svg className="qb-tube-wave qb-tube-wave-front" viewBox="0 0 400 24" preserveAspectRatio="none" aria-hidden="true">
              <path d={CLAUDE_WAVE_FRONT_D} />
            </svg>
            <span className="qb-tube-sheen" aria-hidden="true" />
            <span className="qb-tube-bubble qb-tube-bubble-a" aria-hidden="true" />
            <span className="qb-tube-bubble qb-tube-bubble-b" aria-hidden="true" />
          </div>
          <span className="qb-tube-glass" aria-hidden="true" />
          {seat.gateThresholdPct !== null && (
            <span
              className="qb-tube-gate"
              data-breached={seat.gateBreached ? "true" : "false"}
              style={cssVarStyle({ "--gate": `${Math.max(6, Math.min(96, seat.gateThresholdPct))}%` })}
              aria-hidden="true"
            />
          )}
          {seat.weeklyTube.state === "empty" && (
            <span className="qb-tube-slot-label" data-danger="true">{t("usage.board_tube_exhausted")}</span>
          )}
          {seat.weeklyTube.state === "unknown" && (
            <span className="qb-tube-slot-label">{t("usage.fable_unreported")}</span>
          )}
        </div>

        {/* Fable champagne liquid tube (~85% height) */}
        <div className="qb-tube" data-kind="fable" data-visual={seat.fableTube.state}>
          {seat.fableTube.state !== "na" && (
            <>
              <div className="qb-tube-liquid" style={cssVarStyle({ "--level": `${seat.fableTube.level}%` })}>
                <svg className="qb-tube-wave qb-tube-wave-back" viewBox="0 0 400 24" preserveAspectRatio="none" aria-hidden="true">
                  <path d={CLAUDE_WAVE_BACK_D} />
                </svg>
                <svg className="qb-tube-wave qb-tube-wave-front" viewBox="0 0 400 24" preserveAspectRatio="none" aria-hidden="true">
                  <path d={CLAUDE_WAVE_FRONT_D} />
                </svg>
                <span className="qb-tube-sheen" aria-hidden="true" />
                <span className="qb-tube-bubble qb-tube-bubble-a" aria-hidden="true" />
                <span className="qb-tube-bubble qb-tube-bubble-b" aria-hidden="true" />
              </div>
              <span className="qb-tube-glass" aria-hidden="true" />
            </>
          )}
          {seat.fableTube.state === "na" && (
            <span className="qb-tube-slot-label">{t("usage.board_fable_na_short")}</span>
          )}
          {seat.fableTube.state === "unknown" && (
            <span className="qb-tube-slot-label">{t("usage.fable_unreported")}</span>
          )}
          {seat.fableTube.state === "empty" && (
            <span className="qb-tube-slot-label" data-danger="true">{t("usage.board_tube_exhausted")}</span>
          )}
        </div>
      </div>

      <div className="qb-tube-labels">
        <span className="qb-tube-label">{t("usage.board_tube_weekly_label")}</span>
        <span className="qb-tube-label">Fable</span>
      </div>

      {renderPedestal()}
    </div>
  );
}

function AntigravityBody({ view, now }: { view: ReturnType<typeof projectQuotaBoard>["antigravity"]; now: number }) {
  if (view.status === "error" && view.accounts.length === 0) {
    return (
      <div className="qb-agy-error-box" data-qb-agy-error data-error-code={view.errorText || undefined} title={view.errorText || undefined}>
        <span>{t("usage.agy_degraded_error")}</span>
      </div>
    );
  }
  if (view.accounts.length === 0) {
    return <div className="qb-empty-slot">{t("usage.board_agy_empty")}</div>;
  }

  const count = view.accounts.length;
  return (
    <div className="qb-agy-body" data-qb-agy-body>
      <div className="qb-agy-stage">
        <div className="qb-agy-orbit">
          <svg className="qb-agy-svg" viewBox="0 0 220 220" aria-hidden="true">
            <defs>
              <linearGradient id="qb-agy-blue" gradientUnits="userSpaceOnUse" x1="40" y1="53" x2="180" y2="53">
                <stop offset="0%" className="qb-stop-blue-0" />
                <stop offset="50%" className="qb-stop-blue-1" />
                <stop offset="100%" className="qb-stop-blue-2" />
              </linearGradient>
              <linearGradient id="qb-agy-cyan" gradientUnits="userSpaceOnUse" x1="194" y1="78" x2="124" y2="199">
                <stop offset="0%" className="qb-stop-cyan-0" />
                <stop offset="50%" className="qb-stop-cyan-1" />
                <stop offset="100%" className="qb-stop-cyan-2" />
              </linearGradient>
              <linearGradient id="qb-agy-indigo" gradientUnits="userSpaceOnUse" x1="96" y1="199" x2="26" y2="78">
                <stop offset="0%" className="qb-stop-indigo-0" />
                <stop offset="50%" className="qb-stop-indigo-1" />
                <stop offset="100%" className="qb-stop-indigo-2" />
              </linearGradient>

              <radialGradient id="qb-agy-g-halo" cx="50%" cy="50%" r="50%">
                <stop offset="0%" className="qb-stop-halo-0" />
                <stop offset="100%" className="qb-stop-halo-1" />
              </radialGradient>
              <linearGradient id="qb-agy-g-glass" x1="0%" y1="0%" x2="100%" y2="100%">
                <stop offset="0%" className="qb-stop-glass-0" />
                <stop offset="100%" className="qb-stop-glass-1" />
              </linearGradient>
              <linearGradient id="qb-agy-g-edge" x1="0%" y1="0%" x2="100%" y2="100%">
                <stop offset="0%" className="qb-stop-edge-0" />
                <stop offset="100%" className="qb-stop-edge-1" />
              </linearGradient>

              <filter id="qb-agy-bloom" filterUnits="userSpaceOnUse" x="-30" y="-30" width="280" height="280">
                <feGaussianBlur stdDeviation="7" />
              </filter>
              <filter id="qb-agy-g-blur" filterUnits="userSpaceOnUse" x="-20" y="-20" width="260" height="260">
                <feGaussianBlur stdDeviation="8" />
              </filter>
              <filter id="qb-agy-soften" filterUnits="userSpaceOnUse" x="-10" y="-10" width="240" height="240">
                <feGaussianBlur stdDeviation="2" />
              </filter>
              <filter id="qb-agy-glint" filterUnits="userSpaceOnUse" x="-10" y="-10" width="240" height="240">
                <feGaussianBlur stdDeviation="0.9" />
              </filter>

              <path id="qb-agy-g-shape" d={AGY_G_SHAPE_D} />
              <clipPath id="qb-agy-g-clip">
                <use href="#qb-agy-g-shape" />
              </clipPath>
            </defs>

            {/* 6-layer glass light-tube ring segments */}
            {view.accounts.map((acct, index) => {
              const geom = agyRingGeometry(AGY_RING.radii.weekly, index, count);
              const fillLen = agyFillLength(acct.geminiWeekly);
              const spec = agySpecDash(fillLen);
              const gradRef = `url(#qb-agy-${acct.tone})`;
              const isUnknown = fillLen === null;
              const dashArray = fillLen !== null && fillLen > 0 ? `${fillLen} 100` : undefined;
              return (
                <g key={acct.id} data-agy-ring-seat={acct.id} data-tone={acct.tone}>
                  <path className="qb-agy-tube-wall" d={geom.trackPath} pathLength={100} />
                  <path className="qb-agy-tube-bore" d={geom.trackPath} pathLength={100} data-unknown={isUnknown ? "true" : "false"} />
                  {dashArray && (
                    <>
                      <path className="qb-agy-arc-glow" d={geom.trackPath} pathLength={100} stroke={gradRef} strokeDasharray={dashArray} filter="url(#qb-agy-bloom)" />
                      <path className="qb-agy-arc-body" d={geom.trackPath} pathLength={100} stroke={gradRef} strokeDasharray={dashArray} />
                      <path className="qb-agy-arc-core" d={geom.trackPath} pathLength={100} strokeDasharray={dashArray} filter="url(#qb-agy-soften)" />
                      {spec && (
                        <path className="qb-agy-arc-spec" d={geom.specPath} pathLength={100} strokeDasharray={spec.array} strokeDashoffset={spec.offset} filter="url(#qb-agy-glint)" />
                      )}
                    </>
                  )}
                </g>
              );
            })}

            {/* 5-layer center frosted glass G */}
            <circle cx="110" cy="110" r="62" fill="url(#qb-agy-g-halo)" />
            <use href="#qb-agy-g-shape" className="qb-agy-g-glow" filter="url(#qb-agy-g-blur)" />
            <use href="#qb-agy-g-shape" fill="url(#qb-agy-g-glass)" />
            <ellipse cx="98" cy="86" rx="44" ry="26" transform="rotate(-24 98 86)" className="qb-agy-g-sheen" clipPath="url(#qb-agy-g-clip)" />
            <use href="#qb-agy-g-shape" className="qb-agy-g-rim" stroke="url(#qb-agy-g-edge)" />
          </svg>
        </div>

        {/* Under-ring minimalist 1-3 readings */}
        <div className="qb-agy-summary-row" style={cssVarStyle({ "--agy-count": String(count) })}>
          {view.accounts.map((acct) => (
            <div key={acct.id} className="qb-agy-summary-slot" data-agy-summary={acct.id}>
              <div className="qb-agy-summary-top">
                <span className="qb-agy-dot" data-tone={acct.tone} aria-hidden="true" />
                <span className="qb-agy-summary-pct">
                  {acct.geminiWeekly.remainingPct !== null ? `${acct.geminiWeekly.remainingPct}%` : "—"}
                </span>
              </div>
              <div className="qb-agy-summary-name" title={acct.emailPrefix}>
                <span>{acct.emailPrefix}</span>
                {acct.isStale && <span className="qb-agy-stale-dot" aria-hidden="true" />}
              </div>
            </div>
          ))}
        </div>
      </div>

      {/* Right 1-3 dark-glass mini cards */}
      <div className="qb-agy-cards">
        {view.accounts.map((acct) => (
          <AgyMiniCard key={acct.id} acct={acct} now={now} />
        ))}
      </div>
    </div>
  );
}

function AgyMiniCard({ acct, now }: { acct: AgyAccountView; now: number }) {
  const ageText = formatAgeLabel(acct.fetchedAtMs, now);
  const selectedText = formatSelectedMachines(acct.selectedOn);
  const pillText = acct.isStale
    ? t("usage.board_cache_age", { age: ageText })
    : selectedText || t("usage.board_updated_age", { age: ageText });
  const weeklyCountdown = formatCompactCountdown(acct.geminiWeekly.resetsAt, now, t("usage.board_reset_soon"));
  const fivePctText = acct.geminiFiveHour.remainingPct !== null ? `${acct.geminiFiveHour.remainingPct}%` : "—";
  const weekPctText = acct.geminiWeekly.remainingPct !== null ? `${acct.geminiWeekly.remainingPct}%` : "—";
  const weekSuffix = acct.geminiWeekly.remainingPct === 100
    ? t("usage.board_tube_full")
    : weeklyCountdown
      ? t("usage.board_reset_suffix", { countdown: weeklyCountdown })
      : "";

  return (
    <div className="qb-agy-mini" data-agy-card={acct.id} data-tone={acct.tone}>
      <div className="qb-agy-mini-head">
        <div className="qb-agy-mini-id">
          <span className="qb-agy-mini-name" title={acct.emailPrefix}>{acct.emailPrefix}</span>
          {acct.planShort && <span className="qb-plan-pill">{acct.planShort}</span>}
        </div>
        <span className="qb-agy-mini-pill" data-stale={acct.isStale ? "true" : "false"} title={pillText}>
          {pillText}
        </span>
      </div>
      <div className="qb-agy-mini-nums">
        <span className="qb-agy-5h">
          <span className="qb-agy-5h-label">5h</span>
          <span>{fivePctText}</span>
        </span>
        <span className="qb-agy-7d">
          {t("usage.board_agy_7d_line", { pct: weekPctText })}{weekSuffix ? ` · ${weekSuffix}` : ""}
        </span>
      </div>
    </div>
  );
}
