import {
  externalRuleMachineID,
  externalRuleSessionID,
  toExternalRuleRef,
  type ActionRole,
  type ExternalChatKind,
  type ExternalNode,
  type ExternalPolicy,
  type ExternalRef,
  type ExternalRuleCapabilities,
  type ExternalWatchConfigVersion,
  type ExternalWatchRule,
  type ExternalWatchRuleAction,
  type ExternalWatchRuleStatus,
  type ExternalWatchRuleWriteRequest,
  type ForwardMode,
  type NewItemPolicy,
  type PolicyBaseline,
  type PreFilter,
  type PreFilterExclude,
  type PreFilterField,
} from "./api";

export type ReferenceScope = "channel" | "container" | "item";
export type ReferenceDraft = {
  provider: string;
  channel: string;
  scope: ReferenceScope;
  container: ExternalNode;
  item: ExternalNode;
};

export const PROVIDERS = ["lark", "github", "mail", "subscription"] as const;
export const FORWARD_MODES = ["off", "realtime", "digest", "on_demand"] as const satisfies readonly ForwardMode[];
export const ACTION_ROLES = ["owner", "fyi"] as const satisfies readonly ActionRole[];
export const NEW_ITEM_POLICIES = ["ask_owner", "auto_todo"] as const satisfies readonly NewItemPolicy[];
export const FILTER_FIELDS = ["kinds", "keywords", "senders", "mentions"] as const satisfies readonly PreFilterField[];
export const CHAT_KINDS = ["direct", "group", "thread", "channel", "bot"] as const satisfies readonly ExternalChatKind[];
export const MIN_INTERVAL = 1;
export const MAX_INTERVAL = 365 * 24 * 60;
export const MAX_REGEX_PATTERNS = 16;
export const MAX_REGEX_BYTES = 512;

export const CHANNEL_BASELINE: PolicyBaseline = {
  policy: { mode: "off", action_role: "fyi", new_item_policy: "ask_owner", pre_filter: {} },
  provenance: {
    mode: { source: "default" }, action_role: { source: "default" },
    new_item_policy: { source: "default" }, pre_filter: { source: "default" },
  },
};

export function providerOf(input: string): string {
  const provider = input.trim().toLowerCase();
  return provider === "feishu" ? "lark" : provider === "email" ? "mail" : provider;
}

export function containerKinds(provider: string): readonly string[] {
  switch (provider) {
    case "github": return ["repository"];
    case "lark": return ["chat"];
    case "mail": return ["mailbox", "label"];
    default: return [];
  }
}

export function itemKinds(provider: string): readonly string[] {
  switch (provider) {
    case "github": return ["pull_request", "issue"];
    case "lark":
    case "mail": return ["thread"];
    default: return [];
  }
}

export function referenceDraft(ref?: ExternalRef): ReferenceDraft {
  const provider = ref ? providerOf(ref.provider) : "";
  return {
    provider,
    channel: ref?.channel ?? "",
    scope: ref?.item ? "item" : ref?.container ? "container" : "channel",
    container: ref?.container
      ? { kind: ref.container.kind.trim().toLowerCase(), id: ref.container.id }
      : { kind: containerKinds(provider)[0] ?? (provider === "subscription" ? "source" : ""), id: "" },
    item: ref?.item
      ? { kind: ref.item.kind.trim().toLowerCase(), id: ref.item.id }
      : { kind: itemKinds(provider)[0] ?? (provider === "subscription" ? "item" : ""), id: "" },
  };
}

const namePattern = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const enc = new TextEncoder();
const validText = (value: string, max: number) => value.length > 0 &&
  enc.encode(value).length <= max && !/\p{Cc}/u.test(value);

function validNode(node: ExternalNode, kinds: readonly string[]): ExternalNode | undefined {
  const kind = node.kind.trim().toLowerCase();
  const id = node.id.trim();
  if (namePattern.test(kind) && validText(id, 512) && (!kinds.length || kinds.includes(kind))) return { kind, id };
}

export function channelInput(rawProvider: string, rawChannel: string): ExternalRef | null {
  const provider = providerOf(rawProvider);
  const channel = rawChannel.trim();
  if (!namePattern.test(provider) || (!channel && provider === "mail") || (channel && !validText(channel, 512))) return null;
  return channel ? { provider, channel } : { provider };
}

