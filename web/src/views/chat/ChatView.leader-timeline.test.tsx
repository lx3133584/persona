// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { readFileSync } from "node:fs";
import { initI18n } from "../../i18n";
import { setToken } from "../../lib/api";
import type { ConversationSwitchState } from "../../lib/conversation-switch";
import { receiveFeedItems, type FeedItem } from "../../lib/feed";
import { applyCompleteSessions, getState, patchAssistant, reset } from "../../lib/store";
import type { Item, Session } from "../../lib/types";
import type { PublicPlacements } from "../../lib/ui-placements-client";
import {
  uIPlacementID,
  uIPlacementManagerID,
  uIPlacementRegionID,
  uIPlacementRevision,
  uIPlacementScope,
  type UIPlacementEntry,
  type UIPlacementVisibility,
} from "../../lib/ui-placements-wire";
import {
  CONVERSATION_CHROME_REGION,
  CONVERSATION_GOAL_BAR,
  CONVERSATION_LEADER_TIMELINE,
  CONVERSATION_NAV_RAIL,
  CONVERSATION_PINNED_ANCHOR_BAR,
  CONVERSATION_QUEUE_STRIP,
  CONVERSATION_RELATION_BAR,
  CONVERSATION_RUNNING_STATUS_BAR,
  CONVERSATION_TOPICS_BAR,
} from "./conversation-chrome-placements";
import { forgetExpanded } from "./expanded";

await initI18n("en");

vi.hoisted(() => {
  const g = globalThis as Record<string, unknown>;
  g.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
  g.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  g.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} takeRecords() { return []; } };
});

const placementState = vi.hoisted(() => ({
  snapshot: undefined as PublicPlacements | undefined,
  listeners: new Set<() => void>(),
}));
vi.mock("../../lib/ui-placements-client", async (load) => {
  const actual = await load<typeof import("../../lib/ui-placements-client")>();
  const { useSyncExternalStore } = await import("react");
  const subscribe = (listener: () => void) => {
    placementState.listeners.add(listener);
    return () => { placementState.listeners.delete(listener); };
  };
  return {
    ...actual,
    usePublicUIPlacements: () => useSyncExternalStore(subscribe, () => placementState.snapshot, () => placementState.snapshot),
    usePublicUIPlacementsReadOnly: () => undefined,
  };
});

const transcript = vi.hoisted(() => ({ items: [] as Item[], hasMore: false, reload: vi.fn() }));
const switchState = vi.hoisted(() => ({
  fn: vi.fn<() => Promise<ConversationSwitchState>>(async () => ({ enabled: false, epoch: 1 })),
}));
vi.mock("../../lib/conversation-switch", async (load) => ({
  ...await load<typeof import("../../lib/conversation-switch")>(),
  conversationSwitchState: () => switchState.fn(),
}));
vi.mock("./useTranscript", () => ({
  useTranscript: () => ({
    items: transcript.items, loading: false, firstRead: true, error: "", hasMore: transcript.hasMore,
    streaming: "", history: "leader-history", reload: transcript.reload, loadEarlier: vi.fn(), expandFold: vi.fn(),
  }),
}));
const toasted = vi.hoisted(() => vi.fn());
vi.mock("../../ui/atoms", async (load) => ({ ...await load<typeof import("../../ui/atoms")>(), toast: toasted }));
vi.mock("../shell/chat/Composer", async (load) => ({ ...await load<typeof import("../shell/chat/Composer")>(), Composer: () => null }));
vi.mock("../../lib/panel", async (load) => ({ ...await load<typeof import("../../lib/panel")>(), usePanel: () => null }));
vi.mock("../assistant/Persona", () => ({ usePersona: () => ({ name: "Persona" }) }));

const { ChatView, Header } = await import("../shell/chat/ChatView");
const { ReadOnlyChatView } = await import("./ReadOnlyChatView");
const MID = "hub";
const SID = "direction-leader";
const OTHER = "other-direction-leader";
const NORMAL = "s1";
const row: Session = { machine_id: MID, session_id: SID, title: "Direction", cwd: "/example", status: "idle", state: "idle", assistant: true };
const otherRow: Session = { ...row, session_id: OTHER, title: "Other direction" };
const normalRow: Session = { ...row, session_id: NORMAL, title: "Regular chat" };
const at = "2026-12-15T12:00:00Z";
const routine: Item = {
  id: "routine#0", seq: 1, ts: at, role: "user", kind: "text", text: "Routine scheduled input",
  injected: { kind: "followup", state: "daily", title: "Routine check", line: "Routine check started" },
  source: { kind: "patrol", title: "Routine check" },
};
const routineAnswer: Item = { id: "routine-answer#0", seq: 2, ts: at, role: "assistant", kind: "text", text: "Routine answer remains reachable" };
const sourceOnlyWarning: Item = {
  id: "source-only#0", seq: 3, ts: at, role: "user", kind: "text", text: "Historical event with unknown severity",
  source: { kind: "extension", title: "Legacy monitor" },
};

const owner = { kind: "hub_public" as const, hub_scope: "test-hub", manager_id: uIPlacementManagerID("assistant") };
const webEntry = (id: string, visibility: UIPlacementVisibility): UIPlacementEntry => ({
  id: uIPlacementID(id), visibility, binding: { hosts: ["web"] },
});

