// @vitest-environment jsdom
// Replays spec/fixtures/kb-selection/cases.json, which the iPhone app (KnowledgeSelectionFixtureTests) replays too: one change
// on the page saves the whole document with only that change in it, whatever else the hub has there.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import fixture from "../../../../spec/fixtures/kb-selection/cases.json";
import { initI18n, t } from "../../i18n";
import { credentialOwner, setToken } from "../../lib/api";
import { KnowledgeSelectionEditor } from "./KnowledgeSelection";

vi.mock("../../lib/store", () => ({ useStore: (select: (s: unknown) => unknown) => select({ features: ["modules", "module.knowledge-ui"], loaded: true }), onHubEvent: () => () => {} }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

type Json = null | boolean | number | string | Json[] | { [key: string]: Json };
type Edit = { name: string; do: { source?: string; rule: string; on?: boolean; remove?: boolean }; changes: Record<string, Json> };

/** Without null members: one left out and one sent as null are the same to the hub. */
const plain = (v: Json): Json => Array.isArray(v) ? v.map(plain)
  : v && typeof v === "object" ? Object.fromEntries(Object.entries(v).filter(([, x]) => x !== null).map(([k, x]) => [k, plain(x)])) : v;

function changed(document: Json, changes: Record<string, Json>): Json {
  const out = structuredClone(document) as Record<string, Json>;
  for (const [path, value] of Object.entries(changes)) {
    const keys = path.split("/"), last = keys.pop()!;
    (keys.reduce((at, key) => at[key] as Record<string, Json>, out))[last] = value;
  }
  return plain(out);
}

let host: HTMLDivElement, root: Root;
let saved: Json[];
const flush = async () => { for (let i = 0; i < 6; i++) await act(async () => { await Promise.resolve(); }); };
const label = (key: string) => t(`settings-knowledge.${key}`);
const click = async (el: Element | null | undefined) => { expect(el).toBeTruthy(); await act(async () => (el as HTMLElement).click()); await flush(); };
const choose = async (source: string) => {
  const select = host.querySelector<HTMLSelectElement>("[data-source-override-select]")!;
  await act(async () => { select.value = source; select.dispatchEvent(new Event("change", { bubbles: true })); });
  await flush();
};

beforeEach(async () => {
  await initI18n("en");
  setToken("fixture-token");
  saved = [];
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const { pathname } = new URL(String(input), "http://localhost");
    if (init?.method === "PUT") saved.push(JSON.parse(String(init.body)) as Json);
    const body = pathname.endsWith("/kb/selection") ? saved.at(-1) ?? fixture.document : pathname.endsWith("/connectors") ? { connectors: [] } : null;
    return new Response(JSON.stringify(body ?? { error: "not found" }), { status: body ? 200 : 404 });
  }));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
  await act(async () => root.render(<KnowledgeSelectionEditor manager="assistant" owner={credentialOwner()} />));
  await flush();
});
afterEach(async () => { await act(async () => root.unmount()); host.remove(); vi.unstubAllGlobals(); });

it("lists the rules a source has of its own", async () => {
  const select = host.querySelector<HTMLSelectElement>("[data-source-override-select]")!;
  expect([...select.options].map((o) => o.value).filter(Boolean)).toEqual(fixture.source_rules.map((s) => s.source));
  for (const { source, rules } of fixture.source_rules) {
    await choose(source);
    expect([...host.querySelectorAll("[data-source-rule-reset]")].map((b) => b.getAttribute("data-source-rule-reset"))).toEqual(rules);
  }
});

it.each(fixture.edits as unknown as Edit[])("$name", async ({ do: edit, changes }) => {
  if (edit.source) await choose(edit.source);
  const row = host.querySelector(edit.source ? `[data-source-override-rule="${edit.source}/${edit.rule}"]` : `[data-selection-rule="messages/${edit.rule}"]`);
  await click(edit.remove ? row?.querySelector("[data-source-rule-reset]") : row?.querySelector('[role="switch"]'));
  await click([...host.querySelectorAll("button")].find((b) => b.textContent === label("save")));
  expect(saved).toHaveLength(1);
  expect(plain(saved[0])).toEqual(changed(fixture.document as unknown as Json, changes));
});
