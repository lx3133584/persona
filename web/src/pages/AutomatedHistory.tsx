// Secondary page for scheduled-task and inbox-handling conversations (`/history/automated`).
// Standalone page under `web/src/pages/`: imports only public `lib/`, `ui/`, and `i18n` surfaces.
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { t } from "../i18n";
import { api, credentialOwner, enc, errorText, subscribeCredentialOwner } from "../lib/api";
import { ASSISTANT_SEARCH_FEATURE, markParts, mergeSearch, useAssistantSearch, type AssistantSearchHit } from "../lib/assistant-search";
import { backgroundSupervisorTitle, isBackgroundSupervisor } from "../lib/background-supervisor";
import { availableConversation, conversationDeletionRevision, conversationDeletionScope } from "../lib/conversation-deleted";
import { assistantBucketContext, conversationListBucket, isAside, isHiddenConversation, type HiddenConversationBucket } from "../lib/conversation-origins";
import { conversationPage } from "../lib/conversation-page";
import { conversationTitle, filterConversations, groupByDay, mergeConversations, splitTitle, type Conversation } from "../lib/conversations";
import { activityOf, ago, copyableSessionId } from "../lib/format";
import { defaultKnown, messageManager, sameManager, shownManager, useShownManager } from "../lib/manager-choice";
import { executionMachineId, isSwitchedMachine, machineWithHub } from "../lib/mesh";
import { plainMarkdown } from "../lib/plain-markdown";
import { isResumed } from "../lib/reconnect";
import { href, navigate, onLinkClick } from "../lib/router";
import { onHubEvent, refreshAssistant, useStore } from "../lib/store";
import { useTaskChatFallback } from "../lib/task-chat-origins";
import type { AssistantInfo, Session } from "../lib/types";
import { PHONE, useMedia } from "../lib/viewport";
import { Button, copyText, cx, IconButton, Loading, Menu, toast, useMenu, useNow, type MenuItem } from "../ui/atoms";
import { OriginMark } from "../ui/ChannelMark";
import { Icon } from "../ui/icons";
import { StatusMark } from "../ui/StatusMark";

const NONE: Session[] = [];

export type AutomatedBucketTab = "all" | HiddenConversationBucket;
export type ScheduledScope = "active" | "archived";

function TabChip({ on, onClick, count, children }: { on: boolean; onClick: () => void; count?: number; children: React.ReactNode }) {
  return (
    <button
      type="button"
      aria-pressed={on}
      onClick={onClick}
      className={cx(
        "inline-flex h-7 min-w-0 max-w-full items-center gap-1.5 overflow-hidden text-ellipsis whitespace-nowrap rounded-control px-2.5 text-label transition-colors duration-150",
        on ? "bg-ink font-medium text-surface" : "bg-surface text-ink-2 shadow-btn hover:bg-hover hover:text-ink",
      )}
    >
      <span className="truncate">{children}</span>
      {count !== undefined && <span className="tabular-nums opacity-65">{count}</span>}
    </button>
  );
}

