import Foundation
import Observation
import PersonaWire

/// Reads what the conversations' trays list in Needs You and this device has not got (`ActionTrayContent.toRead`), in two
/// lanes: cards from the hub's pending list, plans and message cards from the feed's pending lane, which has every open one
/// however old. Each lane is read whole, so one read tells of all its rows:
/// - it failed: again within 15, 30 and then 60 seconds, as long as a row is missing;
/// - it was refused: not again by itself, only on Retry;
/// - the hub said that the conversation is deleted (`deleted`): what it was read for is over with it;
/// - it came whole without a row: that one keeps its place and its count, which are the tray's alone, and says that it may
///   be handled already (`over`). It is read once more for a tray sent later. Until a connection said what this device can
///   draw the hub leaves some cards out, so for the same tray cards are also read once more after a read without one, and
///   once on another connection; then the hub is asked for its tray again.
/// The web's lib/tray-contents.ts follows the same rules.
final class TrayContents {
    /// What the tray draws of it.
    @Observable final class Shown {
        /// The keys whose last read came back without them.
        fileprivate(set) var failed: Set<String> = []
        /// The keys the hub's whole list, read since, did not have.
        fileprivate(set) var over: Set<String> = []
        fileprivate(set) var deleted = false
    }

    enum Lane: CaseIterable {
        case cards, feed
        init(_ key: String) { self = key.hasPrefix("plan:") || key.hasPrefix("message:") ? .feed : .cards }
    }

    private enum End { case whole, refused }

    private final class Reads {
        /// The keys the last read was for.
        var known: Set<String> = []
        /// The read that is out.
        var out: Task<Void, Never>?
        var tries = 0
        var next = Date.distantPast
        var end: End?
        /// The tray the last read was for, and the connection it was asked on.
        var tray: String?
        var link: Int?
        /// The trays for which a read came whole, on whatever connection: the last one.
        var whole: String??
        var over: Set<String> = []
        var deleted = false

        /// Whether it goes on by itself while this tray lists what it did not bring.
        func goesOn(for tray: String?) -> Bool { end == nil || end == .whole && self.tray != tray }
    }

    private static let retry: [TimeInterval] = [15, 30, 60]
    private static let refused = [401, 403, 404, 410]

    /// Reads one lane of a conversation; whether that came to its end. Throws what the hub answered instead.
    private let read: @MainActor (Lane, String) async throws -> Bool
    /// The connection a conversation's hub has now, by number; nil while there is none.
    private let link: @MainActor (String) -> Int?
    /// Asks the hub for the conversation's tray once more, when its whole list left one of these keys out.
    private let retell: @MainActor (String, Set<String>) async -> Void
    private let now: () -> Date
    private var reads: [String: [Lane: Reads]] = [:]
    private var cells: [String: Shown] = [:]
    private var generation = 0

    init(now: @escaping () -> Date = { .now }, link: @escaping @MainActor (String) -> Int?,
         retell: @escaping @MainActor (String, Set<String>) async -> Void, read: @escaping @MainActor (Lane, String) async throws -> Bool) {
        self.now = now
        self.link = link
        self.retell = retell
        self.read = read
    }

    func shown(_ conversation: String) -> Shown {
        if let cell = cells[conversation] { return cell }
        let cell = Shown()
        cells[conversation] = cell
        return cell
    }

    /// Another login or hub: what is still out tells nothing here.
    func forget() {
        generation += 1
        for read in reads.values.flatMap(\.values) { read.out?.cancel() }
        let known = reads.keys
        reads = [:]
        for conversation in known { show(conversation) }
    }

    /// Reads the rows `keys` of a conversation's tray that are due; `force` (Retry) reads them now. `tray`: which tray lists
    /// them. When to look again while they are still missing; nil when nothing more is read by itself.
    func read(_ conversation: String, keys: [String], tray: String?, force: Bool = false) async -> Date? {
        async let cards = read(.cards, of: conversation, keys: keys, tray: tray, force: force)
        async let feed = read(.feed, of: conversation, keys: keys, tray: tray, force: force)
        return [await cards, await feed].compactMap { $0 }.min()
    }

    private func read(_ lane: Lane, of conversation: String, keys: [String], tray: String?, force: Bool) async -> Date? {
        let wanted = Set(keys.filter { Lane($0) == lane }), mark = generation
        if force, wanted.isEmpty { return nil }
        while let out = reads[conversation]?[lane]?.out { await out.value }
        guard !Task.isCancelled, mark == generation else { return nil }
        defer { if mark == generation { show(conversation) } }
        guard !wanted.isEmpty else { // they came: read at once if one goes missing again
            reads[conversation]?[lane] = nil
            return nil
        }
        let state = reads[conversation]?[lane] ?? Reads()
        reads[conversation, default: [:]][lane] = state
        if !force {
            state.known.formIntersection(wanted)
            state.over.formIntersection(wanted)
        }
        let link = link(conversation), another = lane == .cards && link != nil && link != state.link && state.end != .refused
        if force || !state.known.isSuperset(of: wanted) || another || state.goesOn(for: tray) && now() >= state.next {
            let asking = force ? state.known.union(wanted) : wanted
            state.tray = tray
            state.link = link
            let out = Task {
                var end: End?, whole = false
                state.deleted = false
                do {
                    whole = try await read(lane, conversation)
                    let linked = link != nil && link == self.link(conversation)
                    if whole, lane == .feed || linked || state.whole == .some(tray) { end = .whole }
                    if whole { state.whole = .some(tray) }
                } catch let error as APIError where Self.refused.contains(error.status) {
                    end = .refused
                    state.deleted = error.status == 410 && error.fields["code"] == "conversation_deleted"
                } catch {}
                state.out = nil
                state.known = asking
                state.end = end
                state.next = now() + Self.retry[min(state.tries, Self.retry.count - 1)]
                state.tries += 1
                if whole || state.deleted { state.over = asking } // what came is here now, and no longer looked for
            }
            state.out = out
            show(conversation)
            await out.value
            guard mark == generation else { return nil }
            if lane == .cards, state.end == .whole, link != nil {
                show(conversation)
                await retell(conversation, asking)
                guard mark == generation else { return nil }
            }
        }
        return state.goesOn(for: tray) ? state.next : nil
    }

    private func show(_ conversation: String) {
        let lanes = reads[conversation].map { Array($0.values) } ?? [], cell = shown(conversation)
        let failed = lanes.filter { $0.out == nil }.reduce(into: Set<String>()) { $0.formUnion($1.known) }
        let over = lanes.reduce(into: Set<String>()) { $0.formUnion($1.over) }
        if cell.failed != failed { cell.failed = failed }
        if cell.over != over { cell.over = over }
        let deleted = lanes.contains(where: \.deleted)
        if cell.deleted != deleted { cell.deleted = deleted }
    }
}

extension ConversationTray {
    /// Which of the hub's trays this is.
    var stamp: String { "\(epoch.rawValue):\(rev)" }
}
