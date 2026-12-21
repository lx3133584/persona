// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import * as usageRefresh from "../../lib/usage-refresh";
import * as usageWindows from "../../lib/usage-windows";
import type { UsageAccount, UsageBoardMeta } from "../../lib/usage-windows";
import {
  AGY_RING,
  agyFillLength,
  agyRingGeometry,
  agySpecDash,
  deriveAgyVisibleStatus,
  formatAgyAuthTag,
  formatAgyPartnerSeries,
  projectQuotaBoard,
} from "./model";
import { QUOTA_BOARD_THEME_STORAGE_KEY, QuotaBoardOverlay } from "./QuotaBoardOverlay";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const NOW = Date.parse("2026-12-19T12:30:45Z");
const IN_2H = new Date(NOW + 2 * 3600_000).toISOString();
const IN_3D = new Date(NOW + 3 * 86400_000).toISOString();
const IN_5D = new Date(NOW + 5 * 86400_000).toISOString();

function makeSanitizedFixture(): { accounts: UsageAccount[]; meta: UsageBoardMeta } {
  const checkedUnix = Math.floor((NOW - 120_000) / 1000);
  const accounts: UsageAccount[] = [
    {
      id: "codex-pro-1",
      provider: "codex",
      name: "Codex Pro",
      plan: "pro",
      account_label: "alpha-pro",
      sampled_at: new Date(NOW - 60_000).toISOString(),
      windows: [
        {
          label: "7d",
          window_minutes: 10080,
          used_percent: 22,
          resets_at: IN_5D,
          board: { role: "weekly", pool_group: "account", remaining_pct: 78 },
        },
      ],
      board: {
        email_prefix: "alpha-pro",
        plan_family: "pro",
        seat_state: "active",
        five_hour_policy: "unlimited",
        reset_credits: 12,
      },
    },
    {
      id: "codex-plus-2",
      provider: "codex",
      name: "Codex Plus",
      plan: "plus",
      account_label: "beta-plus",
      sampled_at: new Date(NOW - 60_000).toISOString(),
      windows: [
        {
          label: "7d",
          window_minutes: 10080,
          used_percent: 62,
          resets_at: IN_3D,
          board: { role: "weekly", pool_group: "account", remaining_pct: 38 },
        },
        {
          label: "5h",
          window_minutes: 300,
          used_percent: 85,
          resets_at: IN_2H,
          board: { role: "five_hour", pool_group: "account", remaining_pct: 15 },
        },
      ],
      board: {
        email_prefix: "beta-plus",
        plan_family: "plus",
        seat_state: "active",
        five_hour_policy: "metered",
        reset_credits: 3,
      },
    },
    // 6 Claude seats covering ALL 5 states + Fable none vs unreported
    {
      id: "claude-01",
      provider: "claude",
      name: "Claude Ultra",
      account_label: "seat-alpha",
      sampled_at: new Date(NOW - 120_000).toISOString(),
      windows: [
        {
          label: "7d",
          window_minutes: 10080,
          used_percent: 25,
          resets_at: IN_5D,
          protect_percent: 95,
          board: { role: "weekly", pool_group: "account", remaining_pct: 75 },
        },
        {
          label: "7d",
          window_minutes: 10080,
          model: "fable",
          used_percent: 40,
          resets_at: IN_3D,
          board: { role: "weekly_fable", pool_group: "fable", remaining_pct: 60 },
        },
      ],
      board: {
        email_prefix: "seat-alpha",
        plan_family: "ultra",
        seat_state: "active",
        five_hour_policy: "unlimited",
        quota_gate_enabled: true,
        quota_gate_threshold_pct: 95,
      },
    },
    {
      id: "claude-02",
      provider: "claude",
      name: "Claude Max",
      account_label: "seat-beta",
      sampled_at: new Date(NOW - 120_000).toISOString(),
      windows: [
        {
          label: "7d",
          window_minutes: 10080,
          used_percent: 52,
          resets_at: IN_5D,
          board: { role: "weekly", pool_group: "account", remaining_pct: 48 },
        },
        {
          label: "5h",
          window_minutes: 300,
          used_percent: 30,
          resets_at: IN_2H,
          board: { role: "five_hour", pool_group: "account", remaining_pct: 70 },
        },
        {
          label: "7d",
          window_minutes: 10080,
          model: "fable",
          used_percent: 65,
          resets_at: IN_5D,
          board: { role: "weekly_fable", pool_group: "fable", remaining_pct: 35 },
        },
      ],
      board: {
        email_prefix: "seat-beta",
        plan_family: "max",
        seat_state: "cooling",
        five_hour_policy: "metered",
      },
    },
    {
      id: "claude-03",
      provider: "claude",
      name: "Claude Max",
      account_label: "seat-gamma",
      sampled_at: new Date(NOW - 120_000).toISOString(),
      windows: [
        {
          label: "7d",
          window_minutes: 10080,
          used_percent: 45,
          resets_at: IN_5D,
          board: { role: "weekly", pool_group: "account", remaining_pct: 55 },
        },
        {
          label: "5h",
          window_minutes: 300,
          used_percent: 100,
          resets_at: IN_2H,
          board: { role: "five_hour", pool_group: "account", remaining_pct: 0 },
        },
        {
          label: "7d",
          window_minutes: 10080,
          model: "fable",
          used_percent: 50,
          resets_at: IN_5D,
          board: { role: "weekly_fable", pool_group: "fable", remaining_pct: 50 },
        },
      ],
      board: {
        email_prefix: "seat-gamma",
        plan_family: "max",
        seat_state: "five_exhausted",
        five_hour_policy: "metered",
      },
    },
    {
      id: "claude-04",
      provider: "claude",
      name: "Claude Pro",
      account_label: "seat-delta",
      sampled_at: new Date(NOW - 120_000).toISOString(),
      windows: [
        {
          label: "7d",
          window_minutes: 10080,
          used_percent: 100,
          resets_at: IN_3D,
          board: { role: "weekly", pool_group: "account", remaining_pct: 0 },
        },
      ],
      board: {
        email_prefix: "seat-delta",
        plan_family: "pro",
        seat_state: "week_exhausted",
        five_hour_policy: "metered",
        fable_missing_reason: "none",
      },
    },
    {
      id: "claude-05",
      provider: "claude",
      name: "Claude Relay",
      account_label: "seat-epsilon",
      sampled_at: new Date(NOW - 120_000).toISOString(),
      windows: [
        {
          label: "7d",
          window_minutes: 10080,
          used_percent: 32,
          resets_at: IN_5D,
          board: { role: "weekly", pool_group: "account", remaining_pct: 68 },
        },
      ],
      board: {
        email_prefix: "seat-epsilon",
        plan_family: "max",
        seat_state: "down",
        five_hour_policy: "metered",
        fable_missing_reason: "unreported",
      },
    },
    {
      id: "claude-06",
      provider: "claude",
      name: "Claude Max",
      account_label: "seat-zeta",
      sampled_at: new Date(NOW - 120_000).toISOString(),
      windows: [
        {
          label: "7d",
          window_minutes: 10080,
          used_percent: 18,
          resets_at: IN_5D,
          board: { role: "weekly", pool_group: "account", remaining_pct: 82 },
        },
        {
          label: "5h",
          window_minutes: 300,
          used_percent: 15,
          resets_at: IN_2H,
          board: { role: "five_hour", pool_group: "account", remaining_pct: 85 },
        },
        {
          label: "7d",
          window_minutes: 10080,
          model: "fable",
          used_percent: 25,
          resets_at: IN_5D,
          board: { role: "weekly_fable", pool_group: "fable", remaining_pct: 75 },
        },
      ],
      board: {
        email_prefix: "seat-zeta",
        plan_family: "max",
        seat_state: "active",
        five_hour_policy: "metered",
      },
    },
    // 3 Antigravity accounts (blue / cyan / indigo)
    {
      id: "agy-1",
      provider: "antigravity",
      name: "Antigravity Ultra",
      plan: "ultra",
      account_label: "agy-one",
      sampled_at: new Date(NOW - 90_000).toISOString(),
      windows: [
        {
          label: "5h",
          window_minutes: 300,
          model: "gemini",
          used_percent: 0.4,
          resets_at: IN_2H,
          board: { role: "five_hour", pool_group: "primary", remaining_pct: 99, remaining_fraction: 0.996 },
        },
        {
          label: "7d",
          window_minutes: 10080,
          model: "gemini",
          used_percent: 12,
          resets_at: IN_5D,
          board: { role: "weekly", pool_group: "primary", remaining_pct: 88, remaining_fraction: 0.88 },
        },
        {
          label: "5h",
          window_minutes: 300,
          model: "claude/gpt",
          used_percent: 0,
          board: { role: "five_hour", pool_group: "partner", remaining_pct: 100, remaining_fraction: 1 },
        },
        {
          label: "7d",
          window_minutes: 10080,
          model: "claude/gpt",
          used_percent: 0,
          board: { role: "weekly", pool_group: "partner", remaining_pct: 100, remaining_fraction: 1 },
        },
      ],
      board: {
        email_prefix: "agy-one",
        plan_family: "ultra",
        selected_on: ["node-a", "node-b"],
        fetched_at_unix: Math.floor((NOW - 90_000) / 1000),
      },
    },
    {
      id: "agy-2",
      provider: "antigravity",
      name: "Antigravity Ultra",
      plan: "ultra",
      account_label: "agy-two",
      sampled_at: new Date(NOW - 180_000).toISOString(),
      windows: [
        {
          label: "5h",
          window_minutes: 300,
          model: "gemini",
          used_percent: 40,
          resets_at: IN_2H,
          board: { role: "five_hour", pool_group: "primary", remaining_pct: 60, remaining_fraction: 0.6 },
        },
        {
          label: "7d",
          window_minutes: 10080,
          model: "gemini",
          used_percent: 25,
          resets_at: IN_5D,
          board: { role: "weekly", pool_group: "primary", remaining_pct: 75, remaining_fraction: 0.75 },
        },
        {
          label: "5h",
          window_minutes: 300,
          model: "claude/gpt",
          used_percent: 1,
          board: { role: "five_hour", pool_group: "partner", remaining_pct: 99, remaining_fraction: 0.99 },
        },
        {
          label: "7d",
          window_minutes: 10080,
          model: "claude/gpt",
          used_percent: 0,
          board: { role: "weekly", pool_group: "partner", remaining_pct: 100, remaining_fraction: 1 },
        },
      ],
      board: {
        email_prefix: "agy-two",
        plan_family: "ultra",
        selected_on: ["node-c"],
        fetched_at_unix: Math.floor((NOW - 180_000) / 1000),
      },
    },
    {
      id: "agy-3",
      provider: "antigravity",
      name: "Antigravity Ultra",
      plan: "ultra",
      account_label: "agy-three",
      sampled_at: new Date(NOW - 600_000).toISOString(),
      windows: [
        {
          label: "5h",
          window_minutes: 300,
          model: "gemini",
          used_percent: 99.6,
          resets_at: IN_2H,
          board: { role: "five_hour", pool_group: "primary", remaining_pct: 0, remaining_fraction: 0.004 },
        },
        {
          label: "7d",
          window_minutes: 10080,
          model: "gemini",
          used_percent: 99.6,
          resets_at: IN_3D,
          board: { role: "weekly", pool_group: "primary", remaining_pct: 0, remaining_fraction: 0.004 },
        },
        {
          label: "5h",
          window_minutes: 300,
          model: "claude/gpt",
          used_percent: 0,
          board: { role: "five_hour", pool_group: "partner", remaining_pct: 100, remaining_fraction: 1 },
        },
        {
          label: "7d",
          window_minutes: 10080,
          model: "claude/gpt",
          used_percent: 0,
          board: { role: "weekly", pool_group: "partner", remaining_pct: 100, remaining_fraction: 1 },
        },
      ],
      board: {
        email_prefix: "agy-three",
        plan_family: "ultra",
        fetched_at_unix: Math.floor((NOW - 600_000) / 1000),
      },
    },
  ];
  const meta: UsageBoardMeta = {
    shown_checked_at_unix: checkedUnix,
    codex_checked_at_unix: checkedUnix,
    weekly_avg_remaining_pct: 55,
    weekly_reported: 6,
    weekly_total: 6,
    fable_avg_remaining_pct: 55,
    fable_reported: 4,
    fable_total: 5,
    fable_plan_excluded: 1,
    tightest_fable: { account_id: "claude-02", email_prefix: "seat-beta", remaining_pct: 35 },
    antigravity_status: "ok",
    antigravity_latest_fetched_at_unix: Math.floor((NOW - 90_000) / 1000),
  };
  return { accounts, meta };
}

