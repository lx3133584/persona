import { useState } from "react";
import { api, ApiError, enc, errorText } from "../../lib/api";
import { machineDeployment, replaceQuestion, type NodeBuilds, type ReplaceQuestion } from "../../lib/machine-deploy";
import type { Manager } from "../../lib/managers";
import { getState, refresh } from "../../lib/store";
import type { Machine } from "../../lib/types";
import { Button, cx, Dialog, toast } from "../../ui/atoms";
import { formatList, t } from "../../i18n";

// The card, detail and alert sheet share admission while a request is out, before the hub's phase is published.
const deployRequests = new Set<string>();

/** The update action both the deployment strip and the node self-check use: the same request, the same capability checks. */
export function useDeploy(machine: Machine) {
  const [pending, setPending] = useState(false);
  // why the last request was refused (the alert sheet's stepper says it in place); "" when it went or none was made
  const [error, setError] = useState("");
  const deployment = machineDeployment(machine);

  /** `confirmed`: the two builds of the question the user said yes to (replaceQuestion); without it only an ordinary
   *  update goes. The hub refuses either once the builds are not the ones shown. */
  const deploy = async (confirmed?: NodeBuilds) => {
    const current = getState().machines.find((m) => m.id === machine.id) ?? machine;
    if (deployRequests.has(machine.id) || !machineDeployment(current).canDeploy) return false;
    deployRequests.add(machine.id);
    setPending(true);
    setError("");
    try {
      await api(`/machines/${enc(machine.id)}/deploy`, { method: "POST", body: JSON.stringify({ asks: true, confirmed }) });
      await refresh().catch(() => {});
      return true;
    } catch (e) {
      setError(errorText(e));
      toast(t("machines-machinedeploy.failed", { error: errorText(e) }), "error");
      if (e instanceof ApiError && e.code === "node_builds_changed") await refresh().catch(() => {});
      return false;
    } finally {
      deployRequests.delete(machine.id);
      setPending(false);
    }
  };
  return { deployment, pending, deploy, error };
}

/** The button that updates a computer. Replacing a build that is, or may be, the newer one is asked about first. */
export function DeployButton({ machine, use: { deployment, pending, deploy } }: { machine: Machine; use: Pick<ReturnType<typeof useDeploy>, "deployment" | "pending" | "deploy"> }) {
  const [asked, setAsked] = useState<ReplaceQuestion>();
  const press = () => {
    const question = replaceQuestion(machine);
    if (question) setAsked(question);
    else void deploy();
  };
  return (
    <>
      <Button tone="secondary" icon="retry" busy={deployment.busy || pending} disabled={!deployment.canDeploy || pending} title={deployment.reason || undefined} onClick={press}>
        {pending && !deployment.busy ? t("machines-machinedeploy.requesting") : deployment.label}
      </Button>
      <Dialog
        open={!!asked && !deployment.busy}
        onClose={() => setAsked(undefined)}
        title={asked?.title ?? ""}
        footer={
          <>
            <Button tone="quiet" onClick={() => setAsked(undefined)}>{t("common.cancel")}</Button>
            <Button tone="primary" disabled={!deployment.canDeploy || pending} testId="replace-confirm"
              onClick={() => { setAsked(undefined); void deploy(asked?.builds); }}>
              {deployment.label}
            </Button>
          </>
        }
      >
        <p className="break-words text-meta leading-relaxed text-ink-2">{asked?.warning}</p>
      </Dialog>
    </>
  );
}

/** The list and detail keep the same capability checks, stages and confirmation wording. */
/** `onDetails`: the Machines card's "Details", which opens the computer's alert sheet on the deployment. */
export function MachineDeploy({ machine, className, onDetails, hostedManagers }: { machine: Machine; className?: string; onDetails?: () => void; hostedManagers?: readonly Manager[] }) {
  const { deployment, pending, deploy } = useDeploy(machine);
  if (!deployment.visible && !deployment.newer) return null;
  const coLocatedNames = hostedManagers?.length && (deployment.supported || deployment.busy)
    ? formatList(hostedManagers.map((m) => m.name))
    : "";

  return (
    <div className={cx("mx-4 flex items-center gap-2 rounded-[8px] py-1.5 pl-2.5 pr-1.5 text-label", deployment.visible ? "bg-orange-tint text-orange" : "bg-field text-ink-2", (deployment.busy || (machine.legacy_runners ?? 0) > 0) && "flex-wrap", className)}>
      <div className={cx("min-w-0 flex-1 break-words", (deployment.busy || (machine.legacy_runners ?? 0) > 0) && "basis-48")} role="status">
        {deployment.message && <p>{deployment.message}</p>}
        {coLocatedNames && (
          <p className="mt-0.5 text-submeta text-ink-2" data-testid="deploy-co-located-note">
            {t("machines-machinedeploy.co_located_note", { names: coLocatedNames })}
          </p>
        )}
        {deployment.error && <p>{deployment.error}</p>}
        {deployment.reason && !deployment.busy && <p>{deployment.reason}</p>}
      </div>
      {(onDetails || deployment.supported || deployment.busy) && (
        <div className="ml-auto flex items-center gap-2">
          {onDetails && (
            <Button tone="quiet" size="sm" onClick={onDetails} testId="deploy-details">
              {t("machines-machinedeploy.details")}
            </Button>
          )}
          {(deployment.supported || deployment.busy) && (
            <DeployButton machine={machine} use={{ deployment, pending, deploy }} />
          )}
        </div>
      )}
    </div>
  );
}
