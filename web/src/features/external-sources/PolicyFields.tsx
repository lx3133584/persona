import { cloneElement, useId, useState, type ReactElement, type ReactNode } from "react";
import { t } from "../../i18n";
import { cx } from "../../ui/atoms";
import { Disclosure } from "../../views/settings/ProviderFields";
import { settingsInputClass } from "../../views/settings/SettingsParts";
import {
  useExternalRuleCapabilities,
  type ExternalChatKind,
  type ExternalPolicy,
  type ExternalRuleCapabilities,
  type PolicyBaseline,
  type PolicySource,
  type PreFilter,
} from "./api";
import {
  ACTION_ROLES,
  allowsInterval,
  CHAT_KINDS,
  FILTER_FIELDS,
  FORWARD_MODES,
  hasPreFilterContent,
  MAX_INTERVAL,
  MIN_INTERVAL,
  NEW_ITEM_POLICIES,
  type PolicyDraft,
  type PreFilterDraft,
  type TriBoolDraft,
} from "./draft";

export const externalFieldClass = cx(settingsInputClass, "min-h-11 min-w-0 text-meta");

export function ExternalField({ label, hint, children }: {
  label: string; hint?: ReactNode; children: ReactElement<{ id?: string; "aria-describedby"?: string }>;
}) {
  const id = useId();
  const hintId = `${id}-hint`;
  return (
    <div className="flex min-w-0 flex-col gap-1">
      <label htmlFor={id} className="text-meta font-medium text-ink-2">{label}</label>
      {cloneElement(children, { id, "aria-describedby": hint ? hintId : undefined })}
      {hint && <div id={hintId} className="text-submeta leading-snug text-ink-3 [overflow-wrap:anywhere]">{hint}</div>}
    </div>
  );
}

export const policyOptionLabel = (value: string) => t(`external-sources.option_${value}`);
const originLabel = (source: PolicySource) => t(`external-sources.from_${source}`);

function Origin({ baseline, field, overridden, overrideSource }: {
  baseline?: PolicyBaseline;
  field: keyof ExternalPolicy;
  overridden: boolean;
  overrideSource: "binding" | "channel";
}) {
  const source = overridden ? overrideSource : baseline?.provenance[field]?.source;
  return source ? <span data-policy-origin={source}>{originLabel(source)}</span> : null;
}

function PolicyChoice<T extends string>({ label, value, options, inherited, origin, onChange }: {
  label: string;
  value: T | "";
  options: readonly T[];
  inherited?: T;
  origin: ReactNode;
  onChange: (value: T | "") => void;
}) {
  const hint = !value && inherited ? <>{policyOptionLabel(inherited)}{" · "}{origin}</> : origin;
  return (
    <ExternalField label={label} hint={hint}>
      <select className={externalFieldClass} value={value} onChange={(e) => onChange(e.target.value as T | "")}>
        <option value="">{t("external-sources.inherit")}</option>
        {options.map((choice) => <option key={choice} value={choice}>{policyOptionLabel(choice)}</option>)}
      </select>
    </ExternalField>
  );
}

function ChatKindToggles({
  label,
  selected,
  onChange,
}: {
  label: string;
  selected: readonly ExternalChatKind[];
  onChange: (next: ExternalChatKind[]) => void;
}) {
  const toggle = (kind: ExternalChatKind) => {
    const next = selected.includes(kind)
      ? selected.filter((item) => item !== kind)
      : [...selected, kind];
    onChange(next);
  };
  return (
    <div className="flex min-w-0 flex-col gap-1.5">
      <span className="text-meta font-medium text-ink-2">{label}</span>
      <div className="flex flex-wrap gap-1.5">
        {CHAT_KINDS.map((kind) => {
          const active = selected.includes(kind);
          return (
            <button
              key={kind}
              type="button"
              aria-pressed={active}
              onClick={() => toggle(kind)}
              className={cx(
                "min-h-9 rounded-md border px-2.5 py-1 text-submeta transition-colors",
                active
                  ? "border-accent bg-accent-soft text-accent font-medium"
                  : "border-line bg-surface text-ink-2 hover:bg-hover",
              )}
            >
              {t(`external-sources.chat_kind_${kind}`)}
            </button>
          );
        })}
      </div>
    </div>
  );
}

function TriBoolChoice({
  label,
  value,
  emptyLabel,
  trueLabel,
  falseLabel,
  hint,
  onChange,
}: {
  label: string;
  value: TriBoolDraft;
  emptyLabel: string;
  trueLabel: string;
  falseLabel: string;
  hint?: ReactNode;
  onChange: (next: TriBoolDraft) => void;
}) {
  return (
    <ExternalField label={label} hint={hint}>
      <select className={externalFieldClass} value={value} onChange={(e) => onChange(e.target.value as TriBoolDraft)}>
        <option value="">{emptyLabel}</option>
        <option value="true">{trueLabel}</option>
        <option value="false">{falseLabel}</option>
      </select>
    </ExternalField>
  );
}

