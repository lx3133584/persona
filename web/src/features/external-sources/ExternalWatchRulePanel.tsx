import { useCallback, useState } from "react";
import { t } from "../../i18n";
import { errorText } from "../../lib/api";
import { Button, cx, Dialog, Loading, toast } from "../../ui/atoms";
import { Group, Pill, RowFailed } from "../../views/settings/SettingsParts";
import {
  createExternalWatchRule,
  deleteExternalWatchRule,
  dryRunExternalRules,
  listExternalWatchRules,
  toExternalRuleRef,
  updateExternalWatchRule,
  useExternalRuleCapabilities,
  type ExternalChatKind,
  type ExternalFilterReason,
  type ExternalRef,
  type ExternalRuleDryRunMatch,
  type ExternalRuleDryRunResponse,
  type ExternalWatchRule,
  type ExternalWatchRuleAction,
  type ExternalWatchRuleStatus,
} from "./api";
import {
  CHAT_KINDS,
  hasPreFilterContent,
  preFilterInput,
  referenceDraft,
  referenceInput,
  watchRuleDraft,
  watchRuleWriteInput,
  type WatchRuleDraft,
} from "./draft";
import { ExternalField, externalFieldClass, PreFilterEditorFields } from "./PolicyFields";
import { externalRefLabel, ReferenceFields } from "./ReferenceFields";
import { useExternalRead } from "./useExternalRead";
import { useExternalWrite } from "./useExternalWrite";

function filterReasonLabel(reason: ExternalFilterReason): string {
  return t(`external-sources.reason_${reason}`);
}

