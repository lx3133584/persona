import Foundation

/// The sidebar's groups of Persona chats (#25940, #25987), by the rules the web and the hub use
/// (`web/src/lib/conversation-groups.ts`, `assistant/convtags`): a group is a tag, so a chat is in "planning" when it
/// carries the tag "planning", and one that carries several groups' tags is in the first of them in the list's order.
/// The list, its order and its colors are the hub's; rows carry no group of their own. The web and the iPhone replay
/// `spec/fixtures/sidebar-chats`.
nonisolated enum ConversationGroups {
    /// The most groups the hub keeps (`convtags.GroupsMax`).
    static let limit = 20
    /// The hub's colors, in the order the clients show them (`assistantwire.ConversationGroupColors`).
    static let colors = ["gray", "blue", "green", "amber", "orange", "pink", "purple", "teal"]

    /// One group with its chats, in the order the chats came.
    struct Section: Equatable, Identifiable {
        var group: ConversationGroup
        var sessions: [Session]
        var id: ExactText { ExactText(group.tag) }
    }

    /// The groups to draw. A saved list wins, an empty one too: no groups. While none was ever saved, All chats' filter
    /// entries stand in, in their order: exactly the hub's first `limit` when it takes group edits (`conditional`), so
    /// what is shown is what an edit is checked against; from an older hub trimmed, each once, and only drawn.
    static func groups(saved: [ConversationGroup]?, filters: [String]?, conditional: Bool) -> [ConversationGroup] {
        if let saved { return saved }
        var out: [ConversationGroup] = []
        for raw in filters ?? [] {
            let tag = conditional ? raw : raw.trimmingCharacters(in: .whitespacesAndNewlines)
            if !conditional && (tag.isEmpty || out.contains { ExactText($0.tag) == ExactText(tag) }) { continue }
            out.append(ConversationGroup(tag: tag, color: nextColor(out)))
            if conditional && out.count == limit { break }
        }
        return out
    }

    /// The color a new group takes: the first one no group has, from blue on and gray last (the hub's `nextColor`).
    static func nextColor(_ groups: [ConversationGroup]) -> String {
        let taken = Set(groups.map(\.color))
        for i in colors.indices {
            let color = colors[(i + 1) % colors.count]
            if !taken.contains(color) { return color }
        }
        return colors[(groups.count + 1) % colors.count]
    }

    /// `sessions` parted into the groups, every group in its place even with no chat, and the chats in none of them.
    /// Both keep the order the chats came in: the owner's, or the newest first.
    static func split(_ sessions: [Session], into groups: [ConversationGroup]) -> (sections: [Section], ungrouped: [Session]) {
        guard !groups.isEmpty else { return ([], sessions) }
        var place: [ExactText: Int] = [:]
        for (i, group) in groups.enumerated() where place[ExactText(group.tag)] == nil { place[ExactText(group.tag)] = i }
        var sections = groups.map { Section(group: $0, sessions: []) }
        var ungrouped: [Session] = []
        for session in sessions {
            if let first = session.tags?.compactMap({ place[ExactText($0)] }).min() {
                sections[first].sessions.append(session)
            } else {
                ungrouped.append(session)
            }
        }
        return (sections, ungrouped)
    }
}

nonisolated extension APIClient.AssistantState {
    /// The groups the sidebar draws for this assistant (`ConversationGroups.groups`).
    var sidebarGroups: [ConversationGroup] {
        ConversationGroups.groups(saved: conversationGroups, filters: conversationTagFilters,
                                  conditional: conversationGroupsConditional)
    }
}
