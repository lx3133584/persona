// @vitest-environment jsdom
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../spec/fixtures/usage-windows/launchers.json";
import { initI18n } from "../i18n";
import { panelSections, rowBlock } from "../lib/model-panel";
import { newAgentPanel } from "../lib/new-agent-panel";
import { localSubscriptionQuota } from "../lib/panel-quotas";
import { modelQuotaReason, type LauncherQuota as Report, type LauncherQuotaAnswer, type QuotaWindow, type ShownQuotaWindow, weeklyQuota } from "../lib/quota";
import type { LauncherModels } from "../lib/launcher-models";
import type { UsageAccount } from "../lib/usage-windows";
import { LauncherQuota } from "./settings/LauncherQuota";

// spec/fixtures/usage-windows/launchers.json, which the hub (quota.TestShownFixture, devices.TestLauncherSubscriptionFixture)
// and iOS (LauncherQuotaFixtureTests) replay too: the week beside a launcher, the window Settings shows, why a model
// cannot be picked, and which IDs typed for a new agent can be started.

type Shown = { label: string; remaining_percent: number; level: "calm" | "caution" | "danger" } | null;
const TONE = { calm: "accent", caution: "orange", danger: "red" } as const;
const summary = (answer: LauncherQuotaAnswer | undefined): Shown => {
  const w = weeklyQuota(answer);
  return w ? { label: w.window.label, remaining_percent: w.remaining, level: (Object.keys(TONE) as (keyof typeof TONE)[]).find((k) => TONE[k] === w.tone)! } : null;
};

beforeEach(async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.useFakeTimers({ toFake: ["Date"], now: Date.parse(fixture.now) });
  await initI18n("zh-Hans");
});
afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("spec/fixtures/usage-windows/launchers.json", () => {
  for (const c of fixture.reports as unknown as { name: string; report: Report & { checked_at: string }; weekly: Shown; tightest: Shown; "zh-Hans": string }[]) {
    const windows: QuotaWindow[] = [...(c.report.budget ?? []), ...(c.report.pools ?? []).flatMap((p) => [...(p.windows ?? []), ...(p.models ?? []).flatMap((m) => m.windows)])];
    /** The hub's pick, with the window's own amounts as its answer carries them. */
    const told = (want: Shown): ShownQuotaWindow | undefined =>
      want ? { ...windows.find((w) => w.label === want.label && (want.remaining_percent > 0 || w.exhausted))!, ...want } : undefined;

    it(`${c.name}: the week beside the launcher`, () => {
      expect(summary({ quota: c.report })).toEqual(c.weekly); // an older hub leaves the pick to the page
      expect(summary({ quota: c.report, weekly: told(c.weekly) })).toEqual(c.weekly);
    });

    it(`${c.name}: Settings shows the window closest to its end`, async () => {
      const answer: LauncherQuotaAnswer = { checked_at: c.report.checked_at, quota: c.report, weekly: told(c.weekly), tightest: told(c.tightest) };
      vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify(answer), { status: 200, headers: { "Content-Type": "application/json" } })));
      const host = document.createElement("div");
      document.body.append(host);
      const root = createRoot(host);
      try {
        await act(async () => root.render(<LauncherQuota name="example" />));
        await act(async () => void (await new Promise((resolve) => setTimeout(resolve, 20))));
        const line = host.querySelector<HTMLElement>('[data-testid="launcher-quota-tightest"]');
        const want = c.tightest!;
        expect(line?.textContent).toBe(`${want.label} · ${c["zh-Hans"]}`);
        expect(line!.className).toContain({ calm: "text-ink-2", caution: "text-orange", danger: "text-red" }[want.level]);
      } finally {
        await act(async () => root.unmount());
        host.remove();
      }
    });
  }

  it.each(fixture.subscriptions as { launcher: string; provider: string; weekly: Shown }[])("$launcher runs on this computer's subscription", ({ launcher, provider, weekly }) => {
    const local = localSubscriptionQuota(fixture.accounts as unknown as UsageAccount[], provider, fixture.machine.name, { machineId: fixture.machine.id, launcherName: launcher });
    expect(summary(local)).toEqual(weekly);
  });

  it("says why a model cannot be picked", () => {
    vi.setSystemTime(Date.parse(fixture.models.now));
    const list = fixture.models.list as unknown as LauncherModels;
    const reasons = fixture.models["zh-Hans"] as Record<string, string>;
    for (const m of list.models) {
      expect(modelQuotaReason(list, m.resolved || m.id) ?? modelQuotaReason(list, m.id), m.id).toBe(reasons[m.id]);
    }
  });

  it.each(Object.entries(fixture.models.typed))("%s typed for a new agent can be started: %s", (query, starts) => {
    const list = { agent: "claude", ...fixture.models.list } as unknown as LauncherModels;
    const { providers, state } = newAgentPanel({
      launchers: [{ name: "claude" }], listOf: () => ({ list }), choice: { launcher: "", model: "", effort: "" }, configured: null, runs: "claude", tiers: [],
    });
    const rows = panelSections({ providers, state, view: { kind: "all" }, query, favorites: [], recent: [], overrides: {} }).flatMap((s) => s.rows);
    expect(rows.length).toBeGreaterThan(0);
    expect(rows.some((r) => !rowBlock(r.provider, state, r.current, r.model))).toBe(starts);
  });
});
