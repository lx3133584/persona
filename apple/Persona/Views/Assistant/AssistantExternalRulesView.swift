import PersonaWire
import SwiftUI

/// Explicit channel / container / item reference editor shared by the watch rule editor and dry-run sheet.
private struct ExternalRuleRefFieldsView: View {
    @Binding var reference: ExternalRuleRefDraft

    var body: some View {
        Picker(
            String(localized: "Service [External Rules]"),
            selection: Binding(
                get: { reference.provider },
                set: { reference.setProvider($0) }
            )
        ) {
            Text(String(localized: "Lark / Feishu [External Rules]")).tag("lark")
            Text(String(localized: "GitHub [External Rules]")).tag("github")
            Text(String(localized: "Mail [External Rules]")).tag("mail")
            Text(String(localized: "Subscriptions [External Rules]")).tag("subscription")
        }

        Picker(
            String(localized: "Scope [External Rules]"),
            selection: Binding(
                get: { reference.scope },
                set: { reference.setScope($0) }
            )
        ) {
            ForEach(ExternalRuleReferenceScope.allCases, id: \.self) { scope in
                Text(ExternalRuleCopy.referenceScope(scope)).tag(scope)
            }
        }

        TextField(
            reference.provider == "mail"
                ? String(localized: "Mail account ID (required) [External Rules]")
                : String(localized: "Account or connection ID [External Rules]"),
            text: $reference.channel
        )

        if reference.scope != .channel {
            let allowedContainerKinds = ExternalRuleRefDraft.containerKinds(for: reference.provider)
            if allowedContainerKinds.count > 1 {
                Picker(String(localized: "Container type [External Rules]"), selection: $reference.containerKind) {
                    ForEach(allowedContainerKinds, id: \.self) { kind in
                        Text(ExternalRuleCopy.refNodeKind(kind)).tag(kind)
                    }
                }
            } else if allowedContainerKinds.isEmpty {
                TextField(String(localized: "Container type [External Rules]"), text: $reference.containerKind)
            }

            TextField(
                reference.provider == "mail" && reference.scope == .item
                    ? String(localized: "Mailbox or label ID (optional) [External Rules]")
                    : String(localized: "Chat, repository, or mailbox ID [External Rules]"),
                text: Binding(
                    get: { reference.containerID },
                    set: { reference.setContainerID($0) }
                )
            )
        }

        if reference.scope == .item {
            let allowedItemKinds = ExternalRuleRefDraft.itemKinds(for: reference.provider)
            if allowedItemKinds.count > 1 {
                Picker(String(localized: "Item type [External Rules]"), selection: $reference.itemKind) {
                    ForEach(allowedItemKinds, id: \.self) { kind in
                        Text(ExternalRuleCopy.refNodeKind(kind)).tag(kind)
                    }
                }
            } else if allowedItemKinds.isEmpty {
                TextField(String(localized: "Item type [External Rules]"), text: $reference.itemKind)
            }

            TextField(String(localized: "Thread, PR, or issue ID [External Rules]"), text: $reference.itemID)
        }
    }
}

/// Sheet to create or edit a deterministic watch rule via /api/v1/assistant/external-watches.
/// Shown only when the connected hub advertises `external_source_rules_v3`.
struct ExternalWatchRuleEditorSheet: View {
    @Environment(\.dismiss) private var dismiss
    let capabilities: ExternalSourceRuleCapabilities
    let existing: ExternalWatchRule?
    let onSave: (ExternalWatchRuleWriteRequest, String?) async throws -> Void

    @State private var draft: ExternalWatchRuleDraft
    @State private var saving = false
    @State private var errorMessage: String?

    init(
        capabilities: ExternalSourceRuleCapabilities,
        existing: ExternalWatchRule? = nil,
        onSave: @escaping (ExternalWatchRuleWriteRequest, String?) async throws -> Void
    ) {
        self.capabilities = capabilities
        self.existing = existing
        self.onSave = onSave
        _draft = State(initialValue: ExternalWatchRuleDraft(existing: existing))
    }

    private var ackImmutable: Bool { draft.hasAckText }
    private var canSubmit: Bool { !saving && !ackImmutable && draft.reference.buildRef() != nil }