export function referenceInput(draft: ReferenceDraft): ExternalRef | null {
  const ref = channelInput(draft.provider, draft.channel);
  if (!ref || draft.scope === "channel") return ref;
  const container = validNode(draft.container, containerKinds(ref.provider));
  if (!container && (ref.provider !== "mail" || draft.scope === "container" || draft.container.id.trim())) return null;
  if (container) ref.container = container;
  if (draft.scope === "item") {
    const item = validNode(draft.item, itemKinds(ref.provider));
    if (!item) return null;
    ref.item = item;
  }
  return ref;
}

/** Compare the path node by node. The order of JSON object fields is immaterial. */
export function refKey(ref: ExternalRef): string {
  const containerId = ref.container?.id.trim();
  const itemId = ref.item?.id.trim();
  return JSON.stringify([
    providerOf(ref.provider),
    (ref.channel ?? "").trim(),
    containerId ? ref.container?.kind.trim().toLowerCase() : undefined,
    containerId || undefined,
    itemId ? ref.item?.kind.trim().toLowerCase() : undefined,
    itemId || undefined,
  ]);
}

export type TriBoolDraft = "" | "true" | "false";

export interface PreFilterDraft extends Record<PreFilterField, string> {
  chatKinds: ExternalChatKind[];
  atMe: TriBoolDraft;
  contentRegexes: string;
  urlRegexes: string;
  excludeChatKinds: ExternalChatKind[];
  excludeAtMe: TriBoolDraft;
  excludeSenders: string;
  excludeKeywords: string;
  excludeContentRegexes: string;
  excludeUrlRegexes: string;
}

export interface PolicyDraft extends PreFilterDraft {
  mode: ForwardMode | "";
  interval: string;
  role: ActionRole | "";
  newItem: NewItemPolicy | "";
  filter: "inherit" | "replace";
  silentRoute: TriBoolDraft;
  priority: string;
  targetMachine: string;
  targetSession: string;
}

export const emptyPreFilterDraft: PreFilterDraft = {
  kinds: "",
  keywords: "",
  senders: "",
  mentions: "",
  chatKinds: [],
  atMe: "",
  contentRegexes: "",
  urlRegexes: "",
  excludeChatKinds: [],
  excludeAtMe: "",
  excludeSenders: "",
  excludeKeywords: "",
  excludeContentRegexes: "",
  excludeUrlRegexes: "",
};

export const emptyPolicyDraft: PolicyDraft = {
  ...emptyPreFilterDraft,
  mode: "",
  interval: "",
  role: "",
  newItem: "",
  filter: "inherit",
  silentRoute: "",
  priority: "",
  targetMachine: "",
  targetSession: "",
};

function triBoolDraft(value?: boolean): TriBoolDraft {
  if (value === true) return "true";
  if (value === false) return "false";
  return "";
}

export function preFilterDraft(filter?: PreFilter): PreFilterDraft {
  return {
    kinds: filter?.kinds?.join("\n") ?? "",
    keywords: filter?.keywords?.join("\n") ?? "",
    senders: filter?.senders?.join("\n") ?? "",
    mentions: filter?.mentions?.join("\n") ?? "",
    chatKinds: filter?.chat_kinds ? [...filter.chat_kinds] : [],
    atMe: triBoolDraft(filter?.at_me),
    contentRegexes: filter?.content_regexes?.join("\n") ?? "",
    urlRegexes: filter?.url_regexes?.join("\n") ?? "",
    excludeChatKinds: filter?.exclude?.chat_kinds ? [...filter.exclude.chat_kinds] : [],
    excludeAtMe: triBoolDraft(filter?.exclude?.at_me),
    excludeSenders: filter?.exclude?.senders?.join("\n") ?? "",
    excludeKeywords: filter?.exclude?.keywords?.join("\n") ?? "",
    excludeContentRegexes: filter?.exclude?.content_regexes?.join("\n") ?? "",
    excludeUrlRegexes: filter?.exclude?.url_regexes?.join("\n") ?? "",
  };
}

