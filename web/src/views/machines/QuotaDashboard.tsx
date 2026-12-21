import { useState, type CSSProperties, type ReactNode } from "react";
import { formatDate, t } from "../../i18n";
import { formatSelectedMachines } from "../../lib/usage-board-view";
import {
  AGY_RING,
  AGY_MAX_ACCOUNTS,
  DATA_STALE_MS,
  computeTubeView,
  summarizeAgy,
  type BoardWindowMetric,
  type TubeView,
  agyFillLength,
  agyRingGeometry,
  agySpecDash,
  formatCompactCountdown,
  formatResetMonthDayTime,
  type QuotaBoardSnapshot,
  type AgyAccountView,
  type ClaudeSeatView,
  type CodexSeatView,
} from "../quota-board/model";

const CODEX_WAVE_BACK_D = "M0 12 Q25 0 50 12 T100 12 T150 12 T200 12 T250 12 T300 12 T350 12 T400 12 V24 H0 Z";
const CODEX_WAVE_FRONT_D = "M0 12 Q25 24 50 12 T100 12 T150 12 T200 12 T250 12 T300 12 T350 12 T400 12 V24 H0 Z";
const CLAUDE_WAVE_BACK_D = "M 0 12 C 100 24, 150 0, 250 12 C 350 24, 400 0, 400 12 L 400 24 L 0 24 Z";
const CLAUDE_WAVE_FRONT_D = "M 0 12 C 80 0, 160 24, 240 12 C 320 0, 400 24, 400 12 L 400 24 L 0 24 Z";
const AGY_G_SHAPE_D = "M 139.726 83.235 A 40 40 0 1 0 149.468 103.5 L 111.5 103.5 L 111.5 117.5 L 133.848 117.5 A 25 25 0 1 1 128.579 93.272 Z";

