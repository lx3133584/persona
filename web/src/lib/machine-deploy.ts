import { t } from "../i18n";
import type { Machine } from "./types";
import { awayLine, disconnectExpected, supportsDeployment } from "./machine-connection-state";
export { disconnectExpected, linkSwitchRunning } from "./machine-connection-state";

const PHASES = {
  switching: { label: t("lib-machine-deploy.switching"), message: t("lib-machine-deploy.switching_message") },
  waiting_idle: { label: t("lib-machine-deploy.waiting_idle"), message: t("lib-machine-deploy.waiting_idle_message") },
  transferring: { label: t("lib-machine-deploy.transferring"), message: t("lib-machine-deploy.transferring_message") },
  draining: { label: t("lib-machine-deploy.draining"), message: t("lib-machine-deploy.draining_message") },
  restarting: { label: t("lib-machine-deploy.restarting"), message: t("lib-machine-deploy.restarting_message") },
  confirming: { label: t("lib-machine-deploy.confirming"), message: t("lib-machine-deploy.confirming_message") },
} satisfies Record<NonNullable<Machine["deploy_phase"]>, { label: string; message: string }>;

/** Older hubs can deploy SSH nodes, but never advertised an update path for linked nodes. */
export function machineDeployment(m: Machine) {
  const linked = m.kind === "link" || m.kind === "service";
  const supported = supportsDeployment(m);
  const phase = m.deploy_phase && PHASES[m.deploy_phase];
  const busy = !!(m.deploying || m.deploy_phase);
  const canDeploy = supported && (!linked || m.online);
  const newer = !busy && m.node_build_order === "newer";
  const unclear = !busy && m.node_build_order === "unclear";
  // How to update it some other way is nothing to say about a computer that needs no update.
  const reason = newer ? "" : !supported
    ? m.deploy_reason || (m.kind === "local"
      ? t("lib-machine-deploy.reason_local")
      : linked
        ? t("lib-machine-deploy.reason_linked")
        : t("lib-machine-deploy.reason_unsupported"))
    : !canDeploy ? awayLine(m, t("lib-machine-deploy.reason_offline")) : "";
  return {
    visible: !!(m.node_mismatch || busy || m.deploy_error || (m.legacy_runners ?? 0) > 0),
    busy,
    /** It runs a newer build than Redeploy would install: no update is offered, and going back is asked for by name. */
    newer,
    expectedDisconnect: disconnectExpected(m),
    supported,
    canDeploy: canDeploy && !busy,
    label: busy ? phase?.label || t("lib-machine-deploy.deploying") : t(newer ? "lib-machine-deploy.go_back" : "lib-machine-deploy.redeploy"),
    message: busy ? phase?.message || t("lib-machine-deploy.deploying_message") : newer ? t("lib-machine-deploy.newer")
      : m.node_mismatch ? t(unclear ? "lib-machine-deploy.unclear" : "lib-machine-deploy.mismatch") : (m.legacy_runners ?? 0) > 0 ? t("lib-machine-deploy.legacy_runners", { version: m.node_version || "", count: m.legacy_runners! }) : "",
    error: m.deploy_error ? t("lib-machine-deploy.last_failed", { error: m.deploy_error }) : "",
    reason,
  };
}

/** The build a computer runs and the one to be installed in its place. */
export interface NodeBuilds {
  node_version: string;
  node_target: string;
}

/** What the user is asked before Redeploy replaces a build that is, or may be, the newer one. It is made once, when it
 *  is asked: the yes to it is for the two builds it names, whatever the computer or the server runs by then. */
export interface ReplaceQuestion {
  title: string;
  warning: string;
  builds: NodeBuilds;
}

/** undefined: an ordinary update, or an older hub, which does not say. */
export function replaceQuestion(m: Machine): ReplaceQuestion | undefined {
  const order = m.node_build_order;
  if (order !== "newer" && order !== "unclear") return undefined;
  const builds = { node_version: m.node_version ?? "", node_target: m.node_target ?? "" };
  const newer = order === "newer";
  return {
    title: t(newer ? "lib-machine-deploy.go_back_title" : "machines-alerts.redeploy_confirm_title", { machine: m.name }),
    warning: t(newer ? "lib-machine-deploy.go_back_warning" : "lib-machine-deploy.unclear_warning", { version: builds.node_version || "—", target: builds.node_target || "—" }),
    builds,
  };
}

/** The conservative sequence stays unchanged for nodes without hot-update support. */
export const legacyDeploymentSteps = ["waiting_idle", "transferring", "draining", "restarting", "confirming", "done"] as const;
export const hotDeploymentSteps = ["transferring", "switching", "done"] as const;
export const deploymentSteps = (hot: boolean) => hot ? hotDeploymentSteps : legacyDeploymentSteps;
