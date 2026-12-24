// The questions the assistant answered for the user (#544; lib/delegate.ts): what it answered and why, and "Change answer",
// in the chat (DelegatedCard, with the cards just answered) and in the session's info (DelegatedHistory).
import { useEffect, useRef, useState } from "react";
import { t } from "../../i18n";
import { errorText } from "../../lib/api";
import { changedAnswers, formAnswers, initialPicks, latestAnswers, loadDelegated, reanswer, reanswerChanged, sameAnswer, type DelegatedAnswer, type Reanswer, type ReanswerResult } from "../../lib/delegate";
import { sessionCan } from "../../lib/format";
import { interactionTitle } from "../../lib/inbox";
import { useComposition } from "../../lib/ime";
import { dropDelegated, getSession, noteReanswer, useStore } from "../../lib/store";
import type { Question, Session } from "../../lib/types";
import { enterInsertsNewline, enterSends, insertTextareaNewline, usePrefersEnterSend } from "../../lib/viewport";
import { Button, EASE, toast } from "../../ui/atoms";
import { Icon } from "../../ui/icons";
import { When } from "../../ui/When";
import { Choice } from "./Choice";

export type DelegatedReanswerHandler = (id: string, answers: Record<string, string>, manager?: string) => Promise<ReanswerResult>;
export type DelegatedHistoryLoader = (mid: string, sid: string, manager?: string) => Promise<DelegatedAnswer[]>;

interface DelegatedActionProps {
  /** Controlled send capability; skips reading the default session store when supplied. */
  canChange?: boolean;
  /** Replaces the default hub reanswer request and store update when submitting changed answers. */
  onReanswer?: DelegatedReanswerHandler;
  /** Replaces the default success toast after a reanswer succeeds. */
  onSuccess?: (message: string) => void;
}

export interface DelegatedCardProps extends DelegatedActionProps {
  d: DelegatedAnswer;
  /** Controlled reanswer for this card; pass `null` when not reanswered yet to skip reading the default store. */
  reanswered?: Reanswer | null;
  /** Replaces default store dismissal when collapsing the card. */
  onDismiss?: (id: string) => void;
}

/** A question the assistant just answered, in the chat over the composer, until put away. */
export function DelegatedCard({ d, onDismiss, ...body }: DelegatedCardProps) {
  return (
    <div data-delegated className="shrink-0 overflow-hidden rounded-card bg-surface px-3.5 py-2.5 shadow-card" style={{ animation: `fade-up 300ms ${EASE} both` }}>
      <div className="flex items-start justify-between gap-3">
        <div className="min-w-0 flex-1">
          {!d.withdrawn && (
            <div className="mb-1 flex items-center gap-1.5 text-[11px] font-medium text-accent-ink">
              <Icon name="sparkles" size={11} stroke={2.4} />
              {t("chat-delegate.answered_title")}
            </div>
          )}
          <DelegatedBody d={d} manager={d.ix.manager} {...body} />
        </div>
        <button
          type="button"
          aria-label={t("chat-interactions.collapse")}
          title={t("chat-interactions.collapse")}
          onClick={() => (onDismiss ? onDismiss(d.ix.id) : dropDelegated(d.ix.id))}
          className="touch-hit flex size-6 shrink-0 items-center justify-center rounded-[6px] text-ink-3 transition-colors hover:bg-hover hover:text-ink"
        >
          <Icon name="x" size={14} stroke={2.2} />
        </button>
      </div>
    </div>
  );
}

export interface DelegatedHistoryProps extends DelegatedActionProps {
  session: Pick<Session, "machine_id" | "session_id" | "manager">;
  /** Controlled history rows; skips the default fetch when supplied (`null` renders nothing). */
  rows?: DelegatedAnswer[] | null;
  /** Controlled error message; skips the default fetch and shows the alert when non-empty. */
  error?: string;
  /** Called when Retry is clicked (required to show Retry in controlled error mode). */
  onRetry?: () => void;
  /** Replaces the default `loadDelegated` fetch when history is loaded internally. */
  loadHistory?: DelegatedHistoryLoader;
  /** Controlled reanswers keyed by interaction id; skips reading the default store when supplied. */
  reanswered?: Record<string, Reanswer>;
}