function formatAgeLabel(timestampMs: number | null, now: number): string {
  if (timestampMs === null) return "—";
  const diffSec = Math.max(0, Math.floor((now - timestampMs) / 1000));
  if (diffSec < 60) return t("usage.board_just_now");
  const mins = Math.floor(diffSec / 60);
  if (mins < 60) return t("usage.board_cache_minutes", { m: mins });
  const hours = Math.floor(mins / 60);
  if (hours < 48) return t("usage.board_cache_hours", { h: hours });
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

function freshness(timestamp: number | null, now: number) {
  if (timestamp === null) return "--";
  const seconds = Math.max(0, (now - timestamp) / 1000);
  if (seconds < 90) return t("usage.board_just_now");
  return seconds < 3600
    ? t("usage.board_ago_minutes", { m: Math.round(seconds / 60) })
    : t("usage.board_ago_hours", { h: Math.floor(seconds / 3600) });
}

function cssVarStyle(vars: Record<string, string>): CSSProperties {
  return vars as unknown as CSSProperties;
}

interface QuotaDashboardProps {
  snapshot: QuotaBoardSnapshot;
  now: number;
  checkedAt?: number;
  failed: boolean;
  pollSeconds: number;
  controls: ReactNode;
  wakeActive: boolean;
  onToggleWake?: () => void;
}

/** Local Resources page content. The fullscreen host supplies its controls and browser capabilities. */
export function useQuotaDashboard({
  snapshot, now, checkedAt, failed, pollSeconds, controls, wakeActive, onToggleWake,
}: QuotaDashboardProps) {
  const clock = formatClockParts(now);
  const last = checkedAt === undefined ? null : formatClockParts(checkedAt);
  const health = failed && snapshot.health === "active" ? "stale" : snapshot.health;
  const state = health === "active" ? "ok" : health === "offline" ? "down" : "stale";
  const { codex, claude, antigravity } = snapshot;
  const codexPage = useAccountPage(codex.seats, 3);
  const claudePage = useAccountPage(claude.seats, 6);
  const dense = claudePage.rows.length >= 5;
  const wakeText = wakeActive ? t("usage.board_wake_active") : t("usage.board_wake_inactive");
  return (
    <main className="dashboard-viewport">
      <div className="bento-container" data-qb-bento>
        <section className="bento-card quad-card hero-clock-card" data-qb-card="clock">
          <header className="card-header-bar">
            <div className={`network-badge state-${state}`} data-health={health}>
              <span className="pulse-light" />
              <span>{t(`usage.board_status_${health}`)}</span>
            </div>
            {controls}
          </header>
          <div className="clock-main-content">
            <div className="digital-clock clock-huge">
              <span className="digits-hm">{clock.hm}</span>
              <span className="digits-sec">{clock.sec}</span>
            </div>
            <div className="date-big-group">
              <div className="date-string">{clock.dateText}</div>
              <div className="weekday-tag">{clock.weekday}</div>
            </div>
          </div>
          <footer className="hero-card-footer">
            <div className={`system-pod state-${state}`}>
              <div className="pod-icon-box"><svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.5" strokeLinecap="round" strokeLinejoin="round">
                <path d="M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10z"/>
                <path d="m9 12 2 2 4-4"/>
              </svg></div>
              <div className="pod-content">
                <div className="pod-title">{t(`usage.board_pod_${health}`)}</div>
                <div className="pod-subtitle">{t("usage.board_poll", { seconds: pollSeconds })}</div>
              </div>
            </div>
          </footer>
        </section>
        <article className="bento-card quad-card meter-card codex-card" data-qb-card="codex">
          <header className="card-header-bar">
            <div className="brand-title">
              <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.5" strokeLinecap="round" strokeLinejoin="round">
                <circle cx="12" cy="12" r="10"/>
                <path d="M12 6v6l4 2"/>
              </svg>
              <span>OpenAI Codex</span>
            </div>
            {codexPage.pager}
            <span className="brand-tag tag-codex">{t("usage.provider_accounts", { count: codex.totalCount })}</span>
          </header>
          <div className="codex-accounts" data-qb-codex-grid>
            {codexPage.rows.map(seat => <CodexVessel key={seat.id} seat={seat} />)}
            {!codex.totalCount && <p className="codex-empty">{t("usage.board_codex_empty")}</p>}
          </div>
          <div className="card-sub-footer">
            <Freshness checked={snapshot.codexCheckedAtMs} now={now} warn={codex.readyCount > 0} />
            {codex.totalResetCredits > 0 && <span>{t("usage.board_reset_credits_available", { count: codex.totalResetCredits })}</span>}
          </div>
        </article>
        <article className="bento-card quad-card claude-matrix-card" data-qb-card="claude">
          <header className="card-header-bar">
            <div className="brand-title">
              <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.5" strokeLinecap="round" strokeLinejoin="round">
                <polygon points="12 2 15.09 8.26 22 9.27 17 14.14 18.18 21.02 12 17.77 5.82 21.02 7 14.14 2 9.27 8.91 8.26 12 2"/>
              </svg>
              <span>Anthropic Claude</span>
            </div>
            <ClaudeSummary summary={claude.summary} />
            {claudePage.pager}
            <span className="brand-tag tag-claude" data-qb-claude-ready>
              {t("usage.board_dispatchable_count", { ready: claude.summary.readyCount, total: claude.summary.totalCount })}
            </span>
          </header>
          <div className={`claude-shelf${dense ? " is-dense" : ""}${claudePage.rows.length >= 6 ? " is-packed" : ""}`}
            style={cssVarStyle({ "--seats": String(Math.max(1, claudePage.rows.length)) })}>
            {claudePage.rows.map(seat => <ClaudeSeatColumn key={seat.id} seat={seat} now={now} dense={dense} />)}
            {!claude.summary.totalCount && <p className="claude-empty">{t("usage.board_claude_empty")}</p>}
          </div>
          <footer className="matrix-card-footer card-sub-footer">
            <div className="footer-freshness-info">
              <Freshness checked={snapshot.claudeCheckedAtMs} now={now} warn={claude.summary.readyCount > 0} />
              <span className="bullet-dot">•</span>
              <span>{t("usage.board_synced_at", { time: last ? `${last.hm}:${last.sec}` : "--:--:--" })}</span>
              {failed && <span className="probe-error-badge">{t("usage.board_probe_warning")}</span>}
            </div>
            {onToggleWake && (
              <button type="button" className={`wake-lock-status${wakeActive ? " active" : ""}`} aria-pressed={wakeActive}
                onClick={onToggleWake} title={wakeText}>
                {wakeText}
              </button>
            )}
          </footer>
        </article>
        <AntigravityCard view={antigravity} now={now} />
      </div>
    </main>
  );
}

function useAccountPage<T>(accounts: T[], capacity: number) {
  const [index, setIndex] = useState(0);
  const pages = Math.ceil(accounts.length / capacity);
  const page = index < pages ? index : 0;
  return {
    rows: accounts.slice(page * capacity, (page + 1) * capacity),
    pager: pages > 1 && (
      <button type="button" className="account-page" data-qb-next onClick={() => setIndex((page + 1) % pages)}
        aria-label={t("usage.board_next", { page: page + 1, pages })}>{page + 1}/{pages} ›</button>
    ),
  };
}

function Freshness({ checked, now, warn = true }: { checked: number | null; now: number; warn?: boolean }) {
  const before = t("usage.board_probe_freshness", { age: "" });
  return <span>{before}<strong className={warn && checked !== null && now - checked > DATA_STALE_MS ? "is-aged" : undefined}>{freshness(checked, now)}</strong></span>;
}

function CodexVessel({ seat }: { seat: CodexSeatView }) {
  const pct = seat.weekly.remainingPct;
  const five = seat.fiveHour.remainingPct;
  const unlimited = seat.fiveHourUnlimited;
  const weekAt = formatResetMonthDayTime(seat.weekly.resetsAt);
  const fiveAt = formatResetMonthDayTime(seat.fiveHour.resetsAt);
  const weekly = weekAt ? t("usage.board_weekly_reset", { time: weekAt }) : t("usage.board_weekly_reset_unknown");
  const readout = unlimited ? t("usage.board_five_unlimited_short") : five === null ? t("usage.board_5h_unreported") : `5h ${five}%`;
  const name = seat.shortName + (seat.seatState === "active" ? "" :
    " · " + (seat.seatState === "cooling" ? t("usage.board_cooling") : t("usage.board_unavailable")));
  const tone = seat.weeklyTone === "unknown" ? "empty" : seat.weeklyTone;
  return (
    <section className="codex-account" data-codex-seat={seat.id}>
      <h3 className="codex-account-head">
        <span className="codex-plan">{seat.planBadge || t("usage.board_plan_unknown")}</span>
        <span className="codex-name" title={name}>{name}</span>
      </h3>
      <div className={`liquid-vessel codex-weekly-cup is-${tone}`} role="img" tabIndex={0}
        aria-label={t("usage.remaining_label", { name: weekly, percent: percent(pct) })}>
        <div className="vessel-scale" aria-hidden="true">
          {[75, 50, 25].map(n => <span key={n} className={`scale-mark mark-${n}`} />)}
        </div>
        <div className="vessel-glass-shine" />
        <div className="vessel-liquid-body" style={cssVarStyle({ "--level": `${seat.weeklyLevel}%` })}>
          <Waves vessel />
        </div>
        <div className="vessel-center-info"><span className="vessel-number">{percent(pct)}</span></div>
      </div>
      <div className="codex-weekly-reset">{pct === null && !weekAt ? t("usage.board_week_missing") : weekly}</div>
      <div className={`codex-short${seat.fiveHourLow ? " is-low" : !unlimited && five === null ? " is-missing" : ""}`}
        style={cssVarStyle({ "--short-level": `${five ?? 0}%` })}>
        <div className="codex-short-row">
          <span className="codex-five-readout">{readout}</span>
          {!unlimited && <span className="codex-five-reset">{fiveAt ? t("usage.reset_at", { time: fiveAt }) : five === null ? "" : t("usage.board_reset_missing")}</span>}
        </div>
        <div className="codex-five-track" aria-hidden="true" style={{ visibility: unlimited ? "hidden" : undefined }}>
          <div className="codex-five-fill" />
        </div>
      </div>
    </section>
  );
}

function percent(pct: number | null) {
  return pct === null ? "—" : `${pct}%`;
}

function Waves({ vessel = false }: { vessel?: boolean }) {
  const cls = vessel ? "vessel-wave" : "tube-wave";
  return <>
    <div className={`${cls} wave-back`}>
      <svg viewBox="0 0 400 24" preserveAspectRatio="none" aria-hidden="true"><path d={vessel ? CODEX_WAVE_BACK_D : CLAUDE_WAVE_BACK_D} /></svg>
    </div>
    <div className={`${cls} wave-front`}>
      <svg viewBox="0 0 400 24" preserveAspectRatio="none" aria-hidden="true"><path d={vessel ? CODEX_WAVE_FRONT_D : CLAUDE_WAVE_FRONT_D} /></svg>
    </div>
  </>;
}

function ClaudeSummary({ summary }: { summary: QuotaBoardSnapshot["claude"]["summary"] }) {
  if (!summary.weeklyTotal && !summary.fableTotal) return null;
  const tight = summary.tightestFable;
  const tooltip = t("usage.board_claude_avg_tooltip", {
    wReported: summary.weeklyReported,
    wTotal: summary.weeklyTotal,
    fReported: summary.fableReported,
    fTotal: summary.fableTotal,
    excluded: summary.fablePlanExcluded ? t("usage.board_claude_fable_excluded", { count: summary.fablePlanExcluded }) : "",
    tightest: tight ? t("usage.board_claude_tightest_fable", { name: tight.email_prefix ?? "", pct: tight.remaining_pct }) : "",
  });
  const value = (n: number | null) => <strong data-state={computeTubeView(n).state}>{percent(n)}</strong>;
  return (
    <div className="claude-summary" data-qb-claude-avg title={tooltip}>
      <span className="summary-lead">{t("usage.board_average")}</span>
      <span className="summary-item item-week">{t("usage.board_tube_weekly_label")} {value(summary.weeklyAvgPct)}</span>
      <span className="summary-sep">·</span>
      <span className="summary-item item-fable">Fable {value(summary.fableAvgPct)}</span>
    </div>
  );
}

function Tube({ kind, view, gate, breached }: { kind: "week" | "fable"; view: TubeView; gate?: number | null; breached?: boolean }) {
  const hasGate = gate != null && gate > 0 && gate < 100;
  const note = view.state === "empty" ? t("usage.board_tube_exhausted")
    : view.state === "na" ? t("usage.board_fable_na_short")
    : view.state === "unknown" ? (kind === "week" ? t("usage.board_no_data") : t("usage.fable_unreported")) : "";
  return (
    <div className={`tube-slot tube-${kind}${hasGate ? " has-gate" : ""}${breached ? " gate-triggered" : ""}`}
      data-state={view.state} style={cssVarStyle({ "--level": `${view.level}%`, "--gate": `${hasGate ? Math.max(6, gate) : 0}%` })}>
      <div className="tube">
        <div className="qb-tube-liquid">
          <Waves />
          <div className="tube-body">
            <i className="tube-sheen" /><i className="tube-bubble b1" /><i className="tube-bubble b2" />
          </div>
          <i className="tube-icecap" />
        </div>
        <div className="tube-gate" />
        <div className="tube-ember" />
        <div className="tube-wall" />
        <div className="tube-rime" />
        <div className="tube-shine" />
        <span className="tube-note">{note}</span>
      </div>
    </div>
  );
}

function Reading({ kind, view }: { kind: "week" | "fable"; view: TubeView }) {
  return (
    <div className={`seat-reading reading-${kind}`} data-state={view.state}>
      <strong className="seat-pct">
        <span data-field={`${kind}-num`}>{view.state === "na" ? t("usage.board_fable_na_short") : view.state === "unknown" ? "—" : view.text}</span>
        <span className="seat-pct-unit">%</span>
      </strong>
      <span className="seat-cap">{kind === "week" ? t("usage.board_tube_weekly_label") : "Fable"}</span>
    </div>
  );
}

function ClaudeSeatColumn({ seat, now, dense }: { seat: ClaudeSeatView; now: number; dense: boolean }) {
  const countdown = (window: BoardWindowMetric) => formatCompactCountdown(window.resetsAt, now, dense ? "dense" : "normal");
  const state = seat.seatState === "five_exhausted" ? "five" : seat.seatState === "week_exhausted" ? "week" : seat.seatState;
  const five = seat.fiveHourUnlimited ? t("usage.board_five_unlimited_short") :
    "5h " + (seat.fiveHour.remainingPct === null ? dense ? "--" : t("usage.board_no_data") : percent(seat.fiveHour.remainingPct));
  const foot = {
    active: `${five} · ${countdown(seat.weekly)}`,
    cooling: t("usage.seat_state_cooling"),
    down: t("usage.seat_state_down"),
    week: `${t("usage.board_tube_weekly_label")} · ${countdown(seat.weekly)}`,
    five: `5h · ${countdown(seat.fiveHour)}`,
  };
  return (
    <section className="claude-seat" data-seat-id={seat.id} data-state={state}>
      <header className="seat-id">
        <span className={`col-status-dot dot-${state}`} title={t(`usage.seat_state_${seat.seatState}`)} />
        <span className="col-account-name" title={seat.shortName}>{seat.shortName}</span>
      </header>
      <div className="tube-pair">
        <Tube kind="week" view={seat.weeklyTube} gate={seat.gateThresholdPct} breached={seat.gateBreached} />
        <Tube kind="fable" view={seat.fableTube} />
      </div>
      <div className="seat-readings">
        <Reading kind="week" view={seat.weeklyTube} />
        <Reading kind="fable" view={seat.fableTube} />
      </div>
      <div className={seat.refillPct === null ? "seat-meta" : "seat-meta has-refill"} data-state={state}
        title={[five, formatResetMonthDayTime(seat.fiveHour.resetsAt), t("usage.board_weekly_reset", { time: formatResetMonthDayTime(seat.weekly.resetsAt) || "--" })].filter(Boolean).join(" · ")}
        style={seat.refillPct !== null ? cssVarStyle({ "--refill": `${seat.refillPct}%` }) : undefined}>{foot[state]}</div>
      {seat.showFableReset && <div className="seat-meta" title={formatResetMonthDayTime(seat.fable.resetsAt)}>
        {t("usage.board_fable_reset_line", { countdown: countdown(seat.fable) })}
      </div>}
    </section>
  );
}

function agyLevel({ remainingPct: n }: BoardWindowMetric) {
  return n === null ? "unknown" : n === 0 ? "out" : n <= 20 ? "low" : "ok";
}

function AntigravityCard({ view, now }: { view: QuotaBoardSnapshot["antigravity"]; now: number }) {
  const { rows, pager } = useAccountPage(view.accounts, AGY_MAX_ACCOUNTS);
  const count = rows.length;
  // A gateway error applies to every page. An individual old cache only affects its own page.
  const page = count === view.accounts.length ? view
    : summarizeAgy(rows, view.errorText ? { antigravity_status: "stale" } : undefined);
  const { partnerFiveHourText: five, partnerWeeklyText: week } = page;
  const partner = five || week ? t("usage.board_agy_partner_summary", { five: five ?? "—", week: week ?? "—" })
    : t("usage.board_agy_partner_unreported");
  return (
    <article className={`bento-card quad-card meter-card agy-card${count ? "" : " is-empty"}`}
      data-qb-card="antigravity" data-status={page.status} data-account-count={count}>
      <header className="card-header-bar">
        <div className="brand-title">
          <span className="agy-brand-g" aria-hidden="true">G</span><span>Google Antigravity</span>
        </div>
        {pager}
        <span className="brand-tag tag-agy" data-qb-agy-tag>{page.authTag}</span>
      </header>
      <div className="agy-card-body">
        {!count ? (
          <div className="agy-card-empty" role="status" data-qb-agy-error={view.status === "error" || undefined} data-error-code={view.errorText || undefined}>
            {view.status === "error" ? t("usage.agy_degraded_error") : t("usage.board_agy_empty")}
          </div>
        ) : <>
          <div className="agy-weekly-stage">
            <div className="agy-orbit-wrap"><Orbit rows={rows} /></div>
            <div className="agy-account-summaries" style={cssVarStyle({ "--agy-count": String(count) })}>
              {rows.map(a => (
                <section key={a.id} className="agy-account-summary" data-tone={a.tone} data-stale={a.isStale}
                  data-level={agyLevel(a.geminiWeekly)} data-agy-summary={a.id}>
                  <div className="agy-summary-value">
                    <span className="agy-tone-dot" aria-hidden="true" />
                    <strong className="agy-weekly-pct">{percent(a.geminiWeekly.remainingPct)}</strong>
                  </div>
                  <span className="agy-account-name" title={a.emailPrefix}>
                    <span className="agy-account-name-text">{a.emailPrefix}</span>
                    {a.isStale && <span className="agy-stale-dot" aria-hidden="true" />}
                  </span>
                </section>
              ))}
            </div>
          </div>
          <div className="agy-pools">
            <div className="agy-account-details">
              {rows.map(a => <AgyMiniCard key={a.id} account={a} now={now} />)}
            </div>
          </div>
        </>}
      </div>
      <div className="card-sub-footer">
        <span>{t("usage.board_latest_updated", { age: freshness(page.latestFetchedAtMs, now) })}</span>
        <span className="agy-partner-footer">{partner}</span>
      </div>
    </article>
  );
}

function AgyMiniCard({ account: a, now }: { account: AgyAccountView; now: number }) {
  const age = formatAgeLabel(a.fetchedAtMs, now);
  const machines = formatSelectedMachines(a.selectedOn);
  const status = a.isStale ? t("usage.board_cache_age", { age }) : machines || t("usage.board_updated_age", { age });
  const w = a.geminiWeekly;
  const span = formatCompactCountdown(w.resetsAt, now, "ring");
  const reset = w.remainingPct === null ? t("usage.window_unreported") : w.remainingPct === 100 ? t("usage.board_tube_full")
    : w.resetsAt && Date.parse(w.resetsAt) > now ? t("usage.board_reset_suffix", { countdown: span }) : span;
  return (
    <section className="agy-account-detail" data-agy-card={a.id} data-tone={a.tone} data-stale={a.isStale}
      data-level={agyLevel(a.geminiFiveHour)}>
      <div className="agy-detail-head">
        <span className="agy-detail-identity">
          <span className="agy-detail-name" title={a.emailPrefix}>{a.emailPrefix}</span>
          {a.planShort && <span className="agy-detail-plan" data-tier={a.planShort.toLowerCase()}>{a.planShort}</span>}
        </span>
        <span className="agy-detail-status" title={status}>{status}</span>
      </div>
      <div className="agy-detail-metrics">
        <strong className="agy-five-hour-pct">5h {percent(a.geminiFiveHour.remainingPct)}</strong>
        <span className="agy-weekly-detail">{t("usage.board_agy_7d_line", { pct: percent(w.remainingPct) })} · {reset}</span>
      </div>
    </section>
  );
}

function Orbit({ rows }: { rows: AgyAccountView[] }) {
  return (
    <svg className="agy-orbit-svg" viewBox="0 0 220 220" role="img" aria-label={"Gemini " + rows.map(a =>
      a.emailPrefix + " " + t("usage.board_agy_7d_line", { pct: percent(a.geminiWeekly.remainingPct) })).join(", ")}>
      <defs>
        <linearGradient id="qb-agy-blue" gradientUnits="userSpaceOnUse" x1="40" y1="53" x2="180" y2="53">
          <stop offset="0" stopColor="var(--qb-agy-blue-0)"/>
          <stop offset="0.5" stopColor="var(--qb-agy-blue-1)"/>
          <stop offset="1" stopColor="var(--qb-agy-blue-2)"/>
        </linearGradient>
        <linearGradient id="qb-agy-cyan" gradientUnits="userSpaceOnUse" x1="194" y1="78" x2="124" y2="199">
          <stop offset="0" stopColor="var(--qb-agy-cyan-0)"/>
          <stop offset="0.5" stopColor="var(--qb-agy-cyan-1)"/>
          <stop offset="1" stopColor="var(--qb-agy-cyan-2)"/>
        </linearGradient>
        <linearGradient id="qb-agy-indigo" gradientUnits="userSpaceOnUse" x1="96" y1="199" x2="26" y2="78">
          <stop offset="0" stopColor="var(--qb-agy-indigo-0)"/>
          <stop offset="0.5" stopColor="var(--qb-agy-indigo-1)"/>
          <stop offset="1" stopColor="var(--qb-agy-indigo-2)"/>
        </linearGradient>
        <path id="qb-agy-g-shape" d={AGY_G_SHAPE_D}/>
        <clipPath id="qb-agy-g-clip">
          <use href="#qb-agy-g-shape"/>
        </clipPath>
        <radialGradient id="qb-agy-g-halo-grad" cx="44%" cy="36%" r="60%">
          <stop className="agy-g-halo-a" offset="0"/>
          <stop className="agy-g-halo-b" offset="0.62"/>
          <stop className="agy-g-halo-c" offset="1"/>
        </radialGradient>
        <linearGradient id="qb-agy-g-glass" gradientUnits="userSpaceOnUse" x1="72" y1="68" x2="148" y2="152">
          <stop className="agy-g-stop-a" offset="0"/>
          <stop className="agy-g-stop-b" offset="0.48"/>
          <stop className="agy-g-stop-c" offset="1"/>
        </linearGradient>
        <linearGradient id="qb-agy-g-sheen-grad" gradientUnits="userSpaceOnUse" x1="74" y1="66" x2="124" y2="124">
          <stop className="agy-g-sheen-a" offset="0"/>
          <stop className="agy-g-sheen-b" offset="1"/>
        </linearGradient>
        <linearGradient id="qb-agy-g-edge" gradientUnits="userSpaceOnUse" x1="72" y1="68" x2="148" y2="152">
          <stop className="agy-g-edge-a" offset="0"/>
          <stop className="agy-g-edge-b" offset="0.52"/>
          <stop className="agy-g-edge-c" offset="1"/>
        </linearGradient>
        <filter id="qb-agy-bloom" filterUnits="userSpaceOnUse" x="-30" y="-30" width="280" height="280">
          <feGaussianBlur stdDeviation="7"/>
        </filter>
        <filter id="qb-agy-g-blur" filterUnits="userSpaceOnUse" x="-20" y="-20" width="260" height="260">
          <feGaussianBlur stdDeviation="8"/>
        </filter>
        <filter id="qb-agy-soften" filterUnits="userSpaceOnUse" x="-10" y="-10" width="240" height="240">
          <feGaussianBlur stdDeviation="2"/>
        </filter>
        <filter id="qb-agy-glint" filterUnits="userSpaceOnUse" x="-10" y="-10" width="240" height="240">
          <feGaussianBlur stdDeviation="0.9"/>
        </filter>
      </defs>
      {rows.map((a, index) => {
        const { trackPath, specPath } = agyRingGeometry(AGY_RING.radii.weekly, index, rows.length);
        const length = agyFillLength(a.geminiWeekly);
        const spec = agySpecDash(length);
        const gradient = `url(#qb-agy-${a.tone})`;
        const dash = `${length} 100`;
        return (
          <g key={a.id} className={`agy-ring${length === null ? " is-unknown" : ""}${a.isStale ? " is-stale" : ""}`}
            data-agy-ring-seat={a.id} data-tone={a.tone}>
            <path className="agy-tube-wall" data-geo="track" d={trackPath} />
            <path className="agy-tube-bore" data-geo="track" d={trackPath} />
            {length !== null && length > 0 && <>
              <path className="agy-arc-glow" data-geo="fill" d={trackPath} pathLength={100} stroke={gradient} strokeDasharray={dash} filter="url(#qb-agy-bloom)" />
              <path className="agy-arc-body" data-geo="fill" d={trackPath} pathLength={100} stroke={gradient} strokeDasharray={dash} />
              <path className="agy-arc-core" data-geo="fill" d={trackPath} pathLength={100} strokeDasharray={dash} filter="url(#qb-agy-soften)" />
              {spec && <path className="agy-arc-spec" data-geo="spec" d={specPath} pathLength={100} strokeDasharray={spec.array} strokeDashoffset={spec.offset} filter="url(#qb-agy-glint)" />}
            </>}
          </g>
        );
      })}
      <g className="agy-g-mark" aria-hidden="true">
        <circle className="agy-g-halo" cx="110" cy="110" r="62" fill="url(#qb-agy-g-halo-grad)"/>
        <use className="agy-g-glow" href="#qb-agy-g-shape" filter="url(#qb-agy-g-blur)"/>
        <use className="agy-g-body" href="#qb-agy-g-shape" fill="url(#qb-agy-g-glass)"/>
        <ellipse className="agy-g-sheen" cx="98" cy="86" rx="44" ry="26" transform="rotate(-24 98 86)" fill="url(#qb-agy-g-sheen-grad)" clipPath="url(#qb-agy-g-clip)"/>
        <use className="agy-g-rim" href="#qb-agy-g-shape" stroke="url(#qb-agy-g-edge)"/>
      </g>
    </svg>
  );
}
