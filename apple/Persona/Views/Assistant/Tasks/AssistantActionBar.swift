import PersonaKit
import PersonaWire
import SwiftUI

// The row above the assistant's composer on iPhone, iPad and Mac (#3393, docs/assistant/unified-entry.md "Needs you and In
// progress: each thing once"): two entries, Needs You and In Progress, each thing in exactly one of them, and Finished
// while the conversation has tasks that finished in the last 24 hours (#10922). The split is
// `AssistantEntries`, a port of the web's `assistantEntries` (web/src/lib/assistant-entries.ts, Android's
// AssistantEntries.kt, #3387) replaying the shared fixture spec/fixtures/entries/cases.json. Each entry opens a tray above
// the bar, one at a time; the entries are drawn as the old dock's capsules (`DockCapsule`), so the bar is as low. What
// Persona told you (silent and held notifications included) is the Inbox's History tab (#22964), not an entry here: the
// bar holds only what needs you or is under way.

/// One of the bar's entries, and the tray it opens. To Verify, Waiting (parked) and Persona Reviewing appear while
/// they have rows (or their tray is open); Finished appears on the bar only while its tray is open (reachable from any
/// open tray header); Summary, last, while the conversation has a progress summary the hub pins (#25535, `SummaryCard`).
nonisolated enum ActionTray: String, CaseIterable, Identifiable, Sendable {
    case needsYou = "needs-you", running, verify, parked, review, finished, summary

    var id: String { rawValue }
}

/// A card's request to open a tray over a conversation's composer (`TasksStore.trayRequest`): the Today card's
/// "N tasks in progress" opens In Progress, the one way to the list of running work (the card audit's S16).
nonisolated struct TrayRequest: Equatable, Sendable {
    var conversation: String
    var tray: ActionTray
    /// A second request for the same tray is a new one.
    var id = UUID()
}

