// @vitest-environment jsdom
// Replays spec/fixtures/relay-fold/cases.json on both pages that have the setting: whether Fold routine replies shows, what
// its switch says, and that a dimmed one sends nothing. The iPhone app replays the same cases (ChatBackgroundRoundsTests.swift).
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
vi.hoisted(() => { window.matchMedia ??= ((query: string) => ({ matches: false, media: query, onchange: null, addEventListener() {}, removeEventListener() {} })) as unknown as typeof window.matchMedia; });
vi.mock("../../ui/Markdown", () => ({ Markdown: () => null }));
vi.mock("../settings/ModelProfiles", () => ({ ModelProfiles: () => null }));
vi.mock("../../lib/managers", () => ({
  useRoster: () => ({ default: "assistant", managers: [{ id: "assistant", name: "Personal" }] }),
  managerOrder: (r: { managers: unknown[] }) => r.managers,
  managerOf: () => null,
}));
vi.mock("../assistant/Persona", () => ({ usePersona: () => ({ name: "Persona" }), PersonaAvatar: () => null }));
vi.mock("../settings/Skills", () => ({ SkillsGroup: () => null }));
import fixture from "../../../../spec/fixtures/relay-fold/cases.json";
import { t } from "../../i18n";
import { resetManagerChoice, setRosterDefault } from "../../lib/manager-choice";
import { reset } from "../../lib/store";
import { AssistantSettings } from "../settings/AssistantSettings";
import { AutomationPage } from "./AutomationPage";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;
let settings: Record<string, unknown>;
let writes: Record<string, unknown>[];
const json = (value: unknown, status = 200) => new Response(JSON.stringify(value), { status, headers: { "Content-Type": "application/json" } });
const named = (key: string) => [...host.querySelectorAll<HTMLButtonElement>('[role="switch"]')].find((s) => s.getAttribute("aria-label") === t(key));
const relay = () => named("settings-assistantsettings.relay_replies");

beforeEach(() => {
  resetManagerChoice();
  setRosterDefault("assistant");
  history.replaceState(null, "", "/settings?tab=persona");
  writes = [];
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input).split("?")[0]!;
    if (path.endsWith("/assistant")) {
      if (init?.method === "PUT") {
        const body = JSON.parse(String(init.body)) as Record<string, unknown>;
        writes.push(body);
        settings = { ...settings, ...body };
      }
      return json({ manager: "assistant", machine_id: "hub", conversations: [], notes: "", ...settings });
    }
    if (path.endsWith("/tasks")) return json({ tasks: [] });
    if (path.endsWith("/memory")) return json({ files: [] });
    return json({ error: "not found" }, 404);
  }));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});
afterEach(() => {
  act(() => root.unmount());
  host.remove();
  reset();
  resetManagerChoice();
  vi.unstubAllGlobals();
});

describe.each([
  ["Settings", <AutomationPage key="v2" onTriageModel={() => {}} />],
  ["the Assistant page", <AssistantSettings key="v1" />],
] as const)("Fold routine replies in %s (spec/fixtures/relay-fold)", (_place, page) => {
  it.each(fixture.cases)("$name", async ({ settings: sent, shown, on, can_change }) => {
    settings = sent;
    await act(async () => root.render(page));
    await vi.waitFor(() => expect(named("settings-assistantsettings.background_folded")?.disabled).toBe(false));
    expect(!!relay()).toBe(shown);
    if (!shown) return;
    expect(relay()!.getAttribute("aria-checked")).toBe(String(on));
    expect(relay()!.disabled).toBe(!can_change);
    const hint = (text: string) => host.textContent!.includes(t(`settings-assistantsettings.${text}`));
    expect({ why: hint("relay_replies_inactive_hint"), what: hint("relay_replies_footer") }).toEqual({ why: !can_change, what: can_change });
    await act(async () => relay()!.click());
    await vi.waitFor(() => expect(relay()!.getAttribute("aria-checked")).toBe(String(can_change ? !on : on)));
    expect(writes).toEqual(can_change ? [{ fold_routine_relay_replies: !on }] : []);
  });
});
