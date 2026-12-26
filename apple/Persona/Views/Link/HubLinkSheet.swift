import SwiftUI

/// A page a link to one of Persona's pages opens over the screen it was tapped on (`HubLinkSheet`, #9926): a to-do, a
/// knowledge entry or a computer, the way a chat's own link to a to-do opens (#2696); or the card a notification is about.
extension View {
    /// Where the link was tapped: a sheet on a phone, pushed into the detail column in regular width
    /// (`detailPresentation`). A computer's page is a sheet in either: its rows push by value, and over a page pushed by
    /// view they would land under it. A stack that takes values has it on its path instead (`taskDetailByValue`).
    func hubLinkSheet(_ sheet: Binding<HubLinkSheet?>) -> some View {
        detailPresentation(item: sheet, asSheet: \.pushesByValue) { page in
            HubLinkSheetPage(page: page) { sheet.wrappedValue = nil }
        }
    }

    /// At the app's root (a link from outside the app, a screen with no handler of its own): a sheet, there is no
    /// stack to push into.
    func rootHubLinkSheet(_ sheet: Binding<HubLinkSheet?>, onDismiss: @escaping () -> Void) -> some View {
        self.sheet(item: sheet, onDismiss: onDismiss) { page in
            HubLinkSheetPage(page: page) { sheet.wrappedValue = nil }
        }
    }
}

private struct HubLinkSheetPage: View {
    var page: HubLinkSheet
    var close: () -> Void

    var body: some View {
        if page.pushesByValue {
            ComputersStack(close: close) { page.destination.sheetDone(close) }
        } else {
            DetailStack { SheetPage(page: page, close: close) }
        }
    }

    private struct SheetPage: View {
        @Environment(\.detailPushed) private var pushed
        var page: HubLinkSheet
        var close: () -> Void

        var body: some View {
            let shown = page.destination.sheetDone(close)
            // A sheet's stack is its own: nothing is pushed on the stack under the sheet. Pushed, the stack it is in has it.
            if pushed { shown } else { shown.linkedPages().environment(\.splitPush, nil) }
        }
    }
}

private extension View {
    /// What a page in a sheet's own stack pushes by value.
    /// `links`: `ChatView.links`.
    func linkedPages(links: SplitPush? = nil) -> some View {
        navigationDestination(for: SessionKey.self) { ChatView(key: $0, links: links).id($0) }
            .navigationDestination(for: HomeTerminalRoute.self) { HomeTerminalView(initialMachine: $0.machine, initialTerminal: $0.terminal) }
            .navigationDestination(for: TerminalsRoute.self) { TerminalsView(only: $0.machine) }
            .navigationDestination(for: MachineUsageMapRoute.self) { UsageMapView(route: $0) }
    }
}

/// The stack of a computer's sheet. The page under the sheet hands its chats the ways to move its own stack (open a space, an
/// Agent's subagents, a card's Agent, a link), and a sheet inherits them: tapped here they moved the stack under it.
/// Here each moves this stack. The chats here are neither that split's first page nor the chat hosted there (a
/// subagent's, whose title and Back they took). All of it is set on the stack: what it pushes does not read what is set on its
/// first page (docs/lessons/ios.md).
struct ComputersStack<Page: View>: View {
    @Environment(AppModel.self) private var model
    var close: () -> Void
    @ViewBuilder var page: Page
    @State private var path = NavigationPath()
    /// The spaces opened from a chat here, by their place on `path`: the same one opened from an Agent of it goes back to it.
    @State private var spaceAt: [Int: String] = [:]
    @State private var spaces = SpaceOpener()
    @State private var subagents = SubagentsOverviewOpener()
    @State private var linkPush = SplitPush()

    var body: some View {
        let links = linkPush.set { path.append($0) }
        NavigationStack(path: $path) {
            page
                .linkedPages(links: links)
                .navigationDestination(for: SpaceRoute.self) { SpaceView(spaceKey: $0.id) }
                .navigationDestination(for: MachineRoute.self) { MachineSpacesView(ref: $0.ref) }
                .navigationDestination(for: MachineDetailRoute.self) { MachineDetailView(ref: $0.ref) }
                .navigationDestination(for: InboxChatRoute.self) { ChatView(key: $0.key, itemManager: $0.manager, links: links).id($0.key) }
                .navigationDestination(for: HubLinkSheet.self) { $0.destination.environment(\.detailPushed, true) }
        }
        .environment(\.openSpace, spaces.set(openSpace))
        .environment(\.openSubagentsOverview, subagents.set { path.append($0) })
        // Without one from outside (the Mac, a link's own sheet) a card's Agent closes the sheet and opens as anywhere.
        .transformEnvironment(\.pushInboxChat) { handed in
            if handed != nil { handed = { path.append($0) } }
        }
        // The chat under the sheet would show the link under it.
        .environment(\.openURL, OpenURLAction { url in
            guard let opened = model.openOwnLink(url) else { return .systemAction }
            if case .sheet(let page) = opened { path.append(page) }
            return .handled
        })
        .environment(\.splitPush, nil)
        .environment(\.splitDetail, nil)
        .environment(\.splitShowList, nil)
        .environment(\.hostedChat, nil)
        .onChange(of: path.count) { _, count in spaceAt = spaceAt.filter { $0.key < count } }
        // Something opened on a page of the app's own, which this sheet covers.
        .onChange(of: model.pagesOpenedUnder) { close() }
    }

    private func openSpace(_ id: String) {
        if spaceAt[path.count - 2] == id { path.removeLast(); return }
        spaceAt[path.count] = id
        path.append(SpaceRoute(id: id))
    }
}

extension HubLinkSheet {
    /// A computer's page: its Agents, Terminal and tabs rows are values.
    var pushesByValue: Bool {
        if case .machine = self { true } else { false }
    }

    @ViewBuilder var destination: some View {
        switch self {
        case .todo(let id): TodoDetailView(todoID: id)
        case .knowledge(let entry): KnowledgeDetailView(entry: entry)
        case .machine(let ref): MachineDetailView(ref: ref)
        case .card(let id, let group): LinkedCardPage(id: id, group: group)
        }
    }
}
