// Reusable channel default-policy summary row for integrations_v2 Data Flow and service detail views (#18077).
// Displays the active channel default policy in plain language and refreshes immediately when saved in ChannelDefaultsDialog.
import { useCallback, useEffect, useMemo, useState, type ReactNode } from "react";
import { t } from "../../i18n";
import type { IconName } from "../../ui/icons";
import { Group, Row } from "../../views/settings/SettingsParts";
import {
  isExternalSourcesUnsupported,
  readExternalPoliciesBatch,
  readExternalPolicy,
  type ExternalPolicy,
  type ExternalRef,
} from "./api";
import { ChannelDefaultsDialog, type ChannelChoice } from "./ChannelDefaultsDialog";
import { hasPreFilterContent, refKey } from "./draft";
import { policyOptionLabel } from "./PolicyFields";
import { externalRefLabel } from "./ReferenceFields";
import { useExternalRead } from "./useExternalRead";

/** Formats a channel-level external policy into a concise plain-language summary line. */
export function formatPolicySummary(policy?: ExternalPolicy): string {
  if (!policy) return t("external-sources.summary_inherit_default");
  const parts: string[] = [];
  if (policy.mode) {
    if (policy.mode === "digest" && policy.digest_interval_minutes) {
      parts.push(t("external-sources.summary_digest_interval", { minutes: policy.digest_interval_minutes }));
    } else {
      parts.push(policyOptionLabel(policy.mode));
    }
  } else if (policy.digest_interval_minutes) {
    parts.push(t("external-sources.summary_digest_interval", { minutes: policy.digest_interval_minutes }));
  }
  if (policy.action_role) parts.push(policyOptionLabel(policy.action_role));
  if (policy.new_item_policy) parts.push(policyOptionLabel(policy.new_item_policy));
  if (policy.silent_route) parts.push(t("external-sources.silent_route_on"));
  if (policy.target_conversation?.session_id) parts.push(t("external-sources.summary_direct_route"));
  if (policy.pre_filter !== undefined) {
    parts.push(hasPreFilterContent(policy.pre_filter) ? t("external-sources.summary_custom_filter") : t("external-sources.no_filter"));
  }
  return parts.length > 0 ? parts.join(" · ") : t("external-sources.summary_inherit_default");
}

export interface PolicySummaryRowProps {
  manager: string;
  /** Canonical channel reference to read and summarize (e.g. `{ provider: "github" }`). */
  externalRef: ExternalRef;
  /** Row label (defaults to `externalRefLabel(externalRef)`). */
  label?: string;
  /** Optional leading icon token. */
  icon?: IconName;
  /** Optional helper sentence shown above the active policy summary. */
  description?: string;
  /** Locks ChannelDefaultsDialog to this provider when opened from a single-service detail page. */
  fixedProvider?: string;
  /** Locks ChannelDefaultsDialog to this channel when editing a single account. */
  fixedChannel?: string;
  /** Choices offered in ChannelDefaultsDialog; `externalRef` is always placed first as the initial selection. */
  channels?: readonly ChannelChoice[];
  /** Increment to force re-reading the saved policy from the server. */
  reloadKey?: number;
  /** Optional anchor attribute for Settings row discovery. */
  anchor?: string;
  /** Called after saving in ChannelDefaultsDialog so sibling rows or containers can refresh. */
  onSaved?: (savedRef: ExternalRef, savedPolicy: ExternalPolicy) => void;
  /** Reports whether this policy endpoint is supported so parent containers can hide empty frames on 404/501. */
  onSupportedChange?: (key: string, supported: boolean) => void;
  /** Pre-fetched policy state from a batched PolicySummaryGroup read (avoids per-row N+1 GET requests). */
  prefetched?: {
    policy?: ExternalPolicy;
    loading: boolean;
    error?: unknown;
  };
}

