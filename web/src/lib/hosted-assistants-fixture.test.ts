// Replays spec/fixtures/hosted-assistants/cases.json, which the iPhone app (HostedAssistantsFixtureTests) replays too: which
// assistants run on a computer, and which of them wait to restart or are older than Persona there.
import { expect, it } from "vitest";
import fixture from "../../../spec/fixtures/hosted-assistants/cases.json";
import { hostedManagerAttention, hostedManagersForMachine, type ManagerList } from "./managers";
import type { Machine } from "./types";

interface Case { name: string; machine: Machine; roster: ManagerList; says: { id: string; attention: string | null }[] }

it.each(fixture.cases as unknown as Case[])("$name", ({ machine, roster, says }) => {
  expect(hostedManagersForMachine(roster, machine).map((m) => ({ id: m.id, attention: hostedManagerAttention(m, machine.node_version) }))).toEqual(says);
});
