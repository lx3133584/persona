import { useCallback, useEffect, useMemo, useRef, useState, type CSSProperties } from "react";
import { createPortal } from "react-dom";
import { formatLocale, t } from "../../i18n";
import { quotaDisplayAccounts } from "../../lib/usage-board-view";
import { refreshUsageWindows } from "../../lib/usage-refresh";
import {
  useUsageSync,
  subscribeFastUsagePolling,
  useUsageBoardMeta,
  useUsageWindows,
  type UsageAccount,
  type UsageBoardMeta,
} from "../../lib/usage-windows";

import { useQuotaDashboard } from "../machines/QuotaDashboard";
import { projectQuotaBoard } from "./model";
import "./quota-board.css";

export type QuotaBoardTheme = "dark" | "light";

export const QUOTA_BOARD_THEME_STORAGE_KEY = "persona.quotaBoard.theme";
const FAST_POLL_MS = 15_000;
const MANUAL_REFRESH_TIMEOUT_MS = 90_000;
const LOCAL_COOLDOWN_MS = 60_000;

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
  const hour = new Date().getHours();
  return hour >= 7 && hour < 19 ? "light" : "dark";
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
  const sync = useUsageSync();
  const [wakeRequest, setWakeRequest] = useState(1);
  const [refreshing, setRefreshing] = useState(false);
  const [refreshFailed, setRefreshFailed] = useState(false);
  useEffect(() => {
    if (sync && !sync.failed) setRefreshFailed(false);
  }, [sync]);
  const [localCooldownUntilMs, setLocalCooldownUntilMs] = useState<number>(0);
  const [wakeActive, setWakeActive] = useState(false);
  const [wave, setWave] = useState<CSSProperties>();
  useEffect(() => {
    if (!wave) return;
    const timer = setTimeout(() => setWave(undefined), 700);
    return () => clearTimeout(timer);
  }, [wave]);

  const mountedRef = useRef(true);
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
    () => (controlledAccounts ?? quotaDisplayAccounts(storeAccounts, now)),
    [controlledAccounts, storeAccounts, now],
  );
  const activeMeta = controlledMeta ?? storeMeta;

  // 15s fast usage polling while fullscreen overlay is mounted; automatically restores 60s on unmount
  useEffect(() => {
    if (controlledAccounts !== undefined) return;
    return subscribeFastUsagePolling(FAST_POLL_MS);
  }, [controlledAccounts]);

  // Lock background page scrolling while overlay is mounted
  useEffect(() => {
    if (typeof document === "undefined") return;
    const app = usePortal ? document.getElementById("root") : null;
    const prior = app?.inert;
    if (app) app.inert = true;
    const prev = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      document.body.style.overflow = prev;
      if (app) app.inert = Boolean(prior);
    };
  }, [usePortal]);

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
    if (!wakeRequest || typeof navigator === "undefined" || typeof document === "undefined") return;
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
  }, [wakeRequest]);

  const snapshot = useMemo(
    () => projectQuotaBoard(activeAccounts, activeMeta, now),
    [activeAccounts, activeMeta, now],
  );

  const effectiveCooldownUntilMs = Math.max(snapshot.refreshCooldownUntilMs ?? 0, localCooldownUntilMs);
  const cooldownSeconds = effectiveCooldownUntilMs > now ? Math.ceil((effectiveCooldownUntilMs - now) / 1000) : 0;

  const toggleTheme = (button: HTMLButtonElement) => {
    const next = theme === "dark" ? "light" : "dark";
    try {
      localStorage.setItem(QUOTA_BOARD_THEME_STORAGE_KEY, next);
    } catch {
      // A private window may still switch themes for the current visit.
    }
    const rect = button.getBoundingClientRect();
    const left = rect.left + rect.width / 2;
    const top = rect.top + rect.height / 2;
    const size = 2.2 * Math.hypot(Math.max(left, innerWidth - left), Math.max(top, innerHeight - top));
    setWave({ left, top, width: size, height: size });
    setTheme(next);
  };

  const handleRefresh = useCallback(() => {
    if (refreshing || cooldownSeconds > 0) return;
    setRefreshing(true);
    setRefreshFailed(false);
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
      });
  }, [refreshing, cooldownSeconds]);

  const failed = refreshFailed || Boolean(sync?.failed);
  const refreshText = refreshing ? t("usage.refresh_loading")
    : cooldownSeconds ? t("usage.board_refresh_cooldown", { seconds: cooldownSeconds })
    : refreshFailed ? t("usage.board_refresh_error") : t("usage.refresh_now");
  const themeText = theme === "dark" ? t("usage.board_theme_to_light") : t("usage.board_theme_to_dark");
  const toggleWake = () => {
    setWakeActive(false);
    setWakeRequest(n => wakeActive ? 0 : n + 1);
  };

  const controls = (
    <div className="action-dock">
      <div className="latency-capsule" title={t("usage.board_latency")}>
        <span aria-hidden="true">⚡️</span>
        <span>{sync && !failed && snapshot.health === "active" ? `${sync.latency}ms` : "--"}</span>
      </div>
      <button type="button" className="icon-btn theme-toggle-trigger" data-qb-theme-toggle
        onClick={event => toggleTheme(event.currentTarget)} aria-label={themeText} title={themeText}>
        <svg className="theme-icon icon-sun" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.2" strokeLinecap="round" strokeLinejoin="round">
          <circle cx="12" cy="12" r="4"/>
          <path d="M12 2v2"/>
          <path d="M12 20v2"/>
          <path d="m4.93 4.93 1.41 1.41"/>
          <path d="m17.66 17.66 1.41 1.41"/>
          <path d="M2 12h2"/>
          <path d="M20 12h2"/>
          <path d="m6.34 17.66-1.41 1.41"/>
          <path d="m19.07 4.93-1.41 1.41"/>
        </svg>
        <svg className="theme-icon icon-moon" width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.2" strokeLinecap="round" strokeLinejoin="round">
          <path d="M12 3a6 6 0 0 0 9 9 9 9 0 1 1-9-9Z"/>
        </svg>
      </button>
      <button type="button" className={`icon-btn${refreshing ? " rotating" : ""}`}
        data-qb-refresh data-error={refreshFailed} disabled={refreshing || cooldownSeconds > 0}
        onClick={handleRefresh} aria-label={refreshText} title={refreshText}>
        {cooldownSeconds > 0 ? <span>{cooldownSeconds}</span> : (
          <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.4" strokeLinecap="round" strokeLinejoin="round">
            <path d="M21 12a9 9 0 0 0-9-9 9.75 9.75 0 0 0-6.74 2.74L3 8"/>
            <path d="M3 3v5h5"/>
            <path d="M3 12a9 9 0 0 0 9 9 9.75 9.75 0 0 0 6.74-2.74L21 16"/>
            <path d="M16 21h5v-5"/>
          </svg>
        )}
      </button>
      <button type="button" className="icon-btn" data-qb-exit onClick={requestClose}
        aria-label={t("usage.board_exit")} title={t("usage.board_exit")}>
        <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.2" strokeLinecap="round" strokeLinejoin="round">
          <path d="M9 3v6H3m18 0h-6V3M3 15h6v6m6 0v-6h6" />
        </svg>
      </button>
    </div>
  );
  const dashboard = useQuotaDashboard({
    snapshot, now, checkedAt: sync?.checkedAt, failed, controls, wakeActive,
    pollSeconds: FAST_POLL_MS / 1000,
    onToggleWake: "wakeLock" in navigator ? toggleWake : undefined,
  });
  const overlay = (
    <div data-qb-root lang={formatLocale()} data-theme={theme} role="dialog" aria-modal="true" aria-label={t("usage.board_dialog_label")}
      className={wave ? "theme-transitioning" : undefined}>
      {wave && <div key={theme} aria-hidden="true" className={`theme-ripple-wave to-${theme}`} style={wave} />}
      <div className="aura-background" aria-hidden="true">
        {[1, 2, 3].map(n => <div key={n} className={`aura-orb aura-orb-${n}`} />)}
      </div>
      {dashboard}
    </div>
  );
  return usePortal ? createPortal(overlay, document.body) : overlay;
}