/// Which entry each task, Agent, plan and message card goes to (#3387). A port of the web's `assistantEntries`; a change
/// to the rule changes all three platforms and the shared fixture.
nonisolated enum AssistantEntries {
    /// A task's status as the web's `todoStatus` reads it (first that holds wins).
    enum Status: String, Sendable {
        case done, needsYou = "needs_you", interrupted, usageLimit = "usage_limit", unread, working, waiting
        case followUp = "follow_up", notStarted = "not_started", failed

        /// Where it sorts (the web's `TODO_STATUS_RANK`): what the user must act on first.
        var rank: Double {
            switch self {
            case .needsYou: 0
            case .interrupted: 1
            case .usageLimit: 1.5
            case .failed: 3
            case .working: 4
            case .waiting: 4.5
            case .notStarted: 5
            case .unread: 6
            case .followUp: 7
            case .done: 8
            }
        }

        /// The app's task state for the row's mark.
        var taskState: TaskState {
            switch self {
            case .done: .done
            case .needsYou: .needsYou
            case .interrupted, .usageLimit, .followUp: .followup
            case .unread: .unread
            case .working: .working
            case .waiting: .waiting
            case .notStarted: .notStarted
            case .failed: .failed
            }
        }
    }

    enum Row: Equatable, Sendable, Identifiable {
        /// A task: its status and how many agents its row carries (they are never rows of their own).
        case task(id: String, status: Status, agents: Int)
        /// An Agent that belongs to no task (the main conversation's only).
        case agent(DockAgent)
        /// A plan waiting for Start, one row whatever its task count.
        case plan(id: String)
        /// A message card waiting for Send: its feed item, and the inbox item the reply goes to.
        case message(feedID: String, itemID: String)

        /// The fixture's row key.
        var id: String {
            switch self {
            case .task(let id, _, _): "task:" + id
            case .agent(let a): "agent:\(a.key.machineID)/\(a.key.sessionID)"
            case .plan(let id): "plan:" + id
            case .message(let feedID, _): "message:" + feedID
            }
        }
    }

    /// A task the conversation handed out that finished in the last 24 hours (Finished, #10922): `fresh` while the
    /// owner has not opened it since it finished (the To-dos page's Just Finished), so it is drawn as new; seeing it
    /// changes only that. `at`: when it finished (`TodoTriageLogic.finishedAt`).
    struct Finished: Equatable, Sendable, Identifiable {
        var row: Row
        var fresh: Bool
        var at: Date

        var id: String { row.id }
    }

    struct Result: Equatable, Sendable {
        var needsYou: [Row] = []
        /// Completed tasks accepted by their supervisor awaiting optional owner verification (`user_check`): shown in
        /// their own calm To Verify bucket instead of inflating urgent blue Needs You (#23511, parity with Web).
        var verify: [Row] = []
        /// Active execution rows only (live running/waiting/unread/usage_limit/starting/background-work tasks and manual Agents).
        var running: [Row] = []
        /// Folded non-active backlog tasks (not started, queued without active Agent, 48h+ inactive/shelved), never counted in running.
        var backlog: [Row] = []
        /// Open tasks with no progress for 48 hours and nothing running (subset of `backlog`, retained for fixture parity).
        var shelved: [Row] = []
        /// Externally waiting or parked tasks with no active Agent running.
        var parked: [Row] = []
        /// Tasks awaiting their supervisor's automatic review with nothing running or asking.
        var review: [Row] = []
        /// Handed-out tasks that finished in the last 24 hours (`TodoTriageLogic.justDone`, the To-dos page's Just
        /// Finished window), seen or not, newest finished first: the Finished entry (#10922). How a task ended is told
        /// here, not by a card in the chat (#8237). Not open work: its count is its rows. Until #10922 only the unseen
        /// ones were listed, as a group under In Progress that went as soon as one was opened.
        var finished: [Finished] = []
        /// To-do IDs with no Agent up whose dispatch is still in flight (#7552). Their status and open rank stay notStarted.
        var starting: Set<String> = []
        var placementWaits: [String: String] = [:]
    }

    /// A task's status, failed too when only its plan says the start failed (a hub from before #1077): the web's
    /// `entryStatus` over `todoStatus`.
    static func status(_ todo: TodoItem, lookup: TodosLogic.SessionLookup?, plans: [String: TaskPlan], view: TodoSummary? = nil) -> Status {
        let st = todoStatus(todo, lookup: lookup, view: view)
        guard st == .notStarted, todo.agents.isEmpty, let plan = todo.planID.flatMap({ plans[$0] }),
              let task = plan.tasks.first(where: { $0.todoID == todo.id }), !task.isCoveredOrSkipped,
              let error = task.error, !error.isEmpty else { return st }
        return .failed
    }

    /// Whether an Agent is being started for a to-do with none up yet (#7552): the web's `startInFlight`.
    static func startInFlight(_ todo: TodoItem, plans: [String: TaskPlan]) -> Bool {
        if todo.doneAt != nil || todo.failedToStart { return false }
        if todo.agents.isEmpty, let plan = todo.planID.flatMap({ plans[$0] }),
           let task = plan.tasks.first(where: { $0.todoID == todo.id }),
           task.isCoveredOrSkipped || !(task.error ?? "").isEmpty { return false }
        if todo.planID != nil { return true }
        return plans.values.contains { plan in
            plan.state != .dismissed && plan.tasks.contains { $0.todoID == todo.id && ($0.error ?? "").isEmpty && !$0.isCoveredOrSkipped }
        }
    }

    /// What a task row says from a hub that does not send the task's status: what its Agents are at, or the review it waits
    /// for when that does not say.
    static func agentsWord(_ todo: TodoItem, _ status: Status, lead: Session?, starting: Bool, now: Date) -> String {
        if status == .interrupted {
            return TurnErrorReason.invalid(lead) ? String(localized: "Invalid conversation") : String(localized: "Interrupted [Chat Layout]")
        }
        if status == .usageLimit { return String(localized: "Usage Limit") }
        if saysSupervisorReview(todo, status: status, now: now) { return ReviewBadge.supervisorReview }
        let resting = status == .followUp || status == .unread || status == .notStarted
        if resting, todo.reviewState == .pendingReview || todo.reviewState == .needsUser, let badge = todo.reviewBadge { return badge.label }
        return status == .notStarted && !starting ? status.taskState.todoLabel : status.taskState.label
    }

    /// What a task row's mark is drawn for: its Agents' own state, but at work where the hub says the task is (work outside
    /// the app, a start its supervisor recovers) and no Agent of it says more. A review under way is not work to spin for.
    static func markStatus(_ todo: TodoItem, _ status: Status, hub: CoreTaskStatus?) -> Status {
        let quiet = status == .notStarted || status == .followUp
        return quiet && hub?.phase == .working && todo.reviewState != .pendingReview ? .working : status
    }

    static func todoStatus(_ todo: TodoItem, lookup: TodosLogic.SessionLookup?, view: TodoSummary? = nil) -> Status {
        if todo.failedToStart { return .failed }
        if todo.doneAt != nil { return .done }
        let active = todo.activeAgents
        if active.isEmpty {
            if !todo.isCancelled, let step = view?.activeStepTaskState {
                return step == .working ? .working : .waiting
            }
            return .notStarted
        }
        var interrupted = false, limit = false, unread = false, working = false, waiting = false
        for a in active {
            if let e = a.startError, !e.isEmpty { continue } // a failed start counts as stopped
            // Where each Agent stands is its five-phase view (`Session.agentView`): an error stops the task, a usage
            // limit says so, a finished turn nobody saw is unread.
            guard let s = lookup?(a.machineID, a.sessionID) else { continue }
            let view = s.agentView
            switch view.phase {
            case .needsYou: return .needsYou
            case .error:
                // A usage limit says so; an invalid turn stops the task; a replacement of several that will be woken
                // again only waits (a transient error).
                if case .usageLimit = view.reason { limit = true }
                else if TurnErrorReason.invalid(s) { interrupted = true }
                else if active.count > 1, s.waitsToBeWoken { waiting = true }
                else { interrupted = true }
            case .working:
                if s.waitsToBeWoken { waiting = true } else { working = true }
            case .done:
                if active.count > 1, s.waitsToBeWoken { waiting = true }
                else if view.isUnseen { unread = true }
                else if s.waitsToBeWoken { waiting = true }
            case .idle, .unknown:
                if s.waitsToBeWoken { waiting = true } else if s.starting == true { working = true }
            }
        }
        if interrupted, !working, !waiting, todo.supervision?.state != "parked" { return .interrupted }
        if limit { return .usageLimit }
        if unread { return .unread }
        if working { return .working }
        if waiting { return .waiting }
        return .followUp
    }

    /// A task's status when some of its Agents ask under another task (`own`: its status from its own Agents alone): it
    /// does not wait on the user for them, so a Needs You that only those bring is the task at work instead (the web's
    /// `withNeeds`).
    static func withNeeds(_ all: Status, own: Status) -> Status {
        all == .needsYou && own != .needsYou ? (own == .notStarted ? .working : own) : all
    }

    /// The open ask, as the web reads it (`openAsk`): one with a verdict and a time.
    static func openAsk(_ todo: TodoItem) -> TodoAsk? {
        guard let a = todo.ask, !(a.verdict ?? "").isEmpty, !a.askedAt.isEmpty else { return nil }
        return a
    }

    /// It waits for the user's review while nothing of it runs or asks (the web's `awaitsReview`): rank 2.
    static func rank(_ todo: TodoItem, _ status: Status) -> Double {
        // TaskState has no interrupted / usage-limit cases: keep the raw status's rest semantics instead of letting
        // their display-only follow-up mapping reclassify an active error as accepted or awaiting review (#5732).
        let resting = status == .followUp || status == .unread || status == .notStarted
        if resting || status == .usageLimit, todo.acceptedAtRest(status.taskState) { return 8 }
        if todo.waitsForOwner { return 0 }
        if resting, todo.deliveredAwaitingReview(status.taskState) { return 2 }
        return status.rank
    }

    /// Whether a Finished row is new. Seen clears that marker without filing a delivery that still awaits review (#5732).
    static func showsJustFinished(_ todo: TodoItem, _ triage: TodoTriage, now: Date) -> Bool {
        let completedAt: Date?
        switch triage.rule {
        case .closed: completedAt = todo.doneAt
        case .accepted: completedAt = todo.supervision?.latestReview?.at
        case .finishedUnseen: completedAt = TodoTriageLogic.finishedAt(todo, triage)
        default: completedAt = nil
        }
        guard let completedAt else { return false }
        return now.timeIntervalSince(completedAt) < 24 * 3600 && (todo.seenAt.map { $0 < completedAt } ?? true)
    }

    /// How long a task's review is its supervisor's alone (docs/assistant/unified-entry.md "Needs you and In progress"):
    /// past it the review is overdue and the task is the owner's, under Needs You. The web's `REVIEW_OVERDUE_MS`.
    static let reviewOverdueAfter: TimeInterval = 60 * 60

    /// The task waits for its supervisor's review, which is not the owner's to do yet (the web's `supervisorReviewing`):
    /// open, in `pending_review` for less than `reviewOverdueAfter`. False past that, and when the hub does not say since
    /// when (an older hub): the review is then the owner's, as it was. An open ask or an asking Agent is the owner's
    /// whatever this says. An owner hold its Agent reported that the supervisor has not read yet (#13191) is the
    /// supervisor's however old.
    static func supervisorReviewing(_ todo: TodoItem, now: Date) -> Bool {
        if todo.doneAt == nil, todo.delivery?.heldForSupervisor == true { return true }
        guard todo.doneAt == nil, todo.supervision?.state == "pending_review", let since = todo.supervision?.pendingSince else { return false }
        return now.timeIntervalSince(since) < reviewOverdueAfter
    }

    /// Whether an open `user_check` task carries an urgent owner decision or question rather than a calm verification.
    static func userCheckEscalates(_ todo: TodoItem) -> Bool {
        guard let ask = openAsk(todo) else { return false }
        let hasQuestions = !(ask.question ?? "").isEmpty || !(ask.options ?? []).isEmpty
        return hasQuestions || ask.outcome == "decide" || ask.outcome == "cannot"
    }

    /// Whether an open task awaits optional owner verification (`user_check`) with no urgent owner decision.
    static func isCalmUserCheck(_ todo: TodoItem) -> Bool {
        todo.doneAt == nil && todo.reviewState == .userCheck && !userCheckEscalates(todo)
    }

    /// The task waits for the user's decision or review (the web's `taskAwaitsDecision`): an open task's ask, or its
    /// supervisor's `needs_user` on an open task, or a `pending_review` that is the owner's: one waiting an hour or more,
    /// or one the hub gives no start for. A younger review is its supervisor's. Plain `user_check` tasks route to the
    /// calm `verify` bucket unless they carry an urgent owner decision (`userCheckEscalates`). A finished task never waits,
    /// whatever ask it still carries: the hub's To-dos triage files it with the finished ones, and its row here has
    /// nothing to answer (`TodoItem.openAsk` is nil once it is done), so it would keep the badge up for good (#12974).
    static func awaitsDecision(_ todo: TodoItem, now: Date) -> Bool {
        guard todo.doneAt == nil else { return false }
        if todo.reviewState == .userCheck { return userCheckEscalates(todo) }
        if openAsk(todo) != nil { return true }
        let state = todo.supervision?.state
        return state == "needs_user" || (state == "pending_review" && !supervisorReviewing(todo, now: now))
    }

    /// The main conversation names only a current owner question or acceptance, never a supervisor's pending review
    /// or a calm `user_check` verification (which lives in the calm `verify` bucket, #23511).
    /// Other conversations keep the legacy `awaitsDecision` rule above; Agents and To-dos are separate surfaces.
    static func directUserDecision(_ todo: TodoItem) -> Bool {
        guard todo.doneAt == nil else { return false }
        if todo.reviewState == .userCheck { return userCheckEscalates(todo) }
        if let ask = openAsk(todo) {
            let hasQuestions = !(ask.question ?? "").isEmpty || !(ask.options ?? []).isEmpty
            if hasQuestions || ask.outcome == "decide" || (ask.outcome ?? "").isEmpty || !(ask.whyOwner ?? "").isEmpty { return true }
        }
        return todo.reviewState == .needsUser
    }

    /// The task's row among the tasks in progress says its supervisor is reviewing it: nothing of it runs or asks, and
    /// the review is not the owner's (the web's `supervisorReview`).
    static func saysSupervisorReview(_ todo: TodoItem, status: Status, now: Date) -> Bool {
        let resting = status == .followUp || status == .unread || status == .notStarted
        return resting && !awaitsDecision(todo, now: now) && supervisorReviewing(todo, now: now)
    }

    /// The message card still waits for Send by the hub's fields alone: not sent, not filed (the web's `messageWaits`).
    static func messageWaits(_ item: FeedItem) -> Bool {
        item.kind == .message && item.ref != nil && item.sentAt == nil && item.filedAt == nil
    }

    /// Whether a task belongs to another conversation (neither originated here nor supervised here).
    static func isForeignToConversation(_ todo: TodoItem, conversation: String) -> Bool {
        let origin = todo.origin ?? ""
        let sup = todo.supervision?.supervisor ?? ""
        if origin == conversation || sup == conversation { return false }
        return !origin.isEmpty || !sup.isEmpty
    }

    /// Whether `todo.wait` describes an internal prerequisite handoff to another open to-do rather than an external wait.
    static func isInternalPrerequisiteHandoff(_ todo: TodoItem, byID: [String: TodoItem],
                                              todoOf: ((String) -> TodoItem?)? = nil) -> Bool {
        guard let wait = todo.wait, wait.kind == .todoHandoff else { return false }
        if let targetID = wait.handoffTodoId?.rawValue, !targetID.isEmpty, let target = byID[targetID] ?? todoOf?(targetID) {
            return target.doneAt == nil && !target.isCancelled
        }
        return (todo.after ?? []).contains { depID in
            guard let dep = byID[depID] ?? todoOf?(depID) else { return false }
            return dep.doneAt == nil && !dep.isCancelled
        }
    }

    /// Whether a non-deciding, non-parked task represents live execution rather than folded waiting/not-started backlog.
    static func isActiveExecutionRow(_ todo: TodoItem, status: Status, activeAgents: Int, hasBackgroundWork: Bool,
                                     reviewPending: Bool, starting: Bool, countsOpen: Bool, supervised: Bool) -> Bool {
        switch status {
        case .working, .waiting, .unread, .usageLimit:
            return true
        case .followUp, .needsYou, .interrupted:
            if activeAgents > 0 { return true }
        case .failed:
            if countsOpen && supervised { return true }
        case .notStarted, .done:
            break
        }
        return hasBackgroundWork || reviewPending || starting
    }

    /// Why each open to-do of a started plan waits to be placed on a computer, by its id.
    static func placementWaits(_ plans: [String: TaskPlan], todo: (String) -> TodoItem?) -> [String: String] {
        var waits: [String: String] = [:]
        for plan in plans.values where plan.state == .started {
            for task in plan.tasks {
                guard let id = task.todoID, let todo = todo(id), todo.doneAt == nil, todo.planID == nil || todo.planID == plan.id,
                      let reason = task.placementWait, !reason.isEmpty else { continue }
                waits[id] = reason
            }
        }
        return waits
    }

    /// The hub's view counts the task in Needs You, whatever it waits for: a command to approve, a turn the model broke off, a
    /// start that failed (the web's `hubNeedsYou` and `askedElsewhere`). A quiet task is its supervisor's, a step is on its
    /// waiting parent's row, and a view from before the card was answered, or whose card another task holds, counts nothing.
    static func hubNeedsYou(_ todo: TodoItem, view: TodoSummary?, status: Status, routed: Int, parentView: TodoSummary?) -> Bool {
        guard let view, view.section == .needsYou, !todo.quiet, !todo.isCancelled, todo.doneAt == nil || todo.failedToStart else { return false }
        if let parentView, parentView.section == .needsYou, parentView.steps != nil { return false }
        guard !todo.activeAgents.isEmpty else { return true }
        if view.reason == .interrupted { return status != .working && status != .waiting }
        let asks = view.asks ?? []
        return !(view.reason == .agentAsks && routed == 0 && status != .needsYou && !asks.isEmpty && asks.allSatisfy { $0.home == OwnerAskHome.run })
    }

    /// Splits a conversation's things into the two entries (the web's `assistantEntries`). `main`: the main
    /// conversation's id (it watches every task and the Agents opened by hand); `messageWaits`: whether a message card
    /// still waits for Send (the app adds the inbox's word and Later); `decisionHidden`: a decision put off with Later or
    /// taken out with Don't handle (the web's `deferred` and `dismissal_id`); `restored`: tasks brought back from shelved;
    /// `going`: the agents going on (`AppModel.goingAgents`), else read from `sessions`, which then must be every session.
    @MainActor static func split(conversation: String, main: String?, group: String = "", todos: [TodoItem], sessions: [Session],
                                 interactions: [Interaction], plans: [String: TaskPlan], feed: [FeedItem], now: Date = .now,
                                 restored: [String: Date] = [:], going: [DockAgent]? = nil,
                                 views: [String: TodoSummary] = [:],
                                 messageWaits: (FeedItem) -> Bool = AssistantEntries.messageWaits,
                                 decisionHidden: (TodoItem) -> Bool = { _ in false }, directUserOnly: Bool = false,
                                 taskRefDates: [String: Date]? = nil,
                                 precomputedSuperseded: Set<String>? = nil,
                                 precomputedManualTodos: Set<String>? = nil,
                                 precomputedTaskAgents: Set<SessionKey>? = nil,
                                 parentOf: ((String) -> String?)? = nil,
                                 todoOf: ((String) -> TodoItem?)? = nil,
                                 includeFinished: Bool = true) -> Result {
        let lookup = TodosLogic.makeSessionLookup(sessions)
        let isMain = !(main ?? "").isEmpty && main == conversation
        let directAttention = directUserOnly && isMain
        // A function, not a closure value: Swift 6.2.4 (Xcode 26.3) rejects capturing a closure value in the `listed`
        // closure below ("sending 'pair' risks causing data races").
        func pair(_ m: String, _ s: String) -> String { m + "/" + s }
        var asksOf: [String: [Interaction]] = [:], routedTo: [String: Int] = [:]
        for ix in interactions.sorted(by: { ($0.createdAt ?? .distantPast, $0.id) < ($1.createdAt ?? .distantPast, $1.id) }) {
            routedTo[pair(ix.machineID, ix.sessionID), default: 0] += 1
            if directAttention && !Supervision.directUserRequest(ix) { continue }
            asksOf[pair(ix.machineID, ix.sessionID), default: []].append(ix)
        }

        // The conversation's tasks (the web's `taskCardSlots`): the main conversation's every to-do, another's the ones it
        // dispatched, plus those its plans and feed name. `at` is when its card came: its plan's, else the to-do's; `slot`
        // is the web's slot id, `plan:<plan>:<index>` for a plan's task (its place in the plan), else `task:<to-do>`.
        var at: [String: Date] = [:], slot: [String: String] = [:]
        for plan in plans.values.sorted(by: { $0.id < $1.id }) where plan.conversation == conversation {
            for (index, t) in plan.tasks.enumerated() {
                if let id = t.todoID, at[id] == nil { at[id] = plan.createdAt ?? .distantPast; slot[id] = "plan:\(plan.id):\(index)" }
            }
        }
        let byID = Dictionary(todos.map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a })
        if let taskRefDates {
            for (id, date) in taskRefDates where at[id] == nil {
                at[id] = byID[id]?.createdAt ?? date
            }
        } else {
            for item in feed where [.task, .receipt, .review, .report].contains(item.kind) {
                if let id = item.ref, at[id] == nil { at[id] = byID[id]?.createdAt ?? item.at }
            }
        }
        // #28499: a task handed to this conversation for supervision belongs to its tray in every state, not only once
        // it waits for the owner; the origin keeps it too, as does the main conversation for every task.
        for todo in todos where (isMain || todo.origin == conversation || todo.supervision?.supervisor == conversation) && at[todo.id] == nil {
            at[todo.id] = todo.createdAt ?? .distantPast
        }

        // One home per request (docs/design/DESIGN_SYSTEM.md 4.8, the web's #7490): an Agent several of these tasks list
        // asks under one of them, the task the hub ties its session to (`Session.todo`) when it lists it, else the first
        // that lists it in the web's slot order (oldest card first, then slot id: one plan's tasks in the plan's order).
        // The others neither repeat its cards nor wait on the user for them.
        var home: [String: String] = [:]
        let slotOrder = todos.compactMap { t in at[t.id].map { (todo: t, at: $0, slot: slot[t.id] ?? "task:" + t.id) } }
            .sorted { ($0.at, $0.slot) < ($1.at, $1.slot) }
        for (todo, _, _) in slotOrder where todo.doneAt == nil {
            for a in todo.activeAgents {
                let k = pair(a.machineID, a.sessionID)
                if home[k] == nil || lookup(a.machineID, a.sessionID)?.todo?.id == todo.id { home[k] = todo.id }
            }
        }

        let placementWaits = placementWaits(plans) { byID[$0] }
        typealias Ranked = (row: Row, rank: Double, at: Date)
        typealias OpenEntry = (row: Row, todo: TodoItem, rank: Double, at: Date, active: Bool)
        /// The agents of the tasks listed as rows: folded into them, never rows of their own, whoever made the to-do.
        var folded = Set<String>()
        var asking: [(row: Row, first: Date?)] = []
        var deciding: [Ranked] = [], verifying: [Ranked] = [], openEntries: [OpenEntry] = [], shelvedEntries: [OpenEntry] = []
        var parkedEntries: [(row: Row, todo: TodoItem, at: Date)] = [], reviewEntries: [Ranked] = [], finished: [Finished] = []
        var starting: Set<String> = []
        // failed starts whose work is covered by a related active or finished to-do: closed, as the To-dos page has them (#3713, #21809)
        let superseded = precomputedSuperseded ?? TodoTriageLogic.supersededFailedStarts(todos, now: now, views: views)
        let activeSubtasks = TodosLogic.activeSubtaskStatuses(in: todos, lookup: lookup, views: views)
        for todo in todos {
            guard let when = at[todo.id] else { continue }
            let isSuperseded = superseded.contains(todo.id) || views[todo.id]?.isSuperseded == true
            let active = (todo.doneAt != nil || isSuperseded) ? [] : todo.activeAgents
            let own = active.filter { home[pair($0.machineID, $0.sessionID)] == todo.id }
            let all = isSuperseded ? .done : Self.status(todo, lookup: lookup, plans: plans, view: views[todo.id])
            // what the task waits on the user for is its own Agents' (an Agent another task holds asks there)
            var mine = todo
            mine.agents = own
            let liveStatus = isSuperseded ? .done : (own.count < active.count ? withNeeds(all, own: todoStatus(mine, lookup: lookup, view: views[todo.id])) : all)
            var status: Status = liveStatus == .notStarted && placementWaits[todo.id] != nil ? .waiting : liveStatus
            if status == .notStarted, !todo.isDone, !todo.isCancelled, !isSuperseded, let rolled = activeSubtasks[todo.id] {
                status = rolled == .working ? .working : .waiting
            }
            if !isSuperseded, status == .notStarted && Self.startInFlight(todo, plans: plans) { starting.insert(todo.id) }
            // a card the task's supervising conversation holds (delegating) is that conversation's until it passes it up
            let routed = own.flatMap { asksOf[pair($0.machineID, $0.sessionID)] ?? [] }
            let asks = routed.filter { $0.delegating != true }
            // a supervised task's failed start is its supervisor's to retry or remedy, and an Agent whose every card its
            // supervisor holds waits on that conversation, not on the user (the web's `assistantEntries`)
            let supervised = !(todo.supervision?.supervisor ?? "").isEmpty
            let held = supervised && !routed.isEmpty && asks.isEmpty
            let row = Row.task(id: todo.id, status: status, agents: active.count)
            let listed = { folded.formUnion(active.map { pair($0.machineID, $0.sessionID) }) }
            let triage = TodoTriageLogic.triage(todo, lookup: lookup, now: now, restoredAt: restored[todo.id],
                                                superseded: isSuperseded, view: views[todo.id])
            let ownBucket = TodoTriageLogic.bucket(todo, triage)
            let bucket: TodoBucket = (ownBucket == .shelved && status == .working) ? .open : ownBucket
            let taskSessions = active.compactMap { lookup($0.machineID, $0.sessionID) }
            let hasBackgroundWork = AssistantTrayActivity(sessions: taskSessions).isActive
            // First keep the legacy slot. Direct-user filtering removes rows from Needs You only; it never moves an
            // excluded permission, retry, failed start or supervisor review into In Progress. What the hub's view counts in
            // Needs You is not excluded: the To-dos page counts it too.
            let legacyWaits = status == .failed ? bucket == .open && !supervised
                : !isSuperseded && todo.doneAt == nil && (status == .needsYou || status == .interrupted) && !held
            let legacyDecision = !isSuperseded && awaitsDecision(todo, now: now)
            let legacyDelivery = !isSuperseded && todo.doneAt == nil && todo.delivery?.waitsForOwner == true
            let userCheck = isCalmUserCheck(todo)
            let underReview = !isSuperseded && saysSupervisorReview(todo, status: status, now: now)
            let isParked = !isSuperseded && todo.doneAt == nil && !todo.isCancelled && todo.reviewState != .pendingReview
                && !isInternalPrerequisiteHandoff(todo, byID: byID, todoOf: todoOf)
                && (todo.wait != nil || todo.supervision?.state == "parked" || triage.section == .pr)
                && status != .working && !hasBackgroundWork
            let hubWaits = directAttention && !isSuperseded && hubNeedsYou(
                todo, view: views[todo.id], status: status, routed: own.reduce(0) { $0 + (routedTo[pair($1.machineID, $1.sessionID)] ?? 0) },
                parentView: todo.partOf.flatMap { $0 == todo.id || at[$0] == nil ? nil : views[$0] })
            let waits = directAttention ? hubWaits : legacyWaits
            let decision = directAttention ? (status != .failed && !isSuperseded && directUserDecision(todo)) : legacyDecision
            let deliveryApproval = (!directAttention || status != .failed) && legacyDelivery
            if !asks.isEmpty, !directAttention || status != .failed { asking.append((row, asks.map { $0.createdAt ?? .distantPast }.min())); listed() }
            else if legacyWaits || legacyDecision || legacyDelivery || hubWaits {
                if waits || decision || deliveryApproval {
                    // Delivery acceptance is its own gate. A dismissed direct decision leaves; a live direct question stays.
                    let hidden = directAttention ? (!waits || views[todo.id]?.reason == .ownerDecides) && decisionHidden(todo)
                        : (status != .needsYou && decision && decisionHidden(todo))
                    if deliveryApproval || !hidden {
                        let needsStatus: Status = deliveryApproval && status != .interrupted ? .needsYou : status
                        deciding.append((.task(id: todo.id, status: needsStatus, agents: active.count), rank(todo, status), when))
                    }
                }
                listed()
            }
            // Completed tasks awaiting optional owner verification (`user_check`) sit in their own calm To Verify bucket (#23511).
            else if userCheck {
                if !decisionHidden(todo) {
                    verifying.append((row, rank(todo, status), when))
                }
                listed()
            }
            // Supervisor's automatic review: its own calm review bucket rather than inflating active In Progress.
            else if underReview {
                reviewEntries.append((row, rank(todo, status), when))
                listed()
            }
            // Explicit holds / external waits / open PRs with nothing running: Parked bucket (trimmed in Main for foreign origins).
            else if isParked {
                if !(isMain && isForeignToConversation(todo, conversation: conversation)) {
                    parkedEntries.append((row, todo, when))
                }
                listed()
            }
            else if !isSuperseded, bucket == .open || supervisorReviewing(todo, now: now) || (!todo.isDone && !todo.isCancelled && activeSubtasks[todo.id] != nil) {
                let isActive = isActiveExecutionRow(
                    todo, status: status, activeAgents: active.count, hasBackgroundWork: hasBackgroundWork,
                    reviewPending: todo.reviewState == .pendingReview, starting: starting.contains(todo.id),
                    countsOpen: bucket == .open, supervised: supervised
                )
                openEntries.append((row, todo, rank(todo, status), when, isActive))
                listed()
            }
            else if !isSuperseded, bucket == .shelved {
                shelvedEntries.append((row, todo, rank(todo, status), when, false))
                listed()
            }
            // finished work handed out by a conversation, for a day after it finished, seen or not (#10922); a failed start
            // that a related to-do covered is history, not news
            else if includeFinished, !isSuperseded, triage.section == .justDone || triage.section == .done, triage.rule != .superseded, status != .failed, !(todo.origin ?? "").isEmpty {
                let ended = TodoTriageLogic.finishedAt(todo, triage)
                if ended > .distantPast, now.timeIntervalSince(ended) < TodoTriageLogic.justDone {
                    finished.append(Finished(row: row, fresh: showsJustFinished(todo, triage, now: now), at: ended))
                }
            }
        }

        // Partition open + shelved by part_of top-level group: any active execution row keeps the whole group in running;
        // otherwise the whole group folds into backlog (with foreign origins trimmed in Main).
        let candidateIDs = openEntries.map(\.todo.id) + shelvedEntries.map(\.todo.id)
        let groupRoots = ActionTrayContent.taskRoots(candidateIDs) { parentOf?($0) ?? byID[$0]?.partOf }
        var activeGroups: Set<String> = []
        for entry in openEntries where entry.active {
            activeGroups.insert(groupRoots[entry.todo.id, default: entry.todo.id])
        }
        var open: [Ranked] = []
        var backlogRanked: [Ranked] = []
        var shelved: [Ranked] = []
        for entry in openEntries {
            let root = groupRoots[entry.todo.id, default: entry.todo.id]
            if activeGroups.contains(root) {
                open.append((entry.row, entry.rank, entry.at))
            } else if !(isMain && isForeignToConversation(entry.todo, conversation: conversation)) {
                backlogRanked.append((entry.row, entry.rank, entry.at))
            }
        }
        for entry in shelvedEntries {
            let root = groupRoots[entry.todo.id, default: entry.todo.id]
            if activeGroups.contains(root) {
                open.append((entry.row, entry.rank, entry.at))
            } else if !(isMain && isForeignToConversation(entry.todo, conversation: conversation)) {
                shelved.append((entry.row, entry.rank, entry.at))
                backlogRanked.append((entry.row, entry.rank, entry.at))
            }
        }

        // Agents that belong to no task, the main conversation's only: asking ones wait on the user, working ones run. The
        // web's `dockAgents` leaves out the agents of conversations' tasks; an agent linked to a to-do made by hand is that
        // to-do's row here too (the main conversation lists every to-do), so it is left out as well: one thing, one row.
        let taskAgents = precomputedTaskAgents ?? Set(todos.filter { !($0.origin ?? "").isEmpty && $0.doneAt == nil }.flatMap { t in
            t.activeAgents.map { SessionKey(group: group, machineID: $0.machineID, sessionID: $0.sessionID) }
        })
        let manual = precomputedManualTodos ?? Set(todos.filter { ($0.origin ?? "").isEmpty }.map(\.id))
        let dock = DockAgent.shown(going ?? DockAgent.going(sessions), conversation: conversation, main: main, group: group,
                                   taskAgents: taskAgents, manualTodos: manual)
        var running: [Row] = []
        for agent in dock where !folded.contains(pair(agent.key.machineID, agent.key.sessionID)) {
            if agent.isWaiting {
                let first = asksOf[pair(agent.key.machineID, agent.key.sessionID)]?.first?.createdAt
                if !directAttention || first != nil { asking.append((.agent(agent), first)) }
            } else {
                running.append(.agent(agent))
            }
        }

        // a plan waiting for Start is the owner's own decision: Main lists every open one but Health's (as the web's
        // assistant-entries), another conversation its own
        let waitingPlans = plans.values.filter { ($0.conversation == conversation || isMain && $0.space != "health") && $0.state == .open }
            .sorted { ($0.createdAt ?? .distantPast, $0.id) < ($1.createdAt ?? .distantPast, $1.id) }
            .map { Row.plan(id: $0.id) }
        let messages = feed.filter(messageWaits).compactMap { item in item.ref.map { Row.message(feedID: item.id, itemID: $0) } }
        // stable sorts, as the web's: equal rows keep the order they came in; no time is the earliest (`byTime`)
        func stable<T>(_ xs: [T], _ before: (T, T) -> Bool?) -> [T] {
            xs.enumerated().sorted { a, b in before(a.element, b.element) ?? (a.offset < b.offset) }.map(\.element)
        }
        let newest = { (a: Ranked, b: Ranked) -> Bool? in a.rank != b.rank ? a.rank < b.rank : (a.at != b.at ? a.at > b.at : nil) }
        let epoch = Date(timeIntervalSince1970: 0)
        let byAsk = stable(asking) { a, b in
            let x = a.first ?? epoch, y = b.first ?? epoch
            return x != y ? x < y : nil
        }.map(\.row)
        let parkedSorted = stable(parkedEntries) { a, b in a.at != b.at ? a.at > b.at : nil }.map(\.row)
        return Result(needsYou: byAsk + waitingPlans + stable(deciding, newest).map(\.row) + messages,
                      verify: stable(verifying, newest).map(\.row),
                      running: stable(open, newest).map(\.row) + running,
                      backlog: stable(backlogRanked, newest).map(\.row),
                      shelved: stable(shelved, newest).map(\.row),
                      parked: parkedSorted,
                      review: stable(reviewEntries, newest).map(\.row),
                      // newest finished first; the same moment by id, so every client lists them in one order (the web's)
                      finished: finished.sorted { a, b in a.at != b.at ? a.at > b.at : a.row.id < b.row.id },
                      starting: starting, placementWaits: placementWaits)
    }
}

