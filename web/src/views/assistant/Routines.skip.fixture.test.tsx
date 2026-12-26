// @vitest-environment jsdom
// Replays spec/fixtures/schedule-skip/cases.json through Scheduled tasks and Overview: when a run can be skipped, what the
// row and the task's own page say, what today still lists, what a save sends for the next run, and what a tap sends and
// tells the owner. The Apple apps replay the same cases (ScheduleSkipFixtureTests.swift).
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";
import fixture from "../../../../spec/fixtures/schedule-skip/cases.json";
import { formatDate, t } from "../../i18n";
import { setToken } from "../../lib/api";
import { resetManagerChoice } from "../../lib/manager-choice";
import { agendaRows } from "../../lib/morning";
import { momentLabel, nextText, parseTime, skipNextTarget, TASK_CRON_FEATURE, taskBody, upcoming, type Task, untilText } from "../../lib/routines";
import { getState } from "../../lib/store";
import { Routines } from "./Routines";
import { TaskEditor } from "./TaskEditor";

vi.hoisted(() => {
  const g = globalThis as Record<string, unknown>;
  g.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const label = { skip: "assistant-routines.menu_skip_next", cancel: "assistant-routines.menu_cancel_skip" } as const;
type Sent = { method: string; at: string | null; token?: string };

/** The line the fixture's word stands for, for this task. */
function line(says: string | null, task: Task, now: Date): string {
  if (says === "off") return t("lib-routines.off");
  if (says === "will_skip") return t("lib-routines.skip_next_pending", { when: momentLabel(parseTime(task.skip_next_at)!, now) });
  if (says === "until") return t("assistant-routines.until", { when: momentLabel(parseTime(task.until)!, now) });
  return says === "next" ? t("lib-routines.next", { moment: momentLabel(parseTime(task.next_run)!, now), until: "" }) : "";
}

describe("what a task offers and says (spec/fixtures/schedule-skip/cases.json)", () => {
  it.each(fixture.states)("$name", (state) => {
    const task = state.task as Task, now = new Date();
    const target = skipNextTarget(task);
    expect(target ? (target.cancel ? "cancel" : "skip") : null).toBe(state.offers);
    expect(target?.at ?? null).toBe(state.at);
    const said = nextText(task, now);
    if (state.says === "next") expect(said).toContain(line("next", task, now));
    else expect(said).toBe(line(state.says, task, now));
    expect(upcoming([task])).toHaveLength(state.coming_up ? 1 : 0);
  });
});

describe("what today still lists (spec/fixtures/schedule-skip/cases.json)", () => {
  it.each(fixture.today)("$name", ({ now, task, lists }) => {
    expect(agendaRows(undefined, [], [task as Task], new Date(now)).map((row) => row.at)).toEqual(lists.map((at) => new Date(at)));
  });
});

describe("the next run a save sends (spec/fixtures/schedule-skip/cases.json)", () => {
  it.each(fixture.saves)("$name", ({ saved, draft, sends_at }) => {
    const { at } = taskBody(draft as Task, saved as Task | null);
    expect(parseTime(at as string | undefined)).toEqual(parseTime(sends_at));
  });
});

describe("the task's own page (spec/fixtures/schedule-skip/cases.json)", () => {
  let host: HTMLDivElement;
  let root: Root;

  beforeEach(() => {
    vi.stubGlobal("fetch", vi.fn(() => Promise.resolve(json({ error: "not found" }, 404))));
    host = document.createElement("div");
    document.body.append(host);
    root = createRoot(host);
  });
  afterEach(() => {
    act(() => root.unmount());
    host.remove();
    vi.unstubAllGlobals();
  });
  const open = (task: Task, latest?: Task) => act(async () => root.render(<TaskEditor task={task} latest={latest} onClose={() => {}} onSaved={() => {}} onDeleted={() => {}} />));
  const page = () => document.querySelector('[role="dialog"]')!.textContent!;
  const NEXT = t("assistant-taskeditor.next_run", { when: "", until: "|" }).split("（")[0];

  it.each(fixture.states)("$name", async (state) => {
    const task = state.task as Task;
    await open(task);
    if (state.says === "will_skip") expect(page()).toContain(line("will_skip", task, new Date()));
    else expect(page()).not.toContain(t("lib-routines.skip_next_pending", { when: "" }).trim());
    if (state.says === "next") expect(page()).toContain(NEXT + momentLabel(parseTime(task.next_run)!, new Date()));
    else expect(page()).not.toContain(NEXT);
    if (state.says === "until") expect(page()).toContain(line("until", task, new Date()));
  });

  it.each(fixture.previews)("Cron: $name", async (c) => {
    const features = getState().features;
    onTestFinished(() => { Object.assign(getState(), { features }); });
    Object.assign(getState(), { features: [TASK_CRON_FEATURE] });
    vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL) => Promise.resolve(String(input).includes("/assistant/tasks/cron") ? json(c.preview) : json({ error: "not found" }, 404))));
    const runs = () => [...document.querySelectorAll("[data-cron-advanced] li")].map((run) => run.textContent);
    const moment = (at: string) => formatDate(at, { weekday: "short", month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", hourCycle: "h23", timeZone: c.preview.timezone });
    await open(c.task as Task);
    const input = document.querySelector<HTMLInputElement>("[data-cron-advanced] input")!; // a custom rule opens with it shown
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, c.cron);
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await vi.waitFor(async () => {
      await act(async () => { await new Promise((resolve) => setTimeout(resolve, 20)); });
      expect(page()).toContain(c.preview.text); // the preview is in
      expect(runs()).toEqual(c.lists.map(moment));
    }, 3000);
    const ends = untilText(c.task as Task, new Date()); // in place of the runs, when it ends before another
    expect(!!ends && document.querySelector("[data-cron-advanced]")!.textContent!.includes(ends)).toBe(!c.lists.length);
  });

  it("says a skip marked, and taken back, on another device while it is open", async () => {
    const [plain, marked] = ["a daily task that can be skipped", "a marked daily run, on any device"].map((name) => fixture.states.find((state) => state.name === name)!.task as Task);
    await open(plain, plain);
    expect(page()).toContain(NEXT);
    await open(plain, marked);
    expect(page()).toContain(line("will_skip", marked, new Date()));
    expect(page()).not.toContain(NEXT);
    await open(plain, plain);
    expect(page()).toContain(NEXT);
  });
});