export function WatchRuleEditorDialog({
  manager,
  rule,
  defaultRef,
  onClose,
  onSaved,
}: {
  manager: string;
  rule?: ExternalWatchRule;
  defaultRef?: ExternalRef;
  onClose: () => void;
  onSaved?: (saved: ExternalWatchRule) => void;
}) {
  const capabilities = useExternalRuleCapabilities();
  const [draft, setDraft] = useState<WatchRuleDraft>(() => watchRuleDraft(rule, defaultRef));
  const { busy, error, write } = useExternalWrite();

  const ackImmutable = Boolean(rule?.has_ack_text);
  const parsedFilter = preFilterInput(draft.filter, capabilities);
  const payload = watchRuleWriteInput(draft, capabilities);
  const canSave = !busy && !ackImmutable && Boolean(payload);
  const close = () => { if (!busy) onClose(); };

  const save = () => {
    if (!canSave || !payload) return;
    void write(
      () => (rule ? updateExternalWatchRule(manager, rule.id, payload) : createExternalWatchRule(manager, payload)),
      (reply) => {
        toast(t("external-sources.watch_rule_saved"), "ok");
        onSaved?.(reply.watch);
        onClose();
      },
    );
  };

  return (
    <Dialog
      open
      title={t(rule ? "external-sources.edit_watch_rule" : "external-sources.add_watch_rule")}
      onClose={close}
      footer={
        <>
          <Button tone="quiet" className="min-h-11" disabled={busy} onClick={close}>{t("common.cancel")}</Button>
          <Button tone="primary" className="min-h-11" busy={busy} disabled={!canSave} onClick={save}>{t("common.save")}</Button>
        </>
      }
    >
      <div className="space-y-4">
        {ackImmutable && (
          <p role="alert" className="rounded-md border border-line bg-surface px-3 py-2 text-meta text-ink-2">
            {t("external-sources.watch_ack_immutable_hint")}
          </p>
        )}
        <fieldset className="min-w-0 space-y-3" disabled={busy || ackImmutable}>
          <div className="grid gap-3 sm:grid-cols-2">
            <ExternalField label={t("external-sources.watch_rule_title")}>
              <input
                className={externalFieldClass}
                value={draft.title}
                placeholder={t("external-sources.optional")}
                onChange={(e) => setDraft((cur) => ({ ...cur, title: e.target.value }))}
              />
            </ExternalField>
            <ExternalField label={t("external-sources.watch_rule_status")}>
              <select
                className={externalFieldClass}
                value={draft.status}
                onChange={(e) => {
                  const next = e.target.value as ExternalWatchRuleStatus;
                  setDraft((cur) => ({
                    ...cur,
                    status: next === "paused" || (next === "completed" && rule?.status === "completed") ? next : "active",
                  }));
                }}
              >
                <option value="active">{t("external-sources.watch_status_active")}</option>
                <option value="paused">{t("external-sources.watch_status_paused")}</option>
                {rule?.status === "completed" && (
                  <option value="completed">{t("external-sources.watch_status_completed")}</option>
                )}
              </select>
            </ExternalField>
          </div>
          <ReferenceFields
            value={draft.reference}
            onChange={(reference) => setDraft((cur) => ({ ...cur, reference }))}
            sources={[]}
            disabled={busy || ackImmutable}
          />
        </fieldset>

        <fieldset className="min-w-0 space-y-3 border-t border-line pt-3" disabled={busy || ackImmutable}>
          <legend className="text-card-title font-semibold text-ink">{t("external-sources.watch_action_section")}</legend>
          <div className="grid gap-3 sm:grid-cols-2">
            <ExternalField label={t("external-sources.watch_on_match")}>
              <select
                className={externalFieldClass}
                value={draft.onMatch}
                onChange={(e) => {
                  const onMatch: ExternalWatchRuleAction = e.target.value === "wake" ? "wake" : "notify";
                  setDraft((cur) => ({ ...cur, onMatch }));
                }}
              >
                <option value="notify">{t("external-sources.watch_action_notify")}</option>
                <option value="wake">{t("external-sources.watch_action_wake")}</option>
              </select>
            </ExternalField>
            <ExternalField label={t("external-sources.watch_lifecycle")}>
              <select
                className={externalFieldClass}
                value={draft.oneShot ? "once" : "standing"}
                onChange={(e) => setDraft((cur) => ({ ...cur, oneShot: e.target.value === "once" }))}
              >
                <option value="standing">{t("external-sources.watch_lifecycle_standing")}</option>
                <option value="once">{t("external-sources.watch_lifecycle_once")}</option>
              </select>
            </ExternalField>
          </div>
          {draft.onMatch === "wake" && (
            <>
              <ExternalField label={t("external-sources.watch_instruction")}>
                <textarea
                  className={cx(externalFieldClass, "h-auto resize-y py-2")}
                  rows={2}
                  value={draft.instruction}
                  placeholder={t("external-sources.optional")}
                  onChange={(e) => setDraft((cur) => ({ ...cur, instruction: e.target.value }))}
                />
              </ExternalField>
              <label className="flex min-h-11 items-center gap-2 text-meta text-ink-2">
                <input
                  type="checkbox"
                  checked={draft.newConversation}
                  onChange={(e) => setDraft((cur) => ({ ...cur, newConversation: e.target.checked }))}
                />
                <span>{t("external-sources.watch_new_conversation")}</span>
              </label>
              <div className="grid gap-3 sm:grid-cols-2">
                <ExternalField label={t("external-sources.target_machine")}>
                  <input
                    className={externalFieldClass}
                    value={draft.machineId}
                    placeholder={t("external-sources.optional")}
                    onChange={(e) => setDraft((cur) => ({ ...cur, machineId: e.target.value }))}
                  />
                </ExternalField>
                <ExternalField label={t("external-sources.target_session")}>
                  <input
                    className={externalFieldClass}
                    value={draft.sessionId}
                    placeholder={t("external-sources.optional")}
                    onChange={(e) => setDraft((cur) => ({ ...cur, sessionId: e.target.value }))}
                  />
                </ExternalField>
              </div>
            </>
          )}
        </fieldset>

        <fieldset className="min-w-0 space-y-3 border-t border-line pt-3" disabled={busy || ackImmutable}>
          <legend className="text-card-title font-semibold text-ink">{t("external-sources.filter")}</legend>
          <p className="text-submeta text-ink-3">{t("external-sources.filter_hint")}</p>
          <PreFilterEditorFields
            value={draft.filter}
            onChange={(filter) => setDraft((cur) => ({ ...cur, filter }))}
            capabilities={capabilities}
          />
        </fieldset>

        {(error || !parsedFilter) && (
          <p role="alert" className="text-meta text-red">
            {error || t("external-sources.invalid_policy")}
          </p>
        )}
      </div>
    </Dialog>
  );
}

