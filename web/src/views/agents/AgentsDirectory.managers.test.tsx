// @vitest-environment jsdom
// The Agents page with several assistants (docs/assistant/managers.md "Pages"): its rows, its count and its filters are
// the current assistant's alone and follow the switcher. The hub's pages and their total are every assistant's, so the
// complete list says how many are this one's. With one assistant installed nothing changes.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { currentLanguage, initI18n, type Lang } from "../../i18n";
import { chooseManager, resetManagerChoice } from "../../lib/manager-choice";
import { resetRoster, setRoster, type ManagerList } from "../../lib/managers";
import { runtimeAgents } from "../../lib/runtime-list";
import { getState, reset } from "../../lib/store";
import type { Session } from "../../lib/types";
import { AgentsPage } from "../AgentsPage";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const TWO: ManagerList = {
  default: "assistant",
  managers: [
    { id: "assistant", name: "Persona", online: true, default: true, builtin: true },
    { id: "m-1", name: "Work", online: true },
  ],
};
const ONE: ManagerList = { default: "assistant", managers: [TWO.managers[0]] };
const PAGED = ["sessions_list", "sessions_agents_only"];

const row = (machine_id: string, session_id: string, updated: string, over: Partial<Session> = {}): Session => ({
  machine_id, session_id, title: session_id, cwd: "/home/example/project", status: "idle", state: "idle",
  updated_at: `2026-12-01T${updated}:00Z`, ...over,
});
// The default assistant's computer has two of the newest, the other's one of them and two older ones.
const rows: Session[] = [
  row("server", "waits", "12:00", { manager: "assistant", state: "needs_you", pending_interactions: 1 }),
  row("server", "unstamped", "11:00"),
  row("laptop", "works", "10:00", { manager: "m-1", state: "working", status: "working" }),
  row("laptop", "stopped-new", "09:00", { manager: "m-1", state: "offline", status: "offline" }),
  row("laptop", "stopped-old", "08:00", { manager: "m-1", state: "offline", status: "offline" }),
];
const EVERY = ["server/waits", "laptop/works", "server/unstamped", "laptop/stopped-new", "laptop/stopped-old"];
const WORK = ["laptop/works", "laptop/stopped-new", "laptop/stopped-old"];

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
let full: "ok" | "fail" | "hold";
let release: () => void;
let roster: ManagerList;
let asked: string[];
/** A hub that pages its list: a first page of the two newest rows with every assistant's total, and the complete list. */
function hub(input: RequestInfo | URL): Promise<Response> {
  asked.push(String(input));
  const url = new URL(String(input), "http://hub.example.com");
  if (url.pathname === "/api/v1/managers") return Promise.resolve(json(roster));
  if (url.pathname !== "/api/v1/sessions") return Promise.resolve(json({}));
  const counts = { total: rows.length, machine: {}, project: {}, group: {}, state: {}, revision: "r1" };
  if (url.searchParams.has("counts")) return Promise.resolve(json(counts));
  if (url.searchParams.get("summary") !== "0") {
    return Promise.resolve(json({ sessions: rows.slice(0, 2), remove: [], has_more: true, next_cursor: "c2", revision: "r1", total: rows.length }));
  }
  const whole = () => json({ sessions: rows, remove: [], has_more: false, revision: "r1", total: rows.length });
  if (full === "fail") return Promise.resolve(json({ error: "boom" }, 500));
  if (full === "hold") return new Promise((done) => { release = () => done(whole()); });
  return Promise.resolve(whole());
}

let host: HTMLDivElement;
let root: Root;
let prevLang: Lang;