function makeChromePlacements(
  mode: "unadopted" | "hidden" | "pinned" | "old-hub",
): PublicPlacements {
  const region_id = uIPlacementRegionID(CONVERSATION_CHROME_REGION);
  if (mode === "old-hub") {
    return {
      layout: { owner, revision: uIPlacementRevision("rev-old"), baseline: [], overrides: [] },
      recommendation: { digest: "digest-old", baseline: [] },
    };
  }
  const baseEntries = [
    webEntry(CONVERSATION_NAV_RAIL, "pinned"),
    webEntry(CONVERSATION_RELATION_BAR, "pinned"),
    webEntry(CONVERSATION_TOPICS_BAR, "pinned"),
    webEntry(CONVERSATION_PINNED_ANCHOR_BAR, "pinned"),
    webEntry(CONVERSATION_GOAL_BAR, "pinned"),
    webEntry(CONVERSATION_RUNNING_STATUS_BAR, "pinned"),
    webEntry(CONVERSATION_QUEUE_STRIP, "pinned"),
    ...(mode === "unadopted" ? [] : [webEntry(CONVERSATION_LEADER_TIMELINE, "hidden")]),
  ];
  return {
    layout: {
      owner,
      revision: uIPlacementRevision(`rev-${mode}`),
      baseline: [{ scope: uIPlacementScope("global"), region_id, entries: baseEntries }],
      overrides: mode === "pinned"
        ? [{ scope: uIPlacementScope("web:regular"), region_id, entries: [{ id: uIPlacementID(CONVERSATION_LEADER_TIMELINE), visibility: "pinned" }] }]
        : [],
    },
    recommendation: {
      digest: "digest-chrome",
      baseline: [{ scope: uIPlacementScope("global"), region_id, entries: [...baseEntries, ...(mode === "unadopted" ? [webEntry(CONVERSATION_LEADER_TIMELINE, "hidden")] : [])] }],
    },
  };
}

function setPlacements(next: PublicPlacements | undefined) {
  placementState.snapshot = next;
  placementState.listeners.forEach((listener) => listener());
}

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
let host: HTMLDivElement;
let root: Root;

beforeEach(() => {
  setToken("");
  localStorage.clear();
  forgetExpanded();
  Object.assign(transcript, { items: [], hasMore: false });
  transcript.reload.mockReset();
  toasted.mockReset();
  switchState.fn.mockReset().mockResolvedValue({ enabled: false, epoch: 1 });
  placementState.snapshot = undefined;
  reset();
  Object.assign(getState(), {
    loaded: true,
    assistant: { machine_id: MID, main: "main-chat", leaders: [SID, OTHER], conversations: [row, otherRow, normalRow] },
  });
  applyCompleteSessions([row, otherRow, normalRow]);
  history.replaceState(null, "", `/persona/${SID}`);
  vi.stubGlobal("fetch", vi.fn(async () => Response.json({})));
  vi.stubGlobal("CSS", { escape: (text: string) => text });
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
  history.replaceState(null, "", "/");
  reset();
  forgetExpanded();
  setToken("");
  localStorage.clear();
  vi.unstubAllGlobals();
});

async function open(embedded = false, sid = SID) {
  history.replaceState(null, "", `/persona/${sid}`);
  await act(async () => { root.render(<ChatView mid={MID} sid={sid} assistant embedded={embedded} />); });
  for (let i = 0; i < 6; i++) await act(async () => { await vi.dynamicImportSettled(); });
}

async function openMenu() {
  const more = host.querySelector<HTMLButtonElement>('header button[aria-label="More actions"]');
  expect(more).not.toBeNull();
  await act(async () => { more!.click(); });
  for (let i = 0; i < 6; i++) await act(async () => { await vi.dynamicImportSettled(); });
  const menu = document.body.querySelector<HTMLElement>('[role="menu"]');
  expect(menu).not.toBeNull();
  return menu!;
}

function menuRow(menu: HTMLElement, text: string) {
  return [...menu.querySelectorAll<HTMLButtonElement>('[role="menuitem"], [role="menuitemradio"], [role="menuitemcheckbox"]')]
    .find((el) => el.textContent?.trim() === text);
}

