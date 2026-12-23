#if os(iOS)
import Foundation
import OSLog
import WidgetKit

/// The Quota Board's last answer, `Widgets/quota.json` in the App Group. Only the widget extension writes it.
nonisolated struct QuotaBoardStore: Sendable {
    static let fileName = "quota.json"

    /// nil when this bundle is not signed with the App Group.
    var root: URL?

    static var shared: QuotaBoardStore { QuotaBoardStore(root: HomeSnapshotStore.shared.root) }

    func read() -> QuotaBoard? {
        guard let url = root?.appending(path: Self.fileName), let data = try? Data(contentsOf: url),
              let board = try? JSONDecoder().decode(QuotaBoard.self, from: data), board.version == QuotaBoard.currentVersion else { return nil }
        return board
    }

    func write(_ board: QuotaBoard) throws {
        guard let root else { throw CocoaError(.fileNoSuchFile) }
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        try JSONEncoder().encode(board).write(to: root.appending(path: Self.fileName), options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
    }
}

/// What the widget draws at one moment.
nonisolated struct QuotaEntry: TimelineEntry, Sendable {
    var date: Date
    var board: QuotaBoard?
    /// The app has left a pairing to read with. Without one the widget asks to open the app.
    var paired = true
}

/// The widget refreshes itself, with no push and without the app: the system wakes it, it asks the hub with the pairing
/// the app left for system surfaces (`ExtensionSurfaceStore`), and it names the next time.
nonisolated enum QuotaRefresh {
    /// About what the system grants a widget in a day (40 to 70 refreshes); asking for more only gets the rest put off.
    static let every: TimeInterval = 30 * 60
    static let retry: TimeInterval = 15 * 60
    private static let log = Logger(subsystem: "persona", category: "widgets")

    /// What one hub said: nil when it did not answer.
    private struct Reply {
        var hub: String
        var pairing: UUID
        var answer: QuotaFeed.Answer?
    }

    static func run(pairing: ExtensionSurfaceStore, store: QuotaBoardStore, now: Date,
                    transport: ExtensionSurfaceClient.Transport? = nil) async -> QuotaEntry {
        let before = store.read()
        var reply: Reply?
        for (id, group) in pairing.read().groups.sorted(by: { $0.key < $1.key }) {
            var answer: QuotaFeed.Answer?
            do {
                answer = try await ExtensionSurfaceClient(credential: group.credential, transport: transport).request(QuotaFeed.path)
            } catch {
                log.notice("quota refresh failed: \(String(describing: type(of: error)), privacy: .public)")
            }
            // The first hub with an account is the one to show; until there is one, what became of the hub shown so far counts.
            let hasNews = answer.map { QuotaFeed.board($0, after: before, pairing: group.generation, at: now).hasNews } ?? false
            if hasNews || group.generation == before?.pairing { reply = Reply(hub: id, pairing: group.generation, answer: answer) }
            if hasNews { break }
        }
        return settle(reply, before: before, pairing: pairing, store: store, now: now)
    }

    /// The only place that writes. The pairing is held from the first look to the write, which also lets one refresh at a time
    /// through. One that comes too late, for a pairing that is over or after a refresh that began later, changes nothing.
    private static func settle(_ reply: Reply?, before: QuotaBoard?, pairing: ExtensionSurfaceStore, store: QuotaBoardStore, now: Date) -> QuotaEntry {
        entry(pairing, now: now) { groups in
            let last = store.read()
            // A later time than this one's that was there when it began is no later refresh: the clock was set back.
            let overtaken = last.map { $0.refreshedAt > now.timeIntervalSince1970 && $0.refreshedAt != before?.refreshedAt } ?? false
            guard let reply, groups[reply.hub]?.generation == reply.pairing, !overtaken,
                  let board = board(reply, after: last, now: now) else { return kept(groups, store: store, now: now) }
            do { try store.write(board) } catch { log.error("quota board not kept: \(error.localizedDescription, privacy: .public)") }
            return QuotaEntry(date: now, board: board.seats.isEmpty ? nil : board)
        }
    }

    /// nil when there is neither a new number nor an old one of this pairing's.
    private static func board(_ reply: Reply, after last: QuotaBoard?, now: Date) -> QuotaBoard? {
        let new = reply.answer.map { QuotaFeed.board($0, after: last, pairing: reply.pairing, at: now) }
        if let new, new.hasNews { return new }
        // A hub that has just started knows no account yet: not a reason to wipe the numbers, nor a new reading.
        guard let last, last.pairing == reply.pairing else { return nil }
        var board = new ?? last
        (board.readAt, board.triedAt, board.refreshFailed) = (last.readAt, now.timeIntervalSince1970, new == nil)
        return board
    }

    /// What the last refresh left, if it is this pairing's.
    static func kept(pairing: ExtensionSurfaceStore, store: QuotaBoardStore, now: Date) -> QuotaEntry {
        entry(pairing, now: now) { kept($0, store: store, now: now) }
    }

    private static func kept(_ groups: [String: ExtensionSurfaceGroup], store: QuotaBoardStore, now: Date) -> QuotaEntry {
        let board = store.read().flatMap { board in !board.seats.isEmpty && groups.values.contains { $0.generation == board.pairing } ? board : nil }
        return QuotaEntry(date: now, board: board, paired: !groups.isEmpty)
    }

    /// The entry `make` finds for the pairing as it is meanwhile. A pairing that cannot be read is none.
    private static func entry(_ pairing: ExtensionSurfaceStore, now: Date, _ make: ([String: ExtensionSurfaceGroup]) -> QuotaEntry) -> QuotaEntry {
        (try? pairing.whilePaired(make)) ?? QuotaEntry(date: now, board: nil, paired: false)
    }

    /// Now, and each moment the picture changes by itself (a window starts over, a reading turns old), so the widget stays
    /// right even when the system puts the next refresh off.
    static func timeline(_ entry: QuotaEntry) -> Timeline<QuotaEntry> {
        let later = entry.board?.changes(after: entry.date) ?? []
        // An answer that came without some of the accounts is worth asking again as soon as one that did not come.
        let worked = entry.board.map { $0.triedAt == nil && !$0.isPartial } ?? false
        return Timeline(entries: [entry] + later.map { QuotaEntry(date: $0, board: entry.board, paired: entry.paired) },
                        policy: .after(entry.date.addingTimeInterval(worked ? every : retry)))
    }

    /// Both wait for the shared store's lock, so off the main actor.
    @concurrent static func refreshed() async -> QuotaEntry { await run(pairing: .shared, store: .shared, now: .now) }

    @concurrent static func current() async -> QuotaEntry { kept(pairing: .shared, store: .shared, now: .now) }
}
#endif
