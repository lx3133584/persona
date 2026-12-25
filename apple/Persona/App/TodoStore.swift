import Foundation
import Observation
import PersonaWire
import UIKit

/// Hub-wide todo list management (docs/assistant/todos.md, issue #401):
/// The hub's todos, cached locally in StateCache, refreshed on {"type":"todos"} WS event and (re)connect.
/// Supports 404 gracefully (older hubs without todos support: hides entrance, no error).
@MainActor @Observable
final class TodoStore {
    static let shared = TodoStore(managers: .live, pushes: .live, followsScene: true)
    /// The app's own store once made, told when the tab in front changes (`frontChanged`) without being made for it.
    private static weak var sceneStore: TodoStore?
    /// The app's model once it is made, for whose the to-dos are (`Managers.live`). Never `AppModel.shared` there: making
    /// the model makes this store (its badges read `quiet`), and asking for the model again before it is made traps.
    private static weak var launchModel: AppModel?

    /// `AppModel.shared` is made and has restored its roster: the rows kept on disk, indexed before that as one manager's,
    /// are each manager's own before any page reads them.
    static func bindAfterLaunch(to model: AppModel) {
        launchModel = model
        sceneStore?.indexAfterLaunch()
    }

    private(set) var todos: [TodoItem] = [] {
        didSet {
            rebuildIndex(todos)
            byID = todoIndex.byID
            let q = QuietTasks(todos)
            if q != quiet { quiet = q } // read by the badges and the Mac's menu bar: told only when it changes
            let f = Self.taskFollowers(todos)
            if f != taskFollowers { taskFollowers = f } // read by Move To…: told only when it changes (P5)
        }
    }
    /// The Agents that follow their task (#11391, rule 1 of the placement): the active Agents of the open to-dos a
    /// conversation supervises (a direction's leader or the main conversation), as "machine/session". Move To… is not
    /// offered for them or the sub-agent sessions under them; the hub's 409 `direction_supervised_task` covers a lag.
    private(set) var taskFollowers: Set<String> = []
    private(set) var byID: [String: TodoItem] = [:]
    /// The quiet tasks and their agents (#1731), which stay off the island, notifications and badges.
    private(set) var quiet = QuietTasks()
    private(set) var loading = false
    /// false when GET /api/v1/todos returned 404 (old hub without todos)
    private(set) var isSupported = true
    private(set) var spacesSupported = false
    private(set) var changingSpaces = false
    var error: String?

    // MARK: The V1 list's data (#10465, docs/apple/ios.md "To-dos (V1, #10465)")

    /// Each row's view by to-do id, as the last read of the list had them; none from an older manager. Kept apart from
    /// `todos`: a change to a view alone (a run's latest line) redraws nothing that reads the facts, and tells the watch
    /// and the widgets nothing (`hubListChanged`).
    private(set) var views: [String: TodoSummary] = [:] {
        didSet {
            viewsSnapshot = views
            syncViewCells()
        }
    }

    // MARK: Fine-grained shared indexes and observable cells (P5)

    @ObservationIgnored private var todoIndex = TodoIndex()
    @ObservationIgnored private var viewsSnapshot: [String: TodoSummary] = [:]
    @ObservationIgnored private var scopedViewsSnapshot: [ScopedTodoKey: TodoSummary] = [:]
    @ObservationIgnored private var supersededTargets: [String: TodoSupersededTarget] = [:]
    @ObservationIgnored private var itemCells: [String: TodoItemCell] = [:]
    @ObservationIgnored private var openOrFailedItemCells: [String: TodoItemCell] = [:]
    @ObservationIgnored private var scopedItemCells: [ScopedTodoKey: TodoItemCell] = [:]
    @ObservationIgnored private var scopedOpenOrFailedItemCells: [ScopedTodoKey: TodoItemCell] = [:]
    @ObservationIgnored private var viewCells: [String: TodoSummaryCell] = [:]
    @ObservationIgnored private var scopedViewCells: [ScopedTodoKey: TodoSummaryCell] = [:]
    @ObservationIgnored private var supersededCells: [String: TodoSupersededCell] = [:]
    @ObservationIgnored private var originCells: [String: TodoItemsCell] = [:]
    @ObservationIgnored private var conversationCells: [String: TodoItemsCell] = [:]
    @ObservationIgnored private var conversationOpenOrFailedCells: [String: TodoItemsCell] = [:]
    @ObservationIgnored private var childrenCells: [String: TodoItemsCell] = [:]
    @ObservationIgnored private var descendantsCells: [String: TodoItemsCell] = [:]
    @ObservationIgnored private var scopedDescendantsCells: [ScopedTodoKey: TodoItemsCell] = [:]
    @ObservationIgnored private var conversationActiveAgentCells: [String: TodoAgentsRefsCell] = [:]
    @ObservationIgnored private let sortedTodosCell = TodoItemsCell([])
    @ObservationIgnored private let openOrFailedAllCell = TodoItemsCell([])
    @ObservationIgnored private let activeOriginAgentsCell = TodoIDSetCell([])
    @ObservationIgnored private let manualTodoIDsCell = TodoIDSetCell([])
    /// The list's counts as the hub sent them; nil from a hub without them. Pages read `countsSource`.
    private(set) var counts: TodoCounts?
    /// The board's due buckets as the last read had them (#19376, the list's By Due Date): nil from a hub that sends
    /// none, and until the first read. Not kept across launches: the buckets move at midnight.
    private(set) var due: TodoBoardDue?
    /// The places (`GET /api/v1/todos/places`), read with the list while V1 is on and the hub lists `todo_places`.
    private(set) var places: TodoPlaces?
    /// When the hub last answered a read of the list (kept with the views): the list says it while the hub is out of reach.
    private(set) var readAt: Date?
    /// How many reads of the list have begun: a write the hub answered is let go once a read begun after it has landed
    /// (`TodoOutbox`).
    @ObservationIgnored private(set) var readsBegun = 0
    /// The `readAt` the views' cache entry was last written with.
    @ObservationIgnored private var readAtKept: Date?
    /// Whether the views are known: kept from the last run, or a read of the list ended (answered or failed). Until
    /// then the V1 list draws nothing rather than filing its rows by the app's rules first and by the views a moment
    /// later.
    private(set) var viewsRead = false
    /// Every To-dos number the pages show (docs/apple/ios.md "Filing and counts"), counted while V1 is on.
    let countsSource: TodoCountsSource

    @ObservationIgnored private let reads = CoalescedRefresh()
    /// How a push is answered (`pushed`): the app's store waits between them, asks the revision first, and waits for the
    /// pages while they are not in front; a test's own store reads at once unless it says otherwise.
    @ObservationIgnored private let pushes: Pushes
    /// A push came after the pushed reads' loop last looked: it reads once more.
    @ObservationIgnored private var pushDirty = false
    @ObservationIgnored private var pushAPI: APIClient?
    @ObservationIgnored private var pushLoop: (id: Int, task: Task<Void, Never>)?
    @ObservationIgnored private var pushLoops = 0
    /// The wait for the pages while they are not in front: cancelled when one comes back.
    @ObservationIgnored private var hiddenWait: Task<Void, Never>?
    /// The hub-wide to-do revision the rows held are current at (#13804): from the list's own header, or a revision
    /// read made before the list read that landed. nil: not known, and the next push reads the list.
    @ObservationIgnored private(set) var revision: String?
    /// The to-do write high-water mark of the last list answer; 0 from an older hub.
    private(set) var syncedWriteSeq: UInt64 = 0
    /// Unknown ids for which an explicit full refetch completed: the legacy-hub grace path may call them gone.
    private(set) var legacyRefetchDone: Set<String> = []
    /// Changes on every confirmation, including a second read whose set membership did not change.
    private(set) var legacyRefetchVersion = 0
    /// Per-ID state of single-todo detail recovery (`GET /api/v1/todos/{id}`).
    nonisolated enum TodoLookupState: Equatable, Sendable {
        case idle
        case loading
        case failed
        case gone
    }

    /// Composite `(canonicalManager, id)` identity so same-ID tasks from different managers never collide in
    /// missing-row checks, detail recovery, mutation fences, or fine-grained tray cells.
    nonisolated struct ScopedTodoKey: Hashable, Sendable {
        let manager: String
        let id: String
    }

    private struct LookupScope: Hashable {
        let config: ServerConfig
        let group: String
        let manager: String
    }

    private struct LookupKey: Hashable {
        let scope: LookupScope
        let id: String

        var scopedKey: ScopedTodoKey { ScopedTodoKey(manager: scope.manager, id: id) }
    }

    private struct LookupRequest {
        let key: LookupKey
        let api: APIClient
        let generation: Int
        let readsBegunAtStart: Int
        let itemMutationSeq: Int
        let staleRetries: Int

        var scopedKey: ScopedTodoKey { key.scopedKey }
    }

    @ObservationIgnored private var missingFirstSeen: [String: Date] = [:]
    @ObservationIgnored private var missingEnsures: [String: Task<Void, Never>] = [:]
    @ObservationIgnored private var lookupStateSnapshot: [ScopedTodoKey: TodoLookupState] = [:]
    @ObservationIgnored private var lookupStateCells: [ScopedTodoKey: TodoLookupStateCell] = [:]
    @ObservationIgnored private let hasLoadedOnceCell = TodoBoolCell(false)
    @ObservationIgnored private var lookupQueue: [LookupRequest] = []
    @ObservationIgnored private var lookupQueuedKeys: Set<LookupKey> = []
    @ObservationIgnored private var lookupInFlight: [LookupKey: Task<Void, Never>] = [:]
    @ObservationIgnored private var lookupFailures: [LookupKey: (attempts: Int, retryAfter: Date)] = [:]
    @ObservationIgnored private var lookupGone: Set<LookupKey> = []
    @ObservationIgnored private var lookupRouteRefusedUntil: [LookupScope: Date] = [:]
    @ObservationIgnored private var lookupProbingScopes: Set<LookupScope> = []
    @ObservationIgnored private var lookupFallbackTasks: [LookupScope: Task<Void, Never>] = [:]
    @ObservationIgnored private var lookupFallbackPendingIDs: [LookupScope: Set<String>] = [:]
    /// Per-(manager, id) mutation sequence updated on every local write/delete so delayed single-todo reads cannot overwrite or resurrect.
    @ObservationIgnored private var itemMutationSeq: [ScopedTodoKey: Int] = [:]
    /// Rows recovered via single-todo detail GET before an overlapping full-list read completed; preserved across any
    /// list read whose `readNumber <= listReadAtStart` without discarding the in-flight list read or its unrelated rows.
    @ObservationIgnored private var detailRecovered: [ScopedTodoKey: (item: TodoItem, view: TodoSummary?, listReadAtStart: Int)] = [:]
    /// Highest full-list read number (`readsBegun`) whose non-304 list was applied, fencing delayed single-todo reads.
    @ObservationIgnored private var lastAppliedFullListRead = 0
    /// The revision a pushed read was told before it read the list, and how many reads had begun then: a read begun
    /// after that is at least as new, when its answer names none of its own.
    @ObservationIgnored private var revisionAsked: (tag: String, readsBefore: Int)?
    @ObservationIgnored private var mutationRevision = 0
    @ObservationIgnored private var activeReadRevision: Int?
    @ObservationIgnored private var generation = 0
    @ObservationIgnored private var lastPushed: [ScopedTodoKey: TodoItem]
    @ObservationIgnored private let cacheWriter: (@MainActor ([TodoItem]) -> Void)?
    @ObservationIgnored private let hubListChanged: @MainActor () -> Void
    @ObservationIgnored private let managers: Managers
    /// Match the snapshot and Inbox cache cadence. The list still updates as soon as the hub answers.
    @ObservationIgnored private let saver = Throttle(gap: .seconds(60))
    @ObservationIgnored private let v1: V1
    /// The views' cache entry is rewritten as a run's line moves: at most once per `Timing.saveGap`, and at once when the
    /// scene leaves the front.
    @ObservationIgnored private let viewSaver: Throttle
    /// The moments the rows' views change by time alone (their `next_change_at`), soonest first, parsed once per
    /// change of the views while V1 is on (P4).
    @ObservationIgnored private var changes: [Date] = []
    @ObservationIgnored private var changeTimer: Task<Void, Never>?
    @ObservationIgnored private var timedFor: Date?
    /// The last moment the timer gave up on: its reads still said it (the hub's clock behind this one), so a push files it.
    @ObservationIgnored private var firedFor = Date.distantPast
    /// The moment the timer last read for, and how many times: a read that still says it is tried again later.
    @ObservationIgnored private var timerReads: (moment: Date, count: Int)?
    @ObservationIgnored private var lastTimerRead = Date.distantPast
    /// Ends the first V1 launch's wait for the views (`viewsRead`) when the first read is slow.
    @ObservationIgnored private var holdTimer: Task<Void, Never>?
    /// The hub listed `todo_places` in this run: its places are read on when a later hello leaves it out (a manager
    /// reconnecting, as `TodosV1` keeps the view), so the place the owner picked never widens under them; only a 404 or
    /// 405, or another hub, takes them away (plan S2-1).
    @ObservationIgnored private var placesListed = false
    /// The client the places route answered "not there" (404, 405): asked again only once the hello lists `todo_places`
    /// anew, or for another hub or assistant, not on every read of the list (a 304 included).
    @ObservationIgnored private var placesRefused: APIClient?
    /// Whether the last hello read listed `todo_places`: one that lists it again asks the route again.
    @ObservationIgnored private var placesFeature = false
    /// Counts again each `Timing.rulesTick` while a row is filed by the app's own rules, which read the clock.
    @ObservationIgnored private var rulesClock: Task<Void, Never>?
    /// The scene is in front: the timer runs only then (P9).
    @ObservationIgnored private var active = true
    @ObservationIgnored private var sceneObservers: [NSObjectProtocol] = []
    private static let stateName = "todo-items"
    static let viewStateName = "todo-view"

