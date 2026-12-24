// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../spec/fixtures/usage-windows/accounts.json";
import { initI18n } from "../i18n";
import { quotaDisplayAccounts, windowRemainingPct } from "../lib/usage-board-view";
import { liveAccounts } from "../lib/usage-live";
import { groupByProvider, remainingText } from "../lib/usage-popover";
import { protectReserve, remainingTone, resetLabel, sidebarUsageNeedsAttention, tightestRemaining, topAccounts, type UsageAccount } from "../lib/usage-windows";
import { ResourcesSummary } from "./machines/ResourcesSummary";
import { Tokens } from "./overview/MorningSystem";
import { UsageBars } from "./UsageBars";

// spec/fixtures/usage-windows/accounts.json, which the hub (devices.TestUsageAccountsFixture) and iOS
// (UsageAccountsFixtureTests) replay too: which accounts each place lists, in what order, and which window it reads.

type Tightest = { window: number; left: string; tone?: "calm" | "caution" | "danger"; paused?: boolean; resets_at: string };
type Scene = {
  name: string;
  accounts: UsageAccount[];
  tightest: Record<string, Tightest | null>;
  sidebar: { account: string; left?: string; balance?: string; text?: string }[];
  resources: string[];
  overview: { account: string; left: string; resets_at: string };
  cards: { provider: string; accounts: string[]; historical: string[] }[];
  shown?: Record<string, Record<string, string>>;
};

const hub = vi.hoisted(() => ({ accounts: [] as unknown[] }));
vi.mock("../lib/usage-windows", async (original) => ({
  ...(await original<typeof import("../lib/usage-windows")>()),
  useUsageWindows: () => hub.accounts,
  useUsageWindowsReady: () => true,
}));
vi.mock("../lib/api", async (original) => ({ ...(await original<typeof import("../lib/api")>()), api: vi.fn(() => new Promise(() => {})) }));

const NOW = Date.parse(fixture.now);
const QUOTA_ACCOUNTS = 4;
const TONE = { calm: "green", caution: "orange", danger: "red" } as const;
const pct = (n: number) => `${Math.round(n)}%`;
/** The accounts as a hub that picks the window answers them; `false`, as an older one does. */
const answered = (scene: Scene, marked: boolean): UsageAccount[] =>
  !marked ? scene.accounts : scene.accounts.map((a) => ({ ...a, windows: a.windows.map((w, i) => (scene.tightest[a.id]?.window === i ? { ...w, tightest: true } : w)) }));

let host: HTMLDivElement;
let root: Root;

beforeEach(async () => {
  vi.useFakeTimers({ toFake: ["Date"], now: NOW });
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  vi.stubGlobal("matchMedia", (media: string) => ({ matches: false, media, addEventListener() {}, removeEventListener() {} }));
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  await initI18n("zh-Hans");
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
  hub.accounts = [];
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("spec/fixtures/usage-windows/accounts.json", () => {
  for (const scene of fixture.scenes as unknown as Scene[]) {
    describe(scene.name, () => {
      it.each([["picked by the hub", true], ["picked here, for an older hub", false]])("reads one window of each account, %s", (_, marked) => {
        const live = liveAccounts(answered(scene, marked), NOW);
        for (const [id, want] of Object.entries(scene.tightest)) {
          const account = live.find((a) => a.id === id);
          const got = account && tightestRemaining(account);
          if (!want) {
            expect(got?.window, id).toBeUndefined();
            continue;
          }
          expect(got?.window, id).toMatchObject(scene.accounts.find((a) => a.id === id)!.windows[want.window]);
          expect(got?.window?.resets_at, id).toBe(want.resets_at);
          expect(pct(got!.remaining), id).toBe(want.left);
          expect(got!.paused, id).toBe(want.paused ?? false);
          if (want.tone) expect(remainingTone(got!.remaining, got!.reserve), id).toBe(TONE[want.tone]);
        }
      });

      it("lists and orders the accounts on every surface", async () => {
        const accounts = answered(scene, true);
        const display = quotaDisplayAccounts(accounts, NOW);
        expect(groupByProvider(display).map((g) => ({ provider: g.provider, accounts: g.accounts.map((a) => a.id), historical: g.historicalReadings.map((a) => a.id) }))).toEqual(scene.cards);
        for (const [id, windows] of Object.entries(scene.shown ?? {})) {
          expect(Object.fromEntries(display.find((a) => a.id === id)!.windows.map((w) => [w.label, pct(windowRemainingPct(w))])), id).toEqual(windows);
        }
        hub.accounts = accounts;
        await act(async () => root.render(<ResourcesSummary machines={[]} metrics={[]} onSection={() => {}} onMachine={() => {}} />));
        const drawn = [...host.querySelectorAll("[data-rs-account]")].map((el) => el.getAttribute("data-rs-account"));
        // the card stops at a few accounts and keeps a provider's together, where its first one stands
        const first = scene.resources.slice(0, QUOTA_ACCOUNTS).map((id) => scene.accounts.find((a) => a.id === id)!);
        const providers = [...new Set(first.map((a) => a.provider))];
        expect(drawn).toEqual(providers.flatMap((p) => first.filter((a) => a.provider === p).map((a) => a.id)));
      });

      it("says the reset of the window the percentage is of on Overview", async () => {
        hub.accounts = answered(scene, true);
        await act(async () => root.render(<Tokens />));
        const row = host.querySelector("section")!.querySelector(".mt-2\\.5")!;
        const account = scene.accounts.find((a) => a.id === scene.overview.account)!;
        const time = new Intl.DateTimeFormat("zh-Hans", { weekday: "short", hour: "2-digit", minute: "2-digit" }).format(new Date(scene.overview.resets_at));
        expect(row.textContent).toBe(`${account.name}剩 ${scene.overview.left}${time} 重置`);
        expect(topAccounts(liveAccounts(hub.accounts as UsageAccount[], NOW), 1)[0].id).toBe(scene.overview.account);
      });

      it("fills the sidebar with what needs a look", async () => {
        await act(async () => root.render(<UsageBars accounts={answered(scene, true)} attentionOnly now={NOW} />));
        const drawn = host.textContent ?? "";
        for (const row of scene.sidebar) {
          const account = scene.accounts.find((a) => a.id === row.account)!;
          expect(drawn, row.account).toContain(row.text === "historical" ? "Codex 上次的本地读数" : row.text ?? row.left ?? row.balance!.split(" ")[1]);
          expect(host.innerHTML, row.account).toContain(account.name);
        }
        if (!scene.sidebar.length) expect(host.querySelector('[role="progressbar"]')).toBeNull();
        expect(sidebarUsageNeedsAttention(answered(scene, true), [], NOW)).toBe(scene.sidebar.length > 0);
      });
    });
  }

  it("words the time to a reset without empty units", () => {
    for (const c of fixture.resets) {
      const now = Date.parse(c.now);
      const ms = Date.parse(c.at) - now;
      expect(resetLabel(new Date(c.at).toISOString(), now), c.at).toBe(c["zh-Hans"]);
      const units = remainingText(ms, false).match(/\d+(?:\.\d+)?/g)?.map(Number) ?? [];
      expect(units, c.at).toEqual(c.timeline);
    }
  });

  it("keeps a protection line in the pause it causes", () => {
    const paused = (fixture.scenes as unknown as Scene[]).flatMap((s) => s.accounts).find((a) => a.id === "paused")!;
    expect(protectReserve(paused.windows[0].protect_percent)).toBe(40);
  });
});
