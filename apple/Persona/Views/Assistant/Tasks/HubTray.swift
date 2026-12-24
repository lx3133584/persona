import Foundation
import PersonaWire

// A conversation's tray as the hub sorts it (#25810, docs/protocol/protocol.md "Conversation tray"), drawn row by row: every
// entry's rows, their order, their folding and its number are the hub's. The app only looks each row up, and adds what the
// hub cannot have said yet, as it happened since the tray: what the owner answered, put off or opened here, and a task just
// handed out. The web's `trayRows` (web/src/lib/tray-rows.ts) follows the same rules, and both replay
// spec/fixtures/entries/tray. A hub that does not sort Needs You is drawn by `AssistantEntries.split`.

/// Where a hub-sorted tray's rows are looked up: the stores in the app, a fixture's lists in a test.
struct HubTraySource {
    var conversation: String
    var main: String?
    var group: String = ""
    var now: Date = .now
    /// One to-do by id; nil while this device has not got it.
    var todo: (String) -> TodoItem?
    /// The hub said it no longer has this to-do.
    var gone: (String) -> Bool = { _ in false }
    /// The hub's view of one to-do.
    var view: (String) -> TodoSummary?
    /// The conversation's open to-dos here, where one handed out since the tray is found.
    var open: [TodoItem] = []
    var lookup: TodosLogic.SessionLookup
    /// The Agents going on (`AppModel.goingAgents`).
    var going: [DockAgent] = []
    var plans: [String: TaskPlan] = [:]
    /// One pending card by id.
    var card: (String) -> Interaction? = { _ in nil }
    /// This device has the card, though no row of this tray reads it.
    var holds: (String) -> Bool = { _ in false }
    /// The card is over here: answered on this device, or taken back.
    var ended: (String) -> Bool = { _ in false }
    /// The hub said that the conversation is deleted: its plans and message cards wait no more.
    var deleted = false
    /// The row of a message that still waits for Send, by its feed item's id.
    var message: (String) -> Found = { _ in .over }
    /// The decision was put off or taken out (`TasksStore.decisionHidden`).
    var decisionHidden: (TodoItem) -> Bool = { _ in false }

    var isMain: Bool { !(main ?? "").isEmpty && main == conversation }

    /// A row looked up: here, still to be read, or over.
    enum Found { case row(AssistantEntries.Row), unread, over }
}

extension ActionTrayContent {
    /// Draws the tray of a hub that sorts Needs You; nil for one that does not. `includeFinished`: the collapsed bar has no
    /// Finished entry, and leaves its rows unread.
    @MainActor init?(hub tray: ConversationTray?, from source: HubTraySource, includeFinished: Bool = true) {
        guard let tray, let needs = tray.entries.needsYou else { return nil }
        self.init()
        var draw = HubTrayDrawing(tray: tray, source: source)

        let waiting = draw.needsYou(needs)
        needsYou = waiting.rows
        serverNeedsYouCount = waiting.n
        steps = waiting.steps

        let facts = draw
        let verified = draw.entry(tray.entries.verify, in: .verify) { todo in
            facts.over(todo) || facts.putOff(todo) || (facts.since(todo.updatedAt) && todo.reviewState != .userCheck)
        }
        verify = verified.rows.map(Row.entry)
        serverVerifyCount = verified.n
        let onHold = draw.entry(tray.entries.parked, in: .parked)
        parked = onHold.rows.map(Row.entry)
        serverParkedCount = onHold.n
        let reviewing = draw.entry(tray.entries.review, in: .review)
        review = reviewing.rows.map(Row.entry)
        serverReviewCount = reviewing.n

        let working = draw.running(tray.entries, moved: waiting.moved)
        running = working.rows.map(Row.entry)
        serverRunningCount = working.n
        backlog = working.backlog
        shelved = working.shelved
        rebuildFoldedBacklog(serverBacklogN: working.backlogN, serverParkedTruncated: max(0, onHold.n - parked.count))

        if includeFinished {
            let ended = draw.finished(tray.entries.finished)
            finished = ended.rows
            serverFinishedCount = ended.n
        }
        unread = draw.unread
        missing = draw.missing
        toRead = draw.contents
        lacking = draw.lacking
        missingRunningTaskIDs = draw.missing[.running] ?? []
        missingRunningAgentKeys = draw.missingAgents
        starting = draw.starting
        placementWaits = draw.placementWaits
    }
}

