import Foundation
import MarkdownUI
import PersonaKit
import SwiftUI
import PersonaWire

/// Pre-parsed rich segments of an assistant message (`persona-view` fences and surrounding prose): built once inside
/// `AssistantRowText` (off the main thread via `RowMemo.prewarm`), eliminating per-body fence parsing, Markdown
/// rewrites, `PathMarkdown` scans, and inline card JSON decoding/validation (P4).
nonisolated struct AssistantRichDocument {
    enum Segment: Identifiable {
        case prose(id: String, markdown: MarkdownContent, paths: PathMarkdown)
        case card(id: String, ordinal: Int, view: ExtensionView, bindings: ExtensionV14BindingMap)
        case fallback(id: String, text: String)

        var id: String {
            switch self {
            case .prose(let id, _, _), .card(let id, _, _, _), .fallback(let id, _): id
            }
        }
    }

    static var empty: AssistantRichDocument { AssistantRichDocument(segments: []) }
    let segments: [Segment]
    var hasCards: Bool { !segments.isEmpty }

    private init(segments: [Segment]) {
        self.segments = segments
    }

    init(_ text: String) {
        // Fast path: genuine `persona-view` blocks always require a backtick or tilde fence.
        guard text.contains("```") || text.contains("~~~") else {
            segments = []
            return
        }
        let blocks = AssistantViewBlocks.parse(text)
        guard !blocks.isEmpty else {
            segments = []
            return
        }
        var out: [Segment] = []
        out.reserveCapacity(blocks.count * 2 + 1)
        var position = text.startIndex

        func appendProse(_ raw: Substring, id: String) {
            let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !trimmed.isEmpty else { return }
            let source = Links.markdown(MathMarkdown.rewrite(CJKEmphasis.apply(InlineCodeGap.apply(ReplyBreaks.apply(trimmed)))))
            out.append(.prose(id: id, markdown: MarkdownContent(SingleTildeEscape.apply(source)), paths: PathMarkdown(source)))
        }

        for block in blocks {
            if position < block.range.lowerBound {
                appendProse(text[position..<block.range.lowerBound], id: "text-\(block.ordinal)")
            }
            if block.closed, block.ordinal < AssistantViewBlocks.maxBlocks,
               block.content.utf8.count <= AssistantViewBlocks.maxContentBytes,
               let decoded = AssistantRichMarkdown.decodeWithBindings(block.content) {
                out.append(.card(id: "view-\(block.ordinal)", ordinal: block.ordinal, view: decoded.view, bindings: decoded.bindings))
            } else {
                let fallback = AssistantCardText.replacingCards(String(text[block.range]))
                out.append(.fallback(id: "view-\(block.ordinal)", text: fallback))
            }
            position = block.range.upperBound
        }
        if position < text.endIndex {
            appendProse(text[position...], id: "tail")
        }
        segments = out
    }
}

/// Splits only genuine assistant fences. All other Markdown, including code examples, keeps its normal renderer.
struct AssistantRichMarkdown: View {
    var text: String
    var itemID: String
    var memo: AssistantRowText
    var memoKey: String
    /// When true (boxed assistant layout), box prose segments individually so inline rich cards sit directly
    /// on the chat page surface at full width without double-card nesting.
    var boxed = false
    @Environment(\.assistantCardConversation) private var conversation
    @Environment(AppModel.self) private var app

    var body: some View {
        #if DEBUG || PERF_SIGNPOST
        let _ = PerfTrace.body("AssistantRichMarkdown")
        #endif
        let segments = memo.rich.segments
        if conversation == nil || segments.isEmpty {
            LinkedMarkdown(plain: memo.markdown, paths: memo.paths, key: memoKey)
                .frame(maxWidth: .infinity, alignment: .leading)
                .chatBoxed(Theme.ChatBox.persona, on: boxed)
        } else if let conversation {
            VStack(alignment: .leading, spacing: Theme.Space.sm) {
                ForEach(segments) { segment in
                    switch segment {
                    case .prose(let id, let markdown, let paths):
                        LinkedMarkdown(plain: markdown, paths: paths, key: memoKey + "/" + id)
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .chatBoxed(Theme.ChatBox.persona, on: boxed)
                    case .card(_, let ordinal, let view, let bindings):
                        card(ordinal: ordinal, view: view, bindings: bindings, conversation: conversation)
                    case .fallback(_, let fallbackText):
                        Text(fallbackText)
                            .font(Theme.Font.body).textSelection(.enabled)
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .card(padding: Theme.Space.m)
                            .accessibilityIdentifier("assistant-view-fallback")
                    }
                }
            }
        }
    }

