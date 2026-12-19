// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { t } from "../../i18n";
import { parse, routePath } from "../../lib/router";
import type { UsageAccount, UsageBoardMeta } from "../../lib/usage-windows";

const storeMock = vi.hoisted(() => ({
  accounts: [] as UsageAccount[],
  boardMeta: undefined as UsageBoardMeta | undefined,
}));

vi.mock("../../lib/usage-history", async (orig) => ({
  ...(await orig<typeof import("../../lib/usage-history")>()),
  fetchUsageHours: () => Promise.reject(new Error("not needed")),
}));

vi.mock("../../lib/usage-windows", async (orig) => ({
  ...(await orig<typeof import("../../lib/usage-windows")>()),
  useUsageWindows: () => storeMock.accounts,
  useUsageBoardMeta: () => storeMock.boardMeta,
}));

import { UsagePanel } from "../UsagePopover";
import { ResourcesSummary } from "../machines/ResourcesSummary";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const NOW = Date.parse("2026-12-19T12:00:00Z");
const IN_4H = new Date(NOW + 4 * 3600_000).toISOString();
const IN_4D = new Date(NOW + 4 * 86400_000).toISOString();

function boardAccounts(): UsageAccount[] {
  return [
    {
      id: "codex-1",
      provider: "codex",
      name: "Codex Pro",
      plan: "pro",
      account_label: "acct-pro",
      sampled_at: new Date(NOW - 60_000).toISOString(),
      windows: [
        {
          label: "7d",
          window_minutes: 10080,
          used_percent: 24.4,
          resets_at: IN_4D,
          board: { role: "weekly", pool_group: "account", remaining_pct: 76 },
        },
      ],
      board: {
        email_prefix: "acct-pro",
        plan_family: "pro",
        seat_state: "active",
        five_hour_policy: "unlimited",
        reset_credits: 8,
      },
    },
    {
      id: "claude-none",
      provider: "claude",
      name: "Claude Pro",
      account_label: "acct-cl-1",
      sampled_at: new Date(NOW - 60_000).toISOString(),
      windows: [
        {
          label: "7d",
          window_minutes: 10080,
          used_percent: 60,
          resets_at: IN_4D,
          board: { role: "weekly", pool_group: "account", remaining_pct: 40 },
        },
      ],
      board: {
        email_prefix: "acct-cl-1",
        plan_family: "pro",
        seat_state: "cooling",
        five_hour_policy: "metered",
        fable_missing_reason: "none",
      },
    },
    {
      id: "claude-unreported",
      provider: "claude",
      name: "Claude Relay",
      account_label: "acct-cl-2",
      sampled_at: new Date(NOW - 60_000).toISOString(),
      windows: [
        {
          label: "7d",
          window_minutes: 10080,
          used_percent: 100,
          resets_at: IN_4D,
          board: { role: "weekly", pool_group: "account", remaining_pct: 0 },
        },
      ],
      board: {
        email_prefix: "acct-cl-2",
        plan_family: "max",
        seat_state: "week_exhausted",
        five_hour_policy: "metered",
        fable_missing_reason: "unreported",
      },
    },
    {
      id: "claude-5h-down",
      provider: "claude",
      name: "Claude Team",
      account_label: "acct-cl-3",
      sampled_at: new Date(NOW - 60_000).toISOString(),
      windows: [
        {
          label: "5h",
          window_minutes: 300,
          used_percent: 100,
          resets_at: IN_4H,
          board: { role: "five_hour", pool_group: "account", remaining_pct: 0 },
        },
      ],
      board: {
        email_prefix: "acct-cl-3",
        plan_family: "team",
        seat_state: "five_exhausted",
        five_hour_policy: "metered",
      },
    },
    {
      id: "claude-down",
      provider: "claude",
      name: "Claude Broken",
      account_label: "acct-cl-4",
      sampled_at: new Date(NOW - 60_000).toISOString(),
      windows: [],
      board: {
        email_prefix: "acct-cl-4",
        plan_family: "max",
        seat_state: "down",
        five_hour_policy: "metered",
        weekly_missing_reason: "unreported",
      },
    },
    {
      id: "agy-1",
      provider: "antigravity",
      name: "Antigravity Ultra",
      plan: "ultra",
      account_label: "acct-agy",
      sampled_at: new Date(NOW - 60_000).toISOString(),
      windows: [
        {
          label: "5h",
          window_minutes: 300,
          model: "gemini",
          // 0.4% used -> 99.6% raw, but board floored remaining_pct MUST display 99% (not 100%)
          used_percent: 0.4,
          resets_at: IN_4H,
          board: { role: "five_hour", pool_group: "primary", remaining_pct: 99, remaining_fraction: 0.996 },
        },
      ],
      board: {
        email_prefix: "acct-agy",
        plan_family: "ultra",
        selected_on: ["node-a", "node-b"],
        is_stale: true,
      },
    },
  ];
}