    /// What the V1 list needs besides the rows (#10465): whether V1 is on, the hub's to-do features, the sessions to
    /// file a row without a view, the views' own cache entry (written only while V1 is on), the client the
    /// `next_change_at` timer reads through (nil: the app's hub, as every automatic read), and how long things wait.
    struct V1 {
        var isOn: @MainActor () -> Bool
        var features: @MainActor () -> TodoFeatures
        /// The sessions of the given rows' Agents, each read through its own cell (`AppModel.session(_:)`), so the
        /// counts watch only theirs.
        var lookup: @MainActor ([TodoItem]) -> TodosLogic.SessionLookup?
        var loadCache: @MainActor () -> TodoViewCache?
        /// nil: take the entry away.
        var saveCache: (@MainActor (TodoViewCache?) -> Void)?
        /// The client the store's own reads go through (the timer's, V1 coming on); nil: the app's hub.
        var api: @MainActor () -> APIClient? = { nil }
        /// The time the rows are filed at: the app's own rules read it (tests move it).
        var now: @MainActor () -> Date = { Date() }
        /// The list's writes still on this device (`TodoOutbox.pending`): the rows and the numbers show them at once.
        var pending: @MainActor () -> [String: TodoCountsSource.Pending] = { [:] }
        /// The answers still on this device (`TodoOutbox.answering`): their asks count as answered at once.
        var answering: @MainActor () -> [String: Set<String>] = { [:] }
        /// The hub answered read `n` of the list (`readsBegun`), which has landed: the list's writes it shows are let go,
        /// those that could not reach it go again. Only while V1 is on: no write is made without it.
        var answered: @MainActor (_ read: Int) -> Void = { _ in }
        var timing = Timing()

        /// How long the store waits (tests make these short).
        struct Timing {
            /// How long after a row's `next_change_at` it is read again: the hub's clock may be a little behind this one.
            var slack: TimeInterval = 1
            /// A moment the timer's read still showed is read again after each of these, then left to the next push.
            var retries: [TimeInterval] = [5, 30]
            /// The timer never reads sooner than this after its last read, whatever moments the hub sends.
            var floor: TimeInterval = 5
            /// How long the first V1 launch without kept views waits for the first read before the rows are drawn by
            /// the app's own rules.
            var hold: TimeInterval = 1
            /// The views' cache entry: written this long after a quiet spell, then at most once per `saveGap`.
            var saveFirst: Duration = .seconds(2)
            var saveGap: Duration = .seconds(15)
            /// How often rows filed by the app's own rules are counted again, as today's list files them again.
            var rulesTick: TimeInterval = 60
        }

        static var live: V1 {
            .init(isOn: { TodosV1.shared.isOn }, features: { AppModel.shared.todoFeatures },
                  lookup: { rows in
                      let app = AppModel.shared
                      return TodosLogic.makeSessionLookup(TodosLogic.linkedSessions(of: rows, hubGroup: app.hub?.group ?? "",
                                                                                    session: { app.session($0) }))
                  },
                  loadCache: { StateCache.load(TodoStore.viewStateName, as: TodoViewCache.self) },
                  saveCache: { cache in
                      if let cache { StateCache.save(TodoStore.viewStateName, cache) } else { StateCache.remove(TodoStore.viewStateName) }
                  },
                  pending: { TodoOutbox.shared.pending },
                  answering: { TodoOutbox.shared.answering },
                  answered: { TodoOutbox.shared.hubAnswered(read: $0) })
        }
    }

    /// How the store answers the hub's `todos` pushes and the assistant's task feed (`pushed`). On a busy hub every
    /// report of a running Agent pushes, and the whole list can be megabytes: read on each, the Persona page kept the
    /// radio and a core busy. The other reads (connecting, switching hubs, a write's confirmation, pulling to refresh)
    /// never wait for any of this.
    struct Pushes {
        /// How long after a pushed read ends the next may begin: the pushes meanwhile are one read, made after it.
        var gap: Duration = .zero
        /// While pushes keep coming, each trailing read waits twice as long as the last, up to this (never below `gap`);
        /// a whole wait without a push goes back to `gap`. A busy Agent's reports, each changing the list, would
        /// otherwise read it every `gap` for as long as it runs.
        var maxGap: Duration = .zero
        /// While no page that shows to-dos is in front (`shown`), a push waits for one to come back, at most this long,
        /// so the counts and widgets still catch up. Zero: no wait.
        var hiddenWait: Duration = .zero
        /// Whether the hub's hello lists `todo_revision` (every manager answers `GET /api/v1/todos/revision`).
        var revisionListed: @MainActor () -> Bool = { false }
        /// Whether a page that shows to-dos (the Persona tab: its chat, To-dos and their details) is in front.
        var shown: @MainActor () -> Bool = { true }
        /// Asks whether the revision is still `known`; tests answer it themselves.
        var revision: @MainActor (APIClient, String) async throws -> TodoRevisionAnswer = { try await $0.todoRevision(known: $1) }
        /// Waits; tests wait on their own clock. Throws when cancelled.
        var sleep: @MainActor (Duration) async throws -> Void = { try await Task.sleep(for: $0) }

        /// Every push reads the list (a test's own store, unless it says otherwise).
        static var immediate: Pushes { Pushes() }
        /// The app's.
        static var live: Pushes {
            .init(gap: .seconds(2), maxGap: .seconds(10), hiddenWait: .seconds(30),
                  revisionListed: { AppModel.shared.hub?.hello.features.contains(TodoStore.revisionFeature) == true },
                  shown: { AppModel.shared.selectedTabNow == .assistant })
        }
    }
    static let revisionFeature = "todo_revision"

    /// Whose a to-do is on a hub with several managers (docs/assistant/managers.md "Pages"): the list is the hub's merged
    /// one, each to-do stamped with its `manager`; the pages list the current assistant's, a new one is made for it, and
    /// a change to one goes to its own manager.
    struct Managers {
        /// The current assistant's scope; nil with one manager (nothing is filtered or named).
        var scope: @MainActor () -> AssistantScope?
        /// The manager a request about a thing stamped with one names (`AppModel.itemManager`): none for the default's.
        var naming: @MainActor (String?) -> String?
        /// Whether the hub answered its roster in this run (`AppModel.rosterAsked`): before it has, a new to-do names
        /// no manager (`AppModel.namedAssistant`).
        var known: @MainActor () -> Bool = { true }
        /// The app's, asked each time: as with one manager until `AppModel.shared` is made (`bindAfterLaunch`), since the
        /// store is first made while it restores what it saved.
        static var live: Managers {
            .init(scope: { launchModel?.assistantScope }, naming: { launchModel?.itemManager($0) },
                  known: { launchModel?.rosterAsked == true })
        }
        /// As `model` has them (the app's; a test's own model).
        static func of(_ model: AppModel) -> Managers {
            .init(scope: { [weak model] in model?.assistantScope }, naming: { [weak model] in model?.itemManager($0) },
                  known: { [weak model] in model?.rosterAsked == true })
        }
        /// One manager: a store of a test's own, which goes by no app's roster.
        static var one: Managers { .init(scope: { nil }, naming: { _ in nil }) }
    }

    /// Whose a new to-do is: the current assistant's, or the assistant's whose thing (an agent, a project's computer)
    /// it is made for, by that thing's `manager` stamp.
    enum Owner {
        case current
        case of(String?)
    }

    /// The manager a new to-do of `owner` is made for and stamped with; nil with one manager, and before the roster is
    /// read.
    func manager(of owner: Owner) -> String? {
        guard managers.known(), let scope = managers.scope() else { return nil }
        switch owner {
        case .current: return scope.current
        case .of(let stamp): return scope.owner(stamp)
        }
    }

    /// The open to-dos a thing stamped `manager` (an agent, a project's computer) can be linked to: its own
    /// assistant's, whichever is current (docs/assistant/managers.md "Pages"). All of them with one manager.
    func openTodos(of manager: String?) -> [TodoItem] {
        guard let scope = managers.scope() else { return todos.filter { !$0.isDone } }
        let owner = scope.owner(manager)
        return todos.filter { !$0.isDone && scope.owner($0.manager) == owner }
    }

    /// Reads the list unless it is still the one tagged (`APIClient.todos(etag:)`); tests answer it themselves.
    typealias Read = @MainActor (APIClient, String?) async throws -> TodosPage
    /// Reads one to-do by id (`GET /api/v1/todos/{id}`); tests may inject a fake responder.
    typealias ReadOne = @MainActor (APIClient, String) async throws -> ViewedTodo
    private let read: Read
    @ObservationIgnored private let readOne: ReadOne
    @ObservationIgnored private let lookupRetryCooldown: TimeInterval
    @ObservationIgnored private let lookupRouteRefusedTTL: TimeInterval
    @ObservationIgnored private let maxConcurrentLookups: Int
    /// The last list read, its views and counts, and its tag: when the hub says it did not change (304), they are
    /// applied again, as a full read of them would have been, without reading them (#9590).
    private var lastRead: (etag: String, page: TodosPage)?

    /// `followsScene`: the app's own store, whose `next_change_at` timer stops while the scene is not in front.
    init(cachedTodos: [TodoItem]? = nil,
         cacheWriter: (@MainActor ([TodoItem]) -> Void)? = { StateCache.saveIfChanged(TodoStore.stateName, $0) },
         hubListChanged: @escaping @MainActor () -> Void = {
        AppModel.shared.summariesChanged() // its questions name their tasks
    }, managers: Managers = .one, read: @escaping Read = { try await $0.todos(etag: $1) },
         readOne: @escaping ReadOne = { try await $0.todo(id: $1) },
         lookupRetryCooldown: TimeInterval = 15,
         lookupRouteRefusedTTL: TimeInterval = 300,
         maxConcurrentLookups: Int = 4,
         v1: V1 = .live,
         pushes: Pushes = .immediate, followsScene: Bool = false) {
        self.read = read
        self.readOne = readOne
        self.lookupRetryCooldown = lookupRetryCooldown
        self.lookupRouteRefusedTTL = lookupRouteRefusedTTL
        self.maxConcurrentLookups = max(1, maxConcurrentLookups)
        self.pushes = pushes
        self.managers = managers
        self.v1 = v1
        viewSaver = Throttle(first: v1.timing.saveFirst, gap: v1.timing.saveGap)
        countsSource = TodoCountsSource(scope: managers.scope, lookup: v1.lookup, now: v1.now, pending: v1.pending,
                                        answering: v1.answering)
        let initial = cachedTodos ?? StateCache.load(Self.stateName, as: [TodoItem].self) ?? []
        let initialIndex = TodoIndex(initial, scope: managers.scope())
        todos = initial
        todoIndex = initialIndex
        byID = initialIndex.byID
        sortedTodosCell.value = initialIndex.sortedNewestFirst
        openOrFailedAllCell.value = initialIndex.openOrFailedAll
        activeOriginAgentsCell.value = initialIndex.activeOriginAgentKeys
        manualTodoIDsCell.value = initialIndex.manualTodoIDs
        quiet = QuietTasks(initial)
        taskFollowers = Self.taskFollowers(initial) // as `todos`' didSet would, which a stored initial value skips
        lastPushed = initialIndex.byScopedKey
        self.cacheWriter = cacheWriter
        self.hubListChanged = hubListChanged
        // The views kept with the rows they were read with. When none of them is for these rows (another hub's, or the
        // rows were forgotten and the views not yet), nothing of the entry is used.
        if v1.isOn(), let kept = v1.loadCache() {
            let mine = kept.views.filter { initialIndex.byID[$0.key] != nil }
            if !mine.isEmpty || (kept.views.isEmpty && initial.isEmpty) {
                views = mine
                viewsSnapshot = mine
                counts = kept.counts
                places = kept.places
                readAt = kept.readAt
                readAtKept = kept.readAt
                changes = Self.changeMoments(views)
                viewsRead = true
                // The numbers the last run showed, until this one counts (the current assistant is the app model's).
                countsSource.seed(kept.shownCounts, places: kept.shownPlaces)
            }
        }
        recomputeSupersededTargets()
        if followsScene {
            Self.sceneStore = self
            active = UIApplication.shared.applicationState == .active
            let center = NotificationCenter.default
            sceneObservers.append(center.addObserver(forName: UIApplication.didBecomeActiveNotification, object: nil, queue: .main) {
                @Sendable [weak self] _ in MainActor.assumeIsolated { self?.sceneActive(true) }
            })
            sceneObservers.append(center.addObserver(forName: UIApplication.willResignActiveNotification, object: nil, queue: .main) {
                @Sendable [weak self] _ in MainActor.assumeIsolated { self?.sceneActive(false) }
            })
        }
        boundHold()
        // Switching assistants counts again inside the source: the clock follows whatever moved `byRules`.
        countsSource.byRulesChanged = { [weak self] in self?.armRulesClock() }
        // Counted once the app is made: the current assistant is the app model's, which may be making this store now.
        Task { @MainActor [weak self] in self?.recount() }
    }

    /// The rows indexed again by the roster known since launch. A list the hub answers unchanged would not do it (`apply`).
    func indexAfterLaunch() {
        guard managers.scope() != nil else { return }
        rebuildIndex(todos)
        byID = todoIndex.byID
        lastPushed = todoIndex.byScopedKey // the same rows under their managers' keys: no news (`hubListChanged`)
    }

    private func rebuildIndex(_ list: [TodoItem]) {
        let scope = managers.scope()
        let next = TodoIndex(list, scope: scope)
        todoIndex = next
        recomputeSupersededTargets()
        for (id, cell) in itemCells {
            let item = next.byID[id]
            if cell.value != item { cell.value = item }
        }
        for (id, cell) in openOrFailedItemCells {
            let item = next.byID[id].flatMap { ($0.doneAt == nil || $0.failedToStart) ? $0 : nil }
            if cell.value != item { cell.value = item }
        }
        for (key, cell) in scopedItemCells {
            let item = next.item(key.id, manager: key.manager, scope: scope)
            if cell.value != item { cell.value = item }
        }
        for (key, cell) in scopedOpenOrFailedItemCells {
            let item = next.item(key.id, manager: key.manager, scope: scope)
                .flatMap { ($0.doneAt == nil || $0.failedToStart) ? $0 : nil }
            if cell.value != item { cell.value = item }
        }
        for (conversation, cell) in originCells {
            let items = next.byOrigin[conversation] ?? []
            if cell.value != items { cell.value = items }
        }
        for (conversation, cell) in conversationCells {
            let items = next.byConversation[conversation] ?? []
            if cell.value != items { cell.value = items }
        }
        for (conversation, cell) in conversationOpenOrFailedCells {
            let items = next.openOrFailedByConversation[conversation] ?? []
            if cell.value != items { cell.value = items }
        }
        for (parentID, cell) in childrenCells {
            let items = next.childrenByParent[parentID] ?? []
            if cell.value != items { cell.value = items }
        }
        for (rootID, cell) in descendantsCells {
            let items = next.descendants(of: rootID)
            if cell.value != items { cell.value = items }
        }
        for (key, cell) in scopedDescendantsCells {
            let items = next.descendants(of: key.id, manager: key.manager, scope: scope)
            if cell.value != items { cell.value = items }
        }
        for (conversation, cell) in conversationActiveAgentCells {
            let items = next.conversationActiveAgents[conversation] ?? []
            if cell.value != items { cell.value = items }
        }
        if sortedTodosCell.value != next.sortedNewestFirst { sortedTodosCell.value = next.sortedNewestFirst }
        if openOrFailedAllCell.value != next.openOrFailedAll { openOrFailedAllCell.value = next.openOrFailedAll }
        if activeOriginAgentsCell.value != next.activeOriginAgentKeys { activeOriginAgentsCell.value = next.activeOriginAgentKeys }
        if manualTodoIDsCell.value != next.manualTodoIDs { manualTodoIDsCell.value = next.manualTodoIDs }
        syncSupersededCells()
    }

