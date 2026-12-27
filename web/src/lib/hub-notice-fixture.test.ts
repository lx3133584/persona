// Replays spec/fixtures/hub-notice/cases.json, which the iPhone app (`HubNoticeFixtureTests`) replays too: which line about
// a Hub update stands over the Agents list, and what closing it remembers.
import { afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest";
import fixture from "../../../spec/fixtures/hub-notice/cases.json";
import { initI18n } from "../i18n";
import { hubNotice, hubNoticeKey, hubNoticeText, type HubUpdateStatus } from "./hub-update";

interface Case {
  name: string;
  now: string;
  status: HubUpdateStatus;
  dismissed?: string[];
  shows: { kind: string; version: string; count?: number; says?: string } | null;
  closes?: string;
}

beforeAll(() => initI18n("zh-Hans"));
beforeEach(() => vi.stubEnv("TZ", fixture.timezone));
afterEach(() => vi.unstubAllEnvs());

it.each(fixture.cases as unknown as Case[])("$name", ({ now, status, dismissed, shows, closes }) => {
  const at = new Date(now);
  const line = hubNotice(status, dismissed, at);
  if (!shows) return expect(line).toBeNull();
  const { says, ...is } = shows;
  expect(line).toMatchObject(is);
  if (says) expect(hubNoticeText(line!)).toBe(says);
  expect(hubNoticeKey(line!, at)).toBe(closes);
});
