import Foundation

/// Visibility bucket of an assistant conversation (docs/protocol/protocol.md "Conversation list bucket").
/// Scheduled-task and inbox-handling conversations stay out of default lists, archived views, and default searches.
nonisolated enum ConversationListBucket: String, Hashable, Sendable {
    case standard
    case scheduled
    case inbox

    /// Context needed to classify conversations consistently across modern hubs (`list_bucket`) and older hubs (`origin` + legacy task fallback).
    nonisolated struct Context: Sendable {
        var main: String?
        var background: String?
        var leaders: Set<String> = []
        var pins: Set<String> = []
        var tasks: AssistantTaskChats = .none

        init(main: String? = nil, background: String? = nil, leaders: Set<String> = [], pins: Set<String> = [],
             tasks: AssistantTaskChats = .none) {
            self.main = main
            self.background = background
            self.leaders = leaders
            self.pins = pins
            self.tasks = tasks
        }

        @MainActor init(model: AppModel, tasks: AssistantTaskChats) {
            self.init(
                main: model.assistantMain?.sessionID,
                background: model.assistantConfig?.backgroundSupervisor,
                leaders: Set(model.assistantLeaders),
                pins: Set(model.pinnedConversationIDs),
                tasks: tasks
            )
        }
    }

    static func resolve(_ s: Session, context: Context = Context()) -> ConversationListBucket {
        let sid = s.sessionID
        if !sid.isEmpty, sid == context.main || context.leaders.contains(sid) || context.pins.contains(sid) {
            return .standard
        }
        if let raw = s.listBucket?.trimmingCharacters(in: .whitespaces), let bucket = ConversationListBucket(rawValue: raw) {
            return bucket
        }
        if let bg = context.background, !bg.isEmpty, sid == bg { return .scheduled }
        let origin = s.origin?.trimmingCharacters(in: .whitespaces) ?? ""
        if origin == AutoConversationSource.task.id { return .scheduled }
        if origin == AutoConversationSource.inbox.id { return .inbox }
        if origin.isEmpty, context.tasks.contains(s) { return .scheduled }
        return .standard
    }

    static func isHidden(_ s: Session, context: Context = Context()) -> Bool {
        resolve(s, context: context) != .standard
    }
}

typealias ConversationBucketContext = ConversationListBucket.Context

nonisolated extension Session {
    /// A Persona conversation someone archived: out of the sidebar's lists, still written to; a new message brings it back.
    /// The hub also marks the chat that handles an Inbox item, by where it comes from, to keep it out of Recent: it is in
    /// no archive, and a restore would change nothing.
    var isArchivedConversation: Bool {
        assistant && archived == true && origin != AutoConversationSource.inbox.id && ConversationListBucket.resolve(self) != .inbox
    }
}

/// What opened an assistant conversation the user did not start (#3264, docs/protocol/protocol.md「Origin of assistant chats」): the hub's
/// `origin`, with its name and symbol for the sidebar's Auto Chats and the list of conversations. Origins this app does
/// not know share Other.
nonisolated struct AutoConversationSource: Hashable, Identifiable, Sendable {
    var id: String
    var name: String
    var symbol: String
    /// Its brand's mark (`Theme.Brand`), drawn instead of `symbol` where there is one.
    var brand: String? = nil

    static let inbox = AutoConversationSource(id: "inbox", name: String(localized: "Inbox"), symbol: Theme.Icon.inbox)
    static let task = AutoConversationSource(id: "task", name: String(localized: "Scheduled Tasks"), symbol: Theme.Icon.schedule)
    static let larkAgent = AutoConversationSource(id: "lark_agent", name: String(localized: "Lark /agent"), symbol: Theme.Icon.feishuChats,
                                                  brand: Theme.Brand.lark)
    static let spawned = AutoConversationSource(id: "spawned", name: String(localized: "Spawned from Chats"), symbol: Theme.Icon.conversation)
    static let extensionSource = AutoConversationSource(id: "extension", name: String(localized: "Extensions"), symbol: Theme.Icon.plugins)
    /// A side chat asked beside another conversation (`Session.isAside`): in no sidebar, so its mark says what it is where
    /// it is found, in All Chats and search.
    static let aside = AutoConversationSource(id: "aside", name: String(localized: "Side Sessions"), symbol: Theme.Icon.sideSessions)
    static let other = AutoConversationSource(id: "other", name: String(localized: "Other"), symbol: Theme.Icon.ai)

    /// All of them, in the order the sidebar lists them.
    static let all: [AutoConversationSource] = [inbox, task, larkAgent, spawned, extensionSource, aside, other]

    /// The source an origin is listed under; one this app does not know is Other.
    static func of(_ origin: String) -> AutoConversationSource {
        all.first { $0.id == origin && $0 != other } ?? other
    }

    /// The origins of the user's own conversations: made in the app or the web, or with /new in a channel.
    static let usersOwn: Set<String> = ["", "user", "channel"]

    /// Where a conversation an extension opened came from (#3758): Lark /agent or another extension; nil for any other
    /// (the user's, the inbox's, a task's, one another conversation started, an origin this app does not know).
    static func external(_ origin: String?) -> AutoConversationSource? {
        switch origin?.trimmingCharacters(in: .whitespaces) {
        case larkAgent.id: larkAgent
        case extensionSource.id: extensionSource
        default: nil
        }
    }

    /// 「来自 飞书 /agent」, 「来自扩展」: where an external conversation came from, under its first message and for
    /// VoiceOver on its row.
    var from: String {
        id == Self.extensionSource.id ? String(localized: "From an extension") : String(localized: "From \(name)")
    }

    /// What a row's mark says to VoiceOver (#5195): where an external conversation came from (`from`), else the
    /// source's name, as its All Chats filter says it.
    var markLabel: String { Self.external(id) != nil ? from : name }

    /// The hub's feature for `origin` (docs/protocol/protocol.md「Origin of assistant chats」).
    static let feature = "conversation_origin"
}

