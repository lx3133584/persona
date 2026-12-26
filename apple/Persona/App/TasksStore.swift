import Foundation
import Observation
import PersonaWire
#if canImport(UIKit)
import UIKit
#endif

/// Task presentation for the hub-level group's assistant conversations (docs/assistant/unified-entry.md): todos come from
/// TodoStore's shared index; plans and each conversation's feed stay here. Feeds refresh when shown and on
/// reconnect, with assistant_feed and task_plan events keeping them current. A task's agents come from AppModel's
/// sessions and interactions, so a card follows them like the Agents page does.
@MainActor @Observable
final class TasksStore {
    static let shared = TasksStore(viewStore: .shared)

    var todos: [String: TodoItem] { todoStore.byID }
    var views: [String: TodoSummary] { todoStore.views }
    private(set) var plans: [String: TaskPlan] = [:] {
        didSet { syncPlanCells() }
    }
    /// Conversation id → its feed, oldest first.
    private var buffers: [String: FeedBuffer] = [:] {
        didSet { syncBufferCells() }
    }
    var feeds: [String: [FeedItem]] { buffers.mapValues(\.rows) }
    /// Conversation id → its server-authoritative tray projection (`assistant_tray` and `FeedResponse.tray`).
    private(set) var trays: [String: ConversationTray] = [:] {
        didSet { syncTrayCells() }
    }
    /// Conversation id → the task the next message goes straight to (Message “xx”), set by @ or Message.
    var routes: [String: String] = [:]
    /// The task whose detail sheet is open, and whether the board is.
    var detailTask: String? {
        didSet { detailTaskAgent = nil }
    }
    /// A dispatch's resolved Agent, carried into its task detail. Ordinary task opens clear this selection.
    private(set) var detailTaskAgent: SessionKey?
    /// The agent (not a task's, #1113) whose page the detail sheet shows instead.
    var detailAgent: SessionKey?
    /// The agent whose page the assistant page pushes full screen (the sheet's Full Screen): the page takes it and clears it.
    var fullAgent: SessionKey?
    var showBoard = false
    /// A tray a card asked to open over a conversation's composer (the Today card's "N tasks in progress" opens In
    /// Progress, the card audit's S16): that conversation's action bar opens it and clears this.
    var trayRequest: TrayRequest?
    /// A task or an agent picked on the board, opened when the board has gone down.
    var openAfterBoard: String?
    var openAgentAfterBoard: SessionKey?
    /// Feed card IDs put off with Later, sent here, or refused as handled elsewhere (409 inbox_item_done).
    /// A new draft with the same Inbox reference has its own decision state. Private so a view can only ask by the card
    /// itself (`isLater`), never by its Inbox reference (#6002).
    private var laterMessages: Set<String> = []
    private(set) var sentMessages: Set<String> = []
    private(set) var filedMessages: Set<String> = []
    /// Feed cards the hub refused because the draft itself is gone (settled on another device, or a newer draft took its
    /// place), whatever their Inbox item says.
    private(set) var goneMessages: Set<String> = []
    /// Decision rounds put off with Later on this device alone (`decisionKey`): while the hub is being told, and for this
    /// session with a hub that does not keep Later. And the ones Don't handle took out of Needs You, with their receipts,
    /// until the hub's list says so itself.
    private(set) var laterDecisions: Set<String> = []
    private(set) var dismissedDecisions: [String: String] = [:]
    /// Tasks whose decision is being dismissed or restored, and whose retry is out (their buttons take no second tap).
    private(set) var busyDecisions: Set<String> = []
    private(set) var busyRetries: Set<String> = []
    /// Quick results (QuickResult.callID) the user took back with Undo.
    private(set) var undone: Set<String> = []
    /// Plans being started or dismissed (their card shows it and takes no second tap).
    private(set) var busyPlans: Set<String> = []
    /// Open plans whose last Start attempt was refused as overlapping an existing to-do (`code: "plan_overlap"`).
    private(set) var planOverlaps: [String: PlanOverlapNotice] = [:]
    /// Send, dismissal and Undo share admission for the exact feed card.
    private(set) var busyMessages: Set<String> = []
    /// A bounded read stopped before its frozen recovery cursor completed; the next refresh resumes it.
    private(set) var feedRecoveryPending: Set<String> = []
    var error: String?

    private var earlierFeeds: [String: FeedBuffer] = [:]
    private var olderCursors: [String: String] = [:]
    @ObservationIgnored private var readers: [String: Set<UUID>] = [:]
    @ObservationIgnored private var tailSizes: [String: Int] = [:]
    @ObservationIgnored private var watermarks: [String: String] = [:]
    @ObservationIgnored private var oldest: [String: Date] = [:]
    @ObservationIgnored private var historyLoads: [String: Task<Void, Never>] = [:]
    @ObservationIgnored private var historyTargets: [String: Date] = [:]
    @ObservationIgnored private var priorDepth: [String: (owner: UUID, date: Date)] = [:]
    @ObservationIgnored private var again: Set<String> = []
    private final class ReadFence {
        let id = UUID()
        var messages: Set<String> = []
        var plans: Set<String> = []
        var trays: Set<String> = [] // conversations a tray was pushed for
        var undecidedTrays: Set<String> = [] // … and one this read, begun before it, cannot decide on
    }
    @ObservationIgnored private var reads: [UUID: ReadFence] = [:]
    private var planAPIs: [String: APIClient] = [:] {
        didSet { syncPlanCells() }
    }
    @ObservationIgnored private var browsing: Set<String> = []
    @ObservationIgnored private var needsFullRead: Set<String> = []
    @ObservationIgnored private var todayLoads: [String: Task<Void, Never>] = [:]
    @ObservationIgnored private var pendingPlans: [String: Set<String>] = [:]
    @ObservationIgnored private var earlierLoads: [String: Task<Void, Error>] = [:]
    @ObservationIgnored private var earlierCursors: [String: String] = [:]
    @ObservationIgnored private var feedFloors: [String: Date] = [:]
    @ObservationIgnored private var awaitingFeedFloor: Set<String> = []
    @ObservationIgnored private var feedWindows: [String: UUID] = [:]
    @ObservationIgnored private var feedCursors: [String: String] = [:]
    @ObservationIgnored private var feedAPIs: [String: APIClient] = [:] {
        didSet { syncPlanCells() }
    }
    @ObservationIgnored private var trayAPIs: [String: APIClient] = [:]
    /// Conversations whose tray (or that they have none) is a feed answer's, with no push of that run yet.
    @ObservationIgnored private var readTrays: Set<String> = []
    /// Conversations with a push that may be older or newer than what is kept; only a read begun after it tells. Where such
    /// a read fails it is repeated: how many times so far.
    @ObservationIgnored private var undecidedTrays: [String: Int] = [:]
    @ObservationIgnored private(set) var trayRetries: [String: Task<Void, Never>] = [:]
    /// Conversations whose tray a row outside the chat writes (`watchTray`), with the connection it is read over.
    @ObservationIgnored private var trayWatches: [String: APIClient] = [:]
    @ObservationIgnored private(set) var trayReads: [String: Task<Void, Never>] = [:]
    /// The waits before an undecided push's read is repeated, no more often than there are waits (the web's `TRAY_RETRY_MS`).
    @ObservationIgnored var trayRetryDelays: [Duration] = [.milliseconds(200), .seconds(1), .seconds(3), .seconds(10), .seconds(30), .seconds(60)]
    // Fine-grained observable cells (P5): isolate per-plan, per-conversation plan scope, per-todo plan task,
    // per-conversation tray, and per-conversation feed buffer from cross-conversation invalidation.
    @ObservationIgnored private var plansSnapshot: [String: TaskPlan] = [:]
    @ObservationIgnored private var planAPIsSnapshot: [String: APIClient] = [:]
    @ObservationIgnored private var traysSnapshot: [String: ConversationTray] = [:]
    @ObservationIgnored private var buffersSnapshot: [String: FeedBuffer] = [:]
    @ObservationIgnored private var planTaskByTodoID: [String: PlanTask] = [:]
    @ObservationIgnored private var plannedTodoIDsByConversation: [String: Set<String>] = [:]
    @ObservationIgnored private var planCells: [String: TaskPlanCell] = [:]
    @ObservationIgnored private var conversationPlanCells: [String: ConversationPlansCell] = [:]
    @ObservationIgnored private var planTaskCells: [String: PlanTaskCell] = [:]
    @ObservationIgnored private var planCoverageCells: [PlanCoverageKey: TaskPlanCoverageCell] = [:]
    @ObservationIgnored private var trayCells: [String: ConversationTrayCell] = [:]
    @ObservationIgnored private var bufferCells: [String: FeedBufferCell] = [:]
    @ObservationIgnored private var runningReloadCells: [String: TodoBoolCell] = [:]
    @ObservationIgnored private var runningReloadTasks: [String: Task<Void, Never>] = [:]
    @ObservationIgnored private let showToast: (Toast) -> Void
    @ObservationIgnored private let sessionLookup: (@MainActor (SessionKey) -> Session?)?
    /// Reads the cards, plans and messages the trays list in Needs You and this device has not got.
    @ObservationIgnored private lazy var trayContents = TrayContents(
        link: { [weak self] in self?.trayConnection(for: $0) },
        retell: { [weak self] in await self?.rereadTray($0, without: $1) }
    ) { [weak self] lane, conversation in
        guard let self else { return false }
        if lane == .feed { return try await readPendingFeed(conversation) }
        guard let api = feedAPIs[conversation] ?? trayAPIs[conversation] else { return false }
        return try await refreshCardsHandler(api)
    }
    @ObservationIgnored private let refreshSessionsHandler: @MainActor (APIClient?) async -> Void
    /// Reads the hub's pending cards again; false when the answer was not used.
    @ObservationIgnored private let refreshCardsHandler: @MainActor (APIClient) async throws -> Bool
    /// The connection the hub with this group has now, by number; nil while there is none.
    @ObservationIgnored private let connectionHandler: @MainActor (String) -> Int?
    @ObservationIgnored private let openTodoHandler: (@MainActor (String) -> Void)?
    @ObservationIgnored private let openURLHandler: (@MainActor (URL) -> Void)?
    @ObservationIgnored private let todoStore: TodoStore
    @ObservationIgnored private let viewStore: AssistantViewsStore
    @ObservationIgnored private var generation: UInt = 0
    @ObservationIgnored private var loading: [String: Task<Void, Never>] = [:]
    /// Conversation id → the day its Today card was asked for (once a day).
    @ObservationIgnored private var todayAsked: [String: String] = [:]

    init(todoStore: TodoStore = .shared, viewStore: AssistantViewsStore = AssistantViewsStore(),
         toast: @escaping (Toast) -> Void = { AppModel.shared.toast = $0 },
         sessionLookup: (@MainActor (SessionKey) -> Session?)? = nil,
         refreshSessions: (@MainActor (APIClient?) async -> Void)? = nil,
         refreshCards: (@MainActor (APIClient) async throws -> Bool)? = nil,
         connection: (@MainActor (String) -> Int?)? = nil,
         openTodo: (@MainActor (String) -> Void)? = nil,
         openURL: (@MainActor (URL) -> Void)? = nil) {
        self.todoStore = todoStore
        self.viewStore = viewStore
        self.showToast = toast
        self.sessionLookup = sessionLookup
        self.refreshSessionsHandler = refreshSessions ?? { api in
            await AppModel.shared.refreshRunningSessions(api: api)
        }
        self.refreshCardsHandler = refreshCards ?? { try await AppModel.shared.refreshInteractions($0.group) }
        self.connectionHandler = connection ?? { group in
            AppModel.shared.link(group).flatMap { $0.live.state == .connected ? $0.live.generation : nil }
        }
        self.openTodoHandler = openTodo
        self.openURLHandler = openURL
    }

    /// Entering or leaving Demo Mode, or another hub: nothing of the other side may show.
    func forget() {
        generation &+= 1
        for task in loading.values { task.cancel() }
        loading = [:]
        for task in runningReloadTasks.values { task.cancel() }
        runningReloadTasks = [:]
        for cell in runningReloadCells.values where cell.value { cell.value = false }
        trayContents.forget()
        viewStore.forget()
        plans = [:]
        for task in historyLoads.values { task.cancel() }
        historyLoads = [:]
        for task in earlierLoads.values { task.cancel() }
        earlierLoads = [:]
        pendingPlans = [:]
        historyTargets = [:]
        priorDepth = [:]
        buffers = [:]
        readers = [:]
        again = []
        for task in todayLoads.values { task.cancel() }
        todayLoads = [:]
        todayAsked = [:]
        planAPIs = [:]
        trayAPIs = [:]
        readTrays = []
        undecidedTrays = [:]
        for task in trayRetries.values { task.cancel() }
        trayRetries = [:]
        trayWatches = [:]
        for task in trayReads.values { task.cancel() }
        trayReads = [:]
        browsing = []
        needsFullRead = []
        tailSizes = [:]
        olderCursors = [:]
        watermarks = [:]
        oldest = [:]
        trays = [:]
        routes = [:]
        detailTask = nil
        detailAgent = nil
        fullAgent = nil
        openAfterBoard = nil
        openAgentAfterBoard = nil
        showBoard = false
        undone = []
        error = nil
        todayAsked = [:]
        busyPlans = []
        planOverlaps = [:]
        busyMessages = []
        laterMessages = []
        laterDecisions = []
        dismissedDecisions = [:]
        busyDecisions = []
        busyRetries = []
        sentMessages = []
        filedMessages = []
        goneMessages = []
        feedAPIs = [:]
        feedCursors = [:]
        earlierFeeds = [:]
        earlierCursors = [:]
        awaitingFeedFloor = []
        feedFloors = [:]
        feedWindows = [:]
        feedRecoveryPending = []
        reads = [:]
        // Keep active cell instances alive (as `AppModel.sessionCells` does): resetting `plans`, `trays`, `buffers`,
        // `planAPIs`, and `feedAPIs` already clears their values in-place so mounted views holding empty cells never
        // lose updates after switching hubs or toggling Demo Mode.
    }

