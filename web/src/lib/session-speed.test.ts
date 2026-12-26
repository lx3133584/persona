// Codex's speeds, the cases both clients run (spec/fixtures/session-speed/cases.json, its README has the rules). What a
// new Persona conversation sends goes through the panel (`src/views/chat/AssistantModelPill.test.tsx`).
import { describe, expect, it } from "vitest";
import { speedId, speedOptions, speedTier, startSpeedOptions, startSpeedTier } from "./session-speed";
import type { Session } from "./types";
import cases from "../../../spec/fixtures/session-speed/cases.json";

type Tiers = NonNullable<Session["service_tiers"]>;
/** The choices in order, each a speed and the tier it sends. */
type Options = [string, string][];
const fixture = cases as unknown as {
  switch: { name: string; tiers: Tiers; service_tier: string; options: Options; selected: string }[];
  start: { name: string; tiers: Tiers; options: Options }[];
};

describe("Codex speeds (spec/fixtures/session-speed)", () => {
  it.each(fixture.switch.map((c) => [c.name, c] as const))("switch: %s", (_name, c) => {
    const session = { service_tiers: c.tiers, service_tier: c.service_tier } as Session;
    expect(speedOptions(session).map(({ id }) => [id, speedTier(session, id)])).toEqual(c.options);
    expect(speedId(c.service_tier)).toBe(c.selected);
  });

  it.each(fixture.start.map((c) => [c.name, c] as const))("start: %s", (_name, c) => {
    const model = { service_tiers: c.tiers };
    expect((startSpeedOptions(model) ?? []).map(({ id }) => [id, startSpeedTier(model, id)])).toEqual(c.options);
  });
});
