import SwiftUI

/// A page a link to one of Persona's pages opens over the screen it was tapped on (`HubLinkSheet`, #9926): a to-do, a
/// knowledge entry or a computer, the way a chat's own link to a to-do opens (#2696); or the card a notification is about.
extension View {
    /// Where the link was tapped: a sheet on a phone, pushed into the detail column in regular width
    /// (`detailPresentation`).
    func hubLinkSheet(_ sheet: Binding<HubLinkSheet?>) -> some View {
        detailPresentation(item: sheet) { page in
            DetailStack { HubLinkSheetPage(page: page) { sheet.wrappedValue = nil } }
        }
    }

    /// At the app's root (a link from outside the app, a screen with no handler of its own): a sheet, there is no
    /// stack to push into.
    func rootHubLinkSheet(_ sheet: Binding<HubLinkSheet?>, onDismiss: @escaping () -> Void) -> some View {
        self.sheet(item: sheet, onDismiss: onDismiss) { page in
            NavigationStack { HubLinkSheetPage(page: page) { sheet.wrappedValue = nil } }
        }
    }
}

private struct HubLinkSheetPage: View {
    @Environment(\.detailPushed) private var pushed
    var page: HubLinkSheet
    var close: () -> Void

    var body: some View {
        let shown = page.destination.sheetDone(close)
        // A sheet's stack is its own: what a computer's page pushes by value is declared here, and nothing is pushed on the
        // stack under the sheet. Pushed, the stack it is in has it.
        if pushed {
            shown
        } else {
            shown
                .navigationDestination(for: SessionKey.self) { ChatView(key: $0).id($0).environment(\.overviewAsSheet, true) }
                .navigationDestination(for: HomeTerminalRoute.self) { HomeTerminalView(initialMachine: $0.machine, initialTerminal: $0.terminal) }
                .navigationDestination(for: TerminalsRoute.self) { TerminalsView(only: $0.machine) }
                .navigationDestination(for: MachineUsageMapRoute.self) { UsageMapView(route: $0) }
                .environment(\.splitPush, nil)
        }
    }
}

extension HubLinkSheet {
    @ViewBuilder var destination: some View {
        switch self {
        case .todo(let id): TodoDetailView(todoID: id)
        case .knowledge(let entry): KnowledgeDetailView(entry: entry)
        case .machine(let ref): MachineDetailView(ref: ref)
        case .card(let id, let group): LinkedCardPage(id: id, group: group)
        }
    }
}