/** The questions the assistant answered in this session, newest first, each with "Change answer"; nothing while
 *  loading or when it answered none. */
export function DelegatedHistory(props: DelegatedHistoryProps) {
  if (props.rows !== undefined || props.error !== undefined) {
    return <DelegatedHistoryView {...props} rows={props.rows ?? null} error={props.error ?? ""} />;
  }
  return <LoadedDelegatedHistory {...props} />;
}

function LoadedDelegatedHistory({ session, onRetry, loadHistory, ...rest }: DelegatedHistoryProps) {
  const { machine_id: mid, session_id: sid, manager } = session;
  const [rows, setRows] = useState<DelegatedAnswer[] | null>(null);
  const [error, setError] = useState("");
  const [revision, setRevision] = useState(0);
  const loadRef = useRef(loadHistory);
  useEffect(() => {
    loadRef.current = loadHistory;
  }, [loadHistory]);
  useEffect(() => {
    let live = true;
    setRows(null);
    setError("");
    (loadRef.current ?? loadDelegated)(mid, sid, manager)
      .then((r) => live && setRows(r))
      .catch((e) => live && setError(errorText(e)));
    return () => {
      live = false;
    };
  }, [mid, sid, manager, revision]);
  return <DelegatedHistoryView session={session} rows={rows} error={error} onRetry={() => { onRetry?.(); setRevision((n) => n + 1); }} {...rest} />;
}

function DelegatedHistoryView({ session, rows, error, onRetry, reanswered, canChange, onReanswer, onSuccess }: DelegatedHistoryProps & { rows: DelegatedAnswer[] | null; error: string }) {
  if (!error && !rows?.length) return null;
  const title = rows?.some((d) => d.withdrawn) ? t("chat-delegate.history_title_withdrawn") : t("chat-delegate.history_title");
  return (
    <section aria-label={title}>
      <h3 className="mb-1 text-[11.5px] font-medium text-ink-3">{title}</h3>
      {error ? (
        <div className="flex items-center justify-between gap-3">
          <p role="alert" className="min-w-0 text-[12px] text-red">{error}</p>
          {onRetry && (
            <Button tone="secondary" onClick={onRetry}>
              {t("chat-delegate.history_retry")}
            </Button>
          )}
        </div>
      ) : (
        <div className="divide-y divide-line overflow-hidden rounded-[10px] bg-inset shadow-hairline">
          {rows!.map((d) => (
            <div key={d.ix.id} data-delegated-row className="px-3 py-2.5">
              {d.at > 0 && <When at={new Date(d.at).toISOString()} className="mb-1 block text-[11px] text-ink-3" />}
              <DelegatedBody d={d} manager={d.ix.manager ?? session.manager} reanswered={reanswered !== undefined ? (reanswered[d.ix.id] ?? null) : undefined} canChange={canChange} onReanswer={onReanswer} onSuccess={onSuccess} />
            </div>
          ))}
        </div>
      )}
    </section>
  );
}

interface DelegatedBodyProps extends DelegatedActionProps {
  d: DelegatedAnswer;
  manager?: string;
  reanswered?: Reanswer | null;
}

/** Each question with the answer as it is now (the user's change over the assistant's), why the assistant answered
 *  so, and "Change answer" (`manager`: the session's, when not the default). */
function DelegatedBody(props: DelegatedBodyProps) {
  if (props.d.withdrawn) return <WithdrawnBody d={props.d} />;
  if (props.reanswered !== undefined && props.canChange !== undefined) {
    return <DelegatedBodyView {...props} re={props.reanswered ?? undefined} canChange={props.canChange} />;
  }
  return <DefaultDelegatedBody {...props} />;
}

