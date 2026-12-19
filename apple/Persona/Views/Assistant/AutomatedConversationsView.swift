import PersonaKit
import SwiftUI

/// Pure filtering and bucket partitioning for `AutomatedConversationsView`, testable without UI state.
nonisolated enum AutomatedConversationsFilter {
    enum Tab: String, Hashable, Sendable {
        case all, scheduled, inbox
    }

    enum ScheduledScope: String, Hashable, Sendable {
        case active, archived
    }

    struct Partition: Equatable, Sendable {
        var all: [Session]
        var scheduledAll: [Session]
        var scheduledActive: [Session]
        var scheduledArchived: [Session]
        var inbox: [Session]
    }

    /// Splits open + archived conversations into hidden automated buckets.
    /// Inbox handling rows are always retained in `inbox` despite the server's legacy `archived == true` projection.
    static func partition(_ sessions: [Session], context: ConversationBucketContext) -> Partition {
        var seen = Set<String>()
        var scheduledAll: [Session] = []
        var inbox: [Session] = []
        for s in sessions where s.deleted != true && seen.insert(s.sessionID).inserted {
            switch ConversationListBucket.resolve(s, context: context) {
            case .standard: continue
            case .scheduled: scheduledAll.append(s)
            case .inbox: inbox.append(s)
            }
        }
        let sortedScheduled = AssistantSidebarGroups.newestFirst(scheduledAll)
        let sortedInbox = AssistantSidebarGroups.newestFirst(inbox)
        let active = sortedScheduled.filter { $0.archived != true }
        let archived = sortedScheduled.filter { $0.archived == true }
        let combined = AssistantSidebarGroups.newestFirst(sortedScheduled + sortedInbox)
        return Partition(
            all: combined,
            scheduledAll: sortedScheduled,
            scheduledActive: active,
            scheduledArchived: archived,
            inbox: sortedInbox
        )
    }

    /// Returns the rows visible for the chosen tab, scheduled active/archived scope, and search state.
    static func visible(
        _ partition: Partition, tab: Tab, scheduledScope: ScheduledScope, searching: Bool
    ) -> [Session] {
        switch tab {
        case .scheduled:
            if searching { return partition.scheduledAll }
            return scheduledScope == .archived ? partition.scheduledArchived : partition.scheduledActive
        case .inbox:
            return partition.inbox
        case .all:
            if searching { return partition.all }
            let sched = scheduledScope == .archived ? partition.scheduledArchived : partition.scheduledActive
            return AssistantSidebarGroups.newestFirst(sched + partition.inbox)
        }
    }
}

/// Secondary view for scheduled-task and inbox-handling conversations, opened from All Chats' ⋯ menu.
struct AutomatedConversationsView: View {
    @Environment(AppModel.self) private var model
    @Environment(\.dismiss) private var dismiss
    @State private var tab: AutomatedConversationsFilter.Tab = .all
    @State private var scheduledScope: AutomatedConversationsFilter.ScheduledScope = .active
    @State private var query = ""
    @State private var chatSearch: AssistantChatSearch? // P3: created lazily on first search
    @State private var deleting = ConversationDeleteController()
    private let taskChats = AssistantTaskChatsStore.shared
    var open: (SessionKey) -> Void

    private var searching: Bool { !AssistantChatSearch.trimmed(query).isEmpty }

