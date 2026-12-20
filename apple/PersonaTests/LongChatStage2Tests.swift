import Foundation
import Observation
import PersonaWire
import Testing
@testable import Persona

/// Stage 2 tests covering static terminal historical task cards, composer PlanPill suppression on `allDone`,
/// inactive workflow on-demand loading, pre-parsed rich markdown/inline cards, collapsed action-bar on-demand
/// projection (with server tray + legacy hub fallback), shared dock indexing, subtask indexing, and isolation.
@MainActor
struct LongChatStage2Tests {
    @MainActor private final class Flag {
        var fired = false
    }

    private func makeSession(
        machine: String = "mac",
        id: String,
        state: String = "working",
        lastText: String? = nil,
        activity: String? = nil,
        rev: Int = 1
    ) throws -> Session {
        var json: [String: Any] = [
            "machine_id": machine,
            "session_id": id,
            "cwd": "/repo",
            "state": state,
            "status": state,
            "rev": rev,
        ]
        if let lastText { json["last_text"] = lastText }
        if let activity { json["activity"] = activity }
        return try JSON.decoder.decode(Session.self, from: JSONSerialization.data(withJSONObject: json))
    }

    private func makeInteraction(
        id: String,
        machine: String = "mac",
        session: String,
        createdAt: Date = Date(timeIntervalSince1970: 1_793_883_600),
        isDisplayMirror: Bool = false
    ) throws -> Interaction {
        var json: [String: Any] = [
            "id": id,
            "machine_id": machine,
            "session_id": session,
            "kind": "question",
            "title": "Need choice",
            "created_at": ISO8601DateFormatter().string(from: createdAt),
        ]
        if isDisplayMirror { json["display_mirror"] = true }
        return try JSON.decoder.decode(Interaction.self, from: JSONSerialization.data(withJSONObject: json))
    }

    private func makePlan(id: String, conversation: String, state: TaskPlan.State = .open, todoIDs: [String] = []) -> TaskPlan {
        TaskPlan(
            id: id,
            conversation: conversation,
            tasks: todoIDs.isEmpty
                ? [PlanTask(title: "Plan task", prompt: "Do work", machine: "mac", cwd: "/repo")]
                : todoIDs.enumerated().map { idx, tid in
                    PlanTask(title: "Task \(idx)", prompt: "Do work \(idx)", machine: "mac", cwd: "/repo", todoID: tid)
                },
            state: state,
            createdAt: Date(timeIntervalSince1970: 1_793_883_600)
        )
    }

    // MARK: - 1A. Terminal historical task cards vs live-card protection

    @Test func terminalSummaryFreezesCompletedCancelledCoveredAndSettledFailed() {
        let now = Date(timeIntervalSince1970: 1_794_000_000)
        let entry = DispatchedTasks.Entry(id: "todo:t1", todoID: "t1", title: "Ship patch", conversation: "convA")

        // Completed with supervisor review note
        let completed = TodoItem(
            id: "t1",
            title: "Ship patch",
            doneAt: now.addingTimeInterval(-3600),
            origin: "convA",
            doneBy: "review",
            supervision: TaskSupervision(state: "accepted", reviews: [TaskSupervision.Review(at: now.addingTimeInterval(-3600), verdict: "accepted", note: "Merged PR #42")])
        )
        let doneSummary = DispatchedTasks.terminalSummary(entry: entry, todo: completed, now: now)
        #expect(doneSummary?.outcome == .completed)
        #expect(doneSummary?.title == "Ship patch")
        #expect(doneSummary?.summary.contains("Merged PR #42") == true)
        #expect(doneSummary?.timestamp == completed.doneAt)
        #expect(doneSummary?.detailTodoID == "t1")

        // Cancelled with reason
        let cancelled = TodoItem(
            id: "t2",
            title: "Old migration",
            doneAt: now.addingTimeInterval(-7200),
            origin: "convA",
            cancelledAt: now.addingTimeInterval(-7200),
            cancelledReason: "Superseded by v2"
        )
        let cancelEntry = DispatchedTasks.Entry(id: "todo:t2", todoID: "t2", title: "Old migration", conversation: "convA")
        let cancelSummary = DispatchedTasks.terminalSummary(entry: cancelEntry, todo: cancelled, now: now)
        #expect(cancelSummary?.outcome == .cancelled)
        #expect(cancelSummary?.summary == "Superseded by v2")
        #expect(cancelSummary?.detailTodoID == "t2")

        // Covered plan slot
        let coveredEntry = DispatchedTasks.Entry(
            id: "plan:p1:0",
            todoID: nil,
            title: "Duplicate task",
            conversation: "convA",
            covered: true,
            coveredTodoID: "t_cover",
            coveredTodoTitle: "Existing work"
        )
        let coveredSummary = DispatchedTasks.terminalSummary(entry: coveredEntry, todo: nil, now: now)
        #expect(coveredSummary?.outcome == .covered)
        #expect(coveredSummary?.detailTodoID == "t_cover")
        #expect(coveredSummary?.summary.contains("Existing work") == true)

        // Settled failed-to-start (> 48h past shelveAfter)
        let oldFailTime = now.addingTimeInterval(-(TodoTriageLogic.shelveAfter + 600))
        let oldFailed = TodoItem(
            id: "t3",
            title: "Failed job",
            doneAt: oldFailTime,
            createdAt: oldFailTime,
            updatedAt: oldFailTime,
            origin: "convA",
            startError: "offline"
        )
        let failEntry = DispatchedTasks.Entry(id: "todo:t3", todoID: "t3", title: "Failed job", conversation: "convA")
        let failSummary = DispatchedTasks.terminalSummary(
            entry: failEntry,
            todo: oldFailed,
            startFailureLine: "Didn't start: computer offline",
            now: now
        )
        #expect(failSummary?.outcome == .failed)
        #expect(failSummary?.summary == "Didn't start: computer offline")
        #expect(failSummary?.detailTodoID == "t3")

        // Superseded failed-to-start settles immediately even when recent
        let recentFail = TodoItem(
            id: "t4",
            title: "Failed recent",
            doneAt: now.addingTimeInterval(-60),
            createdAt: now.addingTimeInterval(-60),
            updatedAt: now.addingTimeInterval(-60),
            origin: "convA",
            startError: "offline"
        )
        let sup = TodoSupersededInfo(todoID: "t_new", todoTitle: "Retried run", text: "Covered by “Retried run”")
        let supSummary = DispatchedTasks.terminalSummary(
            entry: DispatchedTasks.Entry(id: "todo:t4", todoID: "t4", title: "Failed recent", conversation: "convA"),
            todo: recentFail,
            superseded: sup,
            now: now
        )
        #expect(supSummary?.outcome == .covered)
        #expect(supSummary?.detailTodoID == "t_new")
    }

