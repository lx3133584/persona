// @vitest-environment jsdom
// What a start from "New agent" sends and what the form says it runs in, after each way of picking
// (spec/fixtures/new-agent/picks.json, its README has the rules): each step is a click in the real form, and every two
// launchers are switched between. iOS runs the same cases (apple/PersonaTests/NewAgentPicksTests.swift).
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Machine } from "../lib/types";
import { recentSetupsKey, type RecentSetup } from "../lib/recent-setups";

const state = vi.hoisted(() => ({ loaded: true, features: [] as string[], machines: [] as Machine[] }));
vi.mock("../lib/current-assistant", async () => {
  const store = (await import("../lib/store")) as unknown as { useStore: <T>(select: (s: { machines: unknown[] }) => T) => T };
  return { useScopedMachines: () => store.useStore((s) => s.machines) };
});
vi.mock("../lib/store", () => ({
  getState: () => state,
  useStore: (selector: (value: typeof state) => unknown) => selector(state),
  hubHas: (features: string[], feature: string, unknown = false) => (features.length ? features.includes(feature) : unknown),
  onUIPlacementMessage: () => () => {},
  onHubEvent: () => () => {},
  onAppSocket: () => () => {},
}));
vi.mock("react-dom", async (original) => ({ ...(await original<typeof import("react-dom")>()), createPortal: (children: React.ReactNode) => children }));
const launched = vi.hoisted(() => [] as Record<string, unknown>[]);
vi.mock("../lib/new-agent", async (original) => ({ ...(await original<typeof import("../lib/new-agent")>()), launchAgent: (input: Record<string, unknown>) => { launched.push(input); return "local-1"; } }));

import { NewAgent } from "./NewAgent";
import { BYPASS_MODE, bypassWarning, effortTitle, listedModeOption, modeTitle, permissionMode, permissionModes } from "../lib/session-actions";
import { t } from "../i18n";
import { resetModelListsForTests } from "../lib/session-models";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

type Step =
  | { pick: "preset" | "mode" | "effort" | "speed"; value: string }
  | { pick: "model"; launcher: string; model: string }
  | { pick: "recent"; index: number }
  | { pick: "follow" };
/** What a choice says it does: the mode's own words, the launcher's own approval, or edits with its own approval of commands. */
type Says = "mode" | "own" | "own_commands";
/** What a start sends as its mode ("": none) and the one it runs in ("": the launcher's own approval). */
interface Runs { permission_mode: string; shown_mode: string }
interface Case {
  name: string;
  follow: { provider: string; model: string; effort?: string } | null;
  computer_default?: { provider: string; model: string; effort: string; permission_mode?: string };
  remembered: { mode: string; launcher: string };
  recents: RecentSetup[];
  /** The engine starts open in there; left out: the fixture's. */
  host?: string;
  steps: Step[];
  expected: Runs & {
    launcher: string; model: string; effort: string; shown_model: string; preset: string; remembered_mode: string; refused_mode?: string; marked?: string;
    /** The native Codex speed it names; left out: none. */
    service_tier?: string;
    left_out?: string[]; shown_default?: { launcher: string; model: string; effort: string; permission_mode: string };
  };
}
type Way = Runs & { mode?: string; preset?: string };
const fixture = JSON.parse(readFileSync(resolve(import.meta.dirname, "../../../spec/fixtures/new-agent/picks.json"), "utf8")) as {
  machine: string; host: string; launchers: { name: string; agent: string }[]; models: Record<string, unknown>; tiers: { name: string }[]; cases: Case[];
  choices: { launcher: string; says: Record<string, Says> }[];
  switches: { follow: Case["follow"]; shared: string[]; launchers: { launcher: string; start: Runs; picks: Way[] }[] };
};

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
let follow: Case["follow"] = null;
let computerDefault: Case["computer_default"];
let host: HTMLDivElement;
let root: Root;
const flush = () => act(async () => { for (let i = 0; i < 12; i++) await Promise.resolve(); });
const q = <T extends HTMLElement = HTMLElement>(sel: string) => document.body.querySelector<T>(sel);
const button = (text: string) => [...document.body.querySelectorAll("button")].find((b) => b.textContent?.trim() === text)!;
const pill = () => q<HTMLButtonElement>("[data-testid=new-agent-model] [data-model-pill]")!;