    private func syncViewCells() {
        recomputeSupersededTargets()
        for (id, cell) in viewCells {
            let summary = viewsSnapshot[id]
            if cell.value != summary { cell.value = summary }
        }
        for (key, cell) in scopedViewCells {
            let summary = resolvedScopedView(for: key)
            if cell.value != summary { cell.value = summary }
        }
        syncSupersededCells()
    }

    private func resolvedScopedView(for key: ScopedTodoKey) -> TodoSummary? {
        if let scoped = scopedViewsSnapshot[key] { return scoped }
        guard let fallback = viewsSnapshot[key.id] else { return nil }
        let matches = todoIndex.byIDList[key.id] ?? []
        // Bare-ID merged list views cannot safely attribute ownership when two managers share an ID,
        // nor when the single known row belongs to a different manager.
        if matches.count > 1 { return nil }
        if let sole = matches.first,
           TodoIndex.canonicalManager(sole.manager, scope: managers.scope()) != key.manager {
            return nil
        }
        return fallback
    }

    private func recomputeSupersededTargets() {
        if todoIndex.hasSupersededCandidate || viewsSnapshot.values.contains(where: \.isSuperseded) {
            supersededTargets = TodoTriageLogic.supersededFailedStartTargets(todoIndex.todos, now: .now, views: viewsSnapshot)
        } else {
            supersededTargets = [:]
        }
    }

    private func syncSupersededCells() {
        for (id, cell) in supersededCells {
            let next = computedSupersededSummary(for: id)
            if cell.value != next { cell.value = next }
        }
    }

    private func computedSupersededSummary(for id: String) -> TodoSupersededInfo? {
        let view = viewsSnapshot[id]
        let todo = todoIndex.byID[id]
        guard todo?.failedToStart == true || view?.isSuperseded == true else { return nil }
        let target = supersededTargets[id]
        return TodoTriageLogic.supersededSummary(
            view: view,
            superseded: target != nil,
            target: target,
            titleOf: { self.todoIndex.byID[$0]?.title }
        )
    }

    // MARK: Fine-grained observable queries (P5)

    /// Unobserved snapshots for actions and one-shot reads that should not subscribe to the whole list.
    var todosNow: [TodoItem] { todoIndex.todos }
    var byIDNow: [String: TodoItem] { todoIndex.byID }
    var viewsNow: [String: TodoSummary] { viewsSnapshot }
    var sortedTodosNow: [TodoItem] { todoIndex.sortedNewestFirst }

    /// Canonical manager ID for `(manager, id)` scoping, mapping `nil`/empty to the roster default (or `"assistant"`).
    func canonicalManager(_ manager: String?) -> String {
        TodoIndex.canonicalManager(manager, scope: managers.scope())
    }

    /// Composite `(canonicalManager, id)` lookup key.
    func scopedKey(id: String, manager: String?) -> ScopedTodoKey {
        ScopedTodoKey(manager: canonicalManager(manager), id: id)
    }

    /// Unobserved snapshot of one to-do within `(manager, id)` scope (P5).
    func itemNow(_ id: String, manager: String?) -> TodoItem? {
        todoIndex.item(id, manager: manager, scope: managers.scope())
    }

    /// One to-do by id: redraws only when that to-do changes, not when any other to-do updates.
    func item(_ id: String) -> TodoItem? {
        if let cell = itemCells[id] { return cell.value }
        let cell = TodoItemCell(todoIndex.byID[id])
        itemCells[id] = cell
        return cell.value
    }

    /// One to-do within `(manager, id)` scope: isolates same-ID tasks from different managers (P5).
    func item(_ id: String, manager: String?) -> TodoItem? {
        let key = scopedKey(id: id, manager: manager)
        if let cell = scopedItemCells[key] { return cell.value }
        let cell = TodoItemCell(todoIndex.item(id, manager: key.manager, scope: managers.scope()))
        scopedItemCells[key] = cell
        return cell.value
    }

    /// One to-do by id only while open or failed-to-start: completed tasks keep `nil`, so edits to completed
    /// historical tasks never invalidate observers while reopening immediately transitions `nil -> item` (P5).
    func openOrFailedItem(_ id: String) -> TodoItem? {
        if let cell = openOrFailedItemCells[id] { return cell.value }
        let initial = todoIndex.byID[id].flatMap { ($0.doneAt == nil || $0.failedToStart) ? $0 : nil }
        let cell = TodoItemCell(initial)
        openOrFailedItemCells[id] = cell
        return cell.value
    }

    /// Open or failed-to-start to-do within `(manager, id)` scope (P5).
    func openOrFailedItem(_ id: String, manager: String?) -> TodoItem? {
        let key = scopedKey(id: id, manager: manager)
        if let cell = scopedOpenOrFailedItemCells[key] { return cell.value }
        let initial = todoIndex.item(id, manager: key.manager, scope: managers.scope())
            .flatMap { ($0.doneAt == nil || $0.failedToStart) ? $0 : nil }
        let cell = TodoItemCell(initial)
        scopedOpenOrFailedItemCells[key] = cell
        return cell.value
    }

    /// One to-do's server view summary by id: redraws only when that to-do's view changes.
    func view(_ id: String) -> TodoSummary? {
        if let cell = viewCells[id] { return cell.value }
        let cell = TodoSummaryCell(viewsSnapshot[id])
        viewCells[id] = cell
        return cell.value
    }

    /// One to-do's server view summary within `(manager, id)` scope (P5).
    func view(_ id: String, manager: String?) -> TodoSummary? {
        let key = scopedKey(id: id, manager: manager)
        if let cell = scopedViewCells[key] { return cell.value }
        let cell = TodoSummaryCell(resolvedScopedView(for: key))
        scopedViewCells[key] = cell
        return cell.value
    }

    /// Superseded failed-start summary for one to-do id, backed by the shared index without per-card full scans.
    func supersededSummary(for id: String) -> TodoSupersededInfo? {
        if let cell = supersededCells[id] { return cell.value }
        let cell = TodoSupersededCell(computedSupersededSummary(for: id))
        supersededCells[id] = cell
        return cell.value
    }

    /// To-dos originated by one conversation, newest first: redraws only when that conversation's originated tasks change.
    func originatedTasks(of conversation: String) -> [TodoItem] {
        if let cell = originCells[conversation] { return cell.value }
        let cell = TodoItemsCell(todoIndex.byOrigin[conversation] ?? [])
        originCells[conversation] = cell
        return cell.value
    }

    /// To-dos originated or supervised by one conversation, newest first.
    func conversationTodos(of conversation: String) -> [TodoItem] {
        if let cell = conversationCells[conversation] { return cell.value }
        let cell = TodoItemsCell(todoIndex.byConversation[conversation] ?? [])
        conversationCells[conversation] = cell
        return cell.value
    }

    /// Open or failed-to-start to-dos originated or supervised by one conversation, newest first.
    /// Completed tasks in this conversation and any task in other conversations leave this cell untouched.
    func openOrFailedTodos(of conversation: String) -> [TodoItem] {
        if let cell = conversationOpenOrFailedCells[conversation] { return cell.value }
        let cell = TodoItemsCell(todoIndex.openOrFailedByConversation[conversation] ?? [])
        conversationOpenOrFailedCells[conversation] = cell
        return cell.value
    }

    /// All open or failed-to-start to-dos across conversations, newest first (for the main conversation's collapsed bar).
    var openOrFailedTodosAll: [TodoItem] { openOrFailedAllCell.value }

    /// All to-dos pre-sorted newest first (`(createdAt, id)` descending), built once per list update.
    var sortedTodosNewestFirst: [TodoItem] { sortedTodosCell.value }

    /// Direct `part_of` children of one parent to-do: redraws only when that parent's children change.
    func directChildren(of parentID: String) -> [TodoItem] {
        if let cell = childrenCells[parentID] { return cell.value }
        let cell = TodoItemsCell(todoIndex.childrenByParent[parentID] ?? [])
        childrenCells[parentID] = cell
        return cell.value
    }

    /// All `part_of` descendants of one root to-do (cycle-safe): avoids scanning all `todos` per tray row (`RowSteps`).
    func descendants(of rootID: String) -> [TodoItem] {
        if let cell = descendantsCells[rootID] { return cell.value }
        let cell = TodoItemsCell(todoIndex.descendants(of: rootID))
        descendantsCells[rootID] = cell
        return cell.value
    }

    /// Manager-scoped `part_of` descendants of one root to-do (cycle-safe, isolated `(manager, id)` graph and cell, P5).
    func descendants(of rootID: String, manager: String?) -> [TodoItem] {
        let key = scopedKey(id: rootID, manager: manager)
        if let cell = scopedDescendantsCells[key] { return cell.value }
        let cell = TodoItemsCell(todoIndex.descendants(of: key.id, manager: key.manager, scope: managers.scope()))
        scopedDescendantsCells[key] = cell
        return cell.value
    }

    /// To-dos one conversation handed out or supervises now that currently have unreleased agents, projected to
    /// `(id, title, activeAgents)`. Used by `QuestionDock`, so unrelated todo fields or other conversations never invalidate it.
    func conversationActiveAgents(of conversation: String) -> [TodoAgentsRef] {
        if let cell = conversationActiveAgentCells[conversation] { return cell.value }
        let cell = TodoAgentsRefsCell(todoIndex.conversationActiveAgents[conversation] ?? [])
        conversationActiveAgentCells[conversation] = cell
        return cell.value
    }

    /// Single-todo detail lookup state for one `(manager, id)` pair: redraws only observers of that pair (P5).
    func lookupState(_ id: String, manager: String? = nil) -> TodoLookupState {
        let key = scopedKey(id: id, manager: manager)
        if let cell = lookupStateCells[key] { return cell.value }
        let cell = TodoLookupStateCell(lookupStateSnapshot[key] ?? .idle)
        lookupStateCells[key] = cell
        return cell.value
    }

    /// One-way cold-start flag: flips `false -> true` once after the first list read settles (until `forget()`),
    /// so observers never wake on unrelated subsequent `TodoStore.loading` churn (P5).
    var hasLoadedOnce: Bool { hasLoadedOnceCell.value }

    private func setLookupState(_ key: ScopedTodoKey, _ next: TodoLookupState) {
        let previous = lookupStateSnapshot[key] ?? .idle
        guard previous != next else { return }
        if next == .idle {
            lookupStateSnapshot.removeValue(forKey: key)
        } else {
            lookupStateSnapshot[key] = next
        }
        if let cell = lookupStateCells[key], cell.value != next {
            cell.value = next
        }
    }

    /// Active `"machineID/sessionID"` keys owned by open originated tasks, updated only when that set changes.
    var activeOriginAgentKeys: Set<String> { activeOriginAgentsCell.value }

    /// Manual (no `origin`) to-do IDs, updated only when that set changes.
    var manualTodoIDs: Set<String> { manualTodoIDsCell.value }

    private static func index(_ list: [TodoItem]) -> [String: TodoItem] {
        TodoIndex(list).byID
    }

    /// `taskFollowers` of `list`: the hub's `openSupervisedTask` (not done, a supervisor named) and its active Agents.
    nonisolated static func taskFollowers(_ list: [TodoItem]) -> Set<String> {
        var out: Set<String> = []
        for todo in list where todo.doneAt == nil && !(todo.supervision?.supervisor ?? "").isEmpty {
            for agent in todo.agents where agent.isActive { out.insert(agent.machineID + "/" + agent.sessionID) }
        }
        return out
    }

    /// The to-dos the pages list: the current assistant's, on a hub with several. `todos` stays whole: an agent's to-do
    /// and a quiet task are found whichever assistant's they are, and another assistant's opens from a link as itself.
    var scopedTodos: [TodoItem] {
        guard let scope = managers.scope() else { return todos }
        return todos.filter { scope.has($0.manager) }
    }
    var openTodos: [TodoItem] { scopedTodos.filter { !$0.isDone } }
    /// The To-dos badge (the drawer, the Mac's sidebar): the current assistant's open todos, quiet tasks left out (#1731,
    /// the main conversation tells about them). The list itself still has them.
    var badgeCount: Int {
        let scoped = scopedTodos
        let superseded = scoped.contains(where: \.failedToStart)
            ? TodoTriageLogic.supersededFailedStarts(todos, now: .now, views: views)
            : Set<String>()
        return scoped.count { Self.countsForOwner($0, view: views[$0.id], superseded: superseded.contains($0.id)) }
    }

    /// Whether an open to-do counts in the badge: one the owner made (no `origin`), or one a conversation handed out that
    /// waits on the owner (a decision, a check only they can do, a delivery for them to accept). A handed-out task nothing
    /// works on is its supervisor's to pick up, not the owner's, so it is not counted, as the web's `ownerNeeds` leaves
    /// it out (docs/designs cards rule 2, #13702). Superseded failed starts are closed history and never count (#21809).
    static func countsForOwner(_ todo: TodoItem, view: TodoSummary? = nil, superseded: Bool = false) -> Bool {
        guard !todo.isDone, !todo.quiet, !superseded, view?.isSuperseded != true else { return false }
        if (todo.origin ?? "").isEmpty { return true }
        return todo.waitsForOwner || todo.reviewState == .userCheck || todo.delivery?.waitsForOwner == true
    }

