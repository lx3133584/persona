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
    private(set) var plans: [String: TaskPlan] = [:]
    /// Conversation id → its feed, oldest first.
    private var buffers: [String: FeedBuffer] = [:]
    var feeds: [String: [FeedItem]] { buffers.mapValues(\.rows) }
    /// Conversation id → its server-authoritative tray projection (`assistant_tray` and `FeedResponse.tray`).
    private(set) var trays: [String: ConversationTray] = [:]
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
    /// Decision rounds put off with Later, for this session only (`decisionKey`), and the ones Don't handle took out of
    /// Needs You, with their receipts, until the hub's list says so itself.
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
    }
    @ObservationIgnored private var reads: [UUID: ReadFence] = [:]
    private var planAPIs: [String: APIClient] = [:]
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
    @ObservationIgnored private var feedAPIs: [String: APIClient] = [:]
    @ObservationIgnored private let showToast: (Toast) -> Void
    @ObservationIgnored private let sessionLookup: (@MainActor (SessionKey) -> Session?)?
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
         openTodo: (@MainActor (String) -> Void)? = nil,
         openURL: (@MainActor (URL) -> Void)? = nil) {
        self.todoStore = todoStore
        self.viewStore = viewStore
        self.showToast = toast
        self.sessionLookup = sessionLookup
        self.openTodoHandler = openTodo
        self.openURLHandler = openURL
    }

    /// Entering or leaving Demo Mode, or another hub: nothing of the other side may show.
    func forget() {
        generation &+= 1
        for task in loading.values { task.cancel() }
        loading = [:]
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
        feedAPIs = [:]
        feedCursors = [:]
        earlierFeeds = [:]
        earlierCursors = [:]
        awaitingFeedFloor = []
        feedFloors = [:]
        feedWindows = [:]
        feedRecoveryPending = []
        reads = [:]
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
    }

    private func cancelFeed(_ conversation: String) {
        priorDepth[conversation] = nil
        loading.removeValue(forKey: conversation)?.cancel()
        historyLoads.removeValue(forKey: conversation)?.cancel()
        earlierLoads.removeValue(forKey: conversation)?.cancel()
        todayLoads.removeValue(forKey: conversation)?.cancel()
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
    func load(_ conversation: String, refreshTodos: Bool = true, api injected: APIClient? = nil) -> Task<Void, Never>? {
        guard let api = (injected ?? feedAPIs[conversation] ?? AppModel.shared.api)?.currentAssistantSettings() else { return nil }
        if let previous = feedAPIs[conversation], !api.sameSettingsScope(as: previous) { return nil }
        feedAPIs[conversation] = api
        if let task = loading[conversation] { return task }
        if refreshTodos { reloadTodos(api: injected) }
        let first = needsFullRead.contains(conversation) || tailSizes[conversation] != nil ? nil : buffers[conversation]?.rows.last?.at
        let window = feedWindows[conversation]
        let ticket = generation
        let task = Task {
            defer {
                if generation == ticket, feedWindows[conversation] == window {
                    loading[conversation] = nil
                    if again.remove(conversation) != nil { load(conversation, refreshTodos: false, api: api) }
                }
            }
            guard current(conversation, api, ticket, window) else { return }
            if let size = tailSizes[conversation] {
                do {
                    if try await readTail(conversation, api: api, size: size, ticket: ticket, window: window) { return }
                } catch {
                    if current(conversation, api, ticket, window) {
                        feedRecoveryPending.insert(conversation)
                        incompleteFeed()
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
                receiveSnapshot(res, conversation: conversation, group: api.group)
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

    func plans(for conversation: String) -> [String: TaskPlan] {
        guard let scope = feedAPIs[conversation] else { return plans.filter { $0.value.conversation == conversation } }
        return plans.filter { id, plan in
            guard let owner = planAPIs[id] ?? feedAPIs[plan.conversation] else { return plan.conversation == conversation }
            return scope.sameSettingsScope(as: owner)
        }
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
                        receiveSnapshot(page, conversation: conversation, group: api.group)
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
            if cursor == nil { receiveSnapshot(res, conversation: conversation, group: api.group) }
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

    func received(tray: ConversationTray, conversation: String) {
        guard !conversation.isEmpty, Self.newerTray(tray, than: trays[conversation]) else { return }
        if trays[conversation] != tray { trays[conversation] = tray }
    }

    private func receiveSnapshot(_ res: APIClient.FeedResponse, conversation: String, group: String) {
        viewStore.receive(res.views ?? [:], conversation: conversation, group: group)
        viewStore.receiveActions(res.viewActions ?? [:], conversation: conversation, group: group)
        viewStore.receiveBlocks(res.viewBlocks ?? [], conversation: conversation, group: group)
        if let tray = res.tray { received(tray: tray, conversation: conversation) }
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
        }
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

    func feed(_ conversation: String, includeBeforeClear: Bool = false) -> [FeedItem] {
        let current = buffers[conversation]?.rows ?? []
        guard includeBeforeClear else { return current }
        return (earlierFeeds[conversation]?.rows ?? []) + current
    }

    /// The tasks the conversation opened, newest first.
    func tasks(of conversation: String) -> [TodoItem] {
        todos.values.filter { $0.origin == conversation }
            .sorted { ($0.createdAt ?? .distantPast) > ($1.createdAt ?? .distantPast) }
    }

    /// The agents going on that the conversation's action bar and board show besides its tasks (#1113): in the main
    /// conversation the ones no task stands for (opened by hand on the Agents page); in the others none.
    func agents(of conversation: String) -> [DockAgent] {
        let model = AppModel.shared
        guard let main = model.assistantMain?.sessionID, conversation == main else { return [] }
        let group = model.hub?.group ?? ""
        let tasks = todos.values.filter { !($0.origin ?? "").isEmpty && $0.doneAt == nil }
        let keys = Set(tasks.flatMap { t in
            t.activeAgents.map { SessionKey(group: group, machineID: $0.machineID, sessionID: $0.sessionID) }
        })
        let manual = todos.values.filter { ($0.origin ?? "").isEmpty }.map(\.id)
        return DockAgent.shown(model.goingAgents, conversation: conversation, main: main, group: group,
                               taskAgents: keys, manualTodos: Set(manual))
    }

    /// The task (a todo from an assistant conversation, not done) an agent works for.
    func task(of key: SessionKey) -> TodoItem? {
        guard key.group == (AppModel.shared.hub?.group ?? "") else { return nil }
        return todos.values.first { t in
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

    /// Calm superseded info when a failed start is covered by a related active or finished to-do, or marked superseded
    /// by the hub's view (#21809).
    func supersededInfo(for todo: TodoItem, now: Date = .now) -> TodoSupersededInfo? {
        let view = todoStore.views[todo.id]
        let target: TodoSupersededTarget? = (todo.failedToStart || view?.isSuperseded == true)
            ? TodoTriageLogic.supersededFailedStartTargets(todoStore.todos, now: now, views: todoStore.views)[todo.id]
            : nil
        return TodoTriageLogic.supersededSummary(
            view: view,
            superseded: target != nil,
            target: target,
            titleOf: { self.todoStore.byID[$0]?.title }
        )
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
        var rolled = todoStore.views[todo.id]?.activeStepTaskState
        if rolled == .working { return .working }
        for child in todos.values {
            guard child.partOf == todo.id, child.id != todo.id,
                  !child.isDone, !child.isCancelled, !child.id.hasPrefix("todo_od_") else { continue }
            var childState = TaskState(todo: child, sessions: sessions(child))
            if childState == .notStarted, let viewState = todoStore.views[child.id]?.activeStepTaskState {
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
    func planTask(_ todo: TodoItem) -> PlanTask? { TaskStartRemedy.planTask(of: todo, in: plans) }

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

    /// What a waiting task waits for (#3274): the first of its agents that waits to be woken, in its own words.
    func waitLine(_ todo: TodoItem) -> String? { sessions(todo).lazy.compactMap(\.waitLine).first }

    /// The task's agent to open first: the one that waits for the user, then the one working, then the latest.
    func leadSession(_ todo: TodoItem) -> Session? {
        sessions(todo).min { a, b in
            a.state.priority != b.state.priority ? a.state.priority < b.state.priority : (a.updatedAt ?? .distantPast) > (b.updatedAt ?? .distantPast)
        }
    }

    /// What the task's agents are asking the user, oldest first.
    func interactions(_ todo: TodoItem) -> [Interaction] {
        let keys = Set(sessions(todo).map(\.key))
        return AppModel.shared.aggregatePendingInteractions.filter { keys.contains($0.sessionKey) }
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

    /// Send and dismiss admit only one operation per displayed card, before their first suspension.
    func sendMessage(_ card: FeedItem, itemID: String, text: String, selectedSender: String? = nil, api injected: APIClient? = nil) async {
        guard messageState(card, itemID: itemID) == .open, !busyMessages.contains(card.id),
              let api = injected ?? feedAPIs[card.conversation] else { return }
        let ticket = beginMessage(card.id), window = feedWindows[card.conversation]
        defer { endMessage(card.id, generation: ticket) }
        // Keep the Inbox's optimistic filing, saved failed reply and item-wide Send lock on the existing path.
        if injected == nil, let item = cardItem(itemID, conversation: card.conversation) {
            let sent = await InboxStore.shared.send(item, text: text, card: card.id, selectedSender: selectedSender, api: api)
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
        } catch let e as APIError where e.code == "inbox_item_done" {
            guard acceptsWrite(card, api, ticket, window) else { return }
            filedMessages.insert(card.id)
            InboxStore.shared.reload()
        } catch {
            guard acceptsWrite(card, api, ticket, window) else { return }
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
            showToast(Toast(String(localized: "Draft dismissed. Nothing was sent."), style: .success,
                            action: Toast.Action(title: String(localized: "Undo")) { [weak self] in
                                Task {
                                    guard self?.acceptsWrite(card, api, ticket, window) == true else { return }
                                    await self?.undoDismissMessage(card, receipt: result.dismissalID, api: api, expectedGeneration: ticket)
                                }
                            }, duration: Theme.Motion.draftUndo))
            return true
        } catch {
            guard acceptsWrite(card, api, ticket, window) else { return false }
            showToast(Toast(String(localized: "Couldn't dismiss draft: \(error.localizedDescription)"), style: .error))
            if let e = error as? APIError, e.status == 409 { load(card.conversation, refreshTodos: false, api: api) }
            return false
        }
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

    /// Later puts the round off until the app starts again; nothing is written. Always possible: a to-do with no round
    /// to name is put off by an empty one, as the web keys it.
    func laterDecision(_ todo: TodoItem) {
        laterDecisions.insert(Self.laterKey(todo))
        Haptics.tap()
    }

    /// `decisionKey`, or the web's key for a to-do with no round (`decisionLaterKey`, an empty round).
    nonisolated static func laterKey(_ todo: TodoItem) -> String {
        decisionKey(todo) ?? "decision:\(todo.manager ?? ""):\(todo.id):"
    }

    /// Whether Needs You leaves this decision out: put off, or dismissed (here, or elsewhere: the hub's `dismissal_id`).
    func decisionHidden(_ todo: TodoItem) -> Bool {
        let key = Self.laterKey(todo)
        return laterDecisions.contains(key) || dismissedDecisions[key] != nil || todo.decisionDismissed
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
        buffers[card.conversation]?.item(card.id) ?? card
    }

    private func cardItem(_ itemID: String, conversation: String) -> InboxItem? {
        let owner = AppModel.shared.itemManager(feedAPIs[conversation]?.managerID)
        return InboxStore.shared.items.first {
            $0.id == itemID && AppModel.shared.itemManager($0.manager) == owner
        }
    }

    func messageState(_ card: FeedItem, itemID: String) -> MessageState {
        Self.messageState(messageCard(card), inbox: cardItem(itemID, conversation: card.conversation),
                          sentHere: sentMessages.contains(card.id), refused: filedMessages.contains(card.id))
    }

    /// A dismissal belongs to this card even while its Inbox reference is still open; a future card is independent.
    nonisolated static func messageState(_ card: FeedItem, inbox item: InboxItem?, sentHere: Bool, refused: Bool) -> MessageState {
        if sentHere || card.sentAt != nil { return .sent }
        if card.dismissedAt != nil { return .dismissed }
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
