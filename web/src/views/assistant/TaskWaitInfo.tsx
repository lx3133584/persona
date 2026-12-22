import { Suspense, useId, useState } from "react";
import { lazyPage } from "../../lib/lazy-page";
import { formatDate, t } from "../../i18n";
import { tRich } from "../../i18n/rich";
import { waitSummary } from "../../lib/state-labels";
import { parseTodoWaitPRBlocker } from "../../lib/todo-wait-wire";
import { taskWait } from "../../lib/task-wait-info";
import { waitSource } from "../../lib/task-wait";
import { normalizedPR, prBlockers } from "../../lib/todo-triage";
import { href, onLinkClick } from "../../lib/router";
import type { PRFacts, Todo } from "../../lib/todos";
import { Button, copyText, cx, Dialog, useNow } from "../../ui/atoms";
import { Icon } from "../../ui/icons";

const TaskWatchInfo = lazyPage(() => import("./TaskWatchInfo").then((m) => m.TaskWatchInfo));
const ReconnectStartWait = lazyPage(() => import("./ReconnectStartWait").then((m) => m.default));

const safeText = (value: unknown): string | undefined => (typeof value === "string" && value ? value : undefined);

function elapsed(since: number | undefined, now: number, request: boolean): string {
  if (since === undefined) return t("task-wait.age_unknown");
  const minutes = Math.max(0, Math.floor((now - since) / 60_000));
  const age = minutes < 1 ? t("task-wait.just_now") : minutes < 60 ? t("task-wait.minutes", { count: minutes }) :
    minutes < 1440 ? t("task-wait.hours", { count: Math.floor(minutes / 60) }) : t("task-wait.days", { count: Math.floor(minutes / 1440) });
  return t(request ? "task-wait.waiting_age" : "task-wait.parked_age", { age });
}

function sourceLabel(source: string, todo: Todo): string {
  const url = new URL(source);
  const github = url.hostname === "github.com" && url.pathname.match(/^\/[^/]+\/[^/]+\/(pull|issues)\/([1-9]\d*)(?:\/files)?\/?$/);
  if (github) {
    const comment = /^#(?:issuecomment-|discussion_r|pullrequestreview-|r)\d+$/.test(url.hash);
    return t(`task-wait.source_${comment ? "comment" : github[1] === "pull" ? "pr" : "issue"}`, { number: github[2] });
  }
  if (url.hostname === "applink.feishu.cn" || url.hostname === "applink.larksuite.com") {
    const thread = todo.thread;
    const threadTitle = safeText(thread?.title)?.trim();
    if (url.pathname === "/client/thread/open" && thread?.channel === "feishu" && threadTitle &&
      url.searchParams.get("open_chat_id") === thread.chat_id && url.searchParams.get("open_thread_id") === thread.thread_id) return threadTitle;
    const contact = todo.wait != null ? todo.wait.contact : todo.supervision?.parked?.evidence?.contact;
    const contactChannel = safeText(contact?.channel)?.trim();
    if (waitSource(contact?.url) === source && contactChannel) return contactChannel;
    return t("task-wait.source_lark");
  }
  return url.host + url.pathname;
}

/** One projection for rows and task details. This reads recorded evidence; it does not watch events or send messages. */
export function TaskWaitInfo({ todo, merges: legacyMerges = [], expanded = false }: { todo: Todo; merges?: readonly PRFacts[]; expanded?: boolean }) {
  const startWaitReason = safeText(todo.wait?.reason);
  if (todo.start_waiting && startWaitReason && !todo.done_at) {
    return <Suspense fallback={<span>{startWaitReason}</span>}><ReconnectStartWait todo={todo} reason={startWaitReason} /></Suspense>;
  }
  return <RecordedWaitInfo todo={todo} merges={legacyMerges} expanded={expanded} />;
}

