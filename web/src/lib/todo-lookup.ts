// A row the caught-up to-do list lacks, for hand-off cards (HandoffGroup.tsx) and conversation trays (Tasks.tsx).
// The bounded list keeps every open to-do and the newest closed ones, or a tray push can name a task before the list
// read brings it in. One read by id (`GET /api/v1/todos/{id}`) settles it: the row joins the cache, or a 404 marks it
// gone (State.todoGone). A failed read is tracked per (login, manager, id) with exponential backoff for automatic tray
// recovery so repeated tray pushes never storm the hub, while an explicit Retry bypasses cooldown. Loaded off the first
// screen.
import { api, ApiError, credentialOwner, enc } from "./api";
import { confirmedDefaultManager, defaultManager, managerHeaderFor, noteConversation, noteItemManager, otherManager, ownerHeaders, sameManager } from "./manager-choice";
import {
  cachedAssistantForManager,
  getState,
  isTodoGone,
  notifyManagerAssistants,
  onManagerAssistantReset,
  putManagerAssistant,
  refreshSessions,
  refreshTodos,
  todoGoneScopeKey,
  todoItemMutationVersion,
  todoListReadVersion,
  updateTodoCache,
  upsertDetailRecoveredTodo,
  type State,
} from "./store";
import { normalizeTodo } from "./todo-normalize";
import { onTodoReadsChanged } from "./todo-read-changes";
import type { AssistantInfo } from "./types";

const isDefaultScopedManager = (manager?: string) => !manager || sameManager(manager, defaultManager());

export function todoFirstSeenAt(stateArg: Pick<State, "todoFirstSeen">, id: string, manager?: string): number | undefined {
  return stateArg.todoFirstSeen[todoGoneScopeKey(id, manager)] ?? (isDefaultScopedManager(manager) ? stateArg.todoFirstSeen[id] : undefined);
}

export function todoRefetchDoneAt(stateArg: Pick<State, "todoRefetchDone">, id: string, manager?: string): number | undefined {
  return stateArg.todoRefetchDone[todoGoneScopeKey(id, manager)] ?? (isDefaultScopedManager(manager) ? stateArg.todoRefetchDone[id] : undefined);
}

function markTodoGone(id: string, resolvedManager: string, includeUnscoped: boolean): void {
  const s = getState();
  const scopeKey = todoGoneScopeKey(id, resolvedManager);
  const needScope = !s.todoGoneByScope[scopeKey];
  const needGlobal = includeUnscoped && !s.todoGone[id];
  if (needScope || needGlobal) {
    updateTodoCache(() => ({
      ...(needScope ? { todoGoneByScope: { ...getState().todoGoneByScope, [scopeKey]: true } } : {}),
      ...(needGlobal ? { todoGone: { ...getState().todoGone, [id]: true } } : {}),
    }));
  }
}

function clearTodoGone(ids: readonly string[], resolvedManagerForId: (id: string) => string, includeUnscoped: (resolved: string) => boolean): void {
  const s = getState();
  let nextScoped: Record<string, true> | undefined;
  let nextGlobal: Record<string, true> | undefined;
  for (const id of ids) {
    const resolved = resolvedManagerForId(id);
    const scopeKey = todoGoneScopeKey(id, resolved);
    if (s.todoGoneByScope[scopeKey]) {
      nextScoped ??= { ...s.todoGoneByScope };
      delete nextScoped[scopeKey];
    }
    if (includeUnscoped(resolved) && s.todoGone[id]) {
      nextGlobal ??= { ...s.todoGone };
      delete nextGlobal[id];
    }
  }
  if (nextScoped || nextGlobal) {
    updateTodoCache(() => ({
      ...(nextScoped ? { todoGoneByScope: nextScoped } : {}),
      ...(nextGlobal ? { todoGone: nextGlobal } : {}),
    }));
  }
}

export type TodoLookupStatus = "idle" | "loading" | "failed" | "gone";

const MAX_CONCURRENT_LOOKUPS = 4;
const AUTO_RETRY_BASE_MS = 15_000;
const AUTO_RETRY_MAX_MS = 60_000;
/** How long a scope stays in legacy list fallback after a 405/missing-route before automatic re-probing.
 *  Manual Retry (`force: true`) always sends a single-item re-probe immediately. */
export const ROUTE_REFUSED_PROBE_MS = 5 * 60_000;

