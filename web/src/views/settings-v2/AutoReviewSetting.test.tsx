// @vitest-environment jsdom
// The main switch of automatic code review on Settings v2 › Automation: found by search, showing the value in effect on
// the server, saved on its own, and back on the server's own value when a save fails.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

vi.hoisted(() => {
  window.matchMedia = ((query: string) => ({
    matches: false, media: query, onchange: null,
    addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, dispatchEvent: () => false,
  })) as typeof window.matchMedia;
});
vi.mock("../../ui/atoms", async (original) => ({ ...await original<typeof import("../../ui/atoms")>(), toast: vi.fn() }));

import { connectModuleHub, resetModulesForTest } from "../../core/module-host";
import { initI18n, t } from "../../i18n";
import { loadPages } from "../../lib/lazy-page";
import { resetManagerChoice, setRosterDefault } from "../../lib/manager-choice";
import { writeSettingsScrollMode } from "../../lib/settings/scroll-mode";
import { getState, reset as resetStore, subscribe } from "../../lib/store";
import { toast } from "../../ui/atoms";
import { detectModifiedCategories } from "./registry";
import { SettingsV2Shell } from "./SettingsV2Shell";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const TITLE = "settings-assistantsettings.auto_review";
let root: Root;
let host: HTMLDivElement;
/** What the server has now, and how it answers. */
let stored: Record<string, unknown>;
let onPut: ((body: Record<string, unknown>) => Response | Promise<Response>) | undefined;
let readsFail: boolean;
let writes: { body: Record<string, unknown>; manager: string | null }[];

const json = (value: unknown, status = 200) =>
  new Response(JSON.stringify(value), { status, headers: { "Content-Type": "application/json" } });
const flush = async () => { for (let i = 0; i < 12; i++) await act(async () => { await Promise.resolve(); }); };
const row = () => host.querySelector<HTMLElement>('[data-settings-row="auto-review"]');
const toggle = () => row()?.querySelector<HTMLButtonElement>('[role="switch"]') ?? null;
const checked = () => toggle()?.getAttribute("aria-checked");
const click = async (el: HTMLElement) => { await act(async () => el.click()); await flush(); };

beforeAll(async () => { await loadPages(); }, 60_000);

beforeEach(async () => {
  localStorage.clear();
  connectModuleHub(getState, subscribe);
  resetModulesForTest();
  resetStore();
  writeSettingsScrollMode(false);
  resetManagerChoice();
  setRosterDefault("assistant");
  await initI18n("zh-Hans");
  vi.mocked(toast).mockClear();
  class Observer { observe() {} unobserve() {} disconnect() {} }
  vi.stubGlobal("ResizeObserver", Observer);
  vi.stubGlobal("IntersectionObserver", Observer);
  HTMLElement.prototype.scrollIntoView ??= () => {};
  stored = { manager: "assistant", delivery_gate: "merged", supervision_triage: false, auto_review_enabled: true };
  onPut = undefined;
  readsFail = false;
  writes = [];
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input).split("?")[0];
    if (path.endsWith("/assistant")) {
      if (init?.method === "PUT") {
        const body = JSON.parse(String(init.body)) as Record<string, unknown>;
        writes.push({ body, manager: new Headers(init.headers).get("X-Persona-Manager") });
        if (onPut) return onPut(body);
        stored = { ...stored, ...body };
      } else if (readsFail) return json({ error: "Unavailable" }, 503);
      return json(stored);
    }
    if (path.endsWith("/assistant/tasks")) return json({ tasks: [] });
    if (path.endsWith("/managers")) return json({ default: "assistant", managers: [{ id: "assistant", name: "Personal" }] });
    return json({});
  }));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  resetStore();
  localStorage.clear();
  history.replaceState(null, "", "/settings");
  vi.unstubAllGlobals();
});

async function open(to = "/settings?tab=automation") {
  history.replaceState(null, "", to);
  await act(async () => root.render(<SettingsV2Shell onToggleSidebar={() => {}} />));
  await act(async () => vi.dynamicImportSettled());
  await flush();
}

