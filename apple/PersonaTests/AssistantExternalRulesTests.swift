import Foundation
import PersonaWire
import Testing
@testable import Persona

@Suite("Assistant External Rules Phase 2")
struct AssistantExternalRulesTests {
    @Test("Capabilities negotiation gates v2 and v3 fields strictly")
    func capabilityNegotiationAndSanitization() throws {
        let none = ExternalSourceRuleCapabilities(features: [])
        #expect(!none.rulesV2 && !none.rulesV3)

        let v2 = ExternalSourceRuleCapabilities(features: [ExternalSourceRuleCapabilities.v2Feature])
        #expect(v2.rulesV2 && !v2.rulesV3)

        let v3 = ExternalSourceRuleCapabilities(features: [ExternalSourceRuleCapabilities.v3Feature])
        #expect(v3.rulesV2 && v3.rulesV3)

        let full = ExternalRulePolicy(
            mode: .realtime,
            preFilter: ExternalRulePreFilter(
                chatKinds: [.group],
                atMe: true,
                keywords: ["review"],
                contentRegexes: ["(?i)patch\\s+#\\d+"],
                urlRegexes: ["^https://git\\.example\\.com/.*/pull/\\d+"],
                exclude: ExternalRulePreFilterExclude(
                    keywords: ["draft"],
                    contentRegexes: ["(?i)\\bwip\\b"]
                )
            ),
            silentRoute: true,
            priority: 20,
            targetConversation: ExternalRuleTargetConversation(
                machineId: ExternalRuleMachineID("dev-1"),
                sessionId: ExternalRuleSessionID("sess-1")
            )
        )

        // Legacy hub receives zero v2/v3 fields.
        let legacyData = try JSONEncoder().encode(full.sanitized(for: none))
        let legacyObj = try #require(JSONSerialization.jsonObject(with: legacyData) as? [String: Any])
        #expect(legacyObj["silent_route"] == nil)
        #expect(legacyObj["priority"] == nil)
        #expect(legacyObj["target_conversation"] == nil)
        let legacyFilter = try #require(legacyObj["pre_filter"] as? [String: Any])
        #expect(legacyFilter["chat_kinds"] == nil)
        #expect(legacyFilter["at_me"] == nil)
        #expect(legacyFilter["content_regexes"] == nil)
        #expect(legacyFilter["url_regexes"] == nil)
        #expect(legacyFilter["exclude"] == nil)

        // Phase-1 hub receives v2 fields but strips v3 regex fields.
        let v2Data = try JSONEncoder().encode(full.sanitized(for: v2))
        let v2Obj = try #require(JSONSerialization.jsonObject(with: v2Data) as? [String: Any])
        #expect(v2Obj["silent_route"] as? Bool == true)
        let v2Filter = try #require(v2Obj["pre_filter"] as? [String: Any])
        #expect(v2Filter["content_regexes"] == nil)
        #expect(v2Filter["url_regexes"] == nil)
        let v2Exclude = try #require(v2Filter["exclude"] as? [String: Any])
        #expect(v2Exclude["content_regexes"] == nil)
        #expect((v2Exclude["keywords"] as? [String]) == ["draft"])

        // Phase-2 hub receives full v2 + v3 regex fields.
        let v3Data = try JSONEncoder().encode(full.sanitized(for: v3))
        let v3Obj = try #require(JSONSerialization.jsonObject(with: v3Data) as? [String: Any])
        let v3Filter = try #require(v3Obj["pre_filter"] as? [String: Any])
        #expect((v3Filter["content_regexes"] as? [String]) == ["(?i)patch\\s+#\\d+"])
        #expect((v3Filter["url_regexes"] as? [String]) == ["^https://git\\.example\\.com/.*/pull/\\d+"])
    }