interface LookupTarget {
  owner: string;
  resolvedManager: string;
  id: string;
}

interface QueueEntry extends LookupTarget {
  key: string;
  scope: string;
  /** Caller-specified manager scope (undefined for unscoped legacy callers like HandoffGroup). */
  explicitManager?: string;
  itemMutationAtEnqueue: number;
  staleRetries?: number;
}

interface FailureRecord extends LookupTarget {
  attempts: number;
  retryAfter: number;
}

const inFlight = new Map<string, string>();
const queued = new Map<string, QueueEntry>();
const failed = new Map<string, FailureRecord>();
const gone = new Map<string, LookupTarget>();
const unsupportedScopes = new Map<string, number>();
const probingScopes = new Set<string>();
const fallbackInFlight = new Set<string>();
const fallbackPendingIds = new Map<string, Set<string>>();
const manualListReloads = new Map<string, Promise<void>>();
const listeners = new Set<() => void>();
let lookupEpoch = 0;

function notify() {
  listeners.forEach((listener) => listener());
}

function resolvedManagerFor(id: string, manager?: string): string {
  return manager || managerHeaderFor(`/todos/${enc(id)}`) || defaultManager();
}

function scopeKey(owner: string, resolvedManager: string): string {
  return `${owner}\u0000${resolvedManager}`;
}

function lookupKey(owner: string, resolvedManager: string, id: string): string {
  return `${owner}\u0000${resolvedManager}\u0000${id}`;
}

function recordFailure(key: string, target: LookupTarget) {
  const prev = failed.get(key);
  const attempts = (prev?.attempts ?? 0) + 1;
  const cooldown = Math.min(AUTO_RETRY_BASE_MS * (2 ** (attempts - 1)), AUTO_RETRY_MAX_MS);
  failed.set(key, { ...target, attempts, retryAfter: Date.now() + cooldown });
}

function isLegacyMissingTodoRoute(reason: unknown): boolean {
  if (!(reason instanceof ApiError)) return false;
  if (reason.status === 405) return true;
  return reason.status === 404 && reason.code !== "todo_not_found" && reason.code !== "no_manager";
}

function hasTodoLocally(id: string, manager?: string): boolean {
  const scope = resolvedManagerFor(id, manager);
  return getState().todos.some((todo) => todo.id === id && sameManager(todo.manager, scope));
}

function scopeHasInFlight(scope: string): boolean {
  for (const s of inFlight.values()) if (s === scope) return true;
  return false;
}

export function resetTodoLookups() {
  lookupEpoch++;
  inFlight.clear();
  queued.clear();
  failed.clear();
  gone.clear();
  unsupportedScopes.clear();
  probingScopes.clear();
  fallbackInFlight.clear();
  fallbackPendingIds.clear();
  manualListReloads.clear();
  notify();
}

/** Whether an explicit user Retry list reload is currently in flight for `conversation` (used when no specific
 *  missing task IDs are available, e.g. non-drawable Agent rows). */
export function isRunningListReloading(conversation: string): boolean {
  return manualListReloads.has(`${credentialOwner()}\u0000${conversation}`);
}

/** Triggers a coalesced manual reload of todos, sessions, and (when cross-assistant) manager profile for `conversation`. */
export function retryRunningTodosList(conversation: string, crossManager?: string): Promise<void> {
  const owner = credentialOwner();
  const key = `${owner}\u0000${conversation}`;
  const existing = manualListReloads.get(key);
  if (existing) return existing;
  const epoch = lookupEpoch;
  const tasks: Promise<unknown>[] = [
    refreshTodos({ coalesce: true }),
    refreshSessions({ coalesce: true }),
  ];
  if (crossManager) tasks.push(ensureManagerAssistant(crossManager, { force: true }));
  const promise = Promise.allSettled(tasks).then(() => undefined).finally(() => {
    if (epoch === lookupEpoch && manualListReloads.get(key) === promise) {
      manualListReloads.delete(key);
      notify();
    }
  });
  manualListReloads.set(key, promise);
  notify();
  return promise;
}