    /// The manager a request about to-do `id` names: its own, as the list stamped it, whichever assistant is current
    /// (docs/protocol/protocol.md "Per-manager routing"); none for the default's, or one the list doesn't have.
    func named(_ id: String) -> String? { managers.naming(byID[id]?.manager) }

    /// The manager a request about this very row names, whichever other one has a to-do of its id.
    func named(_ todo: TodoItem) -> String? { managers.naming(todo.manager) }

    /// The client a change to to-do `id` goes through: the one given (tests) or the hub's, preserving an explicit
    /// `manager` or scoped `injected.managerID` before falling back to `byID[id]?.manager`.
    private func client(for id: String, manager: String? = nil, _ injected: APIClient?) -> APIClient? {
        let owner = manager ?? injected?.managerID ?? byID[id]?.manager
        return (injected ?? AppModel.shared.api)?.manager(managers.naming(owner))
    }

    /// A write reply can omit the manager stamp and classification carried by the list.
    private func stamped(_ answer: TodoItem, as manager: String?) -> TodoItem {
        var answer = answer
        answer.manager = answer.manager ?? manager
        if let previous = itemNow(answer.id, manager: answer.manager) { answer.keepListClassification(from: previous) }
        return answer
    }

    func forget() {
        generation += 1
        lastRead = nil
        reads.reset()
        pushLoop?.task.cancel()
        pushLoop = nil
        hiddenWait?.cancel()
        hiddenWait = nil
        pushDirty = false
        pushAPI = nil
        revision = nil
        revisionAsked = nil
        syncedWriteSeq = 0
        legacyRefetchDone = []
        legacyRefetchVersion = 0
        missingFirstSeen = [:]
        for task in missingEnsures.values { task.cancel() }
        missingEnsures = [:]
        for task in lookupInFlight.values { task.cancel() }
        lookupInFlight = [:]
        for task in lookupFallbackTasks.values { task.cancel() }
        lookupFallbackTasks = [:]
        lookupFallbackPendingIDs = [:]
        lookupQueue = []
        lookupQueuedKeys = []
        lookupFailures = [:]
        lookupGone = []
        lookupRouteRefusedUntil = [:]
        lookupProbingScopes = []
        itemMutationSeq = [:]
        detailRecovered = [:]
        lastAppliedFullListRead = 0
        scopedViewsSnapshot = [:]
        lookupStateSnapshot = [:]
        for cell in lookupStateCells.values where cell.value != .idle {
            cell.value = .idle
        }
        if hasLoadedOnceCell.value { hasLoadedOnceCell.value = false }
        activeReadRevision = nil
        loading = false
        changingSpaces = false
        todos = []
        error = nil
        isSupported = true
        spacesSupported = false
        persist([])
        flushCache() // the previous hub's rows must not survive a switch or sign-out
        views = [:]
        // Keep active cell instances alive (as `AppModel.sessionCells` does): resetting `todos = []` and `views = [:]`
        // already clears their values in-place, and mounted views holding empty cells must keep receiving updates
        // after switching hubs or toggling Demo Mode.
        counts = nil
        due = nil
        places = nil
        placesListed = false
        placesRefused = nil
        placesFeature = false
        readAt = nil
        readAtKept = nil
        viewsRead = false
        changes = []
        firedFor = .distantPast
        timerReads = nil
        armTimer()
        if v1.isOn() { countsSource.reset() }
        armRulesClock()
        // Whether V1 is on or not (it may have been for the last hub), and now: a write of the last hub's views still
        // waiting is replaced, so it cannot land after this.
        if let save = v1.saveCache {
            viewSaver.run { save(nil) }
            viewSaver.flush()
        }
        boundHold()
    }

    /// V1 came on (a hello listed the view, or the owner picked a hub whose last hello did) or went off (another hub's
    /// pages, without it): what only V1 reads is brought up to date from what the last read had, or let go.
    func v1Changed() {
        let on = v1.isOn()
        changes = on ? Self.changeMoments(views) : []
        armTimer()
        if on {
            recount()
            persistView()
            boundHold()
            reload(api: v1.api()) // and the places, which only V1 reads
        } else {
            countsSource.reset()
            holdTimer?.cancel()
            armRulesClock()
        }
    }

    /// Automatic invalidations share in-flight reads, without adding delay to unclassified todo/feed hints.
    /// The returned task covers this invalidation and at most one dirty follow-up, not an endless event pump.
    @discardableResult
    func reload(api: APIClient? = nil) -> Task<Void, Never> {
        reads.invalidate { [self] in await fetch(api: api) }
    }

    /// The hub pushed `todos`, or the assistant's feed brought a task, receipt, review or report (`TasksStore`): the
    /// list may have changed. Answered by `pushes`: the first push after a quiet spell reads at once; the pushes during
    /// a read and the wait after it are one read after that wait (so the last state always lands), the wait doubling
    /// from `gap` to `maxGap` while they keep coming and back to `gap` after a whole wait without one. While the hub
    /// lists `todo_revision` the cheap revision is asked first and an unchanged one reads nothing; while no page that
    /// shows to-dos is in front, a push waits for one (`hiddenWait`).
    func pushed(api: APIClient? = nil) {
        if let api { pushAPI = api }
        pushDirty = true
        guard pushLoop == nil else { return }
        pushLoops += 1
        let id = pushLoops, requested = generation
        let task = Task { [self] in
            defer { if pushLoop?.id == id { pushLoop = nil } }
            var wait = pushes.gap
            while pushDirty, generation == requested, !Task.isCancelled {
                if !pushes.shown(), pushes.hiddenWait > .zero {
                    let held = Task { [self] in _ = try? await pushes.sleep(pushes.hiddenWait) }
                    hiddenWait = held
                    await held.value
                    if hiddenWait == held { hiddenWait = nil }
                    guard generation == requested, !Task.isCancelled else { return }
                }
                pushDirty = false
                await pushedRead(api: pushAPI, generation: requested)
                guard generation == requested, !Task.isCancelled else { return }
                // The pushes during the read and this wait are one read after it.
                if wait > .zero { try? await pushes.sleep(wait) }
                // Still coming: the next read waits longer. A whole wait without one ends the loop, and the next push
                // starts again from `gap`.
                if pushDirty { wait = min(wait * 2, max(pushes.maxGap, pushes.gap)) }
            }
        }
        pushLoop = (id, task)
    }

    /// Whether a pushed read is under way or waiting (tests).
    var pushing: Bool { pushLoop != nil }

    /// Waits until the pushed reads are done (tests).
    func pushesSettled() async {
        while let loop = pushLoop { await loop.task.value }
    }

    /// The tab in front changed (`AppModel.selectedTab`): a push waiting for the pages reads now if they are back.
    static func frontChanged() { sceneStore?.shownChanged() }

    func shownChanged() {
        guard pushes.shown() else { return }
        hiddenWait?.cancel()
    }

    /// One pushed read: the revision first while the hub has it and one is known (unchanged: nothing to read; a failure
    /// of any kind, an older manager's 409 included: the list), then the list as every automatic read does.
    private func pushedRead(api injected: APIClient?, generation requested: Int) async {
        if pushes.revisionListed(), let known = revision, let api = (injected ?? AppModel.shared.api)?.manager(nil) {
            let answer = try? await pushes.revision(api, known)
            guard generation == requested, !Task.isCancelled else { return }
            switch answer {
            case .unchanged?: return
            case .changed(let tag?)?: revisionAsked = (tag, readsBegun)
            default: break
            }
        }
        await reload(api: injected).value
    }

    /// Manual refresh shares an eligible read; `afterCurrent` starts another read when an older one is in flight.
    func refresh(api: APIClient? = nil, afterCurrent: Bool = false) async {
        let staleRead = afterCurrent || activeReadRevision.map { $0 != mutationRevision } ?? false
        await reads.refresh(afterCurrent: staleRead) { [self] in await fetch(api: api) }
    }

    /// How long since this unknown id was first asked for; zero when it has not been tracked.
    func missingElapsed(_ id: String) -> TimeInterval {
        missingFirstSeen[id].map { Date().timeIntervalSince($0) } ?? 0
    }

    /// A plan/feed named a to-do the held list lacks: bypass the pushed-read backoff and read now, coalesced per id.
    /// Old hubs send no water mark, so a second explicit read after the grace window confirms the absence.
    func ensureTodo(_ id: String, writeSeq: UInt64? = nil) {
        guard !id.isEmpty, byID[id] == nil, missingEnsures[id] == nil else { return }
        if missingFirstSeen[id] == nil { missingFirstSeen[id] = Date() }
        missingEnsures[id] = Task { [self] in
            defer { missingEnsures[id] = nil }
            for attempt in 1...2 {
                let readBefore = readAt
                await refresh(afterCurrent: true)
                guard readAt != readBefore, !Task.isCancelled, byID[id] == nil else { return }
                // A request that began before this id was named may return an older water mark: take one fresh read.
                if let required = writeSeq, required > 0, syncedWriteSeq > 0, syncedWriteSeq < required, attempt == 1 {
                    continue
                }
                break
            }
            guard !Task.isCancelled, byID[id] == nil else { return }
            legacyRefetchDone.insert(id)
            legacyRefetchVersion &+= 1
            guard writeSeq == nil || syncedWriteSeq == 0 else { return }
            let waited = Date().timeIntervalSince(missingFirstSeen[id] ?? Date())
            if waited < DispatchedTasks.todoLegacyGrace {
                try? await Task.sleep(for: .seconds(DispatchedTasks.todoLegacyGrace - waited))
                guard !Task.isCancelled, byID[id] == nil else { return }
                let secondBefore = readAt
                await refresh(afterCurrent: true)
                if readAt != secondBefore, byID[id] == nil {
                    legacyRefetchDone.insert(id)
                    legacyRefetchVersion &+= 1
                }
            }
        }
    }

    /// Fetches missing to-dos individually via `GET /api/v1/todos/{id}`, deduplicated per hub/manager/id with bounded
    /// concurrency and exponential failure cooldown so repeated tray pushes never cause a request storm.
    /// Passing `force: true` (from an explicit user Retry action) clears cooldown and gone markers for those ids and
    /// sends a single-item re-probe if this scope previously returned 405/route-missing so upgraded managers recover.
    func fetchMissingTodos(_ ids: [String], api injected: APIClient? = nil, force: Bool = false) {
        guard let rawAPI = injected ?? AppModel.shared.api else { return }
        let api = rawAPI.currentAssistantSettings()
        let targetManager = canonicalManager(api.managerID)
        let scope = LookupScope(config: api.config, group: api.group, manager: targetManager)
        var uniqueIDs: [String] = []
        var seen = Set<String>()
        for id in ids where !id.isEmpty && seen.insert(id).inserted && itemNow(id, manager: targetManager) == nil {
            uniqueIDs.append(id)
        }
        guard !uniqueIDs.isEmpty else {
            if force { reload(api: api) }
            return
        }
        let now = v1.now()
        if let refusedUntil = lookupRouteRefusedUntil[scope], !lookupProbingScopes.contains(scope), !force, now < refusedUntil {
            let eligible = uniqueIDs.filter { id in
                let key = LookupKey(scope: scope, id: id)
                if lookupGone.contains(key) { return false }
                if let failure = lookupFailures[key], now < failure.retryAfter { return false }
                return true
            }
            guard !eligible.isEmpty else { return }
            triggerLookupListFallback(scope: scope, api: api, ids: eligible)
            return
        }
        let targetGeneration = generation
        let readsAtStart = readsBegun
        var enqueued = false
        for id in uniqueIDs {
            let key = LookupKey(scope: scope, id: id)
            let scoped = key.scopedKey
            if lookupInFlight[key] != nil || lookupQueuedKeys.contains(key) { continue }
            if force {
                lookupFailures.removeValue(forKey: key)
                lookupGone.remove(key)
            } else {
                if lookupGone.contains(key) { continue }
                if let failure = lookupFailures[key], now < failure.retryAfter { continue }
            }
            if lookupRouteRefusedUntil[scope] != nil {
                lookupProbingScopes.insert(scope)
            }
            lookupQueuedKeys.insert(key)
            lookupQueue.append(LookupRequest(
                key: key,
                api: api,
                generation: targetGeneration,
                readsBegunAtStart: readsAtStart,
                itemMutationSeq: itemMutationSeq[scoped] ?? 0,
                staleRetries: 0
            ))
            setLookupState(scoped, .loading)
            enqueued = true
        }
        if enqueued {
            drainLookupQueue()
        }
    }

    /// Waits until all queued, in-flight, and fallback single-todo lookups finish (tests).
    func waitForMissingTodoLookups() async {
        while !lookupInFlight.isEmpty || !lookupQueue.isEmpty || !lookupFallbackTasks.isEmpty {
            let tasks = Array(lookupInFlight.values) + Array(lookupFallbackTasks.values)
            if tasks.isEmpty {
                drainLookupQueue()
                if lookupInFlight.isEmpty && lookupFallbackTasks.isEmpty { break }
                continue
            }
            for task in tasks { await task.value }
        }
    }

    private func noteMutation(for id: String? = nil, manager: String? = nil) {
        mutationRevision += 1
        if let id, !id.isEmpty {
            let scoped = scopedKey(id: id, manager: manager)
            itemMutationSeq[scoped] = mutationRevision
            detailRecovered.removeValue(forKey: scoped)
        }
    }

    private func isLookupStillFresh(_ request: LookupRequest) -> Bool {
        let scoped = request.scopedKey
        return itemNow(scoped.id, manager: scoped.manager) == nil
            && (itemMutationSeq[scoped] ?? 0) == request.itemMutationSeq
            && lastAppliedFullListRead <= request.readsBegunAtStart
    }

