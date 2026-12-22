import SwiftUI

/// Ask What This Is About on a waiting reply draft (the web's `MessageDraft`), as `AskAboutDecision` does for a
/// decision: what they wrote, the draft as it reads here and its task over the composer of the main chat, or of the
/// direction conversation the task belongs to. Nothing is sent, and the draft keeps waiting.
@MainActor enum AskAboutDraft {
    /// `direction`: the session id the hub names (`CardActions.ReplyDraft.askInDirection`); nil asks in the main chat.
    /// False when there is no such chat to open, said in a toast.
    @discardableResult
    static func open(_ card: FeedItem, draft: String, todo: TodoItem?, direction: String? = nil, model: AppModel = .shared) -> Bool {
        guard let main = model.assistantMain else {
            model.toast = Toast(String(localized: "Persona's main chat isn't set up yet"), style: .error)
            return false
        }
        let key = direction.map { SessionKey(group: model.hub?.group ?? "", machineID: machine(of: $0, main: main, model: model), sessionID: $0) }
        AskAboutDecision.put(context(card, draft: draft, todo: todo), over: key ?? main, model: model)
        return true
    }

    /// A direction conversation's computer: its own row's, or the main chat's while the app has not listed it.
    private static func machine(of id: String, main: SessionKey, model: AppModel) -> String {
        let row = model.assistantConfig?.conversations.first { $0.sessionID == id }?.machineID
        return row?.isEmpty == false ? row! : main.machineID
    }

    /// The card as the composer's context block; it opens the to-do, as a decision's does. A card whose message nobody
    /// can tell any more has neither `original` nor `text`, and quotes none.
    nonisolated static func context(_ card: FeedItem, draft: String, todo: TodoItem?) -> ContextRef {
        let from = [card.sender, card.chat].compactMap { $0?.isEmpty == false ? $0 : nil }.joined(separator: " · ")
        var said: [String] = []
        if let original = card.original {
            said = [String(localized: "What they wrote (\(from)):"), original, ""]
        } else if let start = card.text, !start.isEmpty {
            said = [String(localized: "What they wrote (\(from)), only how it begins:"), start, ""]
        }
        let text = (said + [
            String(localized: "The drafted reply (not sent):"), draft, "",
            String(localized: "The owner is asking about this reply draft, which is still waiting. Explain the background or why it says what it says, and leave the draft waiting: do not send, rewrite or drop it until the owner clearly decides."),
        ]).joined(separator: "\n")
        return ContextRef(kind: "context", title: String(localized: "To-do · \(todo?.title ?? card.chat ?? "")"),
                          url: "persona://task/\(card.todoID ?? "")", text: text)
    }
}

/// What Reject with a Reason unfolds on a reply draft's card, in place of its buttons: the owner's words, with Send Back
/// on the field's line (as a decision's Other…) and Cancel over it, so neither is under the keyboard. The words stay
/// while the card does, so a send that failed is sent again as it was.
struct DraftRejectField: View {
    @Binding var reason: String
    var busy: Bool
    var cancel: () -> Void
    var send: () -> Void
    @FocusState private var focused: Bool

    private var blank: Bool { reason.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }

    var body: some View {
        VStack(alignment: .leading, spacing: Theme.Space.s) {
            HStack(spacing: Theme.Space.s) {
                Text("What's wrong with it, and what should change?")
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                    .frame(maxWidth: .infinity, alignment: .leading)
                Button(action: cancel) { Text("Cancel").lineLimit(1).buttonLabelHeight() }
                    .themedButton()
                    .fixedSize()
                    .disabled(busy)
                    .accessibilityIdentifier("messageCard.reject.cancel")
            }
            .font(Theme.Font.captionStrong)
            HStack(alignment: .bottom, spacing: Theme.Space.s) {
                TextField(String(localized: "For example: say which release has the fix"), text: $reason, axis: .vertical)
                    .font(Theme.Font.body)
                    .lineLimit(1...6)
                    .focused($focused)
                    .disabled(busy)
                    .padding(.horizontal, Theme.Space.m)
                    .padding(.vertical, Theme.Space.s)
                    .background(Theme.Fill.well, in: .rect(cornerRadius: Theme.Radius.control, style: .continuous))
                    .accessibilityLabel(String(localized: "What's wrong with it, and what should change?"))
                    .accessibilityIdentifier("messageCard.reject.field")
                Button(action: send) {
                    Text("Send Back [Reply Draft]").lineLimit(1).buttonLabelHeight()
                        .opacity(busy ? 0 : 1)
                        .overlay { if busy { ProgressView().controlSize(.small) } }
                }
                .font(Theme.Font.captionStrong)
                .themedButton(prominent: true)
                .fixedSize()
                .disabled(busy || blank)
                .accessibilityIdentifier("messageCard.reject.send")
            }
        }
        .onAppear { focused = true }
    }
}