    @Test("ExternalWatchRuleWriteRequest never encodes unconfirmed-reply fields")
    func watchRuleWriteContract() throws {
        let req = ExternalWatchRuleWriteRequest(
            title: "PR Links",
            externalRef: ExternalRuleRef(
                provider: ExternalRuleProvider("lark"),
                container: ExternalRuleRefNode(kind: ExternalRuleRefKind("chat"), id: ExternalRuleRefID("oc_team_1"))
            ),
            preFilter: ExternalRulePreFilter(urlRegexes: ["^https://git\\.example\\.com/.*/pull/\\d+"]),
            onMatch: .wake,
            instruction: "Prepare summary"
        )
        let data = try JSONEncoder().encode(req)
        let obj = try #require(JSONSerialization.jsonObject(with: data) as? [String: Any])
        #expect(obj["ack_text"] == nil)
        #expect(obj["direct_allowed"] == nil)
        #expect(obj["on_match"] as? String == "wake")
    }

    @Test("Explicit reference draft supports channel, container, and item scopes without carrying stale items")
    func explicitReferenceHierarchy() throws {
        // 1. Create a Lark thread (item-level) watch rule from scratch.
        var larkDraft = ExternalWatchRuleDraft()
        larkDraft.reference.setProvider("lark")
        larkDraft.reference.channel = "acct-1"
        larkDraft.reference.setScope(.item)
        larkDraft.reference.setContainerID("oc_team_1")
        larkDraft.reference.itemID = "omt_thread_9"
        let larkReq = try #require(larkDraft.buildRequest(capabilities: ExternalSourceRuleCapabilities(rulesV2: true, rulesV3: true)))
        #expect(larkReq.externalRef == ExternalRuleRef(
            provider: ExternalRuleProvider("lark"),
            channel: ExternalRuleChannelID("acct-1"),
            container: ExternalRuleRefNode(kind: ExternalRuleRefKind("chat"), id: ExternalRuleRefID("oc_team_1")),
            item: ExternalRuleRefNode(kind: ExternalRuleRefKind("thread"), id: ExternalRuleRefID("omt_thread_9"))
        ))

        // 2. Changing container clears stale item ID so old thread cannot attach to new chat.
        larkDraft.reference.setContainerID("oc_team_2")
        #expect(larkDraft.reference.itemID.isEmpty)
        #expect(larkDraft.buildRequest(capabilities: ExternalSourceRuleCapabilities(rulesV2: true, rulesV3: true)) == nil)

        // Switching scope to container emits container-only ref without any item.
        larkDraft.reference.setScope(.container)
        let containerOnly = try #require(larkDraft.buildRequest(capabilities: ExternalSourceRuleCapabilities(rulesV2: true, rulesV3: true)))
        #expect(containerOnly.externalRef.container?.id == ExternalRuleRefID("oc_team_2"))
        #expect(containerOnly.externalRef.item == nil)

        // 3. GitHub PR and issue item scopes.
        var ghDraft = ExternalRuleRefDraft()
        ghDraft.setProvider("github")
        ghDraft.setScope(.item)
        ghDraft.setContainerID("org/repo")
        ghDraft.itemKind = "pull_request"
        ghDraft.itemID = "42"
        #expect(ghDraft.buildRef() == ExternalRuleRef(
            provider: ExternalRuleProvider("github"),
            container: ExternalRuleRefNode(kind: ExternalRuleRefKind("repository"), id: ExternalRuleRefID("org/repo")),
            item: ExternalRuleRefNode(kind: ExternalRuleRefKind("pull_request"), id: ExternalRuleRefID("42"))
        ))
        ghDraft.itemKind = "issue"
        ghDraft.itemID = "99"
        #expect(ghDraft.buildRef()?.item == ExternalRuleRefNode(kind: ExternalRuleRefKind("issue"), id: ExternalRuleRefID("99")))

        // 4. Mail supports mailbox/label containers and account-wide threads (no container), but requires channel.
        var mailDraft = ExternalRuleRefDraft()
        mailDraft.setProvider("mail")
        mailDraft.setScope(.item)
        mailDraft.itemID = "thr_mail_1"
        #expect(mailDraft.buildRef() == nil) // missing mail account channel
        mailDraft.channel = "mail-acct-1"
        #expect(mailDraft.itemID.isEmpty)
        mailDraft.itemID = "thr_mail_1"
        #expect(mailDraft.buildRef() == ExternalRuleRef(
            provider: ExternalRuleProvider("mail"),
            channel: ExternalRuleChannelID("mail-acct-1"),
            container: nil,
            item: ExternalRuleRefNode(kind: ExternalRuleRefKind("thread"), id: ExternalRuleRefID("thr_mail_1"))
        ))
        mailDraft.setScope(.container)
        mailDraft.containerKind = "label"
        mailDraft.setContainerID("VIP")
        #expect(mailDraft.buildRef() == ExternalRuleRef(
            provider: ExternalRuleProvider("mail"),
            channel: ExternalRuleChannelID("mail-acct-1"),
            container: ExternalRuleRefNode(kind: ExternalRuleRefKind("label"), id: ExternalRuleRefID("VIP")),
            item: nil
        ))
    }

    @Test("Source parent edits cannot reuse an item from the previous source")
    func changingSourceParentClearsItem() {
        var draft = ExternalRuleRefDraft(existing: nil)
        draft.setProvider("mail")
        draft.channel = "mail-a"
        draft.setScope(.item)
        draft.itemID = "thread-old"
        draft.containerID = "Inbox"
        #expect(draft.buildRef() == nil)
        draft.itemID = "thread-new"
        draft.containerKind = "label"
        #expect(draft.buildRef() == nil)
        draft.itemID = "thread-newer"
        draft.channel = "mail-b"
        #expect(draft.buildRef() == nil)
        draft.itemID = "thread-correct"
        #expect(draft.buildRef()?.item?.id.rawValue == "thread-correct")
    }

    @Test("Watch rule draft round-trips losslessly without dropping space, new_conversation, completed status, or filters")
    func watchRuleDraftLosslessRoundTrip() throws {
        let existing = ExternalWatchRule(
            id: ExternalRuleWatchID("wch_1"),
            title: "Original title",
            externalRef: ExternalRuleRef(
                provider: ExternalRuleProvider("mail"),
                channel: ExternalRuleChannelID("acct-1"),
                container: ExternalRuleRefNode(kind: ExternalRuleRefKind("label"), id: ExternalRuleRefID("INBOX")),
                item: ExternalRuleRefNode(kind: ExternalRuleRefKind("thread"), id: ExternalRuleRefID("thr_9"))
            ),
            preFilter: ExternalRulePreFilter(
                kinds: ["message"],
                chatKinds: [.group, .thread],
                atMe: true,
                senders: ["alex"],
                keywords: ["release"],
                contentRegexes: ["(?i)hotfix\\s+#\\d+"],
                urlRegexes: ["^https://git\\.example\\.com/.*/pull/\\d+"],
                mentions: ["oncall"],
                exclude: ExternalRulePreFilterExclude(
                    chatKinds: [.bot],
                    atMe: false,
                    senders: ["ci-bot"],
                    keywords: ["draft"],
                    contentRegexes: ["(?i)\\bwip\\b"],
                    urlRegexes: ["^https://sandbox\\.example\\.com/"]
                )
            ),
            onMatch: .wake,
            oneShot: true,
            instruction: "Review and summarize",
            machineId: ExternalRuleMachineID("dev-1"),
            sessionId: ExternalRuleSessionID("sess-1"),
            newConversation: true,
            space: "space_ops",
            status: .completed,
            configVersion: ExternalWatchConfigVersion("v1:abc123"),
            hasAckText: false,
            createdAt: "2026-12-22T00:00:00Z",
            updatedAt: "2026-12-22T00:00:00Z"
        )

        var draft = ExternalWatchRuleDraft(existing: existing)
        draft.title = "Updated title"
        let req = try #require(draft.buildRequest(capabilities: ExternalSourceRuleCapabilities(rulesV2: true, rulesV3: true)))
        #expect(req.title == "Updated title")
        #expect(req.externalRef == existing.externalRef)
        #expect(req.preFilter == existing.preFilter)
        #expect(req.onMatch == .wake)
        #expect(req.oneShot == true)
        #expect(req.instruction == "Review and summarize")
        #expect(req.machineId == ExternalRuleMachineID("dev-1"))
        #expect(req.sessionId == ExternalRuleSessionID("sess-1"))
        #expect(req.newConversation == true)
        #expect(req.space == "space_ops")
        #expect(req.status == .completed)
        #expect(req.expectedConfigVersion == ExternalWatchConfigVersion("v1:abc123"))
    }

    @Test("Dry-run draft supports item-level sources, mail account channels, event kind, and mentions")
    func dryRunDraftSupportsItemScope() throws {
        var draft = ExternalRuleDryRunDraft()
        draft.reference.setProvider("github")
        draft.reference.setScope(.item)
        draft.reference.setContainerID("org/repo")
        draft.reference.itemKind = "pull_request"
        draft.reference.itemID = "128"
        draft.eventKind = "review_requested"
        draft.mentionsText = "me\noncall"
        let req = try #require(draft.buildRequest())
        #expect(req.externalRef == ExternalRuleRef(
            provider: ExternalRuleProvider("github"),
            container: ExternalRuleRefNode(kind: ExternalRuleRefKind("repository"), id: ExternalRuleRefID("org/repo")),
            item: ExternalRuleRefNode(kind: ExternalRuleRefKind("pull_request"), id: ExternalRuleRefID("128"))
        ))
        #expect(req.kind == ExternalRuleEventKind("review_requested"))
        #expect(req.chatKind == nil)
        #expect(req.mentions == ["me", "oncall"])

        // Mismatch / incomplete item ref is rejected before sending.
        draft.reference.itemID = ""
        #expect(draft.buildRequest() == nil)
    }

    @Test("Dry-run response decodes winner, matched bindings, scoped policy, simulation notes, and closed filter reasons")
    func dryRunDecoding() throws {
        let json = """
        {
          "matched_hard_rules": [
            {
              "rule_kind": "binding",
              "binding_id": "bnd_1",
              "title": "Review Queue",
              "external_ref": {"provider": "lark", "container": {"kind": "chat", "id": "oc_1"}},
              "hard_rule": true,
              "forward_mode": "realtime",
              "action_role": "owner",
              "priority": 30,
              "silent_route": true,
              "matched": true,
              "winner": true,
              "reason": "matched"
            }
          ],
          "matched_bindings": [
            {
              "rule_kind": "binding",
              "binding_id": "bnd_classic",
              "title": "Release Tracker",
              "external_ref": {"provider": "lark", "container": {"kind": "chat", "id": "oc_1"}},
              "hard_rule": false,
              "forward_mode": "realtime",
              "action_role": "fyi",
              "matched": true,
              "reason": "matched"
            }
          ],
          "matched_scoped_policy": {
            "rule_kind": "scoped_policy",
            "external_ref": {"provider": "lark"},
            "hard_rule": false,
            "forward_mode": "realtime",
            "action_role": "fyi",
            "matched": true,
            "reason": "matched"
          },
          "winner": {
            "rule_kind": "binding",
            "binding_id": "bnd_1",
            "title": "Review Queue",
            "external_ref": {"provider": "lark", "container": {"kind": "chat", "id": "oc_1"}},
            "hard_rule": true,
            "priority": 30,
            "silent_route": true,
            "matched": true,
            "winner": true,
            "reason": "matched"
          },
          "silent_route": true,
          "matched_watches": [],
          "evaluated": [
            {
              "rule_kind": "binding",
              "binding_id": "bnd_2",
              "external_ref": {"provider": "lark"},
              "matched": false,
              "reason": "excluded_content_regex"
            },
            {
              "rule_kind": "scoped_policy",
              "external_ref": {"provider": "lark"},
              "matched": true,
              "reason": "matched"
            },
            {
              "rule_kind": "watch",
              "watch_id": "wch_2",
              "external_ref": {"provider": "lark"},
              "matched": false,
              "reason": "rule_inactive"
            }
          ],
          "simulation_notes": [
            "Read-only single-event simulation"
          ]
        }
        """
        let decoded = try JSONDecoder().decode(ExternalRuleDryRunResponse.self, from: Data(json.utf8))
        #expect(decoded.silentRoute == true)
        #expect(decoded.winner?.bindingId == ExternalRuleBindingID("bnd_1"))
        #expect(decoded.winner?.hardRule == true)
        #expect(decoded.matchedBindings?.count == 1)
        #expect(decoded.matchedScopedPolicy?.ruleKind == .scopedPolicy)
        #expect(decoded.simulationNotes == ["Read-only single-event simulation"])
        #expect(decoded.evaluated.first?.reason == .excludedContentRegex)
        #expect(decoded.evaluated.last?.reason == .ruleInactive)
    }
}
