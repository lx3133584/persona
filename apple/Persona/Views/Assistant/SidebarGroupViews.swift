import SwiftUI

/// The names of the owner's groups folded on this device, for `StoredValue`: a JSON list of names, compared byte by byte
/// as the groups are (`ExactText`).
nonisolated struct SidebarGroupFolds: RawRepresentable, Equatable, Sendable {
    private var names: [String] = []

    init() {}
    init?(rawValue: String) {
        guard let names = try? JSONDecoder().decode([String].self, from: Data(rawValue.utf8)) else { return nil }
        self.names = names
    }
    var rawValue: String { (try? JSONEncoder().encode(names)).map { String(decoding: $0, as: UTF8.self) } ?? "[]" }

    func isFolded(_ tag: String) -> Bool { names.contains { ExactText($0) == ExactText(tag) } }
    mutating func setFolded(_ tag: String, _ folded: Bool) {
        names.removeAll { ExactText($0) == ExactText(tag) }
        if folded { names.append(tag) }
    }
}

extension ConversationGroups {
    /// What a folded group's title says of the chats under it: how many need you, work, wait in the background and are
    /// unread, each chat counted once in that order, with what its Agents do (the web's `tagGroupFoldedCounts`).
    nonisolated struct FoldedCounts: Equatable, Sendable {
        var needsYou = 0, working = 0, backgroundWaiting = 0, unread = 0
    }

    nonisolated static func foldedCounts(_ sessions: [Session], tree: DirectionTree?) -> FoldedCounts {
        var out = FoldedCounts()
        for s in sessions {
            let node = tree?.conversation(s.sessionID)
            if s.state == .needsYou || (node?.counts.needsYou ?? 0) > 0 {
                out.needsYou += 1
            } else if s.waitsInBackground {
                out.backgroundWaiting += 1
            } else if s.state == .working || node?.running == true {
                out.working += 1
            } else if s.showsUnread() {
                out.unread += 1
            }
        }
        return out
    }

    /// The hub's color word as the app draws it; one this app does not know is the quiet ink.
    @MainActor static func color(_ word: String) -> Color { ExtensionUIStyle.color(word) ?? .secondary }
}

/// One group's title (#25940), as the web draws it: its name in a capsule of its color with the fold's chevron, what the
/// folded chats are doing, and how many chats it has unless it is one. The whole row folds it.
struct SidebarGroupHeading: View {
    let name: String
    let color: Color
    let count: Int
    /// What the folded chats are doing; nil while the group is open.
    let folded: ConversationGroups.FoldedCounts?
    let toggle: () -> Void

    private var open: Bool { folded == nil }

    var body: some View {
        Button(action: toggle) {
            HStack(spacing: Theme.Space.s) {
                HStack(spacing: Theme.Space.xs) {
                    Text(name).font(Theme.Font.captionStrong).foregroundStyle(Color.primary).lineLimit(1)
                    DisclosureChevron(open: open).font(Theme.Font.captionStrong).foregroundStyle(Color.secondary)
                }
                .padding(.horizontal, Theme.Space.sm)
                .padding(.vertical, Theme.Space.xs)
                .background(color.opacity(0.18), in: .capsule)
                Spacer(minLength: 0)
                if let folded { SidebarGroupTally(counts: folded) }
                if count != 1 {
                    Text(verbatim: "\(count)").font(Theme.Font.label).monospacedDigit().foregroundStyle(.secondary)
                }
            }
            .padding(.horizontal, Theme.Space.m)
            .padding(.top, Theme.Space.l)
            .padding(.bottom, Theme.Space.xs)
            .contentShape(.rect)
        }
        .buttonStyle(.plain)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(String(localized: "\(name): \(count) chats [Sidebar Group]"))
        .accessibilityValue(([open ? String(localized: "Expanded") : String(localized: "Collapsed [Assistant Sidebar e64447]")]
            + (folded.map(SidebarGroupTally.spoken) ?? [])).joined(separator: String(localized: ", ", comment: "Separator between parts of an accessibility label")))
        .accessibilityAddTraits([.isButton, .isHeader])
        .accessibilityAction { toggle() }
        .accessibilityIdentifier("sidebar-group-" + name)
    }
}

/// The folded group's marks: a dot and a number for each state its chats are in, the sidebar's own marks.
private struct SidebarGroupTally: View {
    let counts: ConversationGroups.FoldedCounts

    private static func parts(_ c: ConversationGroups.FoldedCounts) -> [(count: Int, label: String, color: Color)] {
        [(c.needsYou, AgentState.needsYou.label, StatusPalette.needsYou.dot),
         (c.working, AgentState.working.label, StatusPalette.working.dot),
         (c.backgroundWaiting, String(localized: "Waiting in the background"), StatusPalette.backgroundWaiting.dot),
         (c.unread, AgentState.unread.label, StatusPalette.unread.dot)].filter { $0.0 > 0 }
    }

    static func spoken(_ counts: ConversationGroups.FoldedCounts) -> [String] { parts(counts).map { "\($0.count) \($0.label)" } }

    var body: some View {
        HStack(spacing: Theme.Space.sm) {
            ForEach(Self.parts(counts), id: \.label) { part in
                HStack(spacing: Theme.Space.xs) {
                    Circle().fill(part.color).scaledFrame(width: Theme.Size.dotXS, height: Theme.Size.dotXS)
                    Text(verbatim: "\(part.count)").font(Theme.Font.label).monospacedDigit().foregroundStyle(.secondary)
                }
            }
        }
    }
}

/// A group with no chat keeps its place and says so.
struct SidebarGroupEmptyRow: View {
    var body: some View {
        Text("No Chats Here").font(Theme.Font.secondary).foregroundStyle(.secondary)
            .padding(.horizontal, Theme.Space.m)
            .padding(.vertical, Theme.Sidebar.rowPadding)
            .scaledFrame(minHeight: Theme.Sidebar.row, alignment: .leading)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityIdentifier("sidebar-group-empty")
    }
}

extension View {
    /// The bar of a group's color beside its rows.
    func sidebarGroupBar(_ color: Color) -> some View {
        overlay(alignment: .leading) {
            Capsule().fill(color).frame(width: Theme.Space.xxs)
                .padding(.vertical, Theme.Space.xxs)
                .accessibilityHidden(true)
        }
    }
}
