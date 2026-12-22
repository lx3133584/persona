import type { settingsHref } from "./settings-href";

export type AssistantScope = Readonly<{ kind: "current" } | { kind: "owned"; managerId: string }>;
export type AssistantResource = Readonly<{ kind: string; id: string }>;
export type AssistantMutation = {
  method: "POST" | "PUT" | "PATCH" | "DELETE";
  json?: unknown;
  headers?: Record<string, string>;
  signal?: AbortSignal;
};
export type AssistantReadOptions = {
  /** Confirm a change with a new request and move pending readers of this path to it. */
  fresh?: boolean;
  signal?: AbortSignal;
  timeout?: number;
};

export interface ScopedAssistantClient {
  readonly managerId: string;
  readonly key: string;
  adminUrl(path: string): string;
  settingsUrl(tab: Parameters<typeof settingsHref>[0], id: string | null): string;
  read<T>(path: string, options?: AssistantReadOptions): Promise<T>;
  request<T>(path: string, mutation?: AssistantMutation, legacy?: () => Promise<T>, timeout?: number): Promise<T>;
  subscribe(listener: () => void): () => void;
}

// The binding and the React hook share the same assistant routing and read lifecycle.
export { AssistantScopeUnverified, assistantAdminUrl, bindScopedAssistant, currentAssistant, currentScopedAssistantRoster, ownedAssistant, verifyScopedAssistantRoster } from "./useScopedAssistant";
