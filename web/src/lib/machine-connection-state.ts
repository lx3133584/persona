import { t } from "../i18n";
import type { Machine, MachineLinkSwitch } from "./types";

/** A switch to Persona Link is under way (#10662, lib/link-switch.ts): the computer may be offline and of kind link
 *  meanwhile, as expected. Here, not there, because the first screen reads it. */
export function linkSwitchRunning(s?: MachineLinkSwitch | null): boolean {
  const p = s?.phase;
  return p === "checking" || p === "installing" || p === "connecting" || p === "rolling_back";
}

/** What tells whether a computer is connected, or comes back by itself. */
export type ConnectionState = Pick<Machine, "online" | "deploy_phase" | "deploy_error" | "link_switch">;

/** Offline on purpose: an update restarting its node, or a switch to Persona Link reconnecting it (#10662). Pure, so
 *  the machine alerts read it without counting as a deployment read (lib/machine-alerts.ts). */
export function disconnectExpected(m: ConnectionState): boolean {
  return !m.online && ((!m.deploy_error && (m.deploy_phase === "switching" || m.deploy_phase === "restarting" || m.deploy_phase === "confirming")) || linkSwitchRunning(m.link_switch));
}

/** Whether the computer mid of this list comes back by itself: for a view that reads no more of it. */
export const returningIn = (machines: readonly (ConnectionState & { id: string })[], mid: string): boolean => {
  const m = machines.find((x) => x.id === mid);
  return Boolean(m && disconnectExpected(m));
};

/** The state word of a computer that is not connected (a tag, a list's second line): `offline`, or Reconnecting while it
 *  comes back by itself. Every place that says a computer's state asks here, so none says Offline beside a card that
 *  waits for it. Why something cannot be done there (a picker, a refused action) keeps its own words. */
export const awayWord = (m: ConnectionState | undefined, offline: string): string => m && disconnectExpected(m) ? t("machines.returning") : offline;

/** The same for a sentence: a section with nothing to show until the computer is back. */
export const awayLine = (m: ConnectionState | undefined, offline: string): string => m && disconnectExpected(m) ? t("machines.waiting_node") : offline;

/** The hub advertises remote updates. Older hubs could only update SSH nodes. */
export function supportsDeployment(m: Machine): boolean {
  return m.kind !== "local" && (m.can_deploy ?? (m.kind !== "link" && m.kind !== "service"));
}