    var body: some View {
        NavigationStack {
            Form {
                if ackImmutable {
                    Section {
                        Text(String(localized: "This rule has an approved auto-reply receipt and cannot be edited here. Delete and recreate it if its matching scope needs to change. [External Rules]"))
                            .font(Theme.Font.secondary)
                            .foregroundStyle(.secondary)
                    }
                }

                Section(String(localized: "Source [External Rules]")) {
                    TextField(String(localized: "Rule name [External Rules]"), text: $draft.title)
                    ExternalRuleRefFieldsView(reference: $draft.reference)
                }
                .disabled(ackImmutable)

                Section(String(localized: "When matched [External Rules]")) {
                    Picker(String(localized: "Action [External Rules]"), selection: $draft.onMatch) {
                        Text(String(localized: "Notify me [External Rules]")).tag(ExternalWatchRuleAction.notify)
                        Text(String(localized: "Wake conversation [External Rules]")).tag(ExternalWatchRuleAction.wake)
                    }
                    Toggle(String(localized: "Match once [External Rules]"), isOn: $draft.oneShot)
                    Picker(String(localized: "Status [External Rules]"), selection: $draft.status) {
                        Text(String(localized: "Active [External Rules]")).tag(ExternalWatchRuleStatus.active)
                        Text(String(localized: "Paused [External Rules]")).tag(ExternalWatchRuleStatus.paused)
                        if existing?.status == .completed {
                            Text(String(localized: "Completed [External Rules]")).tag(ExternalWatchRuleStatus.completed)
                        }
                    }
                    if draft.onMatch == .wake {
                        TextField(String(localized: "Follow-up note [External Rules]"), text: $draft.instruction, axis: .vertical)
                        Toggle(String(localized: "Start a new conversation on match [External Rules]"), isOn: $draft.newConversation)
                        TextField(String(localized: "Target computer [External Rules]"), text: $draft.machineID)
                        TextField(String(localized: "Target conversation [External Rules]"), text: $draft.sessionID)
                    }
                }
                .disabled(ackImmutable)

                Section(String(localized: "Filters [External Rules]")) {
                    TextField(String(localized: "Event kinds (one per line) [External Rules]"), text: $draft.kindsText, axis: .vertical)
                    TextField(String(localized: "Keywords (one per line) [External Rules]"), text: $draft.keywordsText, axis: .vertical)
                    TextField(String(localized: "Senders (one per line) [External Rules]"), text: $draft.sendersText, axis: .vertical)
                    TextField(String(localized: "Mentions (one per line) [External Rules]"), text: $draft.mentionsText, axis: .vertical)
                    if capabilities.rulesV2 {
                        Picker(String(localized: "Direct @me [External Rules]"), selection: $draft.atMeChoice) {
                            Text(String(localized: "Any [External Rules]")).tag("")
                            Text(String(localized: "Mentioned directly [External Rules]")).tag("true")
                            Text(String(localized: "Not mentioned directly [External Rules]")).tag("false")
                        }
                        ForEach(ExternalRuleChatKind.all, id: \.self) { kind in
                            Toggle(ExternalRuleCopy.chatKind(kind), isOn: Binding(
                                get: { draft.selectedChatKinds.contains(kind) },
                                set: { enabled in
                                    if enabled { draft.selectedChatKinds.insert(kind) } else { draft.selectedChatKinds.remove(kind) }
                                }
                            ))
                        }
                    }
                    if capabilities.rulesV3 {
                        TextField(String(localized: "Content patterns (one per line) [External Rules]"), text: $draft.contentPatternsText, axis: .vertical)
                        TextField(String(localized: "Link patterns (one per line) [External Rules]"), text: $draft.urlPatternsText, axis: .vertical)
                    }
                }
                .disabled(ackImmutable)

                if capabilities.rulesV2 {
                    Section(String(localized: "Exclusions [External Rules]")) {
                        Picker(String(localized: "Exclude direct @me [External Rules]"), selection: $draft.excludeAtMeChoice) {
                            Text(String(localized: "Any [External Rules]")).tag("")
                            Text(String(localized: "Mentioned directly [External Rules]")).tag("true")
                            Text(String(localized: "Not mentioned directly [External Rules]")).tag("false")
                        }
                        TextField(String(localized: "Exclude senders [External Rules]"), text: $draft.excludeSendersText, axis: .vertical)
                        TextField(String(localized: "Exclude keywords [External Rules]"), text: $draft.excludeKeywordsText, axis: .vertical)
                        if capabilities.rulesV3 {
                            TextField(String(localized: "Exclude content patterns [External Rules]"), text: $draft.excludeContentPatternsText, axis: .vertical)
                            TextField(String(localized: "Exclude link patterns [External Rules]"), text: $draft.excludeURLPatternsText, axis: .vertical)
                        }
                    }
                    .disabled(ackImmutable)

                    Section(String(localized: "Exclude chat types [External Rules]")) {
                        ForEach(ExternalRuleChatKind.all, id: \.self) { kind in
                            Toggle(ExternalRuleCopy.chatKind(kind), isOn: Binding(
                                get: { draft.excludeChatKinds.contains(kind) },
                                set: { enabled in
                                    if enabled { draft.excludeChatKinds.insert(kind) } else { draft.excludeChatKinds.remove(kind) }
                                }
                            ))
                        }
                    }
                    .disabled(ackImmutable)
                }

                if let errorMessage {
                    Section {
                        Text(errorMessage)
                            .font(Theme.Font.secondary)
                            .foregroundStyle(Theme.danger)
                    }
                }
            }
            .navigationTitle(existing == nil ? String(localized: "Add watch rule [External Rules]") : String(localized: "Edit watch rule [External Rules]"))
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button(String(localized: "Cancel")) { dismiss() }
                        .disabled(saving)
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button(String(localized: "Save")) {
                        Task { await submit() }
                    }
                    .disabled(!canSubmit)
                }
            }
        }
    }

    private func submit() async {
        guard !ackImmutable, let request = draft.buildRequest(capabilities: capabilities) else { return }
        saving = true
        errorMessage = nil
        defer { saving = false }
        do {
            try await onSave(request, existing?.id.rawValue)
            dismiss()
        } catch {
            errorMessage = error.shown ?? String(localized: "Couldn't save watch rule [External Rules]")
        }
    }
}