/// What the trays list: the split, and in front of Needs You the conversation's own cards (Persona asking, an
/// approval), which the screen adds as the web does.
nonisolated struct ActionTrayContent: Equatable, Sendable {
    /// A card the conversation itself shows, answered below the bar.
    struct Ask: Equatable, Sendable, Identifiable {
        var id: String
        var title: String

        init(id: String, title: String) {
            self.id = id
            self.title = title
        }

        @MainActor init(_ card: Interaction) {
            self.init(id: card.id, title: card.askLine(includeToolName: false) ?? card.title)
        }
    }

    enum Row: Equatable, Sendable, Identifiable {
        case ask(Ask)
        /// A card on no Agent (`personad ask` from a script): answered in its row.
        case card(Ask)
        case entry(AssistantEntries.Row)

        var id: String {
            switch self {
            case .ask(let a): "ask:" + a.id
            case .card(let a): "card:" + a.id
            case .entry(let r): r.id
            }
        }
    }

    /// Needs You's rows from one supervising conversation (docs/apple/ios.md "Background rounds").
    struct NeedsYouGroup: Equatable, Sendable, Identifiable {
        /// The supervising conversation's id; "" for the conversation's own group.
        var id: String
        /// Its header; nil for the conversation's own group, which comes first.
        var title: String?
        var rows: [Row]
    }

    var needsYou: [Row] = []
    /// Calm To Verify (`user_check`) rows, separated from urgent Needs You (#23511).
    var verify: [Row] = []
    var verificationBatch: AcceptAllVerifications.Request?
    /// Active execution rows only (top-level after `part_of` folding).
    var running: [Row] = []
    /// The not-started to-dos whose dispatch is still in flight; computed with the split, not again in each row's body.
    var starting: Set<String> = []
    var placementWaits: [String: String] = [:]
    /// Non-active backlog tasks (not started, unstaffed queued, 48h+ inactive/shelved), top-level after `part_of` folding.
    var backlog: [AssistantEntries.Row] = []
    /// Folded under In Progress, not counted (48h+ inactive subset retained for compatibility).
    var shelved: [AssistantEntries.Row] = []
    /// Externally waiting or parked rows.
    var parked: [Row] = []
    /// Supervisor-reviewing rows.
    var review: [Row] = []
    /// Merged, deduplicated top-level waiting & backlog rows drawn in In Progress's bottom fold.
    var foldedBacklog: [AssistantEntries.Row] = []
    /// Authoritative count of top-level waiting & to-dos items shown on the In Progress bottom fold header.
    var backlogCount = 0
    /// Honest placeholder state when the server reports `count(.running) > 0` while no running rows can be drawn yet.
    nonisolated enum RunningSyncState: Equatable, Sendable {
        case ready
        case syncing
        case failed
    }

    /// Needs You: the waiting steps each task row carries, by the row's id. They are answered from it and not counted.
    var steps: [String: [String]] = [:]
    /// Rows the hub lists whose to-do, Agent, card, plan or message this device has not got, by `Row.id`: each keeps its
    /// place and is counted while it is read by its id.
    var unread: Set<String> = []
    /// Those rows' to-dos, by entry.
    var missing: [ActionTray: [String]] = [:]
    /// What `TasksStore.readTrayContents` reads for Needs You: the rows whose card, plan or message is not all here, by key,
    /// and each card missing by `card:<id>`.
    var toRead: [String] = []
    /// The Needs You tasks here that wait for a card this device has not got, and for none it has, by `Row.id`.
    var lacking: Set<String> = []

    /// Server-authoritative capsule counts when `applyServerTray` or `init(hub:from:)` bound a `ConversationTray`.
    var serverNeedsYouCount: Int?
    var serverRunningCount: Int?
    var serverVerifyCount: Int?
    var serverParkedCount: Int?
    var serverReviewCount: Int?
    var serverFinishedCount: Int?
    /// Top-level `task:<id>` keys from `ConversationTray.entries.running` absent locally and not owned by Needs You / To Verify.
    var missingRunningTaskIDs: [String] = []
    /// Top-level `agent:<machine>/<session>` keys from `ConversationTray.entries.running` absent from the local session cache.
    var missingRunningAgentKeys: [String] = []
    /// Sync/retry state for the In Progress tray when `count(.running) > 0` and `running.isEmpty`.
    var runningSyncState: RunningSyncState = .ready
    /// The Finished tray's rows, newest finished first (`AssistantEntries.Result.finished`).
    var finished: [AssistantEntries.Finished] = []
    /// Needs You's rows grouped by supervising conversation (`grouped`); empty when the tray is one list, as it always
    /// was. Grouping never changes the rows or the count.
    var needsYouGroups: [NeedsYouGroup] = []
    /// The progress summary the hub pins in this conversation (#25535): the Summary entry's card; nil without one.
    var summary: ExtensionAssistantView?

    init() {}

    init(_ entries: AssistantEntries.Result, asks: [Ask] = []) {
        needsYou = asks.map(Row.ask) + entries.needsYou.map(Row.entry)
        verify = entries.verify.map(Row.entry)
        running = entries.running.map(Row.entry)
        starting = entries.starting
        placementWaits = entries.placementWaits
        backlog = entries.backlog
        shelved = entries.shelved
        parked = entries.parked.map(Row.entry)
        review = entries.review.map(Row.entry)
        finished = entries.finished
        rebuildFoldedBacklog()
    }

    func rows(_ tray: ActionTray) -> [Row] {
        switch tray {
        case .needsYou: needsYou
        case .verify: verify
        case .running: running
        case .parked: parked
        case .review: review
        case .finished: finished.map { .entry($0.row) }
        case .summary: []
        }
    }

    /// The number its entry shows: strictly matches visible top-level rows (or the hub's authoritative count when
    /// bound from `ConversationTray`). Folded subtasks and folded backlog items never inflate `running`.
    func count(_ tray: ActionTray) -> Int {
        switch tray {
        case .summary: SummaryCard.count(summary)
        case .running: serverRunningCount ?? running.count
        case .verify: serverVerifyCount ?? verify.count
        case .parked: serverParkedCount ?? parked.count
        case .review: serverReviewCount ?? review.count
        case .finished: serverFinishedCount ?? finished.filter(\.fresh).count
        case .needsYou: serverNeedsYouCount ?? needsYou.count
        }
    }

    /// The entries the bar shows: Needs You and In Progress always; To Verify, Waiting (parked) and Persona Reviewing
    /// while they have items (or while open); Finished only while open; Summary last while present.
    func entries(open: ActionTray?) -> [ActionTray] {
        ActionTray.allCases.filter {
            switch $0 {
            case .needsYou, .running: true
            case .verify: !verify.isEmpty || open == .verify
            case .parked: !parked.isEmpty || open == .parked
            case .review: !review.isEmpty || open == .review
            case .finished: open == .finished
            case .summary: summary != nil || open == .summary
            }
        }
    }

    /// Whether the open tray header offers a one-tap link into the 24-hour Finished list (never the summary's).
    func offersFinishedLink(for tray: ActionTray) -> Bool {
        tray != .finished && tray != .summary && !finished.isEmpty
    }

    /// In Progress, backlog and parked each list one row per `part_of` group of related tasks: a subtask whose ancestor
    /// is also listed folds into that ancestor. The capsule count stays strictly equal to top-level active rows.
    mutating func foldRunning(parent: (String) -> String?) {
        let runningRoots = Self.taskRoots(running.compactMap { if case .entry(.task(let id, _, _)) = $0 { id } else { nil } }, parent: parent)
        running = running.filter { row in
            guard case .entry(.task(let id, _, _)) = row else { return true }
            return runningRoots[id, default: id] == id
        }
        let backlogRoots = Self.taskRoots(backlog.compactMap { if case .task(let id, _, _) = $0 { id } else { nil } }, parent: parent)
        backlog = backlog.filter { row in
            guard case .task(let id, _, _) = row else { return true }
            return backlogRoots[id, default: id] == id
        }
        let parkedRoots = Self.taskRoots(parked.compactMap { if case .entry(.task(let id, _, _)) = $0 { id } else { nil } }, parent: parent)
        parked = parked.filter { row in
            guard case .entry(.task(let id, _, _)) = row else { return true }
            return parkedRoots[id, default: id] == id
        }
        rebuildFoldedBacklog()
    }

    mutating func rebuildFoldedBacklog(serverBacklogN: Int? = nil, serverParkedTruncated: Int = 0) {
        var seen: Set<String> = []
        var merged: [AssistantEntries.Row] = []
        for item in backlog where seen.insert(item.id).inserted {
            merged.append(item)
        }
        var extraParked = 0
        for row in parked {
            guard case .entry(let item) = row, seen.insert(item.id).inserted else { continue }
            merged.append(item)
            extraParked += 1
        }
        foldedBacklog = merged
        let truncated = max(0, serverParkedTruncated)
        if let serverBacklogN {
            backlogCount = max(serverBacklogN + extraParked + truncated, merged.count)
        } else if truncated > 0 {
            backlogCount = max(merged.count + truncated, merged.count)
        } else {
            backlogCount = merged.count
        }
    }

    /// Binds server-authoritative `ConversationTray` rows and counts when available, falling back seamlessly to local
    /// `AssistantEntries.split` when an older hub omits `assistant_tray` or before the first tray arrives.
    mutating func applyServerTray(_ tray: ConversationTray?, todos: [String: TodoItem], going: [DockAgent],
                                  lookup: @escaping TodosLogic.SessionLookup, plans: [String: TaskPlan], group: String) {
        guard let tray else { return }
        var knownRows: [String: AssistantEntries.Row] = [:]
        for row in running + verify + parked + review + needsYou {
            if case .entry(let item) = row { knownRows[item.id] = item }
        }
        for item in backlog + shelved { knownRows[item.id] = item }
        let goingByKey = Dictionary(going.map { ("agent:\($0.key.machineID)/\($0.key.sessionID)", $0) }, uniquingKeysWith: { a, _ in a })
        // Local Needs You takes precedence over every other tray entry (including an older verify rev);
        // local To Verify takes precedence over running/backlog/parked/review while still merging with hubVerify.
        let needsYouOwners = Set(needsYou.map(\.id))
        let owners = needsYouOwners.union(verify.map(\.id))

        func resolve(_ wire: ConversationTrayRow, excluding: Set<String> = owners) -> AssistantEntries.Row? {
            let key = wire.key.rawValue
            if excluding.contains(key) { return nil }
            if let existing = knownRows[key] { return existing }
            if key.hasPrefix("task:") {
                let id = String(key.dropFirst("task:".count))
                guard let todo = todos[id], todo.doneAt == nil || todo.failedToStart else { return nil }
                let st = AssistantEntries.status(todo, lookup: lookup, plans: plans)
                return .task(id: id, status: st, agents: todo.activeAgents.count)
            }
            if key.hasPrefix("agent:") {
                if let agent = goingByKey[key] { return .agent(agent) }
                let rest = String(key.dropFirst("agent:".count))
                guard let slash = rest.firstIndex(of: "/") else { return nil }
                let machineID = String(rest[..<slash])
                let sessionID = String(rest[rest.index(after: slash)...])
                return DockAgent.listed(machineID, sessionID, group: group, lookup: lookup).map(AssistantEntries.Row.agent)
            }
            return nil
        }

        // Collect all keys listed across every server tray entry so items placed in parked/review/verify/finished
        // by a newer tray are never pulled back into local backlog.
        var allServerKeys = Set<String>()
        for entry in [tray.entries.running, tray.entries.parked, tray.entries.review, tray.entries.verify, tray.entries.finished] {
            for r in entry?.rows ?? [] { allServerKeys.insert(r.key.rawValue) }
            for r in entry?.backlog ?? [] { allServerKeys.insert(r.key.rawValue) }
            for r in entry?.shelved ?? [] { allServerKeys.insert(r.key.rawValue) }
        }

        if let hubRunning = tray.entries.running {
            let wireActive = hubRunning.rows ?? []
            var excludedRoots = Set<String>()
            var excludedCountedGroups = Set<String>()
            var survivorsByExcludedRoot: [String: [ConversationTrayRow]] = [:]
            for wire in wireActive {
                let key = wire.key.rawValue
                if owners.contains(key) {
                    if wire.root == nil {
                        excludedRoots.insert(key)
                        if wire.uncounted != true { excludedCountedGroups.insert(key) }
                    } else if let rootKey = wire.root?.rawValue, owners.contains(rootKey), wire.uncounted != true {
                        excludedCountedGroups.insert(rootKey)
                    }
                    continue
                }
                guard let rootKey = wire.root?.rawValue, owners.contains(rootKey) else { continue }
                if wire.uncounted != true { excludedCountedGroups.insert(rootKey) }
                if resolve(wire) != nil {
                    survivorsByExcludedRoot[rootKey, default: []].append(wire)
                } else if key.hasPrefix("task:") {
                    let id = String(key.dropFirst("task:".count))
                    if !id.isEmpty, todos[id] == nil, knownRows[key] == nil {
                        survivorsByExcludedRoot[rootKey, default: []].append(wire)
                    }
                }
            }
            // When a running group's parent moved locally into Needs You / To Verify while child rows still run,
            // promote the surviving highest ancestors to top-level rows and preserve the counted group count
            // (excluding `uncounted` rows per the conversation tray contract).
            var promotedTopKeys = Set<String>()
            var countDelta = 0
            for (rootKey, survivors) in survivorsByExcludedRoot {
                var drawableTaskIDs: [String] = []
                for wire in survivors {
                    let key = wire.key.rawValue
                    if resolve(wire) != nil, key.hasPrefix("task:") {
                        drawableTaskIDs.append(String(key.dropFirst("task:".count)))
                    }
                }
                let localRoots = Self.taskRoots(drawableTaskIDs) { todos[$0]?.partOf }
                var countedPromoted = Set<String>()
                var hasUnknownCountedSurvivor = false
                for wire in survivors {
                    let key = wire.key.rawValue
                    let isCounted = wire.uncounted != true
                    if resolve(wire) != nil {
                        if key.hasPrefix("task:") {
                            let id = String(key.dropFirst("task:".count))
                            let promotedRoot = localRoots[id] ?? id
                            if isCounted { countedPromoted.insert("task:\(promotedRoot)") }
                            if promotedRoot == id { promotedTopKeys.insert(key) }
                        } else {
                            if isCounted { countedPromoted.insert(key) }
                            promotedTopKeys.insert(key)
                        }
                    } else if key.hasPrefix("task:") {
                        if isCounted { hasUnknownCountedSurvivor = true }
                        promotedTopKeys.insert(key)
                    }
                }
                if excludedRoots.contains(rootKey), excludedCountedGroups.contains(rootKey) {
                    if countedPromoted.isEmpty && !hasUnknownCountedSurvivor {
                        countDelta -= 1
                    } else if countedPromoted.count > 1 {
                        countDelta += countedPromoted.count - 1
                    }
                }
            }
            for rootKey in excludedCountedGroups where excludedRoots.contains(rootKey) && survivorsByExcludedRoot[rootKey] == nil {
                countDelta -= 1
            }

            var nextRunning: [Row] = []
            var missingIDs: [String] = []
            var seenMissing = Set<String>()
            var missingAgents: [String] = []
            var seenMissingAgents = Set<String>()
            for wire in wireActive {
                let key = wire.key.rawValue
                guard wire.root == nil || promotedTopKeys.contains(key) else { continue }
                if owners.contains(key) { continue }
                if let resolved = resolve(wire) {
                    nextRunning.append(.entry(resolved))
                } else if key.hasPrefix("task:") {
                    let id = String(key.dropFirst("task:".count))
                    if !id.isEmpty, todos[id] == nil, knownRows[key] == nil, seenMissing.insert(id).inserted {
                        missingIDs.append(id)
                    }
                } else if key.hasPrefix("agent:"), knownRows[key] == nil, seenMissingAgents.insert(key).inserted {
                    missingAgents.append(key)
                }
            }
            running = nextRunning
            serverRunningCount = max(0, hubRunning.n + countDelta)
            missingRunningTaskIDs = missingIDs
            missingRunningAgentKeys = missingAgents

            let wireBacklog = hubRunning.backlog ?? hubRunning.shelved ?? []
            var nextBacklog = wireBacklog.filter { $0.root == nil }.compactMap { resolve($0) }
            var nextBacklogIDs = Set(nextBacklog.map(\.id))
            // Carry locally-created backlog items not yet reflected in an older tray rev without double-counting
            // items omitted solely due to the server's 200-row wire cap.
            for local in backlog where !owners.contains(local.id) && !allServerKeys.contains(local.id) && nextBacklogIDs.insert(local.id).inserted {
                nextBacklog.append(local)
            }
            backlog = nextBacklog
            shelved = (hubRunning.shelved ?? []).filter { $0.root == nil }.compactMap { resolve($0) }

            var parkedTruncated = 0
            if let hubParked = tray.entries.parked {
                let wireParkedTop = (hubParked.rows ?? []).filter { $0.root == nil }
                parked = wireParkedTop.compactMap { resolve($0).map(Row.entry) }
                serverParkedCount = hubParked.n
                parkedTruncated = max(0, hubParked.n - wireParkedTop.count)
            }
            let wireBacklogTopCount = wireBacklog.filter { $0.root == nil }.count
            let baseBacklogN = max(hubRunning.backlogN ?? wireBacklogTopCount, nextBacklog.count)
            rebuildFoldedBacklog(serverBacklogN: baseBacklogN, serverParkedTruncated: parkedTruncated)
        } else if let hubParked = tray.entries.parked {
            let wireParkedTop = (hubParked.rows ?? []).filter { $0.root == nil }
            parked = wireParkedTop.compactMap { resolve($0).map(Row.entry) }
            serverParkedCount = hubParked.n
            let parkedTruncated = max(0, hubParked.n - wireParkedTop.count)
            rebuildFoldedBacklog(serverParkedTruncated: parkedTruncated)
        }

        if let hubReview = tray.entries.review {
            var nextReview = (hubReview.rows ?? []).filter { $0.root == nil }.compactMap { resolve($0).map(Row.entry) }
            var seenReview = Set(nextReview.map(\.id))
            for local in review where !owners.contains(local.id) && !allServerKeys.contains(local.id) && seenReview.insert(local.id).inserted {
                nextReview.append(local)
            }
            review = nextReview
            serverReviewCount = max(hubReview.n, nextReview.count)
        }
        if let hubVerify = tray.entries.verify {
            let finishedKeys = Set((tray.entries.finished?.rows ?? []).map(\.key.rawValue))
            let wireVerifyTop = (hubVerify.rows ?? []).filter { $0.root == nil }
            let excludedByNeedsYou = Set(wireVerifyTop.map(\.key.rawValue)).intersection(needsYouOwners).count
            var nextVerify = wireVerifyTop.compactMap { resolve($0, excluding: needsYouOwners).map(Row.entry) }
            var seenVerify = Set(nextVerify.map(\.id))
            // Keep freshly arrived local To Verify owner rows not yet in an older tray rev (parity with Web `owners`).
            for local in verify where !needsYouOwners.contains(local.id) && !finishedKeys.contains(local.id) && seenVerify.insert(local.id).inserted {
                nextVerify.append(local)
            }
            verify = nextVerify
            serverVerifyCount = max(max(0, hubVerify.n - excludedByNeedsYou), nextVerify.count)
        }
        if let hubFinished = tray.entries.finished {
            serverFinishedCount = hubFinished.n
        }
    }

    /// Resolves whether the In Progress tray should render normal rows/empty state, a syncing indicator, or a retryable
    /// failure state when the hub reports `runningCount > 0` while `visibleRunningRows == 0`.
    /// When `missingTaskIDs` is non-empty, only per-ID lookup cells are read (never global `TodoStore.loading`, P5).
    /// When `missingTaskIDs` is empty, `isReloading` is evaluated lazily for this conversation's own reload/cold-start state.
    static func resolveRunningSyncState(
        runningCount: Int,
        visibleRunningRows: Int,
        missingTaskIDs: [String],
        lookupState: (String) -> TodoStore.TodoLookupState,
        isReloading: () -> Bool
    ) -> RunningSyncState {
        guard runningCount > 0, visibleRunningRows == 0 else { return .ready }
        if missingTaskIDs.isEmpty {
            return isReloading() ? .syncing : .failed
        }
        let states = missingTaskIDs.map(lookupState)
        if states.contains(.loading) { return .syncing }
        if states.contains(.failed) || states.allSatisfy({ $0 == .gone }) { return .failed }
        return .syncing
    }

    /// Each task's highest ancestor among `ids`, through ancestors not among them (the web's `trayTaskRoots`): itself when
    /// none is. Members of a cycle stay their own; a tail reaching a cycle joins its first listed member.
    static func taskRoots(_ ids: [String], parent: (String) -> String?) -> [String: String] {
        var roots = Dictionary(ids.map { ($0, $0) }, uniquingKeysWith: { a, _ in a })
        guard roots.count > 1 else { return roots }
        func up(_ id: String) -> String? {
            let p = parent(id)?.trimmingCharacters(in: .whitespaces) ?? ""
            return p.isEmpty ? nil : p
        }
        for id in roots.keys {
            var path = [id]
            var root = id
            var next = up(id)
            while let p = next {
                if let cycle = path.firstIndex(of: p) {
                    root = cycle == 0 ? id : path[cycle...].first { roots[$0] != nil } ?? root
                    break
                }
                path.append(p)
                if roots[p] != nil { root = p }
                next = up(p)
            }
            roots[id] = root
        }
        return roots
    }

    /// Groups Needs You (`grouped`) when `enabled` (the main conversation folding background rounds); otherwise one list.
    mutating func groupNeedsYou(_ enabled: Bool, conversation: String, origin: (String) -> String?, title: (String) -> String?) {
        needsYouGroups = enabled ? Self.grouped(needsYou, conversation: conversation, origin: origin, title: title) : []
    }

    /// Needs You's rows by the conversation that supervises each task (its `origin`), the conversation's own group first
    /// and the others in the order their first row comes. Rows that are not tasks (asks, agents, plans, messages) and
    /// tasks without another origin are the conversation's own. Within a group rows keep their order. Empty with only
    /// one group: the tray then looks as it always did. `title` names another conversation; "Another conversation"
    /// when it has no name.
    static func grouped(_ rows: [Row], conversation: String, origin: (String) -> String?,
                        title: (String) -> String?) -> [NeedsYouGroup] {
        var order: [String] = [""]
        var byGroup: [String: [Row]] = [:]
        for row in rows {
            var group = ""
            if case .entry(.task(let id, _, _)) = row, let o = origin(id), !o.isEmpty, o != conversation { group = o }
            if byGroup[group] == nil, !group.isEmpty { order.append(group) }
            byGroup[group, default: []].append(row)
        }
        let ids = order.filter { byGroup[$0]?.isEmpty == false }
        guard ids.count > 1 else { return [] }
        return ids.map { id -> NeedsYouGroup in
            guard !id.isEmpty else { return NeedsYouGroup(id: id, title: nil, rows: byGroup[id] ?? []) }
            let name = title(id)?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            return NeedsYouGroup(id: id, title: name.isEmpty ? String(localized: "Another conversation") : name, rows: byGroup[id] ?? [])
        }
    }
}

