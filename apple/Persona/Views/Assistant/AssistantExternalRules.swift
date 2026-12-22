import Foundation
import PersonaWire

/// Hub-negotiated external source routing rule capabilities advertised in manager hello.
nonisolated struct ExternalSourceRuleCapabilities: Equatable, Sendable {
    static let v2Feature = "external_source_rules_v2"
    static let v3Feature = "external_source_rules_v3"

    let rulesV2: Bool
    let rulesV3: Bool

    init(rulesV2: Bool, rulesV3: Bool) {
        self.rulesV2 = rulesV2 || rulesV3
        self.rulesV3 = rulesV3
    }

    init(features: Set<String>) {
        let v3 = features.contains(Self.v3Feature)
        self.init(rulesV2: v3 || features.contains(Self.v2Feature), rulesV3: v3)
    }
}

extension ExternalRulePreFilterExclude {
    nonisolated var isEmpty: Bool {
        (chatKinds?.isEmpty ?? true) && atMe == nil && (senders?.isEmpty ?? true) &&
            (keywords?.isEmpty ?? true) && (contentRegexes?.isEmpty ?? true) && (urlRegexes?.isEmpty ?? true)
    }

    /// Strips fields not supported by the connected hub so strict JSON decoding never fails with 400.
    nonisolated func sanitized(for capabilities: ExternalSourceRuleCapabilities) -> ExternalRulePreFilterExclude? {
        guard capabilities.rulesV2 else { return nil }
        let out = ExternalRulePreFilterExclude(
            chatKinds: chatKinds?.isEmpty == false ? chatKinds : nil,
            atMe: atMe,
            senders: senders?.isEmpty == false ? senders : nil,
            keywords: keywords?.isEmpty == false ? keywords : nil,
            contentRegexes: capabilities.rulesV3 && contentRegexes?.isEmpty == false ? contentRegexes : nil,
            urlRegexes: capabilities.rulesV3 && urlRegexes?.isEmpty == false ? urlRegexes : nil
        )
        return out.isEmpty ? nil : out
    }
}

extension ExternalRulePreFilter {
    /// Strips fields not supported by the connected hub so strict JSON decoding never fails with 400.
    nonisolated func sanitized(for capabilities: ExternalSourceRuleCapabilities) -> ExternalRulePreFilter {
        ExternalRulePreFilter(
            kinds: kinds?.isEmpty == false ? kinds : nil,
            chatKinds: capabilities.rulesV2 && chatKinds?.isEmpty == false ? chatKinds : nil,
            atMe: capabilities.rulesV2 ? atMe : nil,
            senders: senders?.isEmpty == false ? senders : nil,
            keywords: keywords?.isEmpty == false ? keywords : nil,
            contentRegexes: capabilities.rulesV3 && contentRegexes?.isEmpty == false ? contentRegexes : nil,
            urlRegexes: capabilities.rulesV3 && urlRegexes?.isEmpty == false ? urlRegexes : nil,
            mentions: mentions?.isEmpty == false ? mentions : nil,
            exclude: exclude?.sanitized(for: capabilities)
        )
    }
}

extension ExternalRulePolicy {
    /// Strips fields not supported by the connected hub so strict JSON decoding never fails with 400.
    nonisolated func sanitized(for capabilities: ExternalSourceRuleCapabilities) -> ExternalRulePolicy {
        ExternalRulePolicy(
            mode: mode,
            digestIntervalMinutes: digestIntervalMinutes,
            deliveryRoute: deliveryRoute,
            actionRole: actionRole,
            newItemPolicy: newItemPolicy,
            preFilter: preFilter?.sanitized(for: capabilities),
            silentRoute: capabilities.rulesV2 ? silentRoute : nil,
            priority: capabilities.rulesV2 ? priority : nil,
            targetConversation: capabilities.rulesV2 ? targetConversation : nil
        )
    }
}

extension ExternalWatchRuleWriteRequest {
    nonisolated func sanitized(for capabilities: ExternalSourceRuleCapabilities) -> ExternalWatchRuleWriteRequest {
        var copy = self
        copy.preFilter = preFilter.sanitized(for: capabilities)
        return copy
    }
}

