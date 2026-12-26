import Foundation
import Observation
import PersonaWire

/// Owns the counts projection on the same actor as the app's socket and roster callbacks.
@Observable final class NavigationCounts {
    nonisolated static let cacheName = "navigation-counts"
    static let demo = "demo"

    private let folder: URL?
    private var store = CountsViewStore()
    private var demoStore = CountsViewStore()
    private var active: [String: String] = [:]
    @ObservationIgnored private var pairings: [String: [String]] = [:]
    @ObservationIgnored private var restored = false
    @ObservationIgnored private var reading: Task<CountsViewStore.Snapshot, Never>?

    init(folder: URL?) { self.folder = folder }

    nonisolated static func key(_ pairing: PairedHub) -> String {
        pairing.id + "-" + DeviceCredentialTrade.fingerprint(pairing.config.token)
    }

    func updatePairings(_ registry: HubRegistry) {
        let next = Dictionary(grouping: registry.hubs, by: \.group).mapValues { $0.map(Self.key) }
        guard next != pairings else { return }
        let allowed = Set(next.values.joined())
        let removed = Set(pairings.values.joined()).subtracting(allowed)
        let previous = store.snapshot
        for key in removed { store.signOut(of: key) }
        let selected = next.compactMapValues(\.first).merging(active.filter { group, key in
            next[group]?.contains(key) == true
        }) { _, current in current }
        pairings = next
        if selected != active { active = selected }
        if previous != store.snapshot { save() }
    }

    /// Reads on the write queue, so a reopen sees any preceding save or sign-out. Every socket waits for this read.
    func restore() async {
        guard !restored else { return }
        if reading == nil {
            reading = Task { [folder] in
                await withCheckedContinuation { continuation in
                    CacheWrites.enqueue {
                        continuation.resume(returning: StateCache.load(Self.cacheName, in: folder) ?? [:])
                    }
                }
            }
        }
        guard let snapshot = await reading?.value, !restored else { return }
        let allowed = Set(pairings.values.joined())
        let kept = snapshot.filter { allowed.contains($0.key) }
        store = CountsViewStore(snapshot: kept)
        reading = nil
        restored = true
        if kept != snapshot { save() }
    }

    func select(_ pairing: String, for group: String) {
        guard pairings[group]?.contains(pairing) == true, active[group] != pairing else { return }
        active[group] = pairing
    }

    func applyHello(_ hello: HubHello, for key: String) {
        if key == Self.demo {
            demoStore.applyHello(features: hello.features, for: key)
            return
        }
        let previous = store.snapshot
        store.applyHello(features: hello.features, for: key)
        if store.snapshot != previous { save() }
    }

    func receive(_ message: CountsViewMessage, from key: String) -> Bool {
        if key == Self.demo { return demoStore.receive(message, from: key) }
        var next = store
        guard next.receive(message, from: key) else { return false }
        store = next
        save()
        return true
    }

    @discardableResult
    func applyRoster(_ entries: [HubManager], for key: String) -> Bool {
        if key == Self.demo {
            demoStore.applyRoster(entries.map(\.countsRosterEntry), for: key)
            return true
        }
        var next = store
        next.applyRoster(entries.map(\.countsRosterEntry), for: key)
        guard next.snapshot != store.snapshot else { return false }
        store = next
        save()
        return true
    }

    func forgetDemo() { demoStore.signOut(of: Self.demo) }

    func resolve(_ ids: Set<CountsID>, in scopes: [String: CountsViewStore.Scope], demo: Bool) -> CountsResolution {
        if demo, let scope = scopes[""] { return demoStore.resolve(ids, in: [Self.demo: scope]) }
        var paired: [String: CountsViewStore.Scope] = [:]
        for (group, scope) in scopes {
            guard let key = active[group] else { return .unavailable }
            paired[key] = scope
        }
        return store.resolve(ids, in: paired)
    }