/// The rows of one hub-sorted tray, looked up: what `ActionTrayContent(hub:from:)` keeps while it draws.
private struct HubTrayDrawing {
    let tray: ConversationTray
    let source: HubTraySource
    let asOf: Date
    let placementWaits: [String: String]
    let goingByKey: [String: DockAgent]
    /// Rows whose to-do, Agent, card, plan or message this device has not got, by `Row.id`: they are listed and counted, and
    /// read by id.
    var unread: Set<String> = []
    /// What `TasksStore.readTrayContents` reads: the Needs You rows whose card, plan or message this device has not got, the
    /// ones that lack a card beside those here, and each such card by `card:<id>`.
    var contents: [String] = []
    /// The Needs You tasks here that wait for a card this device has not got, and for none it has.
    var lacking: Set<String> = []
    /// Those rows' to-dos, by entry.
    var missing: [ActionTray: [String]] = [:]
    var missingAgents: [String] = []
    var starting: Set<String> = []

    init(tray: ConversationTray, source: HubTraySource) {
        self.tray = tray
        self.source = source
        asOf = Date(timeIntervalSince1970: Double(tray.asOf) / 1000)
        placementWaits = AssistantEntries.placementWaits(source.plans, todo: source.todo)
        goingByKey = Dictionary(source.going.map { ("agent:\($0.key.machineID)/\($0.key.sessionID)", $0) }, uniquingKeysWith: { a, _ in a })
    }

    // MARK: What happened here since the tray

    /// It happened after the hub sorted the tray.
    func since(_ at: Date?) -> Bool { at.map { $0 > asOf } ?? false }

    /// Closed as far as this device knows, however late the hub sorted an older list. A start that failed is not, whenever
    /// it failed last: it stays for its retry (the web's `isClosedForHistory`).
    func over(_ todo: TodoItem) -> Bool {
        todo.doneAt != nil && (!todo.failedToStart || todo.isCancelled) || source.view(todo.id)?.isSuperseded == true
    }

    /// Later or Don't handle, on any device.
    func putOff(_ todo: TodoItem) -> Bool { todo.decisionPutOff(now: source.now) || source.decisionHidden(todo) || todo.decisionDismissed }

    private func asks(_ ids: [InteractionID]?) -> [Interaction] { (ids ?? []).compactMap { source.card($0.rawValue) } }

    /// Everything a row asks was answered here, or ended by the hub's own word for each card. A card this device only has
    /// not got, or that a list it read leaves out, says nothing: the row and its number stay until the hub's next tray.
    private func asksOver(_ ids: [InteractionID]?) -> Bool {
        (ids ?? []).allSatisfy { source.card($0.rawValue) == nil && source.ended($0.rawValue) }
    }

    private mutating func read(_ keys: [String]) {
        for key in keys where !contents.contains(key) { contents.append(key) }
    }

    /// The cards it asks with that this device has never got, to be read: not here, and not over. Whether there are any.
    @discardableResult private mutating func lacks(_ key: String, _ rows: [[InteractionID]?]) -> Bool {
        let cards = rows.flatMap { $0 ?? [] }.map(\.rawValue)
            .filter { source.card($0) == nil && !source.ended($0) && !source.holds($0) }
        if !cards.isEmpty { read([key] + cards.map { "card:" + $0 }) }
        return !cards.isEmpty
    }

    /// The supervisor's review also asks the owner to look: theirs, though the view of an older to-do does not say so.
    private func look(_ todo: TodoItem) -> Bool { todo.reviewState == .pendingReview && todo.openAsk.map { ($0.outcome ?? "").isEmpty } ?? false }

