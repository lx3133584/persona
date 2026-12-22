import Foundation
import Observation
import Testing
@testable import Persona
import PersonaWire

@MainActor
private final class RunningTrayObservationFlag { var fired = false }

/// Regression tests for In Progress tray missing-row recovery (`GET /api/v1/todos/{id}`),
/// honest syncing/retry states, owner count deduction, and per-element lossy decoding of `TodosResponse`.
@MainActor
struct RunningTrayRecoveryTests {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private let conversation = "dir-example"

    private func iso(_ minutesAgo: Double) -> String {
        (now - minutesAgo * 60).formatted(.iso8601)
    }

    private func decode<T: Decodable>(_ json: [String: Any]) -> T {
        try! JSON.decoder.decode(T.self, from: JSONSerialization.data(withJSONObject: json))
    }

    private func makeTodoJSON(_ id: String, origin: String? = nil, done: Bool = false) -> [String: Any] {
        let conv = origin ?? conversation
        var obj: [String: Any] = [
            "id": id,
            "title": "Task \(id)",
            "origin": conv,
            "created_at": iso(20),
            "updated_at": iso(5),
            "agents": [["machine_id": "mac", "session_id": "sess_\(id)", "linked_at": iso(20)]],
            "supervision": ["supervisor": conv, "state": ""],
        ]
        if done { obj["done_at"] = iso(1) }
        return obj
    }

    private func makeTodo(_ id: String, origin: String? = nil, done: Bool = false, supervision: String? = nil,
                          ask: [String: Any]? = nil) -> TodoItem {
        var obj = makeTodoJSON(id, origin: origin, done: done)
        if let supervision {
            obj["supervision"] = ["supervisor": origin ?? conversation, "state": supervision]
        }
        if let ask { obj["ask"] = ask }
        return decode(obj)
    }

    private func makeWorkingSession(_ id: String) -> Session {
        decode([
            "machine_id": "mac",
            "session_id": "sess_\(id)",
            "title": "Agent \(id)",
            "cwd": "/tmp/example",
            "state": "working",
            "status": "working",
            "updated_at": iso(2),
            "state_since": iso(2),
            "todo": ["id": id, "title": "Task \(id)"],
        ])
    }

    private func makeRunningTray(_ ids: [String], n: Int? = nil, rev: Int = 1, epoch: String = "e1") -> ConversationTray {
        ConversationTray(
            epoch: ConversationTrayEpoch(epoch),
            rev: rev,
            asOf: 1000,
            entries: ConversationTrayEntries(
                running: ConversationTrayEntry(
                    n: n ?? ids.count,
                    rows: ids.map { ConversationTrayRow(key: ConversationTrayRowKey("task:\($0)")) }
                )
            )
        )
    }