    /// Full Screen in the detail sheet: the sheet goes down and the agent's page is pushed onto the assistant page, the
    /// page an agent opened from the Agents tab is. Its back comes to the conversation, not to the sheet.
    func expand(_ key: SessionKey) {
        detailTask = nil
        detailAgent = nil
        fullAgent = key
    }

    /// A dispatch link opens only its task. On iPhone its Agent is pushed on the Assistant stack; elsewhere, or
    /// before an Agent is available, the task's own detail hosts the chat/starting state. Never open In Progress.
    func openDispatchedTask(_ id: String, agent: SessionKey?, pushAgent: Bool) {
        if pushAgent, let agent {
            expand(agent)
        } else {
            fullAgent = nil
            detailAgent = nil
            detailTask = id
            detailTaskAgent = agent
        }
    }

    /// The detail asked for (`detailTask` with its dispatch's Agent, or `detailAgent`) as a value for a stack's path, the
    /// request taken (#13156): the Sidebar layout's page pushes it on its path, so it stays with the root it was opened
    /// on (`SidebarPageRoots`) instead of being pushed by view over whatever the sidebar picks next. Nil when none is asked.
    func takeDetail() -> TaskDetailRoute? {
        let route: TaskDetailRoute
        if let id = detailTask {
            route = TaskDetailRoute(todo: id, taskAgent: detailTaskAgent)
        } else if let key = detailAgent {
            route = TaskDetailRoute(agent: key)
        } else {
            return nil
        }
        detailTask = nil
        detailAgent = nil
        return route
    }

    // MARK: Loading

    func reloadTodos(api: APIClient? = nil) {
        todoStore.reload(api: api)
    }

    private func beginRead() -> ReadFence {
        let fence = ReadFence()
        reads[fence.id] = fence
        return fence
    }

    @discardableResult
    func showFeed(_ conversation: String, owner: UUID, api: APIClient, main: Bool, tail: Bool,
                  refreshTodos: Bool = true) -> Task<Void, Never>? {
        let size: Int? = tail ? (main ? 40 : 200) : nil
        for (other, owners) in readers where other != conversation && owners.contains(owner) {
            hideFeed(other, owner: owner)
        }
        if let previous = feedAPIs[conversation], !api.sameSettingsScope(as: previous) {
            cancelFeed(conversation)
            routes[conversation] = nil
            resetFeedContents(conversation, group: previous.group)
            pendingPlans[conversation] = nil
            readers[conversation] = nil
            feedFloors[conversation] = nil
            awaitingFeedFloor.remove(conversation)
            for (id, plan) in plans where plan.conversation == conversation {
                plans[id] = nil
                planAPIs[id] = nil
            }
            trays[conversation] = nil
            trayAPIs[conversation] = nil
            readTrays.remove(conversation)
            undecidedTrays[conversation] = nil
            todayAsked[conversation] = nil
        } else if tailSizes[conversation] != size {
            cancelFeed(conversation)
            needsFullRead.insert(conversation)
            watermarks[conversation] = nil
            olderCursors[conversation] = nil
            feedCursors[conversation] = nil
        }
        if priorDepth[conversation]?.owner != owner { priorDepth[conversation] = nil }
        readers[conversation, default: []].insert(owner)
        tailSizes[conversation] = size
        feedAPIs[conversation] = api.currentAssistantSettings()
        return load(conversation, refreshTodos: refreshTodos, api: api)
    }

    func hideFeed(_ conversation: String, owner: UUID) {
        guard readers[conversation]?.remove(owner) != nil, readers[conversation]?.isEmpty == true else { return }
        let depth = browsing.contains(conversation) ? oldest[conversation] : nil
        cancelFeed(conversation)
        if let depth { priorDepth[conversation] = (owner, depth) }
        earlierFeeds[conversation] = nil
        earlierCursors[conversation] = nil
        watermarks[conversation] = nil
        olderCursors[conversation] = nil
        feedCursors[conversation] = nil
        needsFullRead.insert(conversation)
        trimIdle(conversation)
        // The chat was left before its read said what the hub's tray is: the row that writes its number asks itself.
        if asksTray(conversation) { readTray(conversation) }
    }

    private func cancelFeed(_ conversation: String) {
        priorDepth[conversation] = nil
        loading.removeValue(forKey: conversation)?.cancel()
        historyLoads.removeValue(forKey: conversation)?.cancel()
        earlierLoads.removeValue(forKey: conversation)?.cancel()
        todayLoads.removeValue(forKey: conversation)?.cancel()
        trayRetries.removeValue(forKey: conversation)?.cancel()
        browsing.remove(conversation)
        historyTargets[conversation] = nil
        again.remove(conversation)
        feedWindows[conversation] = UUID()
    }

    private func current(_ conversation: String, _ api: APIClient, _ ticket: UInt, _ window: UUID?) -> Bool {
        !Task.isCancelled && ticket == generation && feedWindows[conversation] == window && api.sameSettingsScope(as: feedAPIs[conversation])
    }

    private func acceptsWrite(_ card: FeedItem, _ api: APIClient, _ ticket: UInt, _ window: UUID?) -> Bool {
        let owner = feedAPIs[card.conversation]
        return generation == ticket && feedWindows[card.conversation] == window && (owner == nil || api.sameSettingsScope(as: owner))
    }

    @discardableResult
    func load(_ conversation: String, refreshTodos: Bool = true, api injected: APIClient? = nil, retry: Bool = false) -> Task<Void, Never>? {
        guard let api = (injected ?? feedAPIs[conversation] ?? AppModel.shared.api)?.currentAssistantSettings() else { return nil }
        if let previous = feedAPIs[conversation], !api.sameSettingsScope(as: previous) { return nil }
        feedAPIs[conversation] = api
        if !retry, undecidedTrays[conversation] != nil { undecidedTrays[conversation] = 0 } // asked for anew: its repeats count from here
        if let task = loading[conversation] { return task }
        if refreshTodos { reloadTodos(api: injected) }
        let first = needsFullRead.contains(conversation) || tailSizes[conversation] != nil ? nil : buffers[conversation]?.rows.last?.at
        let window = feedWindows[conversation]
        let ticket = generation
        let task = Task {
            defer {
                if generation == ticket, feedWindows[conversation] == window {
                    loading[conversation] = nil
                    if again.remove(conversation) != nil {
                        load(conversation, refreshTodos: false, api: api, retry: retry)
                    } else {
                        retryTray(conversation)
                    }
                }
            }
            guard current(conversation, api, ticket, window) else { return }
            if let size = tailSizes[conversation] {
                do {
                    if try await readTail(conversation, api: api, size: size, ticket: ticket, window: window) { return }
                } catch {
                    if current(conversation, api, ticket, window) {
                        feedRecoveryPending.insert(conversation)
                        if !retry { incompleteFeed() } // said once, not with every repeat
                    }
                    return
                }
                guard current(conversation, api, ticket, window) else { return }
                tailSizes[conversation] = nil
                olderCursors[conversation] = nil
                needsFullRead.insert(conversation)
            }
            var since = first
            var cursor = feedCursors[conversation]
            let fence = beginRead()
            defer { reads[fence.id] = nil }
            var seenCursors: Set<String> = []
            for _ in 0..<FeedPaging.maxPages {
                let res: APIClient.FeedResponse
                do {
                    res = try await api.feed(conversation: conversation, since: since, cursor: cursor)
                } catch let error as APIError where error.status == 400 && cursor != nil {
                    guard current(conversation, api, ticket, window) else { return }
                    // A cursor from before a remote clear is invalid at the hub. Read a fresh window.
                    cursor = nil
                    since = nil
                    feedCursors[conversation] = nil
                    continue
                } catch { return }
                guard current(conversation, api, ticket, window) else { return }
                if let floor = res.clearFloorAt, floor != feedFloors[conversation] {
                    guard floor >= (feedFloors[conversation] ?? .distantPast) else { return }
                    resetFeedContents(conversation, group: api.group)
                    feedFloors[conversation] = floor
                    if since != nil || cursor != nil {
                        since = nil
                        cursor = nil
                        continue
                    }
                }
                if awaitingFeedFloor.contains(conversation), res.clearFloorAt == nil { return }
                awaitingFeedFloor.remove(conversation)
                // A legacy hub ignores cursor; restart its timestamp request rather than applying that unrelated page.
                if cursor != nil, res.nextCursor == nil {
                    cursor = nil
                    feedCursors[conversation] = nil
                    continue
                }
                // The cards' snapshot comes whole with every page: what an event missed comes back here.
                receiveSnapshot(res, conversation: conversation, api: api)
                answered(tray: res.tray, conversation: conversation, api: api, fence: fence)
                let items = res.items.filter {
                    $0.conversation == conversation && !fence.messages.contains($0.id)
                }
                for item in items { viewStore.receive(item, group: api.group) }
                applyPlans(res, conversation: conversation, fence: fence)
                merge(items, into: conversation)
                if let next = res.nextCursor {
                    guard !next.isEmpty else {
                        feedCursors[conversation] = nil
                        needsFullRead.remove(conversation)
                        feedRecoveryPending.remove(conversation)
                        return
                    }
                    feedRecoveryPending.insert(conversation)
                    guard next != cursor, seenCursors.insert(next).inserted else {
                        feedCursors[conversation] = nil
                        incompleteFeed()
                        return
                    }
                    cursor = next
                    feedCursors[conversation] = next
                    continue
                }
                guard let next = FeedPaging.next(after: res.items, since: since) else {
                    needsFullRead.remove(conversation)
                    feedRecoveryPending.remove(conversation)
                    return
                }
                since = next
            }
            if cursor != nil { incompleteFeed() }
        }
        loading[conversation] = task
        return task
    }

    private func computedPlans(for conversation: String) -> [String: TaskPlan] {
        guard let scope = feedAPIs[conversation] else {
            return plansSnapshot.filter { $0.value.conversation == conversation }
        }
        return plansSnapshot.filter { id, plan in
            guard let owner = planAPIsSnapshot[id] ?? feedAPIs[plan.conversation] else {
                return plan.conversation == conversation
            }
            return scope.sameSettingsScope(as: owner)
        }
    }

    private func computedIsTaskCoveredByPlan(_ key: PlanCoverageKey) -> Bool {
        if let scope = feedAPIs[key.conversation] {
            for (id, plan) in plansSnapshot where plan.conversation == key.conversation {
                if let owner = planAPIsSnapshot[id] ?? feedAPIs[plan.conversation], !scope.sameSettingsScope(as: owner) {
                    continue
                }
                if plan.tasks.contains(where: { $0.todoID == key.todoID }) { return true }
            }
            return false
        }
        return plannedTodoIDsByConversation[key.conversation]?.contains(key.todoID) == true
    }

    private func syncPlanCells() {
        plansSnapshot = plans
        planAPIsSnapshot = planAPIs
        var nextPlanTasks: [String: PlanTask] = [:]
        var nextCovered: [String: Set<String>] = [:]
        for plan in plansSnapshot.values.sorted(by: { $0.id < $1.id }) {
            for task in plan.tasks {
                guard let todoID = task.todoID, !todoID.isEmpty else { continue }
                nextCovered[plan.conversation, default: []].insert(todoID)
                if plan.state != .dismissed, nextPlanTasks[todoID] == nil {
                    nextPlanTasks[todoID] = task
                }
            }
        }
        planTaskByTodoID = nextPlanTasks
        plannedTodoIDsByConversation = nextCovered

        for (id, cell) in planCells {
            let next = plansSnapshot[id]
            if cell.value != next { cell.value = next }
        }
        for (conversation, cell) in conversationPlanCells {
            let next = computedPlans(for: conversation)
            if cell.value != next { cell.value = next }
        }
        for (todoID, cell) in planTaskCells {
            let next = nextPlanTasks[todoID]
            if cell.value != next { cell.value = next }
        }
        for (key, cell) in planCoverageCells {
            let next = computedIsTaskCoveredByPlan(key)
            if cell.value != next { cell.value = next }
        }
    }

    private func syncTrayCells() {
        traysSnapshot = trays
        for (conversation, cell) in trayCells {
            let next = traysSnapshot[conversation]
            if cell.value != next { cell.value = next }
        }
    }

    private func syncBufferCells() {
        buffersSnapshot = buffers
        for (conversation, cell) in bufferCells {
            let next = buffersSnapshot[conversation]
            if cell.value !== next { cell.value = next }
        }
    }

    /// One plan by id: redraws only when that plan changes, not on unrelated plan updates (P5).
    func plan(_ id: String) -> TaskPlan? {
        if let cell = planCells[id] { return cell.value }
        let cell = TaskPlanCell(plansSnapshot[id])
        planCells[id] = cell
        return cell.value
    }

    /// One conversation's server-authoritative tray projection: updates in other conversations never redraw observers (P5).
    func tray(for conversation: String) -> ConversationTray? {
        if let cell = trayCells[conversation] { return cell.value }
        let cell = ConversationTrayCell(traysSnapshot[conversation])
        trayCells[conversation] = cell
        return cell.value
    }