    /// A Needs You row or step is over: closed, or a decision put off here.
    private func settled(_ ids: [InteractionID]?, _ todo: TodoItem) -> Bool {
        over(todo) || ids == nil && !todo.failedToStart && (source.view(todo.id)?.reason == .ownerDecides || look(todo))
            && todo.delivery?.waitsForOwner != true && putOff(todo)
    }

    /// Handed out since the tray: the hub's view already has it at work.
    private func handedOut(_ todo: TodoItem) -> Bool {
        guard since(todo.updatedAt), todo.doneAt == nil, let view = source.view(todo.id) else { return false }
        return view.section == .working && view.reason != .queued
    }

    // MARK: Looking a row up

    private typealias Found = HubTraySource.Found

    private static func taskID(_ key: String) -> String? { key.hasPrefix("task:") ? String(key.dropFirst("task:".count)) : nil }

    /// The groups the counted rows make, by their top row's key: a row whose root went stands alone.
    private static func groups(_ rows: [ConversationTrayRow], dropped: Set<String> = []) -> Set<String> {
        Set(rows.compactMap { row in
            if row.uncounted == true || dropped.contains(row.key.rawValue) { return nil }
            return root(row, dropped: dropped)
        })
    }

    private static func root(_ row: ConversationTrayRow, dropped: Set<String>) -> String {
        row.root.flatMap { dropped.contains($0.rawValue) ? nil : $0.rawValue } ?? row.key.rawValue
    }

    private mutating func status(_ todo: TodoItem) -> AssistantEntries.Status {
        let own = AssistantEntries.status(todo, lookup: source.lookup, plans: source.plans, view: source.view(todo.id))
        guard own == .notStarted else { return own }
        if AssistantEntries.startInFlight(todo, plans: source.plans) { starting.insert(todo.id) }
        return placementWaits[todo.id] == nil ? own : .waiting
    }

    private mutating func taskRow(_ todo: TodoItem) -> AssistantEntries.Row {
        .task(id: todo.id, status: status(todo), agents: todo.activeAgents.count)
    }

    private func agent(_ key: String) -> DockAgent? {
        if let agent = goingByKey[key] { return agent }
        let rest = key.dropFirst("agent:".count)
        guard let slash = rest.firstIndex(of: "/") else { return nil }
        return DockAgent.listed(String(rest[..<slash]), String(rest[rest.index(after: slash)...]), group: source.group, lookup: source.lookup)
    }

    private mutating func toRead(_ id: String, in entry: ActionTray) {
        if unread.insert("task:" + id).inserted { missing[entry, default: []].append(id) }
    }

    /// One open row of an entry: a task the hub lists there, or an Agent opened by hand.
    private mutating func find(_ key: String, over: (TodoItem) -> Bool) -> Found {
        guard let id = Self.taskID(key) else {
            return agent(key).map { .row(.agent($0)) } ?? .unread
        }
        guard let todo = source.todo(id) else { return source.gone(id) ? .over : .unread }
        return over(todo) ? .over : .row(taskRow(todo))
    }

    /// The row to list for a key this device has not got: it keeps its place and is counted.
    private mutating func placeholder(_ key: String, in entry: ActionTray) -> AssistantEntries.Row? {
        if let id = Self.taskID(key) {
            toRead(id, in: entry)
            return .task(id: id, status: .waiting, agents: 0)
        }
        guard key.hasPrefix("agent:"), key.contains("/") else { return nil }
        if unread.insert(key).inserted { missingAgents.append(key) }
        return .agent(Self.unknownAgent(key, group: source.group))
    }

    private static func unknownAgent(_ key: String, group: String) -> DockAgent {
        let parts = key.dropFirst("agent:".count).split(separator: "/", maxSplits: 1, omittingEmptySubsequences: false)
        return DockAgent(key: SessionKey(group: group, machineID: String(parts[0]), sessionID: parts.count > 1 ? String(parts[1]) : ""),
                         title: "", state: .working)
    }