function RecordedWaitInfo({ todo, merges: legacyMerges, expanded }: { todo: Todo; merges: readonly PRFacts[]; expanded: boolean }) {
  const now = useNow(60_000);
  const merges = todo.wait == null ? legacyMerges : [];
  const info = taskWait(todo, now, merges);
  const [open, setOpen] = useState(false);
  const [draft, setDraft] = useState<string>();
  const draftId = useId();
  const detailsId = useId();
  if (!info) return null;
  const isExpanded = expanded || open;
  const rawWatch = todo.wait?.watch;
  const watch = rawWatch && typeof rawWatch === "object"
    && typeof rawWatch.machine === "string"
    && typeof rawWatch.command === "string"
    && typeof rawWatch.trigger === "string"
    ? rawWatch
    : undefined;
  const contact = info.contact && typeof info.contact === "object" ? info.contact : undefined;
  const contactChannel = safeText(contact?.channel);
  const contactSender = safeText(contact?.sender);
  const contactRequest = safeText(contact?.request);
  const contactSentAt = safeText(contact?.sent_at);
  const contactTime = contactSentAt && formatDate(contactSentAt, { dateStyle: "medium", timeStyle: "short" });
  const age = elapsed(info.since, now, info.sinceRequest);
  const stopControls = (event: React.MouseEvent<HTMLDivElement>) => {
    const el = event.target;
    // Plain waiting text still opens its task row; links, disclosure, actions and the portalled editor do not.
    if (!(el instanceof Element) || !event.currentTarget.contains(el) || el.closest("a, button, summary, input, textarea")) event.stopPropagation();
  };
  const toggleButton = !expanded && (
    <button
      type="button"
      data-wait-toggle
      aria-expanded={open}
      aria-controls={detailsId}
      onClick={() => setOpen((was) => !was)}
      className="touch-hit ml-auto inline-flex shrink-0 items-center gap-0.5 whitespace-nowrap text-xs font-normal text-ink-3 transition-colors hover:text-ink-2"
    >
      <span>{t(open ? "task-wait.hide_details" : "task-wait.details")}</span>
      <Icon name="chevron" size={11} className={cx("transition-transform", open && "rotate-180")} />
    </button>
  );
  const target = safeText(info.target) ?? t("task-wait.target_unknown");
  const contactLabel = contact && (contactSender && contactTime && contactChannel
    ? t("task-wait.last_contact", { sender: contactSender, time: contactTime, channel: contactChannel })
    : [contactChannel, contactSender, contactTime].filter(Boolean).join(" · "));
  const contactURL = contactLabel && contactChannel ? waitSource(safeText(contact?.url)) : undefined;
  const sourceLinks = info.sources.filter((url) => url !== contactURL || merges.some((pr) => normalizedPR(waitSource(pr.url)) === normalizedPR(url)));
  const blockers = Array.isArray(todo.wait?.pr_blockers)
    ? todo.wait.pr_blockers
      .filter((item: unknown): item is string => typeof item === "string")
      .map(parseTodoWaitPRBlocker)
      .flatMap((key) =>
        typeof key === "string" ? [t(`assistant-tasks.pr_blocker_${key === "checks_failing" ? "checks_failed" : key}`)] : [])
    : undefined;
  const handoff = info.handoff;
  const handoffTitle = safeText(handoff?.title);
  const handoffCheck = safeText(handoff?.check);
  const waitWake = safeText(info.wake);
  const waitReason = safeText(info.reason);
  const waitStep = safeText(todo.wait?.step);
  const route = handoff && typeof handoff.todo_id === "string" && handoff.todo_id ? { name: "todos", id: handoff.todo_id } as const : undefined;
  const summaryText = todo.wait != null
    ? waitSummary(todo.wait, now)
    : info.kind === "legacy"
      ? (safeText(info.target) ? waitSummary({ kind: "parked", waiting_on: safeText(info.target) }, now) : waitReason?.trim() || t("task-wait.kind_legacy"))
      : waitSummary({
        kind: info.kind,
        waiting_on: safeText(info.target),
        reason: waitReason,
        wake_at: info.wakeAt !== undefined ? new Date(info.wakeAt).toISOString() : undefined,
        until: info.until !== undefined ? new Date(info.until).toISOString() : undefined,
      }, now);
  const targetLine = route ? tRich("task-wait.summary_todo_handoff", {
    target: <a data-wait-target href={href(route)} className={cx("touch-hit text-accent-ink hover:underline", !isExpanded && "inline-flex min-w-0 max-w-full")}
      onClick={(event) => { event.stopPropagation(); onLinkClick(event, route); }}>
      {isExpanded ? (handoffTitle || target) : <span className="block truncate">{handoffTitle || target}</span>}
    </a>,
  }) : <span data-wait-target>{summaryText}</span>;
  return <div data-task-wait-info={todo.id} data-wait-kind={info.kind} data-wait-overdue={info.overdue ? "true" : "false"}
    data-wait-collapsed={isExpanded ? "false" : "true"}
    className="min-w-0 space-y-1 text-xs text-ink-2" onClick={stopControls}>
    <div className={cx("flex min-w-0 gap-x-2 gap-y-1", isExpanded ? "flex-wrap items-baseline" : "items-center")}>
      {isExpanded ? (
        <>
          <span className={cx("min-w-0 break-words", info.overdue ? "text-red" : "text-ink-2")}>{targetLine}</span>
          <span data-wait-age className={cx("min-w-0 shrink-0 break-words tabular-nums", info.overdue ? "text-red" : "text-ink-3")} title={info.since ? new Date(info.since).toISOString() : undefined}>{age}</span>
          {info.overdue && <span data-wait-due className="font-medium text-red">{t("task-wait.follow_up_due")}</span>}
        </>
      ) : (
        <div className="flex min-w-0 flex-1 items-center gap-x-1.5">
          <span className={cx(route ? "inline-flex min-w-0 items-center whitespace-pre" : "min-w-0 truncate", info.overdue ? "text-red" : "text-ink-2")}>{targetLine}</span>
          <span aria-hidden="true" className={cx("shrink-0", info.overdue ? "text-red/60" : "text-ink-3/70")}>·</span>
          <span data-wait-age className={cx("shrink-0 whitespace-nowrap tabular-nums", info.overdue ? "text-red" : "text-ink-3")} title={info.since ? new Date(info.since).toISOString() : undefined}>{age}</span>
          {info.overdue && <>
            <span aria-hidden="true" className="shrink-0 text-red/60">·</span>
            <span data-wait-due className="shrink-0 whitespace-nowrap font-medium text-red">{t("task-wait.follow_up_due")}</span>
          </>}
        </div>
      )}
      {toggleButton}
    </div>
    {watch && <Suspense fallback={<p>{t("task-wait.wake", { wake: waitWake || "" })}</p>}>
      <TaskWatchInfo todo={todo} watch={watch} condition={waitWake} until={info.until} expanded={isExpanded} />
    </Suspense>}
    {isExpanded && (
      <div id={detailsId} data-wait-details className={cx("space-y-1 break-words",
        !expanded && "mt-1.5 rounded-md border-l-2 border-line bg-field/45 px-2.5 py-2",
        !expanded && contactURL && "pointer-coarse:mt-6")}>
        {contactURL ? <a data-wait-contact href={contactURL} target="_blank" rel="noreferrer noopener" className="touch-hit block break-words text-accent-ink hover:underline">
          {contactLabel}
        </a> : contactLabel ? <p data-wait-contact>{contactLabel}</p> : info.contactExpected && <p data-wait-contact-missing className="text-ink-3">{t("task-wait.contact_unknown")}</p>}
        {handoff ? (handoffCheck ? <p data-wait-wake>{handoffCheck}</p> : null) : !watch && (waitWake || todo.wait == null) && <p data-wait-wake>{waitWake ? t("task-wait.wake", { wake: waitWake }) : t("task-wait.wake_unknown")}</p>}
        {info.wakeAt !== undefined && <p>{t(info.kind === "usage_limit" ? "lib-usage-limit.resets" : "task-wait.recheck", { time: formatDate(info.wakeAt, { dateStyle: "medium", timeStyle: "short" }) })}</p>}
        {blockers?.length ? <p>{blockers.join(" · ")}</p> : null}
        {waitStep && <p>{waitStep}</p>}
        {sourceLinks.length > 0 && <div className="space-y-1">{sourceLinks.map((url) => {
          const pr = merges.find((facts) => normalizedPR(waitSource(facts.url)) === normalizedPR(url));
          return <div key={url} data-pr-waiting-url={pr ? url : undefined}>
            {url !== contactURL && <a data-wait-source href={url} target="_blank" rel="noreferrer noopener" title={url} className="touch-hit block break-all text-accent-ink hover:underline">{sourceLabel(url, todo)}</a>}
            {pr && <p>{prBlockers(todo, pr).map((key) => t(`assistant-tasks.pr_blocker_${key}`)).join(" · ")}</p>}
          </div>;
        })}</div>}
        {waitReason && <p data-wait-reason>{waitReason}</p>}
        {contactRequest && <p className="whitespace-pre-wrap" data-wait-request>{t("task-wait.request", { request: contactRequest })}</p>}
        {!watch && info.until !== undefined && <p>{t(handoff ? "task-wait.handoff_deadline" : todo.wait != null ? "task-wait.deadline" : "task-wait.fallback", { time: formatDate(info.until, { dateStyle: "medium", timeStyle: "short" }) })}</p>}
        {todo.wait == null && !handoff && !watch && <p className="text-ink-3">{t(todo.supervision?.parked?.evidence ? "task-wait.evidence_note" : "task-wait.missing_evidence_note")}</p>}
        {info.canRemind && <Button testId="wait-reminder" className="touch-hit" onClick={() => setDraft((previous) => previous ?? t("task-wait.reminder", { target, title: todo.title, request: contactRequest ?? "" }))}>{t("task-wait.draft_reminder")}</Button>}
      </div>
    )}
    {draft !== undefined && <Dialog open onClose={() => setDraft(undefined)} title={t("task-wait.draft_reminder")} footer={<>
      <Button className="pointer-coarse:min-h-11" onClick={() => setDraft(undefined)}>{t("common.cancel")}</Button>
      <Button className="pointer-coarse:min-h-11" tone="primary" onClick={() => {
        const text = draft!;
        void copyText(text).then((copied) => {
          // Dismiss after success, but keep a failed copy or a draft edited while clipboard permission was pending.
          if (copied) setDraft((current) => current === text ? undefined : current);
        });
      }}>{t("task-wait.copy_draft")}</Button>
    </>}>
      <p className="mb-3 text-meta text-ink-2">{t("task-wait.draft_note")}</p>
      <label htmlFor={draftId} className="mb-1 block text-xs text-ink-2">{t("task-wait.message")}</label>
      <textarea id={draftId} value={draft} rows={5} onChange={(event) => setDraft(event.target.value)}
        className="w-full resize-y rounded-control border border-line bg-canvas px-3 py-2 text-sm text-ink focus:border-accent" />
      {contact && contactURL && <a data-reminder-source href={contactURL} target="_blank" rel="noreferrer noopener" className="touch-hit mt-3 inline-block text-meta text-accent-ink hover:underline">{t("task-wait.open_channel", { channel: contactChannel ?? "" })}</a>}
    </Dialog>}
  </div>;
}