onTodoReadsChanged((change) => {
  if (change === "reset") {
    resetTodoLookups();
    return;
  }
  const owner = credentialOwner();
  const confirmed = change && typeof change === "object" ? change : undefined;
  const isConfirmed = (id: string, manager?: string) =>
    hasTodoLocally(id, manager)
    || (confirmed !== undefined && confirmed.id === id && (!manager || sameManager(confirmed.manager, manager)));
  let pruned = false;
  for (const [key, entry] of [...queued.entries()]) {
    if (entry.owner === owner && isConfirmed(entry.id, entry.resolvedManager)) {
      queued.delete(key);
      failed.delete(key);
      gone.delete(key);
      pruned = true;
    }
  }
  for (const [key, target] of [...failed.entries()]) {
    if (target.owner === owner && isConfirmed(target.id, target.resolvedManager)) {
      failed.delete(key);
      pruned = true;
    }
  }
  for (const [key, target] of [...gone.entries()]) {
    if (target.owner === owner && isConfirmed(target.id, target.resolvedManager)) {
      gone.delete(key);
      pruned = true;
    }
  }
  if (pruned) notify();
});

export function subscribeTodoLookups(listener: () => void): () => void {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

export function getTodoLookupStatus(ids: readonly string[], manager?: string): TodoLookupStatus {
  if (!ids.length) return "idle";
  const owner = credentialOwner();
  let hasLoading = false;
  let hasFailed = false;
  let goneCount = 0;
  let checked = 0;
  for (const id of ids) {
    if (!id) continue;
    if (hasTodoLocally(id, manager)) continue;
    checked++;
    const resolved = resolvedManagerFor(id, manager);
    const scope = scopeKey(owner, resolved);
    const pendingForScope = fallbackInFlight.has(scope) ? fallbackPendingIds.get(scope) : undefined;
    const key = lookupKey(owner, resolved, id);
    if (inFlight.has(key) || queued.has(key) || pendingForScope?.has(id)) {
      hasLoading = true;
      continue;
    }
    if (failed.has(key)) {
      hasFailed = true;
      continue;
    }
    if (gone.has(key)) {
      goneCount++;
    }
  }
  if (hasLoading) return "loading";
  if (hasFailed) return "failed";
  if (checked > 0 && goneCount === checked) return "gone";
  return "idle";
}

function triggerLegacyListFallback(scope: string, owner: string, explicitManager: string | undefined, ids: readonly string[], epoch: number) {
  let pending = fallbackPendingIds.get(scope);
  if (!pending) {
    pending = new Set<string>();
    fallbackPendingIds.set(scope, pending);
  }
  for (const id of ids) {
    if (id && !hasTodoLocally(id, explicitManager)) pending.add(id);
  }
  if (fallbackInFlight.has(scope)) {
    notify();
    return;
  }
  fallbackInFlight.add(scope);
  notify();
  void refreshTodos().finally(() => {
    if (epoch !== lookupEpoch) return;
    fallbackInFlight.delete(scope);
    const tracked = fallbackPendingIds.get(scope);
    fallbackPendingIds.delete(scope);
    if (owner === credentialOwner() && tracked) {
      for (const id of tracked) {
        const resolved = resolvedManagerFor(id, explicitManager);
        const key = lookupKey(owner, resolved, id);
        if (hasTodoLocally(id, explicitManager)) {
          failed.delete(key);
          gone.delete(key);
        } else {
          recordFailure(key, { owner, resolvedManager: resolved, id });
        }
      }
      notify();
    }
  });
}

function drainQueue() {
  let changed = false;
  for (const [key, entry] of [...queued.entries()]) {
    if (inFlight.size >= MAX_CONCURRENT_LOOKUPS) break;
    if (hasTodoLocally(entry.id, entry.resolvedManager)) {
      queued.delete(key);
      failed.delete(key);
      gone.delete(key);
      changed = true;
      continue;
    }
    if (todoItemMutationVersion(entry.id, entry.resolvedManager) !== entry.itemMutationAtEnqueue) {
      queued.delete(key);
      recordFailure(key, { owner: entry.owner, resolvedManager: entry.resolvedManager, id: entry.id });
      changed = true;
      continue;
    }
    if (probingScopes.has(entry.scope) && scopeHasInFlight(entry.scope)) {
      continue;
    }
    queued.delete(key);
    const unsupportedUntil = unsupportedScopes.get(entry.scope);
    if (unsupportedUntil !== undefined && !probingScopes.has(entry.scope)) {
      if (Date.now() < unsupportedUntil) {
        triggerLegacyListFallback(entry.scope, entry.owner, entry.explicitManager, [entry.id], lookupEpoch);
        changed = true;
        continue;
      }
      probingScopes.add(entry.scope);
    }
    startLookup(entry);
  }
  if (changed) notify();
}

function startLookup(entry: QueueEntry) {
  const { key, scope, owner, resolvedManager, explicitManager, id } = entry;
  const target: LookupTarget = { owner, resolvedManager, id };
  const epoch = lookupEpoch;
  const listBegunAtStart = todoListReadVersion().begun;
  const itemMutationAtStart = entry.itemMutationAtEnqueue;
  const staleRetries = entry.staleRetries ?? 0;
  inFlight.set(key, scope);
  const current = () => epoch === lookupEpoch && owner === credentialOwner();
  const isStillFresh = () =>
    !hasTodoLocally(id, explicitManager ?? resolvedManager)
    && todoItemMutationVersion(id, resolvedManager) === itemMutationAtStart
    && todoListReadVersion().applied <= listBegunAtStart;
  const headers = explicitManager ? ownerHeaders(explicitManager) : undefined;
  api<{ todo?: unknown }>(`/todos/${enc(id)}`, {
    headers,
    dedupe: false,
    skipManagerSelection: Boolean(explicitManager),
    isAuthContextCurrent: current,
  }).then(({ todo }) => {
    if (!current()) return;
    unsupportedScopes.delete(scope);
    probingScopes.delete(scope);
    if (!isStillFresh()) {
      if (hasTodoLocally(id, explicitManager ?? resolvedManager)) {
        failed.delete(key);
        gone.delete(key);
      } else if (todoItemMutationVersion(id, resolvedManager) === itemMutationAtStart && staleRetries === 0) {
        // Fenced only by a newer merged list read that omitted `id`: discard the pre-list payload without
        // invalidating any in-flight lists and take one fresh lookup (either confirming 404 or recovering a live row).
        if (!queued.has(key)) {
          queued.set(key, {
            key,
            scope,
            owner,
            resolvedManager,
            explicitManager,
            id,
            itemMutationAtEnqueue: todoItemMutationVersion(id, resolvedManager),
            staleRetries: 1,
          });
        }
      } else {
        recordFailure(key, target);
      }
      return;
    }
    if (todo == null) {
      recordFailure(key, target);
      return;
    }
    const normalized = normalizeTodo(todo, `todos/${id}`);
    if (!normalized || normalized.id !== id) {
      recordFailure(key, target);
      return;
    }
    failed.delete(key);
    gone.delete(key);
    const fallbackManager = otherManager(explicitManager)
      ?? (explicitManager && confirmedDefaultManager() === explicitManager ? explicitManager : undefined);
    const stamped = !normalized.manager && fallbackManager ? { ...normalized, manager: fallbackManager } : normalized;
    if (stamped.manager && !getState().todos.some((t) => t.id === id && !sameManager(t.manager, stamped.manager))) {
      noteItemManager(`/todos/${enc(id)}`, stamped.manager);
    }
    upsertDetailRecoveredTodo(stamped, listBegunAtStart);
  }, (reason) => {
    if (!current()) return;
    if (hasTodoLocally(id, explicitManager ?? resolvedManager)) {
      probingScopes.delete(scope);
      failed.delete(key);
      gone.delete(key);
      return;
    }
    if (todoItemMutationVersion(id, resolvedManager) !== itemMutationAtStart) {
      probingScopes.delete(scope);
      recordFailure(key, target);
      return;
    }
    if (reason instanceof ApiError && reason.status === 404 && reason.code === "todo_not_found") {
      unsupportedScopes.delete(scope);
      probingScopes.delete(scope);
      failed.delete(key);
      gone.set(key, target);
      markTodoGone(id, resolvedManager, !explicitManager || sameManager(resolvedManager, defaultManager()));
      return;
    }
    if (isLegacyMissingTodoRoute(reason)) {
      const wasProbing = probingScopes.delete(scope);
      const alreadyUnsupported = unsupportedScopes.has(scope);
      unsupportedScopes.set(scope, Date.now() + ROUTE_REFUSED_PROBE_MS);
      const sameScopeIds = [id];
      for (const [qKey, qEntry] of [...queued.entries()]) {
        if (qEntry.scope === scope) {
          queued.delete(qKey);
          sameScopeIds.push(qEntry.id);
        }
      }
      if (!wasProbing && alreadyUnsupported && !fallbackInFlight.has(scope)) {
        for (const pendingId of sameScopeIds) {
          if (!hasTodoLocally(pendingId, explicitManager)) {
            const resolvedPending = resolvedManagerFor(pendingId, explicitManager);
            recordFailure(lookupKey(owner, resolvedPending, pendingId), {
              owner,
              resolvedManager: resolvedPending,
              id: pendingId,
            });
          }
        }
        return;
      }
      triggerLegacyListFallback(scope, owner, explicitManager, sameScopeIds, epoch);
      return;
    }
    const wasProbing = probingScopes.delete(scope);
    recordFailure(key, target);
    if (wasProbing && unsupportedScopes.has(scope)) {
      for (const [qKey, qEntry] of [...queued.entries()]) {
        if (qEntry.scope === scope) {
          queued.delete(qKey);
          if (!hasTodoLocally(qEntry.id, qEntry.explicitManager)) {
            recordFailure(qKey, { owner: qEntry.owner, resolvedManager: qEntry.resolvedManager, id: qEntry.id });
          }
        }
      }
    }
  }).finally(() => {
    if (epoch !== lookupEpoch) return;
    inFlight.delete(key);
    drainQueue();
    notify();
  });
}

export function lookUpTodo(id: string, manager?: string) {
  if (!id) return;
  if (hasTodoLocally(id, manager)) return;
  const owner = credentialOwner();
  const resolved = resolvedManagerFor(id, manager);
  const scope = scopeKey(owner, resolved);
  const key = lookupKey(owner, resolved, id);
  if (gone.has(key)) {
    const includeUnscoped = !manager || sameManager(resolved, defaultManager());
    if (!isTodoGone(getState(), id, resolved) || (includeUnscoped && !getState().todoGone[id])) {
      markTodoGone(id, resolved, includeUnscoped);
    }
    return;
  }
  if (inFlight.has(key) || queued.has(key)) return;
  failed.delete(key);
  const unsupportedUntil = unsupportedScopes.get(scope);
  if (unsupportedUntil !== undefined && !probingScopes.has(scope)) {
    if (Date.now() < unsupportedUntil) {
      triggerLegacyListFallback(scope, owner, manager, [id], lookupEpoch);
      return;
    }
    probingScopes.add(scope);
  }
  queued.set(key, {
    key,
    scope,
    owner,
    resolvedManager: resolved,
    explicitManager: manager,
    id,
    itemMutationAtEnqueue: todoItemMutationVersion(id, resolved),
  });
  notify();
  drainQueue();
}

/** Fetches missing running tray to-dos by id with dedupe, bounded concurrency, and backoff cooldown on failure.
 *  Passing `force: true` (from an explicit user Retry click) clears cooldown and gone marks for those ids and sends a
 *  single-item re-probe if this scope previously returned 405/route-missing so upgraded managers recover in place. */
export function lookUpRunningTodos(ids: readonly string[], options?: { force?: boolean; manager?: string; conversation?: string }) {
  const force = options?.force === true;
  const manager = options?.manager;
  const owner = credentialOwner();
  const now = Date.now();
  const uniqueIds: string[] = [];
  const seen = new Set<string>();
  for (const id of ids) {
    if (!id || seen.has(id)) continue;
    seen.add(id);
    if (hasTodoLocally(id, manager)) continue;
    uniqueIds.push(id);
  }
  if (!uniqueIds.length) {
    if (force) {
      if (options?.conversation) void retryRunningTodosList(options.conversation);
      else void refreshTodos({ coalesce: true });
    }
    return;
  }
  const resolvedScope = scopeKey(owner, manager || defaultManager());
  if (force) {
    for (const id of uniqueIds) {
      const key = lookupKey(owner, resolvedManagerFor(id, manager), id);
      gone.delete(key);
    }
    clearTodoGone(
      uniqueIds,
      (id) => resolvedManagerFor(id, manager),
      (resolved) => !manager || sameManager(resolved, defaultManager()),
    );
  }
  const unsupportedUntil = unsupportedScopes.get(resolvedScope);
  if (unsupportedUntil !== undefined && !probingScopes.has(resolvedScope) && !force && now < unsupportedUntil) {
    const eligible = uniqueIds.filter((id) => {
      const key = lookupKey(owner, resolvedManagerFor(id, manager), id);
      if (gone.has(key)) return false;
      const failure = failed.get(key);
      return !failure || now >= failure.retryAfter;
    });
    if (!eligible.length) return;
    triggerLegacyListFallback(resolvedScope, owner, manager, eligible, lookupEpoch);
    return;
  }
  let enqueued = false;
  for (const id of uniqueIds) {
    const resolved = resolvedManagerFor(id, manager);
    const scope = scopeKey(owner, resolved);
    const key = lookupKey(owner, resolved, id);
    if (inFlight.has(key) || queued.has(key)) continue;
    if (!force) {
      if (gone.has(key)) continue;
      const failure = failed.get(key);
      if (failure && now < failure.retryAfter) continue;
    } else {
      failed.delete(key);
    }
    if (unsupportedScopes.has(scope)) {
      probingScopes.add(scope);
    }
    queued.set(key, {
      key,
      scope,
      owner,
      resolvedManager: resolved,
      explicitManager: manager,
      id,
      itemMutationAtEnqueue: todoItemMutationVersion(id, resolved),
    });
    enqueued = true;
  }
  if (enqueued) {
    notify();
    drainQueue();
  }
}

// Per-manager /assistant profile loader (off the first screen) for cross-assistant trays and collaboration_roles toggles.
const otherAssistantLoads = new Map<string, Promise<AssistantInfo | null>>();
const otherAssistantAttempted = new Set<string>();
const otherAssistantKey = (owner: string, manager: string) => `${owner}\u0000${manager}`;

onManagerAssistantReset((kind, manager) => {
  if (kind === "hello") {
    otherAssistantAttempted.clear();
  } else if (kind === "clear") {
    otherAssistantLoads.clear();
    otherAssistantAttempted.clear();
  } else if (kind === "manager" && manager) {
    for (const k of [...otherAssistantAttempted]) {
      if (k.endsWith(`\u0000${manager}`)) otherAssistantAttempted.delete(k);
    }
  }
});

/** Whether another manager's `GET /api/v1/assistant` read is still in flight or has not yet settled on initial mount. */
export function isManagerAssistantLoading(manager: string | undefined): boolean {
  if (!manager || cachedAssistantForManager(manager)) return false;
  const key = otherAssistantKey(credentialOwner(), manager);
  return otherAssistantLoads.has(key) || !otherAssistantAttempted.has(key);
}

/** Loads `GET /api/v1/assistant` for another manager (`manager`) into `assistantByManager` without touching
 *  `state.assistant` (so the sidebar's selected assistant stays completely unpolluted). Coalesced per `(owner, manager)`. */
export function ensureManagerAssistant(manager: string | undefined, opts?: { force?: boolean }): Promise<AssistantInfo | null> {
  if (!manager) return Promise.resolve(null);
  const existing = cachedAssistantForManager(manager);
  if (existing && !opts?.force) return Promise.resolve(existing);
  const owner = credentialOwner(), key = otherAssistantKey(owner, manager);
  const inFlight = otherAssistantLoads.get(key);
  if (inFlight) return inFlight;
  if (!opts?.force && otherAssistantAttempted.has(key)) return Promise.resolve(null);
  if (opts?.force) otherAssistantAttempted.delete(key);
  const promise = api<AssistantInfo>("/assistant", {
    headers: ownerHeaders(manager),
    skipManagerSelection: true,
    isAuthContextCurrent: () => owner === credentialOwner(),
  }).then((info) => {
    if (owner !== credentialOwner() || !info || typeof info !== "object" || !(info.main || info.background_supervisor || info.machine_id || Array.isArray(info.conversations))) return null;
    const stamped: AssistantInfo = info.manager ? info : { ...info, manager };
    putManagerAssistant(manager, stamped);
    const route = otherManager(manager);
    for (const c of stamped.conversations ?? []) noteConversation(c.session_id, route);
    if (stamped.main) noteConversation(stamped.main, route);
    return stamped;
  }, () => null).finally(() => {
    if (otherAssistantLoads.get(key) === promise) otherAssistantLoads.delete(key);
    otherAssistantAttempted.add(key);
    notifyManagerAssistants();
  });
  otherAssistantLoads.set(key, promise);
  notifyManagerAssistants();
  return promise;
}
