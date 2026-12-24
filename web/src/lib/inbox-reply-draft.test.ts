import { readFileSync } from "node:fs";
import { join } from "node:path";
import { afterEach, beforeAll, describe, expect, it } from "vitest";
import { initI18n } from "../i18n";
import type { InboxItem } from "./inbox";
import { nowText } from "./inbox-now";

const languages = ["en", "ja", "zh-Hans"] as const;
type Lang = (typeof languages)[number];
interface DraftCase {
  name: string;
  input: { item: InboxItem };
  expected: { target_stale: boolean; actions: string[]; text: Record<Lang, string> };
}
const cases = (JSON.parse(readFileSync(join(__dirname, "../../../spec/fixtures/inbox/reply_draft.json"), "utf8")) as { cases: DraftCase[] }).cases;

/** The item as the hub lists it after the collection: `target_stale` is left out when it is false. */
const listed = (c: DraftCase): InboxItem => ({ ...c.input.item, suggestion: {
  ...c.input.item.suggestion!, ...(c.expected.target_stale ? { target_stale: true } : {}) } });

// The words of every language are read here: a case's own time limit is then not spent on loading them.
beforeAll(async () => { for (const lang of languages) await initI18n(lang); }, 30_000);
afterEach(() => initI18n("zh-Hans"));

describe("a reply draft is out of date when the hub says so, and only then", () => {
  it.each(cases)("$name", async (c) => {
    for (const lang of languages) {
      await initI18n(lang);
      expect(nowText(listed(c)), lang).toBe(c.expected.text[lang]);
    }
  });
});