    /// Plans visible to one conversation's manager scope: isolated per conversation so other managers/conversations
    /// changing plans never redraw this conversation (P5).
    func plans(for conversation: String) -> [String: TaskPlan] {
        if let cell = conversationPlanCells[conversation] { return cell.value }
        let cell = ConversationPlansCell(computedPlans(for: conversation))
        conversationPlanCells[conversation] = cell
        return cell.value
    }

    /// Whether any plan in `conversation` (within its manager scope) already owns `todoID`, backed by a per-(conversation,
    /// todoID) boolean cell so new plans never invalidate unrelated historical task cards (P5).
    func isTaskCoveredByPlan(_ todoID: String, conversation: String) -> Bool {
        let key = PlanCoverageKey(conversation: conversation, todoID: todoID)
        if let cell = planCoverageCells[key] { return cell.value }
        let cell = TaskPlanCoverageCell(computedIsTaskCoveredByPlan(key))
        planCoverageCells[key] = cell
        return cell.value
    }

    /// One conversation's feed buffer cell: prevents another conversation's feed creation/reset from invalidating this one.
    private func feedBuffer(for conversation: String) -> FeedBuffer? {
        if let cell = bufferCells[conversation] { return cell.value }
        let cell = FeedBufferCell(buffersSnapshot[conversation])
        bufferCells[conversation] = cell
        return cell.value
    }

    private func applyPlans(_ page: APIClient.FeedResponse, conversation: String, fence: ReadFence) {
        let pending = Set(page.pendingPlanIDs ?? [])
        for (id, plan) in page.plans ?? [:] where plan.id == id {
            guard plan.conversation == conversation || pending.contains(id) else { continue }
            if fence.plans.contains(id) {
                if planAPIs[id] == nil, plans[id]?.conversation == plan.conversation { planAPIs[id] = feedAPIs[conversation] }
                continue
            }
            if let previous = plans[id]?.updatedAt, let incoming = plan.updatedAt, previous > incoming { continue }
            if let api = feedAPIs[conversation], !api.sameSettingsScope(as: planAPIs[id]) { planAPIs[id] = api }
            if plans[id] != plan { plans[id] = plan }
        }
    }

    private func readTail(_ conversation: String, api: APIClient, size: Int, ticket: UInt, window: UUID?) async throws -> Bool {
        var restart = false
        while current(conversation, api, ticket, window) {
            let mark = watermarks[conversation]
            let fence = beginRead()
            defer { reads[fence.id] = nil }
            var read: APIClient.FeedRead = mark.map(APIClient.FeedRead.changes) ?? .tail(size)
            var boundary = mark
            var seen: Set<String> = []
            var openPlans: Set<String>?
            var snapshotIDs: Set<String> = []
            do {
                while current(conversation, api, ticket, window) {
                    let page = try await api.feed(conversation: conversation, read: read)
                    guard current(conversation, api, ticket, window) else { return true }
                    if let floor = page.clearFloorAt, floor > (feedFloors[conversation] ?? .distantPast) {
                        resetFeedContents(conversation, group: api.group)
                        feedFloors[conversation] = floor
                        awaitingFeedFloor.remove(conversation)
                        if mark != nil || !seen.isEmpty { throw EarlierFeedError.windowChanged }
                    }
                    guard page.clearFloorAt == feedFloors[conversation] else { return true }
                    if page.clearFloorAt != nil { awaitingFeedFloor.remove(conversation) }
                    guard !awaitingFeedFloor.contains(conversation) else { return true }
                    if seen.isEmpty {
                        if mark == nil {
                            guard let first = page.watermark, !first.isEmpty else { return false }
                            boundary = first
                            oldest[conversation] = page.items.first?.at
                            olderCursors[conversation] = page.olderCursor
                            buffers[conversation]?.resetPending()
                        }
                        receiveSnapshot(page, conversation: conversation, api: api)
                        answered(tray: page.tray, conversation: conversation, api: api, fence: fence)
                    }
                    if mark != nil, let newer = page.watermark, let current = boundary,
                       JSON.compareOccurrenceTimes(newer, current) == .orderedDescending { boundary = newer }
                    applyPlans(page, conversation: conversation, fence: fence)
                    if let pending = page.pendingPlanIDs, size == 40 {
                        openPlans = (openPlans ?? []).union(pending)
                    }
                    let accepts: (FeedItem) -> Bool = { item in
                        item.conversation == conversation && !fence.messages.contains(item.id)
                    }
                    let items = page.items.filter(accepts)
                    let pending = (page.pendingItems ?? []).filter(accepts)
                    if mark == nil {
                        snapshotIDs.formUnion(items.map(\.id))
                        snapshotIDs.formUnion(pending.map(\.id))
                    }
                    for item in items + pending { viewStore.receive(item, group: api.group) }
                    merge(items, into: conversation, pending: pending)
                    guard let next = mark == nil ? page.pendingCursor : page.nextCursor, !next.isEmpty else {
                        if let openPlans {
                            for id in pendingPlans[conversation, default: []].subtracting(openPlans)
                            where plans[id]?.state == .open && !fence.plans.contains(id) && api.sameSettingsScope(as: planAPIs[id]) {
                                plans[id] = nil
                                planAPIs[id] = nil
                            }
                            pendingPlans[conversation] = openPlans
                        }
                        if mark == nil {
                            buffers[conversation]?.trim(to: 0) { item in
                                snapshotIDs.contains(item.id) || fence.messages.contains(item.id) || self.busyMessages.contains(item.id)
                            }
                        }
                        watermarks[conversation] = boundary
                        if mark != nil, !browsing.contains(conversation), (buffers[conversation]?.timelineCount ?? 0) > 2048 {
                            watermarks[conversation] = nil
                            again.insert(conversation)
                        }
                        feedRecoveryPending.remove(conversation)
                        return true
                    }
                    feedRecoveryPending.insert(conversation)
                    guard seen.insert(next).inserted else { throw EarlierFeedError.incomplete }
                    read = mark == nil ? .pending(next) : .next(next)
                }
            } catch let error as APIError where error.status == 400 && !seen.isEmpty && !restart {
                guard current(conversation, api, ticket, window) else { return true }
                watermarks[conversation] = nil
                restart = true
            } catch EarlierFeedError.windowChanged where !restart {
                restart = true
            }
        }
        return true
    }

    func olderCursor(_ conversation: String) -> String? { olderCursors[conversation] }

    @discardableResult
    func resumeFeedHistory(_ conversation: String, owner: UUID, through: Date?) -> Task<Void, Never>? {
        guard readers[conversation]?.contains(owner) == true else { return nil }
        var target = through
        if let depth = priorDepth[conversation], depth.owner == owner {
            priorDepth[conversation] = nil
            let after = Date(timeIntervalSinceReferenceDate: depth.date.timeIntervalSinceReferenceDate.nextUp)
            target = min(target ?? after, after)
        }
        guard let target else { return nil }
        return olderFeed(conversation, through: target)
    }

    @discardableResult
    func olderFeed(_ conversation: String, through: Date?) -> Task<Void, Never>? {
        guard readers[conversation]?.isEmpty == false, let api = feedAPIs[conversation] else { return nil }
        if watermarks[conversation] == nil, let initial = loading[conversation] {
            let ticket = generation, window = feedWindows[conversation]
            return Task {
                await initial.value
                guard current(conversation, api, ticket, window), watermarks[conversation] != nil else { return }
                await olderFeed(conversation, through: through)?.value
            }
        }
        guard olderCursors[conversation]?.isEmpty == false else { return nil }
        browsing.insert(conversation)
        let target = through ?? .distantPast
        historyTargets[conversation] = min(historyTargets[conversation] ?? target, target)
        if let task = historyLoads[conversation] { return task }
        let window = feedWindows[conversation], ticket = generation, floor = feedFloors[conversation]
        let task = Task {
            defer {
                if current(conversation, api, ticket, window), floor == feedFloors[conversation] {
                    historyLoads[conversation] = nil
                    historyTargets[conversation] = nil
                }
            }
            var seen: Set<String> = []
            while current(conversation, api, ticket, window), let cursor = olderCursors[conversation], !cursor.isEmpty,
                  let requested = historyTargets[conversation], (oldest[conversation] ?? .distantFuture) >= requested {
                guard seen.insert(cursor).inserted else { incompleteFeed(); return }
                let fence = beginRead()
                defer { reads[fence.id] = nil }
                do {
                    let page = try await api.feed(conversation: conversation, read: .older(cursor))
                    guard current(conversation, api, ticket, window), floor == feedFloors[conversation],
                          page.clearFloorAt == floor, cursor == olderCursors[conversation] else { return }
                    applyPlans(page, conversation: conversation, fence: fence)
                    let items = page.items.filter {
                        $0.conversation == conversation && !fence.messages.contains($0.id) && buffers[conversation]?.contains($0.id) != true
                    }
                    for item in items { viewStore.receive(item, group: api.group) }
                    merge(items, into: conversation)
                    oldest[conversation] = page.items.first?.at ?? oldest[conversation]
                    olderCursors[conversation] = page.olderCursor
                    if requested == .distantPast { return }
                } catch {
                    guard current(conversation, api, ticket, window) else { return }
                    if (error as? APIError)?.status == 400 {
                        watermarks[conversation] = nil
                        olderCursors[conversation] = nil
                        if loading[conversation] != nil { again.insert(conversation) }
                        load(conversation, refreshTodos: false, api: api)
                    } else { incompleteFeed() }
                    return
                }
            }
        }
        historyLoads[conversation] = task
        return task
    }

    /// The operation receipt or the transcript stream superseded the feed's previous window.
    func resetFeedAfterClear(_ conversation: String, group: String, at floor: Date?, api: APIClient?) {
        if let previous = feedAPIs[conversation], previous.group != group { return }
        if let floor, let current = feedFloors[conversation], floor <= current { return }
        cancelFeed(conversation)
        resetFeedContents(conversation, group: group)
        if let floor {
            feedFloors[conversation] = floor
            awaitingFeedFloor.remove(conversation)
        } else {
            awaitingFeedFloor.insert(conversation)
        }
        if readers[conversation]?.isEmpty == false {
            load(conversation, refreshTodos: false, api: feedAPIs[conversation] ?? api)
        }
    }

    private func resetFeedContents(_ conversation: String, group: String) {
        buffers[conversation] = nil
        priorDepth[conversation] = nil
        browsing.remove(conversation)
        earlierLoads.removeValue(forKey: conversation)?.cancel()
        olderCursors[conversation] = nil
        watermarks[conversation] = nil
        oldest[conversation] = nil
        historyLoads.removeValue(forKey: conversation)?.cancel()
        historyTargets[conversation] = nil
        earlierFeeds[conversation] = nil
        earlierCursors[conversation] = nil
        feedCursors[conversation] = nil
        feedRecoveryPending.remove(conversation)
        viewStore.forget(conversation: conversation, group: group)
    }

    func loadEarlierFeed(_ conversation: String, api: APIClient) async throws {
        guard api.sameSettingsScope(as: feedAPIs[conversation]) else { throw EarlierFeedError.windowChanged }
        if let task = earlierLoads[conversation] { return try await task.value }
        let window = feedWindows[conversation], ticket = generation
        let task = Task {
            defer {
                if window == feedWindows[conversation], ticket == generation, !Task.isCancelled { earlierLoads[conversation] = nil }
            }
            try await readEarlierFeed(conversation, api: api)
        }
        earlierLoads[conversation] = task
        try await task.value
    }

    private func readEarlierFeed(_ conversation: String, api: APIClient) async throws {
        try Task.checkCancellation()
        let window = feedWindows[conversation]
        let ticket = generation
        var cursor = earlierCursors[conversation]
        if cursor == "" { return }
        var seenCursors: Set<String> = []
        for _ in 0..<FeedPaging.maxPages {
            let fence = beginRead()
            defer { reads[fence.id] = nil }
            let res = try await api.feed(conversation: conversation, cursor: cursor, beforeClear: true, compact: tailSizes[conversation] != nil)
            try Task.checkCancellation()
            guard current(conversation, api, ticket, window) else { return }
            guard let floor = res.clearFloorAt, !awaitingFeedFloor.contains(conversation), floor == feedFloors[conversation] else {
                throw EarlierFeedError.windowChanged
            }
            if cursor == nil { receiveSnapshot(res, conversation: conversation, api: api) }
            let items = res.items.filter { $0.conversation == conversation && !fence.messages.contains($0.id) }
            for item in items { viewStore.receive(item, group: api.group) }
            applyPlans(res, conversation: conversation, fence: fence)
            if earlierFeeds[conversation] == nil { earlierFeeds[conversation] = FeedBuffer() }
            earlierFeeds[conversation]?.insert(items)
            guard let next = res.nextCursor, !next.isEmpty else { earlierCursors[conversation] = ""; return }
            guard next != cursor, seenCursors.insert(next).inserted else { break }
            cursor = next
            earlierCursors[conversation] = next
        }
        throw EarlierFeedError.incomplete
    }

    nonisolated private enum EarlierFeedError: Error { case windowChanged, incomplete }

    /// Whether `incoming` supersedes `current`: a new non-empty epoch replaces, and within one epoch only a higher rev wins.
    nonisolated static func newerTray(_ incoming: ConversationTray, than current: ConversationTray?) -> Bool {
        guard !incoming.epoch.rawValue.isEmpty else { return false }
        guard let current else { return true }
        return incoming.epoch != current.epoch || incoming.rev > current.rev
    }

