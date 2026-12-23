import Foundation

/// The order belongs to one published transcript. Scrolling consults only the visible IDs.
struct ChatReadingCheckpoint {
    /// SessionKey.path keeps the original machine/session spelling only for the default group.
    static func storageKey(_ session: SessionKey) -> String { "chat.read." + session.path }

    struct Scope: Equatable {
        let session: SessionKey
        let history: String?
        let clearFloor: Int?

        static func current(in store: ChatStore) -> Self? {
            let window = store.blocksWindow
            guard !store.showingEarlierHistory, store.history == window.history else { return nil }
            // The earlier items disappear before their replacement blocks are published.
            if let floor = store.clearFloorSeq, let first = window.firstSequence, first <= floor { return nil }
            return Self(session: store.key, history: window.history, clearFloor: store.clearFloorSeq)
        }
    }

    enum Position: Equatable {
        case newest
        case line(String, history: String?)

        func save(to defaults: UserDefaults, key: String) {
            switch self {
            case .newest: defaults.removeObject(forKey: key)
            case .line(let line, let history):
                if let history { defaults.set(["history": history, "line": line], forKey: key) }
                else { defaults.set(line, forKey: key) }
            }
        }
    }

    private(set) var scope: Scope?
    private var order: [String: Int] = [:]
    /// What a place on each line is kept as; none on a card, which loads apart from the transcript.
    private var places: [String?] = []
    private(set) var top: String?
    /// The first line on screen, when none of those there has a place.
    private var card: Int?
    private var pending = false

    mutating func commit(_ lines: [ChatLine], scope: Scope?, style: ChatStyle, visible: [String]) {
        self.scope = scope
        order.removeAll(keepingCapacity: true)
        places.removeAll(keepingCapacity: true)
        if scope != nil {
            for (rank, line) in lines.enumerated() {
                order[line.id] = rank
                switch line.content {
                case .day, .feed, .quick:
                    places.append(style == .assistant ? nil : line.id)
                case .backgroundGroup(let group):
                    // On screen it can still have an id from before older members joined. The next time those may not be
                    // loaded, nor its cards yet; its newest round is, and one that is finished stays in the row. A row of
                    // cards alone is as a card.
                    for id in group.openKeys { order[id] = rank }
                    let rounds = group.members.filter { $0.leaderFold != nil }
                    let finished = rounds.last { if case .supervision(_, _, let live, _) = $0.content { !live } else { true } }
                    places.append((finished ?? rounds.last).map(BackgroundGroup.id))
                default:
                    places.append(line.id)
                }
            }
        }
        updateVisible(visible)
    }

    mutating func updateVisible(_ ids: [String]) {
        let shown = ids.compactMap { order[$0] }
        let first = shown.filter { places[$0] != nil }.min()
        top = first.flatMap { places[$0] }
        card = first == nil ? shown.min() : nil
    }

    mutating func beginVisit() { pending = true }

    /// Background, termination and tab departure can all end the same visit.
    mutating func leave(scope: Scope?, nearNewest: Bool, landing: Bool) -> Position? {
        guard pending else { return nil }
        pending = false
        guard let scope, scope == self.scope, !landing else { return nil }
        if nearNewest { return .newest }
        var place = top
        if let card {
            // The line below the cards, else the one above. With neither, still not the place of an earlier visit.
            place = places[card...].lazy.compactMap { $0 }.first ?? places[..<card].lazy.compactMap { $0 }.last
            if place == nil { return .newest }
        }
        return place.map { .line($0, history: scope.clearFloor == nil ? nil : scope.history) }
    }
}
