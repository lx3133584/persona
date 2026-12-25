// A Claude Code model_refusal_* record (#2528), loaded only when such a record is in the transcript. Keeping this
// notice and its words outside the eagerly loaded Lines module keeps rare recovery UI off the first screen.
import { useId, useSyncExternalStore } from "react";
import { refusalFacts } from "../../lib/model-fallback";
import { hasModelPicker, requestModelPicker, watchModelPickers } from "../../lib/model-switch";
import { terminalRefusal } from "../../lib/refusal-public";
import { whenExact } from "../../lib/format";
import type { Item } from "../../lib/types";
import { Button } from "../../ui/atoms";
import { Icon } from "../../ui/icons";
import { t } from "../../i18n";
import { ModelChangeDivider } from "./ModelChangeDivider";
import { assistantPickerKey } from "./ModelPill";

/** A refusal in the chat, said once and quietly in every chat (#23233; a terminal session too, #24276): no card, the
 * chat's model divider with the reason ("Opus 5.5 → Opus 5 · ⚠ Refused"), and only where the exchange's own divider
 * does not say the switch already (Lines skips it then). The record itself (category, explanation, the refusal's
 * words) is the fallback card's Original over the composer while the fallback lasts. A refusal without a switch is the
 * same quiet line; one that stopped the turn says its category and that nothing sends it again. `chat`: the Persona
 * conversation that stands on this stop now. Under the line is then the way on, which has to stay in reach
 * (docs/architecture/core-ui-governance.md, recovery): the conversation's own model panel, and that going on takes a
 * message, since a switch sends none. Where that panel is not on the page (a read-only one), there is only the line. */
export function RefusalNotice({ item, chat }: { item: Item; chat?: { mid: string; sid: string } }) {
  const r = item.model_refusal!;
  const f = refusalFacts(r);
  if (r.subtype === "model_refusal_fallback" && f.fallback) return <ModelChangeDivider from={f.original} to={f.fallback} refusal={{ category: f.category }} />;
  const words = !terminalRefusal(r) ? t("chat-refusal.plain_refused")
    : f.category ? t("chat-refusal.stopped", { category: f.category }) : t("chat-refusal.stopped_unknown");
  const line = (
    <div role="separator" aria-label={words} title={whenExact(item.ts)} data-testid="refusal-notice" className="flex min-w-0 items-center gap-2.5 py-2 text-submeta text-orange select-none">
      <span aria-hidden className="h-px min-w-4 flex-1 bg-line-strong" />
      <span aria-hidden className="flex min-w-0 items-center gap-1.5">
        <Icon name="warning" size={12} className="shrink-0" />
        <span className="min-w-0 text-center">{words}</span>
      </span>
      <span aria-hidden className="h-px min-w-4 flex-1 bg-line-strong" />
    </div>
  );
  return chat && terminalRefusal(r) ? <div>{line}<WayOn picker={assistantPickerKey(chat.mid, chat.sid)} /></div> : line;
}

/** The way on under the stop a conversation stands on: nothing while its model panel (`picker`) is not on the page. */
function WayOn({ picker }: { picker: string }) {
  const hint = useId();
  const pickable = useSyncExternalStore(watchModelPickers, () => hasModelPicker(picker), () => false);
  if (!pickable) return null;
  const recover = () => requestModelPicker(picker);
  return (
    <div className="flex flex-wrap items-center justify-center gap-x-2.5 gap-y-1 pb-2 text-submeta text-ink-2">
      <Button size="sm" className="touch-hit" aria-describedby={hint} onClick={recover}>{t("chat-refusal.switch_go_on")}</Button>
      <span id={hint}>{t("chat-refusal.switch_go_on_hint")}</span>
    </div>
  );
}