/// Read-only dry-run sheet to test saved routing and watch rules against a sample update.
struct ExternalRuleDryRunSheet: View {
    @Environment(\.dismiss) private var dismiss
    let runDryRun: (ExternalRuleDryRunRequest) async throws -> ExternalRuleDryRunResponse

    @State private var draft = ExternalRuleDryRunDraft()
    @State private var running = false
    @State private var errorMessage: String?
    @State private var result: ExternalRuleDryRunResponse?

    private var canRun: Bool { !running && draft.reference.buildRef() != nil }

    var body: some View {
        NavigationStack {
            Form {
                Section(String(localized: "Sample update [External Rules]")) {
                    ExternalRuleRefFieldsView(reference: $draft.reference)
                    TextField(String(localized: "Event kind [External Rules]"), text: $draft.eventKind)
                    Picker(String(localized: "Chat type [External Rules]"), selection: $draft.chatKind) {
                        Text(String(localized: "Any [External Rules]")).tag(ExternalRuleChatKind?.none)
                        ForEach(ExternalRuleChatKind.all, id: \.self) { kind in
                            Text(ExternalRuleCopy.chatKind(kind)).tag(ExternalRuleChatKind?.some(kind))
                        }
                    }
                    Toggle(String(localized: "Mentioned directly [External Rules]"), isOn: $draft.atMe)
                    TextField(String(localized: "Sample title [External Rules]"), text: $draft.sampleTitle)
                    TextField(String(localized: "Sample message [External Rules]"), text: $draft.sampleBody, axis: .vertical)
                    TextField(String(localized: "Quoted reply summary [External Rules]"), text: $draft.replyPreview)
                    TextField(String(localized: "Thread root summary [External Rules]"), text: $draft.threadRootPreview)
                    TextField(String(localized: "Links (one per line) [External Rules]"), text: $draft.urlsText, axis: .vertical)
                    TextField(String(localized: "Recent messages (one per line) [External Rules]"), text: $draft.recentContextText, axis: .vertical)
                    TextField(String(localized: "Senders (one per line) [External Rules]"), text: $draft.sendersText, axis: .vertical)
                    TextField(String(localized: "Mentions (one per line) [External Rules]"), text: $draft.mentionsText, axis: .vertical)
                }

                Section {
                    Button {
                        Task { await runTest() }
                    } label: {
                        HStack {
                            Spacer()
                            if running {
                                ProgressView()
                            } else {
                                Text(String(localized: "Run test [External Rules]"))
                            }
                            Spacer()
                        }
                    }
                    .disabled(!canRun)
                }

                if let errorMessage {
                    Section {
                        Text(errorMessage)
                            .font(Theme.Font.secondary)
                            .foregroundStyle(Theme.danger)
                    }
                }

                if let result {
                    Section(String(localized: "Result [External Rules]")) {
                        if let winner = result.winner {
                            VStack(alignment: .leading, spacing: Theme.Space.xs) {
                                Text(winner.title ?? winner.bindingId?.rawValue ?? String(localized: "Winning rule [External Rules]"))
                                    .font(Theme.Font.heading)
                                HStack(spacing: Theme.Space.sm) {
                                    Chip(text: String(localized: "Winner [External Rules]"), look: .tint(Theme.positive), compact: true)
                                    if result.silentRoute {
                                        Chip(text: String(localized: "Silent routing [External Rules]"), look: .tint(Theme.accent), compact: true)
                                    }
                                }
                            }
                        } else {
                            Text(String(localized: "No direct routing rule matched [External Rules]"))
                                .font(Theme.Font.secondary)
                                .foregroundStyle(.secondary)
                        }
                        if let bindings = result.matchedBindings, !bindings.isEmpty {
                            Text(String(localized: "\(bindings.count) forwarding rule(s) matched [External Rules]"))
                                .font(Theme.Font.secondary)
                                .foregroundStyle(Theme.positive)
                        }
                        if result.matchedScopedPolicy != nil {
                            Text(String(localized: "Scoped policy matched [External Rules]"))
                                .font(Theme.Font.secondary)
                                .foregroundStyle(Theme.positive)
                        }
                        if !result.matchedWatches.isEmpty {
                            Text(String(localized: "\(result.matchedWatches.count) watch rule(s) matched [External Rules]"))
                                .font(Theme.Font.secondary)
                                .foregroundStyle(Theme.positive)
                        }
                    }

                    Section(String(localized: "Evaluated rules [External Rules]")) {
                        if result.evaluated.isEmpty {
                            Text(String(localized: "No rules apply to this source [External Rules]"))
                                .font(Theme.Font.secondary)
                                .foregroundStyle(.secondary)
                        } else {
                            ForEach(Array(result.evaluated.enumerated()), id: \.offset) { _, item in
                                HStack(alignment: .top, spacing: Theme.Space.sm) {
                                    VStack(alignment: .leading, spacing: Theme.Space.xxs) {
                                        Text(item.title ?? item.bindingId?.rawValue ?? item.watchId?.rawValue ?? item.externalRef.provider.rawValue)
                                            .font(Theme.Font.heading)
                                        Text(ExternalRuleCopy.dryRunRuleKind(item.ruleKind))
                                            .font(Theme.Font.label)
                                            .foregroundStyle(.secondary)
                                        Text(ExternalRuleCopy.filterReason(item.reason))
                                            .font(Theme.Font.label)
                                            .foregroundStyle(item.matched ? Theme.positive : .secondary)
                                    }
                                    Spacer()
                                    if item.winner == true {
                                        Chip(text: String(localized: "Winner [External Rules]"), look: .tint(Theme.positive), compact: true)
                                    }
                                }
                            }
                        }
                    }

                    if let notes = result.simulationNotes, !notes.isEmpty {
                        Section(String(localized: "Simulation scope [External Rules]")) {
                            ForEach(Array(notes.enumerated()), id: \.offset) { _, note in
                                Text(note)
                                    .font(Theme.Font.label)
                                    .foregroundStyle(.secondary)
                            }
                        }
                    }
                }
            }
            .navigationTitle(String(localized: "Test rules [External Rules]"))
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button(String(localized: "Done")) { dismiss() }
                }
            }
        }
    }

    private func runTest() async {
        guard let req = draft.buildRequest() else { return }
        running = true
        errorMessage = nil
        defer { running = false }
        do {
            result = try await runDryRun(req)
        } catch {
            errorMessage = error.shown ?? String(localized: "Couldn't run rule test [External Rules]")
        }
    }
}