/// Explicit source hierarchy matching Web `ReferenceScope` and the Go external-reference model.
nonisolated enum ExternalRuleReferenceScope: String, CaseIterable, Equatable, Sendable {
    case channel
    case container
    case item
}

/// Explicit editable external source reference without hidden preserved fields.
/// Supports channel, container (chat, repository, mailbox/label, source), and item
/// (Lark thread, GitHub pull_request/issue, Mail thread, subscription item) scopes.
nonisolated struct ExternalRuleRefDraft: Equatable, Sendable {
    private(set) var provider: String
    var channel: String {
        didSet {
            if Self.scopeKey(channel) != Self.scopeKey(oldValue) {
                containerID = ""
                itemID = ""
            }
        }
    }
    var scope: ExternalRuleReferenceScope
    var containerKind: String {
        didSet {
            if Self.scopeKey(containerKind).lowercased() != Self.scopeKey(oldValue).lowercased() {
                itemID = ""
            }
        }
    }
    var containerID: String {
        didSet {
            if Self.scopeKey(containerID) != Self.scopeKey(oldValue) {
                itemID = ""
            }
        }
    }
    var itemKind: String
    var itemID: String

    init(existing: ExternalRuleRef? = nil) {
        let normalizedProvider = Self.canonicalProvider(existing?.provider.rawValue ?? "lark")
        provider = normalizedProvider
        channel = existing?.channel?.rawValue ?? ""
        if existing?.item != nil {
            scope = .item
        } else if existing?.container != nil {
            scope = .container
        } else {
            scope = .channel
        }
        containerKind = existing?.container?.kind.rawValue.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
            ?? Self.defaultContainerKind(for: normalizedProvider)
        containerID = existing?.container?.id.rawValue ?? ""
        itemKind = existing?.item?.kind.rawValue.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
            ?? Self.defaultItemKind(for: normalizedProvider)
        itemID = existing?.item?.id.rawValue ?? ""
    }

    static func canonicalProvider(_ raw: String) -> String {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        switch trimmed {
        case "feishu": return "lark"
        case "email": return "mail"
        case "": return "lark"
        default: return trimmed
        }
    }

    static func containerKinds(for provider: String) -> [String] {
        switch canonicalProvider(provider) {
        case "github": ["repository"]
        case "lark": ["chat"]
        case "mail": ["mailbox", "label"]
        default: []
        }
    }

    static func defaultContainerKind(for provider: String) -> String {
        let canonical = canonicalProvider(provider)
        if let first = containerKinds(for: canonical).first {
            return first
        }
        return canonical == "subscription" ? "source" : ""
    }

    static func itemKinds(for provider: String) -> [String] {
        switch canonicalProvider(provider) {
        case "github": ["pull_request", "issue"]
        case "lark", "mail": ["thread"]
        default: []
        }
    }

    static func defaultItemKind(for provider: String) -> String {
        let canonical = canonicalProvider(provider)
        if let first = itemKinds(for: canonical).first {
            return first
        }
        return canonical == "subscription" ? "item" : ""
    }

    mutating func setProvider(_ nextRaw: String) {
        let next = Self.canonicalProvider(nextRaw)
        guard next != provider else { return }
        provider = next
        let allowedContainers = Self.containerKinds(for: next)
        if !allowedContainers.contains(containerKind) {
            containerKind = Self.defaultContainerKind(for: next)
        }
        let allowedItems = Self.itemKinds(for: next)
        if !allowedItems.contains(itemKind) {
            itemKind = Self.defaultItemKind(for: next)
        }
        // An account and its descendants only identify a source on this provider.
        channel = ""
        containerID = ""
        itemID = ""
    }

    mutating func setScope(_ next: ExternalRuleReferenceScope) {
        guard next != scope else { return }
        scope = next
        if scope == .channel {
            containerID = ""
            itemID = ""
        } else if scope == .container {
            itemID = ""
        }
    }

    private static func scopeKey(_ value: String) -> String {
        value.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    mutating func setContainerID(_ next: String) {
        containerID = next
    }

    func buildRef() -> ExternalRuleRef? {
        let canonical = Self.canonicalProvider(provider)
        guard Self.validSlug(canonical) else { return nil }
        let trimmedChannel = ExternalWatchRuleDraft.trimmed(channel)
        if canonical == "mail" && trimmedChannel == nil {
            return nil
        }
        if let trimmedChannel, !Self.validText(trimmedChannel, maxBytes: 512) {
            return nil
        }
        let baseRef = ExternalRuleRef(
            provider: ExternalRuleProvider(canonical),
            channel: trimmedChannel.map { ExternalRuleChannelID($0) }
        )
        if scope == .channel {
            return baseRef
        }

        let trimmedContainerKind = containerKind.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let trimmedContainerID = ExternalWatchRuleDraft.trimmed(containerID)
        let allowedContainers = Self.containerKinds(for: canonical)
        var containerNode: ExternalRuleRefNode?
        if let trimmedContainerID {
            guard Self.validSlug(trimmedContainerKind),
                  Self.validText(trimmedContainerID, maxBytes: 512),
                  (allowedContainers.isEmpty || allowedContainers.contains(trimmedContainerKind))
            else {
                return nil
            }
            containerNode = ExternalRuleRefNode(
                kind: ExternalRuleRefKind(trimmedContainerKind),
                id: ExternalRuleRefID(trimmedContainerID)
            )
        } else if canonical != "mail" || scope == .container {
            return nil
        }

        if scope == .container {
            return ExternalRuleRef(
                provider: baseRef.provider,
                channel: baseRef.channel,
                container: containerNode,
                item: nil
            )
        }

        let trimmedItemKind = itemKind.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard let trimmedItemID = ExternalWatchRuleDraft.trimmed(itemID) else {
            return nil
        }
        let allowedItems = Self.itemKinds(for: canonical)
        guard Self.validSlug(trimmedItemKind),
              Self.validText(trimmedItemID, maxBytes: 512),
              (allowedItems.isEmpty || allowedItems.contains(trimmedItemKind))
        else {
            return nil
        }
        return ExternalRuleRef(
            provider: baseRef.provider,
            channel: baseRef.channel,
            container: containerNode,
            item: ExternalRuleRefNode(
                kind: ExternalRuleRefKind(trimmedItemKind),
                id: ExternalRuleRefID(trimmedItemID)
            )
        )
    }

    private static func validSlug(_ value: String) -> Bool {
        guard !value.isEmpty, value.utf8.count <= 64 else { return false }
        var isFirst = true
        for scalar in value.unicodeScalars {
            let ok: Bool
            if isFirst {
                ok = (scalar >= "a" && scalar <= "z") || (scalar >= "0" && scalar <= "9")
                isFirst = false
            } else {
                ok = (scalar >= "a" && scalar <= "z") || (scalar >= "0" && scalar <= "9")
                    || scalar == "." || scalar == "_" || scalar == "-"
            }
            if !ok { return false }
        }
        return true
    }

    private static func validText(_ value: String, maxBytes: Int) -> Bool {
        guard !value.isEmpty, value.utf8.count <= maxBytes else { return false }
        return !value.unicodeScalars.contains { CharacterSet.controlCharacters.contains($0) }
    }
}

/// Lossless editable state for creating or updating a deterministic watch rule via REST.
/// Preserves space, new_conversation, completed status, explicit channel/container/item refs,
/// expected_config_version, and all v1/v2/v3 pre_filter fields across edit round-trips.
nonisolated struct ExternalWatchRuleDraft: Equatable, Sendable {
    var title: String
    var reference: ExternalRuleRefDraft
    var onMatch: ExternalWatchRuleAction
    var oneShot: Bool
    var instruction: String
    var machineID: String
    var sessionID: String
    var newConversation: Bool
    var space: String?
    var status: ExternalWatchRuleStatus
    var expectedConfigVersion: ExternalWatchConfigVersion?
    var hasAckText: Bool

    var kindsText: String
    var keywordsText: String
    var sendersText: String
    var mentionsText: String
    var contentPatternsText: String
    var urlPatternsText: String
    var selectedChatKinds: Set<ExternalRuleChatKind>
    var atMeChoice: String

    var excludeChatKinds: Set<ExternalRuleChatKind>
    var excludeAtMeChoice: String
    var excludeSendersText: String
    var excludeKeywordsText: String
    var excludeContentPatternsText: String
    var excludeURLPatternsText: String

    init(existing: ExternalWatchRule? = nil) {
        title = existing?.title ?? ""
        reference = ExternalRuleRefDraft(existing: existing?.externalRef)
        onMatch = existing?.onMatch ?? .notify
        oneShot = existing?.oneShot ?? false
        instruction = existing?.instruction ?? ""
        machineID = existing?.machineId?.rawValue ?? ""
        sessionID = existing?.sessionId?.rawValue ?? ""
        newConversation = existing?.newConversation ?? false
        space = existing?.space
        status = existing?.status ?? .active
        expectedConfigVersion = existing?.configVersion
        hasAckText = existing?.hasAckText ?? false

        kindsText = existing?.preFilter.kinds?.joined(separator: "\n") ?? ""
        keywordsText = existing?.preFilter.keywords?.joined(separator: "\n") ?? ""
        sendersText = existing?.preFilter.senders?.joined(separator: "\n") ?? ""
        mentionsText = existing?.preFilter.mentions?.joined(separator: "\n") ?? ""
        contentPatternsText = existing?.preFilter.contentRegexes?.joined(separator: "\n") ?? ""
        urlPatternsText = existing?.preFilter.urlRegexes?.joined(separator: "\n") ?? ""
        selectedChatKinds = Set(existing?.preFilter.chatKinds ?? [])
        atMeChoice = Self.triBoolString(existing?.preFilter.atMe)

        excludeChatKinds = Set(existing?.preFilter.exclude?.chatKinds ?? [])
        excludeAtMeChoice = Self.triBoolString(existing?.preFilter.exclude?.atMe)
        excludeSendersText = existing?.preFilter.exclude?.senders?.joined(separator: "\n") ?? ""
        excludeKeywordsText = existing?.preFilter.exclude?.keywords?.joined(separator: "\n") ?? ""
        excludeContentPatternsText = existing?.preFilter.exclude?.contentRegexes?.joined(separator: "\n") ?? ""
        excludeURLPatternsText = existing?.preFilter.exclude?.urlRegexes?.joined(separator: "\n") ?? ""
    }

    func buildRequest(capabilities: ExternalSourceRuleCapabilities) -> ExternalWatchRuleWriteRequest? {
        guard let ref = reference.buildRef() else { return nil }
        let orderedChatKinds = ExternalRuleChatKind.all.filter { selectedChatKinds.contains($0) }
        let orderedExcludeChatKinds = ExternalRuleChatKind.all.filter { excludeChatKinds.contains($0) }
        let exclude = ExternalRulePreFilterExclude(
            chatKinds: orderedExcludeChatKinds.isEmpty ? nil : orderedExcludeChatKinds,
            atMe: Self.parseTriBool(excludeAtMeChoice),
            senders: Self.splitLines(excludeSendersText),
            keywords: Self.splitLines(excludeKeywordsText),
            contentRegexes: Self.splitLines(excludeContentPatternsText),
            urlRegexes: Self.splitLines(excludeURLPatternsText)
        ).sanitized(for: capabilities)
        let filter = ExternalRulePreFilter(
            kinds: Self.splitLines(kindsText),
            chatKinds: orderedChatKinds.isEmpty ? nil : orderedChatKinds,
            atMe: Self.parseTriBool(atMeChoice),
            senders: Self.splitLines(sendersText),
            keywords: Self.splitLines(keywordsText),
            contentRegexes: Self.splitLines(contentPatternsText),
            urlRegexes: Self.splitLines(urlPatternsText),
            mentions: Self.splitLines(mentionsText),
            exclude: exclude
        ).sanitized(for: capabilities)
        let trimmedSpace = space.flatMap(Self.trimmed)
        return ExternalWatchRuleWriteRequest(
            title: Self.trimmed(title),
            externalRef: ref,
            preFilter: filter,
            onMatch: onMatch,
            oneShot: oneShot ? true : nil,
            instruction: Self.trimmed(instruction),
            machineId: Self.trimmed(machineID).map { ExternalRuleMachineID($0) },
            sessionId: Self.trimmed(sessionID).map { ExternalRuleSessionID($0) },
            newConversation: newConversation ? true : nil,
            space: trimmedSpace,
            status: status,
            expectedConfigVersion: expectedConfigVersion
        )
    }

    static func trimmed(_ raw: String) -> String? {
        let s = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        return s.isEmpty ? nil : s
    }

    static func splitLines(_ raw: String) -> [String]? {
        let items = raw.components(separatedBy: .newlines)
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }
        return items.isEmpty ? nil : items
    }

    static func triBoolString(_ value: Bool?) -> String {
        guard let value else { return "" }
        return value ? "true" : "false"
    }

    static func parseTriBool(_ raw: String) -> Bool? {
        switch raw {
        case "true": true
        case "false": false
        default: nil
        }
    }
}

