// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../spec/fixtures/counts/badges.json";
import { currentCountsHub, type KeptCountsViews } from "./counts-view";
import { useManagerBadges } from "./manager-attention";
import { resetRoster, setRoster, type ManagerList } from "./managers";
import { getState, reset } from "./store";
import type { Interaction, Session } from "./types";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

// The number beside each assistant (spec/fixtures/counts/README.md, "badges.json"); the iPhone replays the same cases in
// apple/PersonaTests/NavigationCountsTests.swift, with its app icon.
describe("the assistant switcher (spec/fixtures/counts/badges.json)", () => {
  let host: HTMLDivElement;
  let root: Root;
  let badges: Record<string, number>;
  function Probe() {
    badges = useManagerBadges();
    return null;
  }

  beforeEach(() => {
    vi.stubGlobal("fetch", vi.fn(() => new Promise(() => {})));
    host = document.createElement("div");
    root = createRoot(host);
  });
  afterEach(async () => {
    await act(async () => root.unmount());
    reset();
    resetRoster();
    vi.unstubAllGlobals();
    localStorage.clear();
  });

  it.each(fixture.cases.map((c) => [c.name, c] as const))("%s", async (_name, c) => {
    const roster = c.input.roster as ManagerList;
    const sessions: Record<string, Session[]> = {};
    for (const s of c.input.sessions as Session[]) (sessions[s.machine_id] ??= []).push(s);
    setRoster(roster);
    Object.assign(getState(), {
      features: (c.input as { features?: string[] }).features ?? ["counts_view"], loaded: true, sessions, sessionSummaries: [],
      interactions: c.input.interactions as unknown as Interaction[],
      countsViews: { [currentCountsHub()]: c.input.views } as unknown as KeptCountsViews,
    });
    await act(async () => { root.render(<Probe />); });
    expect(Object.fromEntries(Object.entries(badges).filter(([, n]) => n > 0))).toEqual(c.expected.switcher);
  });
});