function DryRunMatchRow({ item }: { item: ExternalRuleDryRunMatch }) {
  const title = item.title || (item.rule_kind === "watch" ? item.watch_id : item.binding_id) || externalRefLabel(item.external_ref);
  const kindKey = item.rule_kind === "watch"
    ? "external-sources.dry_run_kind_watch"
    : item.rule_kind === "scoped_policy"
      ? "external-sources.dry_run_kind_scoped_policy"
      : "external-sources.dry_run_kind_binding";
  return (
    <div className="flex items-start justify-between gap-3 rounded-md border border-line bg-surface px-3 py-2">
      <div className="min-w-0 flex-1 space-y-0.5">
        <div className="flex flex-wrap items-center gap-1.5">
          <span className="truncate text-meta font-medium text-ink">{title}</span>
          <Pill>{t(kindKey)}</Pill>
          {item.winner && <Pill tone="green">{t("external-sources.dry_run_winner")}</Pill>}
          {item.silent_route && <Pill tone="accent">{t("external-sources.silent_route_on")}</Pill>}
        </div>
        <p className="text-submeta text-ink-3">{externalRefLabel(item.external_ref)}</p>
        {item.target_conversation?.session_id && (
          <p className="text-submeta text-ink-3">
            {t("external-sources.dry_run_target", {
              machine: item.target_conversation.machine_id,
              session: item.target_conversation.session_id,
            })}
          </p>
        )}
      </div>
      <div className="shrink-0 text-right">
        <Pill tone={item.matched ? "green" : undefined}>{filterReasonLabel(item.reason)}</Pill>
      </div>
    </div>
  );
}

