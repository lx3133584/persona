// A connector's inbox item opened (iOS InboxConnectorViews / ConnectorThread): the thread as the hub reads it
// (GET /api/v1/connectors/{id}/thread) — a chat app's conversation as bubbles, with a reply box
// when the thread names its reply action (POST …/thread/reply).
// A thread that cannot be read (a CI run, a rate limit, a connector without threads) shows what the hub collected
// about the item instead, with "Open in X". Read-only otherwise: no pages for browsing the source (CLAUDE.md).
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { api, ApiError, errorText, isAbort } from "../../lib/api";
import {
  chatHeadline, isChatThread, loadThread, mediaLine, mediaURL, mergeNewest, mergeOlder,
  reachMessage, replyInThread, startsGroup, type ThreadMedia, type ThreadMessage, type ThreadPage,
} from "../../lib/connectors";
import { itemPath, itemRequest, withToken, type InboxItem } from "../../lib/inbox";
import { tightCJK } from "../../lib/inbox-page";
import { atNewest } from "../../lib/lark-history";
import { defaultManager, ItemManager, useItemManager, withManager } from "../../lib/manager-choice";
import { openLink } from "../../lib/links";
import { t } from "../../i18n";
import { Button, cx, Loading, toast } from "../../ui/atoms";
import { Icon } from "../../ui/icons";
import { Markdown } from "../../ui/Markdown";
import { ImageViewer } from "../chat/ImageViewer";
import { scrollBehavior } from "../../ui/stream/motion";
import { Monogram, useFollowEnd } from "./InboxParts";
import { useLarkWrites } from "./lark-write-gate";
import { ConnectorPicture } from "./ConnectorPicture";
import { SignedImg } from "../../ui/SignedImg";
import { imageAspectRatio, useIntrinsicImageSize } from "../../ui/use-intrinsic-image-size";
import { LarkInboxContent } from "./LarkInboxContent";
import { ConnectorReadNotice, ConnectorReplyTarget, conversationFailure, type ConversationFailure } from "./ConnectorReadNotice";
import { usePublicUIPlacements } from "../../lib/ui-placements-client";
import { useComposition } from "../../lib/ime";
import { enterInsertsNewline, enterSends, insertTextareaNewline, PHONE, useMedia, usePrefersEnterSend } from "../../lib/viewport";
import { INBOX_REPLY_QUOTE, projectInboxDetailToolbar } from "./inbox-detail-toolbar-placements";

const OPAQUE_SYSTEM_PROTOCOLS = new Set(["sms:", "mailto:", "tel:"]);

function hasControlChar(url: string): boolean {
  for (let i = 0; i < url.length; i++) {
    const c = url.charCodeAt(i);
    if (c <= 0x1f || c === 0x7f) return true;
  }
  return false;
}

