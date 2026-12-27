// @vitest-environment jsdom
// Replays spec/fixtures/schedule-list/cases.json through Scheduled tasks and the task editor: what a task is called, how
// its interval and its end are said, what the tags filter, how its last run ended, and what a save leaves a task's tags as. The Apple apps replay
// the same cases (ScheduleListFixtureTests.swift).
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../../spec/fixtures/schedule-list/cases.json";
import { t } from "../../i18n";
import { setToken } from "../../lib/api";
import { resetManagerChoice } from "../../lib/manager-choice";
import { agendaRows } from "../../lib/morning";
import { latestRuns, momentLabel, nextText, parseTime, ruleText, type Run, runStatusWord, type Task, taskTitle, untilText, upcoming } from "../../lib/routines";
import { Routines } from "./Routines";
import { TaskEditor } from "./TaskEditor";
import { Today } from "../overview/MorningStory";
import { PersonaRunning } from "../overview/MorningSystem";

vi.hoisted(() => {
  const g = globalThis as Record<string, unknown>;
  g.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
let host: HTMLDivElement;
let root: Root;
let listed: Task[];
let history: Run[];
let sent: Record<string, unknown> | undefined;

beforeEach(() => {
  resetManagerChoice();
  setToken("routine-list-fixture");
  listed = [];
  history = [];
  sent = undefined;
  vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
    const { pathname } = new URL(String(input), "http://hub.test");
    if (init?.method === "PUT") {
      sent = JSON.parse(String(init.body)) as Record<string, unknown>;
      return Promise.resolve(json({ task: { ...listed[0], ...sent } }));
    }
    if (pathname === "/api/v1/assistant/tasks") return Promise.resolve(json({ tasks: listed }));
    if (pathname === "/api/v1/assistant/runs") return Promise.resolve(json({ runs: history }));
    if (pathname === "/api/v1/assistant/watches") return Promise.resolve(json({ watches: [], counts: { active: 0, paused: 0, completed: 0, total: 0 } }));
    return Promise.resolve(json({}, 404));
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

const list = async (tasks: unknown[]) => {
  listed = tasks as Task[];
  await act(async () => root.render(<Routines onToggleSidebar={() => {}} />));
  await vi.waitFor(() => expect(rows().length).toBeGreaterThan(0));
};
/** Each task's row, by the words it is announced with: its title comes first. */
const rows = () => [...host.querySelectorAll<HTMLElement>('[role="button"][aria-label]')].filter((row) => row.querySelector(".truncate"));

describe("what a task is called (spec/fixtures/schedule-list/cases.json)", () => {
  it.each(fixture.titles)("$name", async ({ task, says }) => {
    expect(taskTitle(task as Task)).toBe(says);
    await list([task]);
    expect(rows()[0].textContent!.startsWith(says)).toBe(true);
  });
});

describe("how an interval is said (spec/fixtures/schedule-list/cases.json)", () => {
  it.each(fixture.intervals)("$every_minutes minutes: $says", ({ every_minutes, says }) => {
    expect(ruleText({ id: "task-1", title: "", prompt: "x", repeat: "interval", every_minutes, enabled: true })).toBe(says);
  });
});

describe("what a row says about its end and its next run (spec/fixtures/schedule-list/cases.json)", () => {
  const line = (word: string, task: Task, now: Date) => ({
    until: () => t("assistant-routines.until", { when: momentLabel(parseTime(task.until)!, now) }),
    off: () => t("lib-routines.off"),
    will_skip: () => t("lib-routines.skip_next_pending", { when: momentLabel(parseTime(task.skip_next_at)!, now) }),
    next: () => nextText(task, now),
  })[word]!();

  it.each(fixture.rows)("$name", async ({ task, says }) => {
    await list([task]);
    const lines = [...rows()[0].querySelectorAll(".tabular-nums")].map((el) => el.textContent);
    expect(lines).toEqual(says.map((word) => line(word, task as Task, new Date())));
    if (says.includes("next")) expect(lines.at(-1)).toContain(momentLabel(parseTime(task.next_run)!, new Date()));
  });

  it.each(fixture.ends)("an end $days days away: $says", ({ days, says }) => {
    const now = new Date(), end = new Date(now.getFullYear(), now.getMonth(), now.getDate() + days, 18, 0);
    expect(untilText({ repeat: "daily", until: end.toISOString() }, now)).toBe(says);
  });
});

describe("how a task's last run ended (spec/fixtures/schedule-list/cases.json)", () => {
  const word = (says: string | null) => says && runStatusWord({
    quiet: { status: "ok", phase: "succeeded", quiet: true },
    owner_skipped: { status: "skipped", phase: "skipped", owner_skipped: true },
    skipped: { status: "skipped", phase: "skipped" },
    succeeded: { status: "ok", phase: "succeeded" },
    failed: { status: "failed", phase: "failed" },
  }[says]!);
  const cases = fixture.last_runs as unknown as { name: string; task: Task; runs: Run[]; says: string | null; at: string | null; error?: string }[];
  const words = ["quiet", "owner_skipped", "skipped", "succeeded", "failed"].map(word) as string[];
  /** The one of the words a text ends a run with. */
  const said = (text: string | null | undefined) => words.filter((w) => text?.includes(`· ${w}`)).sort((a, b) => b.length - a.length)[0] ?? null;

  it("has a word for each", () => expect(new Set(words).size).toBe(5));

  it.each(cases)("$name", async ({ task, runs, says, at, error }) => {
    const errors = [...new Set(cases.flatMap((c) => c.error ?? []))], why = (text: string | null) => errors.filter((e) => text?.includes(e));
    const line = at && t("lib-routines.last", { moment: momentLabel(parseTime(at)!, new Date()), status: word(says)! });
    history = runs;
    await list([task]);
    await vi.waitFor(() => expect(said(rows()[0].textContent)).toBe(word(says)));
    if (line) expect(rows()[0].textContent).toContain(line);
    expect(why(rows()[0].textContent)).toEqual(error ? [error] : []);

    // the task's own page
    await act(async () => root.render(<TaskEditor task={task} history={runs} onClose={() => {}} onSaved={() => {}} onDeleted={() => {}} />));
    const dialog = document.querySelector('[role="dialog"]')!;
    if (line) expect(dialog.textContent).toContain(line);
    else expect(said(dialog.textContent)).toBeNull();
    expect(errors.filter((e) => dialog.textContent!.includes(t("assistant-taskeditor.last_failed", { error: e })))).toEqual(error ? [error] : []);

    // Overview's Persona section, and its Today when the run was today
    const now = new Date(at ?? Date.now()), latest = latestRuns(runs);
    await act(async () => root.render(<PersonaRunning routines={[task]} latest={latest} now={now} />));
    expect(said(host.textContent)).toBe(word(says));
    await act(async () => root.render(<Today rows={agendaRows(undefined, [], [task], now, latest)} now={now} />));
    if (says) expect(host.textContent).toContain(word(says)!);
    else for (const w of words) expect(host.textContent).not.toContain(w);
  });
});

describe("what a tag keeps on the list (spec/fixtures/schedule-list/cases.json)", () => {
  it.each(fixture.filters)("$name", async ({ tasks, choose, offers, active, lists }) => {
    await list(tasks);
    const chips = () => [...host.querySelectorAll(`[role="group"][aria-label="${t("assistant-routines.filter_tags")}"] button`)] as HTMLButtonElement[];
    expect(chips().slice(1).map((chip) => chip.textContent)).toEqual(offers);
    if (offers.includes(choose)) await act(async () => chips().find((chip) => chip.textContent === choose)!.click());
    const on = chips().filter((chip) => chip.getAttribute("aria-pressed") === "true").map((chip) => chip.textContent);
    expect(on).toEqual(offers.length ? [active || t("assistant-routines.all_tags")] : []);
    expect(rows().map((row) => row.textContent![0])).toEqual(lists);
  });
});

describe("which tasks come up next (spec/fixtures/schedule-list/cases.json)", () => {
  it.each(fixture.coming_up)("$name", ({ tasks, lists }) => {
    expect(upcoming(tasks as unknown as Task[]).map((next) => next.id)).toEqual(lists);
  });
});

describe("the tags a save leaves (spec/fixtures/schedule-list/cases.json)", () => {
  /** The hub's rule for what it is sent (`normalizeTaskTags`, which replays these cases too). */
  const kept = (saved: string[], tags: unknown) => tags === undefined ? saved : [...new Set((tags as string[]).map((tag) => tag.trim()).filter(Boolean))];

  it.each(fixture.writes.filter((write) => !write.refused))("$name", async ({ saved, typed, keeps }) => {
    const task = { id: "task-1", title: "早报", prompt: "看看今天的会", repeat: "daily", time: "09:00", enabled: true, tags: saved } as Task;
    listed = [task];
    await act(async () => root.render(<TaskEditor task={task} onClose={() => {}} onSaved={() => {}} onDeleted={() => {}} />));
    const dialog = document.querySelector('[role="dialog"]')!;
    const write = (field: HTMLInputElement | HTMLTextAreaElement, value: string) => act(async () => {
      Object.getOwnPropertyDescriptor(Object.getPrototypeOf(field) as object, "value")!.set!.call(field, value);
      field.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const field = dialog.querySelector<HTMLTextAreaElement>(`textarea[aria-label="${t("assistant-taskeditor.tags_label")}"]`)!;
    expect(field.value.split("\n").filter(Boolean)).toEqual(saved);
    if (typed) await write(field, typed.join("\n"));
    else await write(dialog.querySelector("input")!, "晚报");
    await act(async () => [...dialog.querySelectorAll("button")].find((button) => button.textContent === t("common.save"))!.click());
    expect(sent).toBeDefined();
    expect(kept(saved, sent!.tags)).toEqual(keeps);
  });
});