let host: HTMLDivElement;
let root: Root;

beforeEach(() => {
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver;
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
  storeMock.accounts = [];
  storeMock.boardMeta = undefined;
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  vi.restoreAllMocks();
});

describe("Router ?preview=quotas two-way sync", () => {
  it("parses and serializes /machines?preview=quotas cleanly", () => {
    expect(parse("/machines", "?preview=quotas")).toEqual({ name: "machines", preview: "quotas" });
    expect(routePath({ name: "machines", preview: "quotas" })).toBe("/machines?preview=quotas");
    expect(parse("/machines", "")).toEqual({ name: "machines" });
    expect(parse("/machines", "?preview=unknown")).toEqual({ name: "machines" });
    expect(routePath({ name: "machines" })).toBe("/machines");
  });
});

describe("Regular resource views align with Stage 1 board metadata", () => {
  it("renders exact remaining_pct, 5h unlimited, reset credits, Fable none vs unreported, all 5 seat states, and Antigravity selected_on/degradation in UsagePanel", async () => {
    const accounts = boardAccounts();
    storeMock.accounts = accounts;
    storeMock.boardMeta = { antigravity_status: "stale" };

    await act(async () => {
      root.render(
        <UsagePanel inPage onClose={() => {}} accounts={accounts} unconnected={[]} now={NOW} defaultViewMode="cards" defaultPercentScale="remaining" />,
      );
    });

    // Exact floored remaining_pct on Antigravity (99%, not rounded 100%)
    const agyCard = host.querySelector('[data-usage-provider="antigravity"]')!;
    expect(agyCard.textContent).toContain("99%");
    expect(agyCard.querySelector("[data-usage-selected-on]")?.textContent).toContain("node-a · node-b");
    expect(agyCard.querySelector('[data-usage-agy-degraded="stale"]')).not.toBeNull();
    // Degradation stays strictly inside Antigravity card
    expect(host.querySelector('[data-usage-provider="codex"] [data-usage-agy-degraded]')).toBeNull();

    // Codex 5h unlimited + reset credits
    const codexCard = host.querySelector('[data-usage-provider="codex"]')!;
    expect(codexCard.querySelector("[data-usage-five-unlimited]")?.textContent).toContain(t("usage.five_hour_unlimited"));
    expect(codexCard.querySelector('[data-usage-reset-credits="8"]')?.textContent).toContain("8");

    // Claude Fable none vs unreported + all 5 seat states across the panel
    const claudeCard = host.querySelector('[data-usage-provider="claude"]')!;
    expect(claudeCard.querySelector('[data-usage-fable-missing="none"]')?.textContent).toContain(t("usage.fable_not_included"));
    expect(claudeCard.querySelector('[data-usage-fable-missing="unreported"]')?.textContent).toContain(t("usage.fable_unreported"));
    expect(host.querySelector('[data-usage-seat-state="active"]')).not.toBeNull();
    expect(host.querySelector('[data-usage-seat-state="cooling"]')).not.toBeNull();
    expect(host.querySelector('[data-usage-seat-state="five_exhausted"]')).not.toBeNull();
    expect(host.querySelector('[data-usage-seat-state="week_exhausted"]')).not.toBeNull();
    expect(host.querySelector('[data-usage-seat-state="down"]')).not.toBeNull();
  });

  it("keeps 0-window board accounts via liveAccounts, renders standalone Antigravity error notice in Cards/Table/ResourcesSummary, and leaves plain accounts untouched", async () => {
    const accountsNoAgy = boardAccounts().filter((a) => a.provider !== "antigravity");
    // Uncontrolled store path goes through liveAccounts() — 0-window claude-down MUST survive!
    storeMock.accounts = accountsNoAgy;
    storeMock.boardMeta = { antigravity_status: "error", antigravity_error: "upstream_error" };

    // 1. ResourcesSummary renders standalone Antigravity error badge even with 0 Antigravity accounts
    await act(async () => {
      root.render(<ResourcesSummary machines={[]} metrics={[]} onSection={() => {}} onMachine={() => {}} />);
    });
    expect(host.querySelector("[data-rs-five-unlimited]")?.textContent).toContain(t("usage.five_hour_unlimited"));
    expect(host.querySelector('[data-rs-reset-credits="8"]')).not.toBeNull();
    expect(host.querySelector('[data-rs-seat-state="active"]')).not.toBeNull();
    expect(host.querySelector('[data-rs-agy-degraded="error"]')).not.toBeNull();

    // 2. UsagePanel Cards view renders 0-window down seat + standalone Antigravity error card
    await act(async () => {
      root.render(<UsagePanel key="cards" inPage onClose={() => {}} unconnected={[]} now={NOW} defaultViewMode="cards" />);
    });
    expect(host.querySelector('[data-usage-seat-state="down"]')).not.toBeNull();
    expect(host.querySelector('[data-usage-weekly-unreported]')).not.toBeNull();
    expect(host.querySelector('[data-usage-provider="antigravity"] [data-usage-agy-degraded="error"]')).not.toBeNull();

    // 3. UsagePanel Table view renders Antigravity degraded banner, 5h unlimited (even without 5h column), and 0-window weekly unreported
    const unlimitedOnly = accountsNoAgy.filter((a) => a.id === "codex-1" || a.id === "claude-down");
    storeMock.accounts = unlimitedOnly;
    await act(async () => {
      root.render(<UsagePanel key="table" inPage onClose={() => {}} unconnected={[]} now={NOW} defaultViewMode="table" />);
    });
    expect(host.querySelector('[data-usage-table] [data-usage-agy-degraded="error"]')).not.toBeNull();
    expect(host.querySelector('[data-usage-table] [data-usage-five-unlimited]')?.textContent).toContain(t("usage.five_hour_unlimited"));
    expect(host.querySelector('[data-usage-table] [data-usage-weekly-unreported]')).not.toBeNull();

    // 4. Plain local accounts (including plain Antigravity with use.active_on but NO board) render zero spurious board markers
    storeMock.accounts = [
      {
        id: "local-codex",
        provider: "codex",
        name: "Codex Local",
        sampled_at: new Date(NOW - 30_000).toISOString(),
        windows: [{ label: "5h", window_minutes: 300, used_percent: 30, resets_at: IN_4H }],
      },
      {
        id: "local-agy",
        provider: "antigravity",
        name: "Antigravity Local",
        sampled_at: new Date(NOW - 30_000).toISOString(),
        use: { state: "active", active_on: ["node-local"] },
        windows: [{ label: "5h", window_minutes: 300, used_percent: 20, resets_at: IN_4H }],
      },
    ];
    storeMock.boardMeta = undefined;
    await act(async () => {
      root.render(<ResourcesSummary machines={[]} metrics={[]} onSection={() => {}} onMachine={() => {}} />);
    });

    expect(host.querySelector("[data-rs-seat-state]")).toBeNull();
    expect(host.querySelector("[data-rs-five-unlimited]")).toBeNull();
    expect(host.querySelector("[data-rs-fable-missing]")).toBeNull();
    expect(host.querySelector("[data-rs-reset-credits]")).toBeNull();
    expect(host.querySelector("[data-rs-selected-on]")).toBeNull();
    expect(host.querySelector("[data-rs-agy-degraded]")).toBeNull();

    // 5. Antigravity-only error with 0 accounts still renders QuotaCard in ResourcesSummary
    storeMock.accounts = [];
    storeMock.boardMeta = { antigravity_status: "error", antigravity_error: "upstream_error" };
    await act(async () => {
      root.render(<ResourcesSummary machines={[]} metrics={[]} onSection={() => {}} onMachine={() => {}} />);
    });
    expect(host.querySelector("[data-resources-summary]")?.hasAttribute("data-quotas")).toBe(true);
    expect(host.querySelector('[data-rs-provider="antigravity"] [data-rs-agy-degraded="error"]')).not.toBeNull();

    // 6. Table view with only historical readings (0 live rows) + Antigravity error still renders AntigravityDegradedCard
    storeMock.accounts = [
      {
        id: "hist-codex",
        provider: "codex",
        name: "Codex Historic",
        reading_source: "rollout",
        sampled_at: new Date(NOW - 3_600_000).toISOString(),
        stale: true,
        windows: [{ label: "5h", window_minutes: 300, used_percent: 40, resets_at: new Date(NOW + 3_600_000).toISOString() }],
      },
    ];
    storeMock.boardMeta = { antigravity_status: "error", antigravity_error: "upstream_error" };
    await act(async () => {
      root.render(<UsagePanel key="table-hist-only" inPage onClose={() => {}} unconnected={[]} now={NOW} defaultViewMode="table" />);
    });
    expect(host.querySelector('[data-usage-panel]')?.getAttribute("data-view")).toBe("table");
    expect(host.querySelector('[data-usage-agy-degraded="error"]')).not.toBeNull();
  });
});