    /// Top-level `task:<id>` keys from the running tray entry that are absent from `hasTodo`, in order and deduplicated.
    nonisolated static func missingRunningTopTaskIDs(in tray: ConversationTray, hasTodo: (String) -> Bool) -> [String] {
        guard let rows = tray.entries.running?.rows, !rows.isEmpty else { return [] }
        var missing: [String] = []
        var seen = Set<String>()
        for row in rows where row.root == nil {
            let raw = row.key.rawValue
            guard raw.hasPrefix("task:") else { continue }
            let id = String(raw.dropFirst("task:".count))
            guard !id.isEmpty, !hasTodo(id), seen.insert(id).inserted else { continue }
            missing.append(id)
        }
        return missing
    }

    /// Top-level `task:<id>` keys from the running tray entry that are absent from `known`, in order and deduplicated.
    nonisolated static func missingRunningTopTaskIDs(in tray: ConversationTray, known: [String: TodoItem]) -> [String] {
        missingRunningTopTaskIDs(in: tray) { known[$0] != nil }
    }

    /// A pushed tray. Pushes come in order, so after one of the kept run another run's is the newer. Until then the kept
    /// tray is a feed answer's, and another run's push may be from before it: undecided, it is not kept, and a new read
    /// says which run is the hub's now (the web's `pushedTray`).
    func received(tray: ConversationTray, conversation: String, api: APIClient? = nil) {
        guard !conversation.isEmpty else { return }
        if trays[conversation]?.epoch != tray.epoch, readTrays.contains(conversation) {
            for fence in reads.values { fence.undecidedTrays.insert(conversation) }
            undecidedTrays[conversation] = 0
            guard readers[conversation]?.isEmpty == false else {
                if trayReads[conversation] == nil { readTray(conversation) }
                return
            }
            if loading[conversation] != nil { again.insert(conversation) } else { load(conversation, refreshTodos: false) }
            return
        }
        for fence in reads.values { fence.trays.insert(conversation) }
        if readTrays.remove(conversation) != nil { undecidedTrays[conversation] = nil }
        keep(tray: tray, conversation: conversation, api: api)
    }

    /// A push still undecided once the reads are over, as the one that would tell failed: the hub will not push the same
    /// tray again, so the read is repeated, each time after a longer wait. What is shown stays as it is until one is
    /// answered (the web's `retryTray`).
    private func retryTray(_ conversation: String) {
        trayRetries.removeValue(forKey: conversation)?.cancel()
        guard let retries = undecidedTrays[conversation], retries < trayRetryDelays.count else { return }
        undecidedTrays[conversation] = retries + 1
        let wait = trayRetryDelays[retries], ticket = generation, window = feedWindows[conversation]
        trayRetries[conversation] = Task {
            guard (try? await Task.sleep(for: wait)) != nil, generation == ticket, feedWindows[conversation] == window else { return }
            trayRetries[conversation] = nil
            guard undecidedTrays[conversation] != nil, readers[conversation]?.isEmpty == false else { return }
            load(conversation, refreshTodos: false, retry: true)
        }
    }

    /// A resumed connection brings what was missed, but not a second time the push whose reads failed while the hub was
    /// away: the feeds open with one are read again.
    func resumed() {
        for conversation in undecidedTrays.keys {
            if readers[conversation]?.isEmpty == false { load(conversation, refreshTodos: false) } else { readTray(conversation) }
        }
    }

    /// Keeps the tray of a conversation whose chat may not be open, for the row that writes its number (the sidebar's Main
    /// Chat). The hub pushes a tray as it changes, so only the first one, and the one after a reconnect, is asked for;
    /// while the chat is open its own reads bring it.
    @discardableResult
    func watchTray(_ conversation: String, api: APIClient) -> Task<Void, Never>? {
        guard !conversation.isEmpty else { return nil }
        trayWatches[conversation] = api.currentAssistantSettings()
        return asksTray(conversation) && trayReads[conversation] == nil ? readTray(conversation) : nil
    }

    /// Whether a watched conversation's tray has still to be asked for: the hub has not said what it is, nor that it has none
    /// (an older hub: no row asks it twice), or a push came that the last answer does not place, with no one reading then.
    private func asksTray(_ conversation: String) -> Bool {
        trays[conversation] == nil && !readTrays.contains(conversation) || undecidedTrays[conversation] != nil
    }

    /// Reads a watched conversation's tray, and nothing else of its feed. A push that this read cannot place has it read
    /// again after a wait, as the chat's reads do (`retryTray`); any other read that fails leaves what is shown until the
    /// next push or reconnect.
    @discardableResult
    private func readTray(_ conversation: String) -> Task<Void, Never>? {
        guard let api = trayWatches[conversation], readers[conversation]?.isEmpty != false else { return nil }
        trayReads[conversation]?.cancel()
        let ticket = generation, waits = [Duration.zero] + trayRetryDelays
        let task = Task {
            defer { if !Task.isCancelled, ticket == generation { trayReads[conversation] = nil } }
            for wait in waits {
                if wait > .zero { try? await Task.sleep(for: wait) }
                guard rowReads(conversation, ticket) else { return }
                let fence = beginRead()
                defer { reads[fence.id] = nil }
                let page = try? await api.feed(conversation: conversation, read: .tail(1))
                guard rowReads(conversation, ticket) else { return }
                if let page {
                    answered(tray: page.tray, conversation: conversation, api: api, fence: fence)
                    again.remove(conversation) // set for a chat's read to repeat; this one repeats itself
                }
                if undecidedTrays[conversation] == nil { return }
            }
        }
        trayReads[conversation] = task
        return task
    }

    private func rowReads(_ conversation: String, _ ticket: UInt) -> Bool {
        !Task.isCancelled && ticket == generation && readers[conversation]?.isEmpty != false
    }

    /// The tray of a feed answer. Every answer of a hub that has one carries it, so one without takes the kept tray away:
    /// its number is no longer known. Runs have no order of their own: when a push overtook the answer and they are not
    /// of one run, either may be the older, so what is kept stays, undecided, and the feed is read once more (the web's
    /// `answeredTray`).
    private func answered(tray: ConversationTray?, conversation: String, api: APIClient, fence: ReadFence) {
        let kept = trays[conversation]?.epoch
        if kept == nil || kept != tray?.epoch {
            if fence.trays.contains(conversation) || fence.undecidedTrays.contains(conversation) {
                undecidedTrays[conversation] = undecidedTrays[conversation] ?? 0
                again.insert(conversation)
                return
            }
            readTrays.insert(conversation)
        }
        if !fence.undecidedTrays.contains(conversation) { undecidedTrays[conversation] = nil }
        if let tray {
            keep(tray: tray, conversation: conversation, api: api)
        } else if kept != nil {
            trays[conversation] = nil
        }
    }

    private func keep(tray: ConversationTray, conversation: String, api: APIClient?) {
        if let api {
            trayAPIs[conversation] = api.currentAssistantSettings()
        }
        let accepted = Self.newerTray(tray, than: trays[conversation])
        if accepted, trays[conversation] != tray { trays[conversation] = tray }
        let activeTray = accepted ? tray : trays[conversation]
        guard let activeTray else { return }
        let client = api ?? feedAPIs[conversation] ?? trayAPIs[conversation]
        let targetManager = (client ?? AppModel.shared.api)?.currentAssistantSettings().managerID
        let missing = Self.missingRunningTopTaskIDs(in: activeTray) { todoStore.itemNow($0, manager: targetManager) != nil }
        if !missing.isEmpty {
            todoStore.fetchMissingTodos(missing, api: client)
        }
    }

    private func receiveSnapshot(_ res: APIClient.FeedResponse, conversation: String, api: APIClient) {
        viewStore.receive(res.views ?? [:], conversation: conversation, group: api.group)
        viewStore.receiveActions(res.viewActions ?? [:], conversation: conversation, group: api.group)
        viewStore.receiveBlocks(res.viewBlocks ?? [], conversation: conversation, group: api.group)
    }

    private func incompleteFeed() {
        let message = String(localized: "Task updates aren't fully loaded. Refresh to continue.")
        error = message
        showToast(Toast(message, style: .error))
    }

    @discardableResult
    func reconnected(api: APIClient? = nil) -> [Task<Void, Never>] {
        feedAPIs.keys.compactMap { conversation in
            guard readers[conversation]?.isEmpty == false || (api != nil && readers[conversation] == nil) else { return nil }
            if loading[conversation] != nil { again.insert(conversation) }
            return load(conversation, refreshTodos: false, api: api ?? feedAPIs[conversation])
        } + trayWatches.keys.compactMap { readTray($0) }
    }

    func received(_ item: FeedItem, group: String = "") {
        // An authoritative push or write receipt wins over a snapshot already in flight, including a no-op Undo.
        if let api = feedAPIs[item.conversation], api.group != group { return }
        for fence in reads.values { fence.messages.insert(item.id) }
        if !awaitingFeedFloor.contains(item.conversation) {
            if item.at > (feedFloors[item.conversation] ?? .distantPast) {
                viewStore.receive(item, group: group)
                merge([item], into: item.conversation)
            } else if earlierFeeds[item.conversation]?.contains(item.id) == true {
                earlierFeeds[item.conversation]?.insert([item])
                viewStore.receive(item, group: group)
            }
        }
        // As a `todos` push: spaced, and only when the hub's revision moved (`TodoStore.pushed`).
        if item.kind == .plan || item.kind == .task || item.kind == .receipt || item.kind == .review || item.kind == .report {
            todoStore.pushed()
        }
        if item.kind == .task, let id = item.ref, todoStore.byID[id] == nil {
            todoStore.ensureTodo(id, writeSeq: item.todoWriteSeq)
        }
        if item.kind == .plan, let plan = item.plan, plan.conversation == item.conversation { received(plan) }
    }

    func received(_ plan: TaskPlan) {
        for fence in reads.values { fence.plans.insert(plan.id) }
        if let api = feedAPIs[plan.conversation], !api.sameSettingsScope(as: planAPIs[plan.id]) { planAPIs[plan.id] = api }
        if plan.state == .open, planAPIs[plan.id] == nil {
            for (main, size) in tailSizes where size == 40 && readers[main]?.isEmpty == false {
                if loading[main] != nil { again.insert(main) }
                load(main, refreshTodos: false, api: feedAPIs[main])
            }
        }
        if plans[plan.id] != plan { plans[plan.id] = plan }
        if plan.state != .open { planOverlaps[plan.id] = nil }
        // A plan can name a to-do whose `todos` notification is still in the delayed/backoff path: fetch it now.
        for task in plan.tasks {
            if let id = task.todoID, todoStore.byID[id] == nil {
                todoStore.ensureTodo(id, writeSeq: task.todoWriteSeq)
            }
        }
    }

    /// A suggested rule was answered, or is no longer offered (#5802): the plans held here drop it. The hub sends no
    /// plan event for it and a feed read brings only what came since, so nothing else would take it off them.
    func ruleSuggestionSettled(_ id: TodoDecisionRuleSuggestionID) {
        for (key, plan) in plans where plan.suggestion?.id == id {
            plans[key] = plan.withoutSuggestion
        }
    }

    private func keep(_ item: FeedItem) -> Bool {
        if busyMessages.contains(item.id) { return true }
        switch item.kind {
        case .message: return item.ref != nil && item.dismissedAt == nil && item.filedAt == nil && item.sentAt == nil
        case .plan: return item.ref.flatMap { plans[$0]?.state } == .open
        case .task, .review, .receipt, .report:
            guard let todo = item.ref.flatMap({ todos[$0] }) else { return false }
            return !todo.isDone && !todo.isCancelled
        default: return false
        }
    }

    private func trimIdle(_ conversation: String, to limit: Int = 0) {
        var latest: [String: Set<FeedItem.Kind>] = [:]
        buffers[conversation]?.trim(to: limit) { item in
            guard self.keep(item) else { return false }
            guard let id = item.ref, [.task, .receipt, .review, .report].contains(item.kind) else { return true }
            return latest[id, default: []].insert(item.kind).inserted
        }
    }

    private func merge(_ items: [FeedItem], into conversation: String, pending: [FeedItem] = []) {
        if buffers[conversation] == nil { buffers[conversation] = FeedBuffer() }
        guard let buffer = buffers[conversation] else { return }
        buffer.insert(items + pending, pending: pending)
        if readers[conversation]?.isEmpty == true {
            trimIdle(conversation)
        } else if buffer.timelineCount > 2048, !browsing.contains(conversation), loading[conversation] == nil {
            if tailSizes[conversation] != nil, watermarks[conversation] != nil {
                watermarks[conversation] = nil
                load(conversation, refreshTodos: false, api: feedAPIs[conversation])
            } else if readers[conversation] == nil {
                trimIdle(conversation, to: 1024)
            }
        }
    }

    // MARK: What a conversation shows

    /// Owning manager recorded from `conversation`'s feed or tray API scope, if known.
    func conversationManager(for conversation: String) -> String? {
        (feedAPIs[conversation] ?? trayAPIs[conversation])?.currentAssistantSettings().managerID
    }

    /// Whether a to-do's manager stamp belongs to `conversationManager`'s canonical manager scope.
    func matchesManager(_ todoManager: String?, conversationManager: String?) -> Bool {
        todoStore.canonicalManager(todoManager) == todoStore.canonicalManager(conversationManager)
    }

    /// One to-do by id: redraws only when that to-do changes, not on unrelated to-do updates (P5).
    func todo(_ id: String) -> TodoItem? { todoStore.item(id) }

    /// One to-do within `(manager, id)` scope (P5).
    func todo(_ id: String, manager: String?) -> TodoItem? { todoStore.item(id, manager: manager) }

    /// One to-do by id only while open or failed-to-start: completed edits never invalidate, reopening wakes immediately (P5).
    func openOrFailedTodo(_ id: String) -> TodoItem? { todoStore.openOrFailedItem(id) }