    var body: some View {
        let tasks = taskChats.known(on: model.api)
        let ctx = ConversationBucketContext(model: model, tasks: tasks)
        let partition = AutomatedConversationsFilter.partition(
            model.assistantConversations + model.archivedConversations,
            context: ctx
        )
        let inTab = AutomatedConversationsFilter.visible(
            partition, tab: tab, scheduledScope: scheduledScope, searching: searching
        )
        let hits = mergedRows(inTab: inTab, allAutomated: partition.all, context: ctx)
        let dayGroups = searching ? [] : AssistantSidebarGroups.group(hits.map(\.session))

        NavigationStack {
            List {
                filterBar(partition)
                    .themedRow()
                    .listRowSeparator(.hidden)
                if searching {
                    if chatSearch?.answer(for: query, includeAutomated: true)?.partial == true {
                        Text("Still going through older chats; some may not show yet.")
                            .font(Theme.Font.label)
                            .foregroundStyle(.secondary)
                            .themedRow()
                            .listRowSeparator(.hidden)
                    }
                    ForEach(hits) { r in
                        row(r.session, bucket: ConversationListBucket.resolve(r.session, context: ctx), said: r.hit)
                            .themedRow()
                    }
                } else {
                    ForEach(dayGroups, id: \.title) { group in
                        Section {
                            ForEach(group.sessions) { s in
                                row(s, bucket: ConversationListBucket.resolve(s, context: ctx), said: nil)
                                    .themedRow()
                            }
                        } header: {
                            Text(group.title)
                                .font(Theme.Font.caption)
                                .foregroundStyle(.secondary)
                        }
                    }
                }
            }
            .listStyle(.plain)
            .themedPage()
            .searchable(text: $query, prompt: String(localized: "Search scheduled & inbox chats"))
            .overlay {
                if hits.isEmpty {
                    if searching {
                        EmptyStateView(
                            symbol: Theme.Icon.search,
                            title: String(localized: "No Results for “\(query)”"),
                            message: String(localized: "Try another keyword in scheduled or inbox chats.")
                        )
                    } else if tab == .scheduled && scheduledScope == .archived {
                        ArchivedConversationRow.empty
                    } else {
                        EmptyStateView(
                            symbol: tab == .inbox ? Theme.Icon.inbox : Theme.Icon.schedule,
                            title: String(localized: "No scheduled or inbox chats"),
                            message: String(localized: "Chats started by scheduled tasks or inbox handling appear here.")
                        )
                    }
                }
            }
            .navigationTitle(String(localized: "Scheduled & Inbox Chats"))
            #if os(iOS) || os(visionOS)
            .navigationBarTitleDisplayMode(.inline)
            #endif
            .toolbar {
                SheetClose { dismiss() }
            }
            .confirmPermanentDelete(deleting)
            .onChange(of: query) { _, q in
                let trimmed = AssistantChatSearch.trimmed(q)
                if chatSearch == nil, !trimmed.isEmpty { chatSearch = AssistantChatSearch() }
                chatSearch?.search(
                    q,
                    api: model.api,
                    on: model.features(model.hub?.group ?? "").contains(AssistantChatSearch.feature),
                    includeAutomated: true
                )
            }
        }
    }

    private func mergedRows(
        inTab: [Session], allAutomated: [Session], context: ConversationBucketContext
    ) -> [AssistantSearchMerge.Row] {
        let local = AssistantSidebarSearch.filter(inTab, query)
        guard searching, let answer = chatSearch?.answer(for: query, includeAutomated: true) else {
            return local.map { AssistantSearchMerge.Row(session: $0) }
        }
        let scopedKnown: [Session] = switch tab {
        case .all: allAutomated
        case .scheduled: allAutomated.filter { ConversationListBucket.resolve($0, context: context) == .scheduled }
        case .inbox: allAutomated.filter { ConversationListBucket.resolve($0, context: context) == .inbox }
        }
        return AssistantSearchMerge.rows(local: local, answer: answer, known: scopedKnown)
    }