    // MARK: Entries

    struct Drawn {
        /// Top-level rows only: a related task folds into the row it is part of.
        var rows: [AssistantEntries.Row] = []
        var dropped: Set<String> = []
        var n = 0
    }

    /// One entry's rows without those over since the tray, and its number less them.
    mutating func entry(_ rows: [ConversationTrayRow]?, n: Int, in entry: ActionTray, over: (TodoItem) -> Bool) -> Drawn {
        let rows = rows ?? []
        var out = Drawn(), found: [String: Found] = [:]
        for row in rows {
            let key = row.key.rawValue, look = find(key, over: over)
            found[key] = look
            if case .over = look { out.dropped.insert(key) }
        }
        let listed = Set(rows.map(\.key.rawValue))
        for row in rows {
            let key = row.key.rawValue, root = Self.root(row, dropped: out.dropped)
            guard root == key || !listed.contains(root) else { continue }
            switch found[key] {
            case .row(let item): out.rows.append(item)
            case .unread: if let item = placeholder(key, in: entry) { out.rows.append(item) }
            case .over, nil: break
            }
        }
        out.n = n - Self.groups(rows).count + Self.groups(rows, dropped: out.dropped).count
        return out
    }

    mutating func entry(_ hub: ConversationTrayEntry?, in tray: ActionTray, over: ((TodoItem) -> Bool)? = nil) -> Drawn {
        let facts = self
        return entry(hub?.rows, n: hub?.n ?? 0, in: tray, over: over ?? { facts.over($0) })
    }

    // MARK: Needs You

    struct Waiting {
        var rows: [ActionTrayContent.Row] = []
        var n = 0
        /// A task's waiting steps, by its row's id: they are answered from its row and not counted.
        var steps: [String: [String]] = [:]
        /// Rows whose every card was answered here: back at work.
        var moved: [String] = []
    }

    mutating func needsYou(_ hub: ConversationTrayEntry) -> Waiting {
        var out = Waiting(), dropped: Set<String> = []
        let rows = hub.rows ?? []
        for row in rows {
            let key = row.key.rawValue
            if let item = waitingRow(row, into: &out) { out.rows.append(item) } else { dropped.insert(key) }
        }
        out.n = max(0, hub.n - dropped.count)
        return out
    }

    private mutating func waitingRow(_ row: ConversationTrayRow, into out: inout Waiting) -> ActionTrayContent.Row? {
        let key = row.key.rawValue, asks = asks(row.asks)
        if let id = Self.taskID(key) { return waitingTask(id, row, asks: asks, into: &out) }
        if key.hasPrefix("agent:") {
            if asksOver(row.asks) {
                out.moved.append(key)
                return nil
            }
            lacks(key, [row.asks])
            guard let first = asks.first else { return place(key, .entry(.agent(Self.unknownAgent(key, group: source.group)))) }
            var agent = agent(key) ?? DockAgent(key: first.sessionKey, title: first.sessionTitle ?? "", state: .needsYou)
            agent.state = .needsYou
            return .entry(.agent(agent))
        }
        let id = String(key[key.index(after: key.firstIndex(of: ":") ?? key.startIndex)...])
        if key.hasPrefix("plan:") {
            guard let plan = source.plans[id] else { return place(key, .entry(.plan(id: id)), over: source.deleted) }
            return plan.state == .open ? .entry(.plan(id: id)) : nil
        }
        if key.hasPrefix("message:") {
            switch source.message(id) {
            case .row(let item): return .entry(item)
            case .unread: return place(key, .entry(.message(feedID: id, itemID: "")), over: source.deleted)
            case .over: return nil
            }
        }
        if asksOver(row.asks) { return nil }
        lacks(key, [row.asks])
        guard let card = asks.first else { return place(key, .card(.init(id: id, title: ""))) }
        let ask = ActionTrayContent.Ask(card)
        return card.isSessionless ? .card(ask) : .ask(ask)
    }