    /// Open or failed-to-start to-do within `(manager, id)` scope (P5).
    func openOrFailedTodo(_ id: String, manager: String?) -> TodoItem? { todoStore.openOrFailedItem(id, manager: manager) }

    /// Unobserved snapshot of one to-do by id for tap actions and one-shot reads (P5).
    func todoNow(_ id: String) -> TodoItem? { todoStore.byIDNow[id] }

    /// Unobserved snapshot of one to-do within `(manager, id)` scope (P5).
    func todoNow(_ id: String, manager: String?) -> TodoItem? { todoStore.itemNow(id, manager: manager) }

    /// One to-do's server view summary by id (P5).
    func todoView(_ id: String) -> TodoSummary? { todoStore.view(id) }

    /// One to-do's server view summary within `(manager, id)` scope (P5).
    func todoView(_ id: String, manager: String?) -> TodoSummary? { todoStore.view(id, manager: manager) }

    /// Single-todo detail lookup state for one `(manager, id)` pair (P5).
    func todoLookupState(_ id: String, manager: String? = nil) -> TodoStore.TodoLookupState {
        todoStore.lookupState(id, manager: manager)
    }

    /// One-way cold-start flag: flips true once after the first todo list read settles (P5).
    var hasLoadedTodosOnce: Bool { todoStore.hasLoadedOnce }

    /// Per-conversation manual Retry list-reload state when no specific missing task IDs are available (P5).
    func isReloadingRunningTasks(for conversation: String) -> Bool {
        if let cell = runningReloadCells[conversation] { return cell.value }
        let cell = TodoBoolCell(runningReloadTasks[conversation] != nil)
        runningReloadCells[conversation] = cell
        return cell.value
    }

    private func setRunningReloading(_ conversation: String, _ active: Bool) {
        if let cell = runningReloadCells[conversation] {
            if cell.value != active { cell.value = active }
        } else if active {
            runningReloadCells[conversation] = TodoBoolCell(true)
        }
    }

    /// Waits until all in-flight per-conversation running Retry reloads finish (tests).
    func waitForRunningReloads() async {
        while !runningReloadTasks.isEmpty {
            let tasks = Array(runningReloadTasks.values)
            for task in tasks { await task.value }
        }
    }

    /// Triggers deduplicated single-todo detail fetches (or manual Retry) for missing running tray rows.
    /// When manual Retry runs with no `task:` IDs or with missing standalone `agent:` rows, refreshes sessions
    /// alongside todos so standalone Agent rows recover from the local session cache.
    func syncMissingRunningTasks(
        for conversation: String,
        ids: [String],
        force: Bool,
        hasMissingAgents: Bool = false,
        api: APIClient? = nil
    ) {
        let client = api ?? feedAPIs[conversation] ?? trayAPIs[conversation]
        if !ids.isEmpty {
            todoStore.fetchMissingTodos(ids, api: client, force: force)
            if force, hasMissingAgents, runningReloadTasks[conversation] == nil {
                setRunningReloading(conversation, true)
                let ticket = generation
                runningReloadTasks[conversation] = Task { [weak self] in
                    guard let self else { return }
                    defer {
                        if self.generation == ticket {
                            self.runningReloadTasks.removeValue(forKey: conversation)
                            self.setRunningReloading(conversation, false)
                        }
                    }
                    await self.refreshSessionsHandler(client)
                }
            }
        } else if force {
            guard runningReloadTasks[conversation] == nil else { return }
            setRunningReloading(conversation, true)
            let ticket = generation
            runningReloadTasks[conversation] = Task { [weak self] in
                guard let self else { return }
                defer {
                    if self.generation == ticket {
                        self.runningReloadTasks.removeValue(forKey: conversation)
                        self.setRunningReloading(conversation, false)
                    }
                }
                async let todosRefresh: Void = self.todoStore.refresh(api: client, afterCurrent: true)
                async let sessionsRefresh: Void = self.refreshSessionsHandler(client)
                _ = await (todosRefresh, sessionsRefresh)
            }
        }
    }

    /// Whether the last read of this Needs You row, by key, came back without what it asks with.
    func trayContentFailed(_ key: String, for conversation: String) -> Bool { trayContents.shown(conversation).failed.contains(key) }

    /// Whether the hub said that the conversation, whose tray this is, is deleted.
    func trayDeleted(_ conversation: String) -> Bool { trayContents.shown(conversation).deleted }

    /// The connection the conversation's hub has now, by number; nil while there is none.
    func trayConnection(for conversation: String) -> Int? {
        (feedAPIs[conversation] ?? trayAPIs[conversation]).flatMap { connectionHandler($0.group) }
    }

    /// Whether the hub's whole list, read since, did not have this card (`card:<id>`), plan or message card: it only says how
    /// such a row reads.
    func trayContentOver(_ key: String, for conversation: String) -> Bool { trayContents.shown(conversation).over.contains(key) }

    /// Reads what the tray lists in Needs You and this device has not got (`ActionTrayContent.toRead`, `TrayContents`).
    /// When to look again while it is still missing; nil when nothing more is read by itself.
    @discardableResult
    func readTrayContents(for conversation: String, keys: [String], force: Bool = false) async -> Date? {
        await trayContents.read(conversation, keys: keys, tray: tray(for: conversation)?.stamp, force: force)
    }

    /// Has the hub's tray once more, for a card the hub's whole list does not have.
    private func rereadTray(_ conversation: String, without keys: Set<String>) async {
        guard let api = feedAPIs[conversation], keys.contains(where: {
            $0.hasPrefix("card:") && !AppModel.shared.hasInteraction(String($0.dropFirst("card:".count)), group: api.group)
        }) else { return }
        let ticket = generation, window = feedWindows[conversation], fence = beginRead()
        defer { reads[fence.id] = nil }
        guard let tray = try? await api.feed(conversation: conversation, read: .tail(1)).tray,
              current(conversation, api, ticket, window) else { return }
        answered(tray: tray, conversation: conversation, api: api, fence: fence)
    }

    /// The feed's pending lane; whether it was read to its end. The newest item is only in `items`, as the timeline's: it
    /// is kept when it is a message card. Neither the timeline nor the watermark moves.
    private func readPendingFeed(_ conversation: String) async throws -> Bool {
        guard let api = feedAPIs[conversation] else { return false }
        let ticket = generation, window = feedWindows[conversation], floor = feedFloors[conversation]
        let fence = beginRead()
        defer { reads[fence.id] = nil }
        var read = APIClient.FeedRead.tail(1), seen: Set<String> = []
        while true {
            let page = try await api.feed(conversation: conversation, read: read)
            guard current(conversation, api, ticket, window), floor == feedFloors[conversation], page.clearFloorAt == floor else { return false }
            if let tray = page.tray { answered(tray: tray, conversation: conversation, api: api, fence: fence) }
            applyPlans(page, conversation: conversation, fence: fence)
            let pending = (page.items.filter { $0.kind == .message } + (page.pendingItems ?? []))
                .filter { $0.conversation == conversation && !fence.messages.contains($0.id) }
            for item in pending { viewStore.receive(item, group: api.group) }
            merge([], into: conversation, pending: pending)
            guard let next = page.pendingCursor, !next.isEmpty else { return true }
            guard seen.insert(next).inserted else { return false }
            read = .pending(next)
        }
    }

    func feed(_ conversation: String, includeBeforeClear: Bool = false) -> [FeedItem] {
        let current = feedBuffer(for: conversation)?.rows ?? []
        guard includeBeforeClear else { return current }
        return (earlierFeeds[conversation]?.rows ?? []) + current
    }

    /// O(1) lookup of one feed item in `conversation` via its `FeedBuffer` position index.
    func feedItem(_ id: String, in conversation: String) -> FeedItem? {
        feedBuffer(for: conversation)?.item(id)
    }

    /// Pending/historical `.message` cards of `conversation`: ignores task/receipt/report/view feed churn (P5).
    func messageItems(for conversation: String) -> [FeedItem] {
        feedBuffer(for: conversation)?.messages ?? []
    }

    /// First feed timestamp per referenced to-do id in `conversation`: ignores repeated receipts for known tasks (P5).
    func taskRefDates(for conversation: String) -> [String: Date] {
        feedBuffer(for: conversation)?.taskRefDates ?? [:]
    }

    /// The tasks the conversation opened, newest first (per-conversation cell, P5).
    func tasks(of conversation: String) -> [TodoItem] {
        todoStore.originatedTasks(of: conversation)
    }

    /// Tasks originated or supervised by `conversation`, newest first (per-conversation cell, P5).
    func conversationTodos(of conversation: String) -> [TodoItem] {
        todoStore.conversationTodos(of: conversation)
    }

    /// Open or failed-to-start tasks originated or supervised by `conversation`, newest first (per-conversation cell, P5).
    func openOrFailedTodos(of conversation: String) -> [TodoItem] {
        todoStore.openOrFailedTodos(of: conversation)
    }

    /// All open or failed-to-start tasks across conversations, newest first (shared cell, P5).
    var openOrFailedTodosAll: [TodoItem] { todoStore.openOrFailedTodosAll }

    /// All to-dos pre-sorted newest first (shared cell built once on list update, P4/P5).
    var sortedTodosNewestFirst: [TodoItem] { todoStore.sortedTodosNewestFirst }

    /// All `part_of` descendants of `rootID` via `TodoStore`'s parent index (eliminates per-row full scans in `RowSteps`).
    func subtaskDescendants(of rootID: String) -> [TodoItem] {
        todoStore.descendants(of: rootID)
    }

    /// Manager-scoped `part_of` descendants of `rootID` (prevents cross-manager same-ID subtree leaks).
    func subtaskDescendants(of rootID: String, manager: String?) -> [TodoItem] {
        todoStore.descendants(of: rootID, manager: manager)
    }

    /// Active `"machineID/sessionID"` keys owned by open originated tasks (shared cell, P5).
    var activeOriginAgentKeys: Set<String> { todoStore.activeOriginAgentKeys }

    /// Manual (no `origin`) to-do IDs (shared cell, P5).
    var manualTodoIDs: Set<String> { todoStore.manualTodoIDs }

    /// The agents going on that the conversation's action bar and board show besides its tasks (#1113): in the main
    /// conversation the ones no task stands for (opened by hand on the Agents page); in the others none.
    func agents(of conversation: String) -> [DockAgent] {
        let model = AppModel.shared
        guard let main = model.assistantMain?.sessionID, conversation == main else { return [] }
        let group = model.hub?.group ?? ""
        let keys = Set(todoStore.activeOriginAgentKeys.compactMap { raw -> SessionKey? in
            guard let slash = raw.firstIndex(of: "/") else { return nil }
            return SessionKey(group: group, machineID: String(raw[..<slash]), sessionID: String(raw[raw.index(after: slash)...]))
        })
        return DockAgent.shown(model.goingAgents, conversation: conversation, main: main, group: group,
                               taskAgents: keys, manualTodos: todoStore.manualTodoIDs)
    }

    /// The task (a todo from an assistant conversation, not done) an agent works for.
    func task(of key: SessionKey) -> TodoItem? {
        guard key.group == (AppModel.shared.hub?.group ?? "") else { return nil }
        return todoStore.openOrFailedTodosAll.first { t in
            t.origin != nil && t.doneAt == nil && t.activeAgents.contains { $0.machineID == key.machineID && $0.sessionID == key.sessionID }
        }
    }

    /// The task's agents as the app knows them now (the Agents page's sessions), with their last line and step: a card
    /// follows each new step of an agent that only runs tools (`AppModel.sessionWithLine(_:)`).
    func sessions(_ todo: TodoItem) -> [Session] {
        let group = AppModel.shared.hub?.group ?? ""
        let lookup = sessionLookup ?? { AppModel.shared.sessionWithLine($0) }
        return todo.activeAgents.compactMap { lookup(SessionKey(group: group, machineID: $0.machineID, sessionID: $0.sessionID)) }
    }

    /// The task's agents for status/count projections (action bar, dock): reads `AppModel.session(_:)` so streaming
    /// last-line text and tool-step ticks do not redraw the bar (`Session.sameForItsPage`, P5).
    func statusSessions(_ todo: TodoItem, group: String? = nil, model: AppModel = .shared) -> [Session] {
        let resolvedGroup = group ?? model.hub?.group ?? ""
        let lookup = sessionLookup ?? { model.session($0) }
        return todo.activeAgents.compactMap { lookup(SessionKey(group: resolvedGroup, machineID: $0.machineID, sessionID: $0.sessionID)) }
    }

    /// One Agent's session as a task's status reads it (per-session cell, P5).
    func statusSession(_ key: SessionKey, model: AppModel = .shared) -> Session? {
        sessionLookup.map { $0(key) } ?? model.session(key)
    }

    /// Calm superseded info when a failed start is covered by a related active or finished to-do, or marked superseded
    /// by the hub's view (#21809). When `now` is omitted, reads the shared per-ID cell without per-card full scans.
    func supersededInfo(for todo: TodoItem, now: Date? = nil) -> TodoSupersededInfo? {
        if let now {
            let view = todoStore.viewsNow[todo.id]
            let target: TodoSupersededTarget? = (todo.failedToStart || view?.isSuperseded == true)
                ? TodoTriageLogic.supersededFailedStartTargets(todoStore.todosNow, now: now, views: todoStore.viewsNow)[todo.id]
                : nil
            return TodoTriageLogic.supersededSummary(
                view: view,
                superseded: target != nil,
                target: target,
                titleOf: { self.todoStore.byIDNow[$0]?.title }
            )
        }
        // `supersededSummary(for:)` already tracks only `supersededCells[id]` (derived from `viewsSnapshot` + failed
        // starts), so ordinary cards never subscribe to `viewCells[id]` or redraw on `view.run` ticks (P5).
        return todoStore.supersededSummary(for: todo.id)
    }