/// Collapsed-bar projection for `AssistantActionBar` when no tray is open: computes only capsule counts,
/// visibility flags, progress summary, and whether a 60-second clock tick is needed, preferring server-authoritative
/// `ConversationTray` counts while scanning only open/failed candidate tasks (never sorting historical completed todos).
nonisolated struct ActionBarSummary: Equatable, Sendable {
    var needsYouCount = 0
    var runningCount = 0
    var verifyCount = 0
    var parkedCount = 0
    var reviewCount = 0
    var hasVerify = false
    var hasParked = false
    var hasReview = false
    var summary: ExtensionAssistantView?
    /// True only when a time-dependent state transition can occur while collapsed (pending_review 1h escalation,
    /// unsuperseded failed-start 48h shelve, or legacy hub without server tray).
    var needsClockTick = false

    init() {}

    init(_ content: ActionTrayContent, summary: ExtensionAssistantView?, needsClockTick: Bool) {
        needsYouCount = content.count(.needsYou)
        runningCount = content.count(.running)
        verifyCount = content.count(.verify)
        parkedCount = content.count(.parked)
        reviewCount = content.count(.review)
        hasVerify = !content.verify.isEmpty
        hasParked = !content.parked.isEmpty
        hasReview = !content.review.isEmpty
        self.summary = summary
        self.needsClockTick = needsClockTick
    }

    func count(_ tray: ActionTray) -> Int {
        switch tray {
        case .summary: SummaryCard.count(summary)
        case .needsYou: needsYouCount
        case .running: runningCount
        case .verify: verifyCount
        case .parked: parkedCount
        case .review: reviewCount
        case .finished: 0
        }
    }

    func entries() -> [ActionTray] {
        ActionTray.allCases.filter {
            switch $0 {
            case .needsYou, .running: true
            case .verify: hasVerify
            case .parked: hasParked
            case .review: hasReview
            case .finished: false
            case .summary: summary != nil
            }
        }
    }
}

extension ActionTray {
    var title: String {
        switch self {
        case .needsYou: StateName.needsYou.text
        case .running: String(localized: "Progress [Action Bar]")
        case .verify: String(localized: "To Verify [Action Bar]")
        case .parked: String(localized: "Waiting [Action Bar]")
        case .review: String(localized: "Persona Reviewing [Action Bar]")
        case .finished: String(localized: "Finished [Action Bar]")
        case .summary: String(localized: "Summary [Action Bar]")
        }
    }

    var empty: String {
        switch self {
        case .needsYou: String(localized: "All Caught Up")
        case .running: String(localized: "Nothing in progress right now")
        case .verify: String(localized: "Nothing waiting for your verification [Action Bar]")
        case .parked: String(localized: "No tasks waiting [Action Bar]")
        case .review: String(localized: "Nothing waiting for Persona to review [Action Bar]")
        case .finished: String(localized: "Nothing finished in the last 24 hours")
        case .summary: String(localized: "No summary yet. [Action Bar]")
        }
    }
}

/// The bar and the tray open over it.
struct AssistantActionBar: View {
    var conversation: String
    /// The conversation's own session: its cards (Persona asking, an approval) wait in Needs You.
    var key: SessionKey? = nil
    /// The conversation's model operating a Mac (#1343): its pill after the entries.
    var computer: ComputerActivity? = nil
    /// The pager over the composer (#12831): its To Decide entry comes first, and one of it and a tray shows at a time.
    var dock: QuestionDockState? = nil
    /// The conversation's own cards the pager holds (with its tasks' questions, read here).
    var dockOwn: [DockCard] = []
    /// How many times Retry read what a Needs You row lacks.
    @State private var trayRetries = 0
    @State private var open: ActionTray?
    /// The open tray's rows, measured and tagged with its tray identity so switching trays never reads stale height
    /// or races `.onChange(of: open)` against `.onGeometryChange`.
    @State private var measuredList: (tray: ActionTray, height: CGFloat)?
    @State private var removing: TodoItem?
    @State private var acceptAllConfirmation: AcceptAllVerifications.Request?
    @State private var acceptingAll: AcceptAllVerifications.Request?
    /// Needs You's rows opened in place into their answerable card (`Row.id`), and the ones whose card was drawn once:
    /// a card stays in the tree (folded to nothing) after it closes, so a PlanCard's remember choice and a MessageCard's
    /// edit are still there when the row opens again.
    @State private var expanded: Set<String> = []
    @State private var drawn: Set<String> = []
    /// What the user picked on each plan row's card; the tray draws Start, Edit and Don't Start of the open one under its
    /// list (`PlanActions`), so a tall card never scrolls them away.
    @State private var planChoices: [String: PlanChoices] = [:]
    /// Bumped once a minute while the bar is in front, so the split reads the clock again: a supervisor's review turns
    /// the owner's at the hour while nothing else changes (`AssistantEntries.reviewOverdueAfter`; the web and Android
    /// tick the same way).
    @State private var minute = 0
    /// Whether the main conversation's Inbox wrap-up tray is open in the shared tray slot (mutually exclusive with
    /// `open` and `dock`).
    @State private var wrapUpOpen = false
    /// Whether In Progress's secondary "Waiting & to-dos (N)" footer fold is expanded (collapsed by default).
    @State private var showFoldedBacklog = false
    private var store: TasksStore { .shared }

    private var entryRow: AnyLayout { AnyLayout(HStackLayout(spacing: Theme.Space.s)) }