export function RuleDryRunDialog({
  manager,
  defaultRef,
  onClose,
}: {
  manager: string;
  defaultRef?: ExternalRef;
  onClose: () => void;
}) {
  const [reference, setReference] = useState(() => referenceDraft(defaultRef ?? { provider: "lark" }));
  const [title, setTitle] = useState("");
  const [eventKind, setEventKind] = useState("");
  const [body, setBody] = useState("");
  const [replyPreview, setReplyPreview] = useState("");
  const [threadRootPreview, setThreadRootPreview] = useState("");
  const [recentContext, setRecentContext] = useState("");
  const [urlsText, setUrlsText] = useState("");
  const [chatKind, setChatKind] = useState<ExternalChatKind | "">("");
  const [sendersText, setSendersText] = useState("");
  const [mentionsText, setMentionsText] = useState("");
  const [atMe, setAtMe] = useState(false);
  const [running, setRunning] = useState(false);
  const [error, setError] = useState("");
  const [result, setResult] = useState<ExternalRuleDryRunResponse | null>(null);

  const ref = referenceInput(reference);
  const splitLines = (raw: string) => raw.split(/\r?\n/).map((line) => line.trim()).filter(Boolean);

  const runTest = async () => {
    if (!ref || running) return;
    setRunning(true);
    setError("");
    try {
      const urls = splitLines(urlsText);
      const senders = splitLines(sendersText);
      const mentions = splitLines(mentionsText);
      const recent = splitLines(recentContext);
      const response = await dryRunExternalRules(manager, {
        external_ref: toExternalRuleRef(ref),
        title: title.trim() || undefined,
        body: body.trim() || undefined,
        summary: body.trim() || undefined,
        reply_preview: replyPreview.trim() || undefined,
        thread_root_preview: threadRootPreview.trim() || undefined,
        recent_context: recent.length ? recent : undefined,
        urls: urls.length ? urls : undefined,
        url: urls[0],
        kind: eventKind.trim() || undefined,
        chat_kind: chatKind || undefined,
        at_me: atMe || undefined,
        senders: senders.length ? senders : undefined,
        mentions: mentions.length ? mentions : undefined,
      });
      setResult(response);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setRunning(false);
    }
  };

  return (
    <Dialog
      open
      title={t("external-sources.dry_run_title")}
      onClose={onClose}
      footer={
        <>
          <Button tone="quiet" className="min-h-11" onClick={onClose}>{t("common.close")}</Button>
          <Button tone="primary" className="min-h-11" busy={running} disabled={!ref || running} onClick={() => void runTest()}>
            {t("external-sources.dry_run_run")}
          </Button>
        </>
      }
    >
      <div className="space-y-4">
        <p className="text-meta leading-relaxed text-ink-2">{t("external-sources.dry_run_hint")}</p>
        <fieldset className="min-w-0 space-y-3" disabled={running}>
          <ReferenceFields value={reference} onChange={setReference} sources={[]} disabled={running} />
          <div className="grid gap-3 sm:grid-cols-2">
            <ExternalField label={t("external-sources.dry_run_sample_title")}>
              <input className={externalFieldClass} value={title} onChange={(e) => setTitle(e.target.value)} />
            </ExternalField>
            <ExternalField label={t("external-sources.kinds")}>
              <input className={externalFieldClass} value={eventKind} placeholder={t("external-sources.optional")} onChange={(e) => setEventKind(e.target.value)} />
            </ExternalField>
          </div>
          <div className="grid gap-3 sm:grid-cols-2">
            <ExternalField label={t("external-sources.chat_kinds")}>
              <select className={externalFieldClass} value={chatKind} onChange={(e) => setChatKind(e.target.value as ExternalChatKind | "")}>
                <option value="">{t("external-sources.option_any")}</option>
                {CHAT_KINDS.map((kind) => (
                  <option key={kind} value={kind}>{t(`external-sources.chat_kind_${kind}`)}</option>
                ))}
              </select>
            </ExternalField>
            <label className="flex min-h-11 items-center gap-2 self-end text-meta text-ink-2">
              <input type="checkbox" checked={atMe} onChange={(e) => setAtMe(e.target.checked)} />
              <span>{t("external-sources.at_me_required")}</span>
            </label>
          </div>
          <ExternalField label={t("external-sources.dry_run_sample_body")}>
            <textarea className={cx(externalFieldClass, "h-auto resize-y py-2")} rows={2} value={body} onChange={(e) => setBody(e.target.value)} />
          </ExternalField>
          <div className="grid gap-3 sm:grid-cols-2">
            <ExternalField label={t("external-sources.dry_run_reply_preview")}>
              <input className={externalFieldClass} value={replyPreview} onChange={(e) => setReplyPreview(e.target.value)} />
            </ExternalField>
            <ExternalField label={t("external-sources.dry_run_thread_root")}>
              <input className={externalFieldClass} value={threadRootPreview} onChange={(e) => setThreadRootPreview(e.target.value)} />
            </ExternalField>
          </div>
          <div className="grid gap-3 sm:grid-cols-2">
            <ExternalField label={t("external-sources.dry_run_urls")}>
              <textarea className={cx(externalFieldClass, "h-auto resize-y py-2 font-mono")} rows={2} value={urlsText} onChange={(e) => setUrlsText(e.target.value)} />
            </ExternalField>
            <ExternalField label={t("external-sources.dry_run_recent_context")}>
              <textarea className={cx(externalFieldClass, "h-auto resize-y py-2")} rows={2} value={recentContext} onChange={(e) => setRecentContext(e.target.value)} />
            </ExternalField>
          </div>
          <div className="grid gap-3 sm:grid-cols-2">
            <ExternalField label={t("external-sources.senders")}>
              <textarea className={cx(externalFieldClass, "h-auto resize-y py-2")} rows={2} value={sendersText} onChange={(e) => setSendersText(e.target.value)} />
            </ExternalField>
            <ExternalField label={t("external-sources.mentions")}>
              <textarea className={cx(externalFieldClass, "h-auto resize-y py-2")} rows={2} value={mentionsText} onChange={(e) => setMentionsText(e.target.value)} />
            </ExternalField>
          </div>
        </fieldset>

        {error && <p role="alert" className="text-meta text-red">{error}</p>}

        {result && (
          <div className="space-y-3 border-t border-line pt-3" data-dry-run-result="">
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-meta font-semibold text-ink">
                {result.winner ? t("external-sources.dry_run_has_winner") : t("external-sources.dry_run_no_winner")}
              </span>
              {result.silent_route && <Pill tone="accent">{t("external-sources.silent_route_on")}</Pill>}
              {(result.matched_bindings?.length ?? 0) > 0 && (
                <Pill tone="green">{t("external-sources.dry_run_binding_hits", { count: result.matched_bindings!.length })}</Pill>
              )}
              {result.matched_scoped_policy && (
                <Pill tone="green">{t("external-sources.dry_run_scoped_hit")}</Pill>
              )}
              {result.matched_watches.length > 0 && (
                <Pill tone="green">{t("external-sources.dry_run_watch_hits", { count: result.matched_watches.length })}</Pill>
              )}
            </div>
            {result.winner && <DryRunMatchRow item={result.winner} />}
            {!result.winner && result.matched_scoped_policy && <DryRunMatchRow item={result.matched_scoped_policy} />}
            {result.evaluated.length === 0 ? (
              <p className="text-meta text-ink-3">{t("external-sources.dry_run_none_evaluated")}</p>
            ) : (
              <div className="space-y-1.5">
                <p className="text-submeta font-medium text-ink-2">{t("external-sources.dry_run_evaluated")}</p>
                {result.evaluated.map((item, idx) => (
                  <DryRunMatchRow key={`${item.rule_kind}-${item.binding_id ?? item.watch_id ?? idx}`} item={item} />
                ))}
              </div>
            )}
            {(result.simulation_notes?.length ?? 0) > 0 && (
              <div className="space-y-1 rounded-md border border-line bg-surface px-3 py-2 text-submeta text-ink-3">
                <p className="font-medium text-ink-2">{t("external-sources.dry_run_simulation_notes")}</p>
                {result.simulation_notes!.map((note, idx) => (
                  <p key={idx}>{note}</p>
                ))}
              </div>
            )}
          </div>
        )}
      </div>
    </Dialog>
  );
}

