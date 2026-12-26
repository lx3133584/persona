// @vitest-environment jsdom
// Every place that says a computer's state says what its card says: the computers of
// spec/fixtures/machine-status/cases.json (Machines.fixture.test.tsx replays their cards) that are not connected, on the
// Machines page's list, the computer's own page, the sidebar, the resource summary, the capability table, the home page
// and the tools that need it. One that comes back by itself is waited for and never called offline; one the hub gave up
// on, or that went away for another reason, is offline.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../spec/fixtures/machine-status/cases.json";
import { t } from "../i18n";
import { seedAgentsDisplay } from "../lib/agents-display";
import type { Machine, MachineMetrics, Session } from "../lib/types";

vi.hoisted(() => {
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver;
  window.matchMedia ??= ((query: string) => ({ matches: false, media: query, onchange: null, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, dispatchEvent: () => false })) as typeof window.matchMedia;
});

import { detectionText } from "../lib/engines";
import { capabilityRow, rankTargets } from "../lib/machine-capabilities";
import { machineDeployment } from "../lib/machine-deploy";
import { refresh, reset } from "../lib/store";
import { offlineLine } from "./Home";
import { Machines } from "./Machines";
import { FleetOverview } from "./machines/FleetOverview";
import { FileBrowserPanel } from "./machines/FileBrowserPanel";
import { MachineDetail } from "./machines/MachineDetail";
import { NetworkPanel } from "./machines/NetworkPanel";
import { fleetOf } from "./machines/ResourcesSummary";
import { ServicesPanel } from "./machines/ServicesPanel";
import { ToolchainPanel } from "./machines/ToolchainPanel";
import { DiscoveredToolsCard } from "./settings/DiscoveredToolsCard";
import { RuntimesCard } from "./settings/RuntimesCard";
import ReadOnlyAgentLine from "./shell/chat/ReadOnlyAgentLine";
import { Sidebar } from "./shell/navigation/Sidebar";
import { Computers } from "./overview/MorningSystem";
import { SpacePage } from "./SpacePage";
import { MachineTerminalEntry } from "./terminal/MachineTerminalEntry";
import { WorkspaceCard } from "./WorkspaceBoard";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

interface Card { name: string; machine: Machine; metrics?: MachineMetrics; want: { returning: boolean; concern: string | null } }
const cases = fixture as unknown as { now: string; cards: Card[] };
/** The computers that are not connected; one that waits to be confirmed says that instead. */
const away = cases.cards.filter((c) => !c.machine.online && c.want.concern !== "pending")
  .map((c, i) => ({ name: c.name, returning: c.want.returning, machine: { ...c.machine, id: `m${i}`, name: `Box ${String.fromCharCode(65 + i)}` } }));
const WAITS = /等待重连|等待这台电脑重新连接/;
/** What a place says of a computer: that it is offline, that it is waited for. */
const says = (text: string | null | undefined) => ({ offline: /离线/.test(text ?? ""), waited: WAITS.test(text ?? "") });
/** The page without the words that say why something can't be done, or can, while a computer is offline: those stay. */
const stateText = () => [t("agy-profiles.offline"), t("machines-allowedcomputerapps.scope")].reduce((text, line) => text.replace(line, ""), host.textContent!);
const wanted = (returning: boolean) => ({ offline: !returning, waited: returning });

let host: HTMLDivElement;
let root: Root;
let machines: Machine[] = [];
let sessions: Session[] = [];
let discovered: unknown[] = [];
let metrics: MachineMetrics[] = [];
const json = (body: unknown, status = 200) => Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }));
const hub = vi.fn((input: RequestInfo | URL) => {
  const path = new URL(String(input), "http://hub").pathname;
  if (path === "/api/v1/machines") return json({ machines });
  if (path === "/api/v1/sessions") return json({ sessions });
  if (path === "/api/v1/metrics") return json({ machines: metrics });
  if (path === "/api/v1/execution/discovered") return json({ version: 1, entries: [], tools: [], machines: discovered });
  return json({ error: "not found", code: "not_found" }, 404);
});
const flush = async () => {
  await act(async () => { await vi.dynamicImportSettled(); });
  for (let i = 0; i < 6; i++) await act(async () => { await new Promise((r) => setTimeout(r, 0)); });
};
const show = async (node: React.ReactNode) => {
  await act(async () => { await refresh(); });
  await act(async () => root.render(node));
  await flush();
};

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  reset();
  seedAgentsDisplay({ show_botmux: true, configured: true });
  machines = away.map((c) => c.machine);
  sessions = [];
  metrics = [];
  vi.stubGlobal("fetch", hub);
  history.replaceState(null, "", "/machines");
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});
afterEach(() => {
  act(() => root.unmount());
  host.remove();
  vi.unstubAllGlobals();
});