    /// What waits over the groups of `scopes`, whatever version their assistants are (`CountsViewStore.waiting`).
    /// `own`: the app's own count for a group's assistant. A group with no pairing yet adds nothing.
    func waiting(_ ids: Set<CountsID>, in scopes: [String: CountsViewStore.Scope], demo: Bool,
                 own: (_ group: String, _ manager: String?, _ id: CountsID) -> CountsViewCount?) -> CountsResolution {
        if demo, let scope = scopes[""] { return demoStore.waiting(ids, in: [Self.demo: scope]) { own("", $1, $2) } }
        var paired: [String: CountsViewStore.Scope] = [:], groups: [String: String] = [:]
        for (group, scope) in scopes {
            guard let key = active[group] else { continue }
            paired[key] = scope
            groups[key] = group
        }
        return store.waiting(ids, in: paired) { key, manager, id in groups[key].flatMap { own($0, manager, id) } }
    }

    /// `CountsViewStore.lacks` of a group's hub.
    func lacks(_ id: CountsID, group: String, demo: Bool) -> Bool {
        demo && group.isEmpty ? demoStore.lacks(id, on: Self.demo) : active[group].map { store.lacks(id, on: $0) } ?? false
    }

    private func save() {
        guard restored else { return }
        let snapshot = store.snapshot
        if snapshot.isEmpty {
            StateCache.removeInWriteOrder(Self.cacheName, in: folder)
        } else {
            StateCache.saveIfChanged(Self.cacheName, snapshot, in: folder)
        }
    }
}

extension AppModel {
    func syncCountsPairings() {
        #if os(iOS)
        guard !registryUnreadable else { return }
        navigationCounts.updatePairings(registry)
        countBadges()
        Task { [weak self] in
            guard let self else { return }
            await navigationCounts.restore()
            countBadges()
        }
        #endif
    }

    func prepareNavigationCounts(_ config: ServerConfig, group: String) async {
        await navigationCounts.restore()
        guard !Task.isCancelled, let key = countsKey(config, group: group) else { return }
        navigationCounts.select(key, for: group)
        countBadges()
    }

    /// An alternate address can use the pairing's bearer. An address learned from the mesh uses the token of a
    /// pairing in the same group. Never assign a superseded token to a new pairing's cache.
    private func countsKey(_ config: ServerConfig, group: String) -> String? {
        if config.isDemo { return NavigationCounts.demo }
        let candidates = registry.members(group).filter { $0.config.token == config.token }
        return (candidates.first { $0.configs.contains(config) } ?? candidates.first).map(NavigationCounts.key)
    }

    func countsHello(_ hello: HubHello, group: String) {
        guard let link = link(group), link.live.usesCountsView, let key = countsKey(link.config, group: group) else { return }
        link.countsHello = (link.live.generation, key)
        navigationCounts.select(key, for: group)
        navigationCounts.applyHello(hello, for: key)
        countBadges()
    }

    func countsKey(for link: HubLink) -> String? {
        guard let hello = link.countsHello, hello.generation == link.live.generation,
              countsKey(link.config, group: link.group) == hello.key else { return nil }
        return hello.key
    }

    /// The shell includes every other group and follows the selected assistant within the current group.
    func tabCount(_ id: CountsID) -> CountsResolution {
        waitingNavigationCounts([id], in: Dictionary(uniqueKeysWithValues: groupIDs.map { group in
            (group, group == hub?.group ? currentCountsScope : .allManagers)
        }), own: ownTabCount)
    }

    private var currentCountsScope: CountsViewStore.Scope {
        if let current = assistantScope?.current { return .manager(current) }
        return .allManagers
    }

    func resolveNavigationCounts(_ ids: Set<CountsID>, in scopes: [String: CountsViewStore.Scope]) -> CountsResolution {
        #if os(iOS)
        navigationCounts.resolve(ids, in: scopes, demo: isDemo)
        #else
        .legacyHub
        #endif
    }

    private func waitingNavigationCounts(_ ids: Set<CountsID>, in scopes: [String: CountsViewStore.Scope],
                                         own: (_ group: String, _ manager: String?, _ id: CountsID) -> CountsViewCount?) -> CountsResolution {
        #if os(iOS)
        navigationCounts.waiting(ids, in: scopes, demo: isDemo, own: own)
        #else
        .legacyHub
        #endif
    }

    /// The To-dos drawer follows the current hub and assistant, like its page.
    var todoNavigation: TodoNavigationCount? {
        guard let group = hub?.group else { return nil }
        return switch resolveNavigationCounts([.todosNeedsYou], in: [group: currentCountsScope]) {
        case .authoritative(let n): TodoNavigationCount(count: n, needsYou: true)
        case .legacyHub: TodoStore.shared.legacyNavigation(listCounts: TodosV1.shared.isOn && !TodoWorkspace.shared.holdsToday)
        case .unavailable: nil
        }
    }