export function ExternalWatchRulesGroup({
  manager,
  provider,
  channel,
}: {
  manager: string;
  provider?: string;
  channel?: string;
}) {
  const capabilities = useExternalRuleCapabilities();
  const [reloadKey, setReloadKey] = useState(0);
  const [editing, setEditing] = useState<{ rule?: ExternalWatchRule } | null>(null);
  const [testing, setTesting] = useState(false);
  const [deleting, setDeleting] = useState<ExternalWatchRule | null>(null);
  const { busy: deleteBusy, error: deleteError, write: runDelete } = useExternalWrite();

  const read = useCallback(
    (signal: AbortSignal) => listExternalWatchRules(manager, undefined, signal),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [manager, reloadKey],
  );
  const list = useExternalRead(capabilities.rulesV3 ? read : null);

  if (!capabilities.rulesV3) return null;

  const allWatches = list.data?.watches ?? [];
  const filteredWatches = provider
    ? allWatches.filter((w) => w.external_ref.provider === provider && (!channel || (w.external_ref.channel ?? "") === channel))
    : allWatches;
  const defaultRef: ExternalRef | undefined = provider ? (channel ? { provider, channel } : { provider }) : undefined;

  const confirmDelete = () => {
    if (!deleting || deleteBusy) return;
    const target = deleting;
    void runDelete(() => deleteExternalWatchRule(manager, target.id), () => {
      toast(t("external-sources.watch_rule_deleted"), "ok");
      setDeleting(null);
      setReloadKey((k) => k + 1);
    });
  };

  return (
    <div data-external-watch-rules="">
      <Group
        title={t("external-sources.watch_rules_title")}
        footer={t("external-sources.watch_rules_hint")}
      >
        <div className="flex flex-wrap items-center gap-2 px-4 py-2.5">
          <Button tone="secondary" className="min-h-11" icon="plus" onClick={() => setEditing({})}>
            {t("external-sources.add_watch_rule")}
          </Button>
          <Button tone="quiet" className="min-h-11" onClick={() => setTesting(true)}>
            {t("external-sources.dry_run_open")}
          </Button>
        </div>
        {list.loading && <div className="px-4 py-3"><Loading /></div>}
        {list.error !== undefined && (
          <div className="px-4 py-2">
            <RowFailed text={errorText(list.error)} retry={t("todos.retry")} onRetry={list.retry} />
          </div>
        )}
        {!list.loading && list.error === undefined && filteredWatches.length === 0 && (
          <p className="px-4 py-3 text-meta text-ink-3">{t("external-sources.no_watch_rules")}</p>
        )}
        {filteredWatches.map((rule) => (
          <div key={rule.id} className="flex items-start justify-between gap-3 border-t border-line px-4 py-3">
            <div className="min-w-0 flex-1 space-y-0.5">
              <div className="flex flex-wrap items-center gap-1.5">
                <span className="truncate text-meta font-medium text-ink">
                  {rule.title || externalRefLabel(rule.external_ref)}
                </span>
                <Pill tone={rule.status === "active" ? "green" : undefined}>
                  {t(`external-sources.watch_status_${rule.status}`)}
                </Pill>
                <Pill>{t(rule.on_match === "wake" ? "external-sources.watch_action_wake" : "external-sources.watch_action_notify")}</Pill>
              </div>
              <p className="text-submeta text-ink-2">{externalRefLabel(rule.external_ref)}</p>
              <p className="text-submeta text-ink-3">
                {hasPreFilterContent(rule.pre_filter) ? t("external-sources.summary_custom_filter") : t("external-sources.no_filter")}
              </p>
            </div>
            <div className="flex shrink-0 items-center gap-1">
              <Button tone="quiet" size="sm" onClick={() => setEditing({ rule })}>{t("external-sources.edit")}</Button>
              <Button tone="quiet" size="sm" onClick={() => setDeleting(rule)}>{t("external-sources.delete_watch_rule")}</Button>
            </div>
          </div>
        ))}
      </Group>

      {editing && (
        <WatchRuleEditorDialog
          manager={manager}
          rule={editing.rule}
          defaultRef={defaultRef}
          onClose={() => setEditing(null)}
          onSaved={() => setReloadKey((k) => k + 1)}
        />
      )}
      {testing && (
        <RuleDryRunDialog
          manager={manager}
          defaultRef={defaultRef}
          onClose={() => setTesting(false)}
        />
      )}
      {deleting && (
        <Dialog
          open
          title={t("external-sources.delete_watch_rule_title")}
          onClose={() => { if (!deleteBusy) setDeleting(null); }}
          footer={
            <>
              <Button tone="quiet" className="min-h-11" disabled={deleteBusy} onClick={() => setDeleting(null)}>{t("common.cancel")}</Button>
              <Button tone="danger" className="min-h-11" busy={deleteBusy} onClick={confirmDelete}>{t("external-sources.delete_watch_rule")}</Button>
            </>
          }
        >
          <p className="text-meta text-ink-2">{t("external-sources.delete_watch_rule_body")}</p>
          {deleteError && <p role="alert" className="mt-2 text-meta text-red">{deleteError}</p>}
        </Dialog>
      )}
    </div>
  );
}
