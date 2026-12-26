// Replays spec/fixtures/task-status/cases.json: the words the Tasks page says for each status the hub sends, in every
// language. The hub checks the statuses (TestTheTaskStatusCases), and the Apple apps' tray and Tasks pages say the same
// words for the same tasks (TaskStatusFixtureTests.swift). `clients` has what only a newer hub sends.
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import fixture from "../../../../spec/fixtures/task-status/cases.json";
import { currentLanguage, initI18n, type Lang } from "../../i18n";
import { taskStatusLabel } from "./status";
import type { TaskSummary } from "./types";

describe.each(["en", "zh-Hans", "ja"] as const)("a task's status in %s (spec/fixtures/task-status)", (lang) => {
  let before: Lang;
  beforeAll(async () => { before = currentLanguage(); await initI18n(lang); });
  afterAll(async () => { await initI18n(before); });

  it.each([...fixture.cases, ...fixture.clients].map((c) => [c.name, c] as const))("%s", (_name, { status, words }) => {
    const said = (words as Partial<Record<Lang, string>>)[lang];
    const { phase, idle } = status as { phase: string; idle?: string };
    const label = taskStatusLabel({ phase, idle: idle && { reason: idle } } as unknown as Pick<TaskSummary, "phase" | "idle">);
    if (said === undefined) expect(lang).toBe("ja");
    else expect(label).toBe(said);
  });
});
