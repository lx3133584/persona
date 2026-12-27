import Foundation
import PersonaWire

/// The open items of one chat drawn as one row, its newest (docs/assistant/inbox.md "Chats in one row"). The same rules as
/// the web's `chatStacks` in lib/inbox-groups.ts, by the same cases (`spec/fixtures/inbox/stacks.json`). Pure.
nonisolated struct InboxStacks: Equatable, Sendable {
    /// Chats with two items or more, each in the order the section lists its items: the first is the row.
    private var chats: [[InboxItem]] = []
    /// Which of `chats` an item is in, by its key.
    private var place: [String: Int] = [:]

    init() {}

    /// `items`: one section's, under the filters and the search.
    init(_ items: [InboxItem]) {
        var order: [String] = []
        var found: [String: [InboxItem]] = [:]
        for item in items {
            guard let chat = Self.chat(of: item) else { continue }
            if found[chat] == nil { order.append(chat) }
            found[chat, default: []].append(item)
        }
        for chat in order {
            guard let items = found[chat], items.count > 1 else { continue }
            for item in items { place[item.key] = chats.count }
            chats.append(items)
        }
    }

    /// The items sharing `item`'s row, its own among them; nil where it has a row to itself.
    func stack(of item: InboxItem) -> [InboxItem]? { place[item.key].map { chats[$0] } }

    /// `items` as rows: of a chat with several, its first alone.
    func rows(_ items: [InboxItem]) -> [InboxItem] {
        if chats.isEmpty { return items }
        return items.filter { item in stack(of: item).map { $0.first?.key == item.key } ?? true }
    }

    /// The items by `group`, which groups rows: a chat's items are all in its row's group, so what the group counts, picks
    /// and files covers them.
    func groups(_ items: [InboxItem], by group: ([InboxItem]) -> [InboxGroups.Group]) -> [InboxGroups.Group] {
        if chats.isEmpty { return group(items) }
        return group(rows(items)).map { g in
            var g = g
            g.items = g.items.flatMap { stack(of: $0) ?? [$0] }
            return g
        }
    }

    /// The chat an item came from; nil for what is no chat (a mail, a document, a Moments post, a notice). A connector's
    /// thread alone does not name one: it can be a pull request.
    static func chat(of item: InboxItem) -> String? {
        if item.source == "mail" || item.mail != nil || item.doc != nil || item.moment != nil { return nil }
        func named(_ parts: String...) -> String { ([item.manager ?? "", item.source, item.account] + parts).joined(separator: "\u{0}") }
        if let lark = item.lark, !lark.feedID.isEmpty {
            let account = lark.accountID ?? 0
            return named("lark", String(account == 0 ? 1 : account), lark.feedID)
        }
        let tagged = item.mutes?.first { $0.tag == "chat" }?.value ?? ""
        if item.source == InboxItem.larkCLI {
            let ref = item.externalPath?.first { $0.provider == "lark" && $0.container?.kind == "chat" }?.container?.id ?? ""
            let chat = [ref, tagged, item.connector.flatMap { cliChat($0.thread) } ?? ""].first { !$0.isEmpty }
            if let chat { return named("larkcli", chat) }
        }
        if let channel = item.connector?.channel, !channel.id.isEmpty, ["direct", "group", "topic"].contains(channel.kind) {
            return named("channel", channel.id)
        }
        return tagged.isEmpty ? nil : named("chat-tag", tagged)
    }

    /// lark-cli's older rows name the chat only in the connector's thread, before the topic, hand-off or release it adds.
    private static func cliChat(_ thread: String) -> String? {
        let prefix = "larkcli:chat:"
        guard thread.hasPrefix(prefix) else { return nil }
        let rest = thread.dropFirst(prefix.count)
        let id = rest.prefix { $0 != ":" }
        let tail = rest.dropFirst(id.count)
        guard !id.isEmpty, tail.isEmpty || [":thread:", ":handoff:", ":release:"].contains(where: tail.hasPrefix) else { return nil }
        return String(id)
    }

    /// What tells one item of a chat from the next: who wrote it, and its title or summary unless that only says the
    /// sender's or the chat's name again. Nil `subject`: its time does.
    @MainActor static func label(_ item: InboxItem) -> (sender: String?, subject: String?) {
        func trimmed(_ text: String?) -> String? {
            text.map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }.flatMap { $0.isEmpty ? nil : $0 }
        }
        let sender = trimmed(item.sender)
        let chats = [item.where, item.connector?.channel?.name].compactMap { $0 }.filter { !$0.isEmpty }
        let subject = [item.title, item.lineSummary].compactMap(trimmed).first { text in
            text != sender && !chats.contains { text == $0 || text.hasPrefix($0 + "：") || text.hasPrefix($0 + ":") } // i18n-ignore: the connector's title separator
        }
        return (sender, subject)
    }
}