/// Editable state for the read-only dry-run sheet, supporting full channel/container/item
/// source references, event kind, and mentions to match production evaluation semantics.
nonisolated struct ExternalRuleDryRunDraft: Equatable, Sendable {
    var reference = ExternalRuleRefDraft()
    var eventKind = ""
    var sampleTitle = ""
    var sampleBody = ""
    var replyPreview = ""
    var threadRootPreview = ""
    var recentContextText = ""
    var urlsText = ""
    var sendersText = ""
    var mentionsText = ""
    var chatKind: ExternalRuleChatKind? = nil
    var atMe = false

    func buildRequest() -> ExternalRuleDryRunRequest? {
        guard let ref = reference.buildRef() else { return nil }
        let urls = ExternalWatchRuleDraft.splitLines(urlsText)
        let body = ExternalWatchRuleDraft.trimmed(sampleBody)
        return ExternalRuleDryRunRequest(
            externalRef: ref,
            title: ExternalWatchRuleDraft.trimmed(sampleTitle),
            summary: body,
            body: body,
            replyPreview: ExternalWatchRuleDraft.trimmed(replyPreview),
            threadRootPreview: ExternalWatchRuleDraft.trimmed(threadRootPreview),
            recentContext: ExternalWatchRuleDraft.splitLines(recentContextText),
            url: urls?.first,
            urls: urls,
            kind: ExternalWatchRuleDraft.trimmed(eventKind).map { ExternalRuleEventKind($0) },
            chatKind: chatKind,
            atMe: atMe ? true : nil,
            senders: ExternalWatchRuleDraft.splitLines(sendersText),
            mentions: ExternalWatchRuleDraft.splitLines(mentionsText)
        )
    }
}