    var todoNavigationCount: Int? { todoNavigation?.count }

    /// What waits for an answer, on every paired hub: the Agents and Persona's cards. The Inbox has its own badge.
    func appIconCount() -> Int {
        guard isPaired else { return 0 }
        let scopes = Dictionary(uniqueKeysWithValues: groupIDs.map { ($0, CountsViewStore.Scope.allManagers) })
        return waitingNavigationCounts([.agentsNeedsYou, .personaCards], in: scopes, own: ownTabCount)
            .number { AppIconBadge.count(badges, paired: true) } ?? 0
    }

    /// What waits at each installed assistant of `roster` besides its Inbox, by manager id: its Agents and Persona's
    /// cards, as its counts view has them or, where it has not, as `assistantWaiting` does.
    func waitingFromViews(_ roster: ManagerRoster, group: String) -> [String: Int] {
        var waiting: [String: Int] = [:]
        for manager in roster.installed {
            waiting[manager.id] = waitingNavigationCounts([.agentsNeedsYou, .personaCards], in: [group: .manager(manager.id)]) { _, _, id in
                assistantWaiting[manager.id]?.count(id)
            }.number { nil }
        }
        return waiting
    }

    func usesLegacySwitcherCounts(in group: String) -> Bool {
        resolveNavigationCounts([.agentsNeedsYou], in: [group: .allManagers]) == .legacyHub
    }

    /// Whether the switcher counts some assistant's Agents of `group` itself, from sessions its lists may not hold
    /// (`readNeedsYou`): the hub or the assistant is from before counts views.
    func countsAgentsItself(in group: String) -> Bool {
        #if os(iOS)
        navigationCounts.lacks(.agentsNeedsYou, group: group, demo: isDemo)
        #else
        true
        #endif
    }

    func resolvedTabBadges() -> TabBadges {
        let agents = tabCount(.agentsNeedsYou)
        let persona = tabCount(.personaCards)
        let legacy = agents == .legacyHub ? legacyTabBadges() : TabBadges()
        return TabBadges(assistant: persona.number { legacy.assistant }, agents: agents.number { legacy.agents })
    }

    /// Whose the agent `key` is for what counts it, the badge and the Agents list's Needs You alike (`TabBadges.place`).
    func agentPlace(_ key: SessionKey) -> TabBadges.Place {
        TabBadges.place(key, session: latest(key), quiet: isQuiet(key), mutes: pinsStore(key.group)?.mutes)
    }

    /// `agentPlace` for what the app counts itself, with the session the count read (a card's lookup and `readNeedsYou`
    /// have ones the lists do not). A muted one counts nowhere, Persona's conversations and quiet tasks' agents too, as
    /// on the hub (fleetcount `Agent.Counts`).
    private func countedPlace(_ key: SessionKey, _ session: Session?) -> TabBadges.Place {
        let muted = if let session { isMuted(session) } else { isMuted(key) }
        return muted ? .muted : TabBadges.place(key, session: session, quiet: session?.quiet == true || isQuiet(key), mutes: nil)
    }

    private func legacyTabBadges() -> TabBadges {
        let scope = assistantScope
        return TabBadges(assistant: ownPersonaCards { scope.has($0, group: $1) }.n,
                         agents: ownAgentsNeedsYou(allSessions) { scope.has($0, group: $1) }.n)
    }

    /// The tabs' own count of one assistant, for what its counts view does not say; a nil `manager` is a whole hub from
    /// before counts views. The rule is the one a tab uses with every hub that old (`legacyTabBadges`).
    private func ownTabCount(group: String, manager: String?, id: CountsID) -> CountsViewCount? {
        let roster = managerRosters[group]
        func has(_ owner: String?, _ other: String) -> Bool {
            other == group && (manager == nil || roster == nil || roster?.owner(owner) == manager)
        }
        switch id {
        case .agentsNeedsYou: return ownAgentsNeedsYou(needsYouRows(group), has)
        case .personaCards: return ownPersonaCards(has)
        default: return nil
        }
    }