    private func filterBar(_ partition: AutomatedConversationsFilter.Partition) -> some View {
        VStack(alignment: .leading, spacing: Theme.Space.xs) {
            FlowLayoutRow {
                tabChip(String(localized: "All"), symbol: Theme.Icon.list,
                        count: partition.scheduledActive.count + partition.inbox.count, value: .all)
                tabChip(String(localized: "Scheduled Tasks"), symbol: Theme.Icon.schedule,
                        count: partition.scheduledAll.count, value: .scheduled)
                tabChip(String(localized: "Inbox"), symbol: Theme.Icon.inbox,
                        count: partition.inbox.count, value: .inbox)
            }
            if tab == .scheduled && !searching {
                FlowLayoutRow {
                    scopeChip(String(localized: "Active [Automated Chats]"), count: partition.scheduledActive.count, value: .active)
                    scopeChip(String(localized: "Archived"), count: partition.scheduledArchived.count, value: .archived)
                }
            }
        }
        .padding(.vertical, Theme.Space.xs)
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private func tabChip(_ name: String, symbol: String, count: Int, value: AutomatedConversationsFilter.Tab) -> some View {
        let chosen = tab == value
        return Button {
            withAnimation(Theme.Motion.state) { tab = value }
        } label: {
            Chip(text: "\(name) \(count)", symbol: symbol, look: chosen ? .tint(Theme.accent) : .neutral)
                .contentShape(.capsule)
        }
        .buttonStyle(.plain)
        .accessibilityAddTraits(chosen ? .isSelected : [])
        .accessibilityIdentifier("automated-tab-" + value.rawValue)
    }

    private func scopeChip(_ name: String, count: Int, value: AutomatedConversationsFilter.ScheduledScope) -> some View {
        let chosen = scheduledScope == value
        return Button {
            withAnimation(Theme.Motion.state) { scheduledScope = value }
        } label: {
            Chip(text: "\(name) \(count)", look: chosen ? .tint(Theme.accent) : .neutral, compact: true)
                .contentShape(.capsule)
        }
        .buttonStyle(.plain)
        .accessibilityAddTraits(chosen ? .isSelected : [])
        .accessibilityIdentifier("automated-scope-" + value.rawValue)
    }

    private func row(_ s: Session, bucket: ConversationListBucket, said: AssistantSearchAnswer.Hit?) -> some View {
        let builtIn = model.isBackgroundSupervisor(s.sessionID)
        let title = s.title.isEmpty || s.title == "Claude Code"
            ? String(localized: "New Chat [Quick Actions ea4b29]") : s.title
        let source: AutoConversationSource = bucket == .inbox ? .inbox : .task
        let detail = [
            tab == .all ? source.name : nil,
            [.working, .needsYou, .unread].contains(s.state) ? s.state.label : s.updatedAt.map { WhenText.text(of: $0) },
        ].compactMap { $0 }.joined(separator: " · ")

        return Button { open(s.key) } label: {
            HStack(spacing: Theme.Space.m) {
                VStack(alignment: .leading, spacing: Theme.Space.xxs) {
                    HStack(spacing: Theme.Space.xs) {
                        if let t = ConversationTitle(title) {
                            Text("\(Text(t.head).foregroundStyle(Color.secondary))\(t.topic)")
                                .font(Theme.Font.body).foregroundStyle(Color.primary).lineLimit(1)
                        } else {
                            Text(title).font(Theme.Font.body).foregroundStyle(Color.primary).lineLimit(1)
                        }
                        AutoSourceMark(source: source, opener: nil)
                        if builtIn {
                            Chip(text: String(localized: "Built-in [Automated Chats]"), compact: true)
                        } else if bucket == .scheduled && s.archived == true {
                            Chip(text: String(localized: "Archived"), compact: true)
                        }
                    }
                    if let said {
                        SearchSaidLine(hit: said)
                    } else if !detail.isEmpty {
                        Text(detail).font(Theme.Font.label).foregroundStyle(.secondary).lineLimit(1)
                    }
                }
                Spacer(minLength: Theme.Space.xs)
                RowStateMark(state: s.state)
            }
            .padding(.vertical, Theme.Space.xs)
            .frame(maxWidth: .infinity, alignment: .leading)
            .contentShape(.rect)
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier("automated-conversation")
        .swipeActions(edge: .trailing, allowsFullSwipe: true) {
            if !builtIn && bucket == .scheduled {
                let willArchive = s.archived != true
                Button { Task { await model.archiveConversation(s.key, willArchive) } } label: {
                    Label(willArchive ? "Archive" : "Unarchive",
                          systemImage: willArchive ? Theme.Icon.archive : Theme.Icon.unarchive)
                }
                .tint(Theme.accent)
            }
        }
        .contextMenu {
            if !builtIn && bucket == .scheduled {
                let willArchive = s.archived != true
                Button { Task { await model.archiveConversation(s.key, willArchive) } } label: {
                    Label(willArchive ? "Archive" : "Unarchive",
                          systemImage: willArchive ? Theme.Icon.archive : Theme.Icon.unarchive)
                }
                if model.canDeleteAssistantConversation(s) {
                    Divider()
                    Button(role: .destructive) {
                        deleting.requestConfirmation(for: s, canDelete: true)
                    } label: {
                        Label(ConversationDeleteText.menuTitle, systemImage: Theme.Icon.delete)
                    }
                    .accessibilityIdentifier("automated-conversation-delete")
                }
            }
        }
    }
}
