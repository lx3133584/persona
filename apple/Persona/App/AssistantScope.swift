import Foundation
import PersonaWire

// What the pages list once a hub has several assistants (docs/assistant/managers.md "Clients"): the current one's
// computers, agents, cards, inbox items and to-dos, with no manager headings. The hub's lists and pushes stay whole, each
// thing carrying its `manager`, so a notification or a link still opens another assistant's item as itself; the pages
// filter what they list (the web's `current-assistant.ts`, Android's `CurrentAssistant`). The same file counts what
// waits at each assistant, for the switcher's badges and the mark on the sidebar's head.

/// The current assistant of the hub-level group, as a page asks whose a thing is. There is none (nil) where nothing is
/// filtered: one assistant, or a hub without a roster.
nonisolated struct AssistantScope: Equatable, Sendable {
    /// The group whose hub these assistants are of. Another group's things are no assistant's of this one: they are on
    /// every assistant's pages, as before.
    var group: String
    /// The current assistant's id.
    var current: String
    /// Whose a thing without `manager` is: the roster's default.
    var defaultID: String
    /// The installed managers' ids: a thing stamped with any other (deleted, still installing) is the default's. nil
    /// before the roster is read on a launch that kept a pick: every stamp is then its own.
    var installed: Set<String>?
    /// Whether the hub answered this roster in this run. A roster kept from the last launch (`AppModel.rostersKept`)
    /// filters the pages' things from the start, but no request is named or filtered by it: the hub may have one
    /// manager by now.
    var asked: Bool

    init(group: String, current: String, defaultID: String, installed: Set<String>?, asked: Bool = true) {
        (self.group, self.current, self.defaultID, self.installed, self.asked) = (group, current, defaultID, installed, asked)
    }

    /// `pick`: what this device kept for the group (`AppModel.assistantPicks`). Until `roster` is read after a launch
    /// the pick already counts, so the pages don't list every assistant's things for a moment; `awaited` false: the hub
    /// answered that it has no roster, and the pick names nothing there. `asked` false: `roster` is the one the last
    /// launch kept, not yet read again.
    init?(roster: ManagerRoster?, pick: String?, group: String, awaited: Bool = true, asked: Bool = true) {
        if let roster {
            guard roster.isMulti else { return nil }
            self.init(group: group, current: roster.owner(pick), defaultID: roster.defaultID, installed: Set(roster.installed.map(\.id)),
                      asked: asked)
        } else {
            guard awaited, let pick, !pick.isEmpty else { return nil }
            self.init(group: group, current: pick, defaultID: ManagerRoster.assistant, installed: nil, asked: false)
        }
    }

    /// The installed manager a thing stamped `manager` is listed under (`ManagerRoster.owner`).
    func owner(_ manager: String?) -> String {
        guard let manager, !manager.isEmpty, installed?.contains(manager) != false else { return defaultID }
        return manager
    }

    /// Whether a thing of this hub stamped `manager` (an inbox item, a to-do) is the current assistant's.
    func has(_ manager: String?) -> Bool { owner(manager) == current }

    /// The same for a thing that says which group it is of (a computer, a session, a card).
    func has(_ manager: String?, group: String) -> Bool { group != self.group || has(manager) }
}

nonisolated extension Optional where Wrapped == AssistantScope {
    /// Whether a page lists a thing stamped `manager`: everything, where nothing is filtered.
    func has(_ manager: String?) -> Bool { self?.has(manager) ?? true }
    func has(_ manager: String?, group: String) -> Bool { self?.has(manager, group: group) ?? true }
}

nonisolated extension CountsRow {
    /// A card on no session, under the id the hub gives its row (docs/protocol/counts.md).
    init(card ix: Interaction) { self.init(id: CountsRowKey("card:" + ix.id)) }
}

/// What waits for the user at each assistant (docs/assistant/managers.md "Counts", the same rule on every client).
nonisolated enum AssistantBadges {
    /// What this app counts itself for one assistant, in the shape its counts view has: the Agents, with a row for each
    /// card on no session, and Persona's own conversations with a pending card, once each.
    struct Own: Equatable {
        var agents = CountsViewCount()
        var persona = CountsViewCount()
        var n: Int { agents.n + persona.n }

        func count(_ id: CountsID) -> CountsViewCount? {
            switch id {
            case .agentsNeedsYou: agents
            case .personaCards: persona
            default: nil
            }
        }
    }

    /// What waits, by manager id: the rows of the Agents tab's Needs You (`AgentsNeedsYou.rows`) that count, by the same
    /// judgement as its badge (`AgentsNeedsYou.count`: the hub's `view.counted` where it sent a view), and Persona's own
    /// conversations with a pending card.
    /// - `sessions`: the hub's sessions the app knows to be in Needs You or not (`AppModel.countBadges`).
    /// - `known`: a card's session when `sessions` doesn't have it (they may be only the ones in Needs You): whose the
    ///   card is when it names no manager, and whether it counts.
    /// - `place`: whose an agent is, by its key and its row when there is one (`TabBadges.place`).
    static func waiting(roster: ManagerRoster, group: String, sessions: [Session], interactions: some Sequence<Interaction>,
                        known: (SessionKey) -> Session? = { _ in nil }, place: (SessionKey, Session?) -> TabBadges.Place) -> [String: Own] {
        let own = sessions.filter { $0.group == group }
        let bySession = Dictionary(own.map { ($0.key, $0) }) { first, _ in first }
        func session(_ key: SessionKey) -> Session? { bySession[key] ?? known(key) }
        let rows = AgentsNeedsYou.rows(cards: interactions.filter { $0.group == group }, waiting: AgentsNeedsYou.waiting(Array(bySession.values)), session: session)
        return Dictionary(grouping: rows) { roster.owner($0.cards.first?.manager ?? session($0.key)?.manager) }.compactMapValues { rows in
            let waiting = Own(agents: AgentsNeedsYou.count(rows, session: session) { place($0, session($0)) },
                              persona: CountsViewCount(n: rows.count { place($0.key, session($0.key)) == .assistant }))
            return waiting.n == 0 ? nil : waiting
        }
    }

    /// Each installed assistant's count: what waits there (its Agents and Persona's cards) plus its inbox's Needs You as
    /// the roster told it (`inbox_needs_you`; none told counts as none). Only the ones with something waiting are in it.
    static func counts(roster: ManagerRoster, waiting: [String: Int], inbox: [String: Int]) -> [String: Int] {
        var out: [String: Int] = [:]
        for m in roster.installed {
            let n = (waiting[m.id] ?? 0) + max(0, inbox[m.id] ?? 0)
            if n > 0 { out[m.id] = n }
        }
        return out
    }

    /// What VoiceOver says for a count: "3 things waiting for you".
    static func spoken(_ count: Int) -> String { String(localized: "\(count) things waiting for you") }
}

