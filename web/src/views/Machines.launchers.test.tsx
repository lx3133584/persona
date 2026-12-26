// @vitest-environment jsdom
// The Machines page's launcher alerts with several assistants installed: each one is asked for its own computers'
// launchers, so another assistant's computer has the chip too. A computer's records are its own assistant's.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { LauncherHealthRecord } from "../lib/machine-alerts";
import { chooseManager, resetManagerChoice } from "../lib/manager-choice";
import { resetRoster, setRoster } from "../lib/managers";
import type { Machine } from "../lib/types";

vi.hoisted(() => {
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver;
  window.matchMedia ??= ((query: string) => ({ matches: false, media: query, onchange: null, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, dispatchEvent: () => false })) as typeof window.matchMedia;
});

const fake = vi.hoisted(() => ({ machines: [] as Machine[], listeners: new Set<(msg: Record<string, unknown>) => void>() }));
vi.mock("../lib/store", async (load) => {
  const real = await load<typeof import("../lib/store")>();
  const state = () => ({ ...real.getState(), loaded: true, machines: fake.machines, version: "v1" });
  return {
    ...real,
    getState: state,
    refresh: () => Promise.resolve(),
    useStore: <T,>(select: (s: ReturnType<typeof real.getState>) => T) => select(state()),
    onHubEvent: (type: string, listener: (msg: Record<string, unknown>) => void) => {
      if (type === "launcher_health") fake.listeners.add(listener);
      return () => void fake.listeners.delete(listener);
    },
  };
});

const { Machines } = await import("./Machines");

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const HOUR = 3_600_000;
const NOW = Date.parse("2026-12-26T06:00:00Z");
const roster = { default: "assistant", managers: [{ id: "assistant", name: "Home", online: true }, { id: "work", name: "Work", online: true }] };
const failing = (machine: string, launcher: string, ago = 0): LauncherHealthRecord => ({ machine, launcher, state: "failing", kind: "cli_outdated", error: "Method not found", checked_at: new Date(Date.now() - ago).toISOString() }) as LauncherHealthRecord;
const READ = "GET /api/v1/launchers/health";

let replies: Record<string, LauncherHealthRecord[] | number>;
let checked: LauncherHealthRecord[];
const requests: string[] = [];
let host: HTMLDivElement;
let root: Root;
const flush = async () => {
  await act(async () => { await vi.dynamicImportSettled(); });
  for (let i = 0; i < 8; i++) await act(async () => { await new Promise((r) => setTimeout(r, 0)); });
};
const show = async () => {
  await act(async () => root.render(<Machines onToggleSidebar={() => {}} />));
  await flush();
};
const minute = async () => {
  await act(async () => { vi.advanceTimersByTime(60_000); });
  await flush();
};
const chip = (name: string) => {
  const card = [...host.querySelectorAll<HTMLElement>("[data-machine-card]")].find((c) => c.querySelector("h2")?.textContent === name);
  expect(card, name).toBeTruthy();
  return card!.querySelector<HTMLElement>("[data-alert=launcher]");
};
/** The page lists the chosen assistant's computers. */
const choose = async (id: string) => {
  act(() => chooseManager(id));
  await flush();
};
const reads = () => requests.filter((r) => r.startsWith(READ));
const click = async (el: Element | null) => {
  expect(el).not.toBeNull();
  await act(async () => { el!.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 })); });
  await flush();
};

beforeEach(() => {
  localStorage.clear();
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "Date"], now: NOW });
  history.replaceState(null, "", "/machines");
  requests.length = 0;
  fake.listeners.clear();
  resetManagerChoice();
  setRoster(roster);
  fake.machines = [{ id: "mac", name: "Mac", online: true }, { id: "nas", name: "NAS", online: true, manager: "work" }];
  replies = { [READ]: [], [`${READ}?manager=work`]: [failing("nas", "codex"), failing("nas", "claude")] };
  checked = [];
  vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), "http://x");
    const request = `${init?.method ?? "GET"} ${url.pathname}${url.search}`;
    requests.push(request);
    const reply = request.startsWith("POST /api/v1/launchers/health/check") ? checked : replies[request] ?? 404;
    return Promise.resolve(new Response(JSON.stringify(typeof reply === "number" ? { error: "unavailable" } : { records: reply }), { status: typeof reply === "number" ? reply : 200, headers: { "Content-Type": "application/json" } }));
  }));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});