let host: HTMLDivElement;
let root: Root;

beforeEach(() => {
  localStorage.clear();
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  document.body.style.overflow = "";
  vi.restoreAllMocks();
  vi.useRealTimers();
});

describe("QuotaBoard pure model & geometry", () => {
  it("places Antigravity segment 0 symmetrically around 12 o'clock (270°) with zero top gap", () => {
    const seg0 = agyRingGeometry(AGY_RING.radii.weekly, 0, 3);
    const midpoint = (seg0.startDegrees + seg0.endDegrees) / 2;
    expect(midpoint).toBeCloseTo(270, 5);
    expect(seg0.endDegrees - seg0.startDegrees).toBeCloseTo(120 - AGY_RING.segmentGapDegrees, 5);
    expect(seg0.trackPath).toContain(`A ${AGY_RING.radii.weekly} ${AGY_RING.radii.weekly}`);
    expect(seg0.specPath).toContain(`A ${AGY_RING.radii.weekly + AGY_RING.specOffset}`);
  });

  it("returns 0 fill length when floored pct is 0 so zero-quota leaves an empty track with no cap dot", () => {
    expect(agyFillLength({ remainingPct: 0, fraction: 0.004, resetsAt: null, checkedAtMs: null, expired: false })).toBe(0);
    expect(agyFillLength({ remainingPct: 75, fraction: 0.754, resetsAt: null, checkedAtMs: null, expired: false })).toBe(75.4);
    expect(agyFillLength({ remainingPct: null, fraction: null, resetsAt: null, checkedAtMs: null, expired: false })).toBeNull();
    expect(agySpecDash(0)).toBeNull();
    expect(agySpecDash(5)).toBeNull();
    expect(agySpecDash(50)).toEqual({ array: "45 100", offset: -2.5 });
  });

  it("formats Antigravity auth tags and partner series accurately", () => {
    const { accounts, meta } = makeSanitizedFixture();
    const snap = projectQuotaBoard(accounts, meta, NOW);
    expect(snap.antigravity.status).toBe("ok");
    expect(snap.antigravity.authTag).toBe("ULTRA × 3");
    expect(snap.antigravity.partnerFiveHourText).toBe("100/99/100%");
    expect(snap.antigravity.partnerWeeklyText).toBe("100%");

    expect(formatAgyPartnerSeries([100, null, 80])).toBe("100% / — / 80%");
    expect(formatAgyPartnerSeries([null, null])).toBeNull();
    expect(formatAgyAuthTag([], "error")).toBe("ERROR");
    expect(formatAgyAuthTag(snap.antigravity.accounts, "stale")).toBe("CACHE");
    expect(deriveAgyVisibleStatus({ antigravity_status: "error" }, snap.antigravity.accounts)).toBe("error");
  });

  it("projects 6 Claude seats in packed tier with all 5 states, Fable dichotomy, and Codex reset credits", () => {
    const { accounts, meta } = makeSanitizedFixture();
    const snap = projectQuotaBoard(accounts, meta, NOW);
    expect(snap.claude.summary.density).toBe("packed");
    expect(snap.claude.summary.readyCount).toBe(2);
    expect(snap.claude.summary.totalCount).toBe(6);
    expect(snap.claude.seats.map((s) => s.seatState)).toEqual([
      "active",
      "cooling",
      "five_exhausted",
      "week_exhausted",
      "down",
      "active",
    ]);
    expect(snap.claude.seats[3].fableTube.state).toBe("na");
    expect(snap.claude.seats[4].fableTube.state).toBe("unknown");
    expect(snap.codex.totalResetCredits).toBe(15);
    expect(snap.codex.seats[0].fiveHourUnlimited).toBe(true);
    expect(snap.pools).toEqual({
      codex: { ready: 2, total: 2 },
      claude: { ready: 2, total: 6 },
      antigravity: { ready: 2, total: 3 },
    });
  });

  it("prefers dedicated groups over generic samples, leaves stale cache local, and shows real vessel levels", () => {
    const { accounts, meta } = makeSanitizedFixture();
    const codex = accounts[0];
    const generic = { ...codex, provider: "antigravity", id: "meter", board: { email_prefix: "generic" } };
    const plain = { ...codex, id: "local", board: undefined };
    const snap = projectQuotaBoard([plain, generic, ...accounts], { ...meta, antigravity_status: "stale" }, NOW);
    expect(snap.codex.seats).toHaveLength(2);
    expect(snap.antigravity.accounts.map(a => a.id)).not.toContain("meter");
    expect(snap.health).toBe("active");
    const low = { ...codex, windows: [{ ...codex.windows[0], board: { ...codex.windows[0].board, remaining_pct: 3 } }] };
    expect(projectQuotaBoard([low], undefined, NOW).codex.seats[0].weeklyLevel).toBe(3);
    expect(projectQuotaBoard([plain], undefined, NOW).codex.seats).toHaveLength(1);
  });

  it("assigns Claude density tiers for 4 / 5 / 6 seats", () => {
    const { accounts, meta } = makeSanitizedFixture();
    const claudeOnly = accounts.filter((a) => a.provider === "claude");
    expect(projectQuotaBoard(claudeOnly.slice(0, 4), meta, NOW).claude.summary.density).toBe("regular");
    expect(projectQuotaBoard(claudeOnly.slice(0, 5), meta, NOW).claude.summary.density).toBe("dense");
    expect(projectQuotaBoard(claudeOnly.slice(0, 6), meta, NOW).claude.summary.density).toBe("packed");
  });

  it("ignores stale/problem on cooling/exhausted/down seats for board health and decouples Claude vs Codex freshness", async () => {
    const codexActiveTs = NOW - 30_000; // just now
    const codexCoolingTs = NOW - 61 * 60_000; // 1h ago
    const claudeActiveTs = NOW - 120_000; // 2m ago
    const claudeActiveNewerTs = NOW - 60_000; // 1m ago
    const claudeDownTs = NOW - 7 * 3600_000; // 7h ago (> 6h stale threshold)
    const accounts: UsageAccount[] = [
      {
        id: "codex-active",
        provider: "codex",
        name: "Codex Pro",
        plan: "pro",
        sampled_at: new Date(codexActiveTs).toISOString(),
        windows: [{ label: "7d", window_minutes: 10080, used_percent: 20, resets_at: IN_5D, board: { role: "weekly", pool_group: "account", remaining_pct: 80, checked_at_unix: Math.floor(codexActiveTs / 1000) } }],
        board: { email_prefix: "pro-active", plan_family: "pro", seat_state: "active", five_hour_policy: "unlimited" },
      },
      {
        id: "codex-cooling",
        provider: "codex",
        name: "Codex Plus",
        plan: "plus",
        sampled_at: new Date(codexCoolingTs).toISOString(),
        stale: true,
        windows: [{ label: "7d", window_minutes: 10080, used_percent: 60, resets_at: IN_5D, board: { role: "weekly", pool_group: "account", remaining_pct: 40, checked_at_unix: Math.floor(codexCoolingTs / 1000) } }],
        board: { email_prefix: "plus-cool", plan_family: "plus", seat_state: "cooling", five_hour_policy: "metered" },
      },
      {
        id: "claude-active-older",
        provider: "claude",
        name: "Claude Max",
        sampled_at: new Date(claudeActiveTs).toISOString(),
        windows: [{ label: "7d", window_minutes: 10080, used_percent: 30, resets_at: IN_5D, board: { role: "weekly", pool_group: "account", remaining_pct: 70, checked_at_unix: Math.floor(claudeActiveTs / 1000) } }],
        board: { email_prefix: "cl-active-1", plan_family: "max", seat_state: "active", five_hour_policy: "metered" },
      },
      {
        id: "claude-active-newer",
        provider: "claude",
        name: "Claude Max",
        sampled_at: new Date(claudeActiveNewerTs).toISOString(),
        windows: [{ label: "7d", window_minutes: 10080, used_percent: 25, resets_at: IN_5D, board: { role: "weekly", pool_group: "account", remaining_pct: 75, checked_at_unix: Math.floor(claudeActiveNewerTs / 1000) } }],
        board: { email_prefix: "cl-active-2", plan_family: "max", seat_state: "active", five_hour_policy: "metered" },
      },
      {
        id: "claude-down-stale",
        provider: "claude",
        name: "Claude Max",
        sampled_at: new Date(claudeDownTs).toISOString(),
        stale: true,
        problem: "error",
        windows: [{ label: "7d", window_minutes: 10080, used_percent: 50, resets_at: IN_5D, board: { role: "weekly", pool_group: "account", remaining_pct: 50, checked_at_unix: Math.floor(claudeDownTs / 1000) } }],
        board: { email_prefix: "cl-down", plan_family: "max", seat_state: "down", five_hour_policy: "metered" },
      },
    ];

    // 1. With new backend meta (including claude_checked_at_unix): decoupled freshness & active health.
    const meta: UsageBoardMeta = {
      shown_checked_at_unix: Math.floor(claudeActiveTs / 1000),
      codex_checked_at_unix: Math.floor(codexActiveTs / 1000),
      claude_checked_at_unix: Math.floor(claudeActiveTs / 1000),
    };
    const snapWithMeta = projectQuotaBoard(accounts, meta, NOW);
    expect(snapWithMeta.health).toBe("active");
    expect(snapWithMeta.isDataStale).toBe(false);
    expect(snapWithMeta.codexCheckedAtMs).toBe(Math.floor(codexActiveTs / 1000) * 1000);
    expect(snapWithMeta.claudeCheckedAtMs).toBe(Math.floor(claudeActiveTs / 1000) * 1000);

    // 2. Without meta: local derivation excludes cooling/down seats for channel & global freshness.
    const snapNoMeta = projectQuotaBoard(accounts, undefined, NOW);
    expect(snapNoMeta.health).toBe("active");
    expect(snapNoMeta.isDataStale).toBe(false);
    expect(snapNoMeta.codexCheckedAtMs).toBe(Math.floor(codexActiveTs / 1000) * 1000);
    expect(snapNoMeta.claudeCheckedAtMs).toBe(Math.floor(claudeActiveTs / 1000) * 1000);
    expect(snapNoMeta.shownCheckedAtMs).toBe(Math.floor(claudeActiveTs / 1000) * 1000);

    // 3. Old backend omitting claude_checked_at_unix: Claude card falls back to oldest active Claude seat, not Codex's older timestamp.
    const olderCodexMeta: UsageBoardMeta = {
      shown_checked_at_unix: Math.floor((NOW - 10 * 60_000) / 1000),
      codex_checked_at_unix: Math.floor((NOW - 10 * 60_000) / 1000),
    };
    await act(async () => {
      root.render(<QuotaBoardOverlay onClose={() => {}} accounts={accounts} boardMeta={olderCodexMeta} now={NOW} />);
    });
    const codexStrong = document.body.querySelector('[data-qb-card="codex"] .card-sub-footer strong')!;
    const claudeStrong = document.body.querySelector('[data-qb-card="claude"] .footer-freshness-info strong')!;
    expect(codexStrong.textContent).toContain("10");
    expect(claudeStrong.textContent).toContain("2");
    expect(codexStrong.classList.contains("is-aged")).toBe(false);
    expect(claudeStrong.classList.contains("is-aged")).toBe(false);
  });

  it("handles all-cooling fallback without false stale/is-aged, all-down offline, and truly stale/problem active seats", async () => {
    const stale20mTs = NOW - 20 * 60_000;
    const cooling1hTs = NOW - 65 * 60_000;
    const cooling30mTs = NOW - 30 * 60_000;
    const down7hTs = NOW - 7 * 3600_000;

    // 1. All seats cooling (>15m, even stale: true after 6h, healthy gateway): health stays "active", no is-aged warning.
    const allCooling: UsageAccount[] = [
      {
        id: "cx-cool-1",
        provider: "codex",
        name: "Codex Plus",
        sampled_at: new Date(cooling1hTs).toISOString(),
        stale: true,
        windows: [{ label: "7d", window_minutes: 10080, used_percent: 60, resets_at: IN_5D, board: { role: "weekly", pool_group: "account", remaining_pct: 40, checked_at_unix: Math.floor(cooling1hTs / 1000) } }],
        board: { email_prefix: "cx-c1", plan_family: "plus", seat_state: "cooling", five_hour_policy: "metered" },
      },
      {
        id: "cl-cool-1",
        provider: "claude",
        name: "Claude Max",
        sampled_at: new Date(cooling30mTs).toISOString(),
        stale: true,
        windows: [{ label: "7d", window_minutes: 10080, used_percent: 100, resets_at: IN_5D, board: { role: "weekly", pool_group: "account", remaining_pct: 0, checked_at_unix: Math.floor(cooling30mTs / 1000) } }],
        board: { email_prefix: "cl-c1", plan_family: "max", seat_state: "week_exhausted", five_hour_policy: "metered" },
      },
    ];
    const allCoolingMeta: UsageBoardMeta = {
      codex_checked_at_unix: Math.floor(cooling1hTs / 1000),
      claude_checked_at_unix: Math.floor(cooling30mTs / 1000),
    };
    const coolingSnap = projectQuotaBoard(allCooling, allCoolingMeta, NOW);
    expect(coolingSnap.health).toBe("active");
    expect(coolingSnap.isDataStale).toBe(false);
    expect(coolingSnap.shownCheckedAtMs).toBeNull();
    expect(coolingSnap.codexCheckedAtMs).toBe(Math.floor(cooling1hTs / 1000) * 1000);
    expect(coolingSnap.claudeCheckedAtMs).toBe(Math.floor(cooling30mTs / 1000) * 1000);

    const coolingNoMeta = projectQuotaBoard(allCooling, undefined, NOW);
    expect(coolingNoMeta.health).toBe("active");
    expect(coolingNoMeta.shownCheckedAtMs).toBeNull();
    expect(coolingNoMeta.codexCheckedAtMs).toBe(Math.floor(cooling1hTs / 1000) * 1000);
    expect(coolingNoMeta.claudeCheckedAtMs).toBe(Math.floor(cooling30mTs / 1000) * 1000);

    await act(async () => {
      root.render(<QuotaBoardOverlay onClose={() => {}} accounts={allCooling} boardMeta={allCoolingMeta} now={NOW} />);
    });
    expect(document.body.querySelector('[data-qb-card="clock"] [data-health="active"]')).toBeTruthy();
    expect(document.body.querySelector('[data-qb-card="codex"] .card-sub-footer strong')?.classList.contains("is-aged")).toBe(false);
    expect(document.body.querySelector('[data-qb-card="claude"] .footer-freshness-info strong')?.classList.contains("is-aged")).toBe(false);

    // 2. All seats cooling + gateway failure (problem: "unreachable") -> MUST still flag "stale".
    const allCoolingGatewayDown = allCooling.map((a) => ({ ...a, problem: "unreachable" }));
    expect(projectQuotaBoard(allCoolingGatewayDown, allCoolingMeta, NOW).health).toBe("stale");

    // 2b. Multi-source / cross-channel: fresh active Codex + cooling Claude with gateway failure -> MUST still flag "stale" (while per-account "error" on cooling stays "active").
    const freshActiveCodex: UsageAccount = {
      id: "cx-fresh-active",
      provider: "codex",
      name: "Codex Pro",
      sampled_at: new Date(NOW - 30_000).toISOString(),
      windows: [{ label: "7d", window_minutes: 10080, used_percent: 20, resets_at: IN_5D, board: { role: "weekly", pool_group: "account", remaining_pct: 80, checked_at_unix: Math.floor((NOW - 30_000) / 1000) } }],
      board: { email_prefix: "cx-fresh", plan_family: "pro", seat_state: "active", five_hour_policy: "unlimited" },
    };
    const coolingClaudeUnreachable: UsageAccount = { ...allCooling[1], problem: "unreachable" };
    const freshCodexMeta: UsageBoardMeta = {
      shown_checked_at_unix: Math.floor((NOW - 30_000) / 1000),
      codex_checked_at_unix: Math.floor((NOW - 30_000) / 1000),
      claude_checked_at_unix: Math.floor(cooling30mTs / 1000),
    };
    expect(projectQuotaBoard([freshActiveCodex, coolingClaudeUnreachable], freshCodexMeta, NOW).health).toBe("stale");
    expect(projectQuotaBoard([freshActiveCodex, { ...allCooling[1], problem: "error" }], freshCodexMeta, NOW).health).toBe("active");

    // 2c. Board seat with numeric weekly window but NO weekly checked_at_unix must NOT invent freshness from sampled_at (while plain non-board rows still use sampled_at).
    const undatedBoardClaude: UsageAccount = {
      id: "cl-undated-board",
      provider: "claude",
      name: "Claude Max",
      sampled_at: new Date(NOW).toISOString(),
      windows: [{ label: "7d", window_minutes: 10080, used_percent: 30, resets_at: IN_5D, board: { role: "weekly", pool_group: "account", remaining_pct: 70 } }],
      board: { email_prefix: "cl-undated", plan_family: "max", seat_state: "active", five_hour_policy: "metered" },
    };
    const undatedSnap = projectQuotaBoard([undatedBoardClaude], {}, NOW);
    expect(undatedSnap.claudeCheckedAtMs).toBeNull();
    expect(projectQuotaBoard([undatedBoardClaude], undefined, NOW).shownCheckedAtMs).toBeNull();
    const plainClaude: UsageAccount = {
      id: "cl-plain",
      provider: "claude",
      name: "Claude Local",
      sampled_at: new Date(NOW - 120_000).toISOString(),
      windows: [{ label: "7d", window_minutes: 10080, used_percent: 30, resets_at: IN_5D }],
    };
    expect(projectQuotaBoard([plainClaude], undefined, NOW).claudeCheckedAtMs).toBe(NOW - 120_000);

    // 3. All seats down -> health = "offline" and channel freshness = null.
    const allDown: UsageAccount[] = [
      {
        id: "cx-down",
        provider: "codex",
        name: "Codex Plus",
        sampled_at: new Date(down7hTs).toISOString(),
        stale: true,
        windows: [],
        board: { email_prefix: "cx-d", plan_family: "plus", seat_state: "down" },
      },
      {
        id: "cl-down",
        provider: "claude",
        name: "Claude Max",
        sampled_at: new Date(down7hTs).toISOString(),
        stale: true,
        windows: [],
        board: { email_prefix: "cl-d", plan_family: "max", seat_state: "down" },
      },
    ];
    const downSnap = projectQuotaBoard(allDown, {}, NOW);
    expect(downSnap.health).toBe("offline");
    expect(downSnap.codexCheckedAtMs).toBeNull();
    expect(downSnap.claudeCheckedAtMs).toBeNull();

    // 4. Truly stale active seat (>15m) -> health = "stale", isDataStale = true, and active channel freshness gets is-aged.
    const staleActive: UsageAccount[] = [
      {
        id: "cl-stale-active",
        provider: "claude",
        name: "Claude Max",
        sampled_at: new Date(stale20mTs).toISOString(),
        windows: [{ label: "7d", window_minutes: 10080, used_percent: 20, resets_at: IN_5D, board: { role: "weekly", pool_group: "account", remaining_pct: 80, checked_at_unix: Math.floor(stale20mTs / 1000) } }],
        board: { email_prefix: "cl-stale", plan_family: "max", seat_state: "active", five_hour_policy: "metered" },
      },
    ];
    const staleActiveMeta: UsageBoardMeta = {
      shown_checked_at_unix: Math.floor(stale20mTs / 1000),
      claude_checked_at_unix: Math.floor(stale20mTs / 1000),
    };
    const staleSnap = projectQuotaBoard(staleActive, staleActiveMeta, NOW);
    expect(staleSnap.health).toBe("stale");
    expect(staleSnap.isDataStale).toBe(true);
    expect(projectQuotaBoard(staleActive, undefined, NOW).health).toBe("stale");

    // Active seat flagged stale/problem by backend even within 15m -> health = "stale".
    const problemActive = [{ ...staleActive[0], sampled_at: new Date(NOW - 60_000).toISOString(), problem: "unreachable" }];
    expect(projectQuotaBoard(problemActive, { shown_checked_at_unix: Math.floor((NOW - 60_000) / 1000) }, NOW).health).toBe("stale");

    await act(async () => {
      root.render(<QuotaBoardOverlay onClose={() => {}} accounts={staleActive} boardMeta={staleActiveMeta} now={NOW} />);
    });
    expect(document.body.querySelector('[data-qb-card="clock"] [data-health="stale"]')).toBeTruthy();
    expect(document.body.querySelector('[data-qb-card="claude"] .footer-freshness-info strong')?.classList.contains("is-aged")).toBe(true);
  });
});