    @Test func terminalSummaryNeverFreezesLiveOrActionableCards() {
        let now = Date(timeIntervalSince1970: 1_794_000_000)
        let entry = DispatchedTasks.Entry(id: "todo:live", todoID: "live", title: "Live work", conversation: "convA")

        // 1. Open / running / reopened (doneAt == nil)
        let open = TodoItem(id: "live", title: "Live work", doneAt: nil, origin: "convA")
        #expect(DispatchedTasks.terminalSummary(entry: entry, todo: open, now: now) == nil)

        // 2. Reopened after completion (doneAt cleared, reopenedAt set)
        let reopened = TodoItem(id: "live", title: "Live work", doneAt: nil, origin: "convA", reopenedAt: now)
        #expect(DispatchedTasks.terminalSummary(entry: entry, todo: reopened, now: now) == nil)

        // 3. Recent actionable failed-to-start (< 48h, not superseded)
        let recentFail = TodoItem(
            id: "live",
            title: "Failed start",
            doneAt: now.addingTimeInterval(-3600),
            createdAt: now.addingTimeInterval(-3600),
            updatedAt: now.addingTimeInterval(-3600),
            origin: "convA",
            startError: "rpc closed"
        )
        #expect(DispatchedTasks.terminalSummary(entry: entry, todo: recentFail, now: now) == nil)

        // 4. Unanswered pending interaction even if doneAt is set
        let doneWithQuestion = TodoItem(id: "live", title: "Done with pending ask", doneAt: now.addingTimeInterval(-60), origin: "convA")
        #expect(DispatchedTasks.terminalSummary(entry: entry, todo: doneWithQuestion, hasPendingInteraction: true, now: now) == nil)

        // 5. Pending owner verification (`user_check`)
        let userCheck = TodoItem(
            id: "live",
            title: "Needs check",
            doneAt: nil,
            origin: "convA",
            supervision: TaskSupervision(state: "user_check")
        )
        #expect(DispatchedTasks.terminalSummary(entry: entry, todo: userCheck, now: now) == nil)

        // 6. Owner decision / open ask
        let openAsk = TodoItem(
            id: "live",
            title: "Needs decision",
            doneAt: nil,
            origin: "convA",
            ask: TodoAsk(outcome: "decide", verdict: "Pick A or B", askedAt: "2026-12-20T10:00:00Z")
        )
        #expect(DispatchedTasks.terminalSummary(entry: entry, todo: openAsk, now: now) == nil)

        // 7. Delivery waiting for owner acceptance
        let deliveryWait = TodoItem(
            id: "live",
            title: "Delivery gate",
            doneAt: nil,
            origin: "convA",
            delivery: TodoDelivery(state: "pr", gate: "Owner approval required", unblock: "user")
        )
        #expect(deliveryWait.delivery?.waitsForOwner == true)
        #expect(DispatchedTasks.terminalSummary(entry: entry, todo: deliveryWait, now: now) == nil)

        // 8. Fresh unseen concern report (< 24h)
        let freshConcern = TodoItem(
            id: "live",
            title: "Health concern",
            doneAt: now.addingTimeInterval(-600),
            origin: "convA",
            kind: "concern"
        )
        #expect(DispatchedTasks.terminalSummary(entry: entry, todo: freshConcern, now: now) == nil)

        // 9. Missing / still-loading todo (not covered)
        #expect(DispatchedTasks.terminalSummary(entry: entry, todo: nil, now: now) == nil)
    }