export function PreFilterEditorFields({
  value,
  onChange,
  capabilities,
}: {
  value: PreFilterDraft;
  onChange: (next: PreFilterDraft) => void;
  capabilities: ExternalRuleCapabilities;
}) {
  const set = <K extends keyof PreFilterDraft,>(key: K, next: PreFilterDraft[K]) => onChange({ ...value, [key]: next });
  return (
    <div className="space-y-3">
      <div className="grid gap-3 sm:grid-cols-2">
        {FILTER_FIELDS.map((field) => (
          <ExternalField key={field} label={t(`external-sources.${field}`)}>
            <textarea
              className={cx(externalFieldClass, "h-auto resize-y py-2")}
              rows={2}
              value={value[field]}
              onChange={(e) => set(field, e.target.value)}
            />
          </ExternalField>
        ))}
      </div>
      {capabilities.rulesV2 && (
        <div className="space-y-3 border-t border-line pt-3">
          <ChatKindToggles
            label={t("external-sources.chat_kinds")}
            selected={value.chatKinds}
            onChange={(next) => set("chatKinds", next)}
          />
          <TriBoolChoice
            label={t("external-sources.at_me")}
            value={value.atMe}
            emptyLabel={t("external-sources.option_any")}
            trueLabel={t("external-sources.at_me_required")}
            falseLabel={t("external-sources.at_me_absent")}
            onChange={(next) => set("atMe", next)}
          />
        </div>
      )}
      {capabilities.rulesV3 && (
        <div className="grid gap-3 border-t border-line pt-3 sm:grid-cols-2">
          <ExternalField label={t("external-sources.content_patterns")} hint={t("external-sources.content_patterns_hint")}>
            <textarea
              className={cx(externalFieldClass, "h-auto resize-y py-2 font-mono")}
              rows={2}
              value={value.contentRegexes}
              onChange={(e) => set("contentRegexes", e.target.value)}
            />
          </ExternalField>
          <ExternalField label={t("external-sources.url_patterns")} hint={t("external-sources.url_patterns_hint")}>
            <textarea
              className={cx(externalFieldClass, "h-auto resize-y py-2 font-mono")}
              rows={2}
              value={value.urlRegexes}
              onChange={(e) => set("urlRegexes", e.target.value)}
            />
          </ExternalField>
        </div>
      )}
      {capabilities.rulesV2 && (
        <div className="space-y-3 border-t border-line pt-3">
          <p className="text-meta font-medium text-ink">{t("external-sources.exclude_section")}</p>
          <ChatKindToggles
            label={t("external-sources.exclude_chat_kinds")}
            selected={value.excludeChatKinds}
            onChange={(next) => set("excludeChatKinds", next)}
          />
          <TriBoolChoice
            label={t("external-sources.exclude_at_me")}
            value={value.excludeAtMe}
            emptyLabel={t("external-sources.option_none")}
            trueLabel={t("external-sources.at_me_required")}
            falseLabel={t("external-sources.at_me_absent")}
            onChange={(next) => set("excludeAtMe", next)}
          />
          <div className="grid gap-3 sm:grid-cols-2">
            <ExternalField label={t("external-sources.exclude_senders")}>
              <textarea
                className={cx(externalFieldClass, "h-auto resize-y py-2")}
                rows={2}
                value={value.excludeSenders}
                onChange={(e) => set("excludeSenders", e.target.value)}
              />
            </ExternalField>
            <ExternalField label={t("external-sources.exclude_keywords")}>
              <textarea
                className={cx(externalFieldClass, "h-auto resize-y py-2")}
                rows={2}
                value={value.excludeKeywords}
                onChange={(e) => set("excludeKeywords", e.target.value)}
              />
            </ExternalField>
            {capabilities.rulesV3 && (
              <>
                <ExternalField label={t("external-sources.exclude_content_patterns")}>
                  <textarea
                    className={cx(externalFieldClass, "h-auto resize-y py-2 font-mono")}
                    rows={2}
                    value={value.excludeContentRegexes}
                    onChange={(e) => set("excludeContentRegexes", e.target.value)}
                  />
                </ExternalField>
                <ExternalField label={t("external-sources.exclude_url_patterns")}>
                  <textarea
                    className={cx(externalFieldClass, "h-auto resize-y py-2 font-mono")}
                    rows={2}
                    value={value.excludeUrlRegexes}
                    onChange={(e) => set("excludeUrlRegexes", e.target.value)}
                  />
                </ExternalField>
              </>
            )}
          </div>
        </div>
      )}
    </div>
  );
}

