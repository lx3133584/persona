// @vitest-environment jsdom
// Replays spec/fixtures/machine-status/cases.json on the Machines page, which the iPhone app (`MachineStatusFixtureTests`)
// replays too: what a computer's card says while an update restarts it, after one failed, when its launchers fail, when
// its memory runs full and when its values stopped coming, and which cards come first.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../spec/fixtures/machine-status/cases.json";
import type { LauncherHealthRecord } from "../lib/machine-alerts";
import type { Machine, MachineMetrics, Session } from "../lib/types";

vi.hoisted(() => {
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver;
  window.matchMedia ??= ((query: string) => ({ matches: false, media: query, onchange: null, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, dispatchEvent: () => false })) as typeof window.matchMedia;
});

interface Card {
  name: string;
  machine: Machine;
  metrics?: MachineMetrics;
  launchers?: LauncherHealthRecord[];
  needs_you?: number;
  manager_offline?: boolean;
  want: { awaits_you?: boolean; returning: boolean; reconnect: boolean; update_row: boolean; update_failed: boolean; chips: string[]; launchers_failing: number; concern: string | null; memory?: number };
}
const cases = fixture as unknown as { now: string; cards: Card[]; order: { hub: string[]; page: string[] } };

const fake = vi.hoisted(() => ({ machines: [] as Machine[], sessions: [] as Session[], gone: new Set<string>() }));
vi.mock("../lib/store", async (load) => {
  const real = await load<typeof import("../lib/store")>();
  const state = () => ({ ...real.getState(), loaded: true, machines: fake.machines, version: "v1", assistant: { machine_id: "hub", main: "main-chat", conversations: [] } });
  return { ...real, getState: state, refresh: () => Promise.resolve(), useStore: <T,>(select: (s: ReturnType<typeof real.getState>) => T) => select(state()) };
});
vi.mock("../lib/sessions", async (load) => {
  const real = await load<typeof import("../lib/sessions")>();
  return { ...real, useFullAgentSessions: () => ({ sessions: fake.sessions, loaded: true, error: "" }) };
});
vi.mock("../lib/managers", async (load) => {
  const real = await load<typeof import("../lib/managers")>();
  return { ...real, offlineManagerOf: (_: unknown, m: { id?: string }) => (m.id && fake.gone.has(m.id) ? { id: "work", name: "Work", online: false } : null) };
});

const { Machines } = await import("./Machines");
const { concernOf, launcherFailing, machineAlerts } = await import("../lib/machine-alerts");

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;

/** The page with these cards' computers, each under its card's name, in this order from the hub. */
async function show(cards: Card[]): Promise<void> {
  const id = (c: Card) => `m${cards.indexOf(c)}`;
  fake.machines = cards.map((c) => ({ ...c.machine, id: id(c), name: c.name }));
  fake.gone = new Set(cards.filter((c) => c.manager_offline).map(id));
  fake.sessions = cards.flatMap((c) => Array.from({ length: c.needs_you ?? 0 }, (_, i) => ({ machine_id: id(c), session_id: `${id(c)}-${i}`, title: "Draft the page", cwd: "/code", status: "idle", state: "needs_you" }) as Session));
  const metrics = cards.flatMap((c) => (c.metrics ? [{ ...c.metrics, machine_id: id(c) }] : []));
  const records = cards.flatMap((c) => (c.launchers ?? []).map((r) => ({ ...r, machine: r.machine === c.machine.id ? id(c) : `${r.machine}-${id(c)}` })));
  vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL) => {
    const path = new URL(String(input), "http://x").pathname;
    const body = path === "/api/v1/metrics" ? { machines: metrics } : path === "/api/v1/launchers/health" ? { records } : null;
    return Promise.resolve(new Response(JSON.stringify(body ?? { error: "not found", code: "not_found" }), { status: body ? 200 : 404, headers: { "Content-Type": "application/json" } }));
  }));
  await act(async () => root.render(<Machines onToggleSidebar={() => {}} />));
  await act(async () => { await vi.dynamicImportSettled(); });
  for (let i = 0; i < 8; i++) await act(async () => { await new Promise((r) => setTimeout(r, 0)); });
}
const shown = () => [...host.querySelectorAll<HTMLElement>("[data-machine-card]")];
const cardOf = (name: string) => shown().find((s) => s.querySelector("h2")?.textContent === name)!;
const button = (el: HTMLElement, label: string) => [...el.querySelectorAll("button")].some((b) => b.textContent === label);

beforeEach(() => {
  localStorage.clear();
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "Date"], now: new Date(cases.now) });
  history.replaceState(null, "", "/machines");
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});
afterEach(() => {
  act(() => root.unmount());
  host.remove();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("a computer's card, as the shared cases have it", () => {
  it("says each state in its own words, with its chips and its update", async () => {
    expect(cases.cards.length).toBeGreaterThan(30);
    await show(cases.cards);
    for (const { name, machine, want } of cases.cards) {
      const el = cardOf(name);
      expect(el, name).toBeTruthy();
      const state = el.querySelector("h2")!.parentElement!.textContent;
      expect({ awaits_you: state.includes("等你确认"), online: state.includes("在线") }, name)
        .toEqual({ awaits_you: !!want.awaits_you, online: machine.online && !want.awaits_you });
      expect({
        returning: el.textContent!.includes("等待这台电脑重新连接"),
        reconnect: button(el, "重新连接"),
        update_row: !!el.querySelector('[data-testid="deploy-details"]'),
        chips: [...el.querySelectorAll("[data-alert]")].map((b) => b.getAttribute("data-alert")).filter((k) => k !== "offline"),
      }, name).toEqual({ returning: want.returning, reconnect: want.reconnect, update_row: want.update_row, chips: want.chips });
      if (want.update_failed) expect(el.textContent, name).toContain("上次部署失败");
      if (want.memory) expect(el.querySelector("[data-alert=memory]")!.textContent, name).toBe(`内存占用 · ${want.memory}%`);
      if (want.launchers_failing > 1 && want.chips.includes("launcher")) expect(el.querySelector("[data-alert=launcher]")!.textContent, name).toBe(`启动器异常 · ${want.launchers_failing}`);
    }
  });

  it("counts the launchers that fail now, and ranks what is wrong", () => {
    for (const { name, machine, metrics, launchers = [], needs_you = 0, manager_offline, want } of cases.cards) {
      const failing = launchers.filter((r) => r.machine === machine.id && launcherFailing(r)).length;
      const alerts = machineAlerts({ machine, metrics, launchers: failing, managerOffline: manager_offline });
      expect({ failing, failed: alerts.some((a) => a.kind === "deploy_failed"), concern: concernOf(machine, alerts, needs_you) }, name)
        .toEqual({ failing: want.launchers_failing, failed: want.update_failed, concern: want.concern });
    }
  });

  it("puts what needs a look first, then keeps the hub's order", async () => {
    await show(cases.order.hub.map((n) => cases.cards.find((c) => c.name === n)!));
    expect(shown().map((s) => s.querySelector("h2")?.textContent)).toEqual(cases.order.page);
  });
});
