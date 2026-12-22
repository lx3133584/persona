import { useMemo, useSyncExternalStore } from "react";
import { currentLanguage, t } from "../i18n";
import { settingsHref } from "./settings-href";
import { api, ApiError, credentialOwner, getToken, HubTimeoutError, invalidateInFlightGets, onCredentialChange, READ_TIMEOUT_MS, subscribeCredentialOwner } from "./api";
import { BASE } from "./base";
import { BUILTIN_MANAGER, chosenManager, MANAGER_HEADER, managerHeaderFor, shownManager, useShownManager } from "./manager-choice";
import { currentRoster, listManagers, unsupported, useRoster, type ManagerList } from "./managers";

import type { AssistantMutation, AssistantReadOptions, AssistantResource, AssistantScope, ScopedAssistantClient } from "./scoped-assistant-api";

export const currentAssistant = { kind: "current" } as const;
export const ownedAssistant = (managerId: string): AssistantScope => ({ kind: "owned", managerId });

export class AssistantScopeUnverified extends Error {
  constructor() { super(t("lib-api.hub_no_response")); }
}

interface Read {
  controller: AbortController;
  promise: Promise<unknown>;
  replace: (next: Promise<unknown>) => void;
}

/** Admin pages use the same named assistant as the resource that opened them. */
export function assistantAdminUrl(managerId: string, path: string): string {
  const [target, anchor] = path.split("#", 2);
  const [page, search] = target.split("?", 2);
  const query = new URLSearchParams(search);
  query.set("assistant", managerId);
  return `${BASE}/admin/${page}?${query}${anchor ? `#${anchor}` : ""}`;
}

// A component can leave a shared read without cancelling the other readers of the resource.
function waitForRead(promise: Promise<unknown>, signal?: AbortSignal): Promise<unknown> {
  if (!signal) return promise;
  return new Promise((resolve, reject) => {
    signal.throwIfAborted();
    const abort = () => reject(signal.reason);
    signal.addEventListener("abort", abort, { once: true });
    void promise.then(resolve, reject).finally(() => signal.removeEventListener("abort", abort));
  });
}

const reads = new Map<string, Map<string, Read>>();
const subscribers = new Map<string, Set<() => void>>();
let legacyOwner: string | undefined;
let rosterUsed = false;
let retiredRoster: ManagerList | null | undefined;

function detachReads(key: string) {
  const bucket = reads.get(key);
  reads.delete(key);
  bucket?.forEach(({ controller }) => controller.abort());
}

onCredentialChange(() => {
  if (rosterUsed) retiredRoster = currentRoster();
  legacyOwner = undefined;
  reads.forEach((_, key) => detachReads(key));
  subscribers.clear();
});

function rosterForCredential(): ManagerList | null {
  rosterUsed = true;
  const roster = currentRoster();
  return roster === retiredRoster ? null : roster;
}

function assertCredential(owner: string) {
  if (owner !== credentialOwner()) throw new DOMException("aborted", "AbortError");
}

async function verifyRoster(owner: string): Promise<ManagerList | null> {
  if (legacyOwner === owner) return null;
  try {
    const result = await listManagers();
    if (!Array.isArray(result?.managers) || !result.default) throw new AssistantScopeUnverified();
    return result;
  } catch (e) {
    if (!unsupported(e)) throw e;
    assertCredential(owner);
    legacyOwner = owner;
    return null;
  }
}

/** A permission entry point must verify the roster again after a credential change. An older roster request may still finish. */
export function currentScopedAssistantRoster(): ManagerList | null {
  const roster = rosterForCredential();
  return retiredRoster === undefined ? roster : null;
}

export async function verifyScopedAssistantRoster(): Promise<ManagerList | null> {
  const owner = credentialOwner();
  const checked = await verifyRoster(owner);
  assertCredential(owner);
  return checked;
}

