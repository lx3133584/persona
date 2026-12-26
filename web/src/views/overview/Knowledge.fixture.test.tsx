// @vitest-environment jsdom
// Replays spec/fixtures/kb-recent/cases.json on Overview's Knowledge section: the number it says, and the newest three.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../../spec/fixtures/kb-recent/cases.json";
import { t } from "../../i18n";
import { Knowledge } from "./MorningSystem";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;
beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"], now: new Date(fixture.now) });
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

describe("Overview's Knowledge section (spec/fixtures/kb-recent)", () => {
  it.each(fixture.cases)("$name", async ({ lists, count, newest }) => {
    vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL) => {
      const kind = new URL(String(input), "http://hub").pathname.replace("/api/v1/kb/", "");
      const items = (lists as Record<string, unknown[]>)[kind];
      return Promise.resolve(new Response(JSON.stringify(items ? { items } : { error: "not found" }), { status: items ? 200 : 404, headers: { "Content-Type": "application/json" } }));
    }));
    await act(async () => root.render(<Knowledge />));
    const said = count ? t("overview-morning.kb_changed", { count }) : t("overview-morning.kb_quiet");
    await vi.waitFor(() => expect(host.textContent).toContain(said));
    const rows = [...host.querySelectorAll("a")].slice(1).map((a) => a.querySelector(".truncate")!.textContent);
    const name = (key: string) => Object.values(lists).flat().find((e) => `${e.kind}/${e.id}` === key)!.name;
    expect(rows).toEqual(newest.slice(0, 3).map(name));
  });
});
