import SwiftUI

/// The card a notification opens (`HubLinkSheet.card`), as the web's page of one request (web/src/views/RequestPage.tsx).
/// The app may not have it yet (just launched, or back from the background), so its hub is asked before the page says the
/// card is over. Once answered, here or anywhere else, the page goes, as `SessionlessCardSheet` does.
struct LinkedCardPage: View {
    @Environment(AppModel.self) private var model
    @Environment(\.dismiss) private var dismiss
    var id: String
    var group: String
    /// Loaded: its hub answered, and has no such card waiting.
    @State private var gone = Loadable<Void>.loading
    @State private var attempt = 0

    private var card: Interaction? { model.pendingInteractions.first { $0.id == id && $0.group == group } }

    var body: some View {
        Group {
            if let card {
                SessionlessCardPage(interaction: card)
            } else {
                LoadableContent(state: gone, retry: { attempt += 1 }) { _ in
                    EmptyStateView(symbol: Theme.Icon.success, title: String(localized: "This request is no longer pending"), message: "")
                }
                .themedPage()
            }
        }
        .presentationDetents([.medium, .large])
        .task(id: attempt) {
            guard card == nil else { return }
            gone = .loading
            gone = await model.rereadCards(group) ? .loaded(()) : .failed(String(localized: "Couldn’t load this request"))
        }
        .onChange(of: card == nil) { _, over in
            if over { dismiss() }
        }
    }
}

extension AppModel {
    /// Reads `group`'s pending cards again, for a page whose card is not among them. An answer that says nothing of what
    /// the hub has now (`refreshInteractions`: the connection is still coming up) or a passing failure is asked again for
    /// `seconds`; false when none came.
    func rereadCards(_ group: String, for seconds: TimeInterval = 10) async -> Bool {
        let end = Date.now.addingTimeInterval(seconds)
        repeat {
            do {
                if try await refreshInteractions(group) { return true }
            } catch {
                guard error.isPassing else { return false }
            }
            try? await Task.sleep(for: .milliseconds(500))
        } while Date.now < end && !Task.isCancelled
        return false
    }
}