export function PolicySummaryRow({
  manager,
  externalRef,
  label,
  icon,
  description,
  fixedProvider,
  fixedChannel,
  channels,
  reloadKey = 0,
  anchor,
  onSaved,
  onSupportedChange,
  prefetched,
}: PolicySummaryRowProps) {
  const [open, setOpen] = useState(false);
  const [localRefresh, setLocalRefresh] = useState(0);
  const targetKey = refKey(externalRef);
  const refJSON = JSON.stringify(externalRef);
  const scopeKey = `${manager}:${targetKey}`;
  const [optimistic, setOptimistic] = useState<{ scope: string; base?: ExternalPolicy; policy: ExternalPolicy } | null>(null);

  const read = useCallback(
    (signal: AbortSignal) => {
      void reloadKey;
      void localRefresh;
      return readExternalPolicy(manager, JSON.parse(refJSON) as ExternalRef, signal);
    },
    [manager, refJSON, reloadKey, localRefresh],
  );
  const saved = useExternalRead(prefetched ? null : read);
  const loading = prefetched ? prefetched.loading : saved.loading;
  const error = prefetched ? prefetched.error : saved.error;
  const serverPolicy = prefetched ? prefetched.policy : saved.data?.policy;
  const unsupported = isExternalSourcesUnsupported(error);

  useEffect(() => {
    if (!onSupportedChange) return;
    if (unsupported) onSupportedChange(targetKey, false);
    else if (!loading) onSupportedChange(targetKey, true);
  }, [onSupportedChange, loading, targetKey, unsupported]);

  const rowLabel = label ?? externalRefLabel(externalRef);
  const dialogChannels = useMemo<ChannelChoice[]>(() => {
    const ordered = new Map<string, ChannelChoice>();
    ordered.set(targetKey, { ref: externalRef, label: rowLabel });
    for (const choice of channels ?? []) {
      const key = refKey(choice.ref);
      if (!ordered.has(key)) ordered.set(key, choice);
    }
    return [...ordered.values()];
  }, [channels, externalRef, rowLabel, targetKey]);

  if (unsupported) return null;

  const optimisticPolicy = optimistic?.scope === scopeKey && (loading || optimistic.base === serverPolicy)
    ? optimistic.policy
    : undefined;
  const activePolicy = optimisticPolicy ?? serverPolicy;
  const summaryText = activePolicy !== undefined
    ? formatPolicySummary(activePolicy)
    : loading
      ? t("external-sources.summary_loading")
      : t("external-sources.summary_unavailable");

  const handleSaved = (savedRef: ExternalRef, savedPolicy: ExternalPolicy) => {
    if (refKey(savedRef) === targetKey) {
      setOptimistic({ scope: scopeKey, base: serverPolicy, policy: savedPolicy });
      if (!prefetched) setLocalRefresh((n) => n + 1);
    }
    onSaved?.(savedRef, savedPolicy);
  };

  const hint = description ? (
    <>
      <span className="block">{description}</span>
      <span className="mt-0.5 block text-ink-2" data-policy-summary={targetKey}>{summaryText}</span>
    </>
  ) : (
    <span className="text-ink-2" data-policy-summary={targetKey}>{summaryText}</span>
  );

  return (
    <div data-policy-summary-row={targetKey} data-policy-provider={externalRef.provider}>
      <Row
        anchor={anchor ?? `policy-summary-${externalRef.provider}`}
        icon={icon}
        label={rowLabel}
        hint={hint}
        wrapHint
        onClick={() => setOpen(true)}
      />
      {open && (
        <ChannelDefaultsDialog
          manager={manager}
          provider={fixedProvider}
          channel={fixedChannel}
          channels={dialogChannels}
          onClose={() => setOpen(false)}
          onSaved={handleSaved}
        />
      )}
    </div>
  );
}

const EMPTY_UNSUPPORTED = new Set<string>();

export interface PolicySummaryGroupItem {
  externalRef: ExternalRef;
  label?: string;
  icon?: IconName;
  description?: string;
  fixedProvider?: string;
  fixedChannel?: string;
  anchor?: string;
}

export interface PolicySummaryGroupProps {
  manager: string;
  items: readonly PolicySummaryGroupItem[];
  channels?: readonly ChannelChoice[];
  reloadKey?: number;
  anchor?: string;
  title?: ReactNode;
  footer?: ReactNode;
  /** Optional sibling rows placed before the policy rows (e.g. inbox/archive toggles). */
  leadingRows?: ReactNode;
  /** Optional sibling rows placed after the policy rows (e.g. subscriptions or knowledge scope). */
  extraRows?: ReactNode;
  /** Set true when leadingRows or extraRows render visible rows even if all policy rows are unsupported (404). */
  hasOtherRows?: boolean;
  /** Force batched policy lookup even for a single item (defaults to true whenever items.length > 1). */
  batch?: boolean;
  onSaved?: (savedRef: ExternalRef, savedPolicy: ExternalPolicy) => void;
}