    func state(_ todo: TodoItem) -> TaskState {
        if supersededInfo(for: todo) != nil { return .done }
        let state = TaskState(todo: todo, sessions: sessions(todo))
        // A hub from before #1077 leaves the todo open when the agent did not start; its plan still says why.
        if state == .notStarted, todo.agents.isEmpty, planError(todo) != nil { return .failed }
        if state == .notStarted, !todo.isDone, !todo.isCancelled, let rolled = activeSubtaskState(for: todo) {
            return rolled
        }
        return state
    }

    /// Rolled-up active state from the server's step view (`hasActiveStepView`) or open direct `part_of` subtasks.
    private func activeSubtaskState(for todo: TodoItem) -> TaskState? {
        var rolled = todoStore.view(todo.id)?.activeStepTaskState
        if rolled == .working { return .working }
        for child in todoStore.directChildren(of: todo.id) {
            guard child.id != todo.id, !child.isDone, !child.isCancelled, !child.id.hasPrefix("todo_od_") else { continue }
            var childState = TaskState(todo: child, sessions: sessions(child))
            if childState == .notStarted, let viewState = todoStore.view(child.id)?.activeStepTaskState {
                childState = viewState
            }
            if childState == .working { return .working }
            if childState == .waiting || child.wait != nil { rolled = .waiting }
        }
        return rolled
    }

    /// Why the task's agent did not start: the todo's own word, else its plan's (nil while it may still start).
    func startFailure(_ todo: TodoItem) -> String? {
        if let e = todo.startError, !e.isEmpty { return e }
        return todo.agents.isEmpty ? planError(todo) : nil
    }

    private func planError(_ todo: TodoItem) -> String? {
        guard let task = planTask(todo), !task.isCoveredOrSkipped,
              let error = task.error, !error.isEmpty else { return nil }
        return error
    }

    /// The plan task behind this to-do, including one a plan took over without leaving `plan_id` on the to-do.
    /// Reads per-plan or per-todo cells so unrelated plans never redraw this card (P5).
    func planTask(_ todo: TodoItem) -> PlanTask? {
        if let id = todo.planID, !id.isEmpty,
           let own = plan(id)?.tasks.first(where: { $0.todoID == todo.id }) {
            return own
        }
        if let cell = planTaskCells[todo.id] { return cell.value }
        let cell = PlanTaskCell(planTaskByTodoID[todo.id])
        planTaskCells[todo.id] = cell
        return cell.value
    }

    func retryLauncher(_ todo: TodoItem, features: Set<String> = AppModel.shared.hubFeatures) -> String? {
        TaskStartRemedy.retryLauncher(planTask(todo), features: features)
    }

    func startFailureRow(_ todo: TodoItem) -> String? {
        let task = planTask(todo)
        if let line = TaskStartRemedy.failureLine(code: task?.errorCode, args: task?.errorArgs) { return line }
        return startFailure(todo).map(StartFailureWords.rowLine)
    }

    func startFailureCard(_ todo: TodoItem, canOpen: Bool) -> String? {
        let task = planTask(todo)
        if let line = TaskStartRemedy.failureLine(code: task?.errorCode, args: task?.errorArgs) {
            return String(localized: "Didn't start: \(line) [Tasks Store 38bbb7]")
        }
        return startFailure(todo).map { StartFailureWords.cardLine($0, canOpen: canOpen) }
    }

    /// The detail page leads with the coded short line; its raw hub error remains available under Details.
    func startFailureSummary(_ todo: TodoItem) -> String? {
        let task = planTask(todo)
        return TaskStartRemedy.failureLine(code: task?.errorCode, args: task?.errorArgs) ?? startFailure(todo)
    }

    /// A direct to-do link may arrive before its conversation's feed; read it so the coded remedy fields can appear.
    func loadStartRemedy(_ todo: TodoItem) async {
        guard planTask(todo) == nil, startFailure(todo) != nil, let origin = todo.origin, !origin.isEmpty else { return }
        await load(origin, refreshTodos: false)?.value
    }

    /// Whether nobody has started a task whose Agent is not up: no start is on its way either, so it is Not started, as
    /// the tray's row and the web say it, and not Starting.
    func isUnstarted(_ todo: TodoItem, _ state: TaskState) -> Bool {
        state == .notStarted && !AssistantEntries.startInFlight(todo, plans: plans)
    }

    /// A task's state in words where its card stands alone.
    func stateLabel(_ todo: TodoItem, _ state: TaskState) -> String { isUnstarted(todo, state) ? state.todoLabel : state.label }

    /// What a waiting task waits for (#3274): the first of its agents that waits to be woken, in its own words.
    func waitLine(_ todo: TodoItem) -> String? { sessions(todo).lazy.compactMap(\.waitLine).first }

    /// The task's agent to open first: the one that waits for the user, then the one working, then the latest.
    func leadSession(_ todo: TodoItem) -> Session? {
        sessions(todo).min { a, b in
            a.state.priority != b.state.priority ? a.state.priority < b.state.priority : (a.updatedAt ?? .distantPast) > (b.updatedAt ?? .distantPast)
        }
    }

    /// What the task's agents are asking the user, oldest first, using per-session interaction cells (P5).
    func interactions(_ todo: TodoItem) -> [Interaction] {
        let model = AppModel.shared
        let group = model.hub?.group ?? ""
        let keys: [SessionKey]
        if let sessionLookup {
            keys = todo.activeAgents.compactMap { sessionLookup(SessionKey(group: group, machineID: $0.machineID, sessionID: $0.sessionID))?.key }
        } else {
            keys = todo.activeAgents.map { SessionKey(group: group, machineID: $0.machineID, sessionID: $0.sessionID) }
        }
        var seen: Set<String> = []
        var result: [Interaction] = []
        for key in keys {
            for ix in model.aggregateInteractions(for: key) where seen.insert(ix.uid).inserted {
                result.append(ix)
            }
        }
        if result.count > 1 {
            result.sort { ($0.createdAt ?? .distantPast, $0.id) < ($1.createdAt ?? .distantPast, $1.id) }
        }
        return result
    }

    /// The cards over `conversation`'s composer: its own, and those of the tasks it handed out or supervises now, once their
    /// supervisor passed them on. Backed by `TodoStore`'s per-conversation active-agent projection and `AppModel`'s
    /// per-session interaction cells (shared by `QuestionDock` and `AssistantActionBar`, P5).
    func dockCards(own: [DockCard], conversation: String, model: AppModel = .shared) -> [DockCard] {
        let group = model.hub?.group ?? ""
        var tasks: [String: DockCard] = [:]
        var items: [QuestionDockLogic.Item] = []
        for ref in todoStore.conversationActiveAgents(of: conversation) {
            for agent in ref.agents {
                let key = SessionKey(group: group, machineID: agent.machineID, sessionID: agent.sessionID)
                if let sessionLookup, sessionLookup(key) == nil { continue }
                for ix in model.aggregateInteractions(for: key) where tasks[ix.id] == nil && ix.delegating != true {
                    tasks[ix.id] = DockCard(interaction: ix, from: ref.title, task: true)
                    items.append(.init(id: ix.id, createdAt: ix.createdAt))
                }
            }
        }
        var byID = tasks
        for card in own { byID[card.id] = card }
        let order = QuestionDockLogic.order(own: own.map { .init(id: $0.id, createdAt: $0.interaction.createdAt) }, tasks: items)
        return order.compactMap { byID[$0] }
    }

    /// The main conversation's Today card, once a day: the hub makes it on the first ask and answers it after that.
    @discardableResult
    func loadToday(_ conversation: String, api injected: APIClient? = nil) -> Task<Void, Never>? {
        let day = Date.now.formatted(.iso8601.year().month().day())
        guard todayAsked[conversation] != day, let api = injected ?? feedAPIs[conversation] ?? AppModel.shared.api else { return nil }
        if let loading = todayLoads[conversation] { return loading }
        let ticket = generation, window = feedWindows[conversation]
        let task = Task {
            defer { if generation == ticket, feedWindows[conversation] == window { todayLoads[conversation] = nil } }
            guard generation == ticket, feedWindows[conversation] == window else { return }
            let item = try? await api.today(conversation: conversation)
            guard generation == ticket, feedWindows[conversation] == window, !Task.isCancelled,
                  let item, item.conversation == conversation else { return }
            todayAsked[conversation] = day
            received(item, group: api.group)
        }
        todayLoads[conversation] = task
        return task
    }

    // MARK: Actions

    func feedAPI(for conversation: String) -> APIClient? {
        feedAPIs[conversation] ?? AppModel.shared.api
    }

    func inboxItem(for itemID: String, conversation: String) -> InboxItem? {
        cardItem(itemID, conversation: conversation)
    }

    /// Send and dismiss admit only one operation per displayed card, before their first suspension. No words, or a blank
    /// left to fill in, sends nothing (the hub refuses the blank too).
    func sendMessage(_ card: FeedItem, itemID: String, text: String, selectedSender: String? = nil, api injected: APIClient? = nil) async {
        guard messageState(card, itemID: itemID) == .open, !busyMessages.contains(card.id),
              let api = injected ?? feedAPIs[card.conversation] else { return }
        let reply = ReplyDraftText.of(draft: card.draft, edited: text)
        guard reply.isReady else {
            if let notice = reply.notice { showToast(Toast(notice, style: .error)) }
            return
        }
        let ticket = beginMessage(card.id), window = feedWindows[card.conversation]
        defer { endMessage(card.id, generation: ticket) }
        // Keep the Inbox's optimistic filing, saved failed reply and item-wide Send lock on the existing path.
        if injected == nil, let item = cardItem(itemID, conversation: card.conversation) {
            let sent = await InboxStore.shared.send(item, text: text, card: card.id, selectedSender: selectedSender, api: api) { [weak self] e in
                guard let self, acceptsWrite(card, api, ticket, window) else { return false }
                return putAwayGone(card, itemID: itemID, e, api: api)
            }
            guard acceptsWrite(card, api, ticket, window) else { return }
            if sent { sentMessages.insert(card.id) } else { InboxStore.shared.reload() }
            return
        }
        do {
            try await api.inboxReply(itemID, text: text, card: card.id, selectedSender: selectedSender)
            guard acceptsWrite(card, api, ticket, window) else { return }
            sentMessages.insert(card.id)
            Haptics.success()
            InboxStore.shared.reload()
        } catch {
            guard acceptsWrite(card, api, ticket, window), !putAwayGone(card, itemID: itemID, error, api: api) else { return }
            if OutboundSenderError.isSenderInvalidationError(error) {
                OutboundSendersCache.shared.invalidateInbox(scope: api.outboundSenderScope, itemID: itemID)
            }
            let message = OutboundSenderError.localizedMessage(for: error) ?? error.localizedDescription
            showToast(Toast(String(localized: "Reply not sent: \(message)"), style: .error))
        }
    }

    @discardableResult
    func dismissMessage(_ card: FeedItem, api injected: APIClient? = nil) async -> Bool {
        guard card.kind == .message, let id = card.ref, messageState(card, itemID: id) == .open,
              !busyMessages.contains(card.id), let api = injected ?? feedAPIs[card.conversation] else { return false }
        let ticket = beginMessage(card.id), window = feedWindows[card.conversation]
        defer { endMessage(card.id, generation: ticket) }
        do {
            let result = try await api.dismissDraft(card.id, original: card.draft ?? "")
            guard acceptsWrite(card, api, ticket, window), result.item.conversation == card.conversation, result.item.id == card.id else { return false }
            received(result.item, group: api.group)
            Haptics.success()
            // The hub restores no draft whose message can no longer be replied to.
            guard !result.dismissalID.isEmpty, result.item.filedAt == nil else {
                showToast(Toast(String(localized: "Draft dismissed. Nothing was sent."), style: .success))
                return true
            }
            showToast(Toast(String(localized: "Draft dismissed. Nothing was sent."), style: .success,
                            action: Toast.Action(title: String(localized: "Undo")) { [weak self] in
                                Task {
                                    guard self?.acceptsWrite(card, api, ticket, window) == true else { return }
                                    await self?.undoDismissMessage(card, receipt: result.dismissalID, api: api, expectedGeneration: ticket)
                                }
                            }, duration: Theme.Motion.draftUndo))
            return true
        } catch {
            guard acceptsWrite(card, api, ticket, window),
                  !putAwayGone(card, itemID: id, error, dismissing: true, api: api) else { return false }
            showToast(Toast(String(localized: "Couldn't dismiss draft: \(error.localizedDescription)"), style: .error))
            return false
        }
    }