enum ExternalRuleCopy {
    static func referenceScope(_ scope: ExternalRuleReferenceScope) -> String {
        switch scope {
        case .channel: String(localized: "Account or service [External Rules]")
        case .container: String(localized: "Chat, repository, or mailbox [External Rules]")
        case .item: String(localized: "Thread, PR, or issue [External Rules]")
        }
    }

    static func refNodeKind(_ kind: String) -> String {
        switch kind {
        case "chat": String(localized: "Chat [External Rules]")
        case "repository": String(localized: "Repository [External Rules]")
        case "mailbox": String(localized: "Mailbox [External Rules]")
        case "label": String(localized: "Label [External Rules]")
        case "source": String(localized: "Source [External Rules]")
        case "thread": String(localized: "Thread [External Rules]")
        case "pull_request": String(localized: "Pull request [External Rules]")
        case "issue": String(localized: "Issue [External Rules]")
        case "item": String(localized: "Item [External Rules]")
        default: kind
        }
    }

    static func dryRunRuleKind(_ kind: ExternalDryRunRuleKind) -> String {
        switch kind {
        case .binding: String(localized: "Routing rule [External Rules]")
        case .scopedPolicy: String(localized: "Scoped policy [External Rules]")
        case .watch: String(localized: "Watch rule [External Rules]")
        case .unknown(let raw): raw
        }
    }

