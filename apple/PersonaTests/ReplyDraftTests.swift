import Foundation
import Testing
@testable import Persona
import PersonaWire

/// The shared cases of a reply draft (spec/fixtures/reply-draft): what Send sends, when it is off, and where its card is.
@MainActor
@Suite(.serialized)
struct ReplyDraftTests {
    nonisolated static let doc: JSONValue = {
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appending(path: "spec/fixtures/reply-draft/cases.json")
        return (try? Data(contentsOf: url)).flatMap { try? JSONDecoder().decode(JSONValue.self, from: $0) } ?? .object([:])
    }()
    nonisolated static func names(_ group: String) -> [String] { doc[group]?.array?.compactMap { $0["name"]?.string } ?? [] }
    static func find(_ group: String, _ name: String) throws -> JSONValue {
        try #require(doc[group]?.array?.first { $0["name"]?.string == name })
    }

    /// What the owner made of a case's draft in the end; nil while untouched.
    private static func edited(_ c: JSONValue) -> String? { c["edits"]?.array?.last?.string }

    private func card(_ body: [String: JSONValue]) -> FeedItem {
        FeedItem(id: "feed_draft", conversation: "c1", at: Date(timeIntervalSince1970: 1_767_323_045), kind: .message, ref: "lark:item_1",
                 body: .object(body.merging(["sender": .string("Example sender"), "text": .string("When is the fix out?")]) { a, _ in a }))
    }

    @Test func theFixtureIsThere() {
        #expect(Self.names("send").count >= 40 && Self.names("shown").count >= 3)
    }

    @Test(arguments: names("send")) func send(_ name: String) async throws {
        let c = try Self.find("send", name)
        let reply = ReplyDraftText.of(draft: c["draft"]?.string, edited: Self.edited(c), earlier: c["earlier"]?.array?.compactMap(\.string) ?? [])
        if let words = c["sends"]?.string {
            #expect(reply == .ready(words) && reply.isReady && reply.notice == nil)
        } else if let blank = c["blank"]?.string {
            #expect(reply == .blank(blank) && !reply.isReady)
            #expect(reply.notice?.contains(blank) == true, "the card says which one")
        } else {
            #expect(reply == .empty && !reply.isReady)
        }
    }

    /// Whatever a card's button does, the store sends no empty reply and none with a blank left.
    @Test(arguments: names("send")) func theStoreSendsOnlyWhatIsReady(_ name: String) async throws {
        let c = try Self.find("send", name), text = Self.edited(c) ?? c["draft"]?.string ?? ""
        guard c["earlier"] == nil else { return } // a card has the one draft
        let hub = FakeHub()
        hub.on("POST", "/api/v1/inbox/lark:item_1/reply", json: #"{"id":"lark:item_1","source":"lark","kind":"mention","title":"Example"}"#)
        var toasts: [Toast] = []
        let store = TasksStore(toast: { toasts.append($0) })
        let original = card(["draft": .string(c["draft"]?.string ?? "")])
        store.received(original)
        await store.sendMessage(original, itemID: "lark:item_1", text: text, api: hub.client)
        let sent = try hub.sent("POST", "/api/v1/inbox/lark:item_1/reply").map { try JSONDecoder().decode(JSONValue.self, from: #require($0.body))["text"]?.string }
        #expect(sent == (c["sends"]?.string).map { [$0] } ?? [])
        if c["blank"] != nil { #expect(toasts.last?.style == .error) }
        #expect(store.busyMessages.isEmpty)
    }

    /// Confirm on a reply suggestion, as it is or with the words changed.
    @Test(arguments: names("send")) func aSuggestionIsConfirmedOnlyWhenItIsReady(_ name: String) async throws {
        let c = try Self.find("send", name), path = "/api/v1/inbox/lark:item_1/suggestion"
        guard let draft = c["draft"]?.string, c["earlier"] == nil else { return }
        let hub = FakeHub(), client = hub.client
        hub.on("POST", path, json: Self.itemJSON)
        let model = InboxSuggestionModel(itemID: "lark:item_1", send: { id, body in try await client.inboxSuggestion(id, body) }, apply: { _ in })
        let outcome = await model.confirm(.init(version: 1, kind: "reply", text: draft), text: Self.edited(c))
        let sent = try hub.sent("POST", path).map { try JSONDecoder().decode(JSONValue.self, from: #require($0.body))["text"]?.string }
        #expect(sent == (c["sends"] == nil ? [] : [Self.edited(c)]))
        #expect((outcome == nil) == (c["sends"] == nil))
        if let blank = c["blank"]?.string { #expect(model.error?.contains(blank) == true, "the card says which one") }
    }

    /// A reply that failed opens with its text again, and with the drafts whose blanks it may still have.
    @Test func aFailedReplyKeepsItsDrafts() async throws {
        let hub = FakeHub()
        hub.on("POST", "/api/v1/inbox/lark:item_1/reply") { _ in throw APIError(status: 500, message: "down") }
        let store = InboxStore(saved: .init(items: [], cursor: nil, hub: nil), cacheFolder: FileManager.default.temporaryDirectory.appending(path: UUID().uuidString))
        let item = try JSONDecoder().decode(InboxItem.self, from: Data(Self.itemJSON.utf8))
        #expect(await store.send(item, text: "It ships on Friday.", drafts: ["It ships on 【date】."], api: hub.client) == false)
        let kept = try #require(store.unsentReplies[item.key])
        #expect(kept.text == "It ships on Friday." && kept.drafts == ["It ships on 【date】."])
    }
    private static let itemJSON = #"{"id":"lark:item_1","source":"lark","kind":"mention","account":"a","account_name":"A","title":"Example","preview":"","count":1}"#

    @Test(arguments: names("shown")) func shown(_ name: String) throws {
        let c = try Self.find("shown", name)
        let item = card((c["body"]?.object ?? [:]).merging(["draft": .string("It ships tonight.")]) { a, _ in a })
        #expect(AssistantEntries.messageWaits(item) == c["needs_you"]?.bool)
        #expect(!ChatLines.drawnFeed([item]).isEmpty == c["chat"]?.bool)
    }
}
