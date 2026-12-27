// @vitest-environment jsdom
// Replays spec/fixtures/usage-windows/seats.json on the provider cards, which iOS (UsageSeatsFixtureTests) replays too: how
// an Antigravity account is used now, and what a quota board says of a seat and of the windows it does not have.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import fixture from "../../../spec/fixtures/usage-windows/seats.json";
import { initI18n } from "../i18n";
import type { UsageAccount } from "../lib/usage-windows";

vi.mock("../lib/usage-history", async (original) => ({
  ...(await original<typeof import("../lib/usage-history")>()),
  fetchUsageHours: () => Promise.reject(new Error("not needed")),
}));

import { UsagePanel } from "./UsagePopover";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

type Says = { use?: { state: string; text: string }; seat?: { state: string; text: string }; credits?: string; selected?: string; missing?: [string, string][] };
type Scene = { name: string; accounts: UsageAccount[]; says: Record<string, Says> };

let host: HTMLDivElement;
let root: Root;

beforeEach(async () => {
  vi.stubEnv("TZ", fixture.timezone);
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  await initI18n("zh-Hans");
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});
afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
  vi.unstubAllGlobals();
  vi.unstubAllEnvs();
});

/** What the card has of one account, in the fixture's words. */
function said(section: HTMLElement): Says {
  const one = (selector: string) => section.querySelector<HTMLElement>(selector);
  const use = one("[data-usage-account-use]");
  const seat = one("[data-usage-seat-state]");
  const credits = one("[data-usage-reset-credits]");
  const selected = one("[data-usage-selected-on]");
  const missing = [...section.querySelectorAll("[data-usage-five-unlimited], [data-usage-weekly-unreported], [data-usage-fable-missing]")]
    .map((row) => [...row.children].map((part) => part.textContent!) as [string, string]);
  return {
    ...(use && { use: { state: use.getAttribute("data-usage-account-use")!, text: use.textContent! } }),
    ...(seat && { seat: { state: seat.getAttribute("data-usage-seat-state")!, text: seat.textContent! } }),
    ...(credits && { credits: credits.textContent! }),
    ...(selected && { selected: selected.textContent! }),
    ...(missing.length && { missing }),
  };
}

it.each(fixture.scenes as unknown as Scene[])("$name", async ({ accounts, says }) => {
  await act(async () => root.render(
    <UsagePanel inPage onClose={() => {}} accounts={accounts} unconnected={[]} now={Date.parse(fixture.now)} defaultViewMode="cards" defaultPercentScale="remaining" />,
  ));
  expect(accounts.map((a) => a.id)).toEqual(Object.keys(says));
  for (const a of accounts) {
    const alone = accounts.filter((other) => other.provider === a.provider).length === 1;
    // A provider's only account has its badges in the card's own header.
    const section = alone ? host.querySelector<HTMLElement>(`[data-usage-provider="${a.provider}"]`) : host.querySelector<HTMLElement>(`section[aria-label="${a.name}"]`);
    expect(section, a.id).toBeTruthy();
    expect(said(section!), a.id).toEqual(says[a.id]);
  }
});
