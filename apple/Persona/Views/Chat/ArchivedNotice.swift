import SwiftUI

/// What an archived chat says of itself, with Restore: the footer of an Agent's transcript, or the line over a Persona
/// conversation's box (`spec/fixtures/archived-chat`).
struct ArchivedNotice: View {
    @Environment(AppModel.self) private var model
    @State private var restoring = false
    let session: Session

    var body: some View {
        let id = session.assistant ? "archived-conversation" : "archived-agent"
        NoticeBanner(text: session.archivedNotice ?? "", tone: .neutral, symbol: Theme.Icon.archive, lineLimit: nil) {
            Button {
                restoring = true
                Task {
                    await model.restore(session)
                    restoring = false
                }
            } label: {
                HStack(spacing: Theme.Space.xs) {
                    if restoring { ProgressView() }
                    Text("Restore").lineLimit(1)
                }
                .scaledFrame(minHeight: Theme.Size.tapTarget)
            }
            .disabled(restoring)
            .accessibilityIdentifier(id + "-restore")
        }
        .accessibilityIdentifier(id + "-notice")
    }
}