    @Test func perIDTodoCellIsolatesUnrelatedUpdatesAndRestoresOnReopen() async throws {
        let now = Date(timeIntervalSince1970: 1_794_000_000)
        let t1Done = TodoItem(id: "t1", title: "Done task", doneAt: now.addingTimeInterval(-3600), origin: "convA")
        let todoStore = TodoStore(cachedTodos: [t1Done], cacheWriter: nil, hubListChanged: {})
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })

        let t1Flag = Flag()
        withObservationTracking {
            _ = tasks.todo("t1")
        } onChange: {
            MainActor.assumeIsolated { t1Flag.fired = true }
        }

        // Mutating an unrelated todo in another conversation must NOT invalidate t1's cell.
        let hub = FakeHub()
        hub.on("POST", "/api/v1/todos", json: #"{"todo":{"id":"t2","title":"Other direction","origin":"convB"}}"#)
        _ = try await todoStore.create(title: "Other direction", api: hub.client)
        #expect(!t1Flag.fired, "unrelated todo mutation must not redraw t1")

        // Reopening t1 clears doneAt and MUST fire t1's cell so a static card immediately revives.
        hub.on("PATCH", "/api/v1/todos/t1", json: #"{"todo":{"id":"t1","title":"Done task","origin":"convA","done_at":null}}"#)
        _ = try await todoStore.update(id: "t1", done: false, api: hub.client)
        #expect(t1Flag.fired, "reopening t1 must immediately notify its per-ID cell")
        let revived = try #require(tasks.todo("t1"))
        #expect(revived.doneAt == nil)
        let entry = DispatchedTasks.Entry(id: "todo:t1", todoID: "t1", title: "Done task", conversation: "convA")
        #expect(DispatchedTasks.terminalSummary(entry: entry, todo: revived, now: now) == nil)
    }

    // MARK: - 1B. PlanPill removal on allDone

    @Test func composerPlanPillClearsOnAllDoneWhileKeepingInStreamRecord() {
        let active = ChatPlan(callID: "call-1", todos: [
            .init(content: "Read code", status: "completed"),
            .init(content: "Apply patch", status: "in_progress"),
        ])
        let completed = ChatPlan(callID: "call-1", todos: [
            .init(content: "Read code", status: "completed"),
            .init(content: "Apply patch", status: "completed"),
        ])

        #expect(!active.allDone)
        #expect(active.showsInComposerPill)
        #expect(ChatPlan.composerPill(
            latest: active, visiblePlanCallID: nil, viewingSubagent: false, hasPendingCards: false, screenStepsEnabled: true
        ) == active)
        #expect(ChatPlan.composerPill(
            latest: active, visiblePlanCallID: "call-1", viewingSubagent: false, hasPendingCards: false, screenStepsEnabled: true
        ) == nil)

        // All steps done: removed from composer pill, while ChatPlan itself still preserves `allDone == true` for the transcript.
        #expect(completed.allDone)
        #expect(!completed.showsInComposerPill)
        #expect(ChatPlan.composerPill(
            latest: completed, visiblePlanCallID: nil, viewingSubagent: false, hasPendingCards: false, screenStepsEnabled: true
        ) == nil)
    }

    // MARK: - 1C. Non-active workflow on-demand loading

    @Test func inactiveHistoricalWorkflowsDoNotAutoUnfoldFolds() {
        let t0 = Date(timeIntervalSince1970: 1_793_883_600)
        let foldActive = Item(
            id: "fold-10", seq: 10, ts: t0, role: "assistant", kind: .fold,
            fold: Fold(items: 4, tools: 2, thoughts: 0, until: t0.addingTimeInterval(60), throughSeq: 13, throughID: "f1")
        )
        let foldDone = Item(
            id: "fold-20", seq: 20, ts: t0.addingTimeInterval(100), role: "assistant", kind: .fold,
            fold: Fold(items: 4, tools: 2, thoughts: 0, until: t0.addingTimeInterval(160), throughSeq: 23, throughID: "f2")
        )
        let foldFailed = Item(
            id: "fold-30", seq: 30, ts: t0.addingTimeInterval(200), role: "assistant", kind: .fold,
            fold: Fold(items: 4, tools: 2, thoughts: 0, until: t0.addingTimeInterval(260), throughSeq: 33, throughID: "f3")
        )
        let runningRun = WorkflowRun(taskID: "w1", status: "running", running: true, toolUseID: "wf1", startedAt: t0.addingTimeInterval(30))
        let completedRun = WorkflowRun(taskID: "w2", status: "completed", running: false, toolUseID: "wf2", startedAt: t0.addingTimeInterval(130))
        let failedRun = WorkflowRun(taskID: "w3", status: "failed", running: false, toolUseID: "wf3", startedAt: t0.addingTimeInterval(230))
        let items = [foldActive, foldDone, foldFailed]
        let runs = [runningRun, completedRun, failedRun]

        // Auto-unfold returns ONLY the active running workflow's fold.
        let auto = WorkflowCallCard.autoFolds(in: items, runs: runs)
        #expect(auto.map(\.seq) == [10])

        // All-inactive history returns no folds for background auto-fetch.
        #expect(WorkflowCallCard.autoFolds(in: items, runs: [completedRun, failedRun]).isEmpty)

        // Legacy explicit `activeOnly: false` still locates every fold when asked.
        #expect(WorkflowRun.foldsHoldingCalls(items, runs: runs, activeOnly: false).map(\.seq) == [10, 20, 30])
    }

    // MARK: - 1D. Rich markdown & inline card pre-parsing

    @Test func assistantRichDocumentFastPathsPlainTextAndPreParsesInlineCardsOnce() throws {
        let plain = AssistantRowText("Just plain markdown with **bold** and `inline code`.")
        #expect(!plain.rich.hasCards)
        #expect(plain.rich.segments.isEmpty)

        let cardJSON = #"{"fallback":"Card summary","sections":[{"items":[{"type":"text","text":"Hello card"}]}]}"#
        let mixed = """
        Intro line.

        ```persona-view
        \(cardJSON)
        ```

        ```persona-view
        {"broken": true
        ```

        Outro line.
        """
        let memo = RowMemo.assistant("stage2-rich-test") { _ in AssistantRowText(mixed) }
        #expect(memo.rich.hasCards)
        #expect(memo.rich.segments.count == 4)

        var proseCount = 0
        var cardCount = 0
        var fallbackCount = 0
        for seg in memo.rich.segments {
            switch seg {
            case .prose: proseCount += 1
            case .card(_, let ordinal, let view, _):
                cardCount += 1
                #expect(ordinal == 0)
                #expect(view.fallback == "Card summary")
            case .fallback(_, let text):
                fallbackCount += 1
                #expect(!text.isEmpty)
            }
        }
        #expect(proseCount == 2)
        #expect(cardCount == 1)
        #expect(fallbackCount == 1)
    }

    // MARK: - 2A & 2B. Collapsed ActionBarSummary, server tray, legacy fallback, shared dock index, RowSteps & isolation

    @Test func collapsedSummaryMatchesContentWithServerTrayAndLegacyFallback() throws {
        let now = Date(timeIntervalSince1970: 1_794_000_000)
        let runningTodo = TodoItem(
            id: "t-run", title: "Running work", doneAt: nil, createdAt: now.addingTimeInterval(-300), origin: "convA",
            agents: [TodoItem.Agent(machineID: "mac", sessionID: "s-run")]
        )
        let verifyTodo = TodoItem(
            id: "t-verify", title: "Verify result", doneAt: nil, createdAt: now.addingTimeInterval(-200), origin: "convA",
            supervision: TaskSupervision(state: "user_check")
        )
        let doneHistorical = TodoItem(
            id: "t-old", title: "Old done", doneAt: now.addingTimeInterval(-100_000), createdAt: now.addingTimeInterval(-200_000), origin: "convA"
        )
        let foreignTodo = TodoItem(
            id: "t-other", title: "Other direction task", doneAt: nil, createdAt: now.addingTimeInterval(-100), origin: "convB"
        )
        let todoStore = TodoStore(cachedTodos: [runningTodo, verifyTodo, doneHistorical, foreignTodo], cacheWriter: nil, hubListChanged: {})
        let runSession = try makeSession(id: "s-run", state: "working")
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in }, sessionLookup: { key in
            key.sessionID == "s-run" ? runSession : nil
        })
        let model = AppModel()
        let viewStore = AssistantViewsStore()
        tasks.received(makePlan(id: "plan-open", conversation: "convA", state: .open))

        // 1. Legacy hub (no ConversationTray): collapsedSummary must match expanded content counts & entries.
        let legacySummary = AssistantActionBar.collapsedSummary("convA", now: now, store: tasks, model: model, viewStore: viewStore)
        let legacyContent = AssistantActionBar.content("convA", now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(legacySummary.count(.needsYou) == legacyContent.count(.needsYou))
        #expect(legacySummary.count(.running) == legacyContent.count(.running))
        #expect(legacySummary.count(.verify) == legacyContent.count(.verify))
        #expect(legacySummary.count(.parked) == legacyContent.count(.parked))
        #expect(legacySummary.count(.review) == legacyContent.count(.review))
        #expect(legacySummary.entries() == legacyContent.entries(open: nil))
        #expect(legacySummary.count(.needsYou) == 1) // open plan
        #expect(legacySummary.count(.running) == 1)
        #expect(legacySummary.count(.verify) == 1)

        // 2. Modern hub (authoritative ConversationTray): collapsedSummary consumes server counts directly.
        let hubTray = ConversationTray(
            epoch: ConversationTrayEpoch("e1"), rev: 2, asOf: 1000,
            entries: ConversationTrayEntries(
                running: ConversationTrayEntry(
                    n: 3,
                    rows: [ConversationTrayRow(key: ConversationTrayRowKey("task:t-run"))]
                ),
                verify: ConversationTrayEntry(
                    n: 1,
                    rows: [ConversationTrayRow(key: ConversationTrayRowKey("task:t-verify"))]
                ),
                parked: ConversationTrayEntry(n: 0),
                review: ConversationTrayEntry(n: 0)
            )
        )
        tasks.received(tray: hubTray, conversation: "convA")

        let serverSummary = AssistantActionBar.collapsedSummary("convA", now: now, store: tasks, model: model, viewStore: viewStore)
        let serverContent = AssistantActionBar.content("convA", now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(serverSummary.count(.running) == 3)
        #expect(serverSummary.count(.running) == serverContent.count(.running))
        #expect(serverSummary.count(.needsYou) == serverContent.count(.needsYou))
        #expect(serverSummary.count(.verify) == serverContent.count(.verify))
        #expect(serverSummary.entries() == serverContent.entries(open: nil))
        #expect(!serverSummary.needsClockTick)
    }

    @Test func collapsedSummaryIgnoresUnrelatedDirectionAndCompletedTodoChurn() async throws {
        let now = Date(timeIntervalSince1970: 1_794_000_000)
        let activeA = TodoItem(id: "tA", title: "Direction A active", doneAt: nil, createdAt: now, origin: "convA")
        let doneA = TodoItem(id: "tA-done", title: "Direction A done", doneAt: now.addingTimeInterval(-3600), createdAt: now.addingTimeInterval(-7200), origin: "convA")
        let todoStore = TodoStore(cachedTodos: [activeA, doneA], cacheWriter: nil, hubListChanged: {})
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let model = AppModel()
        let viewStore = AssistantViewsStore()

        let invalidated = Flag()
        withObservationTracking {
            _ = AssistantActionBar.collapsedSummary("convA", now: now, store: tasks, model: model, viewStore: viewStore)
        } onChange: {
            MainActor.assumeIsolated { invalidated.fired = true }
        }

        // 1. Unrelated direction convB adds an open task, plan, tray, feed, and live view snapshot.
        let hub = FakeHub()
        hub.on("POST", "/api/v1/todos", json: #"{"todo":{"id":"tB","title":"Direction B","origin":"convB"}}"#)
        _ = try await todoStore.create(title: "Direction B", api: hub.client)
        tasks.received(makePlan(id: "plan-B", conversation: "convB", state: .open))
        tasks.received(tray: ConversationTray(epoch: ConversationTrayEpoch("eb"), rev: 1), conversation: "convB")
        tasks.received(FeedItem(id: "fB", conversation: "convB", at: now, kind: .task, ref: "tB"))
        viewStore.receive(
            ExtensionAssistantView(id: "vB", conversation: "convB", version: 1, view: ExtensionView(sections: [], fallback: "B")),
            conversation: "convB",
            group: ""
        )
        #expect(!invalidated.fired, "convB churn must not invalidate convA collapsed bar")

        // 2. Updating a completed historical todo in convA also must not invalidate convA collapsed bar.
        hub.on("PATCH", "/api/v1/todos/tA-done", json: #"{"todo":{"id":"tA-done","title":"Edited historical","origin":"convA","done_at":"2026-12-20T09:00:00Z"}}"#)
        _ = try await todoStore.update(id: "tA-done", title: "Edited historical", api: hub.client)
        #expect(!invalidated.fired, "editing a completed todo must not invalidate collapsed bar")

        // 3. Adding a new open todo in convA MUST invalidate convA collapsed bar.
        hub.on("POST", "/api/v1/todos", json: #"{"todo":{"id":"tA-2","title":"New A task","origin":"convA"}}"#)
        _ = try await todoStore.create(title: "New A task", api: hub.client)
        #expect(invalidated.fired, "new open task in convA must invalidate convA collapsed bar")
    }

    @Test func sharedDockCardsAndInteractionCellsIsolateSessions() throws {
        let model = AppModel()
        let keyA = SessionKey(group: "", machineID: "mac", sessionID: "sA")
        let keyB = SessionKey(group: "", machineID: "mac", sessionID: "sB")

        let taskA = TodoItem(
            id: "tA", title: "Task A", doneAt: nil, origin: "convA",
            agents: [TodoItem.Agent(machineID: "mac", sessionID: "sA")]
        )
        let todoStore = TodoStore(cachedTodos: [taskA], cacheWriter: nil, hubListChanged: {})
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })

        let flagA = Flag()
        withObservationTracking {
            let cards = tasks.dockCards(own: [], conversation: "convA", model: model)
            #expect(cards.isEmpty)
        } onChange: {
            MainActor.assumeIsolated { flagA.fired = true }
        }

        // Unrelated session sB receiving an interaction must NOT invalidate convA's dock or keyA's cell.
        let ixB = try makeInteraction(id: "ix-b", session: "sB")
        model.replaceInteractions("", [ixB])
        #expect(!flagA.fired, "interaction on sB must not invalidate convA dock")
        #expect(model.hasAggregateInteraction(for: keyB))
        #expect(!model.hasAggregateInteraction(for: keyA))

        // Interaction arriving for sA MUST invalidate convA's dock and appear in dockCards.
        let ixA = try makeInteraction(id: "ix-a", session: "sA")
        model.replaceInteractions("", [ixB, ixA])
        #expect(flagA.fired, "interaction on sA must invalidate convA dock")
        let cards = tasks.dockCards(own: [], conversation: "convA", model: model)
        #expect(cards.map(\.id) == ["ix-a"])
        #expect(cards.first?.from == "Task A")
        #expect(cards.first?.task == true)
    }

    @Test func collapsedSummaryIgnoresStreamingLastTextAndActivityTicks() throws {
        let now = Date(timeIntervalSince1970: 1_794_000_000)
        let running = TodoItem(
            id: "t-stream", title: "Streaming task", doneAt: nil, createdAt: now, origin: "convA",
            agents: [TodoItem.Agent(machineID: "mac", sessionID: "s-stream")]
        )
        let todoStore = TodoStore(cachedTodos: [running], cacheWriter: nil, hubListChanged: {})
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let model = AppModel()
        let viewStore = AssistantViewsStore()
        let ref = MachineRef(group: "", id: "mac")

        let s1 = try makeSession(id: "s-stream", state: "working", lastText: "Reading file 1", activity: "Read", rev: 1)
        model.applySessions([ref: [s1]])

        let invalidated = Flag()
        withObservationTracking {
            let summary = AssistantActionBar.collapsedSummary("convA", now: now, store: tasks, model: model, viewStore: viewStore)
            #expect(summary.count(.running) == 1)
        } onChange: {
            MainActor.assumeIsolated { invalidated.fired = true }
        }

        // Streaming lastText / activity / rev updates leave Session.sameForItsPage true -> collapsed bar MUST NOT redraw.
        let s2 = try makeSession(id: "s-stream", state: "working", lastText: "Reading file 2", activity: "Edit", rev: 2)
        model.applySessions([ref: [s2]])
        #expect(!invalidated.fired, "streaming lastText/activity ticks must not invalidate collapsed action bar")

        // Real state transition (working -> needs_you) MUST invalidate collapsed bar.
        let s3 = try makeSession(id: "s-stream", state: "needs_you", lastText: "Waiting for approval", activity: "Ask", rev: 3)
        model.applySessions([ref: [s3]])
        #expect(invalidated.fired, "real session state change must invalidate collapsed action bar")
    }

    @Test func subtaskDescendantsIndexFeedsRowStepsWithoutScanningUnrelatedTodos() async throws {
        let now = Date(timeIntervalSince1970: 1_794_000_000)
        let root = TodoItem(id: "root", title: "Parent goal", doneAt: nil, createdAt: now, origin: "convA")
        let child1 = TodoItem(id: "c1", title: "Step 1", doneAt: now, createdAt: now.addingTimeInterval(1), origin: "convA", partOf: "root")
        let grandChild = TodoItem(id: "c2", title: "Step 1.1", doneAt: nil, createdAt: now.addingTimeInterval(2), origin: "convA", partOf: "c1")
        let unrelated = TodoItem(id: "other", title: "Unrelated", doneAt: nil, createdAt: now, origin: "convB")

        let todoStore = TodoStore(cachedTodos: [root, child1, grandChild, unrelated], cacheWriter: nil, hubListChanged: {})
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })

        let flag = Flag()
        let descendants: [TodoItem] = withObservationTracking {
            tasks.subtaskDescendants(of: "root")
        } onChange: {
            MainActor.assumeIsolated { flag.fired = true }
        }
        #expect(Set(descendants.map(\.id)) == ["c1", "c2"])

        let steps = RowSteps(todo: root, lead: nil, children: descendants, state: { $0.isDone ? .done : .working })
        #expect(steps.subtasks.map(\.id) == ["c1", "c2"])
        #expect(steps.count == RowSteps.Count(value: 1, total: 2, source: .subtasks))

        // Mutating an unrelated todo must not invalidate root's subtask descendants cell.
        let hub = FakeHub()
        hub.on("POST", "/api/v1/todos", json: #"{"todo":{"id":"other-2","title":"Another unrelated","origin":"convB"}}"#)
        _ = try await todoStore.create(title: "Another unrelated", api: hub.client)
        #expect(!flag.fired, "unrelated todo must not invalidate root's subtask index")
    }

    @Test func feedLineNarrowPlanEntriesRespectManagerScopeAndAvoidGlobalPlanObservation() {
        let now = Date(timeIntervalSince1970: 1_794_000_000)
        let todoStore = TodoStore(cachedTodos: [TodoItem(id: "t1", title: "Task 1", origin: "convA")], cacheWriter: nil, hubListChanged: {})
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })

        let coverageFlag = Flag()
        withObservationTracking {
            #expect(!tasks.isTaskCoveredByPlan("t1", conversation: "convA"))
        } onChange: {
            MainActor.assumeIsolated { coverageFlag.fired = true }
        }

        // Adding a plan for a different task in convA must NOT invalidate t1's coverage cell.
        tasks.received(makePlan(id: "p-other", conversation: "convA", state: .started, todoIDs: ["t-other"]))
        #expect(!coverageFlag.fired)

        // Adding a plan that covers t1 in convA MUST flip t1's coverage cell to true.
        tasks.received(makePlan(id: "p-t1", conversation: "convA", state: .started, todoIDs: ["t1"]))
        #expect(coverageFlag.fired)
        #expect(tasks.isTaskCoveredByPlan("t1", conversation: "convA"))

        let taskFeedItem = FeedItem(id: "fi-t1", conversation: "convA", at: now, kind: .task, ref: "t1")
        let suppressed = DispatchedTasks.entries(
            for: taskFeedItem, plan: nil, isPlannedTask: true, titleOf: { tasks.todo($0)?.title }, fallback: "Tasks"
        )
        #expect(suppressed == [])
    }

    @Test func multiManagerPlansStayIsolatedAcrossScopes() async {
        let now = Date(timeIntervalSince1970: 1_794_000_000)
        let hub = FakeHub()
        hub.on("GET", "/api/v1/assistant/conversations/convA/feed", json: #"{"items":[]}"#)
        hub.on("GET", "/api/v1/assistant/conversations/convB/feed", json: #"{"items":[]}"#)
        let todoStore = TodoStore(cachedTodos: [], cacheWriter: nil, hubListChanged: {})
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let ownerA = UUID()
        let ownerB = UUID()

        await tasks.showFeed("convA", owner: ownerA, api: hub.client.manager("mgrA"), main: false, tail: false, refreshTodos: false)?.value
        await tasks.showFeed("convB", owner: ownerB, api: hub.client.manager("mgrB"), main: false, tail: false, refreshTodos: false)?.value

        let planA = makePlan(id: "plan-A", conversation: "convA", state: .open)
        let planB = makePlan(id: "plan-B", conversation: "convB", state: .open)
        tasks.received(planA)

        let flagA = Flag()
        withObservationTracking {
            let scopedA = tasks.plans(for: "convA")
            #expect(Set(scopedA.keys) == ["plan-A"])
        } onChange: {
            MainActor.assumeIsolated { flagA.fired = true }
        }

        // Manager B receiving plan-B must neither leak into convA's plans nor invalidate convA's plan cell.
        tasks.received(planB)
        #expect(!flagA.fired, "manager B plan update must not invalidate manager A conversation plans")
        #expect(Set(tasks.plans(for: "convA").keys) == ["plan-A"])
        #expect(Set(tasks.plans(for: "convB").keys) == ["plan-B"])

        let model = AppModel()
        let viewStore = AssistantViewsStore()
        let summaryA = AssistantActionBar.collapsedSummary("convA", now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(summaryA.count(.needsYou) == 1)
    }

    // MARK: - Adversarial Review Regression Coverage

    @Test func forgetPreservesObservableCellIdentityAcrossHubResetAndReconnect() async throws {
        let todoStore = TodoStore(cachedTodos: [], cacheWriter: nil, hubListChanged: {})
        let viewStore = AssistantViewsStore()
        let tasks = TasksStore(todoStore: todoStore, viewStore: viewStore, toast: { _ in })
        let scope = AssistantViewScope(group: "", conversation: "convA")

        // 1. Register `withObservationTracking` on empty cells BEFORE forget(), simulating mounted SwiftUI views.
        let todoFlag = Flag()
        let openFlag = Flag()
        let planFlag = Flag()
        let trayFlag = Flag()
        let convFlag = Flag()
        let viewFlag = Flag()

        withObservationTracking { #expect(tasks.todo("t-reconnect") == nil) } onChange: { MainActor.assumeIsolated { todoFlag.fired = true } }
        withObservationTracking { #expect(tasks.openOrFailedTodo("t-reconnect") == nil) } onChange: { MainActor.assumeIsolated { openFlag.fired = true } }
        withObservationTracking { #expect(tasks.plan("p-reconnect") == nil) } onChange: { MainActor.assumeIsolated { planFlag.fired = true } }
        withObservationTracking { #expect(tasks.tray(for: "convA") == nil) } onChange: { MainActor.assumeIsolated { trayFlag.fired = true } }
        withObservationTracking { #expect(tasks.openOrFailedTodos(of: "convA").isEmpty) } onChange: { MainActor.assumeIsolated { convFlag.fired = true } }
        withObservationTracking { #expect(viewStore.snapshots(for: scope).isEmpty) } onChange: { MainActor.assumeIsolated { viewFlag.fired = true } }

        // 2. Hub disconnect / Demo Mode toggle calls forget(); empty->empty stays quiet without discarding cell instances.
        todoStore.forget()
        tasks.forget()
        #expect(!todoFlag.fired)
        #expect(!openFlag.fired)
        #expect(!planFlag.fired)
        #expect(!trayFlag.fired)
        #expect(!convFlag.fired)
        #expect(!viewFlag.fired)

        // 3. Reconnect writes MUST fire the original pre-forget() trackers (proving cells were not orphaned).
        let hub = FakeHub()
        hub.on("POST", "/api/v1/todos", json: #"{"todo":{"id":"t-reconnect","title":"Back online","origin":"convA"}}"#)
        _ = try await todoStore.create(title: "Back online", api: hub.client)
        tasks.received(makePlan(id: "p-reconnect", conversation: "convA", state: .open))
        tasks.received(tray: ConversationTray(epoch: ConversationTrayEpoch("e2"), rev: 1), conversation: "convA")
        viewStore.receive(
            ExtensionAssistantView(id: "v-reconnect", conversation: "convA", version: 1, view: ExtensionView(sections: [], fallback: "Live")),
            conversation: "convA",
            group: ""
        )

        #expect(todoFlag.fired, "pre-forget todo cell observer must wake after reconnect")
        #expect(openFlag.fired, "pre-forget openOrFailedTodo cell observer must wake after reconnect")
        #expect(planFlag.fired, "pre-forget plan cell observer must wake after reconnect")
        #expect(trayFlag.fired, "pre-forget tray cell observer must wake after reconnect")
        #expect(convFlag.fired, "pre-forget conversation openOrFailed cell observer must wake after reconnect")
        #expect(viewFlag.fired, "pre-forget AssistantViewsStore scope cell observer must wake after reconnect")
        #expect(tasks.todo("t-reconnect")?.title == "Back online")
        #expect(tasks.plan("p-reconnect")?.id == "p-reconnect")
        #expect(tasks.tray(for: "convA")?.rev == 1)
        #expect(viewStore.snapshots(for: scope)["v-reconnect"] != nil)
    }

    @Test func collapsedSummaryIsolatesCompletedFeedPlanRefsAndSettledMessageRows() async throws {
        let now = Date(timeIntervalSince1970: 1_794_000_000)
        let activeA = TodoItem(id: "tA-active", title: "Active A", doneAt: nil, createdAt: now, origin: "convA")
        let doneLocal = TodoItem(
            id: "tA-done", title: "Historical done", doneAt: now.addingTimeInterval(-7200),
            createdAt: now.addingTimeInterval(-10_000), origin: "convA"
        )
        let doneForeign = TodoItem(
            id: "tForeign-done", title: "Foreign historical done", doneAt: now.addingTimeInterval(-7200),
            createdAt: now.addingTimeInterval(-10_000), origin: "convOther"
        )
        let todoStore = TodoStore(cachedTodos: [activeA, doneLocal, doneForeign], cacheWriter: nil, hubListChanged: {})
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let model = AppModel()
        let viewStore = AssistantViewsStore()

        // Seed convA with:
        // - `.task` feed refs + TaskPlan referencing BOTH doneLocal and doneForeign
        // - a settled historical `.message` feed item (sentAt != nil)
        tasks.received(makePlan(id: "plan-hist", conversation: "convA", state: .started, todoIDs: ["tA-done", "tForeign-done"]))
        tasks.received(FeedItem(id: "f-done-local", conversation: "convA", at: now.addingTimeInterval(-7200), kind: .task, ref: "tA-done"))
        tasks.received(FeedItem(id: "f-done-foreign", conversation: "convA", at: now.addingTimeInterval(-7100), kind: .task, ref: "tForeign-done"))
        let sentBody: JSONValue = .object(["sent_at": .string("2026-12-20T08:00:00Z")])
        let settledMsg = FeedItem(id: "f-msg-sent", conversation: "convA", at: now.addingTimeInterval(-3600), kind: .message, ref: "inbox-1", body: sentBody)
        tasks.received(settledMsg)

        let summaryFlag = Flag()
        let messageCardFlag = Flag()
        withObservationTracking {
            _ = AssistantActionBar.collapsedSummary("convA", now: now, store: tasks, model: model, viewStore: viewStore)
        } onChange: {
            MainActor.assumeIsolated { summaryFlag.fired = true }
        }
        withObservationTracking {
            _ = tasks.messageCard(settledMsg)
            #expect(tasks.messageState(settledMsg, itemID: "inbox-1") == .sent)
        } onChange: {
            MainActor.assumeIsolated { messageCardFlag.fired = true }
        }

        // 1. Appending repeated `.receipt` for an already-known ref and non-task `.notice` rows must NOT trigger
        // settled `.message` cards or the collapsed action bar.
        tasks.received(FeedItem(id: "f-receipt-repeat", conversation: "convA", at: now, kind: .receipt, ref: "tA-done"))
        tasks.received(FeedItem(id: "f-notice-new", conversation: "convA", at: now, kind: .notice))
        #expect(!messageCardFlag.fired, "settled messageCard/messageState must not observe FeedBuffer.rows")
        #expect(!summaryFlag.fired, "repeated receipt and notice rows must not invalidate collapsedSummary")

        // 2. Editing completed tasks referenced by convA's plan & taskRefDates must NOT invalidate collapsedSummary.
        let editFlag = Flag()
        withObservationTracking {
            _ = AssistantActionBar.collapsedSummary("convA", now: now, store: tasks, model: model, viewStore: viewStore)
        } onChange: {
            MainActor.assumeIsolated { editFlag.fired = true }
        }
        let hub = FakeHub()
        hub.on("PATCH", "/api/v1/todos/tA-done", json: #"{"todo":{"id":"tA-done","title":"Edited local done","origin":"convA","done_at":"2026-12-20T08:00:00Z"}}"#)
        _ = try await todoStore.update(id: "tA-done", title: "Edited local done", api: hub.client)
        hub.on("PATCH", "/api/v1/todos/tForeign-done", json: #"{"todo":{"id":"tForeign-done","title":"Edited foreign done","origin":"convOther","done_at":"2026-12-20T08:00:00Z"}}"#)
        _ = try await todoStore.update(id: "tForeign-done", title: "Edited foreign done", api: hub.client)
        #expect(!editFlag.fired, "editing completed todos referenced by plan/feed must not invalidate collapsedSummary")

        // 3. Reopening the foreign completed todo referenced by convA's plan MUST immediately invalidate collapsedSummary.
        hub.on("PATCH", "/api/v1/todos/tForeign-done", json: #"{"todo":{"id":"tForeign-done","title":"Reopened foreign","origin":"convOther","done_at":null}}"#)
        _ = try await todoStore.update(id: "tForeign-done", done: false, api: hub.client)
        #expect(editFlag.fired, "reopening a foreign-origin task referenced by convA must wake collapsedSummary")
    }

    @Test func terminalSummaryHandlesStartErrorsClosedEarlyRetrySuccessAndCoveredFallbacks() {
        let now = Date(timeIntervalSince1970: 1_794_000_000)

        // 1. Plan-level entry.error with doneAt set & no todo.startError must NOT freeze as green `.completed`.
        let recentDoneWithEntryErr = TodoItem(
            id: "t-entry-err", title: "Failed slot", doneAt: now.addingTimeInterval(-300),
            createdAt: now.addingTimeInterval(-300), updatedAt: now.addingTimeInterval(-300), origin: "convA"
        )
        let errEntry = DispatchedTasks.Entry(
            id: "plan:p1:0", todoID: "t-entry-err", title: "Failed slot", error: "machine offline", conversation: "convA"
        )
        #expect(DispatchedTasks.terminalSummary(entry: errEntry, todo: recentDoneWithEntryErr, now: now) == nil)
        let oldTime = now.addingTimeInterval(-(TodoTriageLogic.shelveAfter + 600))
        let oldDoneWithEntryErr = TodoItem(
            id: "t-entry-err-old", title: "Old failed slot", doneAt: oldTime, createdAt: oldTime, updatedAt: oldTime, origin: "convA"
        )
        let oldErrSummary = DispatchedTasks.terminalSummary(
            entry: DispatchedTasks.Entry(id: "plan:p1:1", todoID: "t-entry-err-old", title: "Old failed slot", error: "machine offline", conversation: "convA"),
            todo: oldDoneWithEntryErr, now: now
        )
        #expect(oldErrSummary?.outcome == .failed)
        // Raw error text stays in TaskDetailSheet; without `startFailureLine`, card shows localized generic line.
        #expect(oldErrSummary?.summary == String(localized: "Didn't start [To-dos Line]"))
        let explicitLineSummary = DispatchedTasks.terminalSummary(
            entry: DispatchedTasks.Entry(id: "plan:p1:1", todoID: "t-entry-err-old", title: "Old failed slot", error: "machine offline", conversation: "convA"),
            todo: oldDoneWithEntryErr, startFailureLine: "Didn't start: computer offline", now: now
        )
        #expect(explicitLineSummary?.outcome == .failed)
        #expect(explicitLineSummary?.summary == "Didn't start: computer offline")

        // 2. Agent-level startError (with no cleanly started agent) must NOT freeze as green `.completed`.
        let oldAgentErr = TodoItem(
            id: "t-agent-err", title: "Agent fail", doneAt: oldTime, createdAt: oldTime, updatedAt: oldTime, origin: "convA",
            agents: [TodoItem.Agent(machineID: "mac", sessionID: "s1", startError: "spawn failed")]
        )
        let agentErrSummary = DispatchedTasks.terminalSummary(
            entry: DispatchedTasks.Entry(id: "todo:t-agent-err", todoID: "t-agent-err", title: "Agent fail", conversation: "convA"),
            todo: oldAgentErr, now: now
        )
        #expect(agentErrSummary?.outcome == .failed)

        // 3. Retried task that later started an agent cleanly and completed (> 48h ago) MUST freeze as `.completed`,
        // NEVER flip to red `.failed` despite residual `entry.error` or historical failed agent row.
        let retriedDone = TodoItem(
            id: "t-retried", title: "Retried and finished", doneAt: oldTime, createdAt: oldTime, updatedAt: oldTime, origin: "convA",
            agents: [
                TodoItem.Agent(machineID: "mac", sessionID: "s-bad", startError: "spawn failed"),
                TodoItem.Agent(machineID: "mac", sessionID: "s-good"),
            ],
            supervision: TaskSupervision(state: "accepted", reviews: [TaskSupervision.Review(at: oldTime, verdict: "accepted", note: "Shipped")])
        )
        let retriedEntry = DispatchedTasks.Entry(
            id: "plan:p1:2:mac/s-good", todoID: "t-retried", title: "Retried and finished",
            error: "machine offline", conversation: "convA", machineID: "mac", sessionID: "s-good"
        )
        let retriedSummary = DispatchedTasks.terminalSummary(
            entry: retriedEntry, todo: retriedDone, startFailureLine: "Didn't start: computer offline", now: now
        )
        #expect(retriedSummary?.outcome == .completed)
        #expect(retriedSummary?.summary.contains("Shipped") == true)

        // 4. Closed with zero agents, no review, no error -> neutral `.cancelled` ("Closed before an Agent started"), NOT green `.completed`.
        let closedEarly = TodoItem(id: "t-early", title: "Never started", doneAt: now.addingTimeInterval(-3600), origin: "convA")
        let earlySummary = DispatchedTasks.terminalSummary(
            entry: DispatchedTasks.Entry(id: "todo:t-early", todoID: "t-early", title: "Never started", conversation: "convA"),
            todo: closedEarly, now: now
        )
        #expect(earlySummary?.outcome == .cancelled)
        #expect(earlySummary?.summary == String(localized: "Closed before an Agent started"))

        // 5. `.covered` without `coveredTodoID` still preserves `entry.detailTodoID` so the static card remains tappable.
        let supNoID = TodoSupersededInfo(todoID: nil, todoTitle: "Existing task", text: "Covered by “Existing task”")
        let supEntry = DispatchedTasks.Entry(id: "todo:t-sup", todoID: "t-sup", title: "Duplicate", conversation: "convA")
        let supTodo = TodoItem(id: "t-sup", title: "Duplicate", doneAt: now.addingTimeInterval(-60), origin: "convA", startError: "dup")
        let supSummary = DispatchedTasks.terminalSummary(entry: supEntry, todo: supTodo, superseded: supNoID, now: now)
        #expect(supSummary?.outcome == .covered)
        #expect(supSummary?.detailTodoID == "t-sup")
    }

    @Test func staticCardResolveOpenTargetAndPendingInteractionCoverMultiAgentAndFoldedSessions() throws {
        let now = Date(timeIntervalSince1970: 1_794_000_000)
        let model = AppModel()
        let todo = TodoItem(
            id: "t-multi", title: "Multi agent task", doneAt: now.addingTimeInterval(-1000), origin: "convA",
            agents: [
                TodoItem.Agent(machineID: "mac", sessionID: "s-1"),
                TodoItem.Agent(machineID: "mac", sessionID: "s-2"),
            ]
        )
        let todoStore = TodoStore(cachedTodos: [todo], cacheWriter: nil, hubListChanged: {})
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })

        // Specific agent card preserves its exact machineID/sessionID for open target resolution.
        let cardEntry2 = DispatchedTasks.Entry(
            id: "todo:t-multi:mac/s-2", todoID: "t-multi", title: "Multi agent task",
            conversation: "convA", machineID: "mac", sessionID: "s-2"
        )
        let summary2 = try #require(DispatchedTasks.terminalSummary(entry: cardEntry2, todo: todo, now: now))
        #expect(summary2.machineID == "mac")
        #expect(summary2.sessionID == "s-2")
        let target2 = try #require(DispatchHandoffStaticCard.resolveOpenTarget(summary: summary2, store: tasks, model: model))
        #expect(target2.todoID == "t-multi")
        #expect(target2.agent == SessionKey(group: "", machineID: "mac", sessionID: "s-2"))

        // Pending interaction on a folded child session (`folded_under`), side session (`folded_side`), or display mirror
        // MUST prevent freezing the parent handoff card.
        let ref = MachineRef(group: "", id: "mac")
        model.applySessions([ref: [try makeSession(id: "s-1", state: "idle"), try makeSession(id: "s-2", state: "idle")]])

        let foldedChildJSON: [String: Any] = [
            "id": "ix-child",
            "machine_id": "mac",
            "session_id": "s-child",
            "folded_under": "s-2",
            "kind": "question",
            "title": "Child ask",
            "created_at": "2026-12-20T10:00:00Z",
        ]
        let foldedChildIx = try JSON.decoder.decode(Interaction.self, from: JSONSerialization.data(withJSONObject: foldedChildJSON))
        model.replaceInteractions("", [foldedChildIx])
        #expect(DispatchHandoffCard.hasPendingInteraction(entry: cardEntry2, todo: todo, model: model))

        let foldedSideJSON: [String: Any] = [
            "id": "ix-side",
            "machine_id": "mac",
            "session_id": "s-side-raw",
            "folded_side": "s-2",
            "kind": "question",
            "title": "Side ask",
            "created_at": "2026-12-20T10:00:00Z",
        ]
        let foldedSideIx = try JSON.decoder.decode(Interaction.self, from: JSONSerialization.data(withJSONObject: foldedSideJSON))
        model.replaceInteractions("", [foldedSideIx])
        #expect(DispatchHandoffCard.hasPendingInteraction(entry: cardEntry2, todo: todo, model: model))

        let mirrorIx = try makeInteraction(id: "ix-mirror", session: "s-2", isDisplayMirror: true)
        model.replaceInteractions("", [mirrorIx])
        #expect(DispatchHandoffCard.hasPendingInteraction(entry: cardEntry2, todo: todo, model: model))

        let unrelatedIx = try makeInteraction(id: "ix-other", session: "s-other")
        model.replaceInteractions("", [unrelatedIx])
        #expect(!DispatchHandoffCard.hasPendingInteraction(entry: cardEntry2, todo: todo, model: model))
    }

    @Test func collapsedSummaryMatchesContentInMainStaleServerTrayAndDoneHandoffTarget() throws {
        let now = Date(timeIntervalSince1970: 1_794_000_000)

        // Scenario A: Main conversation (`isMain == true`) with manual todo, foreign todo, and done handoff target + open `after`.
        let doneTarget = TodoItem(id: "t-done-target", title: "Prereq done", doneAt: now.addingTimeInterval(-3600), origin: "convMain")
        let openAfterDep = TodoItem(id: "t-open-after", title: "Still open after dep", doneAt: nil, origin: "convMain")
        let waitingTodo = TodoItem(
            id: "t-waiting", title: "Waiting on completed handoff target", doneAt: nil, origin: "convMain",
            after: ["t-open-after"],
            wait: TodoWait(kind: .todoHandoff, reason: "Waiting on handoff", handoffTodoId: TodoID("t-done-target"))
        )
        let manualTodo = TodoItem(
            id: "t-manual", title: "Manual board task", doneAt: nil, origin: nil,
            agents: [TodoItem.Agent(machineID: "mac", sessionID: "s-manual")]
        )
        let foreignRunning = TodoItem(
            id: "t-foreign", title: "Foreign active", doneAt: nil, origin: "convSub",
            agents: [TodoItem.Agent(machineID: "mac", sessionID: "s-foreign")]
        )
        let todoStore = TodoStore(cachedTodos: [doneTarget, openAfterDep, waitingTodo, manualTodo, foreignRunning], cacheWriter: nil, hubListChanged: {})
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let model = AppModel()
        let viewStore = AssistantViewsStore()
        let ref = MachineRef(group: "", id: "mac")
        model.applySessions([
            ref: [
                try makeSession(id: "s-manual", state: "working"),
                try makeSession(id: "s-foreign", state: "working"),
            ],
        ])

        // 1. Verify `todoHandoff` with done `handoffTodoId` + open `after` yields identical buckets between collapsed & expanded.
        let collapsedMain = AssistantActionBar.collapsedSummary(
            "convMain", main: "convMain", now: now, store: tasks, model: model, viewStore: viewStore
        )
        let expandedMain = AssistantActionBar.content(
            "convMain", main: "convMain", now: now, store: tasks, model: model, viewStore: viewStore
        )
        #expect(collapsedMain.count(.needsYou) == expandedMain.count(.needsYou))
        #expect(collapsedMain.count(.running) == expandedMain.count(.running))
        #expect(collapsedMain.count(.verify) == expandedMain.count(.verify))
        #expect(collapsedMain.count(.parked) == expandedMain.count(.parked))
        #expect(collapsedMain.count(.review) == expandedMain.count(.review))
        #expect(collapsedMain.entries() == expandedMain.entries(open: nil))
        #expect(collapsedMain.count(.parked) == 1, "completed handoff target must not fall back to open `after`")

        // 2. Stale `serverTray` listing an already-completed task in `running` must be filtered out consistently in both paths.
        let staleTray = ConversationTray(
            epoch: ConversationTrayEpoch("e-stale"), rev: 3, asOf: 2000,
            entries: ConversationTrayEntries(
                running: ConversationTrayEntry(
                    n: 2,
                    rows: [
                        ConversationTrayRow(key: ConversationTrayRowKey("task:t-done-target")),
                        ConversationTrayRow(key: ConversationTrayRowKey("task:t-manual")),
                    ]
                )
            )
        )
        tasks.received(tray: staleTray, conversation: "convMain")
        let collapsedStale = AssistantActionBar.collapsedSummary(
            "convMain", main: "convMain", now: now, store: tasks, model: model, viewStore: viewStore
        )
        let expandedStale = AssistantActionBar.content(
            "convMain", main: "convMain", now: now, store: tasks, model: model, viewStore: viewStore
        )
        #expect(expandedStale.running.map(\.id) == ["task:t-manual"])
        #expect(collapsedStale.count(.running) == expandedStale.count(.running))
        #expect(collapsedStale.entries() == expandedStale.entries(open: nil))
    }

    @Test func statusSessionsHonorsExplicitGroupScope() throws {
        let model = AppModel()
        let refA = MachineRef(group: "mgrA", id: "mac")
        let refB = MachineRef(group: "mgrB", id: "mac")
        var sA = try makeSession(id: "s-shared", state: "working")
        sA.hubGroup = "mgrA"
        var sB = try makeSession(id: "s-shared", state: "needs_you")
        sB.hubGroup = "mgrB"
        model.applySessions([refA: [sA], refB: [sB]])

        let todo = TodoItem(
            id: "t-grp", title: "Grouped task", doneAt: nil, origin: "convA",
            agents: [TodoItem.Agent(machineID: "mac", sessionID: "s-shared")]
        )
        let todoStore = TodoStore(cachedTodos: [todo], cacheWriter: nil, hubListChanged: {})
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })

        let resolvedA = tasks.statusSessions(todo, group: "mgrA", model: model)
        let resolvedB = tasks.statusSessions(todo, group: "mgrB", model: model)
        #expect(resolvedA.count == 1)
        #expect(resolvedA.first?.state == .working)
        #expect(resolvedB.count == 1)
        #expect(resolvedB.first?.state == .needsYou)
    }

    @Test func collapsedSummaryWakesWhenMissingIntermediatePartOfAncestorArrives() async throws {
        let now = Date(timeIntervalSince1970: 1_794_000_000)
        let top = TodoItem(
            id: "t-top", title: "Top task", doneAt: nil, createdAt: now.addingTimeInterval(-300), origin: "convA",
            agents: [TodoItem.Agent(machineID: "mac", sessionID: "s-top")]
        )
        let child = TodoItem(
            id: "t-child", title: "Leaf task", doneAt: nil, createdAt: now.addingTimeInterval(-100), origin: "convA",
            agents: [TodoItem.Agent(machineID: "mac", sessionID: "s-child")],
            partOf: "t-mid"
        )
        let todoStore = TodoStore(cachedTodos: [top, child], cacheWriter: nil, hubListChanged: {})
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        let model = AppModel()
        let viewStore = AssistantViewsStore()
        let ref = MachineRef(group: "", id: "mac")
        model.applySessions([
            ref: [
                try makeSession(id: "s-top", state: "working"),
                try makeSession(id: "s-child", state: "working"),
            ],
        ])

        // Before `t-mid` arrives, `t-child` cannot fold into `t-top` so collapsed bar sees runningCount == 2.
        let wakeFlag = Flag()
        let initial = withObservationTracking {
            AssistantActionBar.collapsedSummary("convA", now: now, store: tasks, model: model, viewStore: viewStore)
        } onChange: {
            MainActor.assumeIsolated { wakeFlag.fired = true }
        }
        #expect(initial.count(.running) == 2)

        // When foreign-origin intermediate ancestor `t-mid` (part_of: t-top) arrives, collapsed bar MUST wake and fold to 1.
        let hub = FakeHub()
        hub.on("POST", "/api/v1/todos", json: #"{"todo":{"id":"t-mid","title":"Middle link","origin":"convOther","part_of":"t-top"}}"#)
        _ = try await todoStore.create(title: "Middle link", api: hub.client)
        #expect(wakeFlag.fired, "arrival of missing intermediate part_of ancestor must wake collapsedSummary")

        let folded = AssistantActionBar.collapsedSummary("convA", now: now, store: tasks, model: model, viewStore: viewStore)
        #expect(folded.count(.running) == 1)
    }
}