function InheritedFilter({ filter }: { filter?: PreFilter }) {
  if (!filter) return null;
  if (!hasPreFilterContent(filter)) return <p>{t("external-sources.no_filter")}</p>;
  const rows: { key: string; label: string; value: string }[] = [];
  for (const field of FILTER_FIELDS) {
    if (filter[field]?.length) {
      rows.push({ key: field, label: t(`external-sources.${field}`), value: filter[field]!.join(" · ") });
    }
  }
  if (filter.chat_kinds?.length) {
    rows.push({
      key: "chat_kinds",
      label: t("external-sources.chat_kinds"),
      value: filter.chat_kinds.map((k) => t(`external-sources.chat_kind_${k}`)).join(" · "),
    });
  }
  if (filter.at_me !== undefined) {
    rows.push({
      key: "at_me",
      label: t("external-sources.at_me"),
      value: t(filter.at_me ? "external-sources.at_me_required" : "external-sources.at_me_absent"),
    });
  }
  if (filter.content_regexes?.length) {
    rows.push({ key: "content_regexes", label: t("external-sources.content_patterns"), value: filter.content_regexes.join(" · ") });
  }
  if (filter.url_regexes?.length) {
    rows.push({ key: "url_regexes", label: t("external-sources.url_patterns"), value: filter.url_regexes.join(" · ") });
  }
  if (filter.exclude) {
    const exParts: string[] = [];
    if (filter.exclude.chat_kinds?.length) {
      exParts.push(filter.exclude.chat_kinds.map((k) => t(`external-sources.chat_kind_${k}`)).join(", "));
    }
    if (filter.exclude.senders?.length) exParts.push(filter.exclude.senders.join(", "));
    if (filter.exclude.keywords?.length) exParts.push(filter.exclude.keywords.join(", "));
    if (filter.exclude.content_regexes?.length) exParts.push(filter.exclude.content_regexes.join(", "));
    if (filter.exclude.url_regexes?.length) exParts.push(filter.exclude.url_regexes.join(", "));
    if (exParts.length) {
      rows.push({ key: "exclude", label: t("external-sources.exclude_section"), value: exParts.join(" · ") });
    }
  }
  return (
    <dl className="space-y-1">
      {rows.map((row) => (
        <div className="flex flex-wrap gap-x-2" key={row.key}>
          <dt className="font-medium">{row.label}</dt>
          <dd>{row.value}</dd>
        </div>
      ))}
    </dl>
  );
}

