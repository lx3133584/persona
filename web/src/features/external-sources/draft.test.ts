import { describe, expect, it } from "vitest";
import {
  CAP_EXTERNAL_SOURCE_RULES_V2,
  CAP_EXTERNAL_SOURCE_RULES_V3,
  externalRuleChannelID,
  externalRuleMachineID,
  externalRuleRefID,
  externalRuleSessionID,
  externalRuleCapabilitiesFromFeatures,
  externalWatchConfigVersion,
  type ExternalWatchRule,
} from "./api";
import {
  externalRuleWatchID,
} from "../../lib/external-watch-rules-wire";
import {
  emptyPolicyDraft,
  policyDraft,
  policyInput,
  referenceDraft,
  referenceInput,
  refKey,
  watchRuleDraft,
  watchRuleWriteInput,
} from "./draft";

describe("external source drafts", () => {
  it("uses the exact Inbox reference at each selected level", () => {
    const ref = {
      provider: "lark", channel: "2",
      container: { kind: "chat", id: "oc_example" }, item: { kind: "thread", id: "topic/AbC" },
    };
    const draft = referenceDraft(ref);
    expect(referenceInput(draft)).toEqual(ref);
    expect(referenceInput({ ...draft, scope: "container" })).toEqual({
      provider: "lark", channel: "2", container: ref.container,
    });
    expect(referenceInput({ ...draft, scope: "channel" })).toEqual({ provider: "lark", channel: "2" });
  });

  it("keeps mail's account-wide threads and requires an account and valid nodes", () => {
    const ref = { provider: "mail", channel: "mail-1", item: { kind: "thread", id: "Conversation/42" } };
    expect(referenceInput(referenceDraft(ref))).toEqual(ref);
    expect(referenceInput(referenceDraft({ ...ref, channel: "" }))).toBeNull();
    expect(referenceInput(referenceDraft({ ...ref, provider: "lark" }))).toBeNull();
    expect(referenceInput(referenceDraft({ provider: "github", item: { kind: "issue", id: "17" } }))).toBeNull();
  });

  it("omits inherited fields and preserves an explicit empty filter", () => {
    expect(policyInput(emptyPolicyDraft)).toEqual({});
    expect(policyInput({ ...emptyPolicyDraft, filter: "replace" })).toEqual({ pre_filter: {} });
    expect(policyInput({
      ...emptyPolicyDraft, mode: "digest", interval: "30", role: "owner", newItem: "auto_todo",
      filter: "replace", kinds: " review_requested \ncomment\nreview_requested ", keywords: " release\n \nrelease\nreview ", mentions: "team", senders: "sender",
    })).toEqual({
      mode: "digest", digest_interval_minutes: 30, action_role: "owner", new_item_policy: "auto_todo",
      pre_filter: { kinds: ["review_requested", "comment"], keywords: ["release", "review"], mentions: ["team"], senders: ["sender"] },
    });
  });

  it("loads saved kinds back into the draft", () => {
    const draft = policyDraft({ pre_filter: { kinds: ["review_requested", "comment"] } });
    expect(draft.kinds).toBe("review_requested\ncomment");
  });

  it("supports an interval override on inherited mode and excludes it from explicitly incompatible modes", () => {
    expect(policyInput({ ...emptyPolicyDraft, interval: "60" })).toEqual({ digest_interval_minutes: 60 });
    expect(policyInput({ ...emptyPolicyDraft, mode: "realtime", interval: "60" })).toEqual({ mode: "realtime" });
    expect(policyInput({ ...emptyPolicyDraft, mode: "digest", interval: "525601" })).toBeNull();
    expect(policyInput({ ...emptyPolicyDraft, mode: "digest", interval: "3.5" })).toBeNull();
    expect(policyInput({ ...emptyPolicyDraft, filter: "replace", keywords: "経".repeat(86) })).toBeNull();
  });

  it("normalizes aliased and mixed-case providers in referenceDraft so container and item scopes remain valid", () => {
    const feishuDraft = referenceDraft({ provider: "feishu", channel: "2" });
    expect(feishuDraft.provider).toBe("lark");
    expect(feishuDraft.container.kind).toBe("chat");
    expect(feishuDraft.item.kind).toBe("thread");
    expect(referenceInput({ ...feishuDraft, scope: "container", container: { ...feishuDraft.container, id: "oc_1" } })).toEqual({
      provider: "lark", channel: "2", container: { kind: "chat", id: "oc_1" },
    });

    const emailDraft = referenceDraft({ provider: "email", channel: "mail-1" });
    expect(emailDraft.provider).toBe("mail");
    expect(emailDraft.container.kind).toBe("mailbox");
    expect(emailDraft.item.kind).toBe("thread");
    expect(referenceInput({ ...emailDraft, scope: "item", item: { ...emailDraft.item, id: "t-9" } })).toEqual({
      provider: "mail", channel: "mail-1", item: { kind: "thread", id: "t-9" },
    });

    const upperDraft = referenceDraft({
      provider: " GitHub ",
      container: { kind: " Repository ", id: "example/web" },
      item: { kind: " Pull_Request ", id: "7" },
    });
    expect(upperDraft.provider).toBe("github");
    expect(upperDraft.container.kind).toBe("repository");
    expect(upperDraft.item.kind).toBe("pull_request");
  });

  it("canonicalizes provider aliases, whitespace, node kinds, and blank node IDs in refKey", () => {
    expect(refKey({ provider: "feishu", channel: "2" })).toBe(refKey({ provider: "lark", channel: " 2 " }));
    expect(refKey({ provider: "email", channel: "acct", container: { kind: "Mailbox", id: " INBOX " } })).toBe(
      refKey({ provider: "mail", channel: "acct", container: { kind: "mailbox", id: "INBOX" } }),
    );
    expect(refKey({ provider: "lark", channel: "2", container: { kind: "chat", id: "   " } })).toBe(
      refKey({ provider: "lark", channel: "2" }),
    );
  });

  it("trims blank intervals as inherited and rejects non-decimal interval literals in policyInput", () => {
    expect(policyInput({ ...emptyPolicyDraft, interval: "   " })).toEqual({});
    expect(policyInput({ ...emptyPolicyDraft, mode: "digest", interval: "   " })).toEqual({ mode: "digest" });
    expect(policyInput({ ...emptyPolicyDraft, mode: "digest", interval: " 45 " })).toEqual({
      mode: "digest", digest_interval_minutes: 45,
    });
    for (const bad of ["0x10", "1e2", "10.0", "+10", "0b11"]) {
      expect(policyInput({ ...emptyPolicyDraft, mode: "digest", interval: bad })).toBeNull();
    }
  });

  it("gates v2 hard-rule and v3 regex fields strictly by advertised hub capabilities", () => {
    expect(externalRuleCapabilitiesFromFeatures([])).toEqual({ rulesV2: false, rulesV3: false });
    expect(externalRuleCapabilitiesFromFeatures([CAP_EXTERNAL_SOURCE_RULES_V2])).toEqual({ rulesV2: true, rulesV3: false });
    expect(externalRuleCapabilitiesFromFeatures([CAP_EXTERNAL_SOURCE_RULES_V3])).toEqual({ rulesV2: true, rulesV3: true });

    const richDraft = {
      ...emptyPolicyDraft,
      mode: "realtime" as const,
      filter: "replace" as const,
      keywords: "review",
      chatKinds: ["group" as const],
      atMe: "true" as const,
      contentRegexes: "(?i)patch\\s+#\\d+",
      urlRegexes: "^https://git\\.example\\.com/.*/pull/\\d+",
      excludeKeywords: "draft",
      excludeContentRegexes: "(?i)\\bwip\\b",
      excludeUrlRegexes: "^https://sandbox\\.example\\.com/",
      silentRoute: "true" as const,
      priority: "25",
      targetMachine: "dev-1",
      targetSession: "sess-1",
    };

    // Legacy hub (neither v2 nor v3): must omit every v2/v3 field so RejectUnknownMembers(true) never returns 400.
    expect(policyInput(richDraft, { rulesV2: false, rulesV3: false })).toEqual({
      mode: "realtime",
      pre_filter: { keywords: ["review"] },
    });

    // Phase-1 hub (v2 only): sends hard-rule and basic exclude fields, strips v3 regex fields.
    expect(policyInput(richDraft, { rulesV2: true, rulesV3: false })).toEqual({
      mode: "realtime",
      silent_route: true,
      priority: 25,
      target_conversation: { machine_id: "dev-1", session_id: "sess-1" },
      pre_filter: {
        keywords: ["review"],
        chat_kinds: ["group"],
        at_me: true,
        exclude: { keywords: ["draft"] },
      },
    });

    // Phase-2 hub (v3): sends full v2 + v3 RE2 filter fields and round-trips through policyDraft.
    const full = policyInput(richDraft, { rulesV2: true, rulesV3: true });
    expect(full).toEqual({
      mode: "realtime",
      silent_route: true,
      priority: 25,
      target_conversation: { machine_id: "dev-1", session_id: "sess-1" },
      pre_filter: {
        keywords: ["review"],
        chat_kinds: ["group"],
        at_me: true,
        content_regexes: ["(?i)patch\\s+#\\d+"],
        url_regexes: ["^https://git\\.example\\.com/.*/pull/\\d+"],
        exclude: {
          keywords: ["draft"],
          content_regexes: ["(?i)\\bwip\\b"],
          url_regexes: ["^https://sandbox\\.example\\.com/"],
        },
      },
    });
    expect(policyDraft(full!)).toMatchObject({
      silentRoute: "true",
      priority: "25",
      targetMachine: "dev-1",
      targetSession: "sess-1",
      contentRegexes: "(?i)patch\\s+#\\d+",
      urlRegexes: "^https://git\\.example\\.com/.*/pull/\\d+",
      excludeContentRegexes: "(?i)\\bwip\\b",
      excludeUrlRegexes: "^https://sandbox\\.example\\.com/",
    });

    // Partial target_conversation or >16 regex patterns are rejected client-side.
    expect(policyInput({ ...emptyPolicyDraft, targetMachine: "dev-1" }, { rulesV2: true, rulesV3: true })).toBeNull();
    const tooMany = Array.from({ length: 17 }, (_, i) => `^p${i}$`).join("\n");
    expect(policyInput({ ...emptyPolicyDraft, filter: "replace", contentRegexes: tooMany }, { rulesV2: true, rulesV3: true })).toBeNull();
  });

  it("round-trips watch rules losslessly without dropping space, new_conversation, completed status, item refs, or config_version", () => {
    const existing: ExternalWatchRule = {
      id: externalRuleWatchID("wch_1"),
      title: "Original title",
      external_ref: {
        provider: "lark",
        channel: externalRuleChannelID("acct-1"),
        container: { kind: "chat", id: externalRuleRefID("oc_team_1") },
        item: { kind: "thread", id: externalRuleRefID("omt_9") },
      },
      pre_filter: {
        kinds: ["message"],
        chat_kinds: ["group", "thread"],
        at_me: true,
        keywords: ["release"],
        senders: ["alex"],
        mentions: ["oncall"],
        content_regexes: ["(?i)hotfix\\s+#\\d+"],
        url_regexes: ["^https://git\\.example\\.com/.*/pull/\\d+"],
        exclude: {
          chat_kinds: ["bot"],
          at_me: false,
          senders: ["ci-bot"],
          keywords: ["draft"],
          content_regexes: ["(?i)\\bwip\\b"],
          url_regexes: ["^https://sandbox\\.example\\.com/"],
        },
      },
      on_match: "wake",
      one_shot: true,
      instruction: "Review and summarize",
      machine_id: externalRuleMachineID("dev-1"),
      session_id: externalRuleSessionID("sess-1"),
      new_conversation: true,
      space: "space_ops",
      status: "completed",
      config_version: externalWatchConfigVersion("v1:abc123"),
      created_at: "2026-12-22T00:00:00Z",
      updated_at: "2026-12-22T00:00:00Z",
    };

    const draft = watchRuleDraft(existing);
    const updated = watchRuleWriteInput({ ...draft, title: "Updated title" }, { rulesV2: true, rulesV3: true });
    expect(updated).toEqual({
      title: "Updated title",
      external_ref: existing.external_ref,
      pre_filter: existing.pre_filter,
      on_match: "wake",
      one_shot: true,
      instruction: "Review and summarize",
      machine_id: "dev-1",
      session_id: "sess-1",
      new_conversation: true,
      space: "space_ops",
      status: "completed",
      expected_config_version: "v1:abc123",
    });
  });
});