export function policyDraft(policy?: ExternalPolicy): PolicyDraft {
  return {
    ...preFilterDraft(policy?.pre_filter),
    mode: policy?.mode ?? "",
    interval: policy?.digest_interval_minutes?.toString() ?? "",
    role: policy?.action_role ?? "",
    newItem: policy?.new_item_policy ?? "",
    filter: policy?.pre_filter ? "replace" : "inherit",
    silentRoute: triBoolDraft(policy?.silent_route),
    priority: policy?.priority !== undefined ? String(policy.priority) : "",
    targetMachine: policy?.target_conversation?.machine_id ?? "",
    targetSession: policy?.target_conversation?.session_id ?? "",
  };
}

export function allowsInterval(mode: PolicyDraft["mode"]) {
  return !mode || mode === "digest";
}

function parseLines(raw: string, maxItems: number, maxBytes: number): string[] | null {
  const values = raw.split(/\r?\n/).map((part) => part.trim()).filter(Boolean);
  const unique = [...new Set(values)];
  if (unique.length > maxItems || unique.some((term) => !validText(term, maxBytes))) return null;
  return unique;
}

export function hasPreFilterContent(filter?: PreFilter): boolean {
  if (!filter) return false;
  if (FILTER_FIELDS.some((field) => (filter[field]?.length ?? 0) > 0)) return true;
  if ((filter.chat_kinds?.length ?? 0) > 0 || filter.at_me !== undefined) return true;
  if ((filter.content_regexes?.length ?? 0) > 0 || (filter.url_regexes?.length ?? 0) > 0) return true;
  const ex = filter.exclude;
  if (!ex) return false;
  return (ex.chat_kinds?.length ?? 0) > 0 ||
    ex.at_me !== undefined ||
    (ex.senders?.length ?? 0) > 0 ||
    (ex.keywords?.length ?? 0) > 0 ||
    (ex.content_regexes?.length ?? 0) > 0 ||
    (ex.url_regexes?.length ?? 0) > 0;
}

export function preFilterInput(
  draft: PreFilterDraft,
  capabilities: ExternalRuleCapabilities = { rulesV2: true, rulesV3: true },
): PreFilter | null {
  const out: PreFilter = {};
  for (const field of FILTER_FIELDS) {
    const terms = parseLines(draft[field], 32, 256);
    if (!terms) return null;
    if (terms.length) out[field] = terms;
  }
  if (capabilities.rulesV2) {
    const chatKinds = [...new Set(draft.chatKinds.filter((k) => CHAT_KINDS.includes(k)))];
    if (chatKinds.length) out.chat_kinds = chatKinds;
    if (draft.atMe === "true") out.at_me = true;
    else if (draft.atMe === "false") out.at_me = false;

    const ex: PreFilterExclude = {};
    const exChatKinds = [...new Set(draft.excludeChatKinds.filter((k) => CHAT_KINDS.includes(k)))];
    if (exChatKinds.length) ex.chat_kinds = exChatKinds;
    if (draft.excludeAtMe === "true") ex.at_me = true;
    else if (draft.excludeAtMe === "false") ex.at_me = false;
    const exSenders = parseLines(draft.excludeSenders, 32, 256);
    if (!exSenders) return null;
    if (exSenders.length) ex.senders = exSenders;
    const exKeywords = parseLines(draft.excludeKeywords, 32, 256);
    if (!exKeywords) return null;
    if (exKeywords.length) ex.keywords = exKeywords;
    if (capabilities.rulesV3) {
      const exContentRe = parseLines(draft.excludeContentRegexes, MAX_REGEX_PATTERNS, MAX_REGEX_BYTES);
      if (!exContentRe) return null;
      if (exContentRe.length) ex.content_regexes = exContentRe;
      const exUrlRe = parseLines(draft.excludeUrlRegexes, MAX_REGEX_PATTERNS, MAX_REGEX_BYTES);
      if (!exUrlRe) return null;
      if (exUrlRe.length) ex.url_regexes = exUrlRe;
    }
    if (Object.keys(ex).length > 0) out.exclude = ex;
  }
  if (capabilities.rulesV3) {
    const contentRe = parseLines(draft.contentRegexes, MAX_REGEX_PATTERNS, MAX_REGEX_BYTES);
    if (!contentRe) return null;
    if (contentRe.length) out.content_regexes = contentRe;
    const urlRe = parseLines(draft.urlRegexes, MAX_REGEX_PATTERNS, MAX_REGEX_BYTES);
    if (!urlRe) return null;
    if (urlRe.length) out.url_regexes = urlRe;
  }
  return out;
}

