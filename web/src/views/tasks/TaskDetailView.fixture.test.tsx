// @vitest-environment jsdom
// Replays spec/fixtures/task-detail/cases.json on the task's page: which linked Agents are still there and what each says,
// whether Hand to Agent is offered, whether the page says that the question was put off, and whether it has Show now. The
// Apple app's task pages replay the same file (TaskDetailFixtureTests.swift).
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../../spec/fixtures/task-detail/cases.json";
import { clearTaskCache, type TaskDetailsResponse } from "../../features/tasks";
import { settleRosterDefault } from "../../lib/manager-choice";
import { setRoster, type Manager } from "../../lib/managers";
import { stateName } from "../../lib/state-labels";
import { getState, reset, upsertSession } from "../../lib/store";
import { makeSessionLookup, type TodoAgent } from "../../lib/todos";
import type { AgentState, Interaction, Session } from "../../lib/types";
import { TaskDetailView } from "./TaskDetailView";
import { primaryActiveAgent, splitLinkedAgents } from "./task-linked-agents";

vi.hoisted(() => {
  window.matchMedia ??= ((query: string) => ({
    matches: false, media: query, onchange: null, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, dispatchEvent: () => false,
  })) as typeof window.matchMedia;
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

type AgentsCase = {
  name: string; task: { phase: string; done_at?: string; agents: TodoAgent[] }; sessions: Session[]; cards?: Interaction[];
  active: { session_id: string; state: AgentState }[]; past: string[]; first: string | null; hand_over: boolean;
};
type LaterCase = { name: string; task: { decision_later?: { round_at: string; receipt: string } }; shows: boolean };
type ShowNowCase = { name: string; features: string[]; managers: Manager[]; offers: boolean };
const agentsCases = fixture.agents as unknown as AgentsCase[];
const laterCases = fixture.later as unknown as LaterCase[];
const showNowCases = fixture.show_now as unknown as ShowNowCase[];

let host: HTMLDivElement;
let root: Root;
let restored: unknown[];

beforeEach(() => {
  reset();
  clearTaskCache();
  settleRosterDefault();
  setRoster({ default: "assistant", managers: [{ id: "assistant", name: "Home", online: true, tasks_contracts_v1: true, tasks_write_routes_v1: true, tasks_decision_later_v1: true }] });
  restored = [];
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  setRoster(null);
  clearTaskCache();
  vi.unstubAllGlobals();
});

async function open(task: object) {
  vi.stubGlobal("fetch", vi.fn(async (input: string, init?: RequestInit) => {
    const { pathname } = new URL(input, location.origin);
    if (pathname === "/api/v1/tasks/t1/decision-later" && init?.method === "DELETE") {
      restored.push(JSON.parse(String(init.body)));
      return new Response(null, { status: 204 });
    }
    if (pathname !== "/api/v1/tasks/t1") return Response.json({});
    const now = restored.length ? { ...task, decision_later: undefined } : task;
    return Response.json({
      task: { id: "t1", manager: "assistant", title: "T", notes: "", phase: "needs_you", created_at: "2026-12-25T07:00:00Z", updated_at: "2026-12-25T07:00:00Z", done_at: null, quiet: false, agents: [], ...now },
      criteria: [], rounds: [], decisions: [], links: [], gates: [], handoffs: [],
    } as unknown as TaskDetailsResponse);
  }));
  act(() => root.render(<TaskDetailView taskId="t1" manager="assistant" canWrite />));
  await flush();
}

const flush = async () => { for (let i = 0; i < 12; i++) await act(async () => { await Promise.resolve(); }); };
const find = (id: string) => host.querySelector<HTMLElement>(`[data-testid="${id}"]`);
const rows = (active: boolean) => [...host.querySelectorAll<HTMLElement>(`[data-testid="task-agent-row"][data-agent-active="${active}"]`)];

describe("the linked Agents on a task's page", () => {
  it.each(agentsCases)("$name", async (c) => {
    c.sessions.forEach((s) => upsertSession(s));
    Object.assign(getState(), { interactions: c.cards ?? [] });
    await open(c.task);
    const title = (id: string) => c.task.agents.find((a) => a.session_id === id)!.title!;
    const active = rows(true);
    expect(active.length).toBe(c.active.length);
    c.active.forEach(({ session_id, state }, i) => {
      expect(active[i].textContent).toContain(title(session_id));
      expect(active[i].querySelector(".tasks-core-pill")!.textContent).toBe(stateName(state));
    });
    const past = rows(false);
    expect(past.length).toBe(c.past.length);
    c.past.forEach((id, i) => expect(past[i].textContent).toContain(title(id)));
    expect(Boolean(find("task-hand-over"))).toBe(c.hand_over);
    // Open and Hand to Agent take turns in the header of an open task
    expect(Boolean(find("task-open-active-agent"))).toBe(!c.task.done_at && !c.hand_over);

    // the page has no archived sessions either
    const lookup = makeSessionLookup(c.sessions.filter((s) => !s.archived), c.cards);
    expect(primaryActiveAgent(splitLinkedAgents(c.task.agents, c.task.done_at, lookup).activeAgents)?.session_id ?? null).toBe(c.first);
  });
});

describe("a question put off, on its task's page", () => {
  it.each(laterCases)("$name", async (c) => {
    await open(c.task);
    const notice = find("decision-later-notice");
    expect(Boolean(notice)).toBe(c.shows);
    if (!notice) return;
    await act(async () => notice.querySelector("button")!.click());
    await flush();
    expect(restored).toEqual([{ round_at: c.task.decision_later!.round_at, receipt: c.task.decision_later!.receipt }]);
    expect(find("decision-later-notice")).toBeNull();
  });

  it.each(showNowCases)("Show now: $name", async (c) => {
    setRoster({ default: "assistant", managers: c.managers });
    Object.assign(getState(), { features: c.features });
    await open(laterCases[0].task);
    expect(Boolean(find("decision-later-notice")!.querySelector("button"))).toBe(c.offers);
  });
});