    var body: some View {
        let openTray = open
        let expandedContent: ActionTrayContent? = openTray.map { tray in
            let _ = minute
            return Self.content(
                conversation,
                key: key,
                includeVerificationBatch: tray == .verify,
                includeRunningSyncState: tray == .running
            )
        }
        let collapsed: ActionBarSummary? = openTray == nil ? {
            let s = Self.collapsedSummary(conversation, key: key)
            if s.needsClockTick { _ = minute }
            return s
        }() : nil
        let needsMinuteClock = openTray != nil || (collapsed?.needsClockTick ?? false)
        let row = entryRow
        let inMain = conversation == AppModel.shared.assistantMain?.sessionID && AppModel.shared.api != nil
        let dockIDs = dock != nil ? store.dockCards(own: dockOwn, conversation: conversation).map(\.id) : []
        let entries = expandedContent?.entries(open: openTray) ?? collapsed?.entries() ?? [.needsYou, .running]
        let summaryCard = expandedContent?.summary ?? collapsed?.summary
        VStack(alignment: .leading, spacing: Theme.Space.s) {
            if let openTray, let expandedContent {
                tray(openTray, expandedContent)
                    .transition(.move(edge: .bottom).combined(with: .opacity))
            } else if wrapUpOpen, inMain {
                WrapUpTray(conversation: conversation) { withAnimation(Theme.Motion.state) { wrapUpOpen = false } }
                    .transition(.move(edge: .bottom).combined(with: .opacity))
            }
            // Wider than the bar (Wrap Up, Notifications, the computer's pill, or a large text size), the entries scroll
            // sideways instead of running off its edge, as on the web and Android (#10922); while they fit nothing moves.
            ScrollView(.horizontal, showsIndicators: false) {
                row {
                    if let dock, !dockIDs.isEmpty {
                        QuestionDockEntry(count: dockIDs.count, arrived: QuestionDockLogic.arrived(dockIDs, seen: dock.seen),
                                          open: dock.showing(dockIDs)) {
                            Haptics.tap()
                            withAnimation(Theme.Motion.state) {
                                if dock.showing(dockIDs) {
                                    dock.fold(dockIDs)
                                } else {
                                    open = nil
                                    wrapUpOpen = false
                                    dock.show()
                                }
                            }
                        }
                    }
                    ForEach(entries.filter { $0 != .summary }) { trayKind in
                        entry(trayKind, number: expandedContent?.count(trayKind) ?? collapsed?.count(trayKind) ?? 0)
                    }
                    if inMain {
                        WrapUpEntry(conversation: conversation, open: wrapUpOpen) {
                            withAnimation(Theme.Motion.state) {
                                open = nil
                                wrapUpOpen.toggle()
                            }
                        }
                    }
                    // The progress summary, last, so the row's places never move for it (#25535).
                    if entries.contains(.summary) {
                        entry(.summary, number: expandedContent?.count(.summary) ?? collapsed?.count(.summary) ?? 0,
                              new: SummaryCard.isNew(summaryCard))
                    }
                    // A Mac the model operates (the screen-share module's pill), as the entries.
                    ForEach(Modules.registry.views(at: .chatFooter).filter { $0.shows(.init(activity: computer)) }) {
                        $0.view(.init(activity: computer)).background(Theme.pageBackground, in: .capsule)
                    }
                }
                .padding(.horizontal, Theme.Space.xs)
            }
            .scrollBounceBehavior(.basedOnSize, axes: .horizontal)
            .padding(.top, Theme.Space.s)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        // No fade of its own: the chat runs on behind the bar and fades out there (`FooterFog`, #3696).
        .onChange(of: conversation) {
            open = nil; measuredList = nil; wrapUpOpen = false; showFoldedBacklog = false; expanded = []; drawn = []; planChoices = [:]
            acceptAllConfirmation = nil
        }
        // One tray at a time: Needs You's, In Progress' or Finished's opening closes Wrap Up.
        .onChange(of: open) {
            if open == nil { measuredList = nil; showFoldedBacklog = false; expanded = []; drawn = []; planChoices = [:] } else { wrapUpOpen = false }
        }
        // The owner opened the summary (its entry, or its line in the transcript): what it shows no longer needs their look,
        // on every device (#24076); sent only while the hub says it is new.
        .onChange(of: open) { _, tray in
            guard tray == .summary else { return }
            SummaryCard.opened(Self.summary(conversation, key: key), scope: Self.summaryScope(conversation, key: key))
        }
        // The pager steps aside while a tray is open (#12831).
        .onChange(of: open != nil || wrapUpOpen, initial: true) { _, tray in dock?.trayOpen = tray }
        // Keeps QuestionDockState synchronized for scroll-collapse and non-occlusion without making ChatView observe TasksStore (#22140).
        .onChange(of: dockIDs, initial: true) { _, ids in dock?.syncCards(ids, conversation: conversation) }
        .onChange(of: inMain) { _, inMain in if !inMain { wrapUpOpen = false } }
        // A card asked for a tray of this conversation (the Today card's "N tasks in progress").
        .onChange(of: store.trayRequest, initial: true) { _, request in
            guard let request, request.conversation == conversation else { return }
            store.trayRequest = nil
            withAnimation(Theme.Motion.state) { open = request.tray } // as its capsule's tap
        }
        #if DEBUG
        .onAppear {
            if let value = UserDefaults.standard.string(forKey: "showActionTray"), let tray = ActionTray(rawValue: value) {
                open = tray
            }
        }
        // -openNeedsRow <Row.id prefix, e.g. plan: or task:>: opens the tray's first row of that kind in place, once the
        // tasks and plans it lists have come in.
        .task {
            guard let prefix = UserDefaults.standard.string(forKey: "openNeedsRow") else { return }
            for _ in 0..<60 {
                if let first = Self.content(conversation, key: key).needsYou.map(\.id).first(where: { $0.hasPrefix(prefix) }) {
                    open = .needsYou
                    drawn.insert(first)
                    expanded.insert(first)
                    planChoices[first] = PlanChoices()
                    return
                }
                try? await Task.sleep(for: .milliseconds(500))
            }
        }
        #endif
        .confirmTaskRemoval($removing)
        .accessibleConfirmationDialog(
            Text("Accept \(acceptAllConfirmation?.items.count ?? 0) tasks?"),
            isPresented: Binding(get: { acceptAllConfirmation != nil }, set: { if !$0 { acceptAllConfirmation = nil } }),
            titleVisibility: .visible, hasCancel: true, requiresVisibleCancel: true, presenting: acceptAllConfirmation
        ) { request in
            Button("Accept All", role: .destructive) { Task { await acceptAll(request) } }
                .accessibilityIdentifier("action-tray.accept-all.confirm")
            Button("Cancel", role: .cancel) {}
        } message: { _ in
            Text("Questions, decisions, and approvals still need individual attention.")
        }
        .tabActiveTask(id: needsMinuteClock) {
            guard needsMinuteClock else { return }
            while !Task.isCancelled {
                do { try await Task.sleep(for: .seconds(60)) } catch { return }
                minute &+= 1
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("action-bar")
    }

    private static func conversationManager(
        _ conversation: String,
        key: SessionKey?,
        store: TasksStore,
        model: AppModel
    ) -> String? {
        store.conversationManager(for: conversation)
            ?? key.flatMap { model.session($0)?.manager }
            ?? model.assistantScope?.current
    }

    /// Collects only the to-dos relevant to `conversation` using narrow cells (P5):
    /// - Collapsed (`includeClosed == false`): never touches historical completed tasks.
    /// - Non-main conversations: never touches other conversations' tasks.
    /// - Always includes `part_of` ancestors/subtasks and `todoHandoff` prerequisite targets so folding and handoff
    ///   rules remain 100% identical to a full-store scan.
    /// - Scoped strictly to `(manager, id)` so same-ID tasks from another manager never collide or leak.
    private static func scopedCandidates(
        conversation: String,
        manager: String?,
        isMain: Bool,
        includeClosed: Bool,
        scopedPlans: [String: TaskPlan],
        taskRefDates: [String: Date],
        serverTray: ConversationTray?,
        store: TasksStore
    ) -> [TodoItem] {
        if isMain {
            let all = includeClosed ? store.sortedTodosNewestFirst : store.openOrFailedTodosAll
            return all.filter { store.matchesManager($0.manager, conversationManager: manager) }
        }
        var seen = Set<String>()
        var list: [TodoItem] = []
        var appendedExtra = false

        let base = (includeClosed ? store.conversationTodos(of: conversation) : store.openOrFailedTodos(of: conversation))
            .filter { store.matchesManager($0.manager, conversationManager: manager) }
        for todo in base where seen.insert(todo.id).inserted {
            list.append(todo)
        }

        func appendIfRelevant(_ id: String) {
            guard !id.isEmpty, !seen.contains(id) else { return }
            if !includeClosed {
                // Fast unobserved skip for completed tasks belonging to `conversation`: `openOrFailedTodos(of:)`
                // already guarantees immediate wakeup on reopen without subscribing to per-ID completed cells (P5).
                if let snap = store.todoNow(id, manager: manager), snap.doneAt != nil, !snap.failedToStart,
                   snap.origin == conversation || snap.supervision?.supervisor == conversation {
                    return
                }
                // Foreign-origin or not-yet-loaded reference: observe `openOrFailedTodo(id, manager:)`, whose value remains
                // `nil` while completed (ignoring completed-task edits) and transitions immediately on reopen.
                guard let todo = store.openOrFailedTodo(id, manager: manager) else { return }
                seen.insert(todo.id)
                list.append(todo)
                appendedExtra = true
                return
            }
            guard let todo = store.todo(id, manager: manager) else { return }
            seen.insert(todo.id)
            list.append(todo)
            appendedExtra = true
        }

        for plan in scopedPlans.values where plan.conversation == conversation {
            for task in plan.tasks {
                if let id = task.todoID { appendIfRelevant(id) }
            }
        }
        for id in taskRefDates.keys {
            appendIfRelevant(id)
        }
        if let serverTray {
            let entries = [
                serverTray.entries.running,
                serverTray.entries.parked,
                serverTray.entries.review,
                serverTray.entries.verify,
                includeClosed ? serverTray.entries.finished : nil
            ]
            for entry in entries {
                for row in (entry?.rows ?? []) + (entry?.backlog ?? []) + (entry?.shelved ?? []) {
                    let raw = row.key.rawValue
                    if raw.hasPrefix("task:") {
                        appendIfRelevant(String(raw.dropFirst("task:".count)))
                    }
                }
            }
        }

        // Expand `part_of` descendants, `part_of` ancestors, and `todoHandoff` prerequisite targets for the small
        // candidate set so subtask rollup, root folding, and internal prerequisite filtering match full scans.
        var cursor = 0
        while cursor < list.count {
            let todo = list[cursor]
            cursor += 1
            for child in store.subtaskDescendants(of: todo.id, manager: manager) {
                if !includeClosed, child.doneAt != nil, !child.failedToStart { continue }
                if seen.insert(child.id).inserted {
                    list.append(child)
                    appendedExtra = true
                }
            }
            var parentID = todo.partOf?.trimmingCharacters(in: .whitespaces) ?? ""
            var visitedParents: Set<String> = [todo.id]
            while !parentID.isEmpty, visitedParents.insert(parentID).inserted {
                // Observe `openOrFailedTodo(parentID, manager:)` when collapsed so a missing intermediate ancestor arriving later
                // or a completed ancestor reopening wakes the bar immediately, while edits to completed ancestors stay
                // silent (its cell remains `nil`) and `?? store.todoNow(parentID, manager:)` still traverses completed intermediates.
                let parent = includeClosed
                    ? store.todo(parentID, manager: manager)
                    : (store.openOrFailedTodo(parentID, manager: manager) ?? store.todoNow(parentID, manager: manager))
                guard let parent else { break }
                if includeClosed || parent.doneAt == nil || parent.failedToStart {
                    if seen.insert(parent.id).inserted {
                        list.append(parent)
                        appendedExtra = true
                    }
                }
                parentID = parent.partOf?.trimmingCharacters(in: .whitespaces) ?? ""
            }
            if let wait = todo.wait, wait.kind == .todoHandoff {
                if let targetID = wait.handoffTodoId?.rawValue { appendIfRelevant(targetID) }
                for depID in todo.after ?? [] { appendIfRelevant(depID) }
            }
        }

        if appendedExtra && list.count > 1 {
            list.sort { ($0.createdAt ?? .distantPast, $0.id) > ($1.createdAt ?? .distantPast, $1.id) }
        }
        return list
    }

    private static func scopedInteractions(
        for todos: [TodoItem],
        going: [DockAgent],
        group: String,
        model: AppModel
    ) -> [Interaction] {
        var seenKeys = Set<SessionKey>()
        var seenUIDs = Set<String>()
        var out: [Interaction] = []
        func collect(_ key: SessionKey) {
            guard seenKeys.insert(key).inserted else { return }
            for ix in model.aggregateInteractions(for: key) where seenUIDs.insert(ix.uid).inserted {
                out.append(ix)
            }
        }
        for todo in todos where todo.doneAt == nil {
            for agent in todo.activeAgents {
                collect(SessionKey(group: group, machineID: agent.machineID, sessionID: agent.sessionID))
            }
        }
        for agent in going {
            collect(agent.key)
        }
        return out
    }

    private static func activeOriginTaskAgentKeys(group: String, store: TasksStore) -> Set<SessionKey> {
        var out = Set<SessionKey>()
        for raw in store.activeOriginAgentKeys {
            guard let slash = raw.firstIndex(of: "/") else { continue }
            out.insert(SessionKey(group: group, machineID: String(raw[..<slash]), sessionID: String(raw[raw.index(after: slash)...])))
        }
        return out
    }

    /// Collapsed-bar projection: avoids sorting/scanning completed tasks, skips `groupNeedsYou` / `finished` /
    /// `verificationBatch`, prefers server-authoritative `ConversationTray`, and preserves full legacy-hub fallback.
    static func collapsedSummary(
        _ conversation: String,
        key: SessionKey? = nil,
        main mainOverride: String? = nil,
        now: Date = .now,
        store: TasksStore = .shared,
        model: AppModel = .shared,
        viewStore: AssistantViewsStore = .shared
    ) -> ActionBarSummary {
        let main = mainOverride ?? model.assistantMain?.sessionID
        if let content = hubContent(conversation, key: key, main: main, includeFinished: false, now: now, store: store, model: model) {
            return ActionBarSummary(content, summary: summary(conversation, key: key, model: model, viewStore: viewStore), needsClockTick: false)
        }
        let isMain = !(main ?? "").isEmpty && conversation == main
        let group = key?.group ?? model.hub?.group ?? ""
        let convManager = Self.conversationManager(conversation, key: key, store: store, model: model)
        let serverTray = store.tray(for: conversation)
        let scopedPlans = store.plans(for: conversation)
        let taskRefDates = store.taskRefDates(for: conversation)
        let messages = store.messageItems(for: conversation)
        let going = isMain ? model.goingAgents : []
        let candidates = scopedCandidates(
            conversation: conversation, manager: convManager, isMain: isMain, includeClosed: false,
            scopedPlans: scopedPlans, taskRefDates: taskRefDates, serverTray: serverTray, store: store
        )
        let todosByID = Dictionary(candidates.map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a })
        var views: [String: TodoSummary] = [:]
        var supersededIDs = Set<String>()
        var needsClockTick = serverTray == nil && !candidates.isEmpty
        for todo in candidates {
            let view = store.todoView(todo.id, manager: convManager)
            if let view { views[todo.id] = view }
            if todo.failedToStart || view?.isSuperseded == true {
                if store.supersededInfo(for: todo) != nil {
                    supersededIDs.insert(todo.id)
                } else if todo.failedToStart {
                    needsClockTick = true
                }
            }
            if todo.supervision?.state == "pending_review" {
                needsClockTick = true
            }
        }
        let taskSessions = candidates.flatMap { store.statusSessions($0, group: group, model: model) }
        let interactions = scopedInteractions(for: candidates, going: going, group: group, model: model)
        let entries = AssistantEntries.split(
            conversation: conversation, main: main, group: group, todos: candidates,
            sessions: taskSessions, interactions: interactions, plans: scopedPlans,
            feed: messages, now: now, restored: TodoRestores.load(), going: going, views: views,
            messageWaits: { messageWaits($0, store: store) },
            decisionHidden: { store.decisionHidden($0) }, directUserOnly: isMain,
            taskRefDates: taskRefDates,
            precomputedSuperseded: supersededIDs,
            precomputedManualTodos: isMain ? store.manualTodoIDs : [],
            precomputedTaskAgents: isMain ? activeOriginTaskAgentKeys(group: group, store: store) : [],
            parentOf: { todosByID[$0]?.partOf ?? store.todoNow($0, manager: convManager)?.partOf },
            todoOf: { store.openOrFailedTodo($0, manager: convManager) ?? store.todoNow($0, manager: convManager) },
            includeFinished: false
        )
        let asks = (key.map { model.interactions(for: $0) } ?? [])
            .filter { !isMain || Supervision.directUserRequest($0) }
            .sorted { ($0.createdAt ?? .distantPast) < ($1.createdAt ?? .distantPast) }
        var content = ActionTrayContent(entries, asks: asks.map(ActionTrayContent.Ask.init(_:)))
        if serverTray?.entries.running == nil || serverTray?.entries.parked == nil {
            content.foldRunning { todosByID[$0]?.partOf ?? store.todoNow($0, manager: convManager)?.partOf }
        }
        if let serverTray {
            let taskLookup = TodosLogic.makeSessionLookup(taskSessions)
            let lookup: TodosLogic.SessionLookup = { machineID, sessionID in
                taskLookup(machineID, sessionID)
                    ?? model.session(SessionKey(group: group, machineID: machineID, sessionID: sessionID))
            }
            content.applyServerTray(serverTray, todos: todosByID, going: going, lookup: lookup, plans: scopedPlans, group: group)
        }
        return ActionBarSummary(content, summary: summary(conversation, key: key, model: model, viewStore: viewStore), needsClockTick: needsClockTick)
    }

    /// The message card still waits for Send: the hub's fields, the inbox's word on the item, and Later.
    private static func messageWaits(_ item: FeedItem, store: TasksStore) -> Bool {
        guard item.kind == .message, let id = item.ref,
              item.sentAt == nil, item.dismissedAt == nil, !store.isLater(item) else { return false }
        return store.messageState(item, itemID: id) == .open
    }

    /// The tray as the hub sorts it (`ActionTrayContent.init(hub:from:)`), its rows looked up one by one, so only what they
    /// name redraws the bar (P5); nil for a hub that does not sort Needs You. The open to-dos are read for one handed out
    /// since the tray.
    private static func hubContent(_ conversation: String, key: SessionKey?, main: String?, includeFinished: Bool, now: Date,
                                   store: TasksStore, model: AppModel) -> ActionTrayContent? {
        guard let tray = store.tray(for: conversation), let needs = tray.entries.needsYou else { return nil }
        let isMain = !(main ?? "").isEmpty && conversation == main
        let group = key?.group ?? model.hub?.group ?? ""
        let manager = conversationManager(conversation, key: key, store: store, model: model)
        let lookup: TodosLogic.SessionLookup = { store.statusSession(SessionKey(group: group, machineID: $0, sessionID: $1), model: model) }

        // the cards the rows ask with: the conversation's own, and those of the rows' Agents
        var cards = Dictionary((key.map { model.interactions(for: $0) } ?? []).map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a })
        func read(_ key: String) {
            let sessions: [SessionKey]
            if key.hasPrefix("task:") {
                sessions = (store.todo(String(key.dropFirst("task:".count)), manager: manager)?.activeAgents ?? [])
                    .map { SessionKey(group: group, machineID: $0.machineID, sessionID: $0.sessionID) }
            } else if key.hasPrefix("agent:"), let slash = key.firstIndex(of: "/") {
                let machine = key[..<slash].dropFirst("agent:".count)
                sessions = [SessionKey(group: group, machineID: String(machine), sessionID: String(key[key.index(after: slash)...]))]
            } else { return }
            for session in sessions { for card in model.aggregateInteractions(for: session) { cards[card.id] = card } }
        }
        for row in needs.rows ?? [] {
            if row.asks != nil { read(row.key.rawValue) }
            for step in row.steps ?? [] where step.asks != nil { read(step.key.rawValue) }
            let id = String(row.key.rawValue.dropFirst("card:".count))
            // a card on no Agent has no session to read it by
            if row.key.rawValue.hasPrefix("card:"), cards[id] == nil {
                cards[id] = model.pendingInteractions.first { $0.id == id && $0.group == group && $0.isSessionless }
            }
        }
        let messages = Dictionary(store.messageItems(for: conversation).map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a })
        return ActionTrayContent(hub: tray, from: HubTraySource(
            conversation: conversation, main: main, group: group, now: now,
            todo: { store.todo($0, manager: manager) },
            gone: { store.todoLookupState($0, manager: manager) == .gone },
            view: { store.todoView($0, manager: manager) },
            open: (isMain ? store.openOrFailedTodosAll : store.openOrFailedTodos(of: conversation))
                .filter { store.matchesManager($0.manager, conversationManager: manager) },
            lookup: lookup, going: isMain ? model.goingAgents : [], plans: store.plans(for: conversation),
            card: { cards[$0] }, holds: { model.hasInteraction($0, group: group) }, ended: { model.hasEndedInteraction($0, group: group) },
            deleted: store.trayDeleted(conversation),
            message: { id in
                guard let item = messages[id] else { return store.messageOver(id) ? .over : .unread }
                guard let ref = item.ref, messageWaits(item, store: store) else { return .over }
                return .row(.message(feedID: id, itemID: ref))
            },
            decisionHidden: { store.decisionHidden($0) }
        ), includeFinished: includeFinished)
    }

    static func content(
        _ conversation: String,
        key: SessionKey? = nil,
        main mainOverride: String? = nil,
        includeVerificationBatch: Bool = false,
        includeRunningSyncState: Bool = true,
        now: Date = .now,
        store: TasksStore = .shared,
        model: AppModel = .shared,
        viewStore: AssistantViewsStore = .shared
    ) -> ActionTrayContent {
        let main = mainOverride ?? model.assistantMain?.sessionID
        let isMain = !(main ?? "").isEmpty && conversation == main
        let convManager = Self.conversationManager(conversation, key: key, store: store, model: model)
        var content = hubContent(conversation, key: key, main: main, includeFinished: true, now: now, store: store, model: model)
            ?? sortedHere(conversation, key: key, main: main, now: now, store: store, model: model)
        if includeVerificationBatch, model.api != nil {
            let group = key?.group ?? model.hub?.group ?? ""
            var todos: [String: TodoItem] = [:]
            for case .entry(.task(let id, _, _)) in content.verify { todos[id] = store.todo(id, manager: convManager) }
            content.verificationBatch = AcceptAllVerifications.request(conversation: conversation, main: main, group: group, rows: content.verify,
                todos: todos, interactions: scopedInteractions(for: Array(todos.values), going: [], group: group, model: model))
        }
        // The main conversation, while it folds background rounds, groups Needs You by supervising conversation.
        content.groupNeedsYou(isMain && model.mainBackgroundFolded,
                              conversation: conversation, origin: { store.todo($0, manager: convManager)?.origin },
                              title: { id in
                                  if let name = model.directionNames[id] { return name }
                                  let title = model.assistantConfig?.conversations.first(where: { $0.sessionID == id })?.title
                                  return title == "Claude Code" ? nil : title
                              })
        content.summary = summary(conversation, key: key, model: model, viewStore: viewStore)
        if includeRunningSyncState {
            content.runningSyncState = ActionTrayContent.resolveRunningSyncState(
                runningCount: content.count(.running),
                visibleRunningRows: content.running.count,
                missingTaskIDs: content.missingRunningTaskIDs,
                lookupState: { store.todoLookupState($0, manager: convManager) },
                isReloading: { store.isReloadingRunningTasks(for: conversation) || !store.hasLoadedTodosOnce }
            )
        }
        return content
    }