describe("Settings v2 › Automation › automatic code review", () => {
  // The index is built in the page's language (search.test.ts covers all three); the other languages' words find it too.
  it.each(["自动审查", "代码审查", "自动代码审查", "自动评审", "auto review", "Code Review", "コードレビュー"])("searching “%s” goes straight to the switch", async (query) => {
    await open("/settings");
    const search = host.querySelector<HTMLInputElement>("[data-settings-search-input]")!;
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(search, query);
      search.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const result = [...host.querySelectorAll<HTMLButtonElement>(".sv2-search-result")].find((b) => b.textContent?.includes(t(TITLE)));
    expect(result, query).toBeDefined();
    await click(result!);
    await act(async () => vi.dynamicImportSettled());
    await flush();
    expect(location.search + location.hash).toBe("?tab=automation#auto-review");
    expect(checked()).toBe("true");
    expect(row()!.style.boxShadow).toContain("var(--accent)");
  });

  it.each([true, false])("shows the value in effect on the server (%s)", async (on) => {
    stored = { ...stored, auto_review_enabled: on };
    await open();
    expect(checked()).toBe(String(on));
    expect(toggle()!.getAttribute("aria-label")).toBe(t(TITLE));
  });

  it("says it is about automatic reviews only and leaves the review model alone", async () => {
    await open();
    const text = row()!.textContent!;
    for (const words of ["自动代码审查（总开关）", "手动发起的审查", "审查模型"]) expect(text).toContain(words);
    expect(text).not.toContain("auto_review_enabled");
  });

  it("saves off and on alone, naming the assistant", async () => {
    await open();
    await click(toggle()!);
    expect(checked()).toBe("false");
    await click(toggle()!);
    expect(checked()).toBe("true");
    expect(writes).toEqual([
      { body: { auto_review_enabled: false }, manager: "assistant" },
      { body: { auto_review_enabled: true }, manager: "assistant" },
    ]);
    expect(toast).not.toHaveBeenCalled();
  });

  it("goes back to what the server has, and says so, when a save fails", async () => {
    await open();
    onPut = () => json({ error: "Settings are busy" }, 503);
    await click(toggle()!);
    expect(checked()).toBe("true");
    expect(toast).toHaveBeenCalledExactlyOnceWith(expect.stringContaining("Settings are busy"), "error");
    expect(toggle()!.disabled).toBe(false);
  });

  it("does not call a save that reached the server failed when only its answer was lost", async () => {
    await open();
    onPut = (body) => { stored = { ...stored, ...body }; return json({ error: "Gateway timeout" }, 504); };
    await click(toggle()!);
    expect(checked()).toBe("false");
    expect(toast).not.toHaveBeenCalled();

    // Refused, but another device has already turned it on again: the page shows what the server has.
    onPut = () => { stored = { ...stored, auto_review_enabled: true }; return json({ error: "Changed elsewhere" }, 409); };
    await click(toggle()!);
    expect(checked()).toBe("true");
    expect(toast).not.toHaveBeenCalled();
  });

  it("keeps the last value it read when the server cannot be asked again", async () => {
    await open();
    readsFail = true;
    onPut = () => json({ error: "Unavailable" }, 503);
    await click(toggle()!);
    expect(checked()).toBe("true");
    expect(toast).toHaveBeenCalledTimes(1);
  });

  it("does not take an answer without the setting, or another assistant's, for a save", async () => {
    await open();
    for (const answer of [{ manager: "assistant" }, { manager: "other", auto_review_enabled: false }]) {
      vi.mocked(toast).mockClear();
      onPut = () => json(answer);
      await click(toggle()!);
      expect(checked()).toBe("true");
      expect(toast).toHaveBeenCalledExactlyOnceWith(expect.stringContaining(t("settings-assistantsettings.auto_review_unconfirmed")), "error");
    }
  });

  it("cannot be changed again while a save is out, nor while another setting on the page saves", async () => {
    await open();
    let answer!: (r: Response) => void;
    onPut = () => new Promise<Response>((resolve) => { answer = resolve; });
    await click(toggle()!);
    expect(checked()).toBe("false");
    expect(toggle()!.disabled).toBe(true);
    stored = { ...stored, auto_review_enabled: false };
    await act(async () => answer(json(stored)));
    await flush();
    expect(toggle()!.disabled).toBe(false);

    await click(host.querySelector<HTMLButtonElement>('[data-settings-row="supervision-triage"] [role="switch"]')!);
    expect(toggle()!.disabled).toBe(true);
    await act(async () => answer(json({ ...stored, supervision_triage: true })));
    await flush();
    expect(toggle()!.disabled).toBe(false);
    expect(checked()).toBe("false");
  });

  it("is not there on a server that does not have it, rather than shown as off", async () => {
    for (const missing of [undefined, null]) {
      stored = { ...stored, auto_review_enabled: missing };
      await open();
      expect(host.querySelector('[data-settings-row="delivery-gate"]')).not.toBeNull();
      expect(row()).toBeNull();
      expect(host.textContent).not.toContain(t(TITLE));
      act(() => root.unmount());
      root = createRoot(host);
    }
  });

  it("marks Automation as changed only while it is off", () => {
    expect(detectModifiedCategories({ auto_review_enabled: false }).has("automation")).toBe(true);
    expect(detectModifiedCategories({ auto_review_enabled: true }).has("automation")).toBe(false);
    expect(detectModifiedCategories({}).has("automation")).toBe(false);
  });
});