    private func drainLookupQueue() {
        var index = 0
        while lookupInFlight.count < maxConcurrentLookups, index < lookupQueue.count {
            let request = lookupQueue[index]
            let scope = request.key.scope
            if lookupProbingScopes.contains(scope),
               lookupInFlight.keys.contains(where: { $0.scope == scope }) {
                index += 1
                continue
            }
            lookupQueue.remove(at: index)
            lookupQueuedKeys.remove(request.key)
            guard generation == request.generation else { continue }
            let scoped = request.scopedKey
            let id = scoped.id
            if itemNow(id, manager: scoped.manager) != nil {
                lookupFailures.removeValue(forKey: request.key)
                lookupGone.remove(request.key)
                setLookupState(scoped, .idle)
                continue
            }
            if (itemMutationSeq[scoped] ?? 0) != request.itemMutationSeq {
                recordLookupFailure(request.key)
                continue
            }
            // Refresh the list-read baseline when sending a queued request so a concurrent list refresh that still
            // omitted this ID does not drop unsent items into `.idle` / stuck `.syncing`.
            let freshRequest = LookupRequest(
                key: request.key,
                api: request.api,
                generation: request.generation,
                readsBegunAtStart: readsBegun,
                itemMutationSeq: request.itemMutationSeq,
                staleRetries: request.staleRetries
            )
            if let refusedUntil = lookupRouteRefusedUntil[scope], !lookupProbingScopes.contains(scope) {
                if v1.now() < refusedUntil {
                    triggerLookupListFallback(scope: scope, api: freshRequest.api, ids: [id])
                    continue
                }
                lookupProbingScopes.insert(scope)
            }
            startLookup(freshRequest)
        }
    }

    /// Distinguishes an older hub lacking `GET /api/v1/todos/{id}` (405 or route-missing 404) from a transient
    /// `404 no_manager` assistant lookup refusal, which must remain retryable instead of latching `lookupRouteRefusedUntil`.
    private static func isLegacyMissingTodoRoute(_ error: Error) -> Bool {
        if let apiError = error as? APIError, apiError.status == 404, apiError.code == TodoNotThere.noManager {
            return false
        }
        return TodoNotThere.matches(error)
    }

    private func startLookup(_ request: LookupRequest) {
        let key = request.key
        let scoped = request.scopedKey
        let id = scoped.id
        setLookupState(scoped, .loading)
        let task = Task { [weak self] in
            guard let self else { return }
            defer {
                if self.generation == request.generation {
                    self.lookupInFlight.removeValue(forKey: key)
                    self.drainLookupQueue()
                }
            }
            do {
                let viewed = try await self.readOne(request.api, id)
                guard self.generation == request.generation, !Task.isCancelled else { return }
                self.lookupRouteRefusedUntil.removeValue(forKey: key.scope)
                self.lookupProbingScopes.remove(key.scope)
                guard self.isLookupStillFresh(request) else {
                    if self.itemNow(id, manager: scoped.manager) != nil {
                        self.lookupFailures.removeValue(forKey: key)
                        self.lookupGone.remove(key)
                        self.setLookupState(scoped, .idle)
                    } else if (self.itemMutationSeq[scoped] ?? 0) == request.itemMutationSeq, request.staleRetries == 0 {
                        // Fenced only by a newer list read that still omitted `(manager, id)`: discard the pre-list
                        // payload and take one fresh lookup (either recovering a live row or confirming 404/failure) so
                        // an open tray never gets stranded in `.idle` -> `.syncing`.
                        if !self.lookupQueuedKeys.contains(key) {
                            let retry = LookupRequest(
                                key: key,
                                api: request.api,
                                generation: request.generation,
                                readsBegunAtStart: self.readsBegun,
                                itemMutationSeq: self.itemMutationSeq[scoped] ?? 0,
                                staleRetries: 1
                            )
                            self.lookupQueuedKeys.insert(key)
                            self.lookupQueue.append(retry)
                        }
                    } else {
                        self.recordLookupFailure(key)
                    }
                    return
                }
                guard viewed.todo.id == id else {
                    self.recordLookupFailure(key)
                    return
                }
                self.upsertFetchedTodo(
                    viewed,
                    fallbackManager: request.api.managerID,
                    requestedScope: scoped,
                    listReadAtStart: request.readsBegunAtStart
                )
            } catch {
                guard self.generation == request.generation, !Task.isCancelled else { return }
                if self.itemNow(id, manager: scoped.manager) != nil {
                    self.lookupProbingScopes.remove(key.scope)
                    self.lookupFailures.removeValue(forKey: key)
                    self.lookupGone.remove(key)
                    self.setLookupState(scoped, .idle)
                    return
                }
                if (self.itemMutationSeq[scoped] ?? 0) != request.itemMutationSeq {
                    self.lookupProbingScopes.remove(key.scope)
                    self.recordLookupFailure(key)
                    return
                }
                if TodoNotThere.gone(error) {
                    self.lookupRouteRefusedUntil.removeValue(forKey: key.scope)
                    self.lookupProbingScopes.remove(key.scope)
                    self.lookupFailures.removeValue(forKey: key)
                    self.lookupGone.insert(key)
                    self.setLookupState(scoped, .gone)
                } else if Self.isLegacyMissingTodoRoute(error) {
                    let wasProbing = self.lookupProbingScopes.remove(key.scope) != nil
                    let alreadyRefused = self.lookupRouteRefusedUntil[key.scope] != nil
                    self.lookupRouteRefusedUntil[key.scope] = self.v1.now().addingTimeInterval(self.lookupRouteRefusedTTL)
                    let queuedSameScope = self.lookupQueue.filter { $0.key.scope == key.scope }.map(\.key.id)
                    self.lookupQueue.removeAll { req in
                        guard req.key.scope == key.scope else { return false }
                        self.lookupQueuedKeys.remove(req.key)
                        return true
                    }
                    let pendingIDs = [id] + queuedSameScope
                    if !wasProbing, alreadyRefused, self.lookupFallbackTasks[key.scope] == nil {
                        for pendingID in pendingIDs where self.itemNow(pendingID, manager: key.scope.manager) == nil {
                            self.recordLookupFailure(LookupKey(scope: key.scope, id: pendingID))
                        }
                    } else {
                        self.triggerLookupListFallback(scope: key.scope, api: request.api, ids: pendingIDs)
                    }
                } else {
                    let wasProbing = self.lookupProbingScopes.remove(key.scope) != nil
                    self.recordLookupFailure(key)
                    if wasProbing, self.lookupRouteRefusedUntil[key.scope] != nil {
                        let queuedSameScope = self.lookupQueue.filter { $0.key.scope == key.scope }
                        self.lookupQueue.removeAll { req in
                            guard req.key.scope == key.scope else { return false }
                            self.lookupQueuedKeys.remove(req.key)
                            return true
                        }
                        for req in queuedSameScope where self.itemNow(req.key.id, manager: key.scope.manager) == nil {
                            self.recordLookupFailure(req.key)
                        }
                    }
                }
            }
        }
        lookupInFlight[key] = task
    }

    private func recordLookupFailure(_ key: LookupKey) {
        let attempts = (lookupFailures[key]?.attempts ?? 0) + 1
        let backoff = min(lookupRetryCooldown * pow(2.0, Double(attempts - 1)), 60)
        lookupFailures[key] = (attempts, v1.now().addingTimeInterval(backoff))
        setLookupState(key.scopedKey, .failed)
    }

    private func triggerLookupListFallback(scope: LookupScope, api: APIClient, ids: [String]) {
        for id in ids where itemNow(id, manager: scope.manager) == nil {
            lookupFallbackPendingIDs[scope, default: []].insert(id)
            setLookupState(ScopedTodoKey(manager: scope.manager, id: id), .loading)
        }
        guard lookupFallbackTasks[scope] == nil else { return }
        let targetGeneration = generation
        lookupFallbackTasks[scope] = Task { [weak self] in
            guard let self else { return }
            defer {
                if self.generation == targetGeneration {
                    self.lookupFallbackTasks.removeValue(forKey: scope)
                }
            }
            await self.refresh(api: api, afterCurrent: true)
            guard self.generation == targetGeneration, !Task.isCancelled else { return }
            let tracked = self.lookupFallbackPendingIDs.removeValue(forKey: scope) ?? []
            for id in tracked {
                let key = LookupKey(scope: scope, id: id)
                if self.itemNow(id, manager: scope.manager) != nil {
                    self.setLookupState(key.scopedKey, .idle)
                } else {
                    self.recordLookupFailure(key)
                }
            }
        }
    }

    private func upsertFetchedTodo(
        _ viewed: ViewedTodo,
        fallbackManager: String?,
        requestedScope: ScopedTodoKey? = nil,
        listReadAtStart: Int
    ) {
        let item = stamped(viewed.todo, as: fallbackManager)
        let scoped = scopedKey(id: item.id, manager: item.manager)
        missingFirstSeen.removeValue(forKey: item.id)
        legacyRefetchDone.remove(item.id)
        lookupFailures = lookupFailures.filter { $0.key.scopedKey != scoped && $0.key.scopedKey != requestedScope }
        lookupGone = lookupGone.filter { $0.scopedKey != scoped && $0.scopedKey != requestedScope }
        setLookupState(scoped, .idle)
        if let requestedScope, requestedScope != scoped {
            setLookupState(requestedScope, .idle)
        }
        // Missing-row recovery must never overwrite a row (or view) that a newer list read or write already put in place
        // for the same `(manager, id)`, and must not bump global `mutationRevision` (which would drop an in-flight
        // initial merged list and its unrelated rows).
        guard itemNow(item.id, manager: item.manager) == nil else { return }
        lastRead = nil
        detailRecovered[scoped] = (item: item, view: viewed.view, listReadAtStart: listReadAtStart)
        var updated = todos
        updated.insert(item, at: 0)
        apply(updated)
        if let view = viewed.view {
            scopedViewsSnapshot[scoped] = view
            if let cell = scopedViewCells[scoped], cell.value != view {
                cell.value = view
            }
            if views[item.id] == nil {
                var nextViews = views
                nextViews[item.id] = view
                applyView(nextViews, counts)
            }
        }
        if todoIndex.byScopedKey != lastPushed {
            lastPushed = todoIndex.byScopedKey
            hubListChanged()
        }
    }

    private func confirmWrite(api: APIClient) async {
        noteMutation()
        await reads.refresh(afterCurrent: true) { [self] in await fetch(api: api) }
    }

    /// The hub's merged list, every manager's: read with none named, also after a change that named one.
    private func fetch(api injected: APIClient? = nil) async {
        guard let api = (injected ?? AppModel.shared.api)?.manager(nil) else { return }
        let requestedGeneration = generation
        let requestedRevision = mutationRevision
        let sentRead = lastRead
        readsBegun += 1
        let readNumber = readsBegun
        activeReadRevision = requestedRevision
        loading = true
        defer {
            if generation == requestedGeneration {
                loading = false
                activeReadRevision = nil
            }
        }
        do {
            let answer = try await read(api, sentRead?.etag)
            guard generation == requestedGeneration, mutationRevision == requestedRevision, !Task.isCancelled else { return }
            let page: TodosPage
            var preservedDetailItems: [TodoItem] = []
            var preservedDetailViews: [ScopedTodoKey: TodoSummary] = [:]
            if answer.list != nil {
                page = answer
                lastAppliedFullListRead = max(lastAppliedFullListRead, readNumber)
                let listedKeys = Set((page.list ?? []).map { scopedKey(id: $0.id, manager: $0.manager) })
                for (key, rec) in detailRecovered {
                    if listedKeys.contains(key) {
                        detailRecovered.removeValue(forKey: key)
                    } else if readNumber <= rec.listReadAtStart {
                        preservedDetailItems.append(rec.item)
                        if let view = rec.view { preservedDetailViews[key] = view }
                    } else {
                        detailRecovered.removeValue(forKey: key)
                    }
                }
                lastRead = preservedDetailItems.isEmpty ? answer.etag.map { ($0, answer) } : nil
            } else if let kept = lastRead?.page {
                page = kept
                lastAppliedFullListRead = max(lastAppliedFullListRead, readNumber)
            } else if sentRead != nil {
                // Conditional GET returned 304 after a detail insert cleared `lastRead`: keep existing todos + detail row.
                lastAppliedFullListRead = max(lastAppliedFullListRead, readNumber)
                error = nil
                viewsRead = true
                if !hasLoadedOnceCell.value { hasLoadedOnceCell.value = true }
                return
            } else {
                return // a 304 to a tag this store did not send
            }
            // The revision these rows are current at: the answer's own, else one asked before this read began; none
            // when neither (the next push reads the list).
            let asked = revisionAsked.flatMap { readNumber > $0.readsBefore ? $0.tag : nil }
            revision = answer.revision ?? asked
            if let writeSeq = answer.writeSeq { syncedWriteSeq = writeSeq }
            if asked != nil { revisionAsked = nil }
            var list = page.list ?? []
            if !preservedDetailItems.isEmpty {
                list.insert(contentsOf: preservedDetailItems, at: 0)
            }
            var mergedViews = page.views
            var nextScopedViews: [ScopedTodoKey: TodoSummary] = [:]
            for (key, view) in preservedDetailViews {
                nextScopedViews[key] = view
                if mergedViews[key.id] == nil {
                    mergedViews[key.id] = view
                }
            }
            scopedViewsSnapshot = nextScopedViews
            let listedKeys = Set(list.map { scopedKey(id: $0.id, manager: $0.manager) })
            for row in list {
                let rowKey = scopedKey(id: row.id, manager: row.manager)
                missingFirstSeen.removeValue(forKey: row.id)
                legacyRefetchDone.remove(row.id)
                setLookupState(rowKey, .idle)
            }
            if !lookupFailures.isEmpty {
                lookupFailures = lookupFailures.filter { !listedKeys.contains($0.key.scopedKey) }
            }
            if !lookupGone.isEmpty {
                lookupGone = lookupGone.filter { !listedKeys.contains($0.scopedKey) }
            }
            isSupported = true
            spacesSupported = TodosLogic.supportsSpaces(list)
            let at = v1.now()
            readAt = at
            apply(list, recounting: false)
            applyView(mergedViews, page.counts)
            if page.due != due { due = page.due }
            // When it was read is kept with the views, at least once a minute when nothing else changed: a relaunch while
            // offline says the time the hub last answered, not the last time a view changed.
            if readAtKept.map({ at.timeIntervalSince($0) >= 60 }) ?? true { persistView() }
            recount()
            error = nil
            viewsRead = true
            if !hasLoadedOnceCell.value { hasLoadedOnceCell.value = true }
            // Facts only: a view's change alone is no news for the watch and the widgets.
            if todoIndex.byScopedKey != lastPushed {
                lastPushed = todoIndex.byScopedKey
                hubListChanged()
            }
            await readPlaces(api, listChanged: answer.list != nil, generation: requestedGeneration)
            if v1.isOn(), generation == requestedGeneration { v1.answered(readNumber) }
        } catch let apiErr where TodosLogic.isOldHub(apiErr) {
            guard generation == requestedGeneration, mutationRevision == requestedRevision, !Task.isCancelled else { return }
            // Older hub without todos: hide entrance without error
            isSupported = false
            spacesSupported = false
            if due != nil { due = nil }
            error = nil
            viewsRead = true
            if !hasLoadedOnceCell.value { hasLoadedOnceCell.value = true }
        } catch {
            guard generation == requestedGeneration, mutationRevision == requestedRevision, !Task.isCancelled else { return }
            if let shown = error.shown { self.error = shown }
            viewsRead = true
            if !hasLoadedOnceCell.value { hasLoadedOnceCell.value = true }
        }
    }