describe("a tap on Skip next run or Cancel skip (spec/fixtures/schedule-skip/cases.json)", () => {
  let host: HTMLDivElement;
  let root: Root;
  let listed: Task[];
  let sent: Sent[];
  let answer: () => Response | Promise<Response>;

  beforeEach(() => {
    resetManagerChoice();
    setToken("routine-skip-fixture");
    sent = [];
    vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), "http://hub.test");
      if (url.pathname === "/api/v1/assistant/tasks/task-1/skip-next") {
        const method = init?.method ?? "GET";
        sent.push(method === "POST"
          ? { method, at: (JSON.parse(String(init?.body)) as { at: string }).at }
          : { method, at: url.searchParams.get("at"), token: url.searchParams.get("token") ?? "" });
        return Promise.resolve().then(answer);
      }
      if (url.pathname === "/api/v1/assistant/tasks") return Promise.resolve(json({ tasks: listed }));
      if (url.pathname === "/api/v1/assistant/runs") return Promise.resolve(json({ runs: [] }));
      if (url.pathname === "/api/v1/assistant/watches") return Promise.resolve(json({ watches: [], counts: { active: 0, paused: 0, completed: 0, total: 0 } }));
      if (url.pathname === "/api/v1/assistant") return Promise.resolve(json({ conversations: [] }));
      if (url.pathname === "/api/v1/model-config") return Promise.resolve(json({ providers: [] }));
      throw new Error(`Unexpected request: ${url.pathname}`);
    }));
    host = document.createElement("div");
    document.body.append(host);
    root = createRoot(host);
  });

  afterEach(() => {
    act(() => root.unmount());
    host.remove();
    resetManagerChoice();
    setToken("");
    vi.unstubAllGlobals();
  });

  const flush = () => act(async () => {
    for (let i = 0; i < 10; i++) await new Promise((resolve) => setTimeout(resolve, 0));
  });
  const row = (title: string) => [...host.querySelectorAll<HTMLElement>('[role="button"]')].find((el) => el.getAttribute("aria-label")?.includes(title));
  const openActions = (title: string) => act(async () => {
    const name = t("assistant-routines.menu_actions", { title });
    [...host.querySelectorAll<HTMLButtonElement>("button")].find((button) => button.getAttribute("aria-label") === name)!.click();
  });
  const item = (key: string) => [...document.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')].find((el) => el.textContent?.startsWith(t(key)));

  it.each(fixture.taps)("$name", async (c) => {
    const before = c.listed as Task, after = c.after as Task | null;
    listed = [before];
    await act(async () => root.render(<Routines onToggleSidebar={() => {}} />));
    await flush();
    await openActions(before.title);
    if ("meanwhile" in c) {
      listed = [c.meanwhile as Task];
      await act(async () => host.querySelector<HTMLButtonElement>('button[aria-label="刷新"]')!.click());
      await flush();
    }
    answer = () => {
      listed = after ? [after] : [];
      if (c.answer === "unreachable") throw new TypeError("Failed to fetch");
      const reply = c.answer as { status: number; body: unknown };
      return json(reply.body, reply.status);
    };
    await act(async () => item(label[c.tap as "skip" | "cancel"])!.click());
    await flush();

    expect(sent).toEqual(c.sent);
    const alert = host.querySelector('[role="alert"]')?.textContent ?? null;
    if (c.notice === null) expect(alert).toBeNull();
    else if (c.notice === "outdated") expect(alert).toContain(t("assistant-routines.skip_conflict"));
    else {
      expect(alert).toContain(t("assistant-routines.skip_failed", { error: "" }));
      expect(alert).not.toContain(t("assistant-routines.skip_conflict"));
    }
    if (!after) {
      expect(row(before.title)).toBeUndefined();
      return;
    }
    expect(row(after.title)!.textContent).toContain(line(c.says, after, new Date()));
    await openActions(after.title);
    expect({ skip: Boolean(item(label.skip)), cancel: Boolean(item(label.cancel)) }).toEqual({ skip: c.offers === "skip", cancel: c.offers === "cancel" });
  });
});