/** Validate a connector/system open URL: credential-free http(s) with an explicit authority, or an allowlisted system deep link. */
export function safeSystemURL(url?: string): { href: string; external: boolean } | null {
  const trimmed = url?.trim();
  if (!trimmed || hasControlChar(trimmed)) return null;
  let parsed: URL;
  try {
    parsed = new URL(trimmed);
  } catch {
    return null;
  }
  if (parsed.username || parsed.password) return null;
  if (parsed.protocol === "https:" || parsed.protocol === "http:") {
    if (/\s/.test(trimmed) || !/^https?:\/\//i.test(trimmed)) return null;
    const auth = trimmed.replace(/^https?:\/\//i, "").split(/[/?#]/, 1)[0];
    if (!auth || auth.includes("@") || auth.includes("\\") || !parsed.hostname) return null;
    return { href: parsed.href, external: true };
  }
  if (parsed.protocol === "tg:") {
    if (/\s/.test(trimmed) || !/^tg:\/\//i.test(trimmed)) return null;
    const auth = trimmed.slice(5).split(/[/?#]/, 1)[0];
    if (!auth || auth.includes("@") || auth.includes("\\") || !parsed.hostname) return null;
    return { href: parsed.href, external: false };
  }
  if (OPAQUE_SYSTEM_PROTOCOLS.has(parsed.protocol)) {
    if (/^(?:sms|mailto|tel):\/\//i.test(trimmed) || parsed.hostname) return null;
    if (parsed.pathname === "" && parsed.search === "") return null;
    return { href: parsed.href, external: false };
  }
  return null;
}

/** A link the system handles (sms:, tg://) goes to it; a web page opens in a tab. */
export function openSystem(url: string) {
  const target = safeSystemURL(url);
  if (!target) return;
  if (target.external) window.open(target.href, "_blank", "noopener,noreferrer");
  else location.href = target.href;
}

const clock = (iso: string) => {
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) || d.getFullYear() < 1900 ? "" : `${String(d.getHours()).padStart(2, "0")}:${String(d.getMinutes()).padStart(2, "0")}`;
};

export function ConnectorBody({ item }: { item: InboxItem }) {
  // The whole page, including in-flight reads and history, belongs to this manager's item and thread.
  const shown = useItemManager();
  const manager = item.manager ?? shown;
  const ownerKey = JSON.stringify([manager || defaultManager(), item.id, item.source, item.connector?.thread ?? ""]);
  // Archived GitHub notifications still have their inbox context and link, but no live connector thread.
  return <ItemManager.Provider value={manager}>
    {item.source === "github"
      ? <ConnectorText key={ownerKey} item={item} />
      : <ConnectorThreadBody key={ownerKey} item={item} manager={manager} />}
  </ItemManager.Provider>;
}

function ConnectorThreadBody({ item, manager }: { item: InboxItem; manager?: string }) {
  const id = item.source;
  const readOnly = id === "larkcli" && !useLarkWrites();
  const thread = item.connector?.thread ?? "";
  const [page, setPage] = useState<ThreadPage | null>(null);
  const [failure, setFailure] = useState<ConversationFailure | null>(null);
  const [loaded, setLoaded] = useState(false);
  const [older, setOlder] = useState(false);
  // Apply responses synchronously so a history continuation sees a replaced window even in one React batch.
  const currentPage = useRef<ThreadPage | null>(null);
  const owner = useRef<object | null>(null);
  const newestRead = useRef(0);
  const historyPending = useRef<object | null>(null);
  useLayoutEffect(() => {
    owner.current = {};
    return () => {
      owner.current = null;
      historyPending.current = null;
    };
  }, []);

  const load = useCallback(async () => {
    const scope = owner.current;
    if (!scope) return;
    const request = ++newestRead.current;
    const current = () => owner.current === scope && newestRead.current === request;
    try {
      const p = await loadThread(id, thread, undefined, manager);
      if (!current()) return;
      const next = mergeNewest(currentPage.current, p);
      // mergeNewest returns the incoming page when it discards the previous window: its history cursor retires too.
      if (next === p) {
        historyPending.current = null;
        setOlder(false);
      }
      currentPage.current = next;
      setPage(next);
      setFailure(null);
      setLoaded(true);
    } catch (e) {
      if (!current()) return;
      // Said over the text only when it is worth saying (a rate limit, the connector unavailable); a thread that
      // simply has no page of its own (a CI run; a subscription's item, which an older manager answers with 404
      // `no connector`, #5537) falls back quietly; a source without conversations is noted, the rest said.
      setFailure(e instanceof ApiError && e.status === 404 ? null : conversationFailure(e));
      setLoaded(true);
    }
  }, [id, thread, manager]);
  // Again when the item moves (a new message came in).
  useEffect(() => void load(), [load, item.updated_at]);

  const loadOlder = async () => {
    const scope = owner.current;
    const start = currentPage.current;
    if (!scope || !start?.before || historyPending.current) return;
    const pending = {};
    historyPending.current = pending;
    const current = () => owner.current === scope && historyPending.current === pending;
    setOlder(true);
    try {
      const p = await loadThread(id, thread, start.before, manager);
      const have = currentPage.current;
      if (!current() || !have) return;
      const next = mergeOlder(have, p);
      currentPage.current = next;
      setPage(next);
    } catch (e) {
      if (current()) toast(t("inbox-connectorthread.older_failed", { error: errorText(e) }), "error");
    } finally {
      if (current()) {
        historyPending.current = null;
        setOlder(false);
      }
    }
  };

  // A quote's message: the pages before it read until it is on screen (a few at most, as iOS); whether it is.
  const reach = async (msg: string) => {
    const scope = owner.current;
    const start = currentPage.current;
    if (!scope || !start) return;
    if (start.messages.some((m) => m.id === msg)) return true;
    if (historyPending.current) return;
    const pending = {};
    historyPending.current = pending;
    const current = () => owner.current === scope && historyPending.current === pending;
    setOlder(true);
    try {
      const r = await reachMessage(start, msg, async (before) => {
        if (!current()) throw new Error("Thread history retired");
        const p = await loadThread(id, thread, before, manager);
        const have = currentPage.current;
        if (!current() || !have) throw new Error("Thread history retired");
        // Merge only the fetched history, not the jump's older snapshot of the newest messages.
        const next = mergeOlder(have, p);
        currentPage.current = next;
        setPage(next);
        return p;
      });
      if (!current()) return;
      return r.found;
    } catch (e) {
      if (current()) toast(t("inbox-connectorthread.older_failed", { error: errorText(e) }), "error");
    } finally {
      if (current()) {
        historyPending.current = null;
        setOlder(false);
      }
    }
  };

  const send = async (text: string, replyTo?: ThreadMessage) => {
    const scope = owner.current;
    if (!scope || readOnly || !page?.chat.reply) return false;
    try {
      await replyInThread(id, { thread, action: page.chat.reply, text, reply_to: replyTo?.id }, manager);
    } catch (e) {
      if (owner.current === scope) toast(t("inbox-connectorthread.send_failed", { error: errorText(e) }), "error");
      return false;
    }
    // Provider delivery succeeded: a failed refresh must not offer the same message for another send.
    if (owner.current === scope) await load();
    return true;
  };

  if (!page && !loaded) return <div className="p-5"><Loading label={t("inbox-connectorthread.loading", { name: item.account_name || id })} /></div>;
  if (!page || (!isChatThread(page.chat) && !(id === "larkcli" && !page.chat.kind))) return <><ConnectorReplyTarget item={item} /><ConnectorText item={item} problem={failure || undefined} onRetry={() => void load()} /></>;
  const composerKey = JSON.stringify([manager || defaultManager(), item.id, id, thread]);
  return <>
    <ConnectorReplyTarget item={item} page={page} />
    {failure && <div className="shrink-0 px-4 py-2"><ConnectorReadNotice failure={failure} onRetry={() => void load()} /></div>}
    <ChatThread key={composerKey} id={id} page={{ ...page, chat: { ...page.chat, name: page.chat.name || item.title } }} older={older} readOnly={readOnly} onOlder={() => void loadOlder()} onReach={reach} onSend={send} />
  </>;
}

// ── what the hub collected (no thread page) ──────────────

function ConnectorText({ item, problem, onRetry }: { item: InboxItem; problem?: ConversationFailure; onRetry?: () => void }) {
  const [context, setContext] = useState<string | null>(null);
  const [failure, setFailure] = useState("");
  const c = item.connector;
  const replyTarget = item.source !== "github" && item.source !== "larkcli" && c?.can_reply ? c.reply_to : undefined;
  useEffect(() => {
    let live = true;
    const abort = new AbortController();
    api<InboxItem>(itemPath(item.id), { headers: itemRequest(item), signal: abort.signal })
      .then((r) => live && (setContext(r.context ?? ""), setFailure("")))
      .catch((e) => { if (live && !isAbort(e)) setFailure(errorText(e)); });
    return () => {
      live = false;
      abort.abort();
    };
  }, [item.id, item.manager]);
  return (
    <div className="min-h-0 flex-1 overflow-y-auto">
      <div className="mx-auto flex max-w-[760px] flex-col gap-3 px-4 py-5 sm:px-6">
        {(c?.url || replyTarget) && (
          <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
            {c?.url && (
              // opens the connector item's external source page
              <Button tone="secondary" icon="external" onClick={() => openLink(c.url!, item.title, item.manager)}>
                {item.source === "assistant" ? t("inbox-connectorthread.open_chat") : tightCJK(t("inbox-connectorthread.open_in", { name: item.account_name || item.source }))}
              </Button>
            )}
            {replyTarget && <p className="min-w-0 text-label text-ink-3">{t("inbox-connectorthread.reply_goes", { how: replyTarget })}</p>}
          </div>
        )}
        {problem && onRetry && <ConnectorReadNotice failure={problem} onRetry={onRetry} />}
        {!onlyTitleAndSummary(item, context) && <p className="text-label font-medium text-ink-3">{t("inbox-connectorthread.content")}</p>}
        {onlyTitleAndSummary(item, context) ? null : context === null && !failure ? <Loading /> : failure ? (
          <p className="text-tree-row text-red">{t("inbox-connectorthread.content_failed", { error: failure })}</p>
        ) : (
          <div className="text-meta leading-relaxed break-words whitespace-pre-wrap text-ink select-text">{context || item.preview || t("inbox-connectorthread.no_collected_content")}</div>
        )}
      </div>
    </div>
  );
}

/** The assistant's own row whose text is only its title and summary (or its Markdown `body`), already shown above: no
 *  Content section. */
function onlyTitleAndSummary(item: InboxItem, context: string | null): boolean {
  if (item.source !== "assistant" || !item.summary) return false;
  const flat = (s: string) => s.replace(/\s+/g, " ").trim();
  const text = flat(context ?? item.preview ?? "");
  return text === "" || [item.summary, item.body].some((s) => !!s && (text === flat(`${item.title} ${s}`) || text === flat(s)));
}

// ── the answer box ───────────────────────────────────────

function ThreadComposer({ placeholder, replyTo, onClearReply, onSend }: {
  placeholder: string;
  replyTo?: ThreadMessage | null;
  onClearReply?: () => void;
  onSend: (text: string, replyTo?: ThreadMessage) => Promise<boolean>;
}) {
  const [text, setText] = useState("");
  const [sending, setSending] = useState(false);
  const sendPending = useRef(false);
  const draftRevision = useRef(0);
  const ref = useRef<HTMLTextAreaElement>(null);
  const ime = useComposition();
  const enterSend = usePrefersEnterSend();
  useLayoutEffect(() => {
    draftRevision.current++;
  }, [replyTo]);
  useEffect(() => {
    if (replyTo) ref.current?.focus();
  }, [replyTo]);
  const submit = async () => {
    const body = text.trim();
    if (!body || sendPending.current) return;
    sendPending.current = true;
    const submittedRevision = draftRevision.current;
    setSending(true);
    try {
      const ok = await onSend(body, replyTo ?? undefined);
      // Typing or changing a quote starts a new draft, even if its words later match the sent message.
      if (ok && draftRevision.current === submittedRevision) {
        setText("");
        onClearReply?.();
        if (ref.current) ref.current.style.height = "auto";
      }
    } finally {
      sendPending.current = false;
      setSending(false);
    }
  };
  return (
    <div className="shrink-0 border-t border-line bg-surface px-3 py-2 sm:px-4">
      <div className="mx-auto max-w-[760px]">
        {replyTo && (
          <div data-ui-placement={INBOX_REPLY_QUOTE} className="mb-2 flex items-center gap-1.5 rounded-[8px] bg-inset px-3 py-1.5 text-label text-ink-2">
            <Icon name="quote" size={12} className="shrink-0 text-accent-ink" />
            <span className="shrink-0 font-medium text-ink">{t("inbox-connectorthread.quoted_sender", { name: replyTo.mine ? t("inbox-connectorthread.me") : replyTo.sender.name })}</span>
            <span className="min-w-0 flex-1 truncate text-ink-3">{replyTo.text || (replyTo.media?.length ? mediaLine(replyTo.media[0]) : "")}</span>
            {/* clears the active reply quote in the thread composer */}
            <button type="button" onClick={onClearReply} title={t("inbox-connectorthread.cancel_quote")} aria-label={t("inbox-connectorthread.cancel_quote")} className="shrink-0 rounded p-0.5 text-ink-3 hover:bg-hover hover:text-ink">
              <Icon name="x" size={12} />
            </button>
          </div>
        )}
        <div className="flex items-end gap-2" data-ui-protected="true" data-inbox-reply-delivery>
          <textarea
            ref={ref}
            value={text}
            rows={1}
            enterKeyHint={enterSend ? "send" : "enter"}
            aria-label={placeholder}
            placeholder={placeholder}
            {...ime.handlers}
            onBlur={ime.onBlur}
            onChange={(e) => {
              draftRevision.current++;
              setText(e.target.value);
              e.target.style.height = "auto";
              e.target.style.height = `${Math.min(e.target.scrollHeight, 140)}px`;
            }}
            onKeyDown={(e) => {
              if (ime.busy(e.nativeEvent)) return;
              if (enterInsertsNewline(e)) {
                e.preventDefault();
                const el = e.currentTarget;
                insertTextareaNewline(el, (next) => {
                  draftRevision.current++;
                  setText(next);
                  queueMicrotask(() => {
                    if (!el.isConnected) return;
                    el.style.height = "auto";
                    el.style.height = `${Math.min(el.scrollHeight, 140)}px`;
                  });
                });
                return;
              }
              if (enterSends(e) && !e.altKey) {
                e.preventDefault();
                void submit();
              }
            }}
            className="max-h-[140px] min-h-[36px] flex-1 resize-none rounded-[10px] bg-field px-3 py-1.5 text-meta leading-relaxed text-ink shadow-inset-field outline-none placeholder:text-ink-3 focus:shadow-[inset_0_0_0_1px_var(--accent)]"
          />
          {/* host-protected core thread reply send action (core/inbox.reply-delivery) */}
          <Button tone="accent" icon="send" busy={sending} disabled={!text.trim()} onClick={() => void submit()} className="h-9">
            {t("inbox-connectorthread.send")}
          </Button>
        </div>
      </div>
    </div>
  );
}

function OlderButton({ busy, onClick }: { busy: boolean; onClick: () => void }) {
  return (
    <div className="flex justify-center pb-2">
      {/* pages older thread history in place */}
      <Button tone="quiet" busy={busy} onClick={onClick}>{t("inbox-connectorthread.older")}</Button>
    </div>
  );
}

// ── a chat app's conversation (Telegram) ─────────────────

function ChatThread({ id, page, older, readOnly = false, onOlder, onReach, onSend }: {
  id: string;
  page: ThreadPage;
  older: boolean;
  readOnly?: boolean;
  onOlder: () => void;
  /** Whether the message was reached; undefined when busy, retired or the read already reported its failure. */
  onReach: (id: string) => Promise<boolean | undefined>;
  onSend: (text: string, replyTo?: ThreadMessage) => Promise<boolean>;
}) {
  const scroller = useRef<HTMLDivElement>(null);
  const [replyTo, setReplyTo] = useState<ThreadMessage | null>(null);
  const publicPlacements = usePublicUIPlacements();
  const phone = useMedia(PHONE);
  const detailPlacement = useMemo(
    () => projectInboxDetailToolbar(publicPlacements, phone ? "compact" : "regular"),
    [publicPlacements, phone],
  );
  // The message a quote led back to, lit for a moment (n tells a second jump to the same one apart).
  const [flash, setFlash] = useState<{ id: string; n: number } | null>(null);
  const last = page.messages[page.messages.length - 1]?.id;
  const group = page.chat.kind !== "dm";
  const headline = chatHeadline(page.chat);
  // Where the last scroll left the list (atNewest), and whether a quote's jump holds it.
  const atEnd = useRef(true);
  const away = useRef(false);
  // At the newest message on open and when one comes in (an older page leaves the scroll where it was).
  useLayoutEffect(() => {
    const el = scroller.current;
    if (!el) return;
    el.scrollTop = el.scrollHeight;
    atEnd.current = true;
  }, [last]);
  // At its newest message the list keeps it in view (the keyboard, a longer answer, a picture loading); a quote's jump
  // and an older page asked for are left alone.
  useFollowEnd(scroller, () => atEnd.current && !away.current);
  // To the quoted message once it is drawn: centred, without the smooth scroll when the user asks for less motion.
  useEffect(() => {
    away.current = flash !== null;
    if (!flash) return;
    const row = [...(scroller.current?.querySelectorAll<HTMLElement>("[data-mid]") ?? [])].find((el) => el.dataset.mid === flash.id);
    row?.scrollIntoView?.({ block: "center", behavior: scrollBehavior() });
    const off = setTimeout(() => setFlash(null), 1600);
    return () => clearTimeout(off);
  }, [flash]);
  const jump = async (to: string) => {
    const found = await onReach(to);
    if (found) setFlash({ id: to, n: Date.now() });
    else if (found === false) toast(t("inbox-connectorthread.quote_not_found"));
  };
  return (
    <div className="flex h-full min-h-0 flex-col">
      {headline && <p className="shrink-0 truncate border-b border-line px-4 py-1.5 text-center text-label text-ink-3 tabular-nums">{headline}</p>}
      <div ref={scroller} onScroll={(e) => {
        atEnd.current = atNewest(e.currentTarget);
      }} className="min-h-0 flex-1 overflow-y-auto">
        <div className="mx-auto max-w-[760px] px-3 py-3 sm:px-5">
          {page.before && <OlderButton busy={older} onClick={() => {
            // asking for older messages leaves the end, even in a thread short enough to show it
            atEnd.current = false;
            onOlder();
          }} />}
          {!page.messages.length && <p className="py-10 text-center text-tree-row text-ink-3">{t("inbox-connectorthread.empty")}</p>}
          {page.messages.map((m, i) => (
            <Bubble key={m.id} id={id} m={m} head={startsGroup(m, page.messages[i - 1])} group={group} lit={flash?.id === m.id}
              onQuote={m.reply_to?.id ? () => void jump(m.reply_to!.id) : undefined} onReply={!readOnly && page.chat.reply && detailPlacement.showReplyQuote ? () => setReplyTo(m) : undefined} />
          ))}
        </div>
      </div>
      {!readOnly && page.chat.reply ? (
        <ThreadComposer placeholder={t("inbox-connectorthread.send_to", { name: page.chat.name })} replyTo={replyTo} onClearReply={() => setReplyTo(null)} onSend={onSend} />
      ) : null}
    </div>
  );
}

function Bubble({ id, m, head, group, lit, onQuote, onReply }: {
  id: string;
  m: ThreadMessage;
  head: boolean;
  group: boolean;
  /** A quote just led back here. */
  lit?: boolean;
  /** Back to the message its quote answers. */
  onQuote?: () => void;
  onReply?: () => void;
}) {
  if (m.event) return <p data-mid={m.id} className="px-2 py-2 text-center text-submeta text-ink-3">{m.text || t("inbox-connectorthread.message_unavailable")}</p>;
  const mine = !!m.mine;
  // The content component validates the full envelope once; layout only needs a candidate check.
  const larkCard = id === "larkcli" && /^\s*<card(?:\s|>)/.test(m.text || "");
  const pictures = (m.media ?? []).filter((x) => (x.kind === "image" || x.kind === "sticker" || x.kind === "video") && (x.ref || x.thumb));
  const others = (m.media ?? []).filter((x) => !pictures.includes(x));
  const bare = !m.text && !m.reply_to && !others.length; // only pictures: no bubble around them
  return (
    <div data-mid={m.id} className={cx("group/msg flex items-start gap-2 rounded-[16px] motion-safe:transition-colors motion-safe:duration-300", head || larkCard ? "mt-2.5" : "mt-0.5", mine && "flex-row-reverse", lit && "bg-accent-tint")}>
      {!mine && <span className="w-8 shrink-0">{(head || larkCard) && <Monogram name={m.sender.name} size={32} avatarURL={m.sender.avatar_url} src={m.sender.avatar ? mediaURL(id, m.sender.avatar) : undefined} />}</span>}
      <div className={cx("flex min-w-0 flex-col", larkCard ? "w-full max-w-full" : "max-w-[78%]", mine ? "items-end" : "items-start")}>
        {(head || larkCard) && (group || id === "larkcli") && !mine && <span className="mb-0.5 px-1 text-submeta font-medium text-ink-2">{m.sender.name || t("inbox-connectorthread.unknown_sender")}</span>}
        {pictures.map((x, i) => <Picture key={i} id={id} media={x} />)}
        {larkCard ? <div className="w-full min-w-0">
          {m.reply_to &&
            // jumps to the quoted message in the thread
            <button type="button" onClick={onQuote} className="mb-2 block w-full truncate border-l-2 border-line-strong pl-2 text-left text-xs text-ink-3" aria-label={t("inbox-connectorthread.quote_jump", { text: m.reply_to.text || t("inbox-connectorthread.a_message") })}>{m.reply_to.from || m.reply_to.text || t("inbox-connectorthread.a_message")}</button>}
          <LarkInboxContent key={m.id} text={m.text!} markdown />
        </div> : !bare && (
          <div className={cx("rounded-[16px] px-3 py-1.5 text-meta leading-relaxed break-words", mine ? "bg-user-bubble text-ink" : "bg-surface text-ink shadow-card", pictures.length > 0 && "mt-1")}>
            {m.reply_to && (() => {
              const quote = `${m.reply_to.from ? t("inbox-connectorthread.quoted_sender", { name: m.reply_to.from }) : ""}${m.reply_to.text || t("inbox-connectorthread.a_message")}`;
              const look = "mb-1 block w-full truncate border-l-2 border-line-strong pl-2 text-left text-label text-ink-3";
              return onQuote ? (
                // jumps to the quoted message in the thread
                <button type="button" onClick={onQuote} title={t("inbox-connectorthread.quote_jump", { text: quote })} aria-label={t("inbox-connectorthread.quote_jump", { text: quote })}
                  className={cx(look, "rounded-r-[4px] hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent")}>
                  {quote}
                </button>
              ) : <p className={look}>{quote}</p>;
            })()}
            {others.map((x, i) => (
              <p key={i} className="flex items-center gap-1.5 text-tree-row text-ink-2">
                <Icon name={x.kind === "voice" ? "play" : "clip"} size={12} className="shrink-0" />
                <span className="truncate">{mediaLine(x)}</span>
              </p>
            ))}
            {m.text && (id === "larkcli" ? <LarkInboxContent key={m.id} text={m.text} markdown={m.format === "markdown"} /> : m.format === "markdown" ? <Markdown text={m.text} small askImages /> : <span className="whitespace-pre-wrap select-text">{m.text}</span>)}
          </div>
        )}
        <span className="mt-0.5 flex items-center gap-1.5 px-1 text-[10.5px] text-ink-3 tabular-nums">
          {clock(m.at)}
          {m.edited && <span>{t("inbox-connectorthread.edited")}</span>}
          {onReply && (
            // renders projected core/inbox.reply-quote trigger on thread messages
            <button type="button" data-ui-placement={INBOX_REPLY_QUOTE} onClick={onReply} className="touch-hit flex items-center gap-0.5 whitespace-nowrap rounded text-ink-3 opacity-0 hover:text-ink focus-visible:opacity-100 focus-visible:outline-2 focus-visible:outline-accent group-hover/msg:opacity-100 group-focus-within/msg:opacity-100 [@media(hover:none)]:opacity-100">
              <Icon name="quote" size={10} />
              {t("inbox-connectorthread.reply")}
            </button>
          )}
        </span>
      </div>
    </div>
  );
}

function Picture({ id, media }: { id: string; media: ThreadMedia }) {
  if (id === "larkcli" && media.kind === "image") return <ConnectorPicture id={id} media={media} />;
  return <OtherPicture id={id} media={media} />;
}

function OtherPicture({ id, media }: { id: string; media: ThreadMedia }) {
  const ref = media.ref || media.thumb!;
  const src = withToken(withManager(mediaURL(id, ref), useItemManager()));
  const isImage = media.kind === "image";
  const sticker = media.kind === "sticker";
  const [viewing, setViewing] = useState(false);
  const metadataRatio = imageAspectRatio(media);
  const { size, imageProps } = useIntrinsicImageSize(isImage && metadataRatio === undefined ? src : undefined);
  const ratio = metadataRatio ?? imageAspectRatio(size) ?? 4 / 3;
  const width = Math.min(sticker ? 140 : 260, (metadataRatio === undefined ? size?.width : media.width) ?? 260);
  const img = (
    <SignedImg
      key={src}
      src={src}
      alt={media.emoji || media.name || ""}
      loading="lazy"
      {...(isImage ? imageProps : undefined)}
      className={cx("size-full", isImage || sticker ? "object-contain" : "object-cover")}
    />
  );
  if (isImage) {
    return (
      <>
        {/* opens the thread image in the lightbox viewer */}
        <button
          type="button"
          onClick={() => setViewing(true)}
          aria-label={t("inbox-connectorthread.view_image")}
          className="relative block max-w-full overflow-hidden rounded-[14px] outline-none transition-transform duration-150 focus-visible:ring-2 focus-visible:ring-accent active:scale-[0.98] motion-reduce:transition-none"
          style={{ width: Math.min(width, 288 * ratio), aspectRatio: ratio }}
          data-thread-picture
        >
          {img}
        </button>
        {viewing && src && <ImageViewer images={[{ id: src, src, mime: media.mime }]} start={0} onClose={() => setViewing(false)} />}
      </>
    );
  }
  return (
    <span className="relative block overflow-hidden rounded-[14px]" style={{ width, height: Math.round(width / ratio) }}>
      {img}
      {media.kind === "video" && (
        <span className="absolute inset-0 flex items-center justify-center">
          <span className="flex size-10 items-center justify-center rounded-full bg-black/50 text-white"><Icon name="play" size={16} /></span>
          {media.duration ? <span className="selection-inverted absolute right-1.5 bottom-1.5 rounded-[5px] bg-black/55 px-1 text-[10.5px] text-white tabular-nums">{/* i18n-ignore: strips the prefix lib/connectors mediaLine writes */ mediaLine(media).replace(/^视频 /, "")}</span> : null}
        </span>
      )}
    </span>
  );
}