export function PolicyFields({
  value,
  onChange,
  baseline,
  overrideSource,
  disabled,
  capabilities: propCapabilities,
}: {
  value: PolicyDraft;
  onChange: (draft: PolicyDraft) => void;
  baseline?: PolicyBaseline;
  overrideSource: "binding" | "channel";
  disabled?: boolean;
  capabilities?: ExternalRuleCapabilities;
}) {
  const storeCapabilities = useExternalRuleCapabilities();
  const capabilities = propCapabilities ?? storeCapabilities;
  const origin = (field: keyof ExternalPolicy, overridden: boolean) => (
    <Origin baseline={baseline} field={field} overridden={overridden} overrideSource={overrideSource} />
  );
  const [showAdvanced, setShowAdvanced] = useState(false);
  const set = <K extends keyof PolicyDraft,>(key: K, next: PolicyDraft[K]) => onChange({ ...value, [key]: next });
  const useInterval = allowsInterval(value.mode);
  const hasHardRuleConfigured = Boolean(
    value.silentRoute || value.priority.trim() || value.targetMachine.trim() || value.targetSession.trim() ||
    baseline?.policy.silent_route !== undefined || baseline?.policy.priority !== undefined || baseline?.policy.target_conversation,
  );
  const hasInheritedFilter = value.filter === "inherit" && hasPreFilterContent(baseline?.policy.pre_filter);
  return (
    <fieldset className="min-w-0 space-y-3" disabled={disabled}>
      <legend className="mb-2 text-card-title font-semibold text-ink">{t("external-sources.policy")}</legend>
      <div className="grid gap-3 sm:grid-cols-2">
        <PolicyChoice label={t("external-sources.mode")} value={value.mode} options={FORWARD_MODES}
          inherited={baseline?.policy.mode} origin={origin("mode", Boolean(value.mode))} onChange={(mode) => set("mode", mode)} />
        <ExternalField label={t("external-sources.interval")} hint={
          useInterval
            ? <>{origin("digest_interval_minutes", Boolean(value.interval))}{!baseline?.provenance.digest_interval_minutes && !value.interval && t("external-sources.interval_hint")}</>
            : t("external-sources.interval_hint")
        }>
          <input className={externalFieldClass} type="number" min={MIN_INTERVAL} max={MAX_INTERVAL} step={1}
            inputMode="numeric" value={useInterval ? value.interval : ""} disabled={!useInterval}
            placeholder={baseline?.policy.digest_interval_minutes?.toString() ?? t("external-sources.inherit")}
            onChange={(e) => set("interval", e.target.value)} />
        </ExternalField>
        <PolicyChoice label={t("external-sources.role")} value={value.role} options={ACTION_ROLES}
          inherited={baseline?.policy.action_role} origin={origin("action_role", Boolean(value.role))} onChange={(role) => set("role", role)} />
        <PolicyChoice label={t("external-sources.new_item")} value={value.newItem} options={NEW_ITEM_POLICIES}
          inherited={baseline?.policy.new_item_policy} origin={origin("new_item_policy", Boolean(value.newItem))} onChange={(newItem) => set("newItem", newItem)} />
      </div>
      <div data-advanced-settings="policy">
        <Disclosure
          title={t("external-sources.advanced_filters")}
          open={showAdvanced}
          onToggle={() => setShowAdvanced((open) => !open)}
          badge={value.filter === "replace" || hasInheritedFilter || (capabilities.rulesV2 && hasHardRuleConfigured) ? t("external-sources.advanced_configured") : undefined}
        >
          <div className="space-y-4">
            {capabilities.rulesV2 && (
              <div className="space-y-3 border-b border-line pb-3">
                <p className="text-meta font-medium text-ink">{t("external-sources.routing_rules_section")}</p>
                <div className="grid gap-3 sm:grid-cols-2">
                  <TriBoolChoice
                    label={t("external-sources.silent_route")}
                    value={value.silentRoute}
                    emptyLabel={t("external-sources.inherit")}
                    trueLabel={t("external-sources.silent_route_on")}
                    falseLabel={t("external-sources.silent_route_off")}
                    hint={origin("silent_route", Boolean(value.silentRoute))}
                    onChange={(next) => set("silentRoute", next)}
                  />
                  <ExternalField label={t("external-sources.priority")} hint={
                    <>{origin("priority", Boolean(value.priority.trim()))}{" "}{t("external-sources.priority_hint")}</>
                  }>
                    <input
                      className={externalFieldClass}
                      type="number"
                      step={1}
                      inputMode="numeric"
                      value={value.priority}
                      placeholder={baseline?.policy.priority?.toString() ?? t("external-sources.inherit")}
                      onChange={(e) => set("priority", e.target.value)}
                    />
                  </ExternalField>
                  <ExternalField label={t("external-sources.target_machine")} hint={origin("target_conversation", Boolean(value.targetMachine.trim() || value.targetSession.trim()))}>
                    <input
                      className={externalFieldClass}
                      value={value.targetMachine}
                      placeholder={baseline?.policy.target_conversation?.machine_id ?? t("external-sources.optional")}
                      onChange={(e) => set("targetMachine", e.target.value)}
                    />
                  </ExternalField>
                  <ExternalField label={t("external-sources.target_session")} hint={t("external-sources.target_conversation_hint")}>
                    <input
                      className={externalFieldClass}
                      value={value.targetSession}
                      placeholder={baseline?.policy.target_conversation?.session_id ?? t("external-sources.optional")}
                      onChange={(e) => set("targetSession", e.target.value)}
                    />
                  </ExternalField>
                </div>
              </div>
            )}
            <ExternalField label={t("external-sources.filter")} hint={
              <div className="space-y-1">
                {origin("pre_filter", value.filter === "replace")}
                {value.filter === "inherit" && <InheritedFilter filter={baseline?.policy.pre_filter} />}
                {value.filter === "replace" && <p>{t("external-sources.filter_hint")}</p>}
              </div>
            }>
              <select className={externalFieldClass} value={value.filter} onChange={(e) => set("filter", e.target.value === "replace" ? "replace" : "inherit")}>
                <option value="inherit">{t("external-sources.inherit")}</option>
                <option value="replace">{t("external-sources.filter_custom")}</option>
              </select>
            </ExternalField>
            {value.filter === "replace" && (
              <PreFilterEditorFields
                value={value}
                onChange={(nextFilter) => onChange({ ...value, ...nextFilter })}
                capabilities={capabilities}
              />
            )}
          </div>
        </Disclosure>
      </div>
    </fieldset>
  );
}