describe("ChatView leader timeline governance (#33369)", () => {
  it.each([
    ["cold start (undefined placements)", undefined, false],
    ["fresh install (default hidden)", makeChromePlacements("hidden"), false],
    ["upgrade without adoption", makeChromePlacements("unadopted"), false],
    ["old hub without chrome bucket", makeChromePlacements("old-hub"), false],
    ["embedded pane default hidden", makeChromePlacements("hidden"), true],
    ["embedded pane cold start", undefined, true],
    ["embedded pane upgrade without adoption", makeChromePlacements("unadopted"), true],
    ["embedded pane on an old hub", makeChromePlacements("old-hub"), true],
  ] as const)("stays in legacy mode with no bar, no compactAutomated, and no leader-only fold on %s", async (_label, snap, embedded) => {
    setPlacements(snap);
    // Pre-existing localStorage preference must NOT opt in the feature by itself.
    const modeKey = `persona.leaderTimelineMode:${MID}/${SID}`;
    localStorage.setItem(modeKey, "full");
    transcript.items = [routine, routineAnswer];
    await open(embedded);

    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    expect(host.querySelector('[data-compact-automated="true"]')).toBeNull();
    expect(host.querySelector("[data-background-fold-group]")).toBeNull();
    expect(host.textContent).toContain(routineAnswer.text);
    // Stored preference stays intact for when the user explicitly opts in later.
    expect(localStorage.getItem(modeKey)).toBe("full");
  });

  it("shows LeaderTimelineBar in both full-page and embedded views once explicitly pinned, and cleanly returns to legacy when hidden again", async () => {
    transcript.items = [routine, routineAnswer];
    const modeKey = `persona.leaderTimelineMode:${MID}/${SID}`;
    localStorage.setItem(modeKey, "full");

    // 1. Default hidden -> legacy mode in main view
    setPlacements(makeChromePlacements("hidden"));
    await open(false);
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    expect(host.querySelector('[data-compact-automated="true"]')).toBeNull();

    // 2. Explicitly pin core/conversation.leader-timeline -> restores saved "full" mode immediately
    await act(async () => { setPlacements(makeChromePlacements("pinned")); });
    for (let i = 0; i < 4; i++) await act(async () => { await vi.dynamicImportSettled(); });
    const bar = host.querySelector('[data-testid="leader-timeline-bar"]');
    expect(bar).not.toBeNull();
    expect(bar?.getAttribute("data-leader-view-mode")).toBe("full");
    expect(host.querySelector('[data-compact-automated="true"]')).not.toBeNull();
    expect(host.textContent).toContain(routineAnswer.text);

    // 3. Switch to Focused -> folds routine patrol round
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-view-focused"]')!.click(); });
    expect(bar?.getAttribute("data-leader-view-mode")).toBe("focused");
    expect(host.querySelector("[data-background-fold-group]")).not.toBeNull();
    expect(host.textContent).not.toContain(routineAnswer.text);
    expect(localStorage.getItem(modeKey)).toBe("focused");

    // 4. Turn placement back to hidden -> returns cleanly to legacy mode (no bar, no compactAutomated, no leader-only fold)
    await act(async () => { setPlacements(makeChromePlacements("hidden")); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    expect(host.querySelector('[data-compact-automated="true"]')).toBeNull();
    expect(host.querySelector("[data-background-fold-group]")).toBeNull();
    expect(host.textContent).toContain(routineAnswer.text);
    // Saved preference survives disable
    expect(localStorage.getItem(modeKey)).toBe("focused");

    // 5. Same behavior in embedded view when explicitly enabled
    await act(async () => { setPlacements(makeChromePlacements("pinned")); });
    await open(true);
    const embeddedBar = host.querySelector('[data-testid="leader-timeline-bar"]');
    expect(embeddedBar).not.toBeNull();
    expect(embeddedBar?.getAttribute("data-leader-view-mode")).toBe("focused");
    expect(host.querySelector("[data-background-fold-group]")).not.toBeNull();
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-view-full"]')!.click(); });
    expect(embeddedBar?.getAttribute("data-leader-view-mode")).toBe("full");
    expect(host.querySelector("[data-background-fold-group]")).toBeNull();
    expect(host.textContent).toContain(routineAnswer.text);
  });

  it.each([false, true])("drops Full log strips on a live downgrade and restores the saved choice only on opt-in (embedded=%s)", async (embedded) => {
    transcript.items = [routine, routineAnswer];
    setPlacements(makeChromePlacements("pinned"));
    await open(embedded);
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-view-full"]')!.click(); });
    for (const mode of ["old-hub", "unadopted", "hidden"] as const) {
      expect(host.querySelector('[data-compact-automated="true"]')).not.toBeNull();
      await act(async () => { setPlacements(makeChromePlacements(mode)); });
      expect(host.querySelector("[data-compact-automated], [data-background-fold-group], [data-leader-view-mode]")).toBeNull();
      expect(host.textContent).toContain(routineAnswer.text);
      await act(async () => { setPlacements(makeChromePlacements("pinned")); });
      expect(host.querySelector("[data-leader-view-mode]")?.getAttribute("data-leader-view-mode")).toBe("full");
    }
  });

  it.each([false, true])("keeps main chat folding under push grading even if the main ID is also listed as a leader (grading=%s)", async (grading) => {
    patchAssistant({ main: SID });
    Object.assign(getState(), { pushGrading: grading });
    transcript.items = [{ ...routine, source: { ...routine.source!, push: "asked" } }, routineAnswer];
    localStorage.setItem(`persona.leaderTimelineMode:${MID}/${SID}`, "full");
    setPlacements(makeChromePlacements("pinned"));
    await open();
    for (const mode of ["pinned", "hidden", "old-hub"] as const) {
      await act(async () => { setPlacements(makeChromePlacements(mode)); });
      expect(host.querySelector("[data-compact-automated], [data-leader-view-mode]")).toBeNull();
      expect(Boolean(host.querySelector("[data-background-fold-group]"))).toBe(grading);
    }
  });

  it("keeps read-only history in its original view even with a saved Full log preference", async () => {
    transcript.items = [routine, routineAnswer];
    localStorage.setItem(`persona.leaderTimelineMode:${MID}/${SID}`, "full");
    await act(async () => { root.render(<ReadOnlyChatView mid={MID} sid={SID} onToggleSidebar={vi.fn()} />); });
    for (const mode of ["hidden", "unadopted", "old-hub", "pinned", "hidden"] as const) {
      await act(async () => { setPlacements(makeChromePlacements(mode)); });
      expect(host.querySelector("[data-chat-readonly]")).not.toBeNull();
      expect(host.querySelector("[data-compact-automated], [data-background-fold-group], [data-leader-view-mode]")).toBeNull();
      expect(host.textContent).toContain(routineAnswer.text);
    }
  });

  it.each([false, true])("leaves no bar for an empty or withdrawn transcript even when pinned (embedded=%s)", async (embedded) => {
    setPlacements(makeChromePlacements("pinned"));
    await open(embedded);
    const pane = host.querySelector("[data-chat-pane]")!.closest(".session-workspace")!;
    const siblings = () => [...pane.parentElement!.children];
    const initial = siblings();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();

    transcript.items = [{ ...routine, withdrawn: true }];
    await open(embedded);
    expect(siblings()).toEqual(initial);

    transcript.items = [routine, routineAnswer];
    await open(embedded);
    const bar = host.querySelector('[data-testid="leader-timeline-bar"]');
    expect(bar?.nextElementSibling).toBe(pane);
    expect(siblings()).toHaveLength(initial.length + 1);
    await act(async () => { setPlacements(makeChromePlacements("hidden")); });
    expect(siblings()).toEqual(initial);
  });

  it("isolates and restores each leader conversation's view choice when enabled", async () => {
    setPlacements(makeChromePlacements("pinned"));
    transcript.items = [routine, routineAnswer];
    await open();
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-view-full"]')!.click(); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')?.getAttribute("data-leader-view-mode")).toBe("full");
    await open(false, OTHER);
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')?.getAttribute("data-leader-view-mode")).toBe("focused");
    await open();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')?.getAttribute("data-leader-view-mode")).toBe("full");
  });

  it("counts a fail-visible automated row as attention, not as folded or an empty focused view when enabled", async () => {
    setPlacements(makeChromePlacements("pinned"));
    transcript.items = [sourceOnlyWarning];
    await open();
    expect(host.querySelector('[data-testid="leader-timeline-status"]')?.textContent).toBe("Showing 1 attention event");
    expect(host.querySelector('[data-testid="leader-only-folded-hint"]')).toBeNull();
    expect(host.textContent).toContain("Legacy monitor");
  });

  it("hides the switch bar when the owner Labs setting is on but keeps the fold summary expandable", async () => {
    setPlacements(makeChromePlacements("pinned"));
    transcript.items = [routine, routineAnswer];
    await open();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).not.toBeNull();
    await act(async () => { patchAssistant({ hide_leader_view_bar: true }); });
    await vi.dynamicImportSettled();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    const group = host.querySelector("[data-background-fold-group]");
    expect(group).not.toBeNull();
    expect(group?.getAttribute("data-background-fold-state")).toBe("collapsed");
    expect(host.textContent).not.toContain(routineAnswer.text);
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="background-fold-toggle"]')!.click(); });
    expect(host.querySelector("[data-background-fold-group]")?.getAttribute("data-background-fold-state")).toBe("expanded");
    expect(host.querySelectorAll("[data-background-fold-item]").length).toBeGreaterThan(0);
  });

  it("stays Focused when the bar is hidden even if Full log was remembered", async () => {
    setPlacements(makeChromePlacements("pinned"));
    transcript.items = [routine, routineAnswer];
    await open();
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-view-full"]')!.click(); });
    expect(host.querySelector("[data-background-fold-group]")).toBeNull();
    expect(host.textContent).toContain(routineAnswer.text);
    await act(async () => { patchAssistant({ hide_leader_view_bar: true }); });
    await vi.dynamicImportSettled();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    const group = host.querySelector("[data-background-fold-group]");
    expect(group).not.toBeNull();
    expect(group?.getAttribute("data-background-fold-state")).toBe("collapsed");
    expect(host.textContent).not.toContain(routineAnswer.text);
    await act(async () => { patchAssistant({ hide_leader_view_bar: false }); });
    await act(async () => { await vi.dynamicImportSettled(); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')?.getAttribute("data-leader-view-mode")).toBe("full");
    expect(host.textContent).toContain(routineAnswer.text);
  });

  it.each([false, true])("keeps the hide-bar preference subordinate to placement opt-in (embedded=%s)", async (embedded) => {
    transcript.items = [routine, routineAnswer];
    patchAssistant({ hide_leader_view_bar: true });
    setPlacements(makeChromePlacements("unadopted"));
    await open(embedded);
    const expectLegacy = () => {
      expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
      expect(host.querySelector('[data-compact-automated="true"]')).toBeNull();
      expect(host.querySelector("[data-background-fold-group]")).toBeNull();
      expect(host.textContent).toContain(routineAnswer.text);
    };
    expectLegacy();
    await act(async () => { setPlacements(makeChromePlacements("pinned")); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    expect(host.querySelector("[data-background-fold-group]")).not.toBeNull();
    await act(async () => { setPlacements(makeChromePlacements("hidden")); });
    expectLegacy();
  });

  it("dismisses the bar, keeps inline folds usable, remembers the choice, and restores or switches views from the header menu", async () => {
    setPlacements(makeChromePlacements("pinned"));
    transcript.items = [routine, routineAnswer];
    await open();
    const dismiss = host.querySelector<HTMLButtonElement>('[data-testid="leader-timeline-dismiss"]');
    expect(dismiss).not.toBeNull();
    expect(dismiss?.classList.contains("touch-hit")).toBe(true);
    expect(dismiss?.getAttribute("aria-label")).toBe("Hide view bar");

    await act(async () => { dismiss!.click(); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    expect(host.querySelector("[data-background-fold-group]")?.getAttribute("data-background-fold-state")).toBe("collapsed");
    expect(host.textContent).not.toContain(routineAnswer.text);
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="background-fold-toggle"]')!.click(); });
    expect(host.querySelector("[data-background-fold-group]")?.getAttribute("data-background-fold-state")).toBe("expanded");
    expect(host.textContent).toContain("Routine check started");

    await act(async () => root.unmount());
    root = createRoot(host);
    forgetExpanded();
    await open();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();

    const menu1 = await openMenu();
    expect(menuRow(menu1, "Focused")?.getAttribute("role")).toBe("menuitemradio");
    expect(menuRow(menu1, "Focused")?.getAttribute("aria-checked")).toBe("true");
    expect(menuRow(menu1, "Full log")?.getAttribute("role")).toBe("menuitemradio");
    expect(menuRow(menu1, "Full log")?.getAttribute("aria-checked")).toBe("false");
    expect(menuRow(menu1, "Show top view bar")).toBeDefined();

    await act(async () => { menuRow(menu1, "Full log")!.click(); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    expect(host.querySelector("[data-background-fold-group]")).toBeNull();
    expect(host.textContent).toContain(routineAnswer.text);

    const menu2 = await openMenu();
    expect(menuRow(menu2, "Focused")?.getAttribute("aria-checked")).toBe("false");
    expect(menuRow(menu2, "Full log")?.getAttribute("aria-checked")).toBe("true");
    await act(async () => { menuRow(menu2, "Show top view bar")!.click(); });
    for (let i = 0; i < 4; i++) await act(async () => { await vi.dynamicImportSettled(); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')?.getAttribute("data-leader-view-mode")).toBe("full");

    const menu3 = await openMenu();
    await act(async () => { menuRow(menu3, "Hide top view bar")!.click(); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
  });

  it("isolates dismissal and view choices by credential and reacts to cross-tab storage changes", async () => {
    setToken("u1");
    setPlacements(makeChromePlacements("pinned"));
    transcript.items = [routine, routineAnswer];
    await open();
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-view-full"]')!.click(); });
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-timeline-dismiss"]')!.click(); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    expect(Object.keys(localStorage).filter((key) => key.endsWith(":leader-timeline-bar-hidden"))).toHaveLength(1);
    expect(Object.keys(localStorage).every((key) => !key.includes("u1"))).toBe(true);

    await act(async () => root.unmount());
    root = createRoot(host);
    forgetExpanded();
    await open();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    expect(host.querySelector("[data-background-fold-group]")).toBeNull();

    await act(async () => { setToken("u2"); });
    for (let i = 0; i < 6; i++) await act(async () => { await vi.dynamicImportSettled(); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')?.getAttribute("data-leader-view-mode")).toBe("focused");
    expect(host.querySelector("[data-background-fold-group]")).not.toBeNull();

    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-timeline-dismiss"]')!.click(); });
    const savedKey = Object.keys(localStorage).find((key) => key.endsWith(":leader-timeline-bar-hidden"));
    expect(savedKey).toBeTruthy();
    localStorage.removeItem(savedKey!);
    await act(async () => {
      window.dispatchEvent(new StorageEvent("storage", { key: savedKey!, oldValue: "1", newValue: null }));
    });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).not.toBeNull();
  });

  it("leaves legacy, non-leader, and embedded conversations without the new controls", async () => {
    setPlacements(makeChromePlacements("hidden"));
    transcript.items = [routine, routineAnswer];
    await open();
    const legacyMore = host.querySelector<HTMLButtonElement>('header button[aria-label="More actions"]');
    if (legacyMore) {
      await act(async () => { legacyMore.click(); });
      for (let i = 0; i < 6; i++) await act(async () => { await vi.dynamicImportSettled(); });
    }
    const legacyMenuText = document.body.querySelector<HTMLElement>('[role="menu"]')?.textContent ?? "";
    for (const label of ["Focused", "Full log", "Show top view bar", "Hide top view bar"]) {
      expect(legacyMenuText).not.toContain(label);
    }

    await act(async () => { setPlacements(makeChromePlacements("pinned")); });
    await open(false, NORMAL);
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    const regularMore = host.querySelector<HTMLButtonElement>('header button[aria-label="More actions"]');
    if (regularMore) {
      await act(async () => { regularMore.click(); });
      for (let i = 0; i < 6; i++) await act(async () => { await vi.dynamicImportSettled(); });
    }
    const regularMenuText = document.body.querySelector<HTMLElement>('[role="menu"]')?.textContent ?? "";
    for (const label of ["Focused", "Full log", "Show top view bar", "Hide top view bar"]) {
      expect(regularMenuText).not.toContain(label);
    }

    await open();
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-timeline-dismiss"]')!.click(); });
    await open(true);
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).not.toBeNull();
    expect(host.querySelector('[data-testid="leader-timeline-dismiss"]')).toBeNull();

    // The embedded bar has no header. Showing it must not undo a full-page dismissal.
    await open();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    const menu = await openMenu();
    await act(async () => { menuRow(menu, "Show top view bar")!.click(); });
    expect(host.querySelectorAll('[data-testid="leader-timeline-bar"]')).toHaveLength(1);
  });

  it("keeps all local view-bar controls out of the menu while Labs hides the bar", async () => {
    setPlacements(makeChromePlacements("pinned"));
    patchAssistant({ hide_leader_view_bar: true });
    transcript.items = [routine, routineAnswer];
    await open();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    expect(host.querySelector("[data-background-fold-group]")).not.toBeNull();
    const menu = await openMenu();
    expect(menuRow(menu, "Focused")).toBeUndefined();
    expect(menuRow(menu, "Full log")).toBeUndefined();
    expect(menuRow(menu, "Show top view bar")).toBeUndefined();
    expect(menuRow(menu, "Hide top view bar")).toBeUndefined();
  });

  it("keeps an existing unscoped view choice readable when a signed-in account first uses the scoped preference", async () => {
    setToken("u1");
    const legacyKey = `persona.leaderTimelineMode:${MID}/${SID}`;
    localStorage.setItem(legacyKey, "full");
    setPlacements(makeChromePlacements("pinned"));
    transcript.items = [routine, routineAnswer];
    await open();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')?.getAttribute("data-leader-view-mode")).toBe("full");
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-view-focused"]')!.click(); });
    const scopedMode = Object.keys(localStorage).find((key) => key.endsWith(`:leader-timeline-mode:${MID}/${SID}`));
    expect(scopedMode).toBeTruthy();
    expect(localStorage.getItem(scopedMode!)).toBe("focused");
    expect(localStorage.getItem(legacyKey)).toBe("full");
  });

  it("keeps restoration reachable while session details and other menu actions are unavailable", async () => {
    const restore = vi.fn();
    const noop = () => {};
    await act(async () => {
      root.render(<Header
        title="Direction"
        machineName="Hub"
        siblings={[]}
        onInterrupt={noop}
        leaderView={{ expanded: false, barHidden: true, collapse: noop, expand: noop, dismiss: noop, restore }}
      />);
    });
    const more = host.querySelector<HTMLButtonElement>('header button[aria-label="More actions"]');
    expect(more).not.toBeNull();
    await act(async () => { more!.click(); });
    for (let i = 0; i < 6; i++) await act(async () => { await vi.dynamicImportSettled(); });
    const menu = document.body.querySelector<HTMLElement>('[role="menu"]');
    expect(menu).not.toBeNull();
    await act(async () => { menuRow(menu!, "Show top view bar")!.click(); });
    expect(restore).toHaveBeenCalledTimes(1);
  });

  it("coalesces interleaved inbox auto-forwards, automated routed receipts, and auto-section dividers in Focused mode while keeping legacy and Full log un-folded (#34981)", async () => {
    const t0 = Date.parse("2026-12-15T12:00:00Z");
    const ts = (sec: number) => new Date(t0 + sec * 1000).toISOString();
    const owner: Item = { id: "owner-1#0", seq: 1, ts: ts(0), role: "user", kind: "text", text: "Monitor the release branch.", client_msg_id: "owner-1" };
    const ownerReply: Item = { id: "owner-a#0", seq: 2, ts: ts(5), role: "assistant", kind: "text", text: "Monitoring now." };
    const bg1: Item = {
      id: "bg1#0", seq: 3, ts: ts(60), role: "user", kind: "text", text: "Routine check 1",
      injected: { kind: "followup", state: "daily", title: "Routine check 1", line: "Routine check 1 started" },
      source: { kind: "patrol", title: "Routine check 1" },
    };
    const bg1Answer: Item = { id: "bg1-a#0", seq: 4, ts: ts(65), role: "assistant", kind: "text", text: "Routine check 1 clear." };
    const bg2: Item = {
      id: "bg2#0", seq: 5, ts: ts(180), role: "user", kind: "text", text: "Routine check 2",
      injected: { kind: "followup", state: "daily", title: "Routine check 2", line: "Routine check 2 started" },
      source: { kind: "patrol", title: "Routine check 2" },
    };
    const bg2Answer: Item = { id: "bg2-a#0", seq: 6, ts: ts(185), role: "assistant", kind: "text", text: "Routine check 2 clear." };
    const bg3: Item = {
      id: "bg3#0", seq: 7, ts: ts(300), role: "user", kind: "text", text: "Routine check 3",
      injected: { kind: "followup", state: "daily", title: "Routine check 3", line: "Routine check 3 started" },
      source: { kind: "patrol", title: "Routine check 3" },
    };
    const bg3Answer: Item = { id: "bg3-a#0", seq: 8, ts: ts(305), role: "assistant", kind: "text", text: "Routine check 3 clear." };

    transcript.items = [owner, ownerReply, bg1, bg1Answer, bg2, bg2Answer, bg3, bg3Answer];
    const feedItems: FeedItem[] = [
      {
        id: "fwd-before-bg1",
        conversation: SID,
        at: ts(50),
        kind: "routed",
        ref: "todo-1",
        body: {
          from: "assistant",
          todo_forward_status: "fallback",
          inbox_item: "github:evt-1",
          text: "Inbox auto-forward (fallback): https://example.com/pull/10 from CI (github:evt-1)",
        },
      },
      {
        id: "owner-answer-between",
        conversation: SID,
        at: ts(240),
        kind: "routed",
        ref: "todo-1",
        body: { relay: "answer", answer: "Ship it", text: "The user chose:\nShip it" },
      },
    ];
    receiveFeedItems(feedItems);
    patchAssistant({
      auto_fresh_segment: {
        enabled: true, idle_minutes: 60, min_compactions: 2,
        idle_minutes_default: 60, idle_minutes_min: 10, idle_minutes_max: 120,
        min_compactions_default: 2, min_compactions_max: 10,
      },
      manager: "personal",
    });
    applyCompleteSessions([{ ...row, manager: "personal" }, otherRow, normalRow]);
    switchState.fn.mockResolvedValue({
      enabled: true,
      epoch: 3,
      fresh_sessions: [
        { ordinal: 2, after_seq: 4, kind: "auto" },
        { ordinal: 3, after_seq: 6, kind: "reference" },
      ],
    });

    // 1. Legacy mode (hidden placement): zero BackgroundFoldGroup; all dividers & feed items stay inline
    await import("./AutoFreshSegmentNotice");
    setPlacements(makeChromePlacements("hidden"));
    await open(false);
    // Expand earlier sections collapsed above the manual reference boundary so both dividers are rendered.
    const earlierBtn = [...host.querySelectorAll<HTMLButtonElement>("button[aria-expanded]")].find((b) => b.getAttribute("aria-expanded") === "false");
    if (earlierBtn) {
      await act(async () => { earlierBtn.click(); });
    }
    expect(host.querySelectorAll("[data-background-fold-group]")).toHaveLength(0);
    expect(host.querySelector('[data-section-kind="auto"]')).not.toBeNull();
    expect(host.querySelector('[data-section-kind="reference"]')).not.toBeNull();
    expect(host.querySelector('[data-testid="relayed-answer-line"]')).not.toBeNull();
    expect(host.textContent).toContain("Routine check 1 clear.");

    // 2. Pin leader timeline (Focused mode): fwd-before-bg1 + bg1 + auto section 2 + bg2 coalesce into one group;
    //    manual reference section 3 and owner answer relay stay strictly inline; bg3 is its own group after them.
    await act(async () => { setPlacements(makeChromePlacements("pinned")); });
    for (let i = 0; i < 6; i++) await act(async () => { await vi.dynamicImportSettled(); });
    const groups = host.querySelectorAll("[data-background-fold-group]");
    expect(groups).toHaveLength(2);
    expect(groups[0]!.getAttribute("data-background-fold-count")).toBe("3");
    expect(groups[1]!.getAttribute("data-background-fold-count")).toBe("1");
    expect(host.querySelector('[data-section-kind="auto"]')).toBeNull();
    expect(host.querySelector('[data-section-kind="reference"]')).not.toBeNull();
    expect(host.querySelector('[data-testid="relayed-answer-line"]')?.textContent).toContain("Ship it");

    // 3. Expanding group 1 reveals chronological order including the internal auto-section divider
    await act(async () => {
      groups[0]!.querySelector<HTMLButtonElement>('[data-testid="background-fold-toggle"]')!.click();
      await vi.dynamicImportSettled();
    });
    expect(groups[0]!.querySelector('[data-section-kind="auto"]')).not.toBeNull();
    expect(groups[0]!.querySelectorAll("[data-background-fold-item]")).toHaveLength(3);

    // 4. Switch to Full log: zero BackgroundFoldGroup, auto-section divider and rounds render inline again
    await act(async () => {
      host.querySelector<HTMLButtonElement>('[data-testid="leader-view-full"]')!.click();
      await vi.dynamicImportSettled();
    });
    expect(host.querySelectorAll("[data-background-fold-group]")).toHaveLength(0);
    expect(host.querySelector('[data-section-kind="auto"]')).not.toBeNull();
    expect(host.querySelector('[data-section-kind="reference"]')).not.toBeNull();
    expect(host.textContent).toContain("Routine check 1 clear.");
    expect(host.textContent).toContain("Routine check 2 clear.");
  });
});

describe("ChatView leader conversation, Focused view on the page", () => {
  const settle = async () => { for (let i = 0; i < 6; i++) await act(async () => { await vi.dynamicImportSettled(); }); };
  const groups = () => [...host.querySelectorAll<HTMLElement>("[data-background-fold-group]")];
  const back = () => host.querySelector<HTMLButtonElement>('[data-testid="leader-previous-own"]')!;
  const own: Item = { id: "own#0", seq: 1, ts: at, role: "user", kind: "text", text: "Example question from the owner", client_msg_id: "client-own" };
  const supervision = (seq: number): Item => ({
    id: `sup-${seq}#0`, seq, ts: at, role: "user", kind: "text", text: "Example supervision digest", source: { kind: "supervision" },
    injected: { kind: "system", state: "supervise", level: "triage", line: "Supervision" },
  });
  const words = (seq: number, text = "Nothing new"): Item => ({ id: `words-${seq}#0`, seq, ts: at, role: "assistant", kind: "text", text });

  /** The hub's transcript: the index of the owner's inputs, and the window around one of them. Tells what was asked. */
  function hub(inputs: Item[], history = "leader-history") {
    const get = vi.fn(async (input: RequestInfo | URL) => {
      const query = new URL(String(input), "http://localhost").searchParams;
      if (query.has("user_inputs")) return Response.json({ total: inputs.length, history, inputs: inputs.map(({ id, seq }) => ({ id, seq })) });
      const target = inputs.find((it) => it.seq === Number(query.get("around_seq")));
      if (!target) return Response.json({});
      return Response.json({ items: [target, words(target.seq + 1, `Reply to ${target.id}`)], history, from_seq: target.seq - 1, to_seq: target.seq + 1, has_more: false, more_after: true });
    });
    vi.stubGlobal("fetch", get);
    return (key: string) => get.mock.calls.map(([url]) => new URL(String(url), "http://localhost").searchParams.get(key)).filter((value) => value !== null);
  }
  const press = async () => {
    await act(async () => { back().click(); });
    for (let i = 0; i < 4; i++) { await settle(); await act(async () => { await new Promise((done) => setTimeout(done, 20)); }); }
  };

  it("goes to the owner's messages on earlier pages, one at a time, when only background rounds are loaded", async () => {
    transcript.items = [supervision(101), words(102), supervision(103), words(104)];
    transcript.hasMore = true;
    const second: Item = { ...own, id: "second#0", seq: 51, text: "Example follow-up from the owner", client_msg_id: "client-second" };
    const asked = hub([own, second, { ...own, id: "later#0", seq: 200 }]);
    setPlacements(makeChromePlacements("pinned"));
    await open();
    expect(groups()).toHaveLength(1);
    const before = asked("user_inputs").length;
    await press();
    expect(asked("user_inputs").length).toBeGreaterThan(before);
    expect(asked("around_seq")).toEqual(["51"]);
    expect(host.textContent).toContain(second.text);
    await press();
    expect(asked("around_seq")).toEqual(["51", "1"]);
    expect(host.textContent).toContain(own.text);
    expect(toasted).not.toHaveBeenCalled();
    // Nothing before the first one.
    await press();
    expect(asked("around_seq")).toHaveLength(2);
    expect(toasted.mock.calls).toEqual([["No earlier message of yours in this conversation"]]);
  });

  it("says so when the owner has no earlier message, and asks for the page again when its history changed", async () => {
    transcript.items = [supervision(101), words(102)];
    const asked = hub([]);
    setPlacements(makeChromePlacements("pinned"));
    await open();
    await press();
    expect(asked("around_seq")).toHaveLength(0);
    expect(toasted.mock.calls).toEqual([["No earlier message of yours in this conversation"]]);
    expect(back().disabled).toBe(false);
    hub([own], "rewritten");
    transcript.reload.mockClear();
    await press();
    expect(transcript.reload).toHaveBeenCalled();
    expect(toasted).toHaveBeenLastCalledWith("This input could not be loaded. Try again.", "error");
  });

  it("goes to a loaded message without asking the hub", async () => {
    transcript.items = [own, words(2, "Example reply"), supervision(3), words(4)];
    const asked = hub([own]);
    setPlacements(makeChromePlacements("pinned"));
    await open();
    const before = asked("user_inputs").length;
    // The message is above the screen, the joined row on it.
    const row = host.querySelector<HTMLElement>(`[data-line="seg:${own.id}"]`)!;
    vi.spyOn(row.firstElementChild!, "getBoundingClientRect").mockReturnValue({ top: -300, bottom: -260 } as DOMRect);
    await press();
    expect(asked("user_inputs")).toHaveLength(before);
    expect(asked("around_seq")).toHaveLength(0);
    expect(toasted).not.toHaveBeenCalled();
    expect(host.querySelector("[data-search-hit]")?.textContent).toContain(own.text);
  });

  /** The shared example (spec/fixtures/leader-timeline) through the page's own filters: what its rows say is on screen. */
  it("draws every row of the shared conversation", async () => {
    const sample = JSON.parse(readFileSync("../spec/fixtures/leader-timeline/conversation.json", "utf8")) as { items: Item[]; feed: FeedItem[]; rows: (string | { fold: string[] })[] };
    transcript.items = sample.items;
    setPlacements(makeChromePlacements("pinned"));
    await act(async () => { receiveFeedItems(sample.feed.map((item) => ({ ...item, conversation: OTHER }))); });
    await open(false, OTHER);
    expect(groups().map((group) => Number(group.dataset.backgroundFoldCount))).toEqual(sample.rows.flatMap((r) => (typeof r === "string" ? [] : [r.fold.length])));
    const words = new Map(sample.items.map((it) => [it.id.split("#")[0]!, it]));
    const drawn = host.querySelector("[data-chat-content]")!.textContent!;
    for (const id of sample.rows.filter((r) => typeof r === "string")) {
      const item = words.get(id);
      if (item && (item.client_msg_id || item.role === "assistant" && item.kind === "text" && !item.text!.startsWith("API Error"))) expect(drawn).toContain(item.text!.split("\n")[0]);
    }
    for (const stop of ["The model service is unavailable for now", "Stopped by a safety check"]) expect(drawn).toContain(stop);
  });

  it("keeps the assistant's answers open when the first background round joins them", async () => {
    const card = (n: number): FeedItem => ({
      id: `answered-${n}`, at: `2026-12-15T12:0${n}:00Z`, conversation: SID, kind: "answered", ref: "todo-example",
      body: { question: `Example question ${n}?`, answer: "Example answer", by: "assistant" },
    });
    transcript.items = [own, words(2, "Example reply")];
    setPlacements(makeChromePlacements("pinned"));
    await act(async () => { receiveFeedItems([card(1), card(2)]); });
    await open();
    const row = () => groups().find((group) => group.textContent!.includes("Answered for you 2"))!;
    await act(async () => { row().querySelector<HTMLButtonElement>('[data-testid="background-fold-toggle"]')!.click(); });
    expect(row().dataset.backgroundFoldState).toBe("expanded");
    const element = row();
    transcript.items = [...transcript.items, { ...supervision(3), ts: "2026-12-15T12:05:00Z" }, { ...words(4), ts: "2026-12-15T12:06:00Z" }];
    await open();
    expect(row().dataset.backgroundFoldCount).toBe("3");
    expect(row().dataset.backgroundFoldState).toBe("expanded");
    // The same row on the page, so the reader's place in it is kept.
    expect(row()).toBe(element);
    for (const n of [1, 2]) expect(row().querySelector(`[data-background-fold-item="feed-answered-${n}"]`)).not.toBeNull();
  });
});