    /// The tray against a hub that does not sort Needs You: this app sorts the entries itself (`AssistantEntries.split`) and
    /// lays what the hub does say over them.
    private static func sortedHere(_ conversation: String, key: SessionKey?, main: String?, now: Date,
                                   store: TasksStore, model: AppModel) -> ActionTrayContent {
        let isMain = !(main ?? "").isEmpty && conversation == main
        let group = key?.group ?? model.hub?.group ?? ""
        let convManager = Self.conversationManager(conversation, key: key, store: store, model: model)
        let serverTray = store.tray(for: conversation)
        let scopedPlans = store.plans(for: conversation)
        let taskRefDates = store.taskRefDates(for: conversation)
        let messages = store.messageItems(for: conversation)
        let going = isMain ? model.goingAgents : []
        let todos = scopedCandidates(
            conversation: conversation, manager: convManager, isMain: isMain, includeClosed: true,
            scopedPlans: scopedPlans, taskRefDates: taskRefDates, serverTray: serverTray, store: store
        )
        let todosByID = Dictionary(todos.map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a })
        var views: [String: TodoSummary] = [:]
        var supersededIDs = Set<String>()
        for todo in todos {
            let view = store.todoView(todo.id, manager: convManager)
            if let view { views[todo.id] = view }
            if (todo.failedToStart || view?.isSuperseded == true), store.supersededInfo(for: todo) != nil {
                supersededIDs.insert(todo.id)
            }
        }
        let taskSessions = todos.filter { $0.doneAt == nil || $0.failedToStart }.flatMap { store.statusSessions($0, group: group, model: model) }
        let interactions = scopedInteractions(for: todos, going: going, group: group, model: model)
        // Only the tasks' own agents, which is all a task's status reads, and the agents going on as the dock had them: the
        // bar must not follow every agent's push (AllSessionsReadersTests, #3446).
        let entries = AssistantEntries.split(
            conversation: conversation, main: main, group: group, todos: todos,
            sessions: taskSessions,
            interactions: interactions, plans: scopedPlans,
            feed: messages, now: now, restored: TodoRestores.load(), going: going,
            views: views,
            messageWaits: { messageWaits($0, store: store) },
            decisionHidden: { store.decisionHidden($0) }, directUserOnly: isMain,
            taskRefDates: taskRefDates,
            precomputedSuperseded: supersededIDs,
            precomputedManualTodos: isMain ? store.manualTodoIDs : [],
            precomputedTaskAgents: isMain ? activeOriginTaskAgentKeys(group: group, store: store) : [],
            parentOf: { todosByID[$0]?.partOf ?? store.todo($0, manager: convManager)?.partOf },
            todoOf: { store.todo($0, manager: convManager) }
        )
        let asks = (key.map { model.interactions(for: $0) } ?? [])
            .filter { !isMain || Supervision.directUserRequest($0) }
            .sorted { ($0.createdAt ?? .distantPast) < ($1.createdAt ?? .distantPast) }
        var content = ActionTrayContent(entries, asks: asks.map(ActionTrayContent.Ask.init(_:)))
        content.foldRunning { todosByID[$0]?.partOf ?? store.todo($0, manager: convManager)?.partOf }
        let taskLookup = TodosLogic.makeSessionLookup(taskSessions)
        let lookup: TodosLogic.SessionLookup = { machineID, sessionID in
            taskLookup(machineID, sessionID)
                ?? model.session(SessionKey(group: group, machineID: machineID, sessionID: sessionID))
        }
        content.applyServerTray(serverTray, todos: todosByID, going: going,
                                lookup: lookup, plans: scopedPlans, group: group)
        return content
    }

    /// Where the conversation's live cards are kept (`AssistantViewsStore`): its own hub group's.
    static func summaryScope(_ conversation: String, key: SessionKey?, model: AppModel = .shared) -> AssistantViewScope {
        AssistantViewScope(group: key?.group ?? model.hub?.group ?? "", conversation: conversation)
    }

    /// The conversation's progress summary (#25535), the card the hub pins (per-scope cell, P5).
    static func summary(_ conversation: String, key: SessionKey?, model: AppModel = .shared,
                        viewStore: AssistantViewsStore = .shared) -> ExtensionAssistantView? {
        SummaryCard.card(viewStore.snapshots(for: summaryScope(conversation, key: key, model: model)))
    }

    /// `new`: Summary's card still needs the owner's look (`needs_look`, #24076): a purple ring inside the capsule and a
    /// dot after its number, nothing breathing; VoiceOver says New.
    /// `number`: what it writes beside its name; at zero its mark is faded and nothing is written.
    private func entry(_ tray: ActionTray, number: Int, new: Bool = false) -> some View {
        let selected = open == tray, quiet = number == 0
        // As the web's entries (#24551; #26826, the owner's 7a): the open one is the segmented control's raised segment,
        // each leads with its mark (faded while empty), and what waits on the owner or runs is in the ink. Needs You stands
        // out by its blue mark and its count, on the same fill as the rest (it was the only blue capsule, #16165).
        let look: DockCapsule.Look = selected ? .selected : (!quiet && (tray == .needsYou || tray == .running) ? .active : .plain)
        return Button {
            Haptics.tap()
            withAnimation(Theme.Motion.state) { open = selected ? nil : tray }
        } label: {
            HStack(spacing: Theme.Space.xs) {
                ActionBarEntryMark(kind: Self.mark(tray), quiet: quiet)
                Text(tray.title)
                if let text = Self.entryText(number) {
                    Text(text).monospacedDigit()
                        .font(tray == .needsYou ? Theme.Font.captionStrong : Theme.Font.captionMedium)
                        .foregroundStyle(tray == .needsYou ? AnyShapeStyle(AgentState.needsYou.tone.text) : AnyShapeStyle(.secondary))
                }
                if new, !selected {
                    Circle()
                        .fill(Theme.accent)
                        .scaledFrame(width: Theme.Size.dotXS, height: Theme.Size.dotXS)
                        .accessibilityHidden(true)
                }
            }
            .dockCapsule(look)
            .overlay {
                if new, !selected {
                    Capsule().strokeBorder(Theme.Hue.purple, lineWidth: Theme.Size.lineMedium)
                }
            }
            // On the page under its see-through fill: the chat fading out behind the row does not read through the
            // words (#3696); with nothing behind, the same pixels as before.
            .background(Theme.pageBackground, in: .capsule)
            .fixedSize()
        }
        .buttonStyle(.plain)
        .accessibilityAddTraits(selected ? .isSelected : [])
        .accessibilityValue(new ? String(localized: "New [Summary]") : "")
        .accessibilityIdentifier("action-bar.\(tray.rawValue)")
    }

    /// A tray's number as its entry writes it: whole, as the web's, never "99+"; nothing at zero.
    nonisolated static func entryText(_ number: Int) -> String? {
        number > 0 ? "\(number)" : nil
    }

    /// The same number after the open tray's title.
    nonisolated static func headerText(_ number: Int) -> String {
        entryText(number).map { " · \($0)" } ?? ""
    }

    /// An entry's mark, the web's `TRAY_DOT`: Needs You blue, In Progress the Working mark, To Verify orange,
    /// Waiting & Persona Reviewing neutral grey, Finished green and Summary purple.
    static func mark(_ tray: ActionTray) -> ActionBarEntryMark.Kind {
        switch tray {
        case .needsYou: .dot(StatusPalette.needsYou.dot)
        case .running: .working
        case .verify: .dot(Theme.caution)
        case .parked, .review: .dot(StatusPalette.idle.dot)
        case .finished: .dot(Theme.positive)
        case .summary: .dot(Theme.Hue.purple)
        }
    }

    @ViewBuilder private func trayHeader(_ title: String, tray: ActionTray, content: ActionTrayContent) -> some View {
        // The count uses the quiet ink that still reads at 4.5:1 (#25573).
        let heading = (Text(title).foregroundStyle(.primary)
            + Text(Self.headerText(content.count(tray))).foregroundStyle(Theme.Reply.secondaryInk))
            .font(Theme.Font.sectionHeader).monospacedDigit().lineLimit(1)
            .accessibilityAddTraits(.isHeader)
            .accessibilityIdentifier("action-tray.title")
        let finished = finishedLink(tray, content: content)
        let board = Button {
            open = nil
            store.showBoard = true
        } label: {
            HStack(spacing: Theme.Space.xxs) {
                Text("All Tasks [Action Tray]").lineLimit(1)
                ThemedIcon(Theme.Icon.disclosure).font(Theme.Font.caption)
            }
            .font(Theme.Font.captionMedium).foregroundStyle(.secondary).fixedSize()
            .tapTargetHeight()
            .contentShape(.rect)
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier("action-tray.board")
        let close = Button {
            withAnimation(Theme.Motion.state) { open = nil }
        } label: {
            ThemedIcon(Theme.Icon.close).font(Theme.Font.captionStrong).foregroundStyle(.secondary)
                .scaledFrame(width: Theme.Size.wellXS, height: Theme.Size.wellXS)
                .contentShape(.rect)
                .tapTargetOutset(.all)
        }
        .buttonStyle(.plain)
        .accessibilityLabel("Close")
        .accessibilityIdentifier("action-tray.close")

        let batch = acceptingAll?.conversation == conversation ? acceptingAll : content.verificationBatch
        if tray == .verify, let batch {
            let accept = acceptAllButton(batch)
            ViewThatFits(in: .horizontal) {
                HStack(spacing: Theme.Space.s) {
                    heading.fixedSize()
                    Spacer(minLength: Theme.Space.s)
                    finished
                    accept
                    board
                    close
                }
                VStack(alignment: .trailing, spacing: Theme.Space.flush) {
                    HStack(spacing: Theme.Space.s) {
                        heading
                        Spacer(minLength: Theme.Space.s)
                        finished
                        close
                    }
                    HStack(spacing: Theme.Space.s) {
                        accept
                        board
                    }
                }
            }
        } else {
            HStack(spacing: Theme.Space.s) {
                heading
                Spacer(minLength: Theme.Space.s)
                finished
                if tray != .summary { board }
                close
            }
        }
    }

    @ViewBuilder private func finishedLink(_ tray: ActionTray, content: ActionTrayContent) -> some View {
        if content.offersFinishedLink(for: tray) {
            Button {
                Haptics.tap()
                withAnimation(Theme.Motion.state) { open = .finished }
            } label: {
                HStack(spacing: Theme.Space.xs) {
                    if content.finished.contains(where: \.fresh) {
                        StatusDot(state: .unread, size: Theme.Size.dot)
                    }
                    Text(ActionTray.finished.title)
                    if let text = Self.entryText(content.count(.finished)) { Text(text).monospacedDigit() }
                }
                .dockCapsule()
                .fixedSize()
                .tapTargetHeight()
                .contentShape(.rect)
            }
            .buttonStyle(.plain)
            .accessibilityIdentifier("action-tray.finished-link")
        }
    }

    private func acceptAllButton(_ request: AcceptAllVerifications.Request) -> some View {
        Button {
            Haptics.tap()
            acceptAllConfirmation = request
        } label: {
            HStack(spacing: Theme.Space.xs) {
                if acceptingAll != nil {
                    ProgressView().controlSize(.mini).tint(Theme.onSolid).accessibilityHidden(true)
                }
                Text("Accept All \(request.items.count)")
            }
            .dockCapsule(.selected)
            .fixedSize()
            .tapTargetHeight()
            .contentShape(.rect)
        }
        .buttonStyle(.plain)
        .disabled(acceptingAll != nil)
        .accessibilityValue(acceptingAll == nil ? Text(verbatim: "") : Text("Working"))
        .accessibilityIdentifier("action-tray.accept-all")
    }

    private func acceptAll(_ request: AcceptAllVerifications.Request) async {
        guard acceptingAll == nil else { return }
        let model = AppModel.shared
        guard let api = model.api else {
            model.toast = Toast(String(localized: "Not connected to a hub [Todo Store 04f822]"), style: .error)
            return
        }
        acceptingAll = request
        defer {
            acceptingAll = nil
            store.reloadTodos()
        }
        do {
            let reply = try await api.acceptVerifications(conversation: request.conversation, items: request.items)
            if reply.remaining == 0 {
                model.toast = Toast(String(localized: "\(reply.verified) verified"), style: .success)
            } else {
                model.toast = Toast(String(localized: "\(reply.verified) verified · \(reply.remaining) still to review"))
            }
        } catch let error as APIError where error.status == 404 {
            model.toast = Toast(String(localized: "Accept All needs a hub update. You can still accept tasks one by one."))
        } catch {
            model.toast = Toast(String(localized: "Couldn't accept tasks. Try again or accept them one by one."), style: .error)
        }
    }

    private func tray(_ tray: ActionTray, _ content: ActionTrayContent) -> some View {
        let rows = content.rows(tray)
        // Summary's tray is named by its card (#25535): "While you were away · 3".
        let title = tray == .summary ? content.summary?.view.title.flatMap { $0.isEmpty ? nil : $0 } ?? tray.title : tray.title
        let hasFoldedBacklog = tray == .running && (!content.foldedBacklog.isEmpty || content.backlogCount > 0)
        let runningStatus = tray == .running ? content.runningSyncState : .ready
        let empty = tray == .summary ? content.summary == nil : rows.isEmpty && !hasFoldedBacklog && runningStatus == .ready
        // what the open tray lists and this device has not got; In Progress's fold draws the waiting tasks too
        let missing = tray == .running ? (content.missing[.running] ?? content.missingRunningTaskIDs) + (content.missing[.parked] ?? [])
            : content.missing[tray] ?? []
        let toRead = tray == .needsYou ? content.toRead : []
        return VStack(alignment: .leading, spacing: 0) {
            trayHeader(title, tray: tray, content: content)
                .tapTargetHeight()
                .padding(.leading, Theme.Space.m)
                .padding(.trailing, Theme.Space.s)
            if empty {
                Text(tray.empty).font(Theme.Font.caption).foregroundStyle(.secondary).lineLimit(2)
                    .padding(.horizontal, Theme.Space.m)
                    .padding(.bottom, Theme.Space.m)
                    .accessibilityIdentifier("action-tray.empty")
            } else if tray == .running, rows.isEmpty, runningStatus != .ready, !hasFoldedBacklog {
                runningSyncPlaceholder(
                    runningStatus,
                    missingIDs: content.missingRunningTaskIDs,
                    hasMissingAgents: !content.missingRunningAgentKeys.isEmpty
                )
                    .padding(.horizontal, Theme.Space.m)
                    .padding(.bottom, Theme.Space.m)
            } else {
                let maxCap = tray == .summary ? Theme.Size.box380 : listCap(pinned: tray == .needsYou && pinnedPlan(rows) != nil)
                let initialRowCount: Int = {
                    switch tray {
                    case .finished: return content.finished.count
                    case .summary: return 6
                    case .needsYou where !content.needsYouGroups.isEmpty:
                        return content.needsYouGroups.reduce(0) { $0 + ($1.title == nil ? 0 : 1) + $1.rows.count }
                    default:
                        return max(rows.count, hasFoldedBacklog ? 1 : 0) + (hasFoldedBacklog ? 1 : 0)
                    }
                }()
                let estimatedInitial = min(maxCap, max(Theme.Size.tapTarget, CGFloat(max(initialRowCount, 1)) * 56))
                let measuredHeight = measuredList?.tray == tray ? (measuredList?.height ?? 0) : 0
                let cap = measuredHeight > 0 ? min(measuredHeight, maxCap) : estimatedInitial
                let measureCeiling = Theme.Size.box380 + Theme.Size.box56 + 1
                // As tall as its rows; past the cap they scroll inside the tray, the bar stays where it is.
                ScrollViewReader { proxy in
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 0) {
                        if tray == .needsYou, !content.needsYouGroups.isEmpty {
                            ForEach(content.needsYouGroups) { group in
                                if let title = group.title {
                                    // The tray's own header style: a group reads as a section of the tray.
                                    Text(title).font(Theme.Font.sectionHeader).foregroundStyle(.secondary).lineLimit(1)
                                        .padding(.horizontal, Theme.Space.m)
                                        .padding(.top, Theme.Space.s)
                                        .accessibilityAddTraits(.isHeader)
                                        .accessibilityIdentifier("action-tray.group")
                                }
                                ForEach(group.rows) { row($0, in: content) }
                            }
                        } else if tray == .finished {
                            ForEach(content.finished) { finishedRow($0, in: content) }
                        } else if tray == .summary, let card = content.summary {
                            summaryBody(card)
                        } else {
                            if tray == .running, rows.isEmpty, hasFoldedBacklog {
                                if runningStatus != .ready {
                                    runningSyncPlaceholder(
                                        runningStatus,
                                        missingIDs: content.missingRunningTaskIDs,
                                        hasMissingAgents: !content.missingRunningAgentKeys.isEmpty
                                    )
                                        .padding(.horizontal, Theme.Space.m)
                                        .padding(.vertical, Theme.Space.s)
                                } else {
                                    Text(tray.empty).font(Theme.Font.caption).foregroundStyle(.secondary).lineLimit(2)
                                        .padding(.horizontal, Theme.Space.m)
                                        .padding(.vertical, Theme.Space.s)
                                }
                            } else {
                                ForEach(rows) { row($0, in: content, allowDirectAgent: tray == .running) }
                            }
                        }
                        if hasFoldedBacklog { waitingAndTodosFold(content) }
                    }
                    .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { h in
                        // Clamp above a fixed ceiling above every possible maxCap so off-screen LazyVStack height
                        // estimates while scrolling never redraw the bar, without losing precision across dynamic maxCaps.
                        let clamped = min(h, measureCeiling)
                        if measuredList?.tray != tray || abs(clamped - (measuredList?.height ?? 0)) >= 1 {
                            measuredList = (tray, clamped)
                        }
                    }
                }
                .id(tray)
                .scrollBounceBehavior(.basedOnSize)
                // A row that opened in place scrolls to the top of the tray: its card is taller than the tray.
                .onChange(of: expanded) { old, new in
                    guard let id = new.subtracting(old).first else { return }
                    withAnimation(Theme.Motion.state) { proxy.scrollTo(id, anchor: .top) }
                }
                .frame(height: cap)
                // a row the cap cuts fades out above the bar instead of being sliced
                .mask {
                    let fade = measuredHeight > cap && cap > 0 ? min(1, Theme.Space.xxl / cap) : 0
                    LinearGradient(stops: [.init(color: .black, location: 1 - fade), .init(color: .black.opacity(fade == 0 ? 1 : 0), location: 1)],
                                   startPoint: .top, endPoint: .bottom)
                }
                }
                .padding(.bottom, Theme.Space.xs)
                if tray == .needsYou, let (plan, choices) = pinnedPlan(rows) {
                    Divider().padding(.horizontal, Theme.Space.m)
                    PlanActions(plan: plan, choices: choices)
                        .padding(.horizontal, Theme.Space.l)
                        .padding(.vertical, Theme.Space.s)
                        .accessibilityIdentifier("action-tray.plan-actions")
                }
            }
        }
        .task(id: missing) {
            guard !missing.isEmpty else { return }
            store.syncMissingRunningTasks(for: conversation, ids: missing, force: false)
        }
        .task(id: TrayReading(keys: toRead, tray: tray == .needsYou ? store.tray(for: conversation)?.stamp : nil,
                               link: tray == .needsYou ? store.trayConnection(for: conversation) : nil, retries: trayRetries)) {
            guard tray == .needsYou else { return }
            // again while the tray is open and a row still has not got its content, until the hub's whole list is read without it
            while !Task.isCancelled, let next = await store.readTrayContents(for: conversation, keys: toRead) {
                try? await Task.sleep(for: .seconds(max(1, next.timeIntervalSinceNow)))
            }
        }
        .surface(in: .rect(cornerRadius: Theme.Radius.panel, style: .continuous))
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("action-tray.\(tray.rawValue)")
    }

    @ViewBuilder
    private func runningSyncPlaceholder(_ state: ActionTrayContent.RunningSyncState, missingIDs: [String], hasMissingAgents: Bool = false) -> some View {
        switch state {
        case .syncing:
            HStack(spacing: Theme.Space.s) {
                ProgressView().controlSize(.small).accessibilityHidden(true)
                Text("Syncing in-progress tasks…").font(Theme.Font.caption).foregroundStyle(.secondary).lineLimit(2)
            }
            .accessibilityElement(children: .combine)
            .accessibilityIdentifier("action-tray.running-syncing")
        case .failed:
            let onRetry = {
                Haptics.tap()
                store.syncMissingRunningTasks(
                    for: conversation,
                    ids: missingIDs,
                    force: true,
                    hasMissingAgents: hasMissingAgents
                )
            }
            HStack(spacing: Theme.Space.s) {
                Text("Couldn't load in-progress tasks").font(Theme.Font.caption).foregroundStyle(.secondary).lineLimit(2)
                Spacer(minLength: Theme.Space.s)
                Button(action: onRetry) {
                    Text("Retry")
                        .font(Theme.Font.captionMedium)
                        .lineLimit(1)
                        .dockCapsule()
                        .fixedSize()
                        .tapTargetHeight()
                        .contentShape(.rect)
                }
                .buttonStyle(.plain)
                .accessibilityIdentifier("action-tray.running-retry")
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("action-tray.running-failed")
        case .ready:
            EmptyView()
        }
    }

    @ViewBuilder private func row(_ row: ActionTrayContent.Row, in content: ActionTrayContent, allowDirectAgent: Bool = false) -> some View {
        switch row {
        case _ where content.unread.contains(row.id):
            unreadRow(row.id, content: content.toRead.contains(row.id))
        case .ask(let ask):
            // The card itself is right below the bar: the row closes the tray to show it.
            Button {
                withAnimation(Theme.Motion.state) {
                    open = nil
                    dock?.show(ask.id) // the pager, on that card (#12831)
                }
            } label: {
                line(title: ask.title, detail: StateName.needsYou.text, tint: AgentState.needsYou.tone.text, trail: .open) {
                    ThemedIcon(Theme.Icon.askFirst).font(Theme.Font.labelStrong).foregroundStyle(AgentState.needsYou.tone.text)
                }
            }
            .buttonStyle(.plain)
            .accessibilityIdentifier("action-tray.ask")
        case .card(let ask):
            // on no Agent, so in no chat: answered right here
            if let card = AppModel.shared.pendingInteractions.first(where: { $0.id == ask.id && $0.isSessionless }) {
                opening(row.id, title: ask.title, detail: StateName.needsYou.text, subtitle: card.placeLine(machine: nil),
                        mark: { ThemedIcon(Theme.Icon.askFirst).font(Theme.Font.labelStrong).foregroundStyle(AgentState.needsYou.tone.text) }) {
                    InteractionPanel(interaction: card)
                        .disabled(!AppModel.shared.canAnswer(card))
                        .padding(.horizontal, Theme.Space.s)
                        .padding(.bottom, Theme.Space.s)
                        .accessibilityIdentifier("action-tray.card")
                }
            }
        case .entry(let entry):
            self.entry(entry, in: content, allowDirectAgent: allowDirectAgent)
        }
    }

    /// A row the hub lists that this device has not got: it keeps its place, so the rows are as many as the number, and is
    /// read by its id (`syncMissingRunningTasks`; `content`: its card, plan or message, `readTrayContents`); Retry when
    /// that failed. One the hub's whole list does not have is likely handled: the row says so until the hub's next tray.
    @ViewBuilder private func unreadRow(_ id: String, content: Bool = false) -> some View {
        let taskID = id.hasPrefix("task:") ? String(id.dropFirst("task:".count)) : nil
        let failed = content ? store.trayContentFailed(id, for: conversation)
            : taskID.map { store.todoLookupState($0, manager: Self.conversationManager(conversation, key: key, store: store, model: .shared)) == .failed }
            ?? !store.isReloadingRunningTasks(for: conversation)
        let over = content && store.trayContentOver(id, for: conversation)
        let retry = {
            Haptics.tap()
            if content {
                Task {
                    await store.readTrayContents(for: conversation, keys: [id], force: true)
                    trayRetries += 1
                }
            } else {
                store.syncMissingRunningTasks(for: conversation, ids: taskID.map { [$0] } ?? [], force: true, hasMissingAgents: taskID == nil)
            }
        }
        HStack(spacing: Theme.Space.s) {
            if failed {
                Text(over ? "Probably handled already, waiting for an update [Action Bar]"
                    : content ? "Couldn't Load Item [Tasks Kernel]" : "Couldn't load this task [Action Bar]").font(Theme.Font.caption).foregroundStyle(.secondary).lineLimit(2)
                Spacer(minLength: Theme.Space.s)
                Button(action: retry) {
                    Text(over ? "Refresh" : "Retry").font(Theme.Font.captionMedium).lineLimit(1).dockCapsule().fixedSize().tapTargetHeight().contentShape(.rect)
                }
                .buttonStyle(.plain)
                .accessibilityIdentifier("action-tray.unread-retry")
            } else {
                ProgressView().controlSize(.small).accessibilityHidden(true)
                Text(content ? "Loading…" : "Loading this task… [Action Bar]").font(Theme.Font.caption).foregroundStyle(.secondary).lineLimit(2)
            }
        }
        .padding(.horizontal, Theme.Space.m)
        .tapTargetHeight()
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: failed ? .contain : .combine)
        .accessibilityIdentifier("action-tray.unread")
    }

    /// A row that puts the tray away and opens the details of its task or of its Agent.
    private func detailsRow<Line: View>(task: String? = nil, agent: SessionKey? = nil, @ViewBuilder line: () -> Line) -> some View {
        Button {
            open = nil
            if let task { store.detailTask = task }
            if let agent { store.detailAgent = agent }
        } label: {
            line()
        }
        .buttonStyle(.plain)
    }

    /// The waiting steps a Needs You task carries, under its opened row: each opens its own details, where it is answered.
    @ViewBuilder private func waitingSteps(_ row: AssistantEntries.Row, in content: ActionTrayContent) -> some View {
        let manager = Self.conversationManager(conversation, key: key, store: store, model: .shared)
        ForEach(content.steps[row.id] ?? [], id: \.self) { id in
            if let step = store.todo(id, manager: manager) {
                detailsRow(task: id) {
                    line(title: step.title, detail: StateName.needsYou.text, tint: AgentState.needsYou.tone.text,
                         subtitle: TaskAsk.line(store.interactions(step)) ?? step.openAsk?.verdict, trail: .open) {
                        TaskMark(state: .needsYou)
                    }
                }
                .accessibilityIdentifier("action-tray.waiting-step")
            } else {
                unreadRow("task:" + id)
            }
        }
    }

    /// Summary's tray under its header (#25535): the card's status line (its update time, "No new progress."), then the
    /// card itself in its pinned look (`assistantCardPinned`: no title or status of its own, no frame), whose View and
    /// confirm lead to the confirmation page as they always did.
    private func summaryBody(_ card: ExtensionAssistantView) -> some View {
        let scope = Self.summaryScope(conversation, key: key)
        let location = AssistantCardLocation(key: card.id, scope: scope)
        let status = SummaryCard.status(card.view)
        return VStack(alignment: .leading, spacing: Theme.Space.s) {
            if !status.isEmpty {
                Text(status).font(Theme.Font.label.monospacedDigit()).foregroundStyle(.secondary).lineLimit(1)
                    .accessibilityIdentifier("action-tray.summary-status")
            }
            InteractiveAssistantViewCard(view: card.view, version: card.version,
                registered: AppModel.shared.features(scope.group).contains("assistant_views"),
                location: location, deps: .live(location))
                .environment(\.assistantCardPinned, true)
        }
        .padding(.horizontal, Theme.Space.m)
        .padding(.bottom, Theme.Space.s)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("action-tray.summary-card")
    }

    /// Folded rows get a short list; an opened card a taller one, and with the plan bar under it room for the next row whole.
    private func listCap(pinned: Bool) -> CGFloat {
        expanded.isEmpty ? Theme.Size.box280 : Theme.Size.box380 + (pinned ? Theme.Size.box56 : 0)
    }

    /// The open plan whose row is opened (only one is at a time): its buttons stay under the list.
    private func pinnedPlan(_ rows: [ActionTrayContent.Row]) -> (TaskPlan, PlanChoices)? {
        for row in rows {
            guard case .entry(.plan(let id)) = row, expanded.contains("plan:" + id), let choices = planChoices["plan:" + id],
                  let plan = store.plan(id), plan.state == .open else { continue }
            return (plan, choices)
        }
        return nil
    }

    /// A Needs You or To Verify row that opens in place: folded it is a line (mark, words, a chevron), opened it is the
    /// card that answers it, right under the line. Another row opening does not close it (except a plan, there is one
    /// plan bar), and a message or brief card drawn once stays in the tree, folded to nothing, so its edit is still there.
    /// `keepsSubtitle`: the line keeps its second line open too (a task's why it stopped, what it waits for).
    private func opening<Mark: View, Card: View>(_ id: String, title: String, detail: String,
                                                 tint: Color? = AgentState.needsYou.tone.text, subtitle: String?,
                                                 subtitleTint: Color? = nil, subtitleLines: Int? = 2, keepsSubtitle: Bool = false,
                                                 @ViewBuilder mark: () -> Mark, @ViewBuilder card: () -> Card) -> some View {
        let isOpen = expanded.contains(id)
        return VStack(alignment: .leading, spacing: 0) {
            Button {
                Haptics.tap()
                if !isOpen {
                    drawn.insert(id)
                    if id.hasPrefix("plan:"), planChoices[id] == nil { planChoices[id] = PlanChoices() }
                }
                withAnimation(Theme.Motion.state) {
                    if isOpen {
                        expanded.remove(id)
                        // a plan card is not kept: its choices are in `planChoices`, and a folded card would go on reading the stores
                        if id.hasPrefix("plan:") { drawn.remove(id) }
                    } else {
                        // one plan at a time: its Start / Edit / Don't Start are the bar under the list, and there is one bar
                        if id.hasPrefix("plan:") {
                            for other in expanded where other.hasPrefix("plan:") { expanded.remove(other); drawn.remove(other) }
                        }
                        expanded.insert(id)
                    }
                }
            } label: {
                line(title: title, detail: detail, tint: tint, subtitle: isOpen && !keepsSubtitle ? nil : subtitle, subtitleTint: subtitleTint,
                     subtitleLines: subtitleLines, trail: isOpen ? .expanded : .folded, mark: mark)
            }
            .buttonStyle(.plain)
            .accessibilityValue(isOpen ? String(localized: "Expanded") : String(localized: "Collapsed"))
            .accessibilityIdentifier(isOpen ? "action-tray.row.open" : "action-tray.row")
            if drawn.contains(id) {
                card()
                    .frame(height: isOpen ? nil : 0, alignment: .top)
                    .clipped()
                    .opacity(isOpen ? 1 : 0)
                    .allowsHitTesting(isOpen)
                    .accessibilityHidden(!isOpen)
            }
        }
        .id(id)
    }

    @ViewBuilder private func entry(_ row: AssistantEntries.Row, in content: ActionTrayContent, allowDirectAgent: Bool = false) -> some View {
        let convManager = Self.conversationManager(conversation, key: key, store: store, model: .shared)
        let placementWaits = content.placementWaits
        switch row {
        case _ where content.unread.contains(row.id):
            unreadRow(row.id)
        case .task(let id, let status, let agents):
            if let todo = store.todo(id, manager: convManager) {
                let state = status.taskState
                // What the row says it is at: the hub's word, the Tasks page's for the same task. Nil from an older hub: the row
                // then says what the task's Agents are at.
                let hub = CoreTaskStatus(todo)
                let mark = AssistantEntries.markStatus(todo, status, hub: hub)
                let isStarting = content.starting.contains(id)
                let activity = AssistantTrayActivity(sessions: store.sessions(todo))
                if AssistantEntries.isCalmUserCheck(todo) {
                    // Calm To Verify row (#23511): warm indicator dot, real conclusion subtitle, shared DisclosureChevron,
                    // opening in place into summary + deliverables preview + folded criteria + Open / Return / Pass.
                    let ask = todo.openAsk
                    let recheck = todo.supervision?.acceptanceRecheck
                    let summary = recheck?.headline ?? ToVerifyPresentation.summary(todo: todo, ask: ask, row: ask?.row(for: todo)).text
                    let rowDetail = recheck != nil ? TaskSupervision.AcceptanceRecheck.waitingBadge : hub?.title ?? String(localized: "To Verify")
                    opening(row.id, title: todo.title, detail: rowDetail, tint: nil, subtitle: summary,
                            mark: {
                                Circle()
                                    .fill(Theme.caution)
                                    .scaledFrame(width: Theme.Size.dot, height: Theme.Size.dot)
                                    .accessibilityIdentifier("action-tray.verify-mark")
                            }) {
                        ToVerifyCardView(todo: todo, ask: ask, group: AppModel.shared.hub?.group ?? "", open: {
                            open = nil
                            store.detailTask = id
                        }, showsTitle: false)
                        .padding(.horizontal, Theme.Space.m)
                    }
                } else if let ask = todo.openAsk, todo.doneAt == nil {
                    // an owner decision or a to-do to verify: folded to a line, opened it is its Accept row, or the answerable
                    // decision row when the hub sent its options (`TodoAskRow`)
                    let word = ask.row(for: todo).isDecision ? String(localized: "Decision") : String(localized: "To Verify")
                    opening(row.id, title: todo.title, detail: hub?.title ?? word, tint: tint(hub, .needsYou),
                            subtitle: ask.verdict, mark: { TaskMark(state: .needsYou) }) {
                        VStack(alignment: .leading, spacing: 0) {
                            TodoAskRow(todo: todo, ask: ask, group: AppModel.shared.hub?.group ?? "", deferrable: true, showsTitle: false,
                                       openedChat: { open = nil })
                                .padding(.horizontal, Theme.Space.m)
                            waitingSteps(row, in: content)
                        }
                    }
                } else if open == .needsYou {
                    // One shape for every Needs You row (as the web's since #24685): a waiting task and a start that failed
                    // fold to their line too; opened, what it waits on, its Continue / Retry / Remove (Mark Done on finished
                    // work held for the owner's OK) and Open Task.
                    let lead = store.leadSession(todo)
                    opening(row.id, title: todo.title,
                            detail: detail(todo, hub, status: status, agents: agents, activity: activity, starting: isStarting),
                            tint: tint(hub, status),
                            subtitle: placementWaits[id] ?? subtitle(todo, status: status, lead: lead, activity: activity, starting: isStarting),
                            subtitleTint: status == .failed || status == .interrupted ? Theme.danger : nil,
                            subtitleLines: TurnErrorReason.invalid(lead) ? nil : 2,
                            keepsSubtitle: true,
                            mark: { taskMark(status: mark, state: state, activity: activity, starting: isStarting) }) {
                        VStack(alignment: .leading, spacing: 0) {
                            // Its line stays over the opened part (what it waits on, why it stopped); the wait's own
                            // words under it where they say more.
                            if let wait = store.waitLine(todo), status == .waiting,
                               wait != subtitle(todo, status: status, lead: lead, activity: activity, starting: isStarting) {
                                Text(wait).font(Theme.Font.caption).foregroundStyle(.secondary)
                                    .fixedSize(horizontal: false, vertical: true)
                                    .padding(.leading, Theme.Space.m + Theme.Size.markM + Theme.Space.s)
                                    .padding(.trailing, Theme.Space.m)
                                    .padding(.bottom, Theme.Space.s)
                                    .accessibilityIdentifier("action-tray.wait-line")
                            }
                            if content.lacking.contains(row.id), todo.delivery?.waitsForOwner != true { unreadRow(row.id, content: true) }
                            waitingSteps(row, in: content)
                            actions(todo, status: status, lead: lead)
                            // finished work held for the owner's OK: nothing here approves it, Mark Done closes the task
                            if todo.delivery?.waitsForOwner == true, todo.doneAt == nil, status != .interrupted {
                                HStack(spacing: Theme.Space.s) {
                                    Color.clear.scaledFrame(width: Theme.Size.markM, height: 0).accessibilityHidden(true)
                                    TrayMarkDone(todo: todo)
                                }
                                .font(Theme.Font.captionStrong)
                                .padding(.horizontal, Theme.Space.m)
                                .padding(.bottom, Theme.Space.s)
                            }
                            TrayOpenTaskButton {
                                open = nil
                                store.detailTask = id
                            }
                        }
                    }
                    .contextMenu { TaskRemoveMenuItem(todo: todo, state: state, pending: $removing) }
                } else {
                    // In Progress (#25668, the web's since #24591 / #24769): the line leads with the step count and says
                    // the step in the owner's language; a row with subtasks, its Agent's checklist or the Agent's own
                    // words opens in place onto them, else it opens the task.
                    let lead = store.leadSession(todo)
                    let steps = RowSteps(todo: todo, lead: lead, children: store.subtaskDescendants(of: todo.id, manager: convManager), state: { store.state($0) },
                                         usageLimit: status == .usageLimit)
                    let said = placementWaits[id] ?? subtitle(todo, status: status, lead: lead, activity: activity, starting: isStarting)
                    // what it is doing: the hub's step in the owner's words; the Agent's own words only on a row that
                    // does not open (where they would have nowhere else to show)
                    let doing = (status == .working || status == .waiting) && placementWaits[id] == nil
                        ? steps.summary ?? (steps.opens ? nil : said) : said
                    let detailWord = detail(todo, hub, status: status, agents: agents, activity: activity, starting: isStarting)
                    if steps.opens {
                        opening(row.id, title: todo.title, detail: detailWord, tint: tint(hub, status),
                                subtitle: steps.line(doing),
                                subtitleTint: status == .failed || status == .interrupted ? Theme.danger : nil,
                                subtitleLines: TurnErrorReason.invalid(lead) ? nil : 2, keepsSubtitle: true,
                                mark: { taskMark(status: mark, state: state, activity: activity, starting: isStarting) }) {
                            VStack(alignment: .leading, spacing: 0) {
                                actions(todo, status: status, lead: lead)
                                RowStepsView(steps: steps, onOpenTask: {
                                    open = nil
                                    store.detailTask = id
                                }, onOpenSubtask: { sub in
                                    open = nil
                                    store.detailTask = sub
                                })
                            }
                            .padding(.bottom, Theme.Space.xs)
                        }
                        .contextMenu { TaskRemoveMenuItem(todo: todo, state: state, pending: $removing) }
                    } else {
                        let activeBindings = todo.activeAgents.filter { ($0.startError ?? "").isEmpty }
                        let directAgentKey: SessionKey? = allowDirectAgent && activeBindings.count == 1
                            ? AppModel.shared.inHub(SessionKey(machineID: activeBindings[0].machineID, sessionID: activeBindings[0].sessionID))
                            : nil
                        VStack(alignment: .leading, spacing: 0) {
                            Button {
                                open = nil
                                if let directAgentKey {
                                    store.detailAgent = directAgentKey
                                } else {
                                    store.detailTask = id
                                }
                            } label: {
                                line(title: todo.title, detail: detailWord, tint: tint(hub, status), subtitle: steps.line(doing),
                                     subtitleTint: status == .failed || status == .interrupted ? Theme.danger : nil,
                                     subtitleLines: TurnErrorReason.invalid(lead) ? nil : 2,
                                     trail: .open, activity: activity) {
                                    taskMark(status: mark, state: state, activity: activity, starting: isStarting)
                                }
                            }
                            .buttonStyle(.plain)
                            .accessibilityIdentifier("action-tray.task")
                            .contextMenu { TaskRemoveMenuItem(todo: todo, state: state, pending: $removing) }
                            actions(todo, status: status, lead: lead)
                        }
                    }
                }
            }
        case .agent(let agent):
            detailsRow(agent: agent.key) {
                line(title: agent.title,
                     detail: agent.isWaiting ? StateName.needsYou.text : (agent.backgroundWaiting && !agent.activity.isActive ? StateName.taskWaiting.text : StateName.working.text),
                     tint: agent.isWaiting ? AgentState.needsYou.tone.text : nil, trail: .open, activity: agent.activity) {
                    if !agent.isWaiting && (agent.activity.isActive || !agent.backgroundWaiting) {
                        WorkingIndicator().accessibilityIdentifier("action-tray.working-mark")
                    } else {
                        StatusDot(state: agent.state, size: Theme.Size.dotL, waiting: agent.backgroundWaiting)
                            .accessibilityIdentifier(agent.backgroundWaiting ? "action-tray.waiting-mark" : "action-tray.state-mark")
                    }
                }
            }
            .accessibilityIdentifier("action-tray.agent")
        case .plan(let id):
            // folded to a line; opened it is the plan card itself: Start, Edit and Don't Start are right there
            if let plan = store.plan(id), let first = plan.tasks.first {
                opening(row.id, title: first.title, detail: plan.tasks.count > 1 ? String(localized: "\(plan.tasks.count) tasks") : String(localized: "Plan"),
                        subtitle: [TaskPlace.machineName(first.machine), first.project].filter { !$0.isEmpty }.joined(separator: " · "),
                        mark: { ThemedIcon(Theme.Icon.taskPlan).font(Theme.Font.labelStrong).foregroundStyle(Theme.accent) }) {
                    PlanCard(plan: plan, choices: planChoices[row.id], actionsPinned: planChoices[row.id] != nil)
                        .padding(.horizontal, Theme.Space.s)
                        .padding(.bottom, Theme.Space.s)
                        .accessibilityIdentifier("action-tray.plan")
                }
            }
        case .message(let feedID, let itemID):
            // folded to a line; opened it is the message card itself: Send, Edit and the ⋯ are right there
            if let item = store.feedItem(feedID, in: conversation) {
                opening(row.id, title: [item.sender, item.chat].compactMap { $0?.isEmpty == false ? $0 : nil }.joined(separator: " · "),
                        detail: String(localized: "Draft Reply"), subtitle: (item.text ?? "").split(separator: "\n").first.map(String.init),
                        mark: { ThemedIcon(item.source == "mail" ? Theme.Icon.mail : Theme.Icon.groupChat).font(Theme.Font.labelStrong).foregroundStyle(Theme.loop) }) {
                    MessageCard(item: item, itemID: itemID, openedChat: { open = nil })
                        .padding(.horizontal, Theme.Space.s)
                        .padding(.bottom, Theme.Space.s)
                        .accessibilityIdentifier("action-tray.message")
                }
            }
        }
    }

    /// Default-collapsed secondary row at the bottom of In Progress: folds not-started, unstaffed queued, 48h+ inactive
    /// and top-level externally waiting/parked tasks into one quiet disclosure with a link to the To-dos board.
    /// Emits direct siblings into the enclosing `LazyVStack` (no nested `LazyVStack`).
    @ViewBuilder private func waitingAndTodosFold(_ content: ActionTrayContent) -> some View {
        let count = max(content.backlogCount, content.foldedBacklog.count)
        Divider().padding(.horizontal, Theme.Space.m)
        Button {
            Haptics.tap()
            withAnimation(Theme.Motion.state) { showFoldedBacklog.toggle() }
        } label: {
            HStack(spacing: Theme.Space.xs) {
                DisclosureChevron(open: showFoldedBacklog)
                    .font(Theme.Font.caption).foregroundStyle(.tertiary)
                Text(String(localized: "actionTray.waitingAndTodos", defaultValue: "Waiting & to-dos (\(count))"))
                    .font(Theme.Font.caption).foregroundStyle(.secondary).monospacedDigit().lineLimit(1)
                Spacer(minLength: 0)
            }
            .padding(.horizontal, Theme.Space.m)
            .tapTargetHeight()
            .frame(maxWidth: .infinity, alignment: .leading)
            .contentShape(.rect)
        }
        .buttonStyle(.plain)
        .accessibilityValue(showFoldedBacklog ? String(localized: "Expanded") : String(localized: "Collapsed"))
        .accessibilityIdentifier("action-tray.waiting-and-todos")
        if showFoldedBacklog {
            ForEach(content.foldedBacklog) { item in
                entry(item, in: content)
            }
            Button {
                open = nil
                store.showBoard = true
            } label: {
                HStack(spacing: Theme.Space.xs) {
                    Text("All Tasks [Action Tray]").font(Theme.Font.captionMedium).lineLimit(1)
                    Spacer(minLength: 0)
                    ThemedIcon(Theme.Icon.disclosure).font(Theme.Font.caption).foregroundStyle(.tertiary)
                }
                .foregroundStyle(.secondary)
                .padding(.horizontal, Theme.Space.m)
                .tapTargetHeight()
                .frame(maxWidth: .infinity, alignment: .leading)
                .contentShape(.rect)
            }
            .buttonStyle(.plain)
            .accessibilityIdentifier("action-tray.folded-board")
        }
    }

    /// A task row's words: the task's status as the hub says it (`CoreTaskStatus`), else what its Agents are at
    /// (`agentsWord`); what a waiting task waits for (#3274), and how many agents it has when more than one (they are listed
    /// in its details, never as rows).
    private func detail(_ todo: TodoItem, _ hub: CoreTaskStatus?, status: AssistantEntries.Status, agents: Int,
                        activity: AssistantTrayActivity, starting: Bool) -> String {
        if hub == nil, activity.isActive, status == .waiting { return StateName.working.text }
        var parts = [hub?.title ?? AssistantEntries.agentsWord(todo, status, lead: store.leadSession(todo), starting: starting, now: .now)]
        if status == .waiting, let waits = store.waitLine(todo) { parts.append(waits) }
        if agents > 1 { parts.append(String(localized: "\(agents) agents")) }
        return parts.joined(separator: " · ")
    }

    /// A task row's status word colour: red for a start that failed, the Needs You colour while it waits for the user (and
    /// everything in that tray does); nil is secondary. Where the row says what its Agents are at (`agentsWord`), red also
    /// for a turn cut off and orange on a usage limit.
    private func tint(_ hub: CoreTaskStatus?, _ status: AssistantEntries.Status) -> Color? {
        if let hub, hub.phase == .idle, hub.idle == .startFailed { return Theme.danger }
        if hub == nil, status == .failed || status == .interrupted { return Theme.danger }
        if hub == nil, status == .usageLimit { return Theme.cautionText }
        let asks = hub.map { $0.phase == .needsYou } ?? (status == .needsYou)
        return asks || open == .needsYou ? AgentState.needsYou.tone.text : nil
    }

    /// The row's second line (docs/design/task-cards.md §3.2): why a stopped task stopped and when it goes on, what a
    /// starting one is doing, what a waiting one waits for, else its last words; nil when there is nothing to add. Under
    /// the hub's word it also says what the word leaves out: a usage limit, a turn cut off, the supervisor's review.
    private func subtitle(_ todo: TodoItem, status: AssistantEntries.Status, lead: Session?, activity: AssistantTrayActivity, starting: Bool) -> String? {
        let line = ownLine(todo, status: status, lead: lead, activity: activity, starting: starting)
        guard CoreTaskStatus(todo) != nil else { return line }
        if AssistantEntries.saysSupervisorReview(todo, status: status, now: .now) {
            return [ReviewBadge.supervisorReview, line].compactMap { $0 }.joined(separator: " · ")
        }
        switch status {
        case .usageLimit: return line ?? String(localized: "Usage Limit")
        case .interrupted: return line ?? String(localized: "Interrupted [Chat Layout]")
        default: return line
        }
    }

    private func ownLine(_ todo: TodoItem, status: AssistantEntries.Status, lead: Session?, activity: AssistantTrayActivity, starting: Bool) -> String? {
        func one(_ text: String?) -> String? {
            let t = Fmt.plain(text ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            return t.isEmpty ? nil : t
        }
        switch status {
        case .usageLimit:
            let reason = one(lead?.turnError)
            let when = lead?.usageLimitWhen()
            return [reason, when].compactMap { $0 }.joined(separator: " · ").nilIfEmpty
        case .interrupted:
            return one(TurnErrorReason.of(lead) ?? lead?.turnError)
        case .notStarted:
            return starting ? String(localized: "Starting the agent") : nil
        case .failed:
            // in plain words; the raw error is the task's details' (#8237)
            return store.startFailureRow(todo)
        case .needsYou:
            // what it asks; else, finished work held for the owner, what holds it (the web's gate line); else the generic word
            let interactions = store.interactions(todo)
            return TaskAsk.line(interactions) ?? (todo.delivery?.waitsForOwner == true ? one(todo.delivery?.gate) : nil)
                ?? TaskAsk.waitingLine(interactions)
        case .working, .waiting:
            return activity.isActive ? nil : one(TaskNow(lead: lead, working: status == .working)?.text)
        case .unread, .followUp:
            // stopped short of done: what the completion check said is missing (#3180), else the Agent's last words
            if let why = todo.stoppedReason(working: false) {
                return why.isEmpty ? String(localized: "Stopped, not done yet") : String(localized: "Stopped, not done yet · \(why)")
            }
            return one(lead?.lastText)
        case .done:
            return one(lead?.lastText)
        }
    }

    /// A task row's mark: working, waiting, at its usage limit, cut off, starting, not started, else its state's.
    @ViewBuilder private func taskMark(status: AssistantEntries.Status, state: TaskState, activity: AssistantTrayActivity,
                                       starting: Bool) -> some View {
        if open != .needsYou && (activity.isActive || status == .working) {
            WorkingIndicator().accessibilityIdentifier("action-tray.working-mark")
        } else if status == .waiting {
            ThemedIcon(Theme.Icon.backgroundWaiting).font(Theme.Font.labelStrong)
                .foregroundStyle(StatusPalette.backgroundWaiting.dot)
                .accessibilityIdentifier("action-tray.waiting-mark")
        } else if status == .usageLimit {
            ThemedIcon(Theme.Icon.backgroundWaiting).font(Theme.Font.labelStrong).foregroundStyle(Theme.caution)
                .accessibilityIdentifier("action-tray.limit-mark")
        } else if status == .interrupted {
            ThemedIcon(Theme.Icon.infoFilled).font(Theme.Font.labelStrong).foregroundStyle(Theme.danger)
                .accessibilityIdentifier("action-tray.interrupted-mark")
        } else if status == .notStarted, starting {
            StartingMark().accessibilityIdentifier("action-tray.starting-mark")
        } else if status == .notStarted {
            StatusDot(state: .offline, size: Theme.Size.dotL)
                .accessibilityIdentifier("action-tray.not-started-mark")
        } else {
            TaskMark(state: state)
        }
    }

    /// What a row offers right under its words (#8237; the receipt card's buttons until then): Retry and Remove for a start
    /// that failed, Continue for a turn the model service cut off (or a usage limit nothing continues by itself).
    @ViewBuilder private func actions(_ todo: TodoItem, status: AssistantEntries.Status, lead: Session?) -> some View {
        let retry = status == .failed && store.state(todo) == .failed
        let invalid = TurnErrorReason.invalid(lead)
        let resume = !invalid && (status == .interrupted || status == .usageLimit && lead.map { !$0.usageLimitContinues } == true)
        if retry {
            HStack(spacing: Theme.Space.s) {
                Color.clear.scaledFrame(width: Theme.Size.markM, height: 0).accessibilityHidden(true)
                VStack(alignment: .leading, spacing: Theme.Space.s) {
                    if let task = store.planTask(todo) { TaskShellQuestion(todo: todo, task: task) }
                    TaskRetryButtons(todo: todo, idPrefix: "action-tray", remove: { store.askRemove(todo, pending: $removing) })
                }
            }
            .font(Theme.Font.captionStrong)
            .padding(.horizontal, Theme.Space.m)
            .padding(.bottom, Theme.Space.s)
        } else if resume || status == .failed {
            let busy = store.busyRetries.contains(todo.id)
            HStack(spacing: Theme.Space.s) {
                // under the words: as wide as the row's mark and the gap after it
                Color.clear.scaledFrame(width: Theme.Size.markM, height: 0).accessibilityHidden(true)
                if resume {
                    Button { Task { await store.retry(todo) } } label: {
                        Text("Continue").lineLimit(1)
                            .opacity(busy ? 0 : 1).overlay { if busy { ProgressView().controlSize(.small) } }
                    }
                    .themedButton(prominent: true)
                    .disabled(busy)
                    .accessibilityIdentifier("action-tray.continue")
                }
                if status == .failed {
                    Button { store.askRemove(todo, pending: $removing) } label: {
                        Text("Remove [Task Sheets 6135d4]").lineLimit(1)
                    }
                    .themedButton()
                    .accessibilityIdentifier("action-tray.remove")
                }
            }
            .font(Theme.Font.captionStrong)
            .padding(.horizontal, Theme.Space.m)
            .padding(.bottom, Theme.Space.s)
        }
    }

    /// A Finished row (#10922; under In Progress as Just Finished until then, #8237): the done mark, the title, Done and
    /// what it did. One nobody opened since it finished is new: Just Finished's word and the finished-unseen green dot,
    /// as the To-dos page names it. Opening it shows its details and counts as seeing it (#5707): it stays, as Done.
    @ViewBuilder private func finishedRow(_ item: AssistantEntries.Finished, in content: ActionTrayContent) -> some View {
        let convManager = Self.conversationManager(conversation, key: key, store: store, model: .shared)
        if content.unread.contains(item.id) {
            unreadRow(item.row.id)
        } else if case .task(let id, _, _) = item.row, let todo = store.todo(id, manager: convManager) {
            Button {
                open = nil
                store.detailTask = id
                if item.fresh { see(todo) }
            } label: {
                line(title: todo.title, detail: item.fresh ? TodoSection.justDone.title : TaskState.done.label,
                     tint: item.fresh ? AgentState.unread.tone.text : nil, subtitle: finishedLine(todo), trail: .open) {
                    if item.fresh {
                        StatusDot(state: .unread, size: Theme.Size.dotL).accessibilityIdentifier("action-tray.new-mark")
                    } else {
                        TaskMark(state: .done)
                    }
                }
            }
            .buttonStyle(.plain)
            .accessibilityIdentifier(item.fresh ? "action-tray.finished-row.new" : "action-tray.finished-row")
            .contextMenu { TaskRemoveMenuItem(todo: todo, state: .done, pending: $removing) }
        }
    }

    /// What a finished task did, in a line (the web's finished row): its accepting review's note, why it closed, its
    /// receipt's summary, else its Agent's last words.
    private func finishedLine(_ todo: TodoItem) -> String? {
        let receipt = store.feed(todo.origin ?? conversation).last { $0.kind == .receipt && $0.ref == todo.id && !$0.failed }?.summary
        for text in [todo.supervision?.latestReview?.note, todo.doneReason, receipt, store.leadSession(todo)?.lastText] {
            let t = Fmt.plain(text ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            if !t.isEmpty { return t }
        }
        return nil
    }

    /// Opening a new Finished row counts as seeing it (#5707), where the hub keeps seen marks: it stays in Finished without
    /// its Just Finished mark (#10922); a failure leaves the mark.
    private func see(_ todo: TodoItem) {
        guard AppModel.shared.hubFeatures.contains(TodoSeen.feature) else { return }
        // the task's own Agents, as the row has them: the bar never reads every session (AllSessionsReadersTests)
        let t = TodoTriageLogic.triage(todo, lookup: TodosLogic.makeSessionLookup(store.sessions(todo)), now: .now)
        guard AssistantEntries.showsJustFinished(todo, t, now: .now) else { return }
        Task { try? await TodoStore.shared.setSeen(id: todo.id, true, after: t.last) }
    }

    /// What follows a row's words on the right.
    private typealias Trail = TaskRowTrail

    /// A row of the tray: the Assistant's one task row (`TaskRowLine`).
    private func line<Mark: View>(title: String, detail: String, tint: Color? = nil, subtitle: String? = nil, subtitleTint: Color? = nil, subtitleLines: Int? = 2,
                                  trail: Trail = .open, activity: AssistantTrayActivity = .init(),
                                  @ViewBuilder mark: () -> Mark) -> some View {
        let shown = mark()
        return TaskRowLine(title: title, detail: detail, tint: tint, subtitle: subtitle, subtitleTint: subtitleTint,
                           subtitleLines: subtitleLines, trail: trail, activity: activity, mark: { shown })
    }
}

/// What an open tray has read (`TasksStore.readTrayContents`): begun again for other rows, for another tray, on another
/// connection and after Retry.
private struct TrayReading: Equatable {
    var keys: [String]
    var tray: String?
    var link: Int?
    var retries: Int
}

/// A task whose Agent is on its way up: a hollow circle with the caution dot in it.
private struct StartingMark: View {
    var body: some View {
        Circle().strokeBorder(.secondary, lineWidth: Theme.Size.lineMedium)
            .scaledFrame(width: Theme.Size.dotL, height: Theme.Size.dotL)
            .overlay { Circle().fill(Theme.caution).scaledFrame(width: Theme.Size.dotXS, height: Theme.Size.dotXS) }
            .accessibilityLabel(String(localized: "Starting [Task Views d14c3a]"))
    }
}

private extension String {
    var nilIfEmpty: String? { isEmpty ? nil : self }
}

extension AssistantTrayActivity {
    /// Workflow phase first, with other work on a separate line when activity is mixed.
    var subtitle: String { [workflowSubtitle, otherSubtitle].filter { !$0.isEmpty }.joined(separator: " · ") }

    var workflowSubtitle: String {
        guard workflowCount > 0 else { return "" }
        return ([String(localized: "Background workflow")] + (workflows.first.map { [$0.phase ?? $0.title] } ?? []))
            .joined(separator: " · ")
    }

    var otherSubtitle: String {
        var parts: [String] = []
        if backgroundTasks > 0 { parts.append(String(localized: "\(backgroundTasks) background tasks running")) }
        if subagents > 0 { parts.append(String(localized: "\(subagents) subagents running")) }
        if parts.isEmpty, workflowCount == 0, reportedBackgroundWork { return String(localized: "Working (Background)") }
        return parts.joined(separator: " · ")
    }
}

/// A tray's activity subtitle: even a long phase cannot cut the workflow's done/started counts.
struct AssistantTrayActivityLine: View {
    var activity: AssistantTrayActivity

    var body: some View {
        VStack(alignment: .leading, spacing: Theme.Space.xxs) {
            if activity.workflowCount > 0 {
                HStack(spacing: Theme.Space.xs) {
                    Text(activity.workflowSubtitle).lineLimit(1).truncationMode(.tail)
                    if let counts = activity.workflows.first?.counts {
                        Text("· " + counts).monospacedDigit().lineLimit(1).fixedSize()
                            .layoutPriority(1)
                            .accessibilityIdentifier("action-tray.workflow-progress")
                    }
                    if activity.workflowCount > 1 {
                        Text(String(localized: " · and \(activity.workflowCount - 1) more")).lineLimit(1).fixedSize()
                    }
                }
            }
            if !activity.otherSubtitle.isEmpty {
                Text(activity.otherSubtitle).lineLimit(1)
            }
        }
        .font(Theme.Font.caption)
        .foregroundStyle(.secondary)
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("action-tray.activity")
    }
}