function AutomatedRow({
  s,
  bucket,
  now,
  said,
  fit,
  builtIn,
  onArchive,
}: {
  s: Conversation;
  bucket: HiddenConversationBucket;
  now: number;
  said?: AssistantSearchHit;
  fit: "phone" | "wide";
  builtIn: boolean;
  onArchive: (s: Conversation, on: boolean) => Promise<void>;
}) {
  const menu = useMenu();
  const assistantMachine = useStore((st) => st.assistant?.machine_id);
  const machines = useStore((st) => st.machines);
  const st = activityOf(s);
  const rawTitle = builtIn ? backgroundSupervisorTitle(s) : conversationTitle(s, false);
  const split = splitTitle(rawTitle);
  const to = conversationPage(s.session_id, s.machine_id, s.manager, said?.item_id);
  const computer = isSwitchedMachine(s, assistantMachine) ? machineWithHub(executionMachineId(s), machines) : undefined;
  const originKind = bucket === "inbox" ? "inbox" : "task";

  const copyId = () => {
    void copyText(copyableSessionId(s)).then(
      () => toast(t("assistant-history.copy_session_id"), "ok"),
      (e) => toast(errorText(e), "error"),
    );
  };

  const items: MenuItem[] = [
    ...(!builtIn && bucket === "scheduled"
      ? [{
          key: "archive",
          label: s.archived ? t("assistant-history.unarchive") : t("assistant-history.archive"),
          icon: "archive" as const,
          onSelect: () => void onArchive(s, !s.archived),
        }]
      : []),
    { key: "copy-id", label: t("assistant-history.copy_session_id"), icon: "copy" as const, onSelect: copyId },
  ];

  return (
    <div className="group flex items-center gap-2 px-3 py-2.5 transition-colors hover:bg-hover">
      <a
        href={href(to)}
        onClick={(e) => onLinkClick(e, to)}
        title={rawTitle}
        className="flex min-w-0 flex-1 items-start gap-2.5 outline-none"
      >
        <span className="mt-1 shrink-0">
          <StatusMark state={st} size="sm" />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-1.5">
            <OriginMark origin={originKind} size={12} className="shrink-0 text-ink-3" />
            <span className="min-w-0 truncate text-meta font-medium text-ink">
              {split ? (
                <>
                  <span className="text-ink-3">{split.head}</span>
                  <span>{split.topic}</span>
                </>
              ) : (
                rawTitle
              )}
            </span>
            {builtIn && (
              <span data-testid="built-in" className="inline-flex h-5 shrink-0 items-center whitespace-nowrap rounded-full bg-field px-2 text-label font-medium text-ink-2">
                {t("assistant-history.built_in")}
              </span>
            )}
            {bucket === "scheduled" && s.archived && (
              <span className="inline-flex h-5 shrink-0 items-center whitespace-nowrap rounded-full bg-field px-2 text-label font-medium text-ink-3">
                {t("assistant-history.archived_chip")}
              </span>
            )}
            {computer && (
              <span className="shrink-0 truncate text-label text-ink-3">{computer}</span>
            )}
          </div>
          {said ? (
            <span data-said="" className="mt-0.5 block truncate text-label text-ink-3">
              {markParts(said.snippet, said.ranges, fit).map(([part, hit], i) =>
                hit ? <mark key={i} className="rounded bg-accent-soft px-0.5 text-ink">{part}</mark> : <span key={i}>{part}</span>,
              )}
            </span>
          ) : s.last_text ? (
            <span className="mt-0.5 block truncate text-label text-ink-3">{plainMarkdown(s.last_text)}</span>
          ) : null}
        </div>
        {s.updated_at && (
          <span className="mt-0.5 shrink-0 whitespace-nowrap text-label tabular-nums text-ink-3">
            {ago(s.updated_at, now)}
          </span>
        )}
      </a>
      <IconButton icon="more" label={t("assistant-history.more")} size={26} iconSize={13} onClick={menu.open} active={!!menu.anchor} />
      {menu.anchor && <Menu anchor={menu.anchor} onClose={menu.close} align="right" items={items} />}
    </div>
  );
}