describe("QuotaBoardOverlay DOM, lifecycle, and interactions", () => {
  it("mounts via Portal, locks scroll, subscribes to 15s polling, acquires/releases Wake Lock, and exits on Esc", async () => {
    const unsub = vi.fn();
    const pollSpy = vi.spyOn(usageWindows, "subscribeFastUsagePolling").mockReturnValue(unsub);
    const release = vi.fn().mockResolvedValue(undefined);
    const request = vi.fn().mockResolvedValue({ release });
    Object.defineProperty(navigator, "wakeLock", { value: { request }, configurable: true });

    const onClose = vi.fn();
    await act(async () => {
      root.render(<QuotaBoardOverlay onClose={onClose} now={NOW} />);
    });

    const el = document.body.querySelector("[data-qb-root]");
    expect(el).not.toBeNull();
    expect(document.body.style.overflow).toBe("hidden");
    expect(pollSpy).toHaveBeenCalledWith(15_000);
    expect(request).toHaveBeenCalledWith("screen");

    act(() => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" }));
    });
    expect(onClose).toHaveBeenCalledTimes(1);

    await act(async () => {
      root.unmount();
    });
    // Recreate root for afterEach cleanup
    root = createRoot(host);
    expect(unsub).toHaveBeenCalledTimes(1);
    expect(document.body.style.overflow).toBe("");
    expect(release).toHaveBeenCalledTimes(1);
  });

  it("reuses DOM nodes in place by stable account.id across 15s quota updates without remounting tubes", async () => {
    const { accounts, meta } = makeSanitizedFixture();
    await act(async () => {
      root.render(<QuotaBoardOverlay onClose={() => {}} accounts={accounts} boardMeta={meta} now={NOW} />);
    });

    const claudeSeatBefore = document.body.querySelector('[data-seat-id="claude-01"]');
    const liquidBefore = claudeSeatBefore?.querySelector(".qb-tube-liquid") as HTMLElement | null;
    const codexSeatBefore = document.body.querySelector('[data-codex-seat="codex-pro-1"]');
    const agyCardBefore = document.body.querySelector('[data-agy-card="agy-1"]');
    expect(liquidBefore?.closest<HTMLElement>(".tube-slot")?.style.getPropertyValue("--level")).toBe("75%");

    // Mutate levels as if a 15s polling refresh arrived
    const updated = accounts.map((a) =>
      a.id === "claude-01"
        ? {
          ...a,
          windows: a.windows.map((w) =>
            w.board?.role === "weekly" ? { ...w, used_percent: 40, board: { ...w.board, remaining_pct: 60 } } : w,
          ),
        }
        : a,
    );
    await act(async () => {
      root.render(<QuotaBoardOverlay onClose={() => {}} accounts={updated} boardMeta={meta} now={NOW + 15_000} />);
    });

    const claudeSeatAfter = document.body.querySelector('[data-seat-id="claude-01"]');
    const liquidAfter = claudeSeatAfter?.querySelector(".qb-tube-liquid") as HTMLElement | null;
    const codexSeatAfter = document.body.querySelector('[data-codex-seat="codex-pro-1"]');
    const agyCardAfter = document.body.querySelector('[data-agy-card="agy-1"]');

    expect(claudeSeatAfter).toBe(claudeSeatBefore);
    expect(liquidAfter).toBe(liquidBefore);
    expect(codexSeatAfter).toBe(codexSeatBefore);
    expect(agyCardAfter).toBe(agyCardBefore);
    expect(liquidAfter?.closest<HTMLElement>(".tube-slot")?.style.getPropertyValue("--level")).toBe("60%");
  });

  it("keeps controls in the clock header, isolates cache warnings, persists theme and enforces cooldown", async () => {
    vi.useFakeTimers();
    const { accounts, meta } = makeSanitizedFixture();
    const refreshSpy = vi.spyOn(usageRefresh, "refreshUsageWindows").mockResolvedValue(undefined);
    const metaWithCooldown: UsageBoardMeta = {
      ...meta,
      antigravity_status: "stale",
      refresh_cooldown_until_unix: Math.floor((NOW + 45_000) / 1000),
    };

    const onClose = vi.fn();
    await act(async () => {
      root.render(
        <QuotaBoardOverlay
          onClose={onClose}
          accounts={accounts}
          boardMeta={metaWithCooldown}
          now={NOW}
          initialTheme="dark"
        />,
      );
    });

    const qbRoot = document.body.querySelector("[data-qb-root]")!;
    const header = qbRoot.querySelector('[data-qb-card="clock"] header')!;
    expect(header.querySelector("[data-qb-exit]")).toBeTruthy();
    expect(header.querySelector("[data-qb-refresh]")).toBeTruthy();
    expect(header.querySelector("[data-qb-theme-toggle]")).toBeTruthy();
    expect(qbRoot.querySelector("[data-qb-agy-tag]")?.textContent).toBe("CACHE");
    expect(header.querySelector('[data-health="active"]')).toBeTruthy();

    // Cooldown button disabled with countdown
    const refreshBtn = document.body.querySelector("[data-qb-refresh]") as HTMLButtonElement;
    expect(refreshBtn.disabled).toBe(true);
    expect(refreshBtn.textContent).toContain("45");
    expect(refreshSpy).not.toHaveBeenCalled();

    // Theme toggle persists to localStorage and updates data-theme
    const themeBtn = document.body.querySelector("[data-qb-theme-toggle]") as HTMLButtonElement;
    act(() => {
      themeBtn.click();
    });
    expect(qbRoot.getAttribute("data-theme")).toBe("light");
    expect(localStorage.getItem(QUOTA_BOARD_THEME_STORAGE_KEY)).toBe("light");

    act(() => { vi.advanceTimersByTime(3_050); });
    expect(header.querySelector("[data-qb-exit]")).toBeTruthy();

    // Exit button calls onClose
    const exitBtn = document.body.querySelector("[data-qb-exit]") as HTMLButtonElement;
    act(() => {
      exitBtn.click();
    });
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("ignores stale non-board/historical accounts for Card 1 health and excludes down/empty Antigravity accounts from ready count", () => {
    const { accounts, meta } = makeSanitizedFixture();
    const withNoise: UsageAccount[] = [
      ...accounts,
      {
        id: "historical-codex",
        provider: "codex",
        name: "Codex Local",
        reading_source: "rollout",
        stale: true,
        sampled_at: new Date(NOW - 3600_000).toISOString(),
        windows: [{ label: "7d", window_minutes: 10080, used_percent: 50 }],
      },
      {
        id: "deepseek-stale",
        provider: "deepseek",
        name: "DeepSeek",
        stale: true,
        sampled_at: new Date(NOW - 3600_000).toISOString(),
        windows: [],
        balance: { amount: "5.00", currency: "USD" },
      },
    ];
    const snap = projectQuotaBoard(withNoise, meta, NOW);
    expect(snap.health).toBe("active");

    const emptyAgy: UsageAccount[] = [
      {
        id: "agy-empty",
        provider: "antigravity",
        name: "Antigravity Empty",
        sampled_at: new Date(NOW - 30_000).toISOString(),
        windows: [],
        board: { email_prefix: "agy-empty", seat_state: "down" },
      },
    ];
    expect(projectQuotaBoard(emptyAgy, { antigravity_status: "ok" }, NOW).pools.antigravity.ready).toBe(0);
  });

  it("pages overflow accounts in place without dropping any pool or changing the totals", async () => {
    const { accounts, meta } = makeSanitizedFixture();
    const large = [...accounts, ...accounts.map(a => ({ ...a, id: a.id + "-more" }))];
    await act(async () => root.render(<QuotaBoardOverlay onClose={vi.fn()} accounts={large} boardMeta={meta} now={NOW} />));
    for (const [provider, selector, max] of [["codex", "[data-codex-seat]", 3], ["claude", "[data-seat-id]", 6], ["antigravity", "[data-agy-card]", 3]] as const) {
      const card = document.querySelector('[data-qb-card="' + provider + '"]')!;
      const before = Array.from(card.querySelectorAll(selector));
      expect(before.length).toBeLessThanOrEqual(max);
      const next = card.querySelector<HTMLButtonElement>("[data-qb-next]")!;
      expect(next).toBeTruthy();
      act(() => next.click());
      const after = Array.from(card.querySelectorAll(selector));
      expect(after.length + before.length).toBe(large.filter(a => a.provider === provider).length);
      expect(after.every(node => !before.includes(node))).toBe(true);
    }
  });

  it("keeps stale markers and account counts local to each visible ring page", async () => {
    const { accounts, meta } = makeSanitizedFixture();
    const first = accounts.find(a => a.provider === "antigravity")!;
    const stale = { ...first, id: "old", stale: true };
    await act(async () => root.render(<QuotaBoardOverlay onClose={vi.fn()} accounts={[...accounts, stale]}
      boardMeta={{ ...meta, antigravity_status: "stale" }} now={NOW} />));
    const card = document.querySelector('[data-qb-card="antigravity"]')!;
    const tag = card.querySelector("[data-qb-agy-tag]")!;
    expect(tag.textContent).toBe("ULTRA × 3");
    act(() => card.querySelector<HTMLButtonElement>("[data-qb-next]")!.click());
    expect(tag.textContent).toBe("CACHE");
    expect(card.querySelectorAll(".agy-ring.is-stale")).toHaveLength(1);
  });

  it("does not lock 60s cooldown when manual refresh fails and shows error state", async () => {
    const { accounts, meta } = makeSanitizedFixture();
    vi.spyOn(usageRefresh, "refreshUsageWindows").mockRejectedValue(new Error("network down"));

    await act(async () => {
      root.render(<QuotaBoardOverlay onClose={() => {}} accounts={accounts} boardMeta={meta} now={NOW} initialTheme="dark" />);
    });

    const refreshBtn = document.body.querySelector("[data-qb-refresh]") as HTMLButtonElement;
    await act(async () => {
      refreshBtn.click();
      await Promise.resolve();
    });

    expect(refreshBtn.disabled).toBe(false);
    expect(refreshBtn.getAttribute("data-error")).toBe("true");
  });

  it("isolates Antigravity error degradation to Card 4 while keeping Codex and Claude intact", async () => {
    const { accounts, meta } = makeSanitizedFixture();
    const withoutAgy = accounts.filter((a) => a.provider !== "antigravity");
    const errMeta: UsageBoardMeta = {
      ...meta,
      antigravity_status: "error",
      antigravity_error: "upstream_error",
    };

    await act(async () => {
      root.render(<QuotaBoardOverlay onClose={() => {}} accounts={withoutAgy} boardMeta={errMeta} now={NOW} />);
    });

    expect(document.body.querySelector('[data-qb-card="antigravity"] [data-qb-agy-tag]')?.textContent).toBe("ERROR");
    expect(document.body.querySelector('[data-qb-card="antigravity"] [data-qb-agy-error]')?.getAttribute("data-error-code")).toBe("upstream_error");
    expect(document.body.querySelectorAll('[data-qb-card="codex"] [data-codex-seat]').length).toBe(2);
    expect(document.body.querySelectorAll('[data-qb-card="claude"] [data-seat-id]').length).toBe(6);
  });

  it("ignores expired weekly threshold_breached, ignores account-level 5h-only breach on weekly gate, and never falls back to use.active_on for Antigravity selectedOn", () => {
    const expiredIso = new Date(NOW - 60_000).toISOString();
    const accounts: UsageAccount[] = [
      {
        id: "claude-expired-breach",
        provider: "claude",
        name: "Claude Max",
        sampled_at: new Date(NOW - 120_000).toISOString(),
        windows: [
          {
            label: "7d",
            window_minutes: 10080,
            used_percent: 98,
            resets_at: expiredIso,
            board: { role: "weekly", pool_group: "account", remaining_pct: 2, threshold_breached: true },
          },
        ],
        board: {
          email_prefix: "exp-seat",
          seat_state: "active",
          quota_gate_enabled: true,
          quota_gate_threshold_pct: 90,
          threshold_breached: true,
        },
      },
      {
        id: "claude-5h-only-breach",
        provider: "claude",
        name: "Claude Max",
        sampled_at: new Date(NOW - 120_000).toISOString(),
        windows: [
          {
            label: "7d",
            window_minutes: 10080,
            used_percent: 20,
            resets_at: IN_5D,
            board: { role: "weekly", pool_group: "account", remaining_pct: 80, threshold_breached: false },
          },
          {
            label: "5h",
            window_minutes: 300,
            used_percent: 95,
            resets_at: IN_2H,
            board: { role: "five_hour", pool_group: "account", remaining_pct: 5, threshold_breached: true },
          },
        ],
        board: {
          email_prefix: "five-only",
          seat_state: "active",
          quota_gate_enabled: true,
          quota_gate_threshold_pct: 90,
          threshold_breached: true, // account-level aggregate (weekBreached || fiveBreached)
        },
      },
      {
        id: "agy-no-board-selected",
        provider: "antigravity",
        name: "Antigravity Ultra",
        plan: "ultra",
        sampled_at: new Date(NOW - 60_000).toISOString(),
        use: { state: "active", active_on: ["node-fallback-must-not-appear"] },
        windows: [
          { label: "5h", window_minutes: 300, model: "gemini", used_percent: 10, resets_at: IN_2H, board: { role: "five_hour", pool_group: "primary", remaining_pct: 90 } },
        ],
        board: { email_prefix: "agy-clean", plan_family: "ultra", selected_on: [] },
      },
    ];

    const snap = projectQuotaBoard(accounts, undefined, NOW);
    expect(snap.claude.seats.find((s) => s.id === "claude-expired-breach")?.gateBreached).toBe(false);
    expect(snap.claude.seats.find((s) => s.id === "claude-5h-only-breach")?.gateBreached).toBe(false);
    expect(snap.antigravity.accounts[0].selectedOn).toEqual([]);
  });

  it("enforces local 60s cooldown after manual refresh even when prior server cooldown already expired", async () => {
    const { accounts, meta } = makeSanitizedFixture();
    const expiredMeta: UsageBoardMeta = {
      ...meta,
      refresh_cooldown_until_unix: Math.floor((Date.now() - 120_000) / 1000),
    };
    vi.spyOn(usageRefresh, "refreshUsageWindows").mockImplementationOnce(async (receive) => {
      receive({ accounts, board_meta: { ...meta, refresh_cooldown_until_unix: Math.floor((Date.now() - 10_000) / 1000) } });
    });

    await act(async () => {
      root.render(<QuotaBoardOverlay onClose={() => {}} accounts={accounts} boardMeta={expiredMeta} now={Date.now()} initialTheme="dark" />);
    });

    const refreshBtn = document.body.querySelector("[data-qb-refresh]") as HTMLButtonElement;
    expect(refreshBtn.disabled).toBe(false);

    await act(async () => {
      refreshBtn.click();
      await Promise.resolve();
    });

    expect(refreshBtn.disabled).toBe(true);
    expect(refreshBtn.textContent).toMatch(/59|60|61/);
  });

  it("invokes onClose at most once when Escape and native fullscreenchange race before unmount", async () => {
    const { accounts, meta } = makeSanitizedFixture();
    const onClose = vi.fn();
    let fsEl: Element | null = document.documentElement;
    Object.defineProperty(document, "fullscreenElement", {
      configurable: true,
      get: () => fsEl,
    });

    try {
      await act(async () => {
        root.render(<QuotaBoardOverlay onClose={onClose} accounts={accounts} boardMeta={meta} now={NOW} initialTheme="dark" />);
      });

      await act(async () => {
        window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" }));
        fsEl = null;
        document.dispatchEvent(new Event("fullscreenchange"));
      });

      expect(onClose).toHaveBeenCalledTimes(1);
    } finally {
      Object.defineProperty(document, "fullscreenElement", {
        configurable: true,
        get: () => null,
      });
    }
  });
});

describe("QuotaBoard CSS & token guard invariants", () => {
  const stripCssComments = (css: string) => css.replace(/\/\*[\s\S]*?\*\//g, "");
  const boardCssRaw = readFileSync(resolve(process.cwd(), "src/views/quota-board/quota-board.css"), "utf8");
  const boardCss = stripCssComments(boardCssRaw);
  const overlayTsx = ["quota-board/QuotaBoardOverlay", "machines/QuotaDashboard"]
    .map(file => readFileSync(resolve(process.cwd(), "src/views/" + file + ".tsx"), "utf8")).join("\n");
  const stylesCss = stripCssComments(readFileSync(resolve(process.cwd(), "src/styles.css"), "utf8"));

  it("fixes the historical portrait --fable-h typo and sets --tube-h-fable: 5.75rem", () => {
    expect(boardCss).not.toContain("--fable-h:");
    expect(boardCss).toContain("--tube-h-fable: 5.75rem;");
  });

  it("uses [data-theme] exclusively and forbids @media (prefers-color-scheme)", () => {
    expect(boardCss).not.toMatch(/prefers-color-scheme/i);
    const qbStart = stylesCss.indexOf("[data-qb-root]");
    expect(qbStart).toBeGreaterThan(-1);
    expect(stylesCss.slice(qbStart)).not.toMatch(/prefers-color-scheme/i);
    expect(stylesCss.slice(qbStart)).toContain('[data-qb-root][data-theme="dark"]');
  });

  it("keeps frozen hard-ice tubes free of feTurbulence and CSS filter, using only --ice-facets and --ice-cap", () => {
    expect(boardCss).not.toMatch(/feTurbulence/i);
    expect(boardCss).toContain("--ice-facets:");
    expect(boardCss).toContain("--ice-cap:");
    const frozenSectionStart = boardCssRaw.indexOf("Static Hard-Ice Frozen Tubes");
    const frozenSectionEnd = boardCssRaw.indexOf("/* Week-exhausted state");
    expect(frozenSectionStart).toBeGreaterThan(-1);
    expect(frozenSectionEnd).toBeGreaterThan(frozenSectionStart);
    const frozenBlock = stripCssComments(boardCssRaw.slice(frozenSectionStart, frozenSectionEnd));
    expect(frozenBlock).not.toMatch(/(?<!backdrop-)filter\s*:/i);
    expect(frozenBlock).toContain("transition: none;");
    expect(frozenBlock).toContain("animation: none;");
    expect(frozenBlock).toContain("var(--ice-facets)");
    expect(frozenBlock).toContain("var(--ice-cap)");
  });

  it("contains zero raw #hex literals or hard-coded px font sizes in quota-board files", () => {
    const hexRe = /(?<![&\w-])#(?:[0-9a-fA-F]{3,4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})\b/;
    const pxFontRe = /font-size\s*:\s*\d+(?:\.\d+)?px/i;
    expect(boardCss).not.toMatch(hexRe);
    expect(overlayTsx).not.toMatch(hexRe);
    expect(boardCss).not.toMatch(pxFontRe);
  });
});