describe("a computer that is not connected, wherever its state is said", () => {
  it("has both kinds to tell apart", () => {
    expect(away.filter((c) => c.returning).length).toBeGreaterThan(3);
    expect(away.filter((c) => !c.returning).length).toBeGreaterThan(5);
  });

  it("on the Machines page: the tag by its name", async () => {
    await show(<Machines onToggleSidebar={() => {}} />);
    for (const { name, machine, returning } of away) {
      const heading = [...host.querySelectorAll("[data-machine-card] h2")].find((h) => h.textContent === machine.name)!;
      expect(says(heading.parentElement!.textContent), name).toEqual(wanted(returning));
    }
  });

  it("in the list beside one computer's page", async () => {
    history.replaceState(null, "", `/machines/${away[0]!.machine.id}`);
    await show(<Machines onToggleSidebar={() => {}} />);
    const rows = [...host.querySelectorAll<HTMLElement>("nav a")];
    for (const { name, machine, returning } of away) {
      expect(says(rows.find((r) => r.firstElementChild?.textContent === machine.name)?.textContent), name).toEqual(wanted(returning));
    }
  });

  it.each(away)("on its own page: $name", async ({ machine, returning }) => {
    machines = [{
      ...machine,
      engine: "herdr",
      engines: [{ id: "herdr", name: "herdr", available: true }],
      computer: { enabled: true, installed: true, set_up: true, ready: true },
      browser: { enabled: true, installed: true, set_up: true, ready: true },
      iphone: { enabled: true, installed: true },
    } as unknown as Machine];
    for (const subview of ["work", "monitoring", "storage", "services", "toolchain", "network", "diagnostics", "management"] as const) {
      await show(<MachineDetail key={subview} mid={machine.id} subview={subview} onToggleSidebar={() => {}} />);
      expect(says(stateText()), subview).toEqual(wanted(returning));
    }
  }, 20_000);

  it("one that waits to be confirmed says so on its own page and in the list beside it, not that it is online", async () => {
    const waiting = cases.cards.filter((c) => (c.want as { awaits_you?: boolean }).awaits_you);
    const online = cases.cards.filter((c) => c.machine.online && !waiting.includes(c)).slice(0, 1);
    expect(waiting).toHaveLength(1);
    machines = [...waiting, ...online].map((c, i) => ({ ...c.machine, id: `w${i}`, name: `Box ${i}` }));
    history.replaceState(null, "", "/machines/w0");
    for (const [i, said] of ["等你确认", "在线"].entries()) {
      const other = ["在线", "等你确认"][i]!;
      await show(<Machines onToggleSidebar={() => {}} />);
      const row = [...host.querySelectorAll<HTMLElement>("nav a")].find((r) => r.firstElementChild?.textContent === `Box ${i}`)!;
      expect(row.textContent).toContain(said);
      expect(row.textContent).not.toContain(other);
      await show(<MachineDetail key={i} mid={`w${i}`} subview="work" onToggleSidebar={() => {}} />);
      const title = [...host.querySelectorAll("h2")].find((h) => h.textContent === `Box ${i}`)!;
      expect(title.parentElement!.textContent).toContain(said);
      expect(title.parentElement!.textContent).not.toContain(other);
    }
  });

  it.each(["machine", "project"])("in the sidebar, by %s", async (grouping) => {
    localStorage.setItem("persona.agentGrouping", grouping);
    sessions = away.map((c, i) => ({ machine_id: c.machine.id, session_id: `s${i}`, title: `Work ${i}`, cwd: `/code/p${i}`, status: "idle", state: "idle", space_id: `sp${i}`, space_name: `p${i}`, slot_id: `t${i}` }) as Session);
    await show(<Sidebar route={{ name: "home" }} onSearch={() => {}} onNewAgent={() => {}} />);
    const block = host.querySelector<HTMLElement>("[data-sidebar-agents]")!;
    let found = 0;
    for (const { name, machine, returning } of away) {
      for (const row of [...block.querySelectorAll("button, a, [role=radio], [role=treeitem]")].filter((b) => b.textContent!.includes(machine.name))) {
        const said = says(row.textContent);
        if (!said.offline && !said.waited) continue;
        found++;
        expect(said, name).toEqual(wanted(returning));
      }
    }
    if (grouping === "machine") expect(found).toBeGreaterThanOrEqual(away.length);
    expect(block.textContent!.match(/离线/g)?.length ?? 0).toBeLessThanOrEqual(2 * away.filter((c) => !c.returning).length);
  });

  it("in the resource summary and the fleet table", async () => {
    const flagged = fleetOf(machines, []).exceptions;
    expect(flagged.map((e) => e.id).sort()).toEqual(machines.map((m) => m.id).sort());
    await show(<FleetOverview machines={machines} metrics={[]} onMachine={() => {}} />);
    for (const { name, machine, returning } of away) {
      expect(says(flagged.find((e) => e.id === machine.id) && [...host.querySelectorAll("[role=row], button")].find((r) => r.textContent!.includes(machine.name))?.textContent), name).toEqual(wanted(returning));
    }
  });

  it.each(away)("where a tool needs it: $name", async ({ machine, returning }) => {
    for (const [place, node] of Object.entries({
      files: <FileBrowserPanel key="files" machine={machine} />,
      network: <NetworkPanel key="network" machine={machine} />,
      services: <ServicesPanel key="services" machine={machine} />,
      toolchain: <ToolchainPanel key="toolchain" machine={machine} />,
      picked: <NetworkPanel key="picked" machines={[machine]} />,
      terminal: <MachineTerminalEntry key="terminal" target={{ mid: machine.id, cwd: "/code/app" }} machine={machine} canCreateSpace canOpenFolder retry={() => {}} />,
    })) {
      await show(node);
      expect(says(host.textContent), place).toEqual(wanted(returning));
    }
  });

  it.each(away)("where something of it is shown: $name", async ({ machine, returning }) => {
    const session = { machine_id: machine.id, session_id: "s1", title: "Draft", cwd: "/code/app", status: "idle", state: "idle", space_id: "w1", space_name: "app", slot_id: "w1:t1", read_only: true } as Session;
    sessions = [session];
    const on = { machine: machine.id, name: machine.name, online: false };
    discovered = [{ ...on, tools: [{ key: "k", machine: machine.id, machine_name: machine.name, online: false, launcher: "dsh", source: "dsh", source_kind: "runtime_socket", enabled: true }] }];
    for (const [place, node] of Object.entries({
      space: <SpacePage key="space" mid={machine.id} space="app" onToggleSidebar={() => {}} />,
      board: <WorkspaceCard key="board" card={{ id: "card", machine_id: machine.id, workspace_id: "w1", title: "Project", cwd: "/code/app", source: "directory", column_id: "review", pinned: true, archived: false }} machine={machine} sessions={[]} onOpen={() => {}} onMenu={() => {}} />,
      conversation: <ReadOnlyAgentLine key="conversation" session={session} onResumed={() => {}} />,
      engines: <RuntimesCard key="engines" catalog={{ runtimes: [{ runtime: "codex", protocols: ["openai_responses"] }], channels: [], machines: [{ ...on, known: true, runtimes: ["codex"] }] }} />,
      tools: <DiscoveredToolsCard key="tools" />,
    })) {
      await show(node);
      expect(says(host.textContent), place).toEqual(wanted(returning));
    }
  });

  it("on the home page's list of computers", async () => {
    await show(<Computers machines={machines} offlineText={offlineLine} />);
    for (const { name, machine, returning } of away) {
      const row = [...host.querySelectorAll("button, a")].find((r) => r.textContent!.includes(machine.name));
      expect(row, name).toBeTruthy();
      expect(WAITS.test(row!.textContent!), name).toBe(returning);
      if (returning) expect(row!.textContent, name).not.toContain("离线");
    }
  });

  it("in the words the home page, the update strip and the engine rows take", () => {
    for (const { name, machine, returning } of away) {
      expect(says(machineDeployment({ ...machine, kind: "link", can_deploy: true }).reason), `update: ${name}`).toEqual(wanted(returning));
      expect(says(detectionText("herdr", machine)), `engine: ${name}`).toEqual(wanted(returning));
      expect(WAITS.test(offlineLine(machine)), `home: ${name}`).toBe(returning);
      if (returning) expect(offlineLine(machine), name).not.toContain("离线");
    }
  });

  it("is no place to hand work to until it is back, whichever it is", () => {
    const source = { id: "from", name: "From", online: true } as Machine;
    for (const { name, machine, returning } of away) {
      expect(capabilityRow({ machine, machines: [machine] }).presence, name).toBe(returning ? "returning" : "offline");
      expect(rankTargets(source, [{ machine }])[0]!.eligible, name).toBe(false);
    }
  });
});

describe("a computer that is connected and stopped sending values", () => {
  const card = cases.cards.find((c) => c.name === "it is online and its values stopped at 95% CPU")!;
  const machine: Machine = { ...card.machine, id: "stopped", name: "Box" };

  it.each([false, true])("is not said to do now what it did last (it sends them: %s)", async (online) => {
    const x: MachineMetrics = { ...card.metrics!, machine_id: "stopped", online, latest: { ...card.metrics!.latest!, disk_used: 9e11, disk_total: 1e12 } };
    machines = [machine];
    metrics = [x];
    await show(<FleetOverview machines={machines} metrics={metrics} onMachine={() => {}} />);
    const row = [...host.querySelectorAll("[role=row], button")].find((r) => r.textContent!.includes("Box"))!.textContent!;
    expect(row).not.toContain("离线");
    expect(row.includes("95%")).toBe(online);
    await show(<Computers machines={machines} offlineText={offlineLine} />);
    expect(host.textContent!.includes("95%")).toBe(online);
    expect(capabilityRow({ machine, machines, metrics: x }).diskFree).toBe(online ? 1e11 : undefined);
  });
});