extension AppModel {
    /// What the pages list of the hub-level group's things: the current assistant's (`AssistantScope`); nil where
    /// nothing is filtered.
    var assistantScope: AssistantScope? {
        guard let group = hub?.group else { return nil }
        return AssistantScope(roster: managerRosters[group], pick: assistantPicks[group], group: group, awaited: !managerRosterUnsupported.contains(group),
                              asked: !rostersKept.contains(group))
    }

    /// Whether the hub-level group's hub answered its roster in this run: not before, and not while the roster is the
    /// one the last launch kept.
    var rosterAsked: Bool {
        guard let group = hub?.group else { return false }
        return rosterAnswered(for: group)
    }

    /// Whether `group`'s hub answered its roster in this run (`managerRosters` holds a fresh one, not a kept snapshot).
    /// Each group's freshness is its own: selecting another hub never makes this group's kept roster name requests.
    func rosterAnswered(for group: String) -> Bool {
        managerRosters[group] != nil && !rostersKept.contains(group)
    }

    /// The current assistant where a request or a stamp names it outright (Done's history, a new to-do): its id once
    /// the roster is read, on a hub with several. nil with one assistant, on a hub without a roster, and until the
    /// hub answers its roster in this run: a kept pick or roster filters by then, but names nothing (the hub may have
    /// no such manager any more).
    var namedAssistant: String? { rosterAsked ? assistantScope?.current : nil }

    /// The current assistant as Rules and Muted name it, the default too (`assistantManager`): once the hub answered
    /// its roster in this run, nil until then and with one assistant.
    var namedAssistantManager: HubManager? { rosterAsked ? assistantManager : nil }

    /// Whom the inbox's Done history is asked of, and what its items are stamped with: the current assistant, named
    /// unless it is the default (which a request without a manager reaches); no stamp where none is named.
    var inboxHistoryOwner: (api: APIClient, manager: String?)? {
        guard let api else { return nil }
        let manager = namedAssistant
        return (api.manager(itemManager(manager)), manager)
    }

    /// The pending cards the pages list: the current assistant's agents' (a card is its own manager's, else its
    /// session's), and every other group's.
    var scopedInteractions: [Interaction] {
        let session = cardSessionResolver()
        let visible = directoryVisibleInteractions(reading: session)
        guard let scope = assistantScope else { return visible }
        return visible.filter { scope.has($0.manager ?? session($0.sessionKey)?.manager, group: $0.group) }
    }

    /// The computers the pages list: the current assistant's, and every other group's.
    func scopedMachines(inFront: Bool = true) -> [Machine] {
        let all = machines(inFront: inFront)
        guard let scope = assistantScope else { return all }
        return all.filter { scope.has($0.manager, group: $0.group) }
    }

    /// `sessions` as the pages list them: the current assistant's, and every other group's.
    func scoped(_ sessions: [Session]) -> [Session] {
        guard let scope = assistantScope else { return sessions }
        return sessions.filter { scope.has($0.manager, group: $0.group) }
    }

    /// Each installed assistant's switcher count, by manager id: what waits there as its counts view has it (a part an
    /// older assistant or hub does not send counted here) plus its inbox's Needs You as the roster told it, as on the web.
    var assistantBadges: [String: Int] {
        guard let group = hub?.group, let roster = managerRosters[group], roster.isMulti else { return [:] }
        let waiting = usesLegacySwitcherCounts(in: group) ? assistantWaiting.mapValues(\.n) : waitingFromViews(roster, group: group)
        return AssistantBadges.counts(roster: roster, waiting: waiting, inbox: inboxNeedsYou[group] ?? [:])
    }

    /// The unread open items of the current assistant's inbox as the hub's roster last told them (`inbox_unread_needs_you`);
    /// nil where it told none: an older hub or assistant, one that is offline, or no roster read in this run.
    var rosterInboxUnread: Int? {
        guard let group = hub?.group, let unread = inboxUnread[group], let roster = managerRosters[group] else { return nil }
        return unread[assistantScope?.current ?? roster.defaultID]
    }

    /// Whether an assistant other than the current one has something waiting: the mark on the sidebar's head.
    var othersWaiting: Bool {
        guard let current = currentAssistant?.id else { return false }
        return assistantBadges.contains { $0.key != current && $0.value > 0 }
    }
}