    @Test func missingEightRunningRowsFetchByIDWithBoundedConcurrencyAndRecoverEightRows() async throws {
        let ids = (1...8).map { "run_\($0)" }
        let hub = FakeHub()
        var inFlight = 0
        var peakInFlight = 0
        var requestedIDs: [String] = []
        var continuations: [String: CheckedContinuation<Data, Error>] = [:]

        for id in ids {
            hub.onAsync("GET", "/api/v1/todos/\(id)") { _ in
                requestedIDs.append(id)
                inFlight += 1
                peakInFlight = max(peakInFlight, inFlight)
                defer { inFlight -= 1 }
                let response = try await withCheckedThrowingContinuation { continuation in
                    continuations[id] = continuation
                }
                return response
            }
        }

        let todoStore = TodoStore(cachedTodos: [], cacheWriter: nil, hubListChanged: {}, maxConcurrentLookups: 4)
        defer { todoStore.forget() }
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let model = AppModel()
        model.applySessions([MachineRef(group: "", id: "mac"): ids.map(makeWorkingSession)])
        let viewStore = AssistantViewsStore()

        let tray = makeRunningTray(ids)
        tasks.received(tray: tray, conversation: conversation, api: hub.client)
        // Let the first 4 bounded workers reach FakeHub's URLSession handler and suspend at the continuation gate.
        let gateDeadline = Date().addingTimeInterval(3.0)
        while continuations.count < 4 && Date() < gateDeadline {
            try await Task.sleep(for: .milliseconds(5))
        }

        #expect(peakInFlight == 4)
        #expect(requestedIDs.count == 4)

        let syncingContent = AssistantActionBar.content(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(syncingContent.count(.running) == 8)
        #expect(syncingContent.running.isEmpty)
        #expect(syncingContent.missingRunningTaskIDs == ids)
        #expect(syncingContent.runningSyncState == .syncing)

        // Release all 8 single-todo responses as queued tasks drain.
        var released = 0
        let drainDeadline = Date().addingTimeInterval(5.0)
        while released < ids.count && Date() < drainDeadline {
            if let (id, continuation) = continuations.first {
                continuations.removeValue(forKey: id)
                let data = try JSONSerialization.data(withJSONObject: ["todo": makeTodoJSON(id)])
                continuation.resume(returning: data)
                released += 1
            } else {
                try await Task.sleep(for: .milliseconds(5))
            }
        }
        await todoStore.waitForMissingTodoLookups()

        #expect(peakInFlight <= 4)
        #expect(Set(requestedIDs) == Set(ids))
        #expect(requestedIDs.count == 8)

        let recoveredContent = AssistantActionBar.content(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        let recoveredSummary = AssistantActionBar.collapsedSummary(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(recoveredContent.count(.running) == 8)
        #expect(recoveredSummary.count(.running) == 8)
        #expect(recoveredContent.running.map(\.id) == ids.map { "task:\($0)" })
        #expect(recoveredContent.missingRunningTaskIDs.isEmpty)
        #expect(recoveredContent.runningSyncState == .ready)

        // Receiving a newer tray with the same 8 tasks triggers zero additional detail fetches.
        tasks.received(tray: makeRunningTray(ids, rev: 2), conversation: conversation, api: hub.client)
        await todoStore.waitForMissingTodoLookups()
        #expect(requestedIDs.count == 8)
    }

    @Test func genuinelyEmptyRunningTrayShowsReadyEmptyState() {
        let todoStore = TodoStore(cachedTodos: [], cacheWriter: nil, hubListChanged: {})
        defer { todoStore.forget() }
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let model = AppModel()
        let viewStore = AssistantViewsStore()

        tasks.received(tray: makeRunningTray([], n: 0), conversation: conversation)

        let content = AssistantActionBar.content(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(content.count(.running) == 0)
        #expect(content.running.isEmpty)
        #expect(content.missingRunningTaskIDs.isEmpty)
        #expect(content.runningSyncState == .ready)
    }

    @Test func localNeedsYouAndVerifyOwnersDeductRunningCountWithoutDuplicatingRows() {
        let needsTodo = makeTodo(
            "t_needs",
            supervision: "needs_user",
            ask: ["verdict": "Choose option", "asked_at": iso(2), "outcome": "decide"]
        )
        let uncountedNeedsTodo = makeTodo(
            "t_uncounted_needs",
            supervision: "needs_user",
            ask: ["verdict": "Choose another", "asked_at": iso(2), "outcome": "decide"]
        )
        let verifyTodo = makeTodo("t_verify", supervision: "user_check")
        let activeTodo = makeTodo("t_active")

        let todoStore = TodoStore(
            cachedTodos: [needsTodo, uncountedNeedsTodo, verifyTodo, activeTodo],
            cacheWriter: nil,
            hubListChanged: {}
        )
        defer { todoStore.forget() }
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let model = AppModel()
        model.applySessions([MachineRef(group: "", id: "mac"): [makeWorkingSession("t_active")]])
        let viewStore = AssistantViewsStore()

        // Stale server rev still lists t_needs, t_verify, t_active, t_missing (and one uncounted owner row) under running.
        let staleTray = ConversationTray(
            epoch: ConversationTrayEpoch("e1"),
            rev: 1,
            asOf: 1000,
            entries: ConversationTrayEntries(
                running: ConversationTrayEntry(
                    n: 4,
                    rows: [
                        ConversationTrayRow(key: ConversationTrayRowKey("task:t_needs")),
                        ConversationTrayRow(key: ConversationTrayRowKey("task:t_verify")),
                        ConversationTrayRow(key: ConversationTrayRowKey("task:t_active")),
                        ConversationTrayRow(key: ConversationTrayRowKey("task:t_missing")),
                        ConversationTrayRow(key: ConversationTrayRowKey("task:t_uncounted_needs"), uncounted: true),
                    ]
                )
            )
        )
        tasks.received(tray: staleTray, conversation: conversation)

        let content = AssistantActionBar.content(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        let summary = AssistantActionBar.collapsedSummary(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(content.running.map(\.id) == ["task:t_active"])
        #expect(content.needsYou.map(\.id).contains("task:t_needs"))
        #expect(content.verify.map(\.id) == ["task:t_verify"])
        #expect(content.count(.running) == 2)
        #expect(summary.count(.running) == 2)
        #expect(content.missingRunningTaskIDs == ["t_missing"])
        #expect(content.runningSyncState == .ready)

        // When the sole server running task has already moved into local Needs You, running count deducts to 0 (no fake syncing).
        let onlyOwnerTray = makeRunningTray(["t_needs"], n: 1, rev: 2)
        tasks.received(tray: onlyOwnerTray, conversation: conversation)
        let afterMove = AssistantActionBar.content(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(afterMove.count(.running) == 0)
        #expect(afterMove.running.isEmpty)
        #expect(afterMove.missingRunningTaskIDs.isEmpty)
        #expect(afterMove.runningSyncState == .ready)
    }

    @Test func lookupFailureShowsRetryableStateWithoutStormAndRecoversOnManualRetry() async throws {
        let ids = (1...8).map { "fail_\($0)" }
        let hub = FakeHub()
        var shouldFail = true
        var calls = 0

        for id in ids {
            hub.on("GET", "/api/v1/todos/\(id)") { _ in
                calls += 1
                if shouldFail {
                    throw APIError(status: 503, message: "temporarily unavailable")
                }
                return try JSONSerialization.data(withJSONObject: ["todo": makeTodoJSON(id)])
            }
        }

        let todoStore = TodoStore(cachedTodos: [], cacheWriter: nil, hubListChanged: {}, lookupRetryCooldown: 60)
        defer { todoStore.forget() }
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let model = AppModel()
        model.applySessions([MachineRef(group: "", id: "mac"): ids.map(makeWorkingSession)])
        let viewStore = AssistantViewsStore()

        tasks.received(tray: makeRunningTray(ids, rev: 1), conversation: conversation, api: hub.client)
        await todoStore.waitForMissingTodoLookups()

        #expect(calls == 8)
        let failedContent = AssistantActionBar.content(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(failedContent.count(.running) == 8)
        #expect(failedContent.running.isEmpty)
        #expect(failedContent.runningSyncState == .failed)

        // Repeated tray pushes during cooldown must not storm GET /api/v1/todos/{id}.
        tasks.received(tray: makeRunningTray(ids, rev: 2), conversation: conversation, api: hub.client)
        tasks.received(tray: makeRunningTray(ids, rev: 3), conversation: conversation, api: hub.client)
        await todoStore.waitForMissingTodoLookups()
        #expect(calls == 8)

        // Explicit manual Retry bypasses cooldown and restores all 8 rows.
        shouldFail = false
        tasks.syncMissingRunningTasks(for: conversation, ids: failedContent.missingRunningTaskIDs, force: true, api: hub.client)
        await todoStore.waitForMissingTodoLookups()

        #expect(calls == 16)
        let recovered = AssistantActionBar.content(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(recovered.running.map(\.id) == ids.map { "task:\($0)" })
        #expect(recovered.runningSyncState == .ready)
    }

    @Test func legacy405FallsBackToListRefreshWithoutRepeatingSingleRowReads() async throws {
        let ids = ["old_1", "old_2"]
        let hub = FakeHub()
        var singleRowCalls = 0
        var listCalls = 0

        for id in ids {
            hub.on("GET", "/api/v1/todos/\(id)") { _ in
                singleRowCalls += 1
                throw APIError(status: 405, message: "method not allowed")
            }
        }
        let listData = try JSONSerialization.data(withJSONObject: ["todos": ids.map { makeTodoJSON($0) }])
        hub.on("GET", "/api/v1/todos") { _ in
            listCalls += 1
            return listData
        }

        let todoStore = TodoStore(cachedTodos: [], cacheWriter: nil, hubListChanged: {}, maxConcurrentLookups: 1)
        defer { todoStore.forget() }
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })

        tasks.received(tray: makeRunningTray(ids, rev: 1), conversation: conversation, api: hub.client)
        await todoStore.waitForMissingTodoLookups()

        #expect(singleRowCalls == 1)
        #expect(listCalls >= 1)
        #expect(Set(todoStore.todos.map(\.id)) == Set(ids))
    }

    @Test func noManager404RemainsRetryableWithoutLockingLegacyRouteFallback() async throws {
        let id = "no_mgr_1"
        let hub = FakeHub()
        var singleRowCalls = 0
        var failNoManager = true
        let okPayload = try JSONSerialization.data(withJSONObject: ["todo": makeTodoJSON(id)])

        hub.on("GET", "/api/v1/todos/\(id)") { _ in
            singleRowCalls += 1
            if failNoManager {
                throw APIError(status: 404, message: "unknown assistant", fields: ["code": TodoNotThere.noManager])
            }
            return okPayload
        }

        let todoStore = TodoStore(cachedTodos: [], cacheWriter: nil, hubListChanged: {}, lookupRetryCooldown: 60)
        defer { todoStore.forget() }
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })

        tasks.received(tray: makeRunningTray([id], rev: 1), conversation: conversation, api: hub.client)
        await todoStore.waitForMissingTodoLookups()

        #expect(singleRowCalls == 1)
        #expect(tasks.todoLookupState(id) == .failed)

        // Manual Retry must still hit GET /api/v1/todos/{id} rather than treating the scope as an old 405 hub.
        failNoManager = false
        tasks.syncMissingRunningTasks(for: conversation, ids: [id], force: true, api: hub.client)
        await todoStore.waitForMissingTodoLookups()

        #expect(singleRowCalls == 2)
        #expect(todoStore.byID[id] != nil)
        #expect(tasks.todoLookupState(id) == .idle)

        // Verify resolveRunningSyncState evaluates isReloading lazily when rows are already visible or count is 0.
        var loadingEvaluations = 0
        let readyState = ActionTrayContent.resolveRunningSyncState(
            runningCount: 1,
            visibleRunningRows: 1,
            missingTaskIDs: [],
            lookupState: { _ in .idle },
            isReloading: {
                loadingEvaluations += 1
                return true
            }
        )
        #expect(readyState == .ready)
        #expect(loadingEvaluations == 0)
    }

    @Test func lossyTodosResponseDecodesEightValidRowsAlongsideMalformedEntryAndRecordsCodingPath() async throws {
        let ids = (1...8).map { "good_\($0)" }
        var goodObjects = ids.map { makeTodoJSON($0) }
        // Mutate optional evolving fields on the first valid task to verify TodoItem field-level fault tolerance.
        goodObjects[0]["brief"] = "unexpected-string-format"
        goodObjects[0]["item_type"] = 999
        goodObjects[0]["stage"] = 42
        goodObjects[0]["spaces"] = ["bad-space", ["machine_id": "mac", "space": "repo", "linked_at": "bad-date"]]
        goodObjects[0]["agents"] = [
            "bad-agent",
            ["machine_id": "mac", "session_id": "sess_good_1", "linked_at": "bad-date"],
        ]

        let missingIDRow: [String: Any] = ["title": "Corrupted missing id", "origin": conversation]
        let badDoneAtRow: [String: Any] = [
            "id": "corrupt_done_at",
            "title": "Corrupted done_at",
            "origin": conversation,
            "done_at": 12345,
        ]
        var mixed: [Any] = [goodObjects[0], missingIDRow, goodObjects[1], badDoneAtRow]
        for obj in goodObjects.dropFirst(2) {
            mixed.append(obj)
        }

        let payload = try JSONSerialization.data(withJSONObject: ["todos": mixed])
        let decoded = try JSON.decoder.decode(APIClient.TodosResponse.self, from: payload)

        #expect(decoded.todos.map(\.id) == ids)
        #expect(decoded.todos[0].agents.map(\.sessionID) == ["sess_good_1"])
        #expect(decoded.todos[0].spaces?.map(\.space) == ["repo"])
        #expect(decoded.droppedCodingPaths.count == 2)
        #expect(decoded.droppedCodingPaths.contains("todos[1].id"))
        #expect(decoded.droppedCodingPaths.contains("todos[3].done_at"))

        // End-to-end through TodoStore.refresh and AssistantActionBar.content: all 8 rows render cleanly.
        let hub = FakeHub()
        hub.on("GET", "/api/v1/todos") { _ in payload }
        let todoStore = TodoStore(cachedTodos: [], cacheWriter: nil, hubListChanged: {})
        defer { todoStore.forget() }
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let model = AppModel()
        model.applySessions([MachineRef(group: "", id: "mac"): ids.map(makeWorkingSession)])
        let viewStore = AssistantViewsStore()

        await todoStore.refresh(api: hub.client)
        tasks.received(tray: makeRunningTray(ids), conversation: conversation, api: hub.client)

        let content = AssistantActionBar.content(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(content.count(.running) == 8)
        #expect(content.running.map(\.id) == ids.map { "task:\($0)" })
        #expect(content.runningSyncState == .ready)
    }

    @Test func singleTodoRecoveryInvalidatesStaleListETagAndIsolatesUnrelatedConversations() async throws {
        let hub = FakeHub()
        let todoA = makeTodo("convA_run", origin: "convA")
        let todoBJSON = makeTodoJSON("convB_missing", origin: "convB")
        var listReads = 0
        var lastEtagSent: String?

        hub.on("GET", "/api/v1/todos/convB_missing") { _ in
            try JSONSerialization.data(withJSONObject: ["todo": todoBJSON])
        }

        let todoStore = TodoStore(
            cachedTodos: [todoA],
            cacheWriter: nil,
            hubListChanged: {},
            read: { _, etag in
                listReads += 1
                lastEtagSent = etag
                if listReads == 1 {
                    return TodosPage(list: [todoA], etag: "etag-v1")
                }
                return TodosPage(list: [todoA, self.makeTodo("convB_missing", origin: "convB")], etag: "etag-v2")
            }
        )
        defer { todoStore.forget() }
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let model = AppModel()
        let viewStore = AssistantViewsStore()

        await todoStore.refresh(api: hub.client)
        #expect(lastEtagSent == nil)

        // Observe convA's collapsed summary (P5): convB's lookup state changes must not invalidate convA.
        let invalidated = RunningTrayObservationFlag()
        withObservationTracking {
            _ = AssistantActionBar.collapsedSummary("convA", now: now, store: tasks, model: model, viewStore: viewStore)
        } onChange: {
            MainActor.assumeIsolated { invalidated.fired = true }
        }

        tasks.received(tray: makeRunningTray(["convB_missing"]), conversation: "convB", api: hub.client)
        await todoStore.waitForMissingTodoLookups()

        #expect(!invalidated.fired, "convB missing-row lookup must not invalidate convA collapsed summary")
        #expect(todoStore.byID["convB_missing"] != nil)

        // Next list refresh must not send stale etag-v1 after single-row recovery merged a new item.
        await todoStore.refresh(api: hub.client)
        #expect(lastEtagSent == nil)
        #expect(todoStore.byID["convB_missing"] != nil)
    }

    @Test func delayedDetailResponseNeverOverwritesNewerListStateViewOrLocalCloseAndNeverResurrectsDeletedTask() async throws {
        let hub = FakeHub()
        var detailContinuations: [String: CheckedContinuation<ViewedTodo, Error>] = [:]
        var listItems: [TodoItem] = []
        var listViews: [String: TodoSummary] = [:]

        let oldRunningView = TodoSummary(phase: .working, section: .working, reason: .agentRunning, rank: 0)
        let newerVerifyView = TodoSummary(phase: .needsYou, section: .needsYou, reason: .ownerDecides, rank: 0)

        let todoStore = TodoStore(
            cachedTodos: [],
            cacheWriter: nil,
            hubListChanged: {},
            read: { _, _ in TodosPage(list: listItems, views: listViews) },
            readOne: { _, id in
                try await withCheckedThrowingContinuation { continuation in
                    detailContinuations[id] = continuation
                }
            }
        )
        defer { todoStore.forget() }

        // 1. Delayed detail GET vs newer list landing with user_check + newer view.
        todoStore.fetchMissingTodos(["stale_list"], api: hub.client)
        for _ in 0..<20 where detailContinuations["stale_list"] == nil { await Task.yield() }
        #expect(detailContinuations["stale_list"] != nil)

        let newerVerifyTodo = makeTodo("stale_list", supervision: "user_check")
        listItems = [newerVerifyTodo]
        listViews = ["stale_list": newerVerifyView]
        await todoStore.refresh(api: hub.client)
        #expect(todoStore.byID["stale_list"]?.supervision?.state == "user_check")
        #expect(todoStore.views["stale_list"] == newerVerifyView)

        let oldRunningTodo = makeTodo("stale_list")
        detailContinuations.removeValue(forKey: "stale_list")?
            .resume(returning: ViewedTodo(todo: oldRunningTodo, view: oldRunningView))
        await todoStore.waitForMissingTodoLookups()

        #expect(todoStore.byID["stale_list"]?.supervision?.state == "user_check")
        #expect(todoStore.views["stale_list"] == newerVerifyView)
        #expect(todoStore.lookupState("stale_list") == .idle)

        // 2. Delayed detail GET vs local toggleDone (close).
        let closedJSON = makeTodoJSON("stale_close", done: true)
        hub.on("PATCH", "/api/v1/todos/stale_close") { _ in
            try JSONSerialization.data(withJSONObject: ["todo": closedJSON])
        }
        todoStore.fetchMissingTodos(["stale_close"], api: hub.client)
        for _ in 0..<20 where detailContinuations["stale_close"] == nil { await Task.yield() }
        let openCloseCandidate = makeTodo("stale_close")
        listItems = [newerVerifyTodo, openCloseCandidate]
        await todoStore.refresh(api: hub.client)
        _ = await todoStore.toggleDone(openCloseCandidate, done: true, api: hub.client).value
        #expect(todoStore.byID["stale_close"]?.doneAt != nil)

        detailContinuations.removeValue(forKey: "stale_close")?
            .resume(returning: ViewedTodo(todo: openCloseCandidate, view: oldRunningView))
        await todoStore.waitForMissingTodoLookups()
        #expect(todoStore.byID["stale_close"]?.doneAt != nil)

        // 3. Delayed detail GET vs local delete (must never resurrect and must not leave missing tray stuck syncing).
        hub.on("DELETE", "/api/v1/todos/stale_delete") { _ in Data("{\"ok\":true}".utf8) }
        todoStore.fetchMissingTodos(["stale_delete"], api: hub.client)
        for _ in 0..<20 where detailContinuations["stale_delete"] == nil { await Task.yield() }
        try await todoStore.delete(id: "stale_delete", api: hub.client)
        #expect(todoStore.byID["stale_delete"] == nil)

        detailContinuations.removeValue(forKey: "stale_delete")?
            .resume(returning: ViewedTodo(todo: makeTodo("stale_delete"), view: oldRunningView))
        await todoStore.waitForMissingTodoLookups()
        #expect(todoStore.byID["stale_delete"] == nil)
        #expect(todoStore.lookupState("stale_delete") == .failed)

        // 4. Delayed detail GET vs newer full list omitting the task (remote delete must not resurrect):
        // the stale 200 is discarded and triggers one fresh re-lookup; the hub's 404 settles as .gone (never .idle/.syncing).
        todoStore.fetchMissingTodos(["stale_remote_delete"], api: hub.client)
        for _ in 0..<20 where detailContinuations["stale_remote_delete"] == nil { await Task.yield() }
        listItems = [newerVerifyTodo]
        await todoStore.refresh(api: hub.client)
        #expect(todoStore.byID["stale_remote_delete"] == nil)

        detailContinuations.removeValue(forKey: "stale_remote_delete")?
            .resume(returning: ViewedTodo(todo: makeTodo("stale_remote_delete"), view: oldRunningView))
        for _ in 0..<20 where detailContinuations["stale_remote_delete"] == nil { await Task.yield() }
        #expect(detailContinuations["stale_remote_delete"] != nil)
        detailContinuations.removeValue(forKey: "stale_remote_delete")?
            .resume(throwing: APIError(status: 404, message: "not found", fields: ["code": TodoNotThere.goneCode]))
        await todoStore.waitForMissingTodoLookups()
        #expect(todoStore.byID["stale_remote_delete"] == nil)
        #expect(todoStore.lookupState("stale_remote_delete") == .gone)
    }

    @Test func staleDetailFenceNeverLeavesMissingRowStuckSyncing() async throws {
        let hub = FakeHub()
        var detailContinuations: [String: CheckedContinuation<ViewedTodo, Error>] = [:]
        var detailCalls: [String: Int] = [:]
        let view = TodoSummary(phase: .working, section: .working, reason: .agentRunning, rank: 0)

        let todoStore = TodoStore(
            cachedTodos: [],
            cacheWriter: nil,
            hubListChanged: {},
            read: { _, _ in TodosPage(list: []) },
            readOne: { _, id in
                detailCalls[id, default: 0] += 1
                return try await withCheckedThrowingContinuation { continuation in
                    detailContinuations[id] = continuation
                }
            },
            maxConcurrentLookups: 1
        )
        defer { todoStore.forget() }
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let model = AppModel()
        model.applySessions([MachineRef(group: "", id: "mac"): [makeWorkingSession("q_1"), makeWorkingSession("q_2")]])
        let viewStore = AssistantViewsStore()

        // 1. q_1 is in flight and q_2 is queued; a concurrent full list omitting both lands.
        // q_1 discards its stale 200 and re-fetches once cleanly; queued q_2 refreshes its read baseline and fetches cleanly.
        tasks.received(tray: makeRunningTray(["q_1", "q_2"], rev: 1), conversation: conversation, api: hub.client)
        for _ in 0..<20 where detailContinuations["q_1"] == nil { await Task.yield() }
        #expect(detailCalls["q_1"] == 1)
        #expect(detailCalls["q_2"] == nil)

        await todoStore.refresh(api: hub.client)

        // Complete q_1's stale response -> must not insert yet, must enqueue fresh retry, and start queued q_2 next.
        detailContinuations.removeValue(forKey: "q_1")?
            .resume(returning: ViewedTodo(todo: makeTodo("q_1"), view: view))
        for _ in 0..<20 where detailContinuations["q_2"] == nil { await Task.yield() }
        #expect(todoStore.byID["q_1"] == nil)
        #expect(detailCalls["q_2"] == 1)

        // Complete q_2 (freshly sent after the list read) -> q_1's single fresh retry starts next.
        detailContinuations.removeValue(forKey: "q_2")?
            .resume(returning: ViewedTodo(todo: makeTodo("q_2"), view: view))
        for _ in 0..<20 where detailContinuations["q_1"] == nil { await Task.yield() }
        #expect(todoStore.byID["q_2"] != nil)
        #expect(detailCalls["q_1"] == 2)

        detailContinuations.removeValue(forKey: "q_1")?
            .resume(returning: ViewedTodo(todo: makeTodo("q_1"), view: view))
        await todoStore.waitForMissingTodoLookups()

        let recovered = AssistantActionBar.content(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(recovered.running.map(\.id) == ["task:q_1", "task:q_2"])
        #expect(recovered.runningSyncState == .ready)

        // 2. Repeated racing list reads bound stale retries to 1 and settle to .failed (Retry) — never .idle / stuck .syncing.
        let raceConv = "conv-race-fence"
        tasks.received(tray: makeRunningTray(["race_1"], rev: 1), conversation: raceConv, api: hub.client)
        for _ in 0..<20 where detailContinuations["race_1"] == nil { await Task.yield() }
        await todoStore.refresh(api: hub.client)
        detailContinuations.removeValue(forKey: "race_1")?
            .resume(returning: ViewedTodo(todo: makeTodo("race_1", origin: raceConv), view: view))

        for _ in 0..<20 where detailContinuations["race_1"] == nil { await Task.yield() }
        #expect(detailCalls["race_1"] == 2)
        await todoStore.refresh(api: hub.client)
        detailContinuations.removeValue(forKey: "race_1")?
            .resume(returning: ViewedTodo(todo: makeTodo("race_1", origin: raceConv), view: view))
        await todoStore.waitForMissingTodoLookups()

        #expect(detailCalls["race_1"] == 2)
        #expect(todoStore.byID["race_1"] == nil)
        #expect(todoStore.lookupState("race_1") == .failed)
        let raceContent = AssistantActionBar.content(raceConv, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(raceContent.count(.running) == 1)
        #expect(raceContent.running.isEmpty)
        #expect(raceContent.runningSyncState == .failed)
    }

    @Test func expandedConversationATraysStayIsolatedAndKeepFailedStateWhileConversationBRefreshesList() async throws {
        let hub = FakeHub()
        var listCall = 0
        var listContinuation: CheckedContinuation<TodosPage, Error>?
        let todoB = makeTodo("convB_task", origin: "convB")

        hub.on("GET", "/api/v1/todos/convA_missing") { _ in
            throw APIError(status: 503, message: "temporarily unavailable")
        }

        let todoStore = TodoStore(
            cachedTodos: [],
            cacheWriter: nil,
            hubListChanged: {},
            read: { _, _ in
                listCall += 1
                if listCall == 1 {
                    return TodosPage(list: [])
                }
                return try await withCheckedThrowingContinuation { continuation in
                    listContinuation = continuation
                }
            },
            lookupRetryCooldown: 60
        )
        defer { todoStore.forget() }
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let model = AppModel()
        let viewStore = AssistantViewsStore()

        // Complete initial cold-start list load, then fail convA's missing task lookup so convA sits in .failed.
        await todoStore.refresh(api: hub.client)
        tasks.received(tray: makeRunningTray(["convA_missing"], rev: 1), conversation: "convA", api: hub.client)
        await todoStore.waitForMissingTodoLookups()

        let initialRunning = AssistantActionBar.content(
            "convA", includeRunningSyncState: true, now: now, store: tasks, model: model, viewStore: viewStore
        )
        #expect(initialRunning.runningSyncState == .failed)

        // Track both expanded Needs You (includeRunningSyncState: false) and expanded In Progress (includeRunningSyncState: true) on convA.
        let needsYouInvalidated = RunningTrayObservationFlag()
        withObservationTracking {
            _ = AssistantActionBar.content(
                "convA", includeRunningSyncState: false, now: now, store: tasks, model: model, viewStore: viewStore
            )
        } onChange: {
            MainActor.assumeIsolated { needsYouInvalidated.fired = true }
        }

        let runningInvalidated = RunningTrayObservationFlag()
        withObservationTracking {
            _ = AssistantActionBar.content(
                "convA", includeRunningSyncState: true, now: now, store: tasks, model: model, viewStore: viewStore
            )
        } onChange: {
            MainActor.assumeIsolated { runningInvalidated.fired = true }
        }

        // Trigger a merged list refresh for convB (suspended in flight while TodoStore.loading == true).
        let refreshTask = Task { await todoStore.refresh(api: hub.client, afterCurrent: true) }
        for _ in 0..<20 where listContinuation == nil { await Task.yield() }
        #expect(todoStore.loading == true)
        #expect(!needsYouInvalidated.fired, "B's list loading must not invalidate convA with Needs You expanded")
        #expect(!runningInvalidated.fired, "B's list loading must not invalidate convA with In Progress expanded")

        // While B's merged list read is in flight, convA must stay .failed (never switch back to .syncing).
        let duringBLoad = AssistantActionBar.content(
            "convA", includeRunningSyncState: true, now: now, store: tasks, model: model, viewStore: viewStore
        )
        #expect(duringBLoad.runningSyncState == .failed)

        // Complete B's list refresh with only convB's task: convA still must not invalidate.
        listContinuation?.resume(returning: TodosPage(list: [todoB]))
        await refreshTask.value
        #expect(todoStore.byID["convB_task"] != nil)
        #expect(!needsYouInvalidated.fired)
        #expect(!runningInvalidated.fired)
    }

    @Test func legacy405RecoversAfterSameManagerUpgradesViaSingleProbeRetryAndTTLExpiry() async throws {
        let ids = ["upg_1", "upg_2"]
        let hub = FakeHub()
        var upgraded = false
        var singleRowCalls: [String] = []
        var listCalls = 0
        var clock = now

        for id in ids + ["ttl_1", "ttl_2"] {
            hub.on("GET", "/api/v1/todos/\(id)") { _ in
                singleRowCalls.append(id)
                if !upgraded {
                    throw APIError(status: 405, message: "method not allowed")
                }
                return try JSONSerialization.data(withJSONObject: ["todo": makeTodoJSON(id)])
            }
        }
        hub.on("GET", "/api/v1/todos") { _ in
            listCalls += 1
            return Data("{\"todos\":[]}".utf8)
        }

        var v1 = TodoStore.V1.live
        v1.now = { clock }
        let todoStore = TodoStore(
            cachedTodos: [],
            cacheWriter: nil,
            hubListChanged: {},
            lookupRetryCooldown: 15,
            lookupRouteRefusedTTL: 300,
            maxConcurrentLookups: 4,
            v1: v1
        )
        defer { todoStore.forget() }
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })

        // 1. 405 -> list fallback still omits rows -> both settle .failed.
        tasks.received(tray: makeRunningTray(ids, rev: 1), conversation: conversation, api: hub.client)
        await todoStore.waitForMissingTodoLookups()
        let callsAfterFirst = singleRowCalls.count
        #expect(listCalls == 1)
        #expect(tasks.todoLookupState("upg_1") == .failed)
        #expect(tasks.todoLookupState("upg_2") == .failed)

        // 2. Automatic tray pushes while unsupported + in cooldown send zero single-row calls.
        tasks.received(tray: makeRunningTray(ids, rev: 2), conversation: conversation, api: hub.client)
        await todoStore.waitForMissingTodoLookups()
        #expect(singleRowCalls.count == callsAfterFirst)

        // 3. Manual Retry while STILL 405 sends only ONE single-item probe (not 2) + one list fallback.
        tasks.syncMissingRunningTasks(for: conversation, ids: ids, force: true, api: hub.client)
        await todoStore.waitForMissingTodoLookups()
        #expect(singleRowCalls.count == callsAfterFirst + 1)
        #expect(listCalls == 2)
        #expect(tasks.todoLookupState("upg_1") == .failed)
        #expect(tasks.todoLookupState("upg_2") == .failed)

        // 4. Same manager upgrades to 200 -> manual Retry clears latch on probe 200 and recovers both rows.
        upgraded = true
        let callsBeforeUpgradeRetry = singleRowCalls.count
        tasks.syncMissingRunningTasks(for: conversation, ids: ids, force: true, api: hub.client)
        await todoStore.waitForMissingTodoLookups()
        #expect(singleRowCalls.count == callsBeforeUpgradeRetry + 2)
        #expect(todoStore.byID["upg_1"] != nil)
        #expect(todoStore.byID["upg_2"] != nil)
        #expect(tasks.todoLookupState("upg_1") == .idle)
        #expect(tasks.todoLookupState("upg_2") == .idle)

        // 5. Re-verify TTL expiry re-probe without manual Retry.
        upgraded = false
        let ttlIDs = ["ttl_1", "ttl_2"]
        tasks.received(tray: makeRunningTray(ttlIDs, rev: 3), conversation: conversation, api: hub.client)
        await todoStore.waitForMissingTodoLookups()
        #expect(tasks.todoLookupState("ttl_1") == .failed)
        let callsBeforeTTL = singleRowCalls.count

        upgraded = true
        clock = clock.addingTimeInterval(301)
        tasks.received(tray: makeRunningTray(ttlIDs, rev: 4), conversation: conversation, api: hub.client)
        await todoStore.waitForMissingTodoLookups()
        #expect(singleRowCalls.count == callsBeforeTTL + 2)
        #expect(todoStore.byID["ttl_1"] != nil)
        #expect(todoStore.byID["ttl_2"] != nil)
    }

    @Test func parentMigratingToNeedsYouOrVerifyPreservesRunningChildAndCountWhileWholeGroupMigrationDeductsToZero() {
        var parentJSON = makeTodoJSON("grp_parent")
        parentJSON["supervision"] = ["supervisor": conversation, "state": "user_check"]
        let parentTodo: TodoItem = decode(parentJSON)

        var childJSON = makeTodoJSON("grp_child")
        childJSON["part_of"] = "grp_parent"
        let childTodo: TodoItem = decode(childJSON)

        var grandJSON = makeTodoJSON("grp_grand")
        grandJSON["part_of"] = "grp_child"
        let grandTodo: TodoItem = decode(grandJSON)

        let groupTray = ConversationTray(
            epoch: ConversationTrayEpoch("e1"),
            rev: 1,
            asOf: 1000,
            entries: ConversationTrayEntries(
                running: ConversationTrayEntry(
                    n: 1,
                    rows: [
                        ConversationTrayRow(key: ConversationTrayRowKey("task:grp_parent")),
                        ConversationTrayRow(key: ConversationTrayRowKey("task:grp_child"), root: ConversationTrayRowKey("task:grp_parent")),
                        ConversationTrayRow(key: ConversationTrayRowKey("task:grp_grand"), root: ConversationTrayRowKey("task:grp_parent")),
                    ]
                )
            )
        )

        let model = AppModel()
        model.applySessions([
            MachineRef(group: "", id: "mac"): [
                makeWorkingSession("grp_parent"),
                makeWorkingSession("grp_child"),
                makeWorkingSession("grp_grand"),
            ]
        ])
        let viewStore = AssistantViewsStore()

        // Case 1: Only parent P migrated to To Verify while child C (and grandchild G under C) continue running.
        let todoStore1 = TodoStore(cachedTodos: [parentTodo, childTodo, grandTodo], cacheWriter: nil, hubListChanged: {})
        defer { todoStore1.forget() }
        let tasks1 = TasksStore(todoStore: todoStore1, toast: { _ in })
        tasks1.received(tray: groupTray, conversation: conversation)

        let content1 = AssistantActionBar.content(conversation, now: now, store: tasks1, model: model, viewStore: viewStore)
        #expect(content1.count(.verify) == 1)
        #expect(content1.verify.map(\.id) == ["task:grp_parent"])
        #expect(content1.count(.running) == 1)
        #expect(content1.running.map(\.id) == ["task:grp_child"])
        #expect(content1.runningSyncState == .ready)
        let collapsed1 = AssistantActionBar.collapsedSummary(conversation, now: now, store: tasks1, model: model, viewStore: viewStore)
        #expect(collapsed1.runningCount == 1)

        // Case 2: Whole group (parent, child, and grandchild) migrated to To Verify -> count deducts to 0, genuine empty state.
        var childVerifyJSON = childJSON
        childVerifyJSON["supervision"] = ["supervisor": conversation, "state": "user_check"]
        var grandVerifyJSON = grandJSON
        grandVerifyJSON["supervision"] = ["supervisor": conversation, "state": "user_check"]
        let todoStore2 = TodoStore(
            cachedTodos: [parentTodo, decode(childVerifyJSON), decode(grandVerifyJSON)],
            cacheWriter: nil,
            hubListChanged: {}
        )
        defer { todoStore2.forget() }
        let tasks2 = TasksStore(todoStore: todoStore2, toast: { _ in })
        tasks2.received(tray: groupTray, conversation: conversation)

        let content2 = AssistantActionBar.content(conversation, now: now, store: tasks2, model: model, viewStore: viewStore)
        #expect(content2.count(.running) == 0)
        #expect(content2.running.isEmpty)
        #expect(content2.runningSyncState == .ready)
        let collapsed2 = AssistantActionBar.collapsedSummary(conversation, now: now, store: tasks2, model: model, viewStore: viewStore)
        #expect(collapsed2.runningCount == 0)
    }

    @Test func parentMigratingToVerifyExcludesUncountedPromotedChildrenFromRunningCount() {
        var parentJSON = makeTodoJSON("grp_parent")
        parentJSON["supervision"] = ["supervisor": conversation, "state": "user_check"]
        let parentTodo: TodoItem = decode(parentJSON)

        var countedChildJSON = makeTodoJSON("grp_counted")
        countedChildJSON["part_of"] = "grp_parent"
        let countedChildTodo: TodoItem = decode(countedChildJSON)

        var uncountedChildJSON = makeTodoJSON("grp_uncounted")
        uncountedChildJSON["part_of"] = "grp_parent"
        let uncountedChildTodo: TodoItem = decode(uncountedChildJSON)

        let model = AppModel()
        model.applySessions([
            MachineRef(group: "", id: "mac"): [
                makeWorkingSession("grp_parent"),
                makeWorkingSession("grp_counted"),
                makeWorkingSession("grp_uncounted"),
            ]
        ])
        let viewStore = AssistantViewsStore()

        // Case 1: Hub n=1, parent moves to To Verify with 2 drawable children (1 counted, 1 uncounted) -> badge stays 1 (not 2).
        let mixedTray = ConversationTray(
            epoch: ConversationTrayEpoch("e1"),
            rev: 1,
            asOf: 1000,
            entries: ConversationTrayEntries(
                running: ConversationTrayEntry(
                    n: 1,
                    rows: [
                        ConversationTrayRow(key: ConversationTrayRowKey("task:grp_parent")),
                        ConversationTrayRow(key: ConversationTrayRowKey("task:grp_counted"), root: ConversationTrayRowKey("task:grp_parent")),
                        ConversationTrayRow(key: ConversationTrayRowKey("task:grp_uncounted"), root: ConversationTrayRowKey("task:grp_parent"), uncounted: true),
                    ]
                )
            )
        )
        let todoStore1 = TodoStore(cachedTodos: [parentTodo, countedChildTodo, uncountedChildTodo], cacheWriter: nil, hubListChanged: {})
        defer { todoStore1.forget() }
        let tasks1 = TasksStore(todoStore: todoStore1, toast: { _ in })
        tasks1.received(tray: mixedTray, conversation: conversation)

        let content1 = AssistantActionBar.content(conversation, now: now, store: tasks1, model: model, viewStore: viewStore)
        #expect(content1.count(.running) == 1)
        #expect(content1.running.map(\.id) == ["task:grp_counted", "task:grp_uncounted"])
        #expect(AssistantActionBar.collapsedSummary(conversation, now: now, store: tasks1, model: model, viewStore: viewStore).runningCount == 1)

        // Case 2 (paired): Both promoted children are counted -> badge accurately reflects 2 independent counted groups.
        let bothCountedTray = ConversationTray(
            epoch: ConversationTrayEpoch("e1"),
            rev: 2,
            asOf: 1001,
            entries: ConversationTrayEntries(
                running: ConversationTrayEntry(
                    n: 1,
                    rows: [
                        ConversationTrayRow(key: ConversationTrayRowKey("task:grp_parent")),
                        ConversationTrayRow(key: ConversationTrayRowKey("task:grp_counted"), root: ConversationTrayRowKey("task:grp_parent")),
                        ConversationTrayRow(key: ConversationTrayRowKey("task:grp_uncounted"), root: ConversationTrayRowKey("task:grp_parent")),
                    ]
                )
            )
        )
        tasks1.received(tray: bothCountedTray, conversation: conversation)
        let content2 = AssistantActionBar.content(conversation, now: now, store: tasks1, model: model, viewStore: viewStore)
        #expect(content2.count(.running) == 2)
        #expect(AssistantActionBar.collapsedSummary(conversation, now: now, store: tasks1, model: model, viewStore: viewStore).runningCount == 2)

        // Case 3: Only uncounted child survives after counted parent moves to To Verify -> badge deducts to 0 while keeping row visible.
        let onlyUncountedTray = ConversationTray(
            epoch: ConversationTrayEpoch("e1"),
            rev: 3,
            asOf: 1002,
            entries: ConversationTrayEntries(
                running: ConversationTrayEntry(
                    n: 1,
                    rows: [
                        ConversationTrayRow(key: ConversationTrayRowKey("task:grp_parent")),
                        ConversationTrayRow(key: ConversationTrayRowKey("task:grp_uncounted"), root: ConversationTrayRowKey("task:grp_parent"), uncounted: true),
                    ]
                )
            )
        )
        tasks1.received(tray: onlyUncountedTray, conversation: conversation)
        let content3 = AssistantActionBar.content(conversation, now: now, store: tasks1, model: model, viewStore: viewStore)
        #expect(content3.count(.running) == 0)
        #expect(content3.running.map(\.id) == ["task:grp_uncounted"])
    }

    @Test func detailRecoveryDuringInitialMergedListPreservesBothDetailAndUnrelatedListRowsAndSetsHasLoadedOnce() async throws {
        let hub = FakeHub()
        var listCall = 0
        var firstListContinuation: CheckedContinuation<TodosPage, Error>?
        let detailView = TodoSummary(phase: .working, section: .working, reason: .agentRunning, rank: 0)
        let listView = TodoSummary(phase: .needsYou, section: .needsYou, reason: .ownerDecides, rank: 0)
        let detailTodo = makeTodo("detail_a")
        let unrelatedTodo = makeTodo("list_b")

        let todoStore = TodoStore(
            cachedTodos: [],
            cacheWriter: nil,
            hubListChanged: {},
            read: { _, _ in
                listCall += 1
                if listCall == 1 {
                    return try await withCheckedThrowingContinuation { continuation in
                        firstListContinuation = continuation
                    }
                }
                return TodosPage(list: [unrelatedTodo], views: ["list_b": listView])
            },
            readOne: { _, id in
                #expect(id == "detail_a")
                return ViewedTodo(todo: detailTodo, view: detailView)
            }
        )
        defer { todoStore.forget() }

        #expect(!todoStore.hasLoadedOnce)
        let initialListTask = Task { await todoStore.refresh(api: hub.client) }
        for _ in 0..<20 where firstListContinuation == nil { await Task.yield() }
        #expect(firstListContinuation != nil)

        // Detail A completes while initial merged list (with unrelated B) is still in flight.
        todoStore.fetchMissingTodos(["detail_a"], api: hub.client)
        await todoStore.waitForMissingTodoLookups()
        #expect(todoStore.byID["detail_a"] != nil)
        #expect(todoStore.views["detail_a"] == detailView)

        // Release initial merged list containing only unrelated B: must NOT be dropped; must keep A, add B, and mark hasLoadedOnce.
        firstListContinuation?.resume(returning: TodosPage(list: [unrelatedTodo], views: ["list_b": listView], etag: "etag-initial"))
        await initialListTask.value

        #expect(todoStore.hasLoadedOnce)
        #expect(todoStore.byID["detail_a"] != nil)
        #expect(todoStore.byID["list_b"] != nil)
        #expect(todoStore.views["detail_a"] == detailView)
        #expect(todoStore.views["list_b"] == listView)

        // A subsequent list read started AFTER detail_a completed confirming detail_a is absent removes detail_a cleanly.
        await todoStore.refresh(api: hub.client)
        #expect(todoStore.byID["detail_a"] == nil)
        #expect(todoStore.byID["list_b"] != nil)
    }

    @Test func crossManagerSameIDTaskFetchesAndIsolatesAcrossManagers() async throws {
        let sharedID = "shared_x"
        let convA = "conv-mgr-a"
        let convB = "conv-mgr-b"
        let hub = FakeHub()

        var todoAJSON = makeTodoJSON(sharedID, origin: convA)
        todoAJSON["title"] = "Assistant A Secret Task"
        todoAJSON["manager"] = "assistant"
        todoAJSON["agents"] = [["machine_id": "mac", "session_id": "sess_a_x", "linked_at": iso(20)]]
        let todoA: TodoItem = decode(todoAJSON)

        var todoBJSON = makeTodoJSON(sharedID, origin: convB)
        todoBJSON["title"] = "Work B Real Task"
        todoBJSON["manager"] = "work"
        todoBJSON["agents"] = [["machine_id": "mac", "session_id": "sess_b_x", "linked_at": iso(20)]]

        var childAJSON = makeTodoJSON("shared_child", origin: convA)
        childAJSON["title"] = "Child A"
        childAJSON["manager"] = "assistant"
        childAJSON["part_of"] = sharedID
        let childA: TodoItem = decode(childAJSON)

        var grandChildAJSON = makeTodoJSON("grand_a", origin: convA)
        grandChildAJSON["title"] = "Grandchild A"
        grandChildAJSON["manager"] = "assistant"
        grandChildAJSON["part_of"] = "shared_child"
        let grandChildA: TodoItem = decode(grandChildAJSON)

        var childBJSON = makeTodoJSON("shared_child", origin: convB)
        childBJSON["title"] = "Child B"
        childBJSON["manager"] = "work"
        childBJSON["part_of"] = sharedID
        let childB: TodoItem = decode(childBJSON)

        var grandChildBJSON = makeTodoJSON("grand_b", origin: convB)
        grandChildBJSON["title"] = "Grandchild B"
        grandChildBJSON["manager"] = "work"
        grandChildBJSON["part_of"] = "shared_child"
        let grandChildB: TodoItem = decode(grandChildBJSON)

        let viewBJSON: [String: Any] = ["section": "active", "reason": "work_b_view"]
        let viewB: TodoSummary = decode(viewBJSON)
        let ambiguousListView: TodoSummary = decode(["section": "active", "reason": "bare_list_view"])

        var requestedManagers: [String?] = []
        hub.on("GET", "/api/v1/todos/\(sharedID)") { request in
            let mgr = request.headers[APIClient.managerHeader]
            requestedManagers.append(mgr)
            #expect(mgr == "work")
            var row = todoBJSON
            row["view"] = viewBJSON // the hub answers `{"todo": row}`, the row's view inside it
            return try JSONSerialization.data(withJSONObject: ["todo": row])
        }

        let sessionA: Session = decode([
            "machine_id": "mac",
            "session_id": "sess_a_x",
            "title": "Agent A",
            "cwd": "/tmp/example-a",
            "state": "working",
            "status": "working",
            "manager": "assistant",
            "updated_at": iso(2),
            "state_since": iso(2),
            "todo": ["id": sharedID, "title": "Assistant A Secret Task"],
        ])
        let sessionB: Session = decode([
            "machine_id": "mac",
            "session_id": "sess_b_x",
            "title": "Agent B",
            "cwd": "/tmp/example-b",
            "state": "working",
            "status": "working",
            "manager": "work",
            "updated_at": iso(2),
            "state_since": iso(2),
            "todo": ["id": sharedID, "title": "Work B Real Task"],
        ])

        var firstListContinuation: CheckedContinuation<TodosPage, Error>?
        let todoStore = TodoStore(
            cachedTodos: [todoA, childA, grandChildA, childB, grandChildB],
            cacheWriter: nil,
            hubListChanged: {},
            read: { _, _ in
                try await withCheckedThrowingContinuation { continuation in
                    firstListContinuation = continuation
                }
            }
        )
        defer { todoStore.forget() }
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let model = AppModel()
        model.applySessions([MachineRef(group: "", id: "mac"): [sessionA, sessionB]])
        let viewStore = AssistantViewsStore()

        // Start an overlapping merged list read that only contains A:x (still missing B:x).
        let listTask = Task { await todoStore.refresh(api: hub.client) }
        for _ in 0..<20 where firstListContinuation == nil { await Task.yield() }

        // Receiving B's tray with task:shared_x MUST still fetch GET /api/v1/todos/shared_x with manager=work
        // even though A:shared_x is already cached locally.
        let clientA = hub.client.manager("assistant")
        let clientB = hub.client.manager("work")
        tasks.received(tray: makeRunningTray([sharedID], rev: 1), conversation: convA, api: clientA)
        tasks.received(tray: makeRunningTray([sharedID], rev: 1), conversation: convB, api: clientB)
        await todoStore.waitForMissingTodoLookups()

        #expect(requestedManagers == ["work"])
        #expect(todoStore.itemNow(sharedID, manager: "assistant")?.title == "Assistant A Secret Task")
        #expect(todoStore.itemNow(sharedID, manager: "work")?.title == "Work B Real Task")

        // When the pre-existing merged list lands with only A:x (plus bare-ID view), B:x recovered from detail must NOT be dropped,
        // B's scoped view must be preserved, and A must NOT inherit an ambiguous bare-ID view when both A:x and B:x coexist.
        firstListContinuation?.resume(returning: TodosPage(
            list: [todoA, childA, grandChildA, childB, grandChildB],
            views: [sharedID: ambiguousListView]
        ))
        await listTask.value

        #expect(todoStore.itemNow(sharedID, manager: "assistant")?.title == "Assistant A Secret Task")
        #expect(todoStore.itemNow(sharedID, manager: "work")?.title == "Work B Real Task")
        #expect(todoStore.view(sharedID, manager: "work") == viewB)
        #expect(todoStore.view(sharedID, manager: "assistant") == nil)
        #expect(todoStore.descendants(of: sharedID, manager: "assistant").map(\.title) == ["Child A", "Grandchild A"])
        #expect(todoStore.descendants(of: sharedID, manager: "work").map(\.title) == ["Child B", "Grandchild B"])

        // Both conversations resolve their own manager's row and never bleed across managers.
        let contentA = AssistantActionBar.content(convA, now: now, store: tasks, model: model, viewStore: viewStore)
        let contentB = AssistantActionBar.content(convB, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(contentA.running.map(\.id) == ["task:\(sharedID)"])
        #expect(contentB.running.map(\.id) == ["task:\(sharedID)"])
        #expect(contentA.runningSyncState == .ready)
        #expect(contentB.runningSyncState == .ready)
        #expect(tasks.todo(sharedID, manager: "assistant")?.title == "Assistant A Secret Task")
        #expect(tasks.todo(sharedID, manager: "work")?.title == "Work B Real Task")
        #expect(tasks.todoLookupState(sharedID, manager: "assistant") == .idle)
        #expect(tasks.todoLookupState(sharedID, manager: "work") == .idle)
    }

    @Test func standaloneAgentMissingRowRetryRefreshesSessionsAndRecoversFromFailureToReady() async throws {
        let hub = FakeHub()
        let standaloneKey = "agent:mac/orphan_agent_1"
        var todoCalls = 0
        var sessionCalls = 0
        var sessionsMode: String = "fail"
        var sessionContinuation: CheckedContinuation<Data, Error>?

        let standaloneSessionJSON: [String: Any] = [
            "machine_id": "mac",
            "session_id": "orphan_agent_1",
            "title": "Recovered Standalone Agent",
            "cwd": "/tmp/example",
            "state": "working",
            "status": "working",
            "updated_at": iso(1),
            "state_since": iso(1),
        ]

        hub.on("GET", "/api/v1/todos") { _ in
            todoCalls += 1
            return Data("{\"todos\":[]}".utf8)
        }
        hub.onAsync("GET", "/api/v1/sessions") { _ in
            sessionCalls += 1
            return try await withCheckedThrowingContinuation { continuation in
                sessionContinuation = continuation
            }
        }

        let todoStore = TodoStore(cachedTodos: [], cacheWriter: nil, hubListChanged: {})
        defer { todoStore.forget() }
        let model = AppModel()
        let tasks = TasksStore(
            todoStore: todoStore,
            toast: { _ in },
            refreshSessions: { api in await model.refreshRunningSessions(api: api) }
        )
        let viewStore = AssistantViewsStore()

        // Complete cold-start list load so empty running tray with n=1 sits in honest `.failed` state.
        await todoStore.refresh(api: hub.client)
        #expect(todoStore.hasLoadedOnce)

        let agentTray = ConversationTray(
            epoch: ConversationTrayEpoch("e1"),
            rev: 1,
            asOf: 1000,
            entries: ConversationTrayEntries(
                running: ConversationTrayEntry(
                    n: 1,
                    rows: [ConversationTrayRow(key: ConversationTrayRowKey(standaloneKey))]
                )
            )
        )
        tasks.received(tray: agentTray, conversation: conversation, api: hub.client)

        let initial = AssistantActionBar.content(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(initial.count(.running) == 1)
        #expect(initial.running.isEmpty)
        #expect(initial.missingRunningTaskIDs.isEmpty)
        #expect(initial.missingRunningAgentKeys == [standaloneKey])
        #expect(initial.runningSyncState == .failed)

        // Side 1 (negative): Retry while GET /api/v1/sessions fails (503) -> shows `.syncing` in flight, then honestly returns to `.failed`.
        let todosBefore = todoCalls
        tasks.syncMissingRunningTasks(
            for: conversation,
            ids: initial.missingRunningTaskIDs,
            force: true,
            hasMissingAgents: !initial.missingRunningAgentKeys.isEmpty,
            api: hub.client
        )
        let gate1 = Date().addingTimeInterval(3.0)
        while sessionContinuation == nil && Date() < gate1 {
            try await Task.sleep(for: .milliseconds(5))
        }
        #expect(sessionContinuation != nil)
        let inFlight = AssistantActionBar.content(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(inFlight.runningSyncState == .syncing)

        sessionContinuation?.resume(throwing: APIError(status: 503, message: "sessions unavailable"))
        sessionContinuation = nil
        await tasks.waitForRunningReloads()

        #expect(sessionCalls == 1)
        #expect(todoCalls > todosBefore)
        let afterFail = AssistantActionBar.content(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(afterFail.count(.running) == 1)
        #expect(afterFail.running.isEmpty)
        #expect(afterFail.missingRunningAgentKeys == [standaloneKey])
        #expect(afterFail.runningSyncState == .failed)

        // Side 2 (positive): Retry on the EXACT SAME standalone agent tray recovers the session and draws 1 row.
        sessionsMode = "ok"
        tasks.syncMissingRunningTasks(
            for: conversation,
            ids: afterFail.missingRunningTaskIDs,
            force: true,
            hasMissingAgents: !afterFail.missingRunningAgentKeys.isEmpty,
            api: hub.client
        )
        let gate2 = Date().addingTimeInterval(3.0)
        while sessionContinuation == nil && Date() < gate2 {
            try await Task.sleep(for: .milliseconds(5))
        }
        #expect(sessionContinuation != nil)
        #expect(sessionsMode == "ok")
        let sessionsPayload = try JSONSerialization.data(withJSONObject: ["sessions": [standaloneSessionJSON]])
        sessionContinuation?.resume(returning: sessionsPayload)
        sessionContinuation = nil
        await tasks.waitForRunningReloads()

        #expect(sessionCalls == 2)
        let recovered = AssistantActionBar.content(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(recovered.count(.running) == 1)
        #expect(recovered.running.map(\.id) == [standaloneKey])
        #expect(recovered.missingRunningAgentKeys.isEmpty)
        #expect(recovered.runningSyncState == .ready)
        let collapsedRecovered = AssistantActionBar.collapsedSummary(conversation, now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(collapsedRecovered.runningCount == 1)
    }
}
