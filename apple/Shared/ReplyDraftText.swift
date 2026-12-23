import Foundation

/// What Send on a reply draft sends: the words as they read on its card or in its box (spec/fixtures/reply-draft, the
/// web's `draftBlank`, the hub's `inboxsend.CheckBlank`). Nothing goes with no words, nor with a blank left to fill in.
nonisolated enum ReplyDraftText: Equatable, Sendable {
    case ready(String)
    case empty
    /// The first 【…】 or {{…}} of the draft still there, as the words have it.
    case blank(String)

    /// `edited`: what the owner made of it, nil while it is as the AI wrote it. Cleared is cleared: never the draft again.
    /// `earlier`: the other drafts the box held.
    static func of(draft: String?, edited: String?, earlier: [String] = []) -> ReplyDraftText {
        let text = edited ?? draft ?? ""
        guard !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return .empty }
        if let blank = blank(in: text, drafts: earlier + [draft ?? ""]) { return .blank(blank) }
        return .ready(text)
    }

    var isReady: Bool {
        if case .ready = self { return true }
        return false
    }

    /// What the card says over a Send that is off; nil when the empty field says it.
    var notice: String? {
        guard case .blank(let blank) = self else { return nil }
        return String(localized: "The draft still has a blank “\(blank)”. Fill it in or delete it before sending.")
    }

    /// Only the drafts tell what is a blank: a pair of brackets in the reply that says no more than a part of what a blank
    /// of theirs says, spaces aside, is that blank, not filled in. The owner's own brackets go out otherwise.
    private static func blank(in text: String, drafts: [String]) -> String? {
        // over more than one line a draft's are words, or code
        let blanks = drafts.flatMap(pairs).filter { !$0.unicodeScalars.contains("\n") }.map(says)
        return pairs(text).first { pair in
            let said = says(pair)
            return blanks.contains { said.isEmpty || ($0 as NSString).range(of: said, options: .literal).location != NSNotFound }
        }
    }

    private static let pair = try! NSRegularExpression(pattern: #"【[^【】]*】|\{\{[^\{\}]*\}\}"#)
    private static func pairs(_ text: String) -> [String] {
        pair.matches(in: text, range: NSRange(location: 0, length: (text as NSString).length)).map { (text as NSString).substring(with: $0.range) }
    }

    private static func says(_ pair: String) -> String {
        var said = String.UnicodeScalarView()
        said.append(contentsOf: pair.unicodeScalars.filter { !$0.properties.isWhitespace && !"【】{}".unicodeScalars.contains($0) })
        return String(said)
    }
}
