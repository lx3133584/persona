import Foundation
import PersonaWire
import Testing
@testable import Persona

/// A reply draft written before a newer message, by the cases the hub and the web run too
/// (spec/fixtures/inbox/reply_draft.json): the hub says whether it is out of date, and the app takes that word.
@MainActor
struct InboxReplyDraftTests {
    private struct Fixture: Decodable {
        struct Case: Decodable {
            struct Input: Decodable { var item: InboxItem }
            struct Expected: Decodable {
                var targetStale: Bool
                var actions: [String]
                var text: [String: String]
                enum CodingKeys: String, CodingKey { case actions, text, targetStale = "target_stale" }
            }
            var name: String
            var input: Input
            var expected: Expected
        }
        var cases: [Case]
    }

    private static func cases() throws -> [Fixture.Case] {
        let repo = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        return try JSON.decoder.decode(Fixture.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/inbox/reply_draft.json"))).cases
    }

    /// The suggestion as the hub lists it: its own JSON with `target_stale` where the hub says so.
    private static func listed(_ c: Fixture.Case) throws -> InboxItem {
        var item = c.input.item
        let s = try #require(item.suggestion)
        let stale = c.expected.targetStale ? #","target_stale":true"# : ""
        let text = String(decoding: try JSONEncoder().encode(s.text), as: UTF8.self)
        item.suggestion = try JSON.decoder.decode(InboxItem.Suggestion.self,
                                                  from: Data(#"{"version":\#(s.version),"kind":"\#(s.kind)","text":\#(text)\#(stale)}"#.utf8))
        return item
    }

    @Test func theStateAndTheButtonsFollowTheHub() throws {
        let cases = try Self.cases()
        #expect(Set(cases.map(\.expected.targetStale)) == [true, false])
        for c in cases {
            let item = try Self.listed(c), s = try #require(item.suggestion)
            for (lang, text) in c.expected.text { #expect(InboxNow.text(item, lang: lang) == text, "\(c.name) \(lang)") }
            let shown = InboxEventText.actions(s).map { action in
                switch action {
                case .confirm: "confirm"
                case .edit: "edit"
                case .reject: "reject"
                }
            }
            // The card has no button of its own for the hub's other two (instruct, later).
            #expect(Set(shown) == Set(c.expected.actions).subtracting(["instruct", "later"]), "\(c.name)")
        }
    }

    /// An editor opened before the new message still holds the draft: it does not go out from there either.
    @Test func onlyADraftThatStillAnswersIsSent() async throws {
        for c in try Self.cases() {
            let item = try Self.listed(c), hub = FakeHub(), client = hub.client
            let path = "/api/v1/inbox/\(item.id)/suggestion"
            hub.on("POST", path, json: InboxEventsTests.answered)
            let model = InboxSuggestionModel(itemID: item.id, send: { id, body in try await client.inboxSuggestion(id, body) }, apply: { _ in })
            _ = await model.confirm(try #require(item.suggestion), text: "Edited")
            #expect(hub.sent("POST", path).count == (c.expected.targetStale ? 0 : 1), "\(c.name)")
            #expect((model.error == InboxEventText.outdatedNotice) == c.expected.targetStale, "\(c.name)")
        }
    }
}
