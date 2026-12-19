import Foundation
import Testing
@testable import Persona
import PersonaWire

/// The conversations Persona opened by itself (#3264, docs/protocol/protocol.md「Origin of assistant chats」): All Chats' filters by
/// source, and the mark a row of one carries (#5195); a hub that never says who opened them lists them as before.
struct AutoConversationsTests {
    private func session(_ id: String, origin: String? = nil, listBucket: String? = nil, archived: Bool? = nil,
                         state: String = "idle", title: String = "") throws -> Session {
        var o: [String: Any] = ["machine_id": "server", "session_id": id, "status": "idle", "state": state, "title": title, "assistant": true]
        if let origin { o["origin"] = origin }
        if let listBucket { o["list_bucket"] = listBucket }
        if let archived { o["archived"] = archived }
        return try JSON.decoder.decode(Session.self, from: JSONSerialization.data(withJSONObject: o))
    }

    private let tasks = AssistantTaskChats(tasks: [], runs: [APIClient.ScheduleRun(id: "1", kind: "routine", refID: "t", title: "",
                                                                                     due: .now, at: .now, status: "ok",
                                                                                     machineID: "server", sessionID: "task")])

    @Test func decodesOrigin() throws {
        #expect(try session("a", origin: "inbox").origin == "inbox")
        #expect(try session("a").origin == nil)
    }

    @Test func splitsByOriginAndKnowsTheTasksOnesStill() throws {
        let all = [try session("me", origin: "user"), try session("wx", origin: "channel"), try session("blank", origin: ""),
                   try session("in1", origin: "inbox", state: "needs_you"),
                   try session("in2", origin: "inbox", state: "working"), try session("lark", origin: "lark_agent"),
                   try session("odd", origin: "something_new", state: "unread"), try session("task", origin: "user"),
                   try session("old")]
        let split = AutoConversations(all, tasks: tasks, current: nil)
        #expect(split.supported)
        #expect(split.mine.map(\.sessionID) == ["me", "wx", "blank", "old"])
        #expect(split.auto.map(\.sessionID) == ["in1", "in2", "lark", "odd", "task"])
        #expect(split.bySource(tasks: tasks).map { "\($0.source.id):\($0.sessions.count)" } == ["inbox:2", "task:1", "lark_agent:1", "other:1"])
        #expect(split.needsYou == 1)
        #expect(split.bySource(tasks: tasks).first?.needsYou == 1)
        #expect(split.working)
        #expect(split.unread == 1)
    }

    @Test func theOpenOneKeepsItsRowOnlyForStandardBuckets() throws {
        let lark = try session("lk1", origin: "lark_agent")
        let inbox = try session("in1", origin: "inbox", listBucket: "inbox")
        let split = AutoConversations([try session("me", origin: "user"), lark], tasks: tasks, current: lark.key)
        #expect(split.mine.map(\.sessionID) == ["me", "lk1"])
        #expect(split.auto.map(\.sessionID) == ["lk1"])
        // Hidden inbox/scheduled chats must never be injected into Mine even when currently open.
        let hiddenSplit = AutoConversations([try session("me", origin: "user"), inbox], tasks: tasks, current: inbox.key)
        #expect(hiddenSplit.mine.map(\.sessionID) == ["me"])
        #expect(hiddenSplit.auto.map(\.sessionID) == ["in1"])
    }

    /// A hub with the feature whose conversations are all the user's: none in Auto Chats, the tasks' ones still are.
    @Test func theFeatureAloneSaysTheHubKnows() throws {
        let split = AutoConversations([try session("me"), try session("task")], tasks: tasks, current: nil, hubSays: true)
        #expect(split.supported)
        #expect(split.mine.map(\.sessionID) == ["me"])
        #expect(split.auto.map(\.sessionID) == ["task"])
    }

    /// An older hub: no Auto Chats, Recent as before (the scheduled tasks' conversations on Scheduled Tasks, #2838).
    @Test func anOlderHubListsThemAsBefore() throws {
        let split = AutoConversations([try session("me"), try session("task"), try session("x")], tasks: tasks, current: nil)
        #expect(!split.supported)
        #expect(split.mine.map(\.sessionID) == ["me", "x"])
        #expect(split.auto.isEmpty)
    }

    @Test func sourcesNames() {
        #expect(AutoConversationSource.of("inbox").name == "收件箱")
        #expect(AutoConversationSource.of("task").name == "定时任务")
        #expect(AutoConversationSource.of("lark_agent").name == "飞书 /agent")
        #expect(AutoConversationSource.of("spawned").name == "对话派生")
        #expect(AutoConversationSource.of("extension").name == "扩展")
        #expect(AutoConversationSource.of("whatever") == .other)
        #expect(AutoConversationSource.of("other") == .other)
    }

    /// External (#3758): only what an extension opened: Lark /agent with Lark's mark, any other extension with the
    /// extensions symbol; the user's, a channel's, Persona's own and unknown origins are not.
    @Test func externalIsWhatAnExtensionOpened() {
        #expect(AutoConversationSource.external("lark_agent") == .larkAgent)
        #expect(AutoConversationSource.external(" lark_agent ")?.brand == Theme.Brand.lark)
        #expect(AutoConversationSource.external("extension") == .extensionSource)
        #expect(AutoConversationSource.external("extension")?.brand == nil)
        for origin in [nil, "", "user", "channel", "inbox", "task", "spawned", "something_new"] {
            #expect(AutoConversationSource.external(origin) == nil, "\(origin ?? "nil")")
        }
        // The tests run in zh-Hans.
        #expect(AutoConversationSource.larkAgent.from == "来自 飞书 /agent")
        #expect(AutoConversationSource.extensionSource.from == "来自扩展")
    }