    /// Turns the draft down with the owner's words: they go to the conversation that wrote it, the card leaves Needs You,
    /// and what is written next is a new card. True once the hub took them.
    @discardableResult
    func rejectMessage(_ card: FeedItem, reason: String, api injected: APIClient? = nil) async -> Bool {
        let words = reason.trimmingCharacters(in: .whitespacesAndNewlines)
        guard card.kind == .message, !words.isEmpty, let id = card.ref, messageState(card, itemID: id) == .open,
              !busyMessages.contains(card.id), let api = injected ?? feedAPIs[card.conversation] else { return false }
        let ticket = beginMessage(card.id), window = feedWindows[card.conversation]
        defer { endMessage(card.id, generation: ticket) }
        do {
            try await api.rejectDraft(id, card: card.id, reason: words)
            guard acceptsWrite(card, api, ticket, window) else { return false }
            // The hub's push brings the card as it recorded it; this puts it away without waiting.
            var latest = messageCard(card)
            if latest.dismissedAt == nil, case .object(var body)? = latest.body {
                body["dismissed_at"] = .string(Date.now.formatted(.iso8601))
                body["reject_reason"] = .string(words)
                latest.body = .object(body)
                received(latest, group: api.group)
            }
            Haptics.success()
            showToast(Toast(String(localized: "Your reason is with the AI. The rewrite will be a new card."), style: .success))
            return true
        } catch {
            guard acceptsWrite(card, api, ticket, window), !putAwayGone(card, itemID: id, error, api: api) else { return false }
            showToast(Toast(String(localized: "Couldn't send the draft back: \(error.localizedDescription)"), style: .error))
            return false
        }
    }

    /// The refusals that say a card is over, whatever was asked of it: its item was handled or merged, another device
    /// settled the card, or a newer draft took its place.
    nonisolated static let goneCodes: Set<String> = ["inbox_item_done", "task_draft_stale", "task_draft_dismissed"]

    /// Puts a card away at once when `error` says it is gone (`dismissing`: any conflict does, Don't Handle has no other),
    /// then reads the feed and the Inbox again for what became of it. False leaves the card, and saying why, to the caller.
    private func putAwayGone(_ card: FeedItem, itemID: String, _ error: any Error, dismissing: Bool = false, api: APIClient) -> Bool {
        guard let e = error as? APIError, e.status == 409, dismissing || Self.goneCodes.contains(e.code ?? "") else { return false }
        if e.code == "inbox_item_done" {
            filedMessages.insert(card.id)
            if let item = cardItem(itemID, conversation: card.conversation) { InboxStore.shared.filedElsewhere(item) }
        } else {
            goneMessages.insert(card.id)
        }
        showToast(Toast(String(localized: "This draft was already dealt with elsewhere, so it was put away here.")))
        load(card.conversation, refreshTodos: false, api: api)
        InboxStore.shared.reload()
        return true
    }

    @discardableResult
    func undoDismissMessage(_ card: FeedItem, receipt: String, api: APIClient, expectedGeneration: UInt? = nil) async -> Bool {
        guard !receipt.isEmpty, !busyMessages.contains(card.id),
              expectedGeneration == nil || generation == expectedGeneration else { return false }
        let ticket = beginMessage(card.id), window = feedWindows[card.conversation]
        defer { endMessage(card.id, generation: ticket) }
        do {
            let item = try await api.undoDraftDismissal(card.id, receipt: receipt)
            guard acceptsWrite(card, api, ticket, window), item.conversation == card.conversation, item.id == card.id else { return false }
            received(item, group: api.group)
            laterMessages.remove(card.id)
            Haptics.tap()
            return true
        } catch {
            guard acceptsWrite(card, api, ticket, window) else { return false }
            showToast(Toast(String(localized: "Couldn't restore draft: \(error.localizedDescription)"), style: .error))
            if let e = error as? APIError, e.status == 409 { load(card.conversation, refreshTodos: false, api: api) }
            return false
        }
    }

    private func beginMessage(_ id: String) -> UInt {
        busyMessages.insert(id)
        for fence in reads.values { fence.messages.insert(id) }
        return generation
    }

    private func endMessage(_ id: String, generation ticket: UInt) {
        guard generation == ticket else { return }
        for fence in reads.values { fence.messages.insert(id) }
        busyMessages.remove(id)
    }

    func later(_ cardID: String) { laterMessages.insert(cardID) }
    /// Put off with Later, by the card's own id: Needs You and the chat's feed both ask this, so a card whose Inbox item
    /// (`ref`) differs from its id leaves both (#6002).
    func isLater(_ card: FeedItem) -> Bool { laterMessages.contains(card.id) }
    /// A message card this device no longer has was put off, sent or closed here.
    func messageOver(_ id: String) -> Bool {
        laterMessages.contains(id) || sentMessages.contains(id) || filedMessages.contains(id) || goneMessages.contains(id)
    }
    /// A card put off with Later, opened again (a hand-off card's one line, #5932).
    func unlater(_ cardID: String) { laterMessages.remove(cardID) }

    // MARK: Decisions (Later / Don't handle on a decision row)

    /// One round of one task's decision, as the web keys it (`decisionLaterKey`): a new round is a new question, so
    /// Later and Don't handle do not follow the task to it. Nil without a round to name. All timestamp sources use the
    /// same round-trip token, so a snapshot gaining latestReview does not rename the same round. Invalid old strings
    /// remain usable as-is; API requests still send the hub's original `review_at` string.
    nonisolated static func decisionKey(_ todo: TodoItem) -> String? {
        func canonical(_ raw: String) -> String {
            JSON.parseDate(raw).map { String($0.timeIntervalSince1970) } ?? raw
        }
        let round: String
        if let at = todo.supervision?.latestReview?.at {
            round = String(at.timeIntervalSince1970)
        } else if let raw = todo.decisionReview?.reviewAt, !raw.isEmpty {
            round = canonical(raw)
        } else if let raw = todo.ask?.askedAt, !raw.isEmpty {
            round = canonical(raw)
        } else {
            return nil
        }
        return "decision:\(todo.manager ?? ""):\(todo.id):\(round)"
    }

    /// Whether the hub keeps Later for every device (`DecisionLater`).
    var hubKeepsLater: Bool { AppModel.shared.hubFeatures.contains(DecisionLater.feature) }

    /// Later: the hub leaves the round out on every device for a while (`putOffDecision`). One that does not keep Later, or
    /// a to-do with no round to name, is put off here until the app starts again, by an empty round as the web keys it.
    func laterDecision(_ todo: TodoItem) {
        guard hubKeepsLater, let round = todo.laterRound else {
            laterDecisions.insert(Self.laterKey(todo))
            Haptics.tap()
            return
        }
        Task { await putOffDecision(todo, round: round) }
    }

    /// Later, kept by the hub (`PUT /tasks/{id}/decision-later`): the row leaves at once, and a toast says when it shows again
    /// and offers Undo. A failure brings the row back; 409: the round moved on, so the list is read again.
    @discardableResult
    func putOffDecision(_ todo: TodoItem, round: String, api injected: APIClient? = nil) async -> Bool {
        guard !busyDecisions.contains(todo.id),
              let api = (injected ?? AppModel.shared.api)?.manager(todoStore.named(todo.id)) else { return false }
        let key = Self.laterKey(todo), ticket = generation
        busyDecisions.insert(todo.id)
        laterDecisions.insert(key)
        Haptics.tap()
        defer { if generation == ticket { busyDecisions.remove(todo.id) } }
        do {
            let later = try await api.putOffDecision(todo.id, roundAt: round)
            guard generation == ticket else { return false }
            todoStore.markLater(todo.id, later, manager: todo.manager)
            laterDecisions.remove(key)
            reloadTodos(api: injected)
            let time = JSON.parseDate(later.laterUntil)?.formatted(date: .omitted, time: .shortened) ?? ""
            showToast(Toast(String(localized: "Shows again at \(time) [Decision Later]"), style: .success,
                            action: later.receipt.map { receipt in
                                Toast.Action(title: String(localized: "Undo")) { [weak self] in
                                    Task { await self?.resumeDecision(todo, later: later, receipt: receipt, api: api, expectedGeneration: ticket) }
                                }
                            }, duration: Theme.Motion.draftUndo))
            return true
        } catch {
            guard generation == ticket else { return false }
            laterDecisions.remove(key)
            showToast(Toast(String(localized: "Couldn't save for later: \(error.localizedDescription) [Decision Later]"), style: .error))
            if let e = error as? APIError, e.status == 409 { reloadTodos(api: injected) }
            return false
        }
    }

    /// Undo of Later: the round is back on every device, unless it moved on (409: the list is read again).
    @discardableResult
    func resumeDecision(_ todo: TodoItem, later: DecisionLater, receipt: String, api: APIClient, expectedGeneration: UInt? = nil) async -> Bool {
        guard !busyDecisions.contains(todo.id), expectedGeneration == nil || generation == expectedGeneration else { return false }
        busyDecisions.insert(todo.id)
        let ticket = generation
        defer { if generation == ticket { busyDecisions.remove(todo.id) } }
        do {
            try await api.resumeDecision(todo.id, roundAt: later.roundAt, receipt: receipt)
            guard generation == ticket else { return false }
            todoStore.markLater(todo.id, nil, manager: todo.manager)
            reloadTodos()
            Haptics.tap()
            return true
        } catch {
            guard generation == ticket else { return false }
            showToast(Toast(String(localized: "Couldn't restore: \(error.localizedDescription)"), style: .error))
            if let e = error as? APIError, e.status == 409 { reloadTodos() }
            return false
        }
    }

    /// Show Now on the task's page: Undo of a Later pressed on any device, once its toast is long gone.
    @discardableResult
    func showNow(_ todo: TodoItem, later: DecisionLater, receipt: String, api injected: APIClient? = nil) async -> Bool {
        guard let api = (injected ?? AppModel.shared.api)?.manager(todoStore.named(todo)) else { return false }
        return await resumeDecision(todo, later: later, receipt: receipt, api: api)
    }

    /// `decisionKey`, or the web's key for a to-do with no round (`decisionLaterKey`, an empty round).
    nonisolated static func laterKey(_ todo: TodoItem) -> String {
        decisionKey(todo) ?? "decision:\(todo.manager ?? ""):\(todo.id):"
    }

    /// Whether Needs You leaves this decision out: put off or dismissed, here or on another device (the hub's
    /// `decision_later` and `dismissal_id`).
    func decisionHidden(_ todo: TodoItem) -> Bool {
        let key = Self.laterKey(todo)
        return laterDecisions.contains(key) || dismissedDecisions[key] != nil || todo.decisionDismissed || todo.decisionPutOff(now: .now)
    }

    /// Don't handle: the hub keeps the round dismissed and the task open (`POST /todos/{id}/decision-dismiss`); a toast
    /// offers Undo for a few seconds. 409: the round moved on, so the list is read again.
    @discardableResult
    func dismissDecision(_ todo: TodoItem, api injected: APIClient? = nil) async -> Bool {
        if let ask = todo.ask, ask.keptAnswer != nil { return await handBlockedAnswer(todo, ask: ask, api: injected) }
        guard let round = todo.decisionReview?.reviewAt, let key = Self.decisionKey(todo), !busyDecisions.contains(todo.id),
              let api = (injected ?? AppModel.shared.api)?.manager(todoStore.named(todo.id)) else { return false }
        busyDecisions.insert(todo.id)
        let ticket = generation
        defer { if generation == ticket { busyDecisions.remove(todo.id) } }
        do {
            let result = try await api.dismissDecision(todo.id, reviewAt: round)
            guard generation == ticket else { return false }
            dismissedDecisions[key] = result.dismissalID ?? ""
            laterDecisions.remove(key)
            reloadTodos(api: injected)
            Haptics.success()
            let receipt = result.dismissalID ?? ""
            showToast(Toast(String(localized: "Decision dismissed. The task stays open."), style: .success,
                            action: receipt.isEmpty ? nil : Toast.Action(title: String(localized: "Undo")) { [weak self] in
                                Task { await self?.undoDecisionDismissal(todo, receipt: receipt, api: api, expectedGeneration: ticket) }
                            }, duration: Theme.Motion.draftUndo))
            return true
        } catch {
            guard generation == ticket else { return false }
            showToast(Toast(String(localized: "Couldn't dismiss: \(error.localizedDescription)"), style: .error))
            if let e = error as? APIError, e.status == 409 { reloadTodos(api: injected) }
            return false
        }
    }

    /// Don't handle on a blocked round (#25490): the asks route's decline hands its kept answer to the to-do's supervisor
    /// to pass on (#25534), and the round leaves the asks. Not a dismissal: nothing to undo.
    private func handBlockedAnswer(_ todo: TodoItem, ask: TodoAsk, api injected: APIClient?) async -> Bool {
        guard !busyDecisions.contains(todo.id),
              let api = (injected ?? AppModel.shared.api)?.manager(todoStore.named(todo.id)) else { return false }
        let listed = todoStore.askID(todo: todo.id, round: ask.askedAt)
        busyDecisions.insert(todo.id)
        let ticket = generation
        defer { if generation == ticket { busyDecisions.remove(todo.id) } }
        do {
            _ = try await api.answerAsk(todo: todo.id, ask: listed.isEmpty ? "todo:decision@\(ask.askedAt)" : listed,
                                        TodoAskAnswer(outcome: "decline"), opID: UUID())
            guard generation == ticket else { return false }
            reloadTodos(api: injected)
            Haptics.success()
            showToast(Toast(String(localized: "Recorded. It couldn't reach the Agent, so the supervisor will pass it on [To-dos Answers]"),
                            style: .success))
            return true
        } catch {
            guard generation == ticket else { return false }
            showToast(Toast(String(localized: "Couldn't dismiss: \(error.localizedDescription)"), style: .error))
            if let e = error as? APIError, e.status == 409 { reloadTodos(api: injected) }
            return false
        }
    }

