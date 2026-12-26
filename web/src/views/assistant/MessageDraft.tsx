import { useEffect, useId, useRef, useState } from "react";
import { ApiError } from "../../lib/api";
import { draftBlank } from "../../lib/draft-blank";
import { cardDismissed, cardFiled, cardSent, currentCard, draftHeaders, feedItemManager, field, later, useFeed, type FeedItem } from "../../lib/feed";
import { dismissMessage, followFiledDrafts, putAwayGoneDraft, rejectMessage, sendMessage, undoDismissMessage } from "../../lib/feed-actions";
import { loadRoutedItem, unsentReplies, useInbox } from "../../lib/inbox";
import { MANAGER_HEADER, sameManager } from "../../lib/manager-choice";
import { useStore } from "../../lib/store";
import { statusWord, type WaitReason } from "../../lib/todo-wait-reason";
import { taskStatusLabel, todoStatusCue, todoTaskStatus } from "../../features/tasks/status";
import { uuid } from "../../lib/format";
import { Button, IconButton, Menu, toast, useMenu } from "../../ui/atoms";
import { Icon } from "../../ui/icons";
import { When } from "../../ui/When";
import { CardBlock, CardHead, CardQuestion } from "../../ui/CardHead";
import { ReplyDraftEditor } from "../../ui/ReplyDraftEditor";
import type { MenuItem } from "../../ui/menu-model";
import { cardOffer } from "../../lib/card-actions";
import { t } from "../../i18n";
import type { ComponentType } from "react";
import type { Todo, TodoStatus } from "../../lib/todos";
import type { Session } from "../../lib/types";
import { directionAskTarget, useAskInChat } from "./AskAboutDecision";
import { OutboundSenderPicker, useOutboundSenderSelection, useOutboundToneAdapt } from "../chat/outbound-sender";
import { invalidateInboxSenders, isEligibleInboxSenderItem, isEligibleSenderSource, isSenderInvalidationCode, useInboxSenders } from "../inbox/outbound-senders";

export interface DraftTaskHelpers {
  useTodo: (id: string | undefined) => Todo | undefined;
  useTaskNow: (todo: Todo | undefined) => { status: TodoStatus; lead?: Session; wait?: WaitReason } | undefined;
  progressOf: (lead: Session | undefined) => { text: string; for?: string } | null;
  TaskMark: ComponentType<{ status: TodoStatus }>;
  openTask: (id: string) => void;
}

/** What unfolds at a card's foot, whole: in the tray its last row would open below the edge. */
const showWhole = (el: HTMLElement | null) => el?.scrollIntoView?.({ block: "nearest" });

