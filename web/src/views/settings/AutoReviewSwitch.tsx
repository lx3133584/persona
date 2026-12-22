import { t } from "../../i18n";
import type { api } from "../../lib/api";
import { Row, Switch } from "./SettingsParts";

/** The main switch of automatic code review (assistant.auto_review_enabled), as the hub reports it: the value in effect,
 *  on when it was never set. A hub from before the switch leaves it out, which is neither on nor off. */
export interface AutoReviewInfo {
  manager?: string;
  auto_review_enabled?: boolean;
}

/**
 * Saves the switch and answers what the server has afterwards. When the write is refused or not confirmed the server is
 * asked again, so the page never shows a value only this browser believes: `value` is what it said (undefined when it
 * could not be asked), and `error` is there only when the server does not have the value asked for.
 */
export async function saveAutoReview(request: typeof api, manager: string, on: boolean): Promise<{ value?: boolean; error?: unknown }> {
  const read = (r: AutoReviewInfo) =>
    r.manager === manager && typeof r.auto_review_enabled === "boolean" ? r.auto_review_enabled : undefined;
  try {
    const value = read(await request<AutoReviewInfo>("/assistant", { method: "PUT", json: { auto_review_enabled: on } }));
    if (value !== on) throw new Error(t("settings-assistantsettings.auto_review_unconfirmed"));
    return { value };
  } catch (error) {
    const value = await request<AutoReviewInfo>("/assistant").then(read, () => undefined);
    return value === on ? { value } : { value, error };
  }
}

/** The switch's row, shared by Settings v2 AutomationPage and legacy AssistantSettings. Which model reviews is set in
 *  Models and stays as it is; nothing is drawn for a hub without the switch. */
export function AutoReviewRow({ on, disabled, onChange }: { on?: boolean; disabled?: boolean; onChange: (on: boolean) => void }) {
  if (typeof on !== "boolean") return null;
  return (
    <Row
      anchor="auto-review"
      label={t("settings-assistantsettings.auto_review")}
      hint={t("settings-assistantsettings.auto_review_hint")}
      wrapHint
      wrapLabel
    >
      <Switch on={on} disabled={disabled} onChange={onChange} label={t("settings-assistantsettings.auto_review")} />
    </Row>
  );
}