    private func apply(_ list: [TodoItem], recounting: Bool = true) {
        guard list != todos else { return }
        todos = list
        persist(list)
        if recounting { recount() }
    }

    /// The views and counts of a read, each set only when it changed. Kept while V1 is off too, so V1 coming on in this
    /// run has them; their moments are parsed, and they are written down, only while it is on.
    private func applyView(_ newViews: [String: TodoSummary], _ newCounts: TodoCounts?) {
        let viewsChanged = newViews != views, countsChanged = newCounts != counts
        if viewsChanged { views = newViews }
        if countsChanged { counts = newCounts }
        guard v1.isOn() else { return }
        if viewsChanged { changes = Self.changeMoments(newViews) }
        if viewsChanged || countsChanged { persistView() }
        armTimer()
    }

    /// The places, read with the list while V1 is on and the hub has listed them in this run: again only when the list
    /// changed (a 304 changes none of its numbers). A hub or manager without the route ("not there"), or a hub that has
    /// not listed them, has none (All only), and is not asked again until its hello lists them anew; any other failure
    /// keeps the last until the next read.
    private func readPlaces(_ api: APIClient, listChanged: Bool, generation requested: Int) async {
        guard v1.isOn() else { return }
        let listed = v1.features().places
        if listed, !placesFeature { placesRefused = nil }
        placesFeature = listed
        if listed { placesListed = true }
        guard placesListed else {
            guard places != nil else { return }
            places = nil
            persistView()
            recount()
            return
        }
        guard !api.sameSettingsScope(as: placesRefused), listChanged || places == nil else { return }
        // The task-workspace module route answers one manager's places; the legacy route is the hub's merged read.
        // Use the module route only when the roster is read and there is one manager to ask (#34278).
        let singleManager = managers.known() && managers.scope() == nil
        do {
            let read = try await api.todoPlaces(viaTaskWorkspaceModule: singleManager)
            guard generation == requested, !Task.isCancelled, read != places else { return }
            places = read
        } catch let error where TodoNotThere.matches(error) {
            guard generation == requested else { return }
            placesRefused = api
            guard places != nil else { return }
            places = nil
        } catch {
            return
        }
        persistView()
        recount()
    }

    /// Read when the write is made, so a burst of reads is written once, with the numbers they ended on.
    private func persistView() {
        guard v1.isOn(), let save = v1.saveCache else { return }
        readAtKept = readAt
        viewSaver.run { [weak self] in
            guard let self else { return }
            save(TodoViewCache(views: views, counts: counts, places: places, shownCounts: countsSource.counts,
                               shownPlaces: countsSource.places, readAt: readAt))
        }
    }

    /// The first V1 launch without kept views waits for the first read, so its rows are not filed twice, but no longer
    /// than `Timing.hold` (a hub that does not answer, or no connection yet): then the rows are drawn by the app's own
    /// rules, and filed again when the views come.
    private func boundHold() {
        holdTimer?.cancel()
        holdTimer = nil
        guard v1.isOn(), !viewsRead else { return }
        let requested = generation
        holdTimer = Task { [weak self, wait = v1.timing.hold] in
            try? await Task.sleep(for: .seconds(wait))
            guard !Task.isCancelled, let self, generation == requested else { return }
            viewsRead = true
        }
    }

    /// Whether the minute clock for rows filed by the app's own rules runs (tests read it).
    var rulesClockRuns: Bool { rulesClock != nil }

    /// Counts again while V1 is on (nothing reads the numbers before).
    private func recount() {
        guard v1.isOn() else { return }
        countsSource.update(.init(rows: todos, views: views, counts: counts, places: places, now: v1.now()))
        armRulesClock()
    }

    /// While a counted row is filed by the app's own rules (an older manager's, or a view this build cannot read), it
    /// is counted again each `Timing.rulesTick` the scene is in front: those rules read the clock, and no
    /// `next_change_at` says when.
    private func armRulesClock() {
        let due = v1.isOn() && active && countsSource.byRules
        guard due != (rulesClock != nil) else { return }
        rulesClock?.cancel()
        rulesClock = nil
        guard due else { return }
        rulesClock = Task { [weak self, tick = v1.timing.rulesTick] in
            while !Task.isCancelled {
                try? await Task.sleep(for: .seconds(tick))
                guard !Task.isCancelled, let self else { return }
                countsSource.tick()
            }
        }
    }

    // MARK: Rows that change by time alone (docs/apple/ios.md "The data")

    /// The `next_change_at` moments of `views`, soonest first.
    private static func changeMoments(_ views: [String: TodoSummary]) -> [Date] {
        views.values.compactMap { $0.nextChangeAt.flatMap(JSON.parseDate) }.sorted()
    }

    /// One timer, to the earliest moment a row's view changes by time alone, then the list is read again (coalesced
    /// with any other read) through the app's hub: only while V1 is on and the scene is in front. A moment already
    /// passed (the scene was away) is read at once. A read that still says it (the hub's clock behind this one) is
    /// tried again after each of `Timing.retries`, then left to the next push; and the timer never reads sooner than
    /// `Timing.floor` after its last read.
    private func armTimer() {
        let due = v1.isOn() && active ? changes.first { $0 > firedFor } : nil
        guard due != timedFor else { return }
        changeTimer?.cancel()
        timedFor = due
        guard let due else {
            changeTimer = nil
            return
        }
        let timing = v1.timing
        let tries = timerReads?.moment == due ? timerReads?.count ?? 0 : 0
        var at = due.addingTimeInterval(timing.slack)
        if tries > 0, tries <= timing.retries.count { at = max(at, lastTimerRead.addingTimeInterval(timing.retries[tries - 1])) }
        at = max(at, lastTimerRead.addingTimeInterval(timing.floor))
        let wait = max(0, at.timeIntervalSinceNow)
        changeTimer = Task { [weak self] in
            try? await Task.sleep(for: .seconds(wait))
            guard !Task.isCancelled, let self else { return }
            lastTimerRead = Date()
            if tries >= timing.retries.count {
                firedFor = due
                timerReads = nil
            } else {
                timerReads = (due, tries + 1)
            }
            timedFor = nil
            changeTimer = nil
            reload(api: v1.api())
        }
    }

    /// The scene came to the front or left it: the timer stops while it is away, and the views' cache is written now.
    func sceneActive(_ active: Bool) {
        guard active != self.active else { return }
        self.active = active
        if !active { viewSaver.flush() }
        armTimer()
        armRulesClock()
    }

    static func flushSharedCache() { sceneStore?.flushCache() }

    func flushCache() { saver.flush() }

    private func persist(_ list: [TodoItem]) {
        guard let cacheWriter else { return }
        saver.run { cacheWriter(list) }
    }

    func todo(id: String) -> TodoItem? {
        byID[id]
    }

    /// `manager`'s own to-do `id`: another manager may have one of the same id. One that says no manager is the default's,
    /// and with one manager it is that one's.
    func todo(id: String, manager: String) -> TodoItem? {
        guard byID[id] != nil, let rows = todoIndex.byIDList[id] else { return nil }
        guard let scope = managers.scope() else {
            return rows.first { $0.manager == manager } ?? (rows.count == 1 ? rows.first { $0.manager == nil } : nil)
        }
        return rows.first { scope.owner($0.manager) == scope.owner(manager) }
    }

    /// The id to-do `id`'s view lists for its decision asked at `round` (the accept route's `asked_at`), so an answer
    /// from the Needs You tray moves the numbers as one from its row does; "" when its view lists none.
    func askID(todo id: String, round: String) -> String {
        let moment = JSON.parseDate(round)
        return views[id]?.asks?.first { ask in
            guard let r = ask.round else { return false }
            return r == round || (moment != nil && JSON.parseDate(r) == moment)
        }?.id ?? ""
    }

    /// A new to-do is the current assistant's (or `owner`'s): its manager is named, and the answer stamped with it.
    func create(title: String, notes: String? = nil, due: APIClient.TodoPlanChange.Due? = nil, owner: Owner = .current,
                api injected: APIClient? = nil) async throws -> TodoItem {
        let made = manager(of: owner)
        guard let api = (injected ?? AppModel.shared.api)?.manager(managers.naming(made)) else { throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]")) }
        let targetGeneration = generation
        let created = try await stamped(api.createTodo(title: title, notes: notes, due: due), as: made)
        guard generation == targetGeneration else { return created }
        noteMutation(for: created.id, manager: created.manager)
        var updated = todos
        updated.insert(created, at: 0)
        apply(updated)
        return created
    }

    /// `notice`: closing it says what its Agent still runs, as the hub answers (#25811, `StillRunningNotice`).
    func update(id: String, title: String? = nil, notes: String? = nil, done: Bool? = nil, manager: String? = nil,
                api injected: APIClient? = nil, notice: Bool = true) async throws -> TodoItem {
        guard let api = client(for: id, manager: manager, injected) else { throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]")) }
        let targetGeneration = generation
        let owner = manager ?? injected?.managerID ?? byID[id]?.manager
        let reply = try await api.updateTodoReply(id: id, title: title, notes: notes, done: done)
        let res = stamped(reply.todo, as: owner)
        if notice, done == true, let work = reply.stillRunning {
            StillRunningNotice.show(work, title: res.title, todoID: id, passed: StillRunningContext.passing, group: AppModel.shared.hub?.group ?? "")
        }
        guard generation == targetGeneration else { return res }
        let targetKey = scopedKey(id: id, manager: res.manager)
        noteMutation(for: id, manager: res.manager)
        var updated = todos
        if let idx = updated.firstIndex(where: { scopedKey(id: $0.id, manager: $0.manager) == targetKey }) {
            updated[idx] = res
        } else {
            updated.insert(res, at: 0)
        }
        apply(updated)
        return res
    }

    /// Changes a todo's due date, reminder or priority (#1683).
    @discardableResult
    func updatePlan(id: String, _ change: APIClient.TodoPlanChange, api injected: APIClient? = nil) async throws -> TodoItem {
        guard let api = client(for: id, injected) else { throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]")) }
        let targetGeneration = generation
        let owner = injected?.managerID ?? byID[id]?.manager
        let res = try await stamped(api.updateTodoPlan(id: id, change), as: owner)
        guard generation == targetGeneration else { return res }
        let targetKey = scopedKey(id: id, manager: res.manager)
        noteMutation(for: id, manager: res.manager)
        var updated = todos
        if let idx = updated.firstIndex(where: { scopedKey(id: $0.id, manager: $0.manager) == targetKey }) {
            updated[idx] = res
        } else {
            updated.insert(res, at: 0)
        }
        apply(updated)
        return res
    }

    /// Moves a to-do to another due date (#2045: dragged on the calendar, or its "Change Due Date…"): drawn there at
    /// once, before the hub answers; a failed save puts it back and says why. The task ends with whether it was saved.
    @discardableResult
    func reschedule(_ id: String, to due: APIClient.TodoPlanChange.Due, api: APIClient? = nil) -> Task<Bool, Never> {
        guard let before = itemNow(id, manager: api?.managerID) ?? todo(id: id) else { return Task { false } }
        let targetGeneration = generation
        let targetKey = scopedKey(id: before.id, manager: before.manager)
        // Optimistic, as toggleDone: a read already in flight cannot replace it.
        noteMutation(for: before.id, manager: before.manager)
        var updated = todos
        if let idx = updated.firstIndex(where: { scopedKey(id: $0.id, manager: $0.manager) == targetKey }) {
            updated[idx] = TodoCalendar.moved(before, to: due)
            apply(updated)
        }
        return Task {
            guard generation == targetGeneration else { return false }
            do {
                try await updatePlan(id: id, APIClient.TodoPlanChange(due: due), api: api)
                return true
            } catch {
                putBack(before, generation: targetGeneration, error)
                return false
            }
        }
    }

    /// Files to-do `id` under a knowledge-base project (its slug, "" for none; the To-dos list's menu, #10465): drawn there
    /// at once, as `reschedule` moves a due date; a failed save puts it back and says why. The task ends with whether it
    /// was saved.
    @discardableResult
    func refile(_ id: String, project: String, api: APIClient? = nil) -> Task<Bool, Never> {
        guard let before = itemNow(id, manager: api?.managerID) ?? todo(id: id) else { return Task { false } }
        let targetGeneration = generation
        let targetKey = scopedKey(id: before.id, manager: before.manager)
        noteMutation(for: before.id, manager: before.manager)
        var updated = todos
        if let idx = updated.firstIndex(where: { scopedKey(id: $0.id, manager: $0.manager) == targetKey }) {
            updated[idx].project = project.isEmpty ? nil : project
            apply(updated)
        }
        return Task {
            guard generation == targetGeneration else { return false }
            do {
                try await updatePlan(id: id, APIClient.TodoPlanChange(project: project), api: api)
                return true
            } catch {
                putBack(before, generation: targetGeneration, error)
                return false
            }
        }
    }

    /// Surfaces a failed explicit to-do write (`toggleDone`, `reschedule`, `refile`, `delete`): `AppModel.show`
    /// silences timeouts under `isQuiet` (intended for retried background reads), so a timed-out write that rolled
    /// back instead shows an explicit error toast.
    static func reportWriteFailure(_ error: Error,
                                   show: @MainActor (Error) -> Void = { AppModel.shared.show($0) },
                                   toast: @MainActor (Toast) -> Void = { AppModel.shared.toast = $0 }) {
        if error.isTimeout {
            let message = if let api = error as? APIError, api.userMessage != nil {
                api.localizedDescription
            } else {
                (error as? APIError)?.businessMessage
                    ?? String(localized: "The request timed out. Try again later.")
            }
            toast(Toast(message, style: .error))
            Haptics.error()
            return
        }
        show(error)
    }