    /// The place of a Needs You row whose card, plan or message is still to be read; none once `over`, though still named,
    /// so that the read that said so is kept.
    private mutating func place(_ key: String, _ row: ActionTrayContent.Row, over: Bool = false) -> ActionTrayContent.Row? {
        read([key])
        if over { return nil }
        unread.insert(key)
        return row
    }

    private mutating func waitingTask(_ id: String, _ row: ConversationTrayRow, asks: [Interaction], into out: inout Waiting) -> ActionTrayContent.Row? {
        guard let todo = source.todo(id) else {
            return source.gone(id) ? nil : placeholder("task:" + id, in: .needsYou).map(ActionTrayContent.Row.entry)
        }
        let cards = [row.asks] + (row.steps ?? []).map(\.asks)
        var waits: [String] = []
        for step in row.steps ?? [] {
            guard let stepID = Self.taskID(step.key.rawValue) else { continue }
            guard let child = source.todo(stepID) else {
                if !source.gone(stepID) { waits.append(stepID); toRead(stepID, in: .needsYou) }
                continue
            }
            if settled(step.asks, child) || step.asks != nil && step.stays != true && asksOver(step.asks) { continue }
            waits.append(stepID)
        }
        if waits.isEmpty {
            if row.asks != nil || row.steps != nil, row.stays != true, asksOver(row.asks) {
                out.moved.append("task:" + id)
                return nil
            }
            if settled(row.asks, todo) { return nil }
        } else {
            out.steps["task:" + id] = waits
        }
        if lacks("task:" + id, cards), cards.allSatisfy({ self.asks($0).isEmpty }) { lacking.insert("task:" + id) }
        return .entry(.task(id: id, status: waitingStatus(todo, asks: asks), agents: todo.activeAgents.count))
    }

    /// A Needs You row's status: the hub says it waits, so a session this device has not got, or has from before, never
    /// makes the row read as at work.
    private mutating func waitingStatus(_ todo: TodoItem, asks: [Interaction]) -> AssistantEntries.Status {
        guard asks.isEmpty else { return .needsYou }
        let own = status(todo), reason = source.view(todo.id)?.reason
        if todo.delivery?.waitsForOwner == true, own != .interrupted { return .needsYou }
        switch reason {
        case .interrupted?: return own == .usageLimit ? own : .interrupted
        case .failedStart?: return .failed
        case .agentAsks?: return .needsYou
        default: return own
        }
    }

    // MARK: In Progress

    struct Running {
        var rows: [AssistantEntries.Row] = []
        var n = 0
        var backlog: [AssistantEntries.Row] = []
        var backlogN = 0
        var shelved: [AssistantEntries.Row] = []
    }

    /// Whether a row that came here since the tray is at work: a card answered here leaves its Agent working, though the
    /// session still says it asks.
    private func atWork(_ row: AssistantEntries.Row) -> AssistantEntries.Row? {
        switch row {
        case .task(let id, let status, let agents):
            switch status {
            case .needsYou: return .task(id: id, status: .working, agents: agents)
            case .working, .waiting: return row
            default: return nil
            }
        case .agent(var agent):
            guard agent.state == .working || agent.state == .needsYou else { return nil }
            agent.state = .working
            return .agent(agent)
        default: return nil
        }
    }