    /// A row's source mark (#5195) is named as its All Chats filter is, an external one by where it came from; the
    /// source is the one the filters use, a scheduled task's the hub calls the user's included.
    @Test func aRowsMarkIsNamedAsItsFilter() throws {
        #expect(AutoConversationSource.inbox.markLabel == "收件箱")
        #expect(AutoConversationSource.task.markLabel == "定时任务")
        #expect(AutoConversationSource.spawned.markLabel == "对话派生")
        #expect(AutoConversationSource.other.markLabel == "其他")
        #expect(AutoConversationSource.larkAgent.markLabel == "来自 飞书 /agent")
        #expect(AutoConversationSource.extensionSource.markLabel == "来自扩展")
        #expect(AutoConversations.source(of: try session("task", origin: "user"), tasks: tasks) == .task)
        #expect(AutoConversations.source(of: try session("in1", origin: "inbox"), tasks: tasks) == .inbox)
        for origin in [nil, "", "user", "channel"] {
            #expect(AutoConversations.source(of: try session("me", origin: origin), tasks: tasks) == nil, "\(origin ?? "nil")")
        }
    }

    @Test func resolvesListBucketWithAnchorsAndOlderHubFallback() throws {
        let ctx = ConversationListBucket.Context(
            main: "main",
            background: "bg",
            leaders: ["lead-task"],
            pins: ["pin-inbox"],
            tasks: tasks
        )
        #expect(try session("a", listBucket: "scheduled").listBucket == "scheduled")
        #expect(try session("a").listBucket == nil)
        #expect(ConversationListBucket.resolve(try session("main", origin: "task", listBucket: "scheduled"), context: ctx) == .standard)
        #expect(ConversationListBucket.resolve(try session("lead-task", origin: "task", listBucket: "scheduled"), context: ctx) == .standard)
        #expect(ConversationListBucket.resolve(try session("pin-inbox", origin: "inbox", listBucket: "inbox"), context: ctx) == .standard)
        #expect(ConversationListBucket.resolve(try session("t1", origin: "user", listBucket: "scheduled"), context: ctx) == .scheduled)
        #expect(ConversationListBucket.resolve(try session("i1", origin: "user", listBucket: "inbox"), context: ctx) == .inbox)
        #expect(ConversationListBucket.resolve(try session("promoted", origin: "task", listBucket: "standard"), context: ctx) == .standard)
        #expect(ConversationListBucket.resolve(try session("bg"), context: ctx) == .scheduled)
        #expect(ConversationListBucket.resolve(try session("old-task", origin: "task"), context: ctx) == .scheduled)
        #expect(ConversationListBucket.resolve(try session("old-inbox", origin: "inbox"), context: ctx) == .inbox)
        #expect(ConversationListBucket.resolve(try session("task"), context: ctx) == .scheduled)
        #expect(ConversationListBucket.resolve(try session("normal", origin: "user"), context: ctx) == .standard)
    }

    @Test func automatedConversationsFilterHandlesTabsAndArchivedInboxProjection() throws {
        let ctx = ConversationListBucket.Context(main: "main", background: "bg", tasks: tasks)
        let rows = [
            try session("main", origin: "user"),
            try session("plain", origin: "user"),
            try session("bg", origin: "task", listBucket: "scheduled"),
            try session("sched-active", origin: "task", listBucket: "scheduled", archived: false),
            try session("sched-arch", origin: "task", listBucket: "scheduled", archived: true),
            try session("inbox-1", origin: "inbox", listBucket: "inbox", archived: true),
        ]
        let part = AutomatedConversationsFilter.partition(rows, context: ctx)
        #expect(part.scheduledActive.map(\.sessionID).sorted() == ["bg", "sched-active"])
        #expect(part.scheduledArchived.map(\.sessionID) == ["sched-arch"])
        #expect(part.inbox.map(\.sessionID) == ["inbox-1"])
        #expect(AutomatedConversationsFilter.visible(part, tab: .all, scheduledScope: .active, searching: false).map(\.sessionID).sorted()
                == ["bg", "inbox-1", "sched-active"])
        #expect(AutomatedConversationsFilter.visible(part, tab: .all, scheduledScope: .archived, searching: false).map(\.sessionID).sorted()
                == ["bg", "inbox-1", "sched-active"])
        #expect(AutomatedConversationsFilter.visible(part, tab: .scheduled, scheduledScope: .archived, searching: false).map(\.sessionID)
                == ["sched-arch"])
        #expect(AutomatedConversationsFilter.visible(part, tab: .inbox, scheduledScope: .active, searching: false).map(\.sessionID)
                == ["inbox-1"])
        #expect(AutomatedConversationsFilter.visible(part, tab: .scheduled, scheduledScope: .active, searching: true).map(\.sessionID).sorted()
                == ["bg", "sched-active", "sched-arch"])
    }
}