export function AutomatedHistory({ bucket, onToggleSidebar }: { bucket?: HiddenConversationBucket; onToggleSidebar: () => void }) {
  const deletionRevision = useStore(conversationDeletionRevision);
  const manager = useShownManager();
  const owner = useSyncExternalStore(subscribeCredentialOwner, credentialOwner, credentialOwner);
  const epoch = useStore(conversationDeletionScope);
  const account = JSON.stringify([owner, epoch]);
  const priorAccount = useRef(account);
  const reads = useRef(0);
  const tab: AutomatedBucketTab = bucket ?? "all";
  const assistant = useStore((s) => s.assistant);
  const mid = assistant?.machine_id;
  const live = useStore((s) => (mid ? s.sessions[mid] ?? NONE : NONE));
  const [fetched, setFetched] = useState<Conversation[] | null>(null);
  const [error, setError] = useState("");
  const [query, setQuery] = useState("");
  const [scheduledScope, setScheduledScope] = useState<ScheduledScope>("active");
  const [marked, setMarked] = useState<Record<string, boolean>>({});
  const [retrying, setRetrying] = useState(false);
  const nowMs = useNow(60_000);
  const fit = useMedia(PHONE) ? "phone" : "wide";

  useEffect(() => {
    setMarked((m) => {
      const settled = Object.keys(m).filter((id) => {
        const s = live.find((x) => x.session_id === id);
        return !s || (s.archived === true) === m[id];
      });
      if (!settled.length) return m;
      const rest = { ...m };
      settled.forEach((id) => delete rest[id]);
      return rest;
    });
  }, [live]);

  const load = useCallback(async () => {
    const read = ++reads.current;
    try {
      const a = await api<AssistantInfo & { conversations: Conversation[] }>("/assistant?archived=1");
      if (read !== reads.current || manager !== shownManager() || owner !== credentialOwner() || epoch !== conversationDeletionScope()) return false;
      setFetched(a.conversations ?? []);
      setError("");
      return true;
    } catch (e) {
      if (read !== reads.current || manager !== shownManager() || owner !== credentialOwner() || epoch !== conversationDeletionScope()) return false;
      setError(errorText(e));
      return false;
    }
  }, [manager, owner, epoch]);

  useLayoutEffect(() => {
    reads.current++;
    if (priorAccount.current !== account) {
      priorAccount.current = account;
      setQuery("");
    }
    setFetched(null);
    setError("");
    setMarked({});
    setScheduledScope("active");
  }, [manager, account]);

  useEffect(() => {
    void load();
  }, [load]);

  const failed = error !== "";
  useEffect(() => {
    const offHello = onHubEvent("hello", (msg) => (failed || !isResumed(msg)) && void load());
    const offDirs = onHubEvent("directions", () => document.visibilityState === "visible" && void load());
    const offTopics = onHubEvent("conversation_topics", (msg) => {
      if (document.visibilityState !== "visible") return;
      if (!defaultKnown() || sameManager(messageManager(msg), manager)) void load();
    });
    const onVis = () => { if (document.visibilityState === "visible") void load(); };
    document.addEventListener("visibilitychange", onVis);
    return () => { offHello(); offDirs(); offTopics(); document.removeEventListener("visibilitychange", onVis); };
  }, [load, failed, manager]);

  const after = async () => {
    await Promise.allSettled([refreshAssistant(), load()]);
  };

  const retry = () => {
    setRetrying(true);
    void load().finally(() => setRetrying(false));
  };

  const archive = async (s: Conversation, on: boolean) => {
    setFetched((list) => (list ?? []).map((x) => (x.session_id === s.session_id ? { ...x, archived: on } : x)));
    setMarked((m) => ({ ...m, [s.session_id]: on }));
    try {
      await api(`/assistant/conversations/${enc(s.session_id)}/${on ? "archive" : "unarchive"}`, { method: "POST", json: {} });
      toast(on ? t("assistant-history.archived_toast", { title: conversationTitle(s) }) : t("assistant-history.unarchived_toast", { title: conversationTitle(s) }), "ok");
    } catch (e) {
      toast(errorText(e), "error");
      setFetched((list) => list?.map((x) => (x.session_id === s.session_id ? { ...x, archived: s.archived } : x)) ?? list);
      setMarked(({ [s.session_id]: _, ...rest }) => rest);
    }
    await after();
  };

  const rawAll = useMemo(
    () =>
      mergeConversations(fetched ?? [], assistant?.conversations ?? [], live, manager)
        .filter((s) => availableConversation(s) && !isAside(s))
        .map((s) => {
          const archived = marked[s.session_id];
          return archived !== undefined ? { ...s, archived } : s;
        }),
    [fetched, assistant?.conversations, live, manager, marked, deletionRevision],
  );
  const background = assistant?.background_supervisor;
  const taskChats = useTaskChatFallback(rawAll, assistant?.main, background);
  const bucketCtx = useMemo(() => assistantBucketContext(assistant, taskChats), [assistant, taskChats]);

  const automated = useMemo(
    () => rawAll.filter((s) => isHiddenConversation(s, bucketCtx)),
    [rawAll, bucketCtx],
  );

  const scheduledAll = useMemo(
    () => automated.filter((s) => conversationListBucket(s, bucketCtx) === "scheduled"),
    [automated, bucketCtx],
  );
  const scheduledActive = useMemo(() => scheduledAll.filter((s) => !s.archived), [scheduledAll]);
  const scheduledArchived = useMemo(() => scheduledAll.filter((s) => s.archived), [scheduledAll]);
  const inboxAll = useMemo(
    () => automated.filter((s) => conversationListBucket(s, bucketCtx) === "inbox"),
    [automated, bucketCtx],
  );

  const searching = query.trim() !== "";
  const searchOn = useStore((s) => s.features.includes(ASSISTANT_SEARCH_FEATURE));
  const said = useAssistantSearch(query, searchOn, undefined, true);

  const inTab = useMemo(() => {
    if (tab === "scheduled") {
      if (searching) return scheduledAll;
      return scheduledScope === "archived" ? scheduledArchived : scheduledActive;
    }
    if (tab === "inbox") return inboxAll;
    // In All, inbox rows always appear despite their legacy archived projection; scheduled rows follow the active/archived scope.
    if (searching) return automated;
    return scheduledScope === "archived" ? [...scheduledArchived, ...inboxAll] : [...scheduledActive, ...inboxAll];
  }, [tab, searching, scheduledScope, scheduledAll, scheduledActive, scheduledArchived, inboxAll, automated]);

  const { hits, saidBy } = useMemo(() => {
    const merged = mergeSearch(
      filterConversations(inTab, query, assistant?.main),
      searching ? said.answer : undefined,
      automated,
      (r): Conversation => ({
        machine_id: r.machine_id,
        session_id: r.session_id,
        title: r.title,
        cwd: "",
        status: "idle",
        assistant: true,
        archived: r.archived,
        updated_at: r.updated_at,
        origin: r.origin,
        list_bucket: r.list_bucket,
      }),
    ).filter(({ chat }) => {
      if (!availableConversation(chat)) return false;
      const b = conversationListBucket(chat, bucketCtx);
      if (b === "standard") return false;
      if (tab === "scheduled" && b !== "scheduled") return false;
      if (tab === "inbox" && b !== "inbox") return false;
      return true;
    });
    const byId = new Map<string, AssistantSearchHit>();
    for (const r of said.answer?.results ?? []) {
      if (r.hits[0] && !r.title_match) byId.set(r.session_id, r.hits[0]);
    }
    return { hits: merged.map((m) => m.chat), saidBy: byId };
  }, [inTab, query, assistant?.main, searching, said.answer, automated, bucketCtx, tab]);

  const days = useMemo(() => groupByDay(hits, new Date(nowMs)), [hits, nowMs]);
  const loading = fetched === null && !error;
  const allTabCount = scheduledActive.length + inboxAll.length;
  const selectTab = (next: AutomatedBucketTab) => navigate({ name: "history-automated", bucket: next === "all" ? undefined : next }, true);

  return (
    <div className="flex h-full flex-col">
      <header className="flex h-14 shrink-0 items-center gap-2 border-b border-line px-3 sm:px-4">
        <IconButton icon="sidebar" label={t("assistant-history.sidebar")} onClick={onToggleSidebar} className="lg:hidden" />
        <IconButton icon="arrow-left" label={t("sidebar.all_chats")} onClick={() => navigate({ name: "history" })} />
        <div className="flex min-w-0 flex-1 items-center gap-2">
          <h1 className="min-w-0 truncate text-sm font-semibold text-ink">{t("assistant-history.automated_title")}</h1>
          <span className="inline-flex h-5 min-w-5 shrink-0 items-center justify-center rounded-full bg-field px-1.5 text-label font-medium tabular-nums text-ink-2">
            {automated.length}
          </span>
        </div>
        <IconButton icon="retry" label={t("assistant-history.refresh")} onClick={() => void after()} />
      </header>

      <div className="min-h-0 flex-1 overflow-y-auto">
        <div className="mx-auto max-w-[760px] px-4 py-5 sm:px-8 sm:py-6">
          <p className="mb-4 text-label text-ink-3">{t("assistant-history.automated_description")}</p>

          <label className="mb-4 flex h-9 items-center gap-2 rounded-control bg-surface px-3 shadow-btn ring-1 ring-transparent focus-within:ring-accent">
            <Icon name="search" size={13} stroke={2} className="text-ink-3" />
            <input
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              onKeyDown={(e) => e.key === "Escape" && setQuery("")}
              placeholder={t("assistant-history.automated_search_placeholder")}
              aria-label={t("assistant-history.automated_search_placeholder")}
              className="min-w-0 flex-1 bg-transparent text-meta text-ink outline-none placeholder:text-ink-3"
            />
            {query && <IconButton icon="x" label={t("assistant-history.clear_search")} size={22} iconSize={12} onClick={() => setQuery("")} />}
          </label>

          <div className="mb-5 flex flex-wrap items-center justify-between gap-2">
            <div role="group" aria-label={t("assistant-history.automated_bucket_tabs")} className="flex flex-wrap gap-1.5">
              <TabChip on={tab === "all"} onClick={() => selectTab("all")} count={allTabCount}>
                {t("assistant-conversations.origin_all")}
              </TabChip>
              <TabChip on={tab === "scheduled"} onClick={() => selectTab("scheduled")} count={scheduledAll.length}>
                {t("assistant-conversations.origin_task")}
              </TabChip>
              <TabChip on={tab === "inbox"} onClick={() => selectTab("inbox")} count={inboxAll.length}>
                {t("assistant-conversations.origin_inbox")}
              </TabChip>
            </div>

            {tab === "scheduled" && !searching && (
              <div role="group" aria-label={t("assistant-history.scheduled_scope_label")} className="flex flex-wrap gap-1.5">
                <TabChip on={scheduledScope === "active"} onClick={() => setScheduledScope("active")} count={scheduledActive.length}>
                  {t("assistant-history.scheduled_active")}
                </TabChip>
                <TabChip on={scheduledScope === "archived"} onClick={() => setScheduledScope("archived")} count={scheduledArchived.length}>
                  {t("assistant-history.scheduled_archived")}
                </TabChip>
              </div>
            )}
          </div>

          {loading && (
            <div className="flex justify-center py-16">
              <Loading />
            </div>
          )}

          {error && fetched === null && automated.length === 0 && (
            <div className="flex flex-col items-center gap-3 py-16 text-center">
              <Icon name="info" size={24} className="text-ink-3" />
              <p className="text-meta font-medium text-ink">{t("assistant-history.load_failed")}</p>
              <p className="text-label text-ink-3">{error}</p>
              <Button icon="retry" busy={retrying} onClick={retry}>{t("assistant-history-load.retry")}</Button>
            </div>
          )}

          {searching && said.answer?.partial && (
            <p className="-mt-2 mb-4 px-1 text-label text-ink-3" role="status">{t("assistant-history.search_partial")}</p>
          )}

          {!loading && searching && hits.length === 0 && (
            <div className="flex flex-col items-center gap-2 py-16 text-center">
              <Icon name="search" size={22} className="text-ink-3" />
              <p className="text-meta font-medium text-ink">{t("assistant-history.no_results", { query: query.trim() })}</p>
            </div>
          )}

          {!loading && !error && !searching && hits.length === 0 && (
            <div className="flex flex-col items-center gap-2 py-16 text-center">
              <Icon name={tab === "inbox" ? "inbox" : "clock"} size={22} className="text-ink-3" />
              <p className="text-meta font-medium text-ink">
                {tab === "scheduled" && scheduledScope === "archived"
                  ? t("assistant-history.archived_empty_title")
                  : t("assistant-history.automated_empty_title")}
              </p>
              <p className="max-w-sm text-label text-ink-3">{t("assistant-history.automated_empty_body")}</p>
            </div>
          )}

          {days.map((d) => (
            <section key={d.title} className="mb-5">
              <h2 className="mb-1.5 px-1 text-label font-medium text-ink-3">{d.title}</h2>
              <div className="divide-y divide-line overflow-hidden rounded-card bg-surface shadow-card">
                {d.items.map((s) => {
                  const b = conversationListBucket(s, bucketCtx);
                  const hiddenBucket: HiddenConversationBucket = b === "inbox" ? "inbox" : "scheduled";
                  return (
                    <AutomatedRow
                      key={s.session_id}
                      s={s}
                      bucket={hiddenBucket}
                      now={nowMs}
                      said={searching ? saidBy.get(s.session_id) : undefined}
                      fit={fit}
                      builtIn={isBackgroundSupervisor(assistant, s.session_id)}
                      onArchive={archive}
                    />
                  );
                })}
              </div>
            </section>
          ))}
        </div>
      </div>
    </div>
  );
}