/** Resolve current once when opening a resource. A change of sidebar selection opens a new binding. */
export function bindScopedAssistant(scope: AssistantScope, { kind, id }: AssistantResource): ScopedAssistantClient {
  const owner = credentialOwner();
  const managerId = scope.kind === "owned" ? scope.managerId : shownManager();
  // An implicit default captured before the roster is a provisional identity. Confirm it before using a named route.
  let verified = scope.kind === "owned" || !!chosenManager() || !!rosterForCredential();
  const key = JSON.stringify([globalThis.location?.origin ?? "", BASE, owner, managerId, kind, id]);

  async function request<T>(path: string, mutation?: AssistantMutation, legacy?: () => Promise<T>, { fresh, signal, timeout }: AssistantReadOptions = {}): Promise<T> {
    assertCredential(owner);
    signal?.throwIfAborted();
    const query = path.indexOf("?");
    if (!managerId || managerId !== managerId.trim() || (query >= 0 && new URLSearchParams(path.slice(query + 1)).has("manager"))) {
      throw new AssistantScopeUnverified();
    }
    const known = rosterForCredential();
    const checked = known ?? await verifyRoster(owner);
    assertCredential(owner);
    signal?.throwIfAborted();
    const roster = rosterForCredential() ?? checked;
    if (!verified && roster) {
      if (roster.default !== managerId) throw new AssistantScopeUnverified();
      verified = true;
    }
    const named = roster !== null;
    if (!named && managerId !== BUILTIN_MANAGER) {
      throw new ApiError(404, t("settings-managers.err_gone"), { code: "no_manager" });
    }
    const headers = named ? { [MANAGER_HEADER]: managerId } : undefined;
    const transport = { token: getToken(), tokenOwner: owner, headers, skipManagerSelection: !named };
    // The pre-roster hub keeps the original operation through the same scope and response fences.
    const legacyRequest = named ? undefined : legacy;
    if (legacyRequest && managerHeaderFor(path)) throw new AssistantScopeUnverified();
    const verifyResponse = () => {
      assertCredential(owner);
      if (!named && rosterForCredential()) throw new AssistantScopeUnverified();
    };

    if (mutation) {
      detachReads(key);
      let result: T;
      try {
        const mergedHeaders = mutation.headers || headers
          ? { ...mutation.headers, ...headers }
          : undefined;
        result = await (legacyRequest?.() ?? api<T>(path, { ...transport, ...mutation, headers: mergedHeaders }));
        verifyResponse();
      } catch (error) {
        assertCredential(owner);
        throw error;
      } finally {
        detachReads(key);
      }
      subscribers.get(key)?.forEach((listener) => listener());
      return result;
    }

    const requestKey = JSON.stringify([path, named, currentLanguage(), timeout]);
    const bucket = reads.get(key) ?? new Map<string, Read>();
    const existing = bucket.get(requestKey);
    if (existing && !fresh) {
      const value = await waitForRead(existing.promise, signal);
      assertCredential(owner);
      return structuredClone(value) as T;
    }
    const controller = new AbortController();
    // A retry of a headerless request could follow a new default. Give that read its usual deadline with one attempt.
    const deadline = named ? undefined : AbortSignal.timeout(timeout ?? READ_TIMEOUT_MS);
    const transportSignal = deadline ? AbortSignal.any([controller.signal, deadline]) : controller.signal;
    if (legacyRequest) invalidateInFlightGets(path); // Legacy track helpers also use api's route-level deduplication.
    let replace!: Read["replace"];
    const promise = new Promise<unknown>((resolve, reject) => {
      replace = resolve;
      void (legacyRequest?.() ?? api<T>(path, { ...transport, signal: transportSignal, dedupe: false, timeout: named ? timeout : 0 }))
        .then((value) => {
          controller.signal.throwIfAborted();
          verifyResponse();
          return value;
        }, (error: unknown) => {
          if (deadline?.aborted && error === deadline.reason) throw new HubTimeoutError();
          throw error;
        }).then(resolve, reject);
    });
    const entry: Read = {
      controller,
      replace,
      promise: promise.finally(() => {
        if (bucket.get(requestKey) === entry) bucket.delete(requestKey);
        if (!bucket.size && reads.get(key) === bucket) reads.delete(key);
      }),
    };
    bucket.set(requestKey, entry);
    reads.set(key, bucket);
    // Confirmations supersede readers that were already waiting on this path.
    existing?.replace(entry.promise);
    existing?.controller.abort();
    const value = await waitForRead(entry.promise, signal);
    assertCredential(owner);
    return structuredClone(value) as T;
  }

  return {
    managerId,
    key,
    adminUrl: (path) => assistantAdminUrl(managerId, path),
    settingsUrl: (tab, id) => settingsHref(tab, id, false, managerId),
    read: (path, options) => request(path, undefined, undefined, options),
    request: (path, mutation, legacy, timeout) => request(path, mutation, legacy, { timeout }),
    subscribe(listener) {
      if (owner !== credentialOwner()) return () => {};
      const listeners = subscribers.get(key) ?? new Set<() => void>();
      listeners.add(listener);
      subscribers.set(key, listeners);
      return () => {
        listeners.delete(listener);
        if (!listeners.size && subscribers.get(key) === listeners) subscribers.delete(key);
      };
    },
  };
}

export function useScopedAssistant(scope: AssistantScope, kind: string, id: string) {
  const credential = useSyncExternalStore(subscribeCredentialOwner, credentialOwner, credentialOwner);
  const shown = useShownManager();
  const explicit = scope.kind === "owned" ? scope.managerId : undefined;
  const managerId = explicit ?? shown;
  const roster = useRoster();
  const client = useMemo(() => bindScopedAssistant(explicit === undefined ? currentAssistant : ownedAssistant(explicit), { kind, id }),
    [credential, explicit, managerId, kind, id]);
  const record = roster?.managers.find((m) => m.id === managerId);
  const routing = JSON.stringify([roster !== null, record?.online, record?.installing]);
  return { client, routing, roster };
}