/**
 * Self-hiding container for one or more PolicySummaryRow entries.
 * Batches multi-item policy reads via POST /assistant/external-source-policies/batch (with silent old-hub fallback)
 * and unmounts the entire Group card whenever every policy endpoint reports 404/unsupported and no other rows are present,
 * preventing 0px ghost cards with floating titles or footers.
 */
export function PolicySummaryGroup({
  manager,
  items,
  channels,
  reloadKey = 0,
  anchor,
  title,
  footer,
  leadingRows,
  extraRows,
  hasOtherRows = false,
  batch,
  onSaved,
}: PolicySummaryGroupProps) {
  const useBatch = (batch ?? items.length > 1) && items.length > 0;
  const [localBatchRefresh, setLocalBatchRefresh] = useState(0);
  const refsJSON = useMemo(() => JSON.stringify(items.map((item) => item.externalRef)), [items]);
  const itemsKey = useMemo(() => items.map((item) => refKey(item.externalRef)).join("|"), [items]);
  const scopeKey = `${manager}:${reloadKey}:${itemsKey}`;
  const [unsupported, setUnsupported] = useState<{ scope: string; keys: ReadonlySet<string> }>({
    scope: "",
    keys: EMPTY_UNSUPPORTED,
  });
  const unsupportedKeys = unsupported.scope === scopeKey ? unsupported.keys : EMPTY_UNSUPPORTED;

  const batchRead = useCallback(
    (signal: AbortSignal) => {
      void reloadKey;
      void localBatchRefresh;
      return readExternalPoliciesBatch(manager, JSON.parse(refsJSON) as ExternalRef[], signal);
    },
    [manager, refsJSON, reloadKey, localBatchRefresh],
  );
  const batchState = useExternalRead(useBatch ? batchRead : null);
  const batchUnsupported = useBatch && isExternalSourcesUnsupported(batchState.error);
  const policyByKey = useMemo(() => {
    const map = new Map<string, ExternalPolicy>();
    for (const row of batchState.data?.policies ?? []) {
      if (row?.external_ref) map.set(refKey(row.external_ref), row.policy ?? {});
    }
    return map;
  }, [batchState.data]);

  const handleSupportedChange = useCallback((key: string, supported: boolean) => {
    setUnsupported((prev) => {
      const current = prev.scope === scopeKey ? prev.keys : EMPTY_UNSUPPORTED;
      const has = current.has(key);
      if (supported && !has) return prev.scope === scopeKey ? prev : { scope: scopeKey, keys: EMPTY_UNSUPPORTED };
      if (!supported && has) return prev;
      const next = new Set(current);
      if (supported) next.delete(key);
      else next.add(key);
      return { scope: scopeKey, keys: next };
    });
  }, [scopeKey]);

  const handleItemSaved = useCallback((savedRef: ExternalRef, savedPolicy: ExternalPolicy) => {
    if (useBatch) setLocalBatchRefresh((n) => n + 1);
    onSaved?.(savedRef, savedPolicy);
  }, [useBatch, onSaved]);

  const visibleItems = useMemo(
    () => (batchUnsupported ? [] : items.filter((item) => !unsupportedKeys.has(refKey(item.externalRef)))),
    [batchUnsupported, items, unsupportedKeys],
  );

  if (visibleItems.length === 0 && !hasOtherRows) return null;

  return (
    <Group anchor={anchor} title={title} footer={footer}>
      {leadingRows}
      {visibleItems.map((item) => {
        const key = refKey(item.externalRef);
        return (
          <PolicySummaryRow
            key={key}
            manager={manager}
            externalRef={item.externalRef}
            label={item.label}
            icon={item.icon}
            description={item.description}
            fixedProvider={item.fixedProvider}
            fixedChannel={item.fixedChannel}
            channels={channels}
            reloadKey={reloadKey}
            anchor={item.anchor}
            onSaved={handleItemSaved}
            onSupportedChange={useBatch ? undefined : handleSupportedChange}
            prefetched={useBatch ? {
              policy: batchState.data ? (policyByKey.get(key) ?? {}) : undefined,
              loading: batchState.loading,
              error: batchState.error,
            } : undefined}
          />
        );
      })}
      {extraRows}
    </Group>
  );
}