    /// The hub's rows, then what came to In Progress here since: tasks just answered, and tasks just handed out.
    mutating func running(_ entries: ConversationTrayEntries, moved: [String]) -> Running {
        var out = Running()
        let hub = entries.running, rows = hub?.rows ?? []
        let facts = self
        let closed: (TodoItem) -> Bool = { facts.over($0) }
        let ran = entry(hub, in: .running)
        out.rows = ran.rows
        out.n = ran.n

        var added: [AssistantEntries.Row] = []
        for key in moved {
            if case .row(let row) = find(key, over: closed), let row = atWork(row) { added.append(row) }
        }
        var started: Set<String> = []
        let fold = hub?.backlog ?? hub?.shelved ?? []
        for row in fold {
            guard let id = Self.taskID(row.key.rawValue), let todo = source.todo(id), handedOut(todo), let row = atWork(taskRow(todo)) else { continue }
            started.insert(id)
            added.append(row)
        }
        let folded = entry(fold, n: hub?.backlogN ?? Self.groups(fold).count, in: .running) { started.contains($0.id) || closed($0) }
        out.backlog = folded.rows
        out.backlogN = folded.n
        out.shelved = entry(hub?.shelved, n: 0, in: .running, over: closed).rows
        if (hub?.more ?? 0) == 0 {
            var listed: Set<String> = []
            for entry in [entries.needsYou, entries.running, entries.verify, entries.parked, entries.review, entries.finished] {
                for row in (entry?.rows ?? []) + (entry?.shelved ?? []) + (entry?.backlog ?? []) {
                    listed.insert(row.key.rawValue)
                    for step in row.steps ?? [] { listed.insert(step.key.rawValue) }
                }
            }
            for todo in source.open where !listed.contains("task:" + todo.id) && handedOut(todo) {
                guard source.isMain || todo.origin == source.conversation || todo.supervision?.supervisor == source.conversation else { continue }
                added.append(taskRow(todo))
            }
        }
        guard !added.isEmpty else { return out }

        // A row that came here folds into the listed task it is part of, and a listed row folds under one that came.
        var rootOf: [String: String] = [:]
        for row in rows where !ran.dropped.contains(row.key.rawValue) { rootOf[row.key.rawValue] = Self.root(row, dropped: ran.dropped) }
        let before = Self.groups(rows, dropped: ran.dropped)
        var after = before
        let here = Set(added.map(\.id))
        let ids = rows.compactMap { ran.dropped.contains($0.key.rawValue) ? nil : Self.taskID($0.key.rawValue) }
            .filter { source.todo($0) != nil } + added.compactMap { Self.taskID($0.id) }
        let local = ActionTrayContent.taskRoots(ids) { source.todo($0)?.partOf }
        for id in ids {
            let key = "task:" + id, root = "task:" + (local[id] ?? id), mine = here.contains(root)
            guard mine || here.contains(key) else { continue }
            after.remove(key) // its row folds under one that just came
            rootOf[key] = mine ? root : rootOf[root] ?? root
            after.insert(rootOf[key] ?? key)
        }
        for row in added where Self.taskID(row.id) == nil { after.insert(row.id) }
        out.rows = (ran.rows + added).filter { (rootOf[$0.id] ?? $0.id) == $0.id }
        out.n += after.count - before.count
        return out
    }

    // MARK: Finished

    /// A row is new until it is opened, here too: its number is the hub's less the ones opened here since.
    mutating func finished(_ hub: ConversationTrayEntry?) -> (rows: [AssistantEntries.Finished], n: Int) {
        var rows: [AssistantEntries.Finished] = [], opened = 0
        for row in hub?.rows ?? [] {
            let key = row.key.rawValue, isFresh = row.fresh == true
            guard let id = Self.taskID(key) else { continue }
            guard let todo = source.todo(id) else {
                if source.gone(id) {
                    if isFresh { opened += 1 }
                } else if let item = placeholder(key, in: .finished) {
                    rows.append(.init(row: item, fresh: isFresh, at: .distantPast))
                }
                continue
            }
            let at = TodoTriageLogic.finishedAt(todo, TodoTriageLogic.triage(todo, lookup: source.lookup, now: source.now, view: source.view(id)))
            let fresh = isFresh && !(todo.seenAt.map { $0 >= at } ?? false)
            if isFresh, !fresh { opened += 1 }
            rows.append(.init(row: taskRow(todo), fresh: fresh, at: at))
        }
        return (rows, max(0, (hub?.n ?? 0) - opened))
    }
}