const flush = async () => {
  for (let i = 0; i < 12; i++) await act(async () => { await new Promise((r) => setTimeout(r, 0)); });
};
const listed = () => [...host.querySelectorAll("[data-agent-directory-row]")].map((el) => el.getAttribute("data-agent-directory-row"));
const total = () => host.querySelector("[data-session-total]")?.textContent;
const chip = (id: string) => host.querySelector(`[data-dir-filter="${id}"]`)?.textContent;
const button = (label: string) => [...host.querySelectorAll("button")].find((b) => b.textContent === label);
async function open(managers: ManagerList, current: string, features: string[]) {
  roster = managers;
  const sessions: Record<string, Session[]> = {};
  if (!features.length) for (const s of rows) (sessions[s.machine_id] ??= []).push(s);
  Object.assign(getState(), {
    loaded: true, features, sessions, interactions: [], launches: {},
    sessionSummaries: features.length ? rows.slice(0, 2) : [], // the first page, as the app has it from its own list
    machines: [{ id: "server", name: "Server", online: true }, { id: "laptop", name: "Laptop", online: true, manager: "m-1" }],
  });
  setRoster(roster);
  chooseManager(current);
  act(() => root.render(<AgentsPage route={{ name: "agent-list" }} onToggleSidebar={() => {}} onNewAgent={() => {}} />));
  await flush();
}

beforeEach(async () => {
  prevLang = currentLanguage();
  await initI18n("en");
  await import("./AgentsDirectory");
  full = "ok";
  asked = [];
  vi.stubGlobal("fetch", vi.fn(hub));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
}, 30_000);

afterEach(async () => {
  act(() => root.unmount());
  host.remove();
  runtimeAgents.reset();
  reset();
  resetRoster();
  resetManagerChoice();
  vi.unstubAllGlobals();
  await initI18n(prevLang);
});

describe.each([["a hub that pushes every session", []], ["a hub that pages them", PAGED]] as const)("AgentsPage on %s", (_name, features) => {
  it("lists, counts and filters the current assistant's agents, and follows the switcher", async () => {
    await open(TWO, "m-1", [...features]);
    expect(listed()).toEqual(WORK);
    expect(total()).toBe("3 sessions");
    expect(chip("needs")).toBeUndefined();
    expect(chip("working")).toContain("1");
    expect(button("Load more")).toBeUndefined();
    expect(asked.filter((path) => path.includes("agents_only"))).toEqual([]);

    act(() => chooseManager("assistant"));
    await flush();
    expect(listed()).toEqual(["server/waits", "server/unstamped"]);
    expect(total()).toBe("2 sessions");
    expect(chip("needs")).toContain("1");
    expect(chip("working")).toBeUndefined();
  });

  it("leaves the list, the count and the order as they were with one assistant", async () => {
    await open(ONE, "assistant", [...features]);
    expect(listed()).toEqual(EVERY);
    expect(total()).toBe("5 sessions");
    expect(chip("needs")).toContain("1");
    expect(chip("working")).toContain("1");
    expect(Boolean(button("Load more"))).toBe(features.length > 0);
  });
});

describe("AgentsPage while the complete list is not read", () => {
  it("does not call the current assistant's agents none, nor count them, before the list is in", async () => {
    full = "hold";
    await open(TWO, "m-1", PAGED);
    expect(listed()).toEqual([]);
    expect(total()).toBeUndefined();
    expect(host.textContent).toContain("Loading…");
    expect(host.textContent).not.toContain("No agent sessions");

    release();
    await flush();
    expect(listed()).toEqual(WORK);
    expect(total()).toBe("3 sessions");
    expect(host.textContent).not.toContain("Loading…");
  });

  it("says the read failed and reads again on Retry", async () => {
    full = "fail";
    await open(TWO, "assistant", PAGED);
    expect(listed()).toEqual(["server/waits", "server/unstamped"]);
    expect(total()).toBeUndefined();
    expect(host.querySelector('[role="alert"]')?.textContent).toBe("Couldn't read the Agents list.");

    full = "ok";
    act(() => button("Retry")!.click());
    await flush();
    expect(total()).toBe("2 sessions");
    expect(host.querySelector('[role="alert"]')).toBeNull();
  });

  it("counts every page's rows at once with one assistant, as before", async () => {
    full = "hold";
    await open(ONE, "assistant", PAGED);
    expect(listed()).toEqual(["server/waits", "server/unstamped"]);
    expect(total()).toBe("5 sessions");
    expect(host.textContent).not.toContain("Loading…");
    expect(button("Load more")).toBeDefined();
  });
});