export function policyInput(
  draft: PolicyDraft,
  capabilities: ExternalRuleCapabilities = { rulesV2: true, rulesV3: true },
): ExternalPolicy | null {
  const policy: ExternalPolicy = {};
  if (draft.mode) policy.mode = draft.mode;
  const rawInterval = draft.interval.trim();
  if (allowsInterval(draft.mode) && rawInterval) {
    if (!/^\d+$/.test(rawInterval)) return null;
    const interval = Number(rawInterval);
    if (!Number.isSafeInteger(interval) || interval < MIN_INTERVAL || interval > MAX_INTERVAL) return null;
    policy.digest_interval_minutes = interval;
  }
  if (draft.role) policy.action_role = draft.role;
  if (draft.newItem) policy.new_item_policy = draft.newItem;
  if (draft.filter === "replace") {
    const filter = preFilterInput(draft, capabilities);
    if (!filter) return null;
    policy.pre_filter = filter;
  }
  if (capabilities.rulesV2) {
    if (draft.silentRoute === "true") policy.silent_route = true;
    else if (draft.silentRoute === "false") policy.silent_route = false;

    const rawPriority = draft.priority.trim();
    if (rawPriority) {
      if (!/^-?\d+$/.test(rawPriority)) return null;
      const priority = Number(rawPriority);
      if (!Number.isSafeInteger(priority)) return null;
      policy.priority = priority;
    }

    const machineId = draft.targetMachine.trim();
    const sessionId = draft.targetSession.trim();
    if (machineId || sessionId) {
      if (!machineId || !sessionId || /\s/.test(machineId) || /\s/.test(sessionId) ||
          !validText(machineId, 256) || !validText(sessionId, 256)) {
        return null;
      }
      policy.target_conversation = {
        machine_id: externalRuleMachineID(machineId),
        session_id: externalRuleSessionID(sessionId),
      };
    }
  }
  return policy;
}

export interface WatchRuleDraft {
  title: string;
  reference: ReferenceDraft;
  filter: PreFilterDraft;
  onMatch: ExternalWatchRuleAction;
  oneShot: boolean;
  instruction: string;
  machineId: string;
  sessionId: string;
  newConversation: boolean;
  space: string;
  status: ExternalWatchRuleStatus;
  expectedConfigVersion?: ExternalWatchConfigVersion;
}

/** Builds an editable watch-rule draft without dropping space, new_conversation, completed status, or item refs. */
export function watchRuleDraft(rule?: ExternalWatchRule, defaultRef?: ExternalRef): WatchRuleDraft {
  return {
    title: rule?.title ?? "",
    reference: referenceDraft(rule?.external_ref ?? defaultRef),
    filter: rule ? preFilterDraft(rule.pre_filter) : { ...emptyPreFilterDraft },
    onMatch: rule?.on_match ?? "notify",
    oneShot: rule?.one_shot ?? false,
    instruction: rule?.instruction ?? "",
    machineId: rule?.machine_id ?? "",
    sessionId: rule?.session_id ?? "",
    newConversation: rule?.new_conversation ?? false,
    space: rule?.space ?? "",
    status: rule?.status ?? "active",
    expectedConfigVersion: rule?.config_version,
  };
}

/** Serializes a watch-rule editor draft into the REST write DTO, preserving all persisted watch attributes. */
export function watchRuleWriteInput(
  draft: WatchRuleDraft,
  capabilities: ExternalRuleCapabilities = { rulesV2: true, rulesV3: true },
): ExternalWatchRuleWriteRequest | null {
  const ref = referenceInput(draft.reference);
  const filter = preFilterInput(draft.filter, capabilities);
  if (!ref || !filter) return null;
  const machineId = draft.machineId.trim();
  const sessionId = draft.sessionId.trim();
  const space = draft.space.trim();
  return {
    title: draft.title.trim() || undefined,
    external_ref: toExternalRuleRef(ref),
    pre_filter: filter,
    on_match: draft.onMatch,
    one_shot: draft.oneShot || undefined,
    instruction: draft.instruction.trim() || undefined,
    machine_id: machineId ? externalRuleMachineID(machineId) : undefined,
    session_id: sessionId ? externalRuleSessionID(sessionId) : undefined,
    new_conversation: draft.newConversation || undefined,
    space: space || undefined,
    status: draft.status,
    expected_config_version: draft.expectedConfigVersion,
  };
}
