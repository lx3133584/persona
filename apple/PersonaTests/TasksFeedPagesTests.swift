import Foundation
import Observation
import Testing
@testable import Persona
import PersonaWire

/// A conversation's feed longer than one page of the hub's (500, tasks.go `feedPage`) is read whole (#4642).
@MainActor
struct TasksFeedPagesTests {
    private static let route = "/api/v1/assistant/conversations/conversation/feed"

    private func store() -> TasksStore {
        TasksStore(todoStore: TodoStore(cachedTodos: [], cacheWriter: nil, hubListChanged: {}), viewStore: AssistantViewsStore())
    }

    @Test(arguments: [true, false]) func readsTailThenPendingAndOnlyPagesHistoryOnDemand(main: Bool) async throws {
        let hub = FakeHub()
        let tasks = store()
        let owner = UUID()
        let mark = "2026-10-01T00:00:00.123456789Z"
        let next = "2026-10-02T00:00:00.000000001Z"
        let row = #"{"id":"recent","conversation":"conversation","kind":"notice","at":"2026-09-30T12:00:00Z"}"#
        let pending = #"{"id":"draft","conversation":"conversation","kind":"message","at":"2021-01-01T00:00:00Z","body":{"draft":"Example"}}"#
        let old = #"{"id":"old","conversation":"conversation","kind":"notice","at":"2022-01-01T00:00:00Z"}"#
        var calls = 0
        hub.on("GET", Self.route) { request in
            calls += 1
            #expect(request.headers[APIClient.managerHeader] == "owner")
            let query = request.query
            #expect(query["plans"] == "ref")
            if calls == 1 {
                #expect(query == ["tail": main ? "40" : "200", "plans": "ref"])
                return Data(#"{"items":[\#(row)],"watermark":"\#(mark)","pending_cursor":"p+/=","older_cursor":"o?"}"#.utf8)
            }
            if calls == 2 {
                #expect(tasks.feed("conversation").map(\.id) == ["recent"])
                #expect(query["pending_cursor"] == "p+/=" && query["snapshot"] == "0")
                return Data(#"{"items":[],"pending_items":[\#(pending)],"pending_cursor":"p2"}"#.utf8)
            }
            if calls == 3 {
                #expect(query["pending_cursor"] == "p2" && query["snapshot"] == "0")
                return Data(#"{"items":[],"pending_items":[\#(pending)],"pending_cursor":""}"#.utf8)
            }
            if calls == 4 {
                #expect(query["older_cursor"] == "o?" && query["snapshot"] == "0")
                return Data(#"{"items":[\#(old)],"older_cursor":""}"#.utf8)
            }
            if calls == 5 {
                #expect(query["since"] == mark && query["paginate"] == "1")
                return Data(#"{"items":[],"next_cursor":"more","watermark":"\#(next)"}"#.utf8)
            }
            if calls == 6 {
                #expect(query["cursor"] == "more" && query["snapshot"] == "0")
                return Data(#"{"items":[],"next_cursor":"","watermark":"2026-10-02T00:00:00.000000000Z"}"#.utf8)
            }
            if calls == 7 { #expect(query["since"] == next) }
            return Data(#"{"items":[],"next_cursor":""}"#.utf8)
        }
        let manager = try JSON.decoder.decode(HubManager.self, from: Data(#"{"id":"owner","online":true,"feed_tail":true}"#.utf8))
        #expect(manager.feedTail == true)
        let api = hub.client.manager(manager.id)
        await tasks.showFeed("conversation", owner: owner, api: api, main: main, tail: true, refreshTodos: false)?.value
        #expect(calls == 3)
        #expect(tasks.feed("conversation").map(\.id) == ["draft", "recent"])
        await tasks.olderFeed("conversation", through: .distantPast)?.value
        #expect(tasks.feed("conversation").map(\.id) == ["draft", "old", "recent"])
        for _ in 0..<2 { for refresh in tasks.reconnected() { await refresh.value } }
        #expect(calls == 7)
        tasks.hideFeed("conversation", owner: owner)
        #expect(tasks.reconnected().isEmpty)
    }

    @Test func leavingCancelsPendingAndRejectsALateOwner() async {
        let tasks = store(), owner = UUID(), hub = FakeHub()
        hub.onAsync("GET", Self.route) { request in
            if request.query["pending_cursor"] == nil {
                return Data(#"{"items":[],"watermark":"2026-02-01T00:00:00Z","pending_cursor":"p"}"#.utf8)
            }
            tasks.hideFeed("conversation", owner: owner)
            #expect(Task.isCancelled)
            return Data(#"{"items":[],"pending_items":[{"id":"late","conversation":"conversation","kind":"notice","at":"2025-01-01T00:00:00Z"}]}"#.utf8)
        }
        await tasks.showFeed("conversation", owner: owner, api: hub.client.manager("first"), main: false, tail: true, refreshTodos: false)?.value
        #expect(hub.sent("GET", Self.route).count == 2)
        #expect(tasks.feed("conversation").isEmpty)
        #expect(tasks.reconnected().isEmpty)
    }

    @Test func aRolledBackManagerDoesNotTreatAnOldPageAsATail() async {
        let tasks = store(), hub = FakeHub()
        tasks.received(FeedItem(id: "prior", conversation: "conversation", at: .now, kind: .notice))
        hub.on("GET", Self.route) { request in
            if request.query["tail"] != nil { return Data(#"{"items":[]}"#.utf8) }
            #expect(request.query == ["paginate":"1"])
            return Data(#"{"items":[],"next_cursor":""}"#.utf8)
        }
        await tasks.showFeed("conversation", owner: UUID(), api: hub.client, main: false, tail: true, refreshTodos: false)?.value
        #expect(hub.sent("GET", Self.route).count == 2)
    }

    @Test func revalidatingTheSameClearFloorAcceptsNewItemsButNotOlderPushes() async {
        let tasks = store(), hub = FakeHub()
        let page = #"{"items":[{"id":"latest","conversation":"conversation","kind":"notice","at":"2026-05-02T00:00:00Z"}],"clear_floor_at":"2026-05-01T00:00:00Z","watermark":"2026-05-03T00:00:00Z"}"#
        hub.on("GET", Self.route, json: page)
        await tasks.showFeed("conversation", owner: UUID(), api: hub.client, main: false, tail: true, refreshTodos: false)?.value
        tasks.resetFeedAfterClear("conversation", group: hub.client.group, at: nil, api: hub.client)
        await tasks.load("conversation", refreshTodos: false, api: hub.client)?.value
        tasks.received(FeedItem(id: "obsolete", conversation: "conversation", at: .distantPast, kind: .notice), group: hub.client.group)
        tasks.received(FeedItem(id: "fresh", conversation: "conversation", at: .distantFuture, kind: .notice), group: hub.client.group)
        #expect(tasks.feed("conversation").map(\.id) == ["latest", "fresh"])
    }

    @Test func pendingFailureDoesNotAdvanceWatermarkOrDropAPush() async {
        let tasks = TasksStore(toast: { _ in }), hub = FakeHub()
        var pendingReads = 0
        hub.on("GET", Self.route) { request in
            if request.query["pending_cursor"] == nil {
                #expect(request.query["tail"] == "200" && request.query["since"] == nil)
                return Data(#"{"items":[],"pending_cursor":"more","watermark":"2026-06-01T00:00:00Z"}"#.utf8)
            }
            pendingReads += 1
            if pendingReads == 1 { throw URLError(.timedOut) }
            tasks.received(FeedItem(id: "same", conversation: "conversation", at: .now, kind: .notice), group: hub.client.group)
            return Data(#"{"items":[],"pending_items":[{"id":"same","conversation":"conversation","kind":"message","at":"2026-01-01T00:00:00Z"}]}"#.utf8)
        }
        await tasks.showFeed("conversation", owner: UUID(), api: hub.client, main: false, tail: true, refreshTodos: false)?.value
        #expect(tasks.feedRecoveryPending.contains("conversation"))
        for task in tasks.reconnected() { await task.value }
        #expect(pendingReads == 2 && tasks.feedRecoveryPending.isEmpty)
        #expect(tasks.feed("conversation").map(\.kind) == [.notice])
    }

    /// What the tray lists and this device has not got (`ActionTrayContent.toRead`): plans and message cards come from the
    /// pending lane, however old, and cards from the hub's own list. The timeline and the watermark stay where they were.
    @Test func readsWhatTheTrayListsAndIsNotHere() async throws {
        var cards = 0
        let hub = FakeHub(), tasks = TasksStore(todoStore: TodoStore(cachedTodos: [], cacheWriter: nil, hubListChanged: {}),
                                               viewStore: AssistantViewsStore(), toast: { _ in }, refreshCards: { _ in cards += 1; return true }, connection: { _ in 1 })
        var listed = false, asked: [[String: String]] = []
        hub.on("GET", Self.route) { request in
            asked.append(request.query)
            guard listed else { return Data(#"{"items":[{"id":"recent","conversation":"conversation","kind":"notice","at":"2026-05-01T00:00:00Z"}],"watermark":"2026-06-01T00:00:00Z","pending_plan_ids":[]}"#.utf8) }
            if request.query["pending_cursor"] == nil {
                return Data(#"{"items":[{"id":"newest","conversation":"conversation","kind":"notice","at":"2026-06-02T00:00:00Z"}],"watermark":"2026-06-02T00:00:00Z","pending_cursor":"more","pending_plan_ids":["trip"],"plans":{"trip":{"id":"trip","conversation":"conversation","state":"open","tasks":[]}}}"#.utf8)
            }
            return Data(#"{"items":[],"pending_items":[{"id":"draft","conversation":"conversation","kind":"message","ref":"item","at":"2026-01-01T00:00:00Z"}]}"#.utf8)
        }
        await tasks.showFeed("conversation", owner: UUID(), api: hub.client, main: false, tail: true, refreshTodos: false)?.value
        listed = true
        asked = []
        await tasks.readTrayContents(for: "conversation", keys: ["message:draft", "plan:trip"])
        #expect(asked.map { $0["tail"] ?? $0["pending_cursor"] } == ["1", "more"] && cards == 0)
        #expect(tasks.messageItems(for: "conversation").map(\.id) == ["draft"])
        #expect(tasks.plans(for: "conversation")["trip"]?.state == .open)
        #expect(!tasks.feed("conversation").contains { $0.id == "newest" })
        await tasks.readTrayContents(for: "conversation", keys: ["card:gone"])
        // the hub's whole list does not have it: its row says so, and the feed's answer brings the hub's tray again
        #expect(cards == 1 && asked.count == 3 && asked.last?["tail"] == "1")
        #expect(tasks.trayContentOver("card:gone", for: "conversation") && !tasks.trayContentOver("card:other", for: "conversation"))
        await tasks.load("conversation", refreshTodos: false, api: hub.client)?.value
        #expect(asked.last?["since"] == "2026-06-01T00:00:00Z")
    }

    /// The hub has the newest draft in `items` alone. It is read there, once, and neither the timeline's place nor its
    /// watermark moves.
    @Test func readsTheNewestDraftTheTrayLists() async throws {
        let tasks = store(), hub = FakeHub()
        var listed = false, asked: [[String: String]] = []
        hub.on("GET", Self.route) { request in
            asked.append(request.query)
            guard listed else { return Data(#"{"items":[],"watermark":"2026-06-01T00:00:00Z","pending_plan_ids":[]}"#.utf8) }
            let draft = #"{"id":"draft","conversation":"conversation","kind":"message","ref":"item","at":"2026-06-02T00:00:00Z"}"#
            return Data(#"{"items":[\#(draft)],"pending_items":[\#(draft)],"watermark":"2026-06-02T00:00:00Z","older_cursor":"history","pending_plan_ids":[]}"#.utf8)
        }
        await tasks.showFeed("conversation", owner: UUID(), api: hub.client, main: false, tail: true, refreshTodos: false)?.value
        listed = true
        await tasks.readTrayContents(for: "conversation", keys: ["message:draft"])
        #expect(tasks.messageItems(for: "conversation").map(\.id) == ["draft"])
        #expect(tasks.olderCursor("conversation") == nil, "the timeline's cursor is another read's")
        await tasks.load("conversation", refreshTodos: false, api: hub.client)?.value
        #expect(asked.last?["since"] == "2026-06-01T00:00:00Z")
    }

    /// The hub refuses the conversation: its rows offer Retry and are not read again by themselves.
    @Test(arguments: [403, 404])
    func stopsReadingWhatTheHubRefuses(_ status: Int) async throws {
        let tasks = store(), hub = FakeHub()
        var refuses = false, asked = 0
        hub.on("GET", Self.route) { _ in
            asked += 1
            if refuses { throw APIError(status: status, message: "no") }
            return Data(#"{"items":[],"watermark":"2026-06-01T00:00:00Z","pending_plan_ids":[]}"#.utf8)
        }
        await tasks.showFeed("conversation", owner: UUID(), api: hub.client, main: false, tail: true, refreshTodos: false)?.value
        refuses = true
        asked = 0
        #expect(await tasks.readTrayContents(for: "conversation", keys: ["plan:trip"]) == nil)
        #expect(asked == 1 && tasks.trayContentFailed("plan:trip", for: "conversation"))
        #expect(!tasks.trayContentOver("plan:trip", for: "conversation"))
        #expect(await tasks.readTrayContents(for: "conversation", keys: ["plan:trip"]) == nil)
        #expect(asked == 1)
        await tasks.readTrayContents(for: "conversation", keys: ["plan:trip"], force: true)
        #expect(asked == 2)
    }

    @Test func managerSwitchRejectsARequestAlreadyInFlightAndScopesOtherPlans() async throws {
        let tasks = store(), hub = FakeHub(), owner = UUID()
        let first = hub.client.manager("first"), second = hub.client.manager("second")
        var late: Task<Void, Never>?
        hub.on("GET", Self.route) { request in
            if request.query["older_cursor"] != nil {
                late = tasks.showFeed("conversation", owner: owner, api: second, main: true, tail: true, refreshTodos: false)
                #expect(Task.isCancelled)
                return Data(#"{"items":[{"id":"late","conversation":"conversation","kind":"notice","at":"2025-01-01T00:00:00Z"}]}"#.utf8)
            }
            if request.headers[APIClient.managerHeader] == "first" {
                return Data(#"{"items":[],"watermark":"2026-06-01T00:00:00Z","older_cursor":"more","pending_plan_ids":["plan"],"plans":{"plan":{"id":"plan","conversation":"other","state":"open","tasks":[]}}}"#.utf8)
            }
            return Data(#"{"items":[],"watermark":"2026-06-01T00:00:00Z","pending_plan_ids":[]}"#.utf8)
        }
        await tasks.showFeed("conversation", owner: owner, api: first, main: true, tail: true, refreshTodos: false)?.value
        #expect(tasks.plans(for: "conversation")["plan"]?.state == .open)
        tasks.routes["conversation"] = "old-task"
        await tasks.olderFeed("conversation", through: nil)?.value
        await late?.value
        #expect(tasks.routes["conversation"] == nil)
        let unlisted = try JSON.decoder.decode(TaskPlan.self, from: Data(#"{"id":"unknown","conversation":"unlisted","state":"open","tasks":[]}"#.utf8))
        tasks.received(unlisted)
        #expect(late != nil && tasks.feed("conversation").isEmpty && tasks.plans(for: "conversation").isEmpty)
        #expect(tasks.feedAPI(for: "conversation")?.managerID == "second")
    }

    @Test func explicitHistorySurvivesTheTailBudgetUntilTheLastReaderLeaves() async {
        let tasks = store(), hub = FakeHub(), first = UUID(), second = UUID()
        let start = Date(timeIntervalSince1970: 1_700_000_000)
        hub.on("GET", Self.route) { request in
            if request.query["since"] != nil { return Data(#"{"items":[],"next_cursor":""}"#.utf8) }
            let page = request.query["older_cursor"].flatMap(Int.init) ?? 11
            let rows = (page * 200..<(page + 1) * 200).map { index in
                FeedItem(id: "id-\(index)", conversation: "conversation", at: start.addingTimeInterval(Double(index)), kind: .notice)
            }
            let encoded = String(decoding: try JSON.encoder.encode(rows), as: UTF8.self)
            let next = page == 0 ? "" : String(page - 1)
            return Data(#"{"items":\#(encoded),"watermark":"2026-06-01T00:00:00Z","older_cursor":"\#(next)"}"#.utf8)
        }
        for owner in [first, second] {
            await tasks.showFeed("conversation", owner: owner, api: hub.client, main: false, tail: true, refreshTodos: false)?.value
        }
        #expect(tasks.feed("conversation").count == 200)
        await tasks.olderFeed("conversation", through: start)?.value
        tasks.hideFeed("conversation", owner: first)
        #expect(tasks.feed("conversation").map(\.id) == (0..<2400).map { "id-\($0)" })
        tasks.hideFeed("conversation", owner: second)
        #expect(tasks.feed("conversation").isEmpty && tasks.reconnected().isEmpty)
    }

    @Test func aReturningReaderCanResumePureFeedHistoryWithoutPrefetchingOnEntry() async {
        let tasks = store(), hub = FakeHub(), owner = UUID()
        hub.on("GET", Self.route) { request in
            let page = request.query["older_cursor"].flatMap(Int.init) ?? 3
            return Data(#"{"items":[{"id":"card-\#(page)","conversation":"conversation","kind":"notice","at":"2026-01-0\#(page)T00:00:00Z"}],"watermark":"2026-01-04T00:00:00Z","older_cursor":"\#(page - 1)"}"#.utf8)
        }
        await tasks.showFeed("conversation", owner: owner, api: hub.client, main: false, tail: true, refreshTodos: false)?.value
        await tasks.olderFeed("conversation", through: nil)?.value
        tasks.hideFeed("conversation", owner: owner)
        await tasks.showFeed("conversation", owner: owner, api: hub.client, main: false, tail: true, refreshTodos: false)?.value
        #expect(tasks.feed("conversation").map(\.id) == ["card-3"])
        await tasks.resumeFeedHistory("conversation", owner: owner, through: nil)?.value
        #expect(tasks.feed("conversation").map(\.id) == ["card-2", "card-3"])
        tasks.hideFeed("conversation", owner: owner)
        let other = UUID()
        await tasks.showFeed("conversation", owner: other, api: hub.client, main: false, tail: true, refreshTodos: false)?.value
        await tasks.resumeFeedHistory("conversation", owner: other, through: nil)?.value
        #expect(tasks.feed("conversation").map(\.id) == ["card-3"])
    }

    @Test func unopenedFeedBoundsRepeatedEvidenceWithoutLosingActiveTasks() throws {
        let todo = try JSON.decoder.decode(TodoItem.self, from: Data(#"{"id":"active","title":"Example","origin":"conversation"}"#.utf8))
        let todos = TodoStore(cachedTodos: [todo], cacheWriter: nil, hubListChanged: {})
        let tasks = TasksStore(todoStore: todos, viewStore: AssistantViewsStore())
        let start = Date(timeIntervalSince1970: 1_700_000_000)
        tasks.received(FeedItem(id: "dispatch", conversation: "conversation", at: start, kind: .task, ref: "active"))
        for index in 1...2400 {
            tasks.received(FeedItem(id: "progress-\(index)", conversation: "conversation", at: start.addingTimeInterval(Double(index)), kind: .report, ref: "active"))
        }
        let rows = tasks.feed("conversation")
        #expect(rows.count <= 2048 && rows.first?.id == "dispatch" && rows.last?.id == "progress-2400")
    }

    @Test func indexedFeedKeepsOrderWithoutRepublishingDuplicates() {
        let buffer = FeedBuffer()
        let start = Date(timeIntervalSince1970: 1_700_000_000)
        let rows = (0..<20_000).map { FeedItem(id: "row-\($0)", conversation: "conversation", at: start.addingTimeInterval(Double($0)), kind: .notice) }
        buffer.insert([rows[0]], pending: [rows[0]])
        for offset in stride(from: 0, to: rows.count, by: 200) { buffer.insert(Array(rows[offset..<(offset + 200)])) }
        nonisolated(unsafe) var observed = false
        withObservationTracking { _ = buffer.item("row-1") } onChange: { observed = true }
        buffer.insert([rows[1], rows[1]])
        #expect(!observed && buffer.rows == rows)
        var moved = rows[1]
        moved.at = .distantFuture
        buffer.insert([moved, rows[3]])
        #expect(observed && buffer.rows.last == moved && buffer.item(rows[2].id) == rows[2])
        buffer.trim(to: 200) { _ in false }
        #expect(buffer.rows.count == 201 && buffer.rows.first == rows[0] && buffer.rows.last == moved)
    }

    @Test func aColdStartReadsEveryPage() async {
        let hub = FakeHub()
        let feed = FakeFeed(count: 1201)
        feed.serve(hub, route: Self.route)
        let tasks = store()
        await tasks.load("conversation", refreshTodos: false, api: hub.client)?.value
        let shown = tasks.feed("conversation")
        #expect(shown.count == 1201)
        #expect(shown.first?.id == "feed_0" && shown.last?.id == "feed_1200")
        // 500 + 500 + 201: the short third page is the last.
        #expect(hub.sent("GET", Self.route).count == 3)
    }

    @Test func aPushAfterTheLoadLeavesNothingBehindOnReconnect() async throws {
        let hub = FakeHub()
        let feed = FakeFeed(count: 1201)
        feed.serve(hub, route: Self.route)
        let tasks = store()
        await tasks.load("conversation", refreshTodos: false, api: hub.client)?.value

        // A new item comes as an event, then the socket drops and comes back with three more the app missed.
        feed.add(4)
        tasks.received(try JSON.decoder.decode(FeedItem.self, from: feed.json(1201)))
        for refresh in tasks.reconnected(api: hub.client) { await refresh.value }

        let shown = tasks.feed("conversation")
        #expect(shown.count == 1205)
        #expect(Set(shown.map(\.id)).count == 1205 && shown.last?.id == "feed_1204")
    }

    @Test func aHubThatNeverRunsOutStopsAtTheBound() async {
        let hub = FakeHub()
        let feed = FakeFeed(count: 0, endless: true)
        feed.serve(hub, route: Self.route)
        let tasks = store()
        await tasks.load("conversation", refreshTodos: false, api: hub.client)?.value
        #expect(hub.sent("GET", Self.route).count == 40)
    }
}

/// A conversation's feed on the fake hub: message items one second apart, answered as tasks.go does (after `since`,
/// oldest first, 500 at most). `endless`: every request gets a full page of new items.
private final class FakeFeed: @unchecked Sendable {
    private let lock = NSLock()
    private var count: Int
    private let endless: Bool
    private let start = Date(timeIntervalSince1970: 1_800_000_000)
    private let time: ISO8601DateFormatter = {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return f
    }()

    init(count: Int, endless: Bool = false) {
        self.count = count
        self.endless = endless
    }

    func add(_ n: Int) { lock.withLock { count += n } }

    private func object(_ i: Int) -> [String: Any] {
        ["id": "feed_\(i)", "conversation": "conversation", "kind": "message",
         "at": time.string(from: start.addingTimeInterval(TimeInterval(i)))]
    }

    func json(_ i: Int) throws -> Data { try JSONSerialization.data(withJSONObject: object(i)) }

    func serve(_ hub: FakeHub, route: String) {
        hub.on("GET", route) { [self] req in
            let page: [[String: Any]] = lock.withLock {
                let first = req.query["since"].flatMap { time.date(from: $0) }
                    .map { Int($0.timeIntervalSince(start)) + 1 } ?? 0
                if endless { count = first + 500 }
                return (first..<max(first, min(count, first + 500))).map(object)
            }
            return try JSONSerialization.data(withJSONObject: ["items": page])
        }
    }
}