/** A card its Agent took back: what it asked and why it is gone. Nothing is left to press; a corrected one is a new card. */
function WithdrawnBody({ d }: { d: DelegatedAnswer }) {
  const asked = d.ix.questions?.length ? d.ix.questions.map((q) => q.question) : [d.ix.summary?.trim() || interactionTitle(d.ix)];
  return (
    <div data-withdrawn className="min-w-0 text-meta">
      <div className="mb-1 flex items-center gap-1.5 text-label font-medium text-ink-3">
        <Icon name="undo" size={11} stroke={2.4} />
        {t("chat-delegate.withdrawn_title")}
      </div>
      {asked.map((line) => <span key={line} className="block whitespace-pre-wrap text-ink-3 line-through">{line}</span>)}
      <p className="mt-1 whitespace-pre-wrap text-ink">{t("chat-delegate.reason", { reason: d.withdrawn ?? "" })}</p>
    </div>
  );
}

function DefaultDelegatedBody(props: DelegatedBodyProps) {
  const { d } = props;
  const storedRe = useStore((s) => s.reanswered[d.ix.id]);
  // the new answer reaches the agent as a message (POST …/reanswer), so it takes what sending does, not answering a card
  const storedCanChange = useStore(() => sessionCan(getSession(d.ix.machine_id, d.ix.session_id), "send"));
  return <DelegatedBodyView {...props} re={props.reanswered !== undefined ? (props.reanswered ?? undefined) : storedRe} canChange={props.canChange ?? storedCanChange} />;
}

function DelegatedBodyView({ d, manager, re, canChange, onReanswer, onSuccess }: DelegatedBodyProps & { re?: Reanswer; canChange: boolean }) {
  const id = d.ix.id;
  const [changing, setChanging] = useState(false);
  const now = latestAnswers(d, re);
  const qs = d.ix.questions ?? [];
  return (
    <>
      <div data-delegated-answer className="flex flex-col gap-1">
        {qs.map((q) => {
          const answer = now[q.question] ?? "";
          const before = (d.answers[q.question] ?? "").trim();
          const changed = Boolean(before) && !sameAnswer(q, answer, before);
          return (
            <div key={q.question} className="min-w-0 text-[13px] leading-snug">
              <span className="block text-[12px] text-ink-3">{q.question}</span>
              <span className="block whitespace-pre-wrap text-ink">{answer || t("lib-answered.unanswered")}</span>
              {changed && <span className="block text-[12px] text-ink-3">{t("chat-delegate.was", { answer: before })}</span>}
            </div>
          );
        })}
      </div>
      {d.reason && <p className="mt-1 text-[12px] leading-snug text-ink-3">{t("chat-delegate.reason", { reason: d.reason })}</p>}
      {changing ? (
        <ReanswerForm id={id} questions={qs} before={now} manager={manager} onClose={() => setChanging(false)} onReanswer={onReanswer} onSuccess={onSuccess} />
      ) : (
        <div className="mt-2 flex items-center justify-between gap-2">
          {re ? (
            <span className="flex min-w-0 items-center gap-1 text-[11.5px] font-medium text-green">
              <Icon name="check" size={11} stroke={3} className="shrink-0" />
              <span className="truncate">{t("chat-delegate.reanswered")}</span>
            </span>
          ) : (
            <span />
          )}
          <Button tone="secondary" icon="pencil" disabled={!canChange} title={canChange ? undefined : t("agents-agentsview.cannot_send")} onClick={() => setChanging(true)}>
            {t("chat-delegate.change")}
          </Button>
        </div>
      )}
    </>
  );
}