// Loaded only when a draft/history card is opened, not by the collapsed first-screen tray.
export default function MessageDraft({ item, tasks, onOpenChat }: { item: FeedItem; tasks: DraftTaskHelpers; /** Asking about the draft opened a chat (the tray closes). */ onOpenChat?: () => void }) {
  const menu = useMenu();
  const { useTodo, useTaskNow, progressOf, TaskMark, openTask } = tasks;
  const todo = useTodo(field(item, "todo_id"));
  const now = useTaskNow(todo);
  const sent = cardSent(item);
  // handled without a reply from here: nothing left to edit or send
  const filed = cardFiled(item);
  const dismissed = cardDismissed(item);
  // turned down with a reason: its draft is being written again, as a new card
  const rejected = dismissed ? field(item, "reject_reason") : undefined;
  // its own Agent took it back
  const withdrawn = dismissed ? field(item, "withdrawn_reason") : undefined;
  const resolved = !!(sent || filed || dismissed);
  const busy = useFeed((s) => !!s.busy[item.id]);
  const sessionManager = useStore((s) => {
    for (const list of Object.values(s.sessions)) {
      const match = list.find((x) => x.session_id === item.conversation);
      if (match) return match.manager;
    }
    return undefined;
  });
  // edited here; the words of a Send that failed are kept, by card, for when it is opened again
  const [text, setText] = useState<string | null>(() => unsentReplies.get(item.id) ?? null);
  // the owner's words while they turn the draft down; null while they do not
  const [reason, setReason] = useState<string | null>(null);
  const attemptRef = useRef<{ cardId: string; draft: string; clientId: string } | null>(null);
  const headingId = useId();
  const itemId = item.ref;
  const source = field(item, "source");
  // A legacy draft with no manager can still infer the owner from a unique list match.
  const lookupOwner = !resolved && !!itemId && !sessionManager && !feedItemManager(item);
  const inboxMatches = useInbox((s) => lookupOwner && s.fullPending ? [] : s.items.filter((x) => x.id === itemId), lookupOwner);
  const fallbackManager = sessionManager ?? (inboxMatches.length === 1 ? inboxMatches[0].manager : undefined);
  const senderHeaders = draftHeaders(item, fallbackManager);
  const manager = senderHeaders[MANAGER_HEADER];
  const routedItem = useInbox((s) => s.history.find((x) => x.id === itemId && sameManager(x.manager, manager)), false);
  const inboxItem = inboxMatches.find((x) => sameManager(x.manager, manager)) ?? routedItem;
  const inboxLoaded = useInbox((s) => !lookupOwner || (s.loaded && !s.fullPending), false);
  useEffect(() => {
    if (itemId && inboxLoaded && !resolved && !inboxItem) void loadRoutedItem(itemId, manager);
  }, [itemId, inboxLoaded, resolved, inboxItem, manager]);
  // its item was filed while the card was open here: the card says so, as after a reload
  const itemDone = inboxItem?.done_at;
  useEffect(() => {
    if (itemDone) followFiledDrafts(item.conversation);
  }, [itemDone, item.conversation]);
  const eligibleSenders = !resolved && Boolean(itemId) && (
    inboxItem ? isEligibleInboxSenderItem(inboxItem) : isEligibleSenderSource(source)
  );
  const senders = useInboxSenders({
    itemId,
    manager,
    headers: senderHeaders,
    enabled: eligibleSenders,
  });
  const senderScope = `${item.id}\0${itemId ?? ""}\0${manager ?? ""}`;
  const sender = useOutboundSenderSelection({
    scopeKey: senderScope,
    options: senders.options,
    defaultSender: senders.defaultSender,
    busy,
    loading: eligibleSenders && senders.loading,
  });
  const draft = text ?? field(item, "draft") ?? "";
  const tone = useOutboundToneAdapt(sender, {
    scopeKey: senderScope,
    enabled: !resolved && eligibleSenders,
    text: draft,
    onApplyText: setText,
    manager,
    headers: senderHeaders,
    disabled: busy,
  });
  const displayed = sent?.text ?? draft;
  const blank = resolved ? undefined : draftBlank(draft, field(item, "draft"));
  const dismiss = async () => {
    try {
      const receipt = await dismissMessage(item);
      if (!receipt) return;
      // the hub restores no draft whose message can no longer be replied to
      toast(t("assistant-task-actions.dismissed_not_sent"), "ok", cardFiled(currentCard(item)) ? undefined : {
        label: t("assistant-task-actions.undo_dismiss"),
        run: () => {
          void undoDismissMessage(item, receipt).then(
            (restored) => restored && toast(t("assistant-task-actions.dismiss_undone"), "ok"),
            (e) => toast(t("assistant-task-actions.undo_dismiss_failed", { error: String(e instanceof Error ? e.message : e) }), "error"),
          );
        },
      });
    } catch (e) {
      failed(e, "assistant-task-actions.dismiss_failed");
    }
  };
  const failed = (e: unknown, words: "assistant-task-actions.dismiss_failed" | "assistant-task-actions.send_failed" | "assistant-draft-card.reject_failed") => {
    if (putAwayGoneDraft(item, e, words === "assistant-task-actions.dismiss_failed")) toast(t("assistant-draft-card.gone"), "info");
    else toast(t(words, { error: String(e instanceof Error ? e.message : e) }), "error");
  };
  const cancel = () => setReason(null);
  const confirm = async () => {
    try {
      if (await rejectMessage(item, reason ?? "")) toast(t("assistant-draft-card.rejected_toast"), "ok");
    } catch (e) {
      failed(e, "assistant-draft-card.reject_failed");
    }
  };
  const send = async () => {
    if (!sender.canSend || tone.converting) return;
    const selectedSender = sender.effectiveSelected;
    let clientId: string | undefined;
    if (selectedSender) {
      if (attemptRef.current?.cardId === item.id && attemptRef.current.draft === draft) {
        clientId = attemptRef.current.clientId;
      } else {
        clientId = uuid();
        attemptRef.current = { cardId: item.id, draft, clientId };
      }
    }
    try {
      if (await sendMessage(item, draft, selectedSender, clientId)) {
        attemptRef.current = null;
        unsentReplies.delete(item.id);
        toast(t("assistant-task-actions.sent_done"), "ok");
      }
    } catch (e) {
      if (text !== null) unsentReplies.set(item.id, text);
      if (e instanceof ApiError) {
        if (e.body?.delivered === "none") attemptRef.current = null;
        const code = typeof e.body?.code === "string" ? e.body.code : undefined;
        if (itemId && isSenderInvalidationCode(code)) {
          invalidateInboxSenders(itemId, manager);
        }
      }
      failed(e, "assistant-task-actions.send_failed");
    }
  };
  const status = now?.status;
  const hub = todoTaskStatus(todo);
  const offered = item.body?.card;
  // Asking about the draft (as about a decision) quotes the message whole, the draft as edited here and its task; the
  // draft keeps waiting. A card from a hub before `original` has only the message's beginning, and the quote says so; one
  // whose message nobody can tell any more quotes none.
  const original = field(item, "original");
  const theySaid = field(item, "text");
  const question = {
    task: { id: field(item, "todo_id") ?? "", title: todo?.title ?? field(item, "chat") ?? "", manager: todo?.manager ?? manager },
    text: () => [
      ...(original || theySaid ? [
        t(original ? "assistant-draft-card.ask_said" : "assistant-draft-card.ask_said_start", { from: [field(item, "sender"), field(item, "chat")].filter(Boolean).join(" · ") }),
        original || theySaid,
        "",
      ] : []),
      t("assistant-draft-card.ask_draft"),
      draft,
      "",
      t("assistant-draft-card.ask_context"),
    ].join("\n"),
    disabled: busy,
    onOpenChat,
  };
  const direction = directionAskTarget(offered);
  const askInMain = useAskInChat(question);
  const askInDirection = useAskInChat(question, direction);
  const aside: MenuItem[] = [
    ...(cardOffer(offered, "later", true).offered ? [{ key: "later", label: t("assistant-task-actions.later"), detail: t("assistant-task-actions.later_detail"), onSelect: () => later(item.id) }] : []),
    ...(cardOffer(offered, "dismiss", true).offered ? [{ key: "dismiss", label: t("assistant-task-actions.dismiss_draft"), detail: t("assistant-task-actions.dismiss_draft_detail"), onSelect: () => void dismiss() }] : []),
  ];
  // a hub before these offers none of them, so there is nothing to fall back to
  const another: MenuItem[] = [
    ...(cardOffer(offered, "reject", false).offered ? [{ key: "reject", label: t("assistant-draft-card.reject"), detail: t("assistant-draft-card.reject_detail"), onSelect: () => setReason(reason ?? "") }] : []),
    ...(cardOffer(offered, "ask_in_main", false).offered ? [{ key: "ask-main", label: t("assistant-draft-card.ask"), detail: t("assistant-draft-card.ask_detail"), disabled: askInMain.busy, onSelect: askInMain.run }] : []),
    ...(direction ? [{ key: "ask-direction", label: t("assistant-draft-card.ask_direction"), detail: t("assistant-draft-card.ask_direction_detail"), disabled: askInDirection.busy, onSelect: askInDirection.run }] : []),
  ];
  // in two groups once there are both, as on a decision
  const heading = (key: string, label: string, divider: boolean): MenuItem => ({ key: `heading:${key}`, label, heading: true, divider, onSelect: () => {} });
  const grouped: MenuItem[] = [heading("aside", t("assistant-decisionrow.menu_aside"), false), ...aside, heading("another", t("assistant-decisionrow.menu_another"), true), ...another];
  return (
    <div className="flex flex-col gap-2.5 rounded-card bg-surface p-4 shadow-card" data-testid="message-card">
      {/* the shell every waiting card has (card audit P1): what it waits on you for, then who it is from on a line of its
          own, the one question, and the message and the reply in neutral blocks; colour only once it is sent */}
      <div className="flex flex-col gap-1.5">
        <CardHead
          word={sent ? t("assistant-task-actions.replied_as_you") : withdrawn ? t("chat-delegate.withdrawn_title") : rejected ? t("assistant-draft-card.rejected_title") : dismissed ? t("assistant-task-actions.dismiss_draft") : filed ? t("assistant-task-actions.filed_title") : t("assistant-task-actions.draft_waiting")}
          name={[field(item, "sender"), field(item, "chat")].filter(Boolean).join(" · ")}
          nameLine
          settled={resolved}
          right={sent ? <When at={sent.at} className="text-ink-3" /> : <Icon name={field(item, "source") === "mail" ? "mail" : "chat"} size={13} className="text-ink-3" />}
        />
        {!resolved && <CardQuestion>{t("assistant-task-actions.draft_question")}</CardQuestion>}
      </div>
      {theySaid && (
        <CardBlock label={t("assistant-task-actions.draft_they_said")}>
          <div className="text-meta whitespace-pre-line [overflow-wrap:anywhere]">{theySaid}</div>
        </CardBlock>
      )}
      {todo && status && (
        <button type="button" onClick={() => openTask(todo.id)} className="flex items-center gap-2 rounded-control bg-field px-3 py-2 text-left text-tree-row hover:bg-hover">
          <TaskMark status={status} />
          <span className="font-semibold">{todo.title}</span>
          <span className="min-w-0 flex-1 truncate text-ink-2">{progressOf(now?.lead)?.text || (hub ? [taskStatusLabel(hub), todoStatusCue(todo, status, now?.wait)].filter(Boolean).join(" · ") : statusWord(status, now?.wait))}</span>
          <Icon name="chevronRight" size={13} className="text-ink-3" />
        </button>
      )}
      {/* handled elsewhere: no longer a draft waiting on you, so not drawn like one (#5095) */}
      <CardBlock tone={sent ? "sent" : resolved ? "settled" : "neutral"} labelId={headingId}
        label={<><Icon name={sent ? "check" : resolved ? "archive" : "pencil"} size={12} />{resolved ? t("assistant-task-actions.draft_reply_label") : t("assistant-task-actions.draft_from_progress")}</>}>
        {!resolved ? (
          <ReplyDraftEditor
            value={draft}
            onChange={(e) => setText(e.target.value)}
            aria-labelledby={headingId}
            editHint={t("assistant-task-actions.draft_editable")}
            className="text-card-title"
          />
        ) : displayed && (
          <div className="whitespace-pre-line text-card-title">{displayed}</div>
        )}
      </CardBlock>
      {blank && <div className="text-label text-red">{t("assistant-task-actions.draft_blank", { blank })}</div>}
      {!resolved && eligibleSenders && <OutboundSenderPicker selection={sender} tone={tone} className="mt-0" />}
      {filed && !dismissed && <div className="text-label text-ink-2">{t("assistant-task-actions.filed_not_sent")}</div>}
      {dismissed && <div className="text-label text-ink-2 whitespace-pre-line [overflow-wrap:anywhere]">{withdrawn ? t("chat-delegate.reason", { reason: withdrawn }) : rejected ? t("assistant-draft-card.rejected_reason", { reason: rejected }) : t("assistant-task-actions.dismissed_not_sent")}</div>}
      {!resolved && reason !== null && (
        <div ref={showWhole} className="flex flex-col gap-2" data-testid="message-draft-reject">
          <label className="flex flex-col gap-1.5 text-label text-ink-2">
            {t("assistant-draft-card.reject_label")}
            <textarea autoFocus rows={3} value={reason} onChange={(e) => setReason(e.target.value)} placeholder={t("assistant-draft-card.reject_placeholder")} disabled={busy}
              className="w-full resize-y rounded-control border border-line bg-surface px-3 py-2 text-card-title text-ink outline-none placeholder:text-ink-3 focus:border-accent" />
          </label>
          <div className="flex items-center justify-end gap-2">
            <Button tone="quiet" disabled={busy} onClick={cancel} className="min-h-11">{t("common.cancel")}</Button>
            <Button tone="accent" busy={busy} disabled={!reason.trim()} onClick={confirm} className="min-h-11 max-sm:flex-1" testId="message-draft-reject-send">{t("assistant-draft-card.reject_submit")}</Button>
          </div>
        </div>
      )}
      {!resolved && (
        // Send is the card's one answer, the width of the card on a phone and at its right on a wider screen (card audit
        // P1); everything else is in ⋯, grouped as on a decision (#23314), where the hub offers it (`body.card`, #24222)
        <div className={reason === null ? "flex items-center gap-2" : "hidden"}>
          <Button tone="accent" busy={busy} disabled={!!blank || !draft.trim() || !sender.canSend || tone.converting} onClick={send} className="min-h-11 max-sm:flex-1 sm:ml-auto" testId="message-draft-send">
            {t("assistant-task-actions.send")}
          </Button>
          {aside.length > 0 && <IconButton icon="more" label={t("assistant-task-actions.more_actions")} onClick={menu.open} active={Boolean(menu.anchor)} disabled={busy} size={44} />}
          {aside.length > 0 && menu.anchor && <Menu anchor={menu.anchor} onClose={menu.close} side="top" align="right" width={264} items={another.length ? grouped : aside} />}
        </div>
      )}
    </div>
  );
}
