// @vitest-environment jsdom
// What the Agents list is grouped by on a device that never chose (spec/fixtures/sort/default_grouping.json). The iPhone
// replays the same cases (apple/PersonaTests/DefaultGroupingFixtureTests.swift).
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
vi.hoisted(() => {
  const g = globalThis as Record<string, unknown>;
  g.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} };
  g.matchMedia = (q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} });
});
import fixture from "../../../../spec/fixtures/sort/default_grouping.json";
import { AGENT_GROUPINGS } from "../../lib/agent-groups";
import { seedAgentsDisplay } from "../../lib/agents-display";
import { setToken } from "../../lib/api";
import { reset } from "../../lib/store";
import { LocalAgentsTab } from "./LocalAgentsTab";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

beforeEach(() => {
  localStorage.clear();
  reset();
  setToken("default-grouping-fixture");
  vi.stubGlobal("fetch", vi.fn(() => Promise.resolve(new Response("{}"))));
});
afterEach(() => {
  document.body.replaceChildren();
  vi.unstubAllGlobals();
  reset();
  localStorage.clear();
});

describe("spec/fixtures/sort/default_grouping.json", () => {
  it("is the agents_default_grouping operation", () => expect(fixture.operation).toBe("agents_default_grouping"));
  it.each(fixture.cases.map((c) => [c.name, c] as const))("%s", async (_name, c) => {
    seedAgentsDisplay({ show_botmux: true, configured: true, ...(c.input.hub === null ? {} : { grouping: c.input.hub }) });
    const host = document.createElement("div");
    document.body.append(host);
    const root = createRoot(host);
    await act(async () => {
      root.render(<LocalAgentsTab reg={() => () => {}} hover={() => {}} activeKey="" go={() => () => {}} onNewAgent={() => {}} hubUnreachable={false}
        localOnly={{ includeDispatched: true, onToggleIncludeDispatched: () => {}, dispatchedKeys: new Set() }} />);
      await Promise.resolve();
    });
    // The title row's grouping button names the one in use.
    const shown = AGENT_GROUPINGS.filter((g) => host.querySelector(`button[aria-label$=": ${g.label}"]`)).map((g) => g.key);
    await act(async () => root.unmount());
    expect(shown).toEqual([c.expected.grouping]);
  });
});