    static func chatKind(_ kind: ExternalRuleChatKind) -> String {
        switch kind {
        case .direct: String(localized: "Direct message [External Rules]")
        case .group: String(localized: "Group [External Rules]")
        case .thread: String(localized: "Thread [External Rules]")
        case .channel: String(localized: "Channel [External Rules]")
        case .bot: String(localized: "Bot [External Rules]")
        case .unknown(let raw): raw
        }
    }

    static func filterReason(_ reason: ExternalFilterReason) -> String {
        switch reason {
        case .matched: String(localized: "Matched [External Rules]")
        case .excludedChatKind: String(localized: "Excluded by chat type [External Rules]")
        case .excludedAtMe: String(localized: "Excluded by @me condition [External Rules]")
        case .excludedSender: String(localized: "Excluded by sender [External Rules]")
        case .excludedKeyword: String(localized: "Excluded by keyword [External Rules]")
        case .excludedContentRegex: String(localized: "Excluded by content pattern [External Rules]")
        case .excludedUrlRegex: String(localized: "Excluded by link pattern [External Rules]")
        case .kindMismatch: String(localized: "Event kind did not match [External Rules]")
        case .chatKindMismatch: String(localized: "Chat type did not match [External Rules]")
        case .atMeMismatch: String(localized: "@me condition did not match [External Rules]")
        case .senderMismatch: String(localized: "Sender did not match [External Rules]")
        case .mentionMismatch: String(localized: "Mention did not match [External Rules]")
        case .keywordMismatch: String(localized: "Keyword did not match [External Rules]")
        case .contentRegexMismatch: String(localized: "Content pattern did not match [External Rules]")
        case .urlRegexMismatch: String(localized: "Link pattern did not match [External Rules]")
        case .unattributedMetadata: String(localized: "Skipped: sender or mention not attributed [External Rules]")
        case .unattributedBody: String(localized: "Skipped: message text not attributed [External Rules]")
        case .modeNotImmediate: String(localized: "Forwarding mode is inactive [External Rules]")
        case .noTargetConversation: String(localized: "No active destination [External Rules]")
        case .ruleInactive: String(localized: "Rule is paused or completed [External Rules]")
        case .unknown(let raw): raw
        }
    }
}