    @discardableResult
    func undoDecisionDismissal(_ todo: TodoItem, receipt: String, api: APIClient, expectedGeneration: UInt? = nil) async -> Bool {
        guard let round = todo.decisionReview?.reviewAt, let key = Self.decisionKey(todo), !receipt.isEmpty, !busyDecisions.contains(todo.id),
              expectedGeneration == nil || generation == expectedGeneration else { return false }
        busyDecisions.insert(todo.id)
        let ticket = generation
        defer { if generation == ticket { busyDecisions.remove(todo.id) } }
        do {
            try await api.undoDecisionDismissal(todo.id, reviewAt: round, receipt: receipt)
            guard generation == ticket else { return false }
            dismissedDecisions[key] = nil
            laterDecisions.remove(key)
            reloadTodos()
            Haptics.tap()
            return true
        } catch {
            guard generation == ticket else { return false }
            showToast(Toast(String(localized: "Couldn't restore: \(error.localizedDescription)"), style: .error))
            if let e = error as? APIError, e.status == 409 { reloadTodos() }
            return false
        }
    }

    /// Retry on a task whose agent did not start, Continue on one a model error cut off: `POST /todos/{id}/retry`.
    /// An alternative launcher is sent only to a hub that advertises it; both variants share one busy ticket.
    @discardableResult
    func retry(_ todo: TodoItem, launcher: String? = nil, features: Set<String> = AppModel.shared.hubFeatures,
               api injected: APIClient? = nil) async -> Bool {
        guard !busyRetries.contains(todo.id), let api = (injected ?? AppModel.shared.api)?.manager(todoStore.named(todo.id)) else { return false }
        if launcher != nil, !features.contains(TaskStartRemedy.retryLauncherFeature) {
            showToast(Toast(String(localized: "This hub can't start it on another launcher yet. Update Persona on the hub, or Retry."), style: .error))
            return false
        }
        busyRetries.insert(todo.id)
        let ticket = generation
        defer { if generation == ticket { busyRetries.remove(todo.id) } }
        do {
            let result = try await api.retryTodo(todo.id, launcher: launcher)
            guard generation == ticket else { return false }
            try await todoStore.applyConfirmed(result, api: api)
            guard generation == ticket else { return false }
            Haptics.success()
            return true
        } catch {
            guard generation == ticket else { return false }
            showToast(Toast(String(localized: "Couldn't start it again: \(error.localizedDescription)"), style: .error))
            if let e = error as? APIError, e.status == 409 { reloadTodos(api: injected) }
            return false
        }
    }

    /// Answers the task's startup question. The hub restarts the task itself, so no chat message is resent here.
    func answerStart(_ todo: TodoItem, choice: String, features: Set<String> = AppModel.shared.hubFeatures,
                     api injected: APIClient? = nil) async throws {
        guard features.contains(TaskStartRemedy.answerFeature) else {
            throw APIError(status: 0, message: String(localized: "This hub can't answer this startup question yet."))
        }
        guard let api = (injected ?? AppModel.shared.api)?.manager(todoStore.named(todo.id)) else {
            throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]"))
        }
        let ticket = generation
        do {
            let result = try await api.answerTaskStart(todo.id, choice: choice)
            guard generation == ticket else { return }
            if let result { try await todoStore.applyConfirmed(result, api: api) } else { reloadTodos(api: injected) }
            guard generation == ticket else { return }
            Haptics.success()
        } catch {
            guard generation == ticket else { return }
            throw error
        }
    }

    enum MessageState { case open, sent, filed, dismissed }

    func messageCard(_ card: FeedItem) -> FeedItem {
        if card.kind == .message {
            return feedBuffer(for: card.conversation)?.messageItem(card.id) ?? card
        }
        return feedBuffer(for: card.conversation)?.item(card.id) ?? card
    }

    private func cardItem(_ itemID: String, conversation: String) -> InboxItem? {
        let owner = AppModel.shared.itemManager(feedAPIs[conversation]?.managerID)
        return InboxStore.shared.items.first {
            $0.id == itemID && AppModel.shared.itemManager($0.manager) == owner
        }
    }

    func messageState(_ card: FeedItem, itemID: String) -> MessageState {
        let latest = messageCard(card)
        // Server-settled sent/dismissed cards never depend on `sentMessages` or `InboxStore.items` (P5).
        if latest.sentAt != nil { return .sent }
        if latest.dismissedAt != nil { return .dismissed }
        if sentMessages.contains(card.id) { return .sent }
        return Self.messageState(latest, inbox: cardItem(itemID, conversation: card.conversation),
                                 sentHere: false, refused: filedMessages.contains(card.id), gone: goneMessages.contains(card.id))
    }

    /// A dismissal belongs to this card even while its Inbox reference is still open; a future card is independent. So
    /// does `gone`, the hub's word that this draft is over; `refused` is about the item, which the live list knows better.
    nonisolated static func messageState(_ card: FeedItem, inbox item: InboxItem?, sentHere: Bool, refused: Bool,
                                         gone: Bool = false) -> MessageState {
        if sentHere || card.sentAt != nil { return .sent }
        if card.dismissedAt != nil { return .dismissed }
        if gone { return .filed }
        if let item { return item.isDone ? .filed : .open }
        return card.filedAt != nil || refused ? .filed : .open
    }

    /// Undo on a quick result: the reminder or event comes off the phone.
    func undo(_ result: QuickResult) async {
        do {
            switch result.kind {
            case .reminder: _ = try RemindersTool.remove(id: result.itemID)
            case .event: _ = try CalendarTool.remove(id: result.itemID)
            }
            undone.insert(result.callID)
            Haptics.success()
        } catch {
            AppModel.shared.toast = Toast(String(localized: "Couldn't undo: \(error.localizedDescription)"), style: .error)
        }
    }

    /// The hub's client for a plan's own routes: they name no conversation, so the plan's conversation's manager is
    /// named (`AppModel.feedManager`), whichever assistant is current.
    private func client(for plan: TaskPlan) -> APIClient? {
        if let owner = planAPIs[plan.id] { return owner }
        let model = AppModel.shared
        return model.api?.manager(model.feedManager(of: plan.conversation, group: model.hub?.group ?? ""))
    }

    private func acceptsPlan(_ plan: TaskPlan, api: APIClient, ticket: UInt, window: UUID?) -> Bool {
        let owner = planAPIs[plan.id] ?? feedAPIs[plan.conversation]
        return generation == ticket && feedWindows[plan.conversation] == window && (owner == nil || api.sameSettingsScope(as: owner))
    }

    func start(_ plan: TaskPlan, edits: [PlanTask]? = nil, remember: Bool = false, scheduleGrant: Bool = false,
               api injected: APIClient? = nil) async {
        guard let api = injected ?? client(for: plan), !busyPlans.contains(plan.id) else { return }
        let ticket = generation, window = feedWindows[plan.conversation]
        planOverlaps[plan.id] = nil
        busyPlans.insert(plan.id)
        defer { if generation == ticket { busyPlans.remove(plan.id) } }
        do {
            let started = try await api.startPlan(plan.id, edits: edits, remember: remember, scheduleGrant: scheduleGrant)
            guard acceptsPlan(plan, api: api, ticket: ticket, window: window), started.id == plan.id, started.conversation == plan.conversation else { return }
            received(started)
            reloadTodos(api: injected)
            Haptics.success()
        } catch let apiError as APIError where apiError.code == "plan_overlap" {
            guard acceptsPlan(plan, api: api, ticket: ticket, window: window) else { return }
            let notice = PlanOverlapNotice(error: apiError) ?? PlanOverlapNotice(message: apiError.message)
            planOverlaps[plan.id] = notice
            self.error = notice.message
            let action = notice.hasTarget ? Toast.Action(title: String(localized: "Open Task")) { [weak self] in
                self?.openPlanOverlap(notice)
            } : nil
            showToast(Toast(notice.message, style: .error, action: action))
        } catch {
            guard acceptsPlan(plan, api: api, ticket: ticket, window: window) else { return }
            self.error = error.localizedDescription
            showToast(Toast(String(localized: "Didn't start: \(error.localizedDescription) [Tasks Store 38bbb7]"), style: .error))
        }
    }

    /// Opens the existing to-do referenced by a `plan_overlap` refusal, preferring native navigation by `todo_id` (or
    /// a parsed `/todos/<id>` URL) before falling back to opening a safe `http(s)` URL.
    func openPlanOverlap(_ notice: PlanOverlapNotice) {
        if let id = notice.todoID {
            if let openTodoHandler {
                openTodoHandler(id)
            } else {
                openExistingTodo(id)
            }
            return
        }
        if let url = notice.todoURL {
            if let openURLHandler {
                openURLHandler(url)
            } else if let opened = AppModel.shared.openOwnLink(url) {
                if case .sheet(let page) = opened { AppModel.shared.linkSheet = page }
            } else {
                #if os(iOS) || os(visionOS)
                UIApplication.shared.open(url)
                #endif
            }
        }
    }

    /// Opens the covering to-do referenced by a superseded failed start or covered plan task, reusing the same
    /// native-first routing as `openPlanOverlap` (#21809).
    func openCoveringTodo(id: String?, url: URL? = nil) {
        openPlanOverlap(PlanOverlapNotice(message: "", todoID: id, todoURL: url))
    }

    private func openExistingTodo(_ id: String) {
        if todos[id] == nil { reloadTodos() }
        let model = AppModel.shared
        if model.selectedTabNow == .assistant, let todo = todos[id],
           leadSession(todo) != nil || startFailure(todo) != nil {
            detailTask = id
        } else {
            model.linkSheet = .todo(id)
        }
    }

    /// Remove on a task that does not run: the todo goes (its agents and their chats stay on the Agents page), and with
    /// it the task's card, pill and line.
    func remove(_ todo: TodoItem) async {
        guard let api = AppModel.shared.api else { return }
        let ticket = generation
        do {
            try await todoStore.delete(id: todo.id, api: api)
            guard generation == ticket else { return }
            for (conversation, id) in routes where id == todo.id { routes[conversation] = nil }
            if detailTask == todo.id { detailTask = nil }
            Haptics.success()
        } catch {
            guard generation == ticket else { return }
            showToast(Toast(String(localized: "Couldn't remove: \(error.localizedDescription) [Tasks Store ab04c7]"), style: .error))
        }
    }

    func dismiss(_ plan: TaskPlan) async {
        guard let api = client(for: plan), !busyPlans.contains(plan.id) else { return }
        let ticket = generation, window = feedWindows[plan.conversation]
        busyPlans.insert(plan.id)
        defer { if generation == ticket { busyPlans.remove(plan.id) } }
        do {
            let dismissed = try await api.dismissPlan(plan.id)
            guard acceptsPlan(plan, api: api, ticket: ticket, window: window), dismissed.id == plan.id, dismissed.conversation == plan.conversation else { return }
            received(dismissed)
        } catch {
            guard acceptsPlan(plan, api: api, ticket: ticket, window: window) else { return }
            showToast(Toast(error.localizedDescription, style: .error))
        }
    }

    /// Sends text straight to the task the conversation is routed to; false when there was none (send it as usual).
    func sendRouted(_ conversation: String, text: String) -> Bool {
        guard let todoID = routes[conversation], let api = feedAPI(for: conversation) else { return false }
        routes[conversation] = nil
        let ticket = generation, window = feedWindows[conversation]
        Task {
            guard generation == ticket, feedWindows[conversation] == window else { return }
            do {
                let item = try await api.route(conversation: conversation, todoID: todoID, text: text)
                guard item.conversation == conversation, acceptsWrite(item, api, ticket, window) else { return }
                received(item, group: api.group)
            } catch {
                guard generation == ticket, feedWindows[conversation] == window else { return }
                AppModel.shared.toast = Toast(String(localized: "Couldn't deliver: \(error.localizedDescription)"), style: .error)
            }
        }
        return true
    }
}

/// How a conversation's feed is read (#4642): the hub answers at most `pageSize` items after `since`, oldest first
/// (tasks.go `feedPage`), so a feed longer than that comes in pages, each after the newest of the one before, as the
/// web's `loadFeed` (#2171 / #2272) and the watch's cards read it. Without this a cold start showed only the oldest
/// 500, and the first push after it moved `since` past the rest for good.
nonisolated enum FeedPaging {
    static let pageSize = 500
    /// A bound on one load: a hub that kept answering full pages does not keep it going forever.
    static let maxPages = 40

    /// Where the next page starts after `page`, the answer to a request after `since`; nil when this was the last:
    /// a page that is not full, or one whose newest item is no later than `since` (it would come back the same).
    static func next(after page: [FeedItem], since: Date?) -> Date? {
        guard page.count >= pageSize, let newest = page.map(\.at).max() else { return nil }
        if let since, newest <= since { return nil }
        return newest
    }
}

/// A task's detail page (or an Agent's no task stands for) pushed by value (`TasksStore.takeDetail`, #13156).
nonisolated struct TaskDetailRoute: Hashable, Sendable {
    var todo: String?
    var agent: SessionKey?
    /// A dispatch's resolved Agent, shown first on the task's page.
    var taskAgent: SessionKey?
}

nonisolated struct PlanCoverageKey: Hashable, Sendable {
    var conversation: String
    var todoID: String
}

@Observable final class TaskPlanCell {
    var value: TaskPlan?
    init(_ value: TaskPlan?) { self.value = value }
}

@Observable final class ConversationPlansCell {
    var value: [String: TaskPlan]
    init(_ value: [String: TaskPlan]) { self.value = value }
}

@Observable final class PlanTaskCell {
    var value: PlanTask?
    init(_ value: PlanTask?) { self.value = value }
}

@Observable final class TaskPlanCoverageCell {
    var value: Bool
    init(_ value: Bool) { self.value = value }
}

@Observable final class ConversationTrayCell {
    var value: ConversationTray?
    init(_ value: ConversationTray?) { self.value = value }
}

@Observable final class FeedBufferCell {
    var value: FeedBuffer?
    init(_ value: FeedBuffer?) { self.value = value }
}