    /// Persona's cards that `has` takes, by the manager and group they are of: one each.
    private func ownPersonaCards(_ has: (String?, String) -> Bool) -> CountsViewCount {
        let session = cardSessionResolver()
        var n = 0
        for ix in interactions.values where !ix.isDisplayMirror && session(ix.sessionKey)?.hiddenByDirectory != true && !ix.supervisorHeld {
            guard has(ix.manager ?? session(ix.sessionKey)?.manager, ix.group) else { continue }
            switch countedPlace(ix.sessionKey, session(ix.sessionKey)) {
            case .assistant, .quiet: n += 1
            case .agents, .muted: break
            }
        }
        return CountsViewCount(n: n)
    }

    /// The Agents of `sessions` that `has` takes and that wait for the user, with a row for each card on no session.
    private func ownAgentsNeedsYou(_ sessions: [Session], _ has: (String?, String) -> Bool) -> CountsViewCount {
        let session = cardSessionResolver()
        let cards = directoryVisibleInteractions(reading: session).filter { has($0.manager ?? session($0.sessionKey)?.manager, $0.group) }
        let waiting = AgentsNeedsYou.waiting(waitingRows(sessions.filter { has($0.manager, $0.group) }, reading: session))
        let read = Dictionary(waiting.map { ($0.key, $0) }) { first, _ in first }
        func row(_ key: SessionKey) -> Session? { read[key] ?? session(key) }
        return AgentsNeedsYou.count(AgentsNeedsYou.rows(cards: cards, waiting: waiting, session: row), session: row) { countedPlace($0, row($0)) }
    }

    /// The sessions of `group` the app counts by itself: every assistant's in Needs You where they were read
    /// (`readNeedsYou`), else the ones its lists hold.
    private func needsYouRows(_ group: String) -> [Session] {
        needsYou.flatMap { $0.group == group ? $0.rows : nil } ?? allSessions
    }

    /// The Agents that wait and are not in Needs You's number, among those the hub sends no view for: muted, a quiet
    /// to-do's, or with no card but ones their supervisor holds. The badge's own judgement (`AgentsNeedsYou`), for the
    /// Needs You filter to go by. Empty with a hub that sends views.
    func uncountedWaitingAgents() -> Set<SessionKey> {
        let waiting = AgentsNeedsYou.waiting(allSessions.filter { $0.view == nil && $0.countedState == .needsYou })
        guard !waiting.isEmpty else { return [] }
        let counted = AgentsNeedsYou.rows(cards: aggregatePendingInteractions, waiting: waiting, session: latest)
            .filter { AgentsNeedsYou.counts($0, session: latest, place: agentPlace) }
        // A child the lists have without its parent is counted by its card, under the parent's key.
        return Set(waiting.map(\.key)).subtracting(counted.map(\.key)).subtracting(counted.flatMap(\.cards).map(\.sessionKey))
    }

    /// What this app counts itself at each assistant of the hub-level group's hub, by manager id: only while the hub or
    /// one of them sends less than both counts.
    func ownWaiting() -> [String: AssistantBadges.Own] {
        guard let group = hub?.group, let roster = managerRosters[group], roster.isMulti else { return [:] }
        if case .authoritative = resolveNavigationCounts([.agentsNeedsYou, .personaCards], in: [group: .allManagers]) { return [:] }
        let rows = needsYouRows(group)
        let resolve = cardSessionResolver()
        return AssistantBadges.waiting(roster: roster, group: group, sessions: waitingRows(rows, reading: resolve),
                                       interactions: directoryVisibleInteractions(reading: resolve),
                                       known: resolve, place: countedPlace)
    }
}

/// The To-dos number of the sidebar and of More, and whether it counts what needs the user.
struct TodoNavigationCount: Equatable {
    var count: Int
    var needsYou: Bool

    /// It written out ("3 need you"), nil where only the bare number is true: an older hub's may be every to-do left open,
    /// down to "Water the plants".
    var words: String? { needsYou && count > 0 ? StateName.count(.needsYou, count) : nil }
}

extension TodoStore {
    /// The previous sidebar count for an older hub. The list that was already open determines which rule it used:
    /// `listCounts`, the V1 list's own count of what needs the user; else `badgeCount`, which has the owner's own open
    /// to-dos besides.
    func legacyNavigation(listCounts: Bool) -> TodoNavigationCount {
        listCounts ? TodoNavigationCount(count: countsSource.needsYou, needsYou: true) : TodoNavigationCount(count: badgeCount, needsYou: false)
    }
}
