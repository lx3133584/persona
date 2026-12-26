// @vitest-environment jsdom
// Machine detail, Monitoring, on a computer that is connected while its node stopped sending values: the last ones are
// not shown as what it does now, the history stays, and the page says why there is nothing current. One that sends them
// shows them as before.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { DetailMetrics } from "../../lib/machine-detail";
import type { Machine } from "../../lib/types";

vi.hoisted(() => {
  const g = globalThis as Record<string, unknown>;
  g.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
  const kept = new Map<string, string>();
  g.localStorage = { getItem: (k: string) => kept.get(k) ?? null, setItem: (k: string, v: string) => void kept.set(k, v), removeItem: (k: string) => void kept.delete(k) };
});

const fake = vi.hoisted(() => ({ machines: [] as Machine[] }));
vi.mock("../../lib/store", async (importOriginal) => {
  const real = await importOriginal<typeof import("../../lib/store")>();
  return { ...real, useStore: <T,>(select: (s: ReturnType<typeof real.getState>) => T) => select({ ...real.getState(), loaded: true, machines: fake.machines }) };
});

const { MachineDetail } = await import("./MachineDetail");

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const STOPPED = "这台电脑在线，但目前没有上报监控数据。";
let answer: { online: boolean; points: number };
let reads = 0;

/** The hub's answer: 95 % CPU last sent 20 minutes ago when the node stopped, just now otherwise. */
function metrics(): DetailMetrics {
  const last = Date.now() / 1000 - (answer.online ? 0 : 1200);
  return {
    machine_id: "box",
    online: answer.online,
    system: { cores: 4, memory: 8e9 },
    latest: { t: last, cpu: 95, cores: [91, 92, 93, 94], load: 1.2, mem_used: 7.6e9, mem_total: 8e9, net_rx: 1e5, net_tx: 2e4, disk_used: 1e11, disk_total: 5e11 },
    points: Array.from({ length: answer.points }, (_, i) => ({ t: last - (answer.points - i) * 10, cpu: 60, mem: 4e9, rx: 1e5, tx: 2e4, load: 1 })),
  };
}

let host: HTMLDivElement;
let root: Root;
const show = async (online = true) => {
  fake.machines = [{ id: "box", name: "Box", online } as Machine];
  await act(async () => root.render(<MachineDetail mid="box" subview="monitoring" onToggleSidebar={() => {}} />));
  await act(async () => { await vi.dynamicImportSettled(); });
  for (let i = 0; i < 6; i++) await act(async () => { await new Promise((r) => setTimeout(r, 0)); });
};
const text = () => host.textContent!;

beforeEach(() => {
  reads = 0;
  history.replaceState(null, "", "/machines/box/monitoring");
  vi.stubGlobal("ResizeObserver", class { constructor(private cb: ResizeObserverCallback) {} observe() { this.cb([{ contentRect: { width: 480 } }] as unknown as ResizeObserverEntry[], this as unknown as ResizeObserver); } unobserve() {} disconnect() {} });
  vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL) => {
    const found = new URL(String(input), "http://x").pathname === "/api/v1/machines/box/metrics";
    if (found) reads++;
    return Promise.resolve(new Response(JSON.stringify(found ? { metrics: metrics() } : { error: "not found" }), { status: found ? 200 : 404, headers: { "Content-Type": "application/json" } }));
  }));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});
afterEach(() => {
  act(() => root.unmount());
  host.remove();
  vi.unstubAllGlobals();
});

describe("Monitoring on a computer whose values stopped", () => {
  it("shows no old value as the current one, keeps the history and says so", async () => {
    answer = { online: false, points: 300 };
    await show();
    expect(text()).not.toContain("95%");
    expect(text()).not.toContain("94%");
    expect(host.querySelectorAll("svg path, svg polyline").length).toBeGreaterThan(3);
    expect([...host.querySelectorAll("[role=status]")].map((e) => e.textContent)).toContain(STOPPED);
  });

  it("says the same alone with no history to show", async () => {
    answer = { online: false, points: 0 };
    await show();
    expect(text()).not.toContain("95%");
    expect(text()).toContain(STOPPED);
    expect(text()).not.toContain("未连接"); // it is connected
  });

  it("shows the current values while they come", async () => {
    answer = { online: true, points: 300 };
    await show();
    expect(text()).toContain("95%");
    expect(text()).not.toContain(STOPPED);
  });

  it("reads them again as soon as the computer is back", async () => {
    answer = { online: false, points: 300 };
    await show(false);
    expect(text()).not.toContain(STOPPED); // not connected: that says it already
    const before = reads;
    answer = { online: true, points: 300 };
    await show(true);
    expect(reads).toBeGreaterThan(before);
    expect(text()).toContain("95%");
  });
});