/// All Chats' conversations split into the user's own (its Mine filter) and the ones Persona opened by itself (#3264),
/// by source (a filter for each) and counted by state. The sidebar's Recent lists both (#5195), each of the latter with
/// its source's mark (`source(of:tasks:)`, the rule the filters use).
///
/// With a hub that says who opened its conversations (`conversation_origin`, or an `origin` on any of them), the
/// others are Persona's; a scheduled task's conversation the hub calls the user's is still known the way the sidebar
/// knew it before (`AssistantTaskChats`, #2838). A hub that never says has no source filters: Mine has all but the
/// scheduled tasks' ones.
nonisolated struct AutoConversations: Equatable, Sendable {
    /// Mine: the user's own, and the open one whatever opened it (it keeps its row).
    var mine: [Session] = []
    /// The ones Persona opened, in the order they came.
    var auto: [Session] = []
    /// Whether the hub says who opened its conversations.
    var supported = false

    init(_ sessions: [Session], tasks: AssistantTaskChats, current: SessionKey?, hubSays: Bool = false) {
        supported = hubSays || sessions.contains { $0.origin != nil }
        guard supported else {
            mine = tasks.recent(sessions, current: current)
            return
        }
        for s in sessions {
            if let src = Self.source(of: s, tasks: tasks) {
                auto.append(s)
                if s.key == current, !ConversationListBucket.isHidden(s, context: .init(tasks: tasks)),
                   src != .task, src != .inbox {
                    mine.append(s)
                }
            } else {
                mine.append(s)
            }
        }
    }

    /// Who opened `s`: nil for the user.
    static func source(of s: Session, tasks: AssistantTaskChats) -> AutoConversationSource? {
        let o = s.origin?.trimmingCharacters(in: .whitespaces) ?? ""
        if !AutoConversationSource.usersOwn.contains(o) { return .of(o) }
        return tasks.contains(s) ? .task : nil
    }

    /// One source with its conversations.
    struct Group: Equatable, Sendable {
        var source: AutoConversationSource
        var sessions: [Session]
        var needsYou: Int { sessions.count { $0.state == .needsYou } }
        var working: Bool { sessions.contains { $0.state == .working } }
    }

    /// The sources that have conversations, in `AutoConversationSource.all`'s order.
    func bySource(tasks: AssistantTaskChats) -> [Group] {
        var groups: [AutoConversationSource: [Session]] = [:]
        for s in auto { if let src = Self.source(of: s, tasks: tasks) { groups[src, default: []].append(s) } }
        return AutoConversationSource.all.compactMap { src in groups[src].map { Group(source: src, sessions: $0) } }
    }

    /// How many of them wait for the user.
    var needsYou: Int { auto.count { $0.state == .needsYou } }
    var working: Bool { auto.contains { $0.state == .working } }
    var unread: Int { auto.count { $0.state == .unread } }
}