    /// A change drawn before the hub answered failed: the to-do back as it was (only it, so what else changed meanwhile
    /// stays), and why, felt as well as shown (offline has its own haptic, in `notDone`).
    private func putBack(_ before: TodoItem, generation targetGeneration: Int, _ error: Error) {
        guard generation == targetGeneration else { return }
        let targetKey = scopedKey(id: before.id, manager: before.manager)
        noteMutation(for: before.id, manager: before.manager)
        var back = todos
        if let idx = back.firstIndex(where: { scopedKey(id: $0.id, manager: $0.manager) == targetKey }) {
            back[idx] = before
            apply(back)
        }
        Self.reportWriteFailure(error)
    }

    /// `api` is the client to write through (tests pass a fake hub's); the app uses the current hub connection.
    /// Closes an open to-do or reopens a closed one. `done` says which when the row knows better than `doneAt`: a failed
    /// start waiting on the owner reads open and is closed for good (#3713, `TodoTriageLogic.checksAsOpen`).
    @discardableResult
    func toggleDone(_ todo: TodoItem, done: Bool? = nil, api: APIClient? = nil,
                    onFailure: (@MainActor (Error) -> Void)? = nil) -> Task<Bool, Never> {
        let targetGeneration = generation
        let newDone = done ?? !todo.isDone
        let targetKey = scopedKey(id: todo.id, manager: todo.manager)
        let before = itemNow(todo.id, manager: todo.manager) ?? todo
        // Optimistic update; a read already in flight cannot replace it.
        noteMutation(for: todo.id, manager: todo.manager)
        var updated = todos
        if let idx = updated.firstIndex(where: { scopedKey(id: $0.id, manager: $0.manager) == targetKey }) {
            updated[idx].doneAt = newDone ? Date() : nil
            updated[idx].startError = nil // closed by the owner, or reopened: no longer failed (the hub does the same)
            (updated[idx].taskPhase, updated[idx].taskIdle) = (nil, nil) // the hub's word was for the to-do before this
            apply(updated)
        }
        return Task {
            guard generation == targetGeneration else { return false }
            do {
                _ = try await update(id: todo.id, done: newDone, manager: todo.manager, api: api)
                return generation == targetGeneration
            } catch {
                // Revert only this to-do on failure so concurrent updates to other to-dos during a long confirmation
                // wait stay intact.
                guard generation == targetGeneration else { return false }
                noteMutation(for: before.id, manager: before.manager)
                var back = todos
                if let idx = back.firstIndex(where: { scopedKey(id: $0.id, manager: $0.manager) == targetKey }) {
                    back[idx] = before
                    apply(back)
                }
                if let onFailure { onFailure(error) } else { Self.reportWriteFailure(error) }
                return false
            }
        }
    }

    /// Marks a to-do seen (Got It, or opening it: #5707, docs/assistant/todo-status-sop.md "Seen") or, with `seen` false,
    /// takes the mark off (Undo). The list moves it at once (principle 7); the hub's mark takes the place of the local
    /// one, and a failure puts back the mark it had and throws. `after`: the moment that put it in Just finished, so the
    /// mark shown before the hub answers is not earlier than it on a clock behind the hub's. Only the mark is taken from
    /// the answer: the list's own fields (its ask) are not in it.
    func setSeen(id: String, _ seen: Bool, after: Date = .distantPast, api injected: APIClient? = nil) async throws {
        guard let api = client(for: id, injected) else { throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]")) }
        let targetGeneration = generation
        let owner = injected?.managerID ?? byID[id]?.manager
        let before = itemNow(id, manager: owner)?.seenAt
        markSeen(id, seen ? max(Date(), after) : nil, manager: owner)
        do {
            let res = try await api.setTodoSeen(id: id, seen: seen)
            guard generation == targetGeneration else { return }
            markSeen(id, res.seenAt, manager: owner)
        } catch {
            if generation == targetGeneration { markSeen(id, before, manager: owner) }
            throw error
        }
    }

    /// Sets to-do `id`'s seen mark in the list; a read already in flight cannot put the old one back.
    private func markSeen(_ id: String, _ at: Date?, manager: String? = nil) {
        let targetKey = scopedKey(id: id, manager: manager)
        guard let idx = todos.firstIndex(where: { scopedKey(id: $0.id, manager: $0.manager) == targetKey }) else { return }
        noteMutation(for: id, manager: manager)
        var updated = todos
        updated[idx].seenAt = at
        apply(updated)
    }

    /// Sets to-do `id`'s Later in the list, as the hub just answered it; a read already in flight cannot put the old one back.
    func markLater(_ id: String, _ later: DecisionLater?, manager: String? = nil) {
        let targetKey = scopedKey(id: id, manager: manager)
        guard let idx = todos.firstIndex(where: { scopedKey(id: $0.id, manager: $0.manager) == targetKey }) else { return }
        noteMutation(for: id, manager: manager)
        var updated = todos
        updated[idx].decisionLater = later
        apply(updated)
    }

    func delete(id: String, api injected: APIClient? = nil) async throws {
        guard let api = client(for: id, injected) else { throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]")) }
        let targetGeneration = generation
        let owner = injected?.managerID ?? byID[id]?.manager
        try await api.deleteTodo(id: id)
        guard generation == targetGeneration else { return }
        let targetKey = scopedKey(id: id, manager: owner)
        noteMutation(for: id, manager: owner)
        var updated = todos
        updated.removeAll { scopedKey(id: $0.id, manager: $0.manager) == targetKey }
        apply(updated)
    }

    /// Someday on to-do `id`, back on `until` (nil: on no set day); `clearSomeday` brings it back now (#10226,
    /// docs/assistant/todos.md "Restores and Someday"). Waits for the hub; the row's view follows with the read that
    /// confirms it. Only for a hub that lists `todo_view` (an older one answers 404).
    func setSomeday(id: String, until: Date?, api injected: APIClient? = nil) async throws {
        guard let api = client(for: id, injected) else { throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]")) }
        try await confirmed(id, api: api) { try await $0.setSomeday(id: id, until: until) }
    }

    func clearSomeday(id: String, api injected: APIClient? = nil) async throws {
        guard let api = client(for: id, injected) else { throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]")) }
        try await confirmed(id, api: api) { try await $0.clearSomeday(id: id) }
    }

    /// Applies a write's returned to-do immediately, then confirms it with the same list read as other confirmed writes.
    func applyConfirmed(_ result: TodoItem, api: APIClient) async throws {
        try await confirmed(result.id, api: api) { _ in result }
    }

    /// Restore on an inactive to-do: the hub's, so every device sees it (the app's own rules keep theirs on the device,
    /// `TodoRestores`, for hubs without `todo_view`).
    func restore(id: String, api injected: APIClient? = nil) async throws {
        guard let api = client(for: id, injected) else { throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]")) }
        try await confirmed(id, api: api) { try await $0.restore(id: id) }
    }

    /// A write whose answer is the to-do: it takes the row's place (keeping the list's stamp), and the list is read again
    /// for the view, which the answer does not carry.
    private func confirmed(_ id: String, api: APIClient, _ write: (APIClient) async throws -> TodoItem) async throws {
        let targetGeneration = generation
        let owner = api.managerID ?? byID[id]?.manager
        let res = try await stamped(write(api), as: owner)
        guard generation == targetGeneration else { return }
        let targetKey = scopedKey(id: id, manager: res.manager)
        noteMutation(for: id, manager: res.manager)
        var updated = todos
        if let idx = updated.firstIndex(where: { scopedKey(id: $0.id, manager: $0.manager) == targetKey }) {
            updated[idx] = res
        } else {
            updated.insert(res, at: 0)
        }
        apply(updated)
        await confirmWrite(api: api)
    }

    /// One of the list's writes held on the device (`TodoOutbox`), sent with its op id through the to-do's own assistant
    /// (`manager`, its stamp when the list no longer has it; a new one's, the assistant it is made for). Its answer takes
    /// the row's place, and the list is read again for the view. Answers the new to-do's id for a create.
    /// `answered`: told as the hub answers, before the row is put in its place, with the new to-do's id and how many reads
    /// had begun: the outbox keeps it on disk as answered (never sent again), and lets it go once a later read lands.
    func write(_ write: TodoOutbox.Write, todo id: String, manager stamp: String?, opID: UUID,
               answered: @MainActor (TodoOutbox.Answer) -> Void = { _ in }, api injected: APIClient? = nil) async throws -> TodoWritten {
        let owner = stamp ?? byID[id]?.manager
        guard let api = (injected ?? AppModel.shared.api)?.manager(managers.naming(owner)) else {
            throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]"))
        }
        let targetGeneration = generation
        var created: String?
        var delivered: String?
        switch write {
        case .done(let done):
            let reply = try await api.setTodoDoneReply(id: id, done: done, opID: opID)
            let res = stamped(reply.todo, as: owner)
            answered(.init(read: readsBegun))
            guard generation == targetGeneration else { return TodoWritten(delivered: delivered) }
            replace(res)
            // closed while its Agent still runs something (#25811): say so, with View and Undo
            if done, let work = reply.stillRunning {
                StillRunningNotice.show(work, title: res.title, todoID: id, passed: false, group: AppModel.shared.hub?.group ?? "")
            }
        case .someday(let on):
            let res = try await stamped(on ? api.setSomeday(id: id, until: nil, opID: opID) : api.clearSomeday(id: id, opID: opID),
                                        as: owner)
            answered(.init(read: readsBegun))
            guard generation == targetGeneration else { return TodoWritten(delivered: delivered) }
            replace(res)
        case .delete:
            do {
                try await api.deleteTodo(id: id, opID: opID)
            } catch where TodoNotThere.deleted(error) {
                // Gone already (deleted on another device, or a repeat whose first answer was lost): what this one asked for.
            }
            answered(.init(read: readsBegun))
            guard generation == targetGeneration else { return TodoWritten(delivered: delivered) }
            let targetKey = scopedKey(id: id, manager: owner)
            noteMutation(for: id, manager: owner)
            apply(todos.filter { scopedKey(id: $0.id, manager: $0.manager) != targetKey })
        case .create(let title, let notes, let dueAt, let dueDate, let project):
            let res = try await stamped(api.createTodo(title: title, notes: notes, dueAt: dueAt, dueDate: dueDate, project: project,
                                                       opID: opID), as: stamp)
            // Before its row is put in: the one recount that follows sees the hub's row and no longer the drawn one.
            answered(.init(created: res.id, read: readsBegun))
            guard generation == targetGeneration else { return TodoWritten(created: res.id) }
            created = res.id
            replace(res)
        case .answer(let a):
            delivered = try await answer(a, todo: id, opID: opID, api: api)
            answered(.init(read: readsBegun))
            guard generation == targetGeneration else { return TodoWritten(delivered: delivered) }
        }
        await confirmWrite(api: api)
        return TodoWritten(created: created, delivered: delivered)
    }

    /// An answer to one of to-do `id`'s own asks (#10465; proposal 3.7): through the asks route while the hub lists
    /// `todo_asks`, else today's accept route (a decision, by its round) or retry route. A manager that reconnected at an
    /// older version answers the asks route 404 or 405 without the route's codes (`TodoAskRefusal.routeMissing`): today's
    /// routes then, which take no op id. A step's ask lifted onto its parent's row goes to the asks route on the parent,
    /// which names it, and to today's routes on the step itself. The view that shows it comes with the read after it.
    /// Returns the asks route's `delivered` (#25289): "pending" while the answer is recorded and on its way to the Agent,
    /// "none" when the supervisor has it instead; nil from today's routes, which say neither.
    @discardableResult
    private func answer(_ a: TodoOutbox.AskAnswer, todo id: String, opID: UUID, api: APIClient) async throws -> String? {
        if v1.features().asks, !a.ask.isEmpty {
            do {
                // What a closed task's Agent still runs comes back from the routes that close it (PATCH done, the
                // accept route), not from this one (#25811)
                return try await api.answerAsk(todo: id, ask: a.ask, a.body, opID: opID).delivered
            } catch where TodoAskRefusal.routeMissing(error) {}
        }
        let target = a.step ?? id
        if a.kind == OwnerAskKind.retry {
            _ = try await api.retryTodo(target)
            return nil
        }
        guard let round = a.round else {
            // No round to answer by (an ask from a newer manager the accept route cannot name): nothing went.
            throw APIError(status: 409, message: String(localized: "Already handled"), fields: ["code": TodoAskRefusal.stale])
        }
        let work = try await api.acceptTodo(target, askedAt: round, option: a.option, response: a.response)
        // it passed it while its Agent still runs something (#25811): the hub says so only then
        if let work {
            StillRunningNotice.show(work, title: byID[target]?.title ?? "", todoID: target, passed: true, group: AppModel.shared.hub?.group ?? "")
        }
        return nil
    }

    /// A fixed answer from the Needs You tray ("You Decide", …) to to-do `id`'s decision asked at `round`, which is not
    /// held: through the asks route with an op id of its own while the hub lists `todo_asks` and the view names the
    /// decision, else (or where the manager lacks the route) today's accept route.
    func respond(todo id: String, round: String, response: String, api injected: APIClient? = nil) async throws {
        guard let api = (injected ?? AppModel.shared.api)?.manager(managers.naming(byID[id]?.manager)) else {
            throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]"))
        }
        let ask = askID(todo: id, round: round)
        if v1.features().asks, !ask.isEmpty {
            do {
                _ = try await api.answerAsk(todo: id, ask: ask, TodoAskAnswer(response: response), opID: UUID())
                return
            } catch where TodoAskRefusal.routeMissing(error) {}
        }
        try await api.acceptTodo(id, askedAt: round, response: response)
    }

    /// Where to-do `todo`'s decision asked at `round` takes an answer in the owner's own words (#24485): the decision
    /// its view lists, else its routed conversation, else (while the hub lists `todo_asks`) the round's own ask; nil:
    /// none, and Other… opens the to-do as before.
    func replyTarget(todo: TodoItem, round: String) -> DecisionReplies.Target? {
        DecisionReplies.target(viewAsk: askID(todo: todo.id, round: round), origin: todo.origin, round: round,
                               asks: v1.features().asks)
    }

    /// A decision answered in the owner's own words (#24485): through the asks route with `text`, or the routed
    /// conversation with its round, either with `opID`. True when it reached the Agent; false: recorded, and the
    /// to-do's supervisor passes it on (`delivered: none`).
    func answerInWords(todo id: String, round: String, _ target: DecisionReplies.Target, text: String, opID: UUID,
                       api injected: APIClient? = nil) async throws -> Bool {
        guard let api = (injected ?? AppModel.shared.api)?.manager(managers.naming(byID[id]?.manager)) else {
            throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]"))
        }
        switch target {
        case .ask(let ask):
            return try await api.answerAsk(todo: id, ask: ask, TodoAskAnswer(text: text), opID: opID).delivered != "none"
        case .conversation(let conversation):
            _ = try await api.route(conversation: conversation, todoID: id, text: text, askedAt: round, opID: opID)
            return true
        }
    }

    /// `item` in its row's place, a new one first; a read already in flight cannot put the old one back.
    private func replace(_ item: TodoItem) {
        let targetKey = scopedKey(id: item.id, manager: item.manager)
        noteMutation(for: item.id, manager: item.manager)
        var updated = todos
        if let idx = updated.firstIndex(where: { scopedKey(id: $0.id, manager: $0.manager) == targetKey }) {
            updated[idx] = item
        } else {
            updated.insert(item, at: 0)
        }
        apply(updated)
    }

    func linkAgent(todoID: String, machineID: String, sessionID: String, api injected: APIClient? = nil) async throws {
        guard let api = client(for: todoID, injected) else { throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]")) }
        let targetGeneration = generation
        do {
            try await api.linkTodoAgent(todoID: todoID, machineID: machineID, sessionID: sessionID)
        } catch {
            if generation == targetGeneration {
                await confirmWrite(api: api)
            }
            throw error
        }
        if generation == targetGeneration {
            await confirmWrite(api: api)
        }
    }

    func unlinkAgent(todoID: String, machineID: String, sessionID: String, api injected: APIClient? = nil) async throws {
        guard let api = client(for: todoID, injected) else { throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]")) }
        let targetGeneration = generation
        do {
            try await api.unlinkTodoAgent(todoID: todoID, machineID: machineID, sessionID: sessionID)
        } catch {
            if generation == targetGeneration {
                await confirmWrite(api: api)
            }
            throw error
        }
        if generation == targetGeneration {
            await confirmWrite(api: api)
        }
    }

    /// Membership changes immediately; the hub then supplies the authoritative Agent attachments.
    @discardableResult
    func setSpace(todoID: String, space: TodoItem.Space, linked: Bool, api injected: APIClient? = nil) async throws -> Bool {
        guard !changingSpaces else { throw APIError(status: 409, message: String(localized: "Updating projects. Try again in a moment.")) }
        guard let api = client(for: todoID, injected) else { throw APIError(status: 0, message: String(localized: "Not connected to a hub [Todo Store 04f822]")) }
        let owner = injected?.managerID ?? byID[todoID]?.manager
        let targetGeneration = generation
        changingSpaces = true
        defer { if generation == targetGeneration { changingSpaces = false } }
        noteMutation(for: todoID, manager: owner)
        let original = todos
        let via = "\(space.machineID)/\(space.space)"
        var optimistic = todos
        for index in optimistic.indices {
            guard linked || optimistic[index].id == todoID else { continue }
            optimistic[index].spaces?.removeAll { $0.machineID == space.machineID && $0.space == space.space }
            if !linked || optimistic[index].id != todoID {
                optimistic[index].agents.removeAll { $0.source == "space" && $0.via == via }
            }
            if linked && optimistic[index].id == todoID {
                optimistic[index].spaces = (optimistic[index].spaces ?? []) + [space]
            }
        }
        apply(optimistic)
        do {
            if linked {
                try await api.linkTodoSpace(todoID: todoID, machineID: space.machineID, space: space.space)
            } else {
                try await api.unlinkTodoSpace(todoID: todoID, machineID: space.machineID, space: space.space)
            }
            guard generation == targetGeneration else { return true }
            await confirmWrite(api: api)
            return true
        } catch {
            guard generation == targetGeneration else { throw error }
            noteMutation(for: todoID, manager: owner)
            apply(original)
            if TodosLogic.isLegacySpacesRoute(error) {
                spacesSupported = false
                let upgrade = APIError(status: 404, message: String(localized: "This hub can't attach a whole group yet. Update the hub and try again."))
                self.error = upgrade.message
                throw upgrade
            }
            let message = error.shown
            self.error = message
            await confirmWrite(api: api)
            guard generation == targetGeneration else { throw error }
            self.error = message
            throw error
        }
    }

    func link(_ target: TodoLinkTarget, to todoID: String, api: APIClient? = nil) async throws {
        switch target {
        case .space(let project):
            try await setSpace(todoID: todoID, space: project, linked: true, api: api)
        case .agent(let machine, let session, _):
            try await linkAgent(todoID: todoID, machineID: machine, sessionID: session, api: api)
        }
    }

    func unlink(_ target: TodoLinkTarget, from todoID: String, api: APIClient? = nil) async throws {
        switch target {
        case .space(let project):
            try await setSpace(todoID: todoID, space: project, linked: false, api: api)
        case .agent(let machine, let session, _):
            try await unlinkAgent(todoID: todoID, machineID: machine, sessionID: session, api: api)
        }
    }

    /// Creation failure throws; a later link failure returns a message that preserves the created todo.
    func createAndLink(title: String, target: TodoLinkTarget, owner: Owner = .current, api: APIClient? = nil) async throws -> String? {
        if target.isSpace && changingSpaces {
            throw APIError(status: 409, message: String(localized: "Updating projects. Try again in a moment."))
        }
        let targetGeneration = generation
        let created = try await create(title: title, owner: owner, api: api)
        guard generation == targetGeneration else { return nil }
        do {
            try await link(target, to: created.id, api: api)
            return nil
        } catch {
            return TodosLogic.createdLinkFailure(error, isSpace: target.isSpace)
        }
    }
}