extension APIClient {
    func externalWatchRules() async throws -> ExternalWatchRuleListResponse {
        try await get("/api/v1/assistant/external-watches", as: ExternalWatchRuleListResponse.self)
    }

    func createExternalWatchRule(
        _ input: ExternalWatchRuleWriteRequest,
        capabilities: ExternalSourceRuleCapabilities
    ) async throws -> ExternalWatchRule {
        try await post("/api/v1/assistant/external-watches", body: input.sanitized(for: capabilities), as: ExternalWatchRuleResponse.self).watch
    }

    func updateExternalWatchRule(
        _ id: String,
        input: ExternalWatchRuleWriteRequest,
        capabilities: ExternalSourceRuleCapabilities
    ) async throws -> ExternalWatchRule {
        let encoded = id.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed.subtracting(CharacterSet(charactersIn: "/?#"))) ?? id
        return try await put("/api/v1/assistant/external-watches/\(encoded)", body: input.sanitized(for: capabilities), as: ExternalWatchRuleResponse.self).watch
    }

    func deleteExternalWatchRule(_ id: String) async throws {
        let encoded = id.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed.subtracting(CharacterSet(charactersIn: "/?#"))) ?? id
        try await delete("/api/v1/assistant/external-watches/\(encoded)")
    }

    func dryRunExternalRules(_ input: ExternalRuleDryRunRequest) async throws -> ExternalRuleDryRunResponse {
        try await post("/api/v1/assistant/external-watches/dry-run", body: input, as: ExternalRuleDryRunResponse.self)
    }
}
