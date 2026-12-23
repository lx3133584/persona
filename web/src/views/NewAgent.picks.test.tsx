// @vitest-environment jsdom
// What a start from "New agent" sends after each way of picking (spec/fixtures/new-agent/picks.json): a preset's mode over
// the remembered one, a pick by hand over the preset, and nothing left of an earlier pick once the default is followed,
// whose row names what this computer runs. A case's `ios` holds what only iOS says (the README there).
// iOS runs the same cases (apple/PersonaTests/NewAgentPicksTests.swift); here each step is a click in the real form.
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
import { effortTitle, modeTitle } from "../lib/session-actions";
import { t } from "../i18n";
import { resetModelListsForTests } from "../lib/session-models";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

type Step =
  | { pick: "preset" | "mode" | "effort"; value: string }
  | { pick: "model"; launcher: string; model: string }
  | { pick: "recent"; index: number }
  | { pick: "follow" };
interface Case {
  name: string;
  follow: { provider: string; model: string; effort?: string } | null;
  computer_default?: { provider: string; model: string; effort: string; permission_mode?: string };
  remembered: { mode: string; launcher: string };
  recents: RecentSetup[];
  steps: Step[];
  expected: {
    launcher: string; model: string; effort: string; permission_mode: string; shown_model: string; preset: string; remembered_mode: string;
    left_out?: string[]; shown_default?: { launcher: string; model: string; effort: string; permission_mode: string };
  };
}
const fixture = JSON.parse(readFileSync(resolve(import.meta.dirname, "../../../spec/fixtures/new-agent/picks.json"), "utf8")) as {
  machine: string; launchers: unknown[]; models: Record<string, unknown>; tiers: unknown[]; cases: Case[];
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
  state.machines = [{ id: fixture.machine, name: "Mac", online: true }];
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
    case "mode":
      act(() => [...document.body.querySelectorAll<HTMLButtonElement>('[role="radio"]')]
        // The launcher's own also names the mode the default gives it.
        .find((b) => step.value ? b.textContent?.trim() === modeTitle(step.value) : b.textContent?.trim().startsWith(t("newagent.follow_launcher")))!.click());
      break;
  }
  await flush();
}

describe("New agent: what a start sends after each pick (spec/fixtures/new-agent/picks.json)", () => {
  it.each(fixture.cases.map((c) => [c.name, c] as const))("%s", async (_name, c) => {
    const mid = fixture.machine;
    follow = c.follow;
    computerDefault = c.computer_default;
    if (c.remembered.mode) localStorage.setItem(`new.mode.${mid}`, c.remembered.mode);
    if (c.remembered.launcher) localStorage.setItem(`new.launcher.${mid}`, c.remembered.launcher);
    if (c.recents.length) localStorage.setItem(recentSetupsKey(), JSON.stringify(c.recents));
    act(() => root.render(<NewAgent open onClose={() => {}} />));
    await flush();
    const advanced = q<HTMLButtonElement>('[data-testid="new-agent-advanced"] > button[aria-expanded]');
    if (advanced?.getAttribute("aria-expanded") === "false") await act(async () => advanced.click());
    for (const step of c.steps) await take(step);

    const shown = pill().title;
    const hint = q("[data-testid=new-agent-preset-hint]")?.textContent ?? "";
    const { left_out: leftOut, shown_default: shownDefault } = c.expected;
    if (shownDefault) {
      await openPanel();
      const words = [shownDefault.launcher, shownDefault.model, shownDefault.effort && effortTitle(shownDefault.effort),
        shownDefault.permission_mode && modeTitle(shownDefault.permission_mode)].filter(Boolean).join(" · ");
      expect(q("[data-follow-row]")!.textContent!.toLowerCase()).toBe(`${t("newagent.follow_row")}${words}`.toLowerCase());
      act(() => pill().click());
      await flush();
    }
    // The hint is the picked preset's: what it leaves out stands there in place of its name.
    if (leftOut) expect(hint).toBe(t("newagent.preset_left_out", { what: leftOut.map(effortTitle).join(" · ") }));
    act(() => button("启动").click());
    expect(launched).toHaveLength(1);
    const { launcher, model, effort, permissionMode } = launched[0];
    const preset = leftOut ? c.expected.preset : (fixture.tiers as { name: string }[]).find((x) => hint.startsWith(t("newagent.preset_picked", { name: x.name, what: "" }).trimEnd()))?.name;
    expect({
      launcher, model: model ?? "", effort: effort ?? "", permission_mode: permissionMode ?? "", preset: preset ?? "",
      remembered_mode: localStorage.getItem(`new.mode.${mid}`) ?? "",
    }).toEqual({
      launcher: c.expected.launcher, model: c.expected.model, effort: c.expected.effort, permission_mode: c.expected.permission_mode,
      preset: c.expected.preset, remembered_mode: c.expected.remembered_mode,
    });
    expect(shown.toLowerCase()).toContain(c.expected.shown_model);
    if (c.expected.shown_model === "default" && c.follow) expect(shown.toLowerCase()).not.toContain(c.follow.model);
  }, 30_000);
});