/// What the V1 list draws besides the rows, kept on disk beside them (`TodoStore.viewStateName`, written only while V1
/// is on): a launch draws the list filed as the hub filed it, with its numbers, before the first read.
nonisolated struct TodoViewCache: Codable, Equatable, Sendable {
    var views: [String: TodoSummary] = [:]
    var counts: TodoCounts?
    var places: TodoPlaces?
    /// The numbers and places the pages showed (`TodoCountsSource`, the current assistant's), drawn in the first frame.
    var shownCounts: TodoCounts?
    var shownPlaces: [TodoPlace]?
    /// When the hub last answered a read of the list (`TodoStore.readAt`).
    var readAt: Date?
}

/// Shared per-update index of `TodoStore.todos`, built once on list change so action bars, question docks, handoff
/// cards, and subtask rollups never repeat O(N) scans or full sorts per view render.
nonisolated struct TodoIndex: Sendable {
    var todos: [TodoItem] = []
    var byID: [String: TodoItem] = [:]
    var byIDList: [String: [TodoItem]] = [:]
    var byScopedKey: [TodoStore.ScopedTodoKey: TodoItem] = [:]
    var sortedNewestFirst: [TodoItem] = []
    var byOrigin: [String: [TodoItem]] = [:]
    var byConversation: [String: [TodoItem]] = [:]
    var openOrFailedByConversation: [String: [TodoItem]] = [:]
    var openOrFailedAll: [TodoItem] = []
    var conversationActiveAgents: [String: [TodoAgentsRef]] = [:]
    var childrenByParent: [String: [TodoItem]] = [:]
    var scopedChildrenByParent: [TodoStore.ScopedTodoKey: [TodoItem]] = [:]
    var activeOriginAgentKeys: Set<String> = []
    var manualTodoIDs: Set<String> = []
    var hasSupersededCandidate = false

    nonisolated static func canonicalManager(_ manager: String?, scope: AssistantScope?) -> String {
        if let scope { return scope.owner(manager) }
        let trimmed = manager?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        return trimmed.isEmpty ? ManagerRoster.assistant : trimmed
    }

    init(_ list: [TodoItem] = [], scope: AssistantScope? = nil) {
        todos = list
        var map: [String: TodoItem] = [:]
        map.reserveCapacity(list.count)
        var listMap: [String: [TodoItem]] = [:]
        listMap.reserveCapacity(list.count)
        var scopedMap: [TodoStore.ScopedTodoKey: TodoItem] = [:]
        scopedMap.reserveCapacity(list.count)
        for todo in list {
            let mgr = Self.canonicalManager(todo.manager, scope: scope)
            let scoped = TodoStore.ScopedTodoKey(manager: mgr, id: todo.id)
            if scopedMap[scoped] == nil { scopedMap[scoped] = todo }
            listMap[todo.id, default: []].append(todo)
            if let existing = map[todo.id], let scope {
                if scope.has(todo.manager) || !scope.has(existing.manager) {
                    map[todo.id] = todo
                }
            } else {
                map[todo.id] = todo
            }
            if todo.failedToStart { hasSupersededCandidate = true }
            let parent = todo.partOf?.trimmingCharacters(in: .whitespaces) ?? ""
            if !parent.isEmpty, parent != todo.id {
                childrenByParent[parent, default: []].append(todo)
                scopedChildrenByParent[TodoStore.ScopedTodoKey(manager: mgr, id: parent), default: []].append(todo)
            }
            if (todo.origin ?? "").isEmpty {
                manualTodoIDs.insert(todo.id)
            } else if todo.doneAt == nil {
                for agent in todo.activeAgents {
                    activeOriginAgentKeys.insert("\(agent.machineID)/\(agent.sessionID)")
                }
            }
        }
        byID = map
        byIDList = listMap
        byScopedKey = scopedMap
        sortedNewestFirst = list.sorted { ($0.createdAt ?? .distantPast, $0.id) > ($1.createdAt ?? .distantPast, $1.id) }
        for todo in sortedNewestFirst {
            let isOpenOrFailed = todo.doneAt == nil || todo.failedToStart
            if isOpenOrFailed { openOrFailedAll.append(todo) }
            let origin = todo.origin ?? ""
            let active = todo.activeAgents
            let agents = active.isEmpty ? nil : TodoAgentsRef(todoID: todo.id, title: todo.title, agents: active)
            if !origin.isEmpty {
                byOrigin[origin, default: []].append(todo)
                byConversation[origin, default: []].append(todo)
                if isOpenOrFailed { openOrFailedByConversation[origin, default: []].append(todo) }
                if let agents { conversationActiveAgents[origin, default: []].append(agents) }
            }
            let supervisor = todo.supervision?.supervisor ?? ""
            if !supervisor.isEmpty, supervisor != origin {
                byConversation[supervisor, default: []].append(todo)
                if isOpenOrFailed { openOrFailedByConversation[supervisor, default: []].append(todo) }
                if let agents { conversationActiveAgents[supervisor, default: []].append(agents) }
            }
        }
    }

    /// Resolves a to-do strictly within `(canonicalManager, id)` scope so same-ID tasks across managers stay isolated.
    func item(_ id: String, manager: String?, scope: AssistantScope? = nil) -> TodoItem? {
        guard let rows = byIDList[id] else { return nil }
        let target = Self.canonicalManager(manager, scope: scope)
        return rows.first { Self.canonicalManager($0.manager, scope: scope) == target }
    }

    /// Cycle-safe breadth-first walk of all `part_of` descendants of `rootID` strictly within `(manager, id)` scope.
    func descendants(of rootID: String, manager: String?, scope: AssistantScope? = nil) -> [TodoItem] {
        let target = Self.canonicalManager(manager, scope: scope)
        let rootKey = TodoStore.ScopedTodoKey(manager: target, id: rootID)
        guard let direct = scopedChildrenByParent[rootKey], !direct.isEmpty else { return [] }
        var result: [TodoItem] = []
        var seen: Set<String> = [rootID]
        var queue = direct
        var head = 0
        while head < queue.count {
            let child = queue[head]
            head += 1
            guard seen.insert(child.id).inserted else { continue }
            result.append(child)
            let childKey = TodoStore.ScopedTodoKey(manager: target, id: child.id)
            if let more = scopedChildrenByParent[childKey], !more.isEmpty {
                queue.append(contentsOf: more)
            }
        }
        return result
    }

    /// Cycle-safe breadth-first walk of all `part_of` descendants of `rootID`.
    func descendants(of rootID: String) -> [TodoItem] {
        guard let direct = childrenByParent[rootID], !direct.isEmpty else { return [] }
        var result: [TodoItem] = []
        var seen: Set<String> = [rootID]
        var queue = direct
        var head = 0
        while head < queue.count {
            let child = queue[head]
            head += 1
            guard seen.insert(child.id).inserted else { continue }
            result.append(child)
            if let more = childrenByParent[child.id], !more.isEmpty {
                queue.append(contentsOf: more)
            }
        }
        return result
    }
}

@Observable final class TodoItemCell {
    var value: TodoItem?
    init(_ value: TodoItem?) { self.value = value }
}

@Observable final class TodoSummaryCell {
    var value: TodoSummary?
    init(_ value: TodoSummary?) { self.value = value }
}

@Observable final class TodoSupersededCell {
    var value: TodoSupersededInfo?
    init(_ value: TodoSupersededInfo?) { self.value = value }
}

@Observable final class TodoItemsCell {
    var value: [TodoItem]
    init(_ value: [TodoItem]) { self.value = value }
}

@Observable final class TodoIDSetCell {
    var value: Set<String>
    init(_ value: Set<String>) { self.value = value }
}

nonisolated struct TodoAgentsRef: Equatable, Sendable {
    var todoID: String
    var title: String
    var agents: [TodoItem.Agent]
}

@Observable final class TodoAgentsRefsCell {
    var value: [TodoAgentsRef]
    init(_ value: [TodoAgentsRef]) { self.value = value }
}

@Observable final class TodoLookupStateCell {
    var value: TodoStore.TodoLookupState
    init(_ value: TodoStore.TodoLookupState) { self.value = value }
}

@Observable final class TodoBoolCell {
    var value: Bool
    init(_ value: Bool) { self.value = value }
}