afterEach(() => {
  act(() => root.unmount());
  host.remove();
  resetRoster();
  resetManagerChoice();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("launcher alerts across assistants", () => {
  it("marks another assistant's computer, and leaves the default's alone", async () => {
    await show();
    expect(reads()).toEqual([READ, `${READ}?manager=work`]);
    expect(chip("Mac")).toBeNull();
    await choose("work");
    expect(chip("NAS")?.textContent).toBe("启动器异常 · 2");
  });

  it("takes a computer's records from its own assistant only", async () => {
    // each still holds a record of a computer that is the other's now
    replies = { [READ]: [failing("nas", "opencode"), failing("mac", "codex")], [`${READ}?manager=work`]: [failing("mac", "claude"), failing("mac", "agy")] };
    await show();
    expect(chip("Mac")?.textContent).toBe("启动器异常");
    await choose("work");
    expect(chip("NAS")).toBeNull();
  });

  it("keeps the records of an assistant that does not answer, until they run out", async () => {
    chooseManager("work");
    await show();
    expect(chip("NAS")?.textContent).toBe("启动器异常 · 2");
    replies[`${READ}?manager=work`] = 503;
    replies[READ] = [failing("mac", "codex")];
    await minute();
    expect(chip("NAS")?.textContent).toBe("启动器异常 · 2");
    await choose("assistant");
    expect(chip("Mac")?.textContent).toBe("启动器异常");
    await choose("work");
    vi.setSystemTime(NOW + 30 * HOUR);
    await minute();
    expect(chip("NAS")).toBeNull();
  });

  it("asks again at once when an assistant comes back, and not on other changes of the list", async () => {
    chooseManager("work");
    setRoster({ ...roster, managers: [roster.managers[0]!, { ...roster.managers[1]!, online: false }] });
    await show();
    expect(reads()).toEqual([READ]);
    act(() => setRoster(roster));
    await flush();
    expect(chip("NAS")?.textContent).toBe("启动器异常 · 2");
    const before = reads().length;
    act(() => setRoster({ ...roster, managers: roster.managers.map((m) => ({ ...m, inbox_needs_you: 3 })) }));
    await flush();
    expect(reads()).toHaveLength(before);
  });

  it("still has the records of an assistant that was away, when its first answer after that fails", async () => {
    chooseManager("work");
    await show();
    expect(chip("NAS")?.textContent).toBe("启动器异常 · 2");
    act(() => setRoster({ ...roster, managers: [roster.managers[0]!, { ...roster.managers[1]!, online: false }] }));
    await flush();
    replies[`${READ}?manager=work`] = 503;
    act(() => setRoster(roster));
    await flush();
    expect(reads().at(-1)).toBe(`${READ}?manager=work`);
    expect(chip("NAS")?.textContent).toBe("启动器异常 · 2");
  });

  it("takes the hub's news for the assistant it names", async () => {
    replies[`${READ}?manager=work`] = [];
    const news = (record: LauncherHealthRecord, manager?: string) => act(() => fake.listeners.forEach((l) => l({ type: "launcher_health", ...(manager ? { manager } : {}), record })));
    chooseManager("work");
    await show();
    expect(chip("NAS")).toBeNull();
    news(failing("nas", "opencode")); // the default assistant's word on a computer that is not its own
    await flush();
    expect(chip("NAS")).toBeNull();
    news(failing("nas", "codex"), "work");
    news(failing("mac", "codex"));
    await flush();
    expect(chip("NAS")?.textContent).toBe("启动器异常");
    await choose("assistant");
    expect(chip("Mac")?.textContent).toBe("启动器异常");
  });

  it("tests a launcher again through the computer's own assistant", async () => {
    chooseManager("work");
    await show();
    await click(chip("NAS"));
    checked = [{ ...failing("nas", "codex"), state: "ok" } as LauncherHealthRecord];
    await click(document.body.querySelector("[data-launcher=codex] [data-testid=test-again]"));
    expect(requests).toContain("POST /api/v1/launchers/health/check?machine=nas&launcher=codex&manager=work");
    expect(chip("NAS")?.textContent).toBe("启动器异常");
  });

  it("asks once, as before, with one assistant", async () => {
    setRoster({ default: "assistant", managers: [roster.managers[0]!] });
    replies[READ] = [failing("mac", "codex")];
    await show();
    expect(reads()).toEqual([READ]);
    expect(chip("Mac")?.textContent).toBe("启动器异常");
  });
});