/** "Change answer": the answers so far picked or typed out; only the ones changed go to the agent, as a message. */
function ReanswerForm({ id, questions, before, manager, onClose, onReanswer, onSuccess }: { id: string; questions: Question[]; before: Record<string, string>; manager?: string; onClose: () => void; onReanswer?: DelegatedReanswerHandler; onSuccess?: (message: string) => void }) {
  const [start] = useState(() => initialPicks(questions, before));
  const [picked, setPicked] = useState(start.picked);
  const [custom, setCustom] = useState(start.custom);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const sendingRef = useRef(false);
  const ime = useComposition();
  const enterSend = usePrefersEnterSend();
  const after = formAnswers(questions, picked, custom);
  const ready = reanswerChanged(before, after, questions) && !busy;

  const toggle = (i: number, q: Question, label: string) => {
    setCustom((c) => ({ ...c, [i]: "" }));
    setPicked((cur) => {
      const have = cur[i] ?? [];
      return { ...cur, [i]: q.multi_select ? (have.includes(label) ? have.filter((x) => x !== label) : [...have, label]) : [label] };
    });
  };

  const send = async () => {
    if (sendingRef.current || busy) return;
    sendingRef.current = true;
    const changed = changedAnswers(before, after, questions);
    setBusy(true);
    setError("");
    let r: ReanswerResult;
    try {
      r = onReanswer ? await onReanswer(id, changed, manager) : await reanswer(id, changed, manager);
    } catch (e) {
      r = { ok: false, error: errorText(e) };
    } finally {
      sendingRef.current = false;
      setBusy(false);
    }
    if (!r.ok) {
      setError(r.error);
      return;
    }
    if (!onReanswer) noteReanswer(id, changed);
    const message = t("chat-delegate.sent");
    if (onSuccess) onSuccess(message);
    else toast(message, "ok");
    onClose();
  };

  return (
    <div className="mt-2 flex flex-col gap-2 border-t border-line pt-2">
      <p className="text-[12px] leading-snug text-ink-3">{t("chat-delegate.change_hint")}</p>
      {questions.map((q, i) => (
        <div key={q.question} role="group" aria-label={q.question} className="flex flex-col gap-0.5">
          {questions.length > 1 && <span className="text-[12px] font-medium text-ink-2">{q.question}</span>}
          {(q.options ?? []).map((o) => (
            <Choice key={o.label} on={(picked[i] ?? []).includes(o.label)} multi={q.multi_select} label={o.label} desc={o.description} onClick={() => toggle(i, q, o.label)} />
          ))}
          <label className="-mx-1.5 flex items-start gap-2 rounded-control px-1.5 py-1.5 transition-colors focus-within:bg-hover hover:bg-hover">
            <span aria-hidden className="size-4 shrink-0" />
            <textarea
              rows={Math.min(6, Math.max(1, (custom[i] ?? "").split("\n").length))}
              value={custom[i] ?? ""}
              enterKeyHint={enterSend ? "send" : "enter"}
              {...ime.handlers}
              onBlur={ime.onBlur}
              onChange={(e) => {
                const v = e.target.value;
                setCustom((c) => ({ ...c, [i]: v }));
                if (v) setPicked((p) => ({ ...p, [i]: [] }));
              }}
              onKeyDown={(e) => {
                if (ime.busy(e.nativeEvent)) return;
                if (enterInsertsNewline(e)) {
                  e.preventDefault();
                  insertTextareaNewline(e.currentTarget, (next) => {
                    setCustom((c) => ({ ...c, [i]: next }));
                    if (next) setPicked((p) => ({ ...p, [i]: [] }));
                  });
                  return;
                }
                if (enterSends(e) && !e.metaKey && !e.altKey) {
                  e.preventDefault();
                  if (ready) void send();
                }
              }}
              placeholder={t("chat-interactions.custom_placeholder")}
              aria-label={t("chat-interactions.custom_answer")}
              className="max-h-32 min-w-0 flex-1 resize-none overflow-y-auto bg-transparent text-meta leading-5 text-ink outline-none placeholder:text-ink-3"
            />
          </label>
        </div>
      ))}
      {error && (
        <p role="alert" className="text-[12px] leading-snug text-red">
          {error}
        </p>
      )}
      <div className="flex items-center justify-end gap-2">
        <Button tone="quiet" onClick={onClose}>
          {t("common.cancel")}
        </Button>
        <Button tone="primary" busy={busy} disabled={!ready} onClick={() => void send()}>
          {t("chat-delegate.send")}
        </Button>
      </div>
    </div>
  );
}
