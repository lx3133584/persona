// @vitest-environment jsdom
import { act } from "react";
import { createRoot } from "react-dom/client";
import { describe, expect, it } from "vitest";
import fixture from "../../../spec/fixtures/usage-windows/percent-scale.json";
import { initI18n } from "../i18n";
import { liveAccounts } from "../lib/usage-live";
import type { UsageAccount, UsagePercentScale } from "../lib/usage-windows";
import { UsagePanel } from "./UsagePopover";

// spec/fixtures/usage-windows/percent-scale.json, which iOS replays too (UsagePercentScaleTests): one hub answer drawn on
// the Remaining and the Used scale gives the same number, colour, bar and Paused on both.

type Drawn = { shown: string; fill: number; pace?: number; protect?: number };
type Case = { account: string; window: string; tone: "calm" | "caution" | "danger"; paused?: boolean; stale?: boolean } & Record<UsagePercentScale, Drawn>;

const NOW = Date.parse(fixture.now);
const accounts = liveAccounts(fixture.accounts as UsageAccount[], NOW); // as the page reads them: past `stale_at` they are stale
const TONE = { calm: "green", caution: "orange", danger: "red" } as const;
const left = (el: HTMLElement | null) => (el ? Number.parseFloat(el.style.left) : undefined);

describe("spec/fixtures/usage-windows/percent-scale.json", () => {
  for (const scale of ["remaining", "used"] as const) {
    it(`draws every window on the ${scale} scale`, async () => {
      await initI18n("en");
      const host = document.createElement("div");
      document.body.append(host);
      const root = createRoot(host);
      const withWindows = accounts.filter((a) => a.windows.length > 0);
      const seen = new Map<string, HTMLElement>();
      try {
        for (const account of withWindows) {
          await act(async () => root.render(
            <UsagePanel key={account.id} accounts={[account]} unconnected={[]} now={NOW} defaultViewMode="cards" defaultPercentScale={scale} onClose={() => {}} />,
          ));
          for (const row of host.querySelectorAll<HTMLElement>("[data-window-row]")) {
            seen.set(`${account.id} ${row.dataset.windowRow}`, row.cloneNode(true) as HTMLElement);
          }
        }
        expect([...seen.keys()].sort()).toEqual((fixture.cases as Case[]).map((c) => `${c.account} ${c.window}`).sort());
        for (const c of fixture.cases as Case[]) {
          const name = `${c.account} ${c.window}`;
          const row = seen.get(name)!;
          const want = c[scale];
          const number = row.querySelector<HTMLElement>("[data-usage-percent]")!;
          const bar = row.querySelector<HTMLElement>('[role="progressbar"]')!;
          const fill = bar.firstElementChild as HTMLElement;
          expect(number.textContent, name).toBe(want.shown);
          expect(number.className, name).toContain(c.stale ? "text-ink-2" : `text-${TONE[c.tone]}`);
          expect(row.querySelector("[data-usage-reset]")!.textContent!.includes("Paused"), name).toBe(c.paused ?? false);
          expect(fill.className, name).toContain(`bg-${TONE[c.tone]}`);
          expect(Number.parseFloat(fill.style.width), name).toBeCloseTo(want.fill, 6);
          const pace = left(row.querySelector("[data-pace-tick]"));
          if (want.pace === undefined) expect(pace, name).toBeUndefined();
          else expect(pace, name).toBeCloseTo(want.pace, 6);
          const protect = left(row.querySelector("[data-protect-line]"));
          if (want.protect === undefined) expect(protect, name).toBeUndefined();
          else expect(protect, name).toBeCloseTo(want.protect, 6);
        }
      } finally {
        await act(async () => root.unmount());
        host.remove();
      }
    });
  }

  it("writes a prepaid balance as money, never as a percentage", async () => {
    await initI18n("en");
    const host = document.createElement("div");
    const root = createRoot(host);
    try {
      await act(async () => root.render(
        <UsagePanel accounts={accounts.filter((a) => a.balance)} unconnected={[]} now={NOW} defaultViewMode="cards" onClose={() => {}} />,
      ));
      expect(host.textContent).toContain("12.34");
      expect(host.querySelector('[role="progressbar"]')).toBeNull();
      expect(host.querySelector("[data-usage-percent]")).toBeNull();
    } finally {
      await act(async () => root.unmount());
    }
  });
});
