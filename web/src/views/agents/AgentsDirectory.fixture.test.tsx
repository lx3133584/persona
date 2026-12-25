// @vitest-environment jsdom
// Replays spec/fixtures/agent-directory/stopped.json: which stopped agents the directory lists while nothing runs, and in
// which order. The Apple apps replay the same file (AgentDirectoryFixtureTests.swift).
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../../spec/fixtures/agent-directory/stopped.json";
import { chooseManager, resetManagerChoice } from "../../lib/manager-choice";
import { resetRoster, setRoster, type ManagerList } from "../../lib/managers";
import { getState } from "../../lib/store";
import type { Session } from "../../lib/types";
import { AgentsDirectory } from "./AgentsDirectory";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;

beforeEach(() => {
  vi.stubGlobal("fetch", vi.fn(() => Promise.resolve(new Response("{}"))));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  Object.assign(getState(), { loaded: false, machines: [], sessions: {}, interactions: [] });
  resetRoster();
  resetManagerChoice();
  vi.unstubAllGlobals();
});

describe("AgentsDirectory with nothing running (spec/fixtures/agent-directory/stopped.json)", () => {
  it.each(fixture.cases.map((c) => [c.name, c] as const))("%s", (_name, c) => {
    const sessions: Record<string, Session[]> = {};
    for (const s of c.sessions as unknown as Session[]) (sessions[s.machine_id] ??= []).push(s);
    Object.assign(getState(), {
      loaded: true, features: [], interactions: c.interactions ?? [], launches: {}, sessions,
      machines: [{ id: "studio", name: "Studio", online: true }, { id: "laptop", name: "Laptop", online: true }],
    });
    if (c.roster) {
      setRoster(c.roster as ManagerList);
      chooseManager(c.current);
    }
    act(() => root.render(<AgentsDirectory route={{ name: "agents" }} onNewAgent={() => {}} />));
    const rows = [...host.querySelectorAll("[data-agent-directory-row]")].map((el) => el.getAttribute("data-agent-directory-row"));
    expect(rows).toEqual(c.listed);
  });
});
