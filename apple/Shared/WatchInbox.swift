import Foundation

/// The watch's inbox items, out of its model so that the phone's tests cover them. The hub merges its managers' lists,
/// and each manager numbers its own items: two rows may hold one `id`. A row is its `key`, and what is done to one goes
/// to the manager it belongs to.
nonisolated enum WatchInbox {
    /// What the watch lists of the hub's items, and whether it had not listed one of them before.
    static func listing(_ items: [InboxItem], after shown: [InboxItem]) -> (open: [InboxItem], hasNew: Bool) {
        let open = items.filter { !$0.isDone && $0.triage == .action }, known = Set(shown.map(\.key))
        return (open, open.contains { !known.contains($0.key) })
    }

    static func without(_ item: InboxItem, in shown: [InboxItem]) -> [InboxItem] { shown.filter { $0.key != item.key } }

    static func done(_ item: InboxItem, _ api: APIClient) async throws {
        try await api.manager(item.manager).setInboxDone(item.id, true)
    }

    static func reply(_ item: InboxItem, _ text: String, _ api: APIClient) async throws {
        try await api.manager(item.manager).inboxReply(item.id, text: text)
    }

    /// Hand to Main Chat: gives the item to its manager's main chat with `ask` under what came in, once for a message; the
    /// conversation that has it.
    @discardableResult static func handToMain(_ item: InboxItem, ask: String, id: UUID, _ api: APIClient) async throws -> SessionKey {
        let message = [item.sender ?? "", item.preview].filter { !$0.isEmpty }.joined(separator: ": ")
        return try await api.manager(item.manager).inboxHandoff(item.id, text: message + "\n\n" + ask, preset: "handle", clientID: id).session
    }
}