beforeEach(() => {
  resetModelListsForTests();
  state.features = ["session_start_service_tier"];
  launched.length = 0;
  localStorage.clear();
  localStorage.setItem(`new.cwd.${fixture.machine}`, "/code/app");
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url.includes("/model-config/purposes/")) return follow ? json({ purpose: { id: "agent.new", effective: follow }, providers: [] }) : json({ error: "not found" }, 404);
    const list = /\/launchers\/([^/]+)\/models/.exec(url);
    if (list) return json(fixture.models[decodeURIComponent(list[1])]);
    if (url.includes("/launchers")) return json({ launchers: fixture.launchers, tiers: fixture.tiers, tiers_profile: { id: "p", name: "P" }, default: computerDefault });
    return json({ path: "/code", entries: [] });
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

async function openPanel() {
  act(() => pill().click());
  await act(async () => { await vi.dynamicImportSettled(); });
  for (let i = 0; i < 8; i++) await act(async () => { await new Promise((r) => setTimeout(r, 0)); });
  act(() => q<HTMLButtonElement>('[data-panel-view="models"] [data-panel-view-toggle]')?.click());
  await act(async () => vi.dynamicImportSettled());
  await flush();
  for (const header of document.body.querySelectorAll<HTMLButtonElement>('[data-panel-launcher][aria-expanded="false"]')) act(() => header.click());
  await flush();
}

async function take(step: Step) {
  const row = (key: string) => [...document.body.querySelectorAll<HTMLElement>("[data-panel-row]")].find((r) => r.dataset.panelRow === key)!;
  switch (step.pick) {
    case "preset":
      await openPanel();
      act(() => row(`preset:${step.value}`).click());
      break;
    case "model":
      await openPanel();
      act(() => row(`model:${step.launcher}\n${step.model || "default"}`).click());
      break;
    case "follow":
      await openPanel();
      act(() => q("[data-follow-row]")!.click());
      break;
    case "recent":
      act(() => document.body.querySelectorAll<HTMLButtonElement>("[data-recent-setup]")[step.index].click());
      break;
    case "effort": {
      const select = q<HTMLSelectElement>("[data-testid=new-agent-effort]")!;
      act(() => { select.value = step.value; select.dispatchEvent(new Event("change", { bubbles: true })); });
      break;
    }
    case "speed": {
      // Under the row that runs, in its Customize flyout.
      await openPanel();
      const current = q<HTMLElement>(`[data-panel-row^="model:"][data-current]`)!;
      await act(async () => {
        current.querySelector<HTMLButtonElement>("[data-row-customize]")!.click();
        await vi.dynamicImportSettled();
      });
      act(() => q<HTMLButtonElement>(`[data-panel-speed="${step.value}"]`)!.click());
      act(() => pill().click());
      break;
    }
    case "mode":
      act(() => [...document.body.querySelectorAll<HTMLButtonElement>('[role="radio"]')]
        .find((b) => isChoice(b, step.value))!.click());
      break;
  }
  await flush();
}

async function openForm(c: Pick<Case, "follow" | "computer_default"> & Partial<Pick<Case, "remembered" | "recents" | "host">>) {
  const mid = fixture.machine, engine = c.host ?? fixture.host;
  state.machines = [{ id: mid, name: "Mac", online: true, engine_hosts: [engine], engine_default: engine }];
  follow = c.follow;
  computerDefault = c.computer_default;
  if (c.remembered?.mode) localStorage.setItem(`new.mode.${mid}`, c.remembered.mode);
  if (c.remembered?.launcher) localStorage.setItem(`new.launcher.${mid}`, c.remembered.launcher);
  if (c.recents?.length) localStorage.setItem(recentSetupsKey(), JSON.stringify(c.recents));
  act(() => root.render(<NewAgent open onClose={() => {}} />));
  await flush();
  const advanced = summary();
  if (advanced.getAttribute("aria-expanded") === "false") await act(async () => advanced.click());
}

const summary = () => q<HTMLButtonElement>('[data-testid="new-agent-advanced"] > button[aria-expanded]')!;
/** The Permission mode field, by its label: every launcher has it, one with nothing to pick there says what runs. */
const field = () => [...document.body.querySelectorAll<HTMLElement>("div")].find((d) => d.firstElementChild?.textContent === t("newagent.permission_mode"));

const radios = () => [...(field()?.querySelectorAll<HTMLButtonElement>('[role="radio"]') ?? [])];
/** Launcher default also names the mode it stands for: the default's, or the one the launcher starts in. */
const followStarts = [t("newagent.follow_launcher"), t("newagent.follow_configured_mode", { mode: "" }).trim()];
const isChoice = (b: HTMLElement, mode: string) =>
  mode ? b.textContent?.trim() === modeTitle(mode) : followStarts.some((s) => b.textContent?.trim().startsWith(s));

/** The one choice marked: a mode, "" for the launcher's own, or undefined where there is nothing to pick. */
function expectMarked(mode: string | undefined, about: string, refused = false) {
  const checked = radios().filter((b) => b.getAttribute("aria-checked") === "true");
  if (mode === undefined) return expect(radios().map((b) => b.textContent), about).toEqual([]);
  expect(checked, about).toHaveLength(1);
  if (refused) expect(checked[0].textContent, about).toBe(t("newagent.mode_not_supported", { mode: modeTitle(mode) }));
  else expect(isChoice(checked[0], mode), `${about}: ${checked[0].textContent} for ${mode || "its own"}`).toBe(true);
}

/** The field and the closed Advanced options' line say the mode the start runs in, and name no other. */
function expectShown(mode: string, launcher: string, about = launcher) {
  const claude = fixture.launchers.find((l) => l.name === launcher)?.agent === "claude";
  const says = field()?.querySelector("p")?.textContent ?? "no permission mode";
  const own = claude ? [t("newagent.permission_mode_hint")] : [listedModeOption("default").detail, t("newagent.provider_mode_hint")];
  const words = mode === "" ? own : [mode === BYPASS_MODE ? bypassWarning() : permissionMode(mode)!.detail];
  // Auto-Edit elsewhere says nothing of asking before commands: that is Claude Code's.
  if (mode === "acceptEdits" && !claude) words[0] = t("newagent.accept_edits_own_commands");
  expect(words.some((w) => says.includes(w)), `${about}: "${says}" for ${mode || "its own"}`).toBe(true);
  const named = permissionModes().map((m) => m.id).filter((id) => summary().textContent!.includes(modeTitle(id)));
  expect(named, about).toEqual(mode ? [mode] : []);
}

const start = () => {
  act(() => button("启动").click());
  expect(launched).toHaveLength(1);
  return launched[0] as { launcher: string; model?: string; effort?: string; permissionMode?: string; serviceTier?: string };
};

describe("New agent: what a start sends after each pick (spec/fixtures/new-agent/picks.json)", () => {
  it.each(fixture.cases.map((c) => [c.name, c] as const))("%s", async (_name, c) => {
    const mid = fixture.machine;
    await openForm(c);
    for (const step of c.steps) await take(step);

    const shown = pill().title;
    const runs = c.expected.launcher || (computerDefault ?? c.follow)!.provider.replace("launcher.", "");
    const { left_out: leftOut, shown_default: shownDefault, refused_mode: refused } = c.expected;
    expectMarked(c.expected.marked, c.name, refused !== undefined);
    // Launcher default says what picking it gets: the start as it is while it is the one marked, or all there is.
    if (!c.expected.marked) {
      const names = c.computer_default?.permission_mode ? "newagent.follow_configured_mode" : "newagent.follow_launcher_mode";
      expect((radios().find((b) => isChoice(b, "")) ?? q("[data-testid=new-agent-permission] > span"))?.textContent, c.name)
        .toBe(c.expected.shown_mode ? t(names, { mode: modeTitle(c.expected.shown_mode) }) : t("newagent.follow_launcher"));
    }
    if (refused) {
      // The mode its launcher hasn't is said, and nothing starts until another is picked, or the launcher's own.
      expect(q("[data-testid=new-agent-mode-refused]")?.textContent).toContain(modeTitle(refused));
      expect(q("[data-testid=new-agent-start-reason]")?.dataset.blockerCode).toBe("permission_mode_refused");
      act(() => button("启动").click());
      expect(launched).toHaveLength(0);
      await take({ pick: "mode", value: "" });
    }
    if (shownDefault) {
      await openPanel();
      const words = [shownDefault.launcher, shownDefault.model, shownDefault.effort && effortTitle(shownDefault.effort),
        shownDefault.permission_mode && modeTitle(shownDefault.permission_mode)].filter(Boolean).join(" · ");
      expect(q("[data-follow-row]")!.textContent!.toLowerCase()).toBe(`${t("newagent.follow_row")}${words}`.toLowerCase());
      act(() => pill().click());
      await flush();
    }
    const hint = q("[data-testid=new-agent-preset-hint]")?.textContent ?? "";
    // The hint is the picked preset's: what it leaves out stands there in place of its name.
    if (leftOut) expect(hint).toBe(t("newagent.preset_left_out", { what: leftOut.map(effortTitle).join(" · ") }));
    expectShown(c.expected.shown_mode, runs);
    const { launcher, model, effort, permissionMode, serviceTier } = start();
    const preset = leftOut ? c.expected.preset : fixture.tiers.find((x) => hint.startsWith(t("newagent.preset_picked", { name: x.name, what: "" }).trimEnd()))?.name;
    expect({
      launcher, model: model ?? "", effort: effort ?? "", service_tier: serviceTier ?? "", permission_mode: permissionMode ?? "", preset: preset ?? "",
      remembered_mode: localStorage.getItem(`new.mode.${mid}`) ?? "",
    }).toEqual({
      launcher: c.expected.launcher, model: c.expected.model, effort: c.expected.effort, service_tier: c.expected.service_tier ?? "",
      permission_mode: c.expected.permission_mode,
      preset: c.expected.preset, remembered_mode: c.expected.remembered_mode,
    });
    expect(shown.toLowerCase()).toContain(c.expected.shown_model);
    if (c.expected.shown_model === "default" && c.follow) expect(shown.toLowerCase()).not.toContain(c.follow.model);
  }, 30_000);
});

describe("New agent: the modes to pick on a launcher (`choices`)", () => {
  it.each(fixture.choices.map((c) => [c.launcher, c.says] as const))("%s", async (launcher, says) => {
    await openForm(fixture.switches);
    await take({ pick: "model", launcher, model: "" });
    const modes = Object.keys(says);
    expect(radios().slice(1).map((b) => permissionModes().find((m) => isChoice(b, m.id))?.id)).toEqual(modes);
    for (const [mode, what] of Object.entries(says)) {
      const words = what === "own" ? listedModeOption("default").detail : what === "own_commands" ? t("newagent.accept_edits_own_commands") : "";
      const { title } = radios().find((b) => isChoice(b, mode))!;
      if (words) expect(title, mode).toBe(words);
      else expect([permissionMode(mode)!.detail, listedModeOption(mode).detail], mode).toContain(title);
      // Picked, the line under the choices says the same as the choice did.
      await take({ pick: "mode", value: mode });
      expectMarked(mode, `${launcher} ${mode}`);
      expect(field()?.querySelector("p")?.textContent, mode).toContain(mode === BYPASS_MODE ? bypassWarning() : title);
    }
  }, 30_000);
});

describe("New agent: from one launcher to another (`switches`)", () => {
  const { shared, launchers } = fixture.switches;
  const pairs = launchers.flatMap((from) => from.picks.flatMap((way) => launchers.filter((to) => to !== from).map((to) => {
    const picked = way.preset ? `preset ${way.preset}` : way.mode || "its own";
    return [`${from.launcher} ${picked} → ${to.launcher}`, from.launcher, way, to] as const;
  })));

  it.each(pairs)("%s", async (_name, from, way, to) => {
    await openForm(fixture.switches);
    await take({ pick: "model", launcher: from, model: "" });
    // Its own by hand is a pick once another was there.
    if (way.mode === "") await take({ pick: "mode", value: "plan" });
    await take(way.preset ? { pick: "preset", value: way.preset } : { pick: "mode", value: way.mode! });
    expectShown(way.shown_mode, from);
    await take({ pick: "model", launcher: to.launcher, model: "" });
    const runs = shared.includes(from) && shared.includes(to.launcher) ? way : to.start;
    expectShown(runs.shown_mode, to.launcher);
    // Back there its own pick stands.
    await take({ pick: "model", launcher: from, model: "" });
    expectShown(way.shown_mode, from, `back on ${from}`);
    await take({ pick: "model", launcher: to.launcher, model: "" });
    expect(start().permissionMode ?? "").toBe(runs.permission_mode);
    expect(localStorage.getItem(`new.mode.${fixture.machine}`) ?? "").toBe(shared.includes(to.launcher) ? runs.permission_mode : "");
  }, 30_000);
});
