import SwiftUI

/// The filters and the search the Inbox's list has on: what an item opened from it goes by to say which others of its
/// chat the row stood for.
@MainActor @Observable final class InboxListFilter {
    static let shared = InboxListFilter()
    var filter = InboxProjection.Filter()
}

/// An opened item. Where its row stood for several of its chat, the others are over it to choose from, as on the web
/// (docs/assistant/inbox.md "Chats in one row").
struct InboxItemPage: View {
    var item: InboxItem
    var accounts: [MailAccount]
    var app: AppModel
    /// The one chosen in the opened item's place.
    @State private var chosen: InboxItem?
    @State private var memo = InboxProjectionMemo()
    @Environment(\.dismiss) private var dismiss

    private var shown: InboxItem { chosen ?? item }

    /// Its row's items as the list has them now; nil once it is done or alone.
    private var stack: [InboxItem]? {
        let store = InboxStore.shared
        let current = InboxDetailView.resolveCurrent(item: shown, items: store.items, history: store.history)
        guard !current.isDone else { return nil }
        return memo(store.items, filter: InboxListFilter.shared.filter, revision: store.itemsRevision).stacks[current.triage]?.stack(of: current)
    }

    var body: some View {
        InboxDetailView(item: shown, accounts: accounts, app: app)
            .id(InboxDetailView.identity(for: shown))
            .safeAreaInset(edge: .top, spacing: Theme.Space.flush) {
                if let stack {
                    InboxStackBar(items: stack, current: shown.key, choose: { chosen = $0 }) {
                        InboxStore.shared.setDone(stack, true)
                        dismiss()
                    }
                }
            }
    }
}

/// A chat's open items in a line, the one in front marked; Mark All as Done files them all and goes back to the list.
struct InboxStackBar: View {
    var items: [InboxItem]
    /// The one in front, by its key.
    var current: String
    var choose: (InboxItem) -> Void
    var allDone: () -> Void

    var body: some View {
        HStack(spacing: Theme.Space.s) {
            ScrollViewReader { proxy in
                ScrollView(.horizontal) {
                    HStack(spacing: Theme.Space.xs) {
                        ForEach(items, id: \.key) { choice($0) }
                    }
                    .padding(.leading, Theme.Space.page)
                }
                .scrollIndicators(.hidden)
                .onAppear { proxy.scrollTo(current) }
                .onChange(of: current) { _, key in withAnimation(Theme.Motion.standard) { proxy.scrollTo(key) } }
            }
            .accessibilityElement(children: .contain)
            .accessibilityLabel("Open items in this conversation")
            Button("Mark All as Done", action: allDone)
                .font(Theme.Font.secondary)
                .foregroundStyle(Theme.accent)
                .fixedSize()
                .tapTargetHeight()
                .buttonStyle(.plain)
                .padding(.trailing, Theme.Space.page)
                .accessibilityIdentifier("inbox.stack.allDone")
        }
        .background(.bar)
        .overlay(alignment: .bottom) { Divider() }
    }

    private func choice(_ item: InboxItem) -> some View {
        let on = item.key == current
        let label = InboxStacks.label(item)
        let subject = label.subject ?? WhenText.text(of: item.updatedAt)
        return Button {
            Haptics.tap()
            choose(item)
        } label: {
            Text(verbatim: [label.sender, subject].compactMap { $0 }.joined(separator: " · "))
                .font(on ? Theme.Font.secondaryStrong : Theme.Font.secondary)
                .foregroundStyle(on ? .primary : .secondary)
                .lineLimit(1)
                .scaledWidthCap(192)
                .padding(.horizontal, Theme.Space.s)
                .padding(.vertical, Theme.Space.xs)
                .background(on ? Theme.accent.opacity(0.1) : .clear, in: .capsule)
                .tapTargetHeight()
                .contentShape(.rect)
        }
        .buttonStyle(.plain)
        .accessibilityAddTraits(on ? .isSelected : [])
        .accessibilityIdentifier("inbox.stack.item")
    }
}