    @ViewBuilder private func card(ordinal: Int, view: ExtensionView, bindings: ExtensionV14BindingMap,
                                   conversation: SessionKey) -> some View {
        let _ = {
            if !bindings.isEmpty { ExtensionV14BindingCache.shared.store(bindings, for: view) }
        }()
        let location = AssistantCardLocation(key: itemID + "/" + String(ordinal),
            scope: AssistantViewScope(group: conversation.group, conversation: conversation.sessionID))
        InteractiveAssistantViewCard(view: view,
            registered: app.features(conversation.group).contains("assistant_views") && AssistantViewsStore.shared.isRegistered(location.key, scope: location.scope),
            location: location, deps: .live(location))
    }

    nonisolated static func decodeWithBindings(_ text: String) -> (view: ExtensionView, bindings: ExtensionV14BindingMap)? {
        guard let data = text.data(using: .utf8), data.count <= AssistantViewBlocks.maxContentBytes,
              let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let fallback = json["fallback"] as? String, !fallback.isEmpty, fallback.count <= 2000 else { return nil }
        let view: ExtensionView
        let bindings: ExtensionV14BindingMap
        if json["sections"] != nil {
            guard let decoded = ExtensionV14Bindings.decodeView(from: data) else { return nil }
            view = decoded.view
            bindings = decoded.bindings
        } else {
            guard json["type"] is String, let component = try? JSON.decoder.decode(ExtensionComponent.self, from: data) else { return nil }
            view = ExtensionView(sections: [ExtensionSection(items: [component])], fallback: fallback)
            if let rawVal = try? JSON.decoder.decode(JSONValue.self, from: data) {
                bindings = ExtensionV14Bindings.extractComponentBindings(from: rawVal)
                if !bindings.isEmpty { ExtensionV14BindingCache.shared.store(bindings, for: view) }
            } else {
                bindings = .empty
            }
        }
        guard supports(view), ExtensionV14Bindings.validate(view: view, bindings: bindings).isEmpty else { return nil }
        return (view, bindings)
    }

    nonisolated static func decode(_ text: String) -> ExtensionView? {
        decodeWithBindings(text)?.view
    }
    /// Knowing a generated wire type does not mean this UI version can draw it. HTML has its own verified host.
    nonisolated static func supports(_ view: ExtensionView) -> Bool {
        guard (view.pages?.count ?? 0) <= 8 else { return false }
        for page in [view] + Array((view.pages ?? [:]).values) {
            guard page.sections.flatMap(\.items).count <= 300 else { return false }
            for item in page.sections.flatMap(\.items) {
                switch item {
                case .unknown: return false
                case .field(let field) where field.kind == "secret": return false
                case .html: continue
                default:
                    // Drawn by the app's renderer, as a card is (`ExtensionUIContext.cardVersion`).
                    guard (ExtensionComponent.since[item.type] ?? Int.max) <= ExtensionUIContext.cardVersion else { return false }
                }
            }
        }
        return true
    }
}

extension AssistantViewModel.Deps {
    /// Uses only the protocol's generated inputs and restores snapshots from this card's own hub group.
    static func live(_ location: AssistantCardLocation) -> Self {
        .init(send: { submission in
            guard let api = AppModel.shared.api(location.scope.group) else { throw APIError(status: 0, message: String(localized: "Not connected to the hub yet")) }
            if let text = submission.htmlText {
                let input = ExtensionAssistantHTMLActionInput(kind: "reply", componentKey: submission.action, page: submission.page,
                    expectedVersion: submission.version, text: text, clientMsgId: submission.clientMsgID, confirmed: submission.confirmed)
                return try await api.assistantHTMLReply(conversation: location.scope.conversation, key: location.key, input: input)
            }
            let input = ExtensionViewActionInput(action: submission.action, page: submission.page,
                values: submission.values.isEmpty ? nil : submission.values, clientMsgId: submission.clientMsgID,
                confirmed: submission.confirmed, expectedVersion: submission.version)
            return try await api.assistantViewAction(conversation: location.scope.conversation, key: location.key, input: input)
        }, recover: {
            let store = AssistantViewsStore.shared, epoch = AssistantViewsStore.shared.epoch
            guard let api = AppModel.shared.api(location.scope.group), let feed = try? await api.feed(conversation: location.scope.conversation),
                  store.epoch == epoch else { return }
            store.receive(feed.views ?? [:], conversation: location.scope.conversation, group: location.scope.group)
            store.receiveActions(feed.viewActions ?? [:], conversation: location.scope.conversation, group: location.scope.group)
            store.receiveBlocks(feed.viewBlocks ?? [], conversation: location.scope.conversation, group: location.scope.group)
        }, htmlOpen: { input in
            guard let api = AppModel.shared.api(location.scope.group) else { throw APIError(status: 0, message: String(localized: "Not connected to the hub yet")) }
            return try await api.assistantHTMLOpen(conversation: location.scope.conversation, key: location.key, input: input)
        })
    }
}
