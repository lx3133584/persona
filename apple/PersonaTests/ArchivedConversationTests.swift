import Foundation
import PersonaWire
import Testing
@testable import Persona

/// An archived Persona conversation, by the cases the web runs too (spec/fixtures/archived-chat): what the open chat says
/// of itself, where Restore asks, and the chat a link opens before any list is read.
@MainActor @Suite(.serialized)
struct ArchivedConversationTests {
    private struct Fixture: Decodable {
        struct Case: Decodable {
            struct Input: Decodable { var session: Session }
            struct Expected: Decodable { var notice: String?; var restore: String? }
            var name: String
            var input: Input
            var expected: Expected
        }
        struct Link: Decodable {
            struct Input: Decodable {
                var url: URL
                var listed: [JSONValue]
                var readByID: [String: String]?
                enum CodingKeys: String, CodingKey { case url, listed, readByID = "read_by_id" }
            }
            struct Expected: Decodable {
                var machineID: String?
                var sessionID: String?
                var item: String?
                var notice: String?
                var told: String?
                enum CodingKeys: String, CodingKey { case item, notice, told, machineID = "machine_id", sessionID = "session_id" }
            }
            var name: String
            var input: Input
            var expected: Expected
        }
        var texts: [String: [String: String]]
        var cases: [Case]
        var links: [Link]
    }

    private static func fixture() throws -> Fixture {
        let repo = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        return try JSON.decoder.decode(Fixture.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/archived-chat/cases.json")))
    }

    private static func notice(_ s: Session?) -> String? {
        guard let s, s.archivedNotice != nil else { return nil }
        return s.isArchivedConversation ? "conversation" : "agent"
    }

    @Test func anArchivedChatSaysWhichKindItIsAndIsRestoredAmongItsOwn() async throws {
        for c in try Self.fixture().cases {
            let s = c.input.session
            #expect(Self.notice(s) == c.expected.notice, "\(c.name)")
            guard let restore = c.expected.restore else { continue }
            let hub = FakeHub()
            hub.on("POST", restore, json: "{}")
            let app = try makeApp(hub)
            app.applySessions([s.machineRef: [s]])
            if s.isArchivedAgent { app.holdArchivedAgent(s) }
            await app.restore(s)
            #expect(hub.requests.filter { $0.method == "POST" }.map(\.path) == [restore], "\(c.name)")
            if s.assistant { #expect(Self.notice(app.session(s.key)) == nil, "\(c.name)") }
        }
    }

    @Test func aRefusedRestoreLeavesTheNotice() async throws {
        let c = try #require(try Self.fixture().cases.first { $0.expected.notice == "conversation" })
        let s = c.input.session, hub = FakeHub()
        hub.on("POST", try #require(c.expected.restore)) { _ in throw APIError(status: 503, message: "unavailable") }
        let app = try makeApp(hub)
        app.applySessions([s.machineRef: [s]])
        await app.restore(s)
        #expect(Self.notice(app.session(s.key)) == "conversation")
    }

    /// The notice is the web's, in every language of the app.
    @Test func theNoticeReadsAsOnTheWeb() throws {
        let texts = try #require(try Self.fixture().texts["conversation"])
        #expect(Set(texts.keys) == ["en", "zh-Hans", "ja"])
        for (language, text) in texts {
            let path = try #require(Bundle.main.path(forResource: language, ofType: "lproj"), "no \(language) strings")
            let bundle = try #require(Bundle(path: path))
            #expect(bundle.localizedString(forKey: try #require(texts["en"]), value: nil, table: nil) == text, "\(language)")
        }
    }

    /// A hub that lists the link's rows and answers a read by the conversation's id on each computer as the case says, 404
    /// on any other. `wait` runs before each answer.
    private static func hub(_ link: Fixture.Link, main: String = "", wait: @escaping @MainActor (LocalRequest) async -> Void = { _ in }) throws -> FakeHub {
        let hub = FakeHub()
        let listed = String(decoding: try JSONEncoder().encode(link.input.listed), as: UTF8.self)
        hub.onAsync("GET", "/api/v1/assistant") { request in
            await wait(request)
            // Without the archived ones asked for, the hub leaves them out.
            let rows = request.query["archived"] == "1" ? listed : "[]"
            return Data(#"{"manager":"m-1","machine_id":"mac-1","launcher":"","cwd":"","main":"\#(main)","conversations":\#(rows)}"#.utf8)
        }
        for (machine, answer) in link.input.readByID ?? [:] {
            hub.onAsync("GET", "/api/v1/sessions/\(machine)/\(link.input.url.lastPathComponent)/items") { request in
                await wait(request)
                guard answer == "items" else { throw APIError(status: 410, message: "deleted", fields: ["code": "conversation_deleted"]) }
                return Data(#"{"items":[{"id":"m1","seq":1,"role":"user","kind":"text","text":"Hello"}],"has_more":false}"#.utf8)
            }
        }
        return hub
    }

    /// The link as the hub writes it, with all it says.
    private static func webLink(_ link: Fixture.Link, on hub: FakeHub) throws -> URL {
        var parts = try #require(URLComponents(url: hub.url.appending(path: "persona").appending(path: link.input.url.lastPathComponent),
                                               resolvingAgainstBaseURL: false))
        parts.percentEncodedQuery = link.input.url.query(percentEncoded: true)
        return try #require(parts.url)
    }

    private static func told(_ said: String?) -> String? {
        switch said {
        case "deleted": String(localized: "This conversation is no longer available.")
        case "not_opened": String(localized: "Couldn’t open the conversation")
        default: nil
        }
    }

    /// Whatever the app knows of the hub's assistants by then: not read yet, only the one that answers, or another too.
    @Test(arguments: [[], ["m-1"], ["m-1", "m-2"]]) func aColdLinkOpensTheConversationTheHubHas(assistants: [String]) async throws {
        for c in try Self.fixture().links {
            let hub = try Self.hub(c), app = try makeApp(hub)
            if !assistants.isEmpty {
                app.managerRosters[app.hub?.group ?? ""] = ManagerRoster(managers: assistants.map { HubManager(id: $0, name: $0, online: true) }, defaultID: "m-1")
            }
            #expect(app.allSessions.isEmpty, "\(c.name)")
            #expect(app.openOwnLink(c.input.url) == .opened, "\(c.name)")
            await app.archivedLinkLookup?.value
            #expect(app.toast?.message == Self.told(c.expected.told), "\(c.name)")
            #expect(app.messageJump?.item == c.expected.item, "\(c.name)")
            #expect(hub.requests.filter { $0.path.hasSuffix("/items") }.count <= 1, "\(c.name): one computer is asked")
            guard let machine = c.expected.machineID, let session = c.expected.sessionID else {
                #expect(app.assistantCurrent == nil && app.openChat == nil, "\(c.name)")
                continue
            }
            let key = SessionKey(group: app.hub?.group ?? "", machineID: machine, sessionID: session)
            #expect(app.assistantCurrent == key, "\(c.name)")
            #expect(app.selectedTab == .assistant, "\(c.name)")
            #expect(Self.notice(app.session(key)) == c.expected.notice, "\(c.name)")
        }
    }

    /// The same links as the hub writes them: what the app cannot open is left to the web page, as any other link is. Only
    /// a deleted conversation has none.
    @Test func aWebLinkTheAppCannotOpenGoesToItsPage() async throws {
        for c in try Self.fixture().links {
            let hub = try Self.hub(c), app = try makeApp(hub)
            var pages = 0
            let url = try Self.webLink(c, on: hub)
            #expect(app.openOwnLink(url, elsewhere: { pages += 1 }) == .opened, "\(c.name)")
            await app.archivedLinkLookup?.value
            #expect(pages == (c.expected.told == "not_opened" ? 1 : 0), "\(c.name)")
            #expect(app.toast?.message == (c.expected.told == "deleted" ? Self.told("deleted") : nil), "\(c.name)")
            #expect((app.assistantCurrent == nil) == (c.expected.sessionID == nil), "\(c.name)")
        }
    }

    /// A hub that did not answer says nothing about the conversation.
    @Test(arguments: [408, 503, 504]) func aFailedLookupSaysSo(status: Int) async throws {
        let link = try #require(try Self.fixture().links.first { $0.expected.notice == "conversation" }), hub = FakeHub()
        hub.on("GET", "/api/v1/assistant") { _ in throw APIError(status: status, message: "slow") }
        let app = try makeApp(hub)
        #expect(app.openOwnLink(link.input.url) == .opened)
        await app.archivedLinkLookup?.value
        #expect(app.assistantCurrent == nil && app.openChat == nil)
        #expect(app.toast?.message == Self.told("not_opened"))
        app.toast = nil
        var pages = 0
        let url = try Self.webLink(link, on: hub)
        #expect(app.openOwnLink(url, elsewhere: { pages += 1 }) == .opened)
        await app.archivedLinkLookup?.value
        #expect(pages == 1 && app.toast == nil)
    }

    /// The user went to another chat while the link was looked up, in the list or by its id: that chat stays. A row of the
    /// sidebar and its New Chat only set `assistantCurrent`; other pages go through `openAssistantConversation`.
    @Test(arguments: ["cold_link_to_an_archived_conversation", "cold_link_to_a_conversation_only_in_the_history"], ["row", "new chat", "page"])
    func aSlowLookupDoesNotTakeTheChatPickedMeanwhile(name: String, by: String) async throws {
        let link = try #require(try Self.fixture().links.first { $0.name == name })
        let (asked, ask) = AsyncStream.makeStream(of: Void.self), (gate, open) = AsyncStream.makeStream(of: Void.self)
        let hub = try Self.hub(link) { request in
            guard request.path.hasSuffix("/items") == (link.input.readByID != nil) else { return } // the last read of the two
            ask.yield()
            for await _ in gate { break }
        }
        let app = try makeApp(hub)
        let before = SessionKey(group: app.hub?.group ?? "", machineID: "mac-1", sessionID: "before")
        let other = SessionKey(group: app.hub?.group ?? "", machineID: "mac-1", sessionID: "other")
        app.assistantCurrent = before
        try #require(app.openOwnLink(link.input.url) == .opened)
        let lookup = app.archivedLinkLookup
        Task { await lookup?.value; ask.finish() } // a lookup that ends without that read ends the wait too
        for await _ in asked { break }
        switch by {
        case "row": app.assistantCurrent = other
        case "new chat": app.assistantCurrent = nil
        default: app.openAssistantConversation(other)
        }
        open.yield()
        open.finish()
        await lookup?.value
        #expect(app.assistantCurrent == (by == "new chat" ? nil : other))
        #expect(app.messageJump == nil)
        #expect(app.toast == nil)
    }

    /// In a chat, a link to one of its own messages only moves the page. It is still what the user asked for last: the link
    /// tapped before it opens nothing, goes to no web page and says nothing.
    @Test(arguments: ["cold_link_to_an_archived_conversation", "cold_link_to_a_conversation_only_in_the_history",
                      "cold_link_to_a_chat_the_hub_does_not_have", "cold_link_to_a_deleted_conversation_still_listed"])
    func aLinkToTheChatOnScreenDropsTheOneBefore(name: String) async throws {
        let link = try #require(try Self.fixture().links.first { $0.name == name })
        let (asked, ask) = AsyncStream.makeStream(of: Void.self), (gate, open) = AsyncStream.makeStream(of: Void.self)
        let hub = try Self.hub(link) { request in
            guard request.query["archived"] == "1" else { return }
            ask.yield()
            for await _ in gate { break }
        }
        let app = try makeApp(hub)
        let row = try JSON.decoder.decode(Session.self, from: Data(#"{"machine_id":"mac-1","session_id":"here","assistant":true}"#.utf8))
        app.applySessions([row.machineRef: [row]])
        app.assistantCurrent = row.key
        var pages = 0
        #expect(app.openChatLink(try Self.webLink(link, on: hub), shown: [row.key], elsewhere: { pages += 1 }) == .opened)
        let lookup = try #require(app.archivedLinkLookup)
        for await _ in asked { break }
        #expect(app.openChatLink(hub.url.appending(path: "persona/here").appending(queryItems: [URLQueryItem(name: "at", value: "m9")]),
                                 shown: [row.key], elsewhere: { pages += 1 }) == .here(item: "m9"))
        open.yield()
        open.finish()
        await lookup.value
        #expect(app.assistantCurrent == row.key)
        #expect(app.messageJump == nil && app.toast == nil && pages == 0)
    }

    /// The page moving to the main conversation as the hub's settings arrive is not the user going there.
    @Test func theMainConversationArrivingLeavesTheLink() async throws {
        let link = try #require(try Self.fixture().links.first { $0.expected.notice == "conversation" })
        let (asked, ask) = AsyncStream.makeStream(of: Void.self), (gate, open) = AsyncStream.makeStream(of: Void.self)
        let hub = try Self.hub(link, main: "main") { request in
            guard request.query["archived"] == "1" else { return }
            ask.yield()
            for await _ in gate { break }
        }
        let app = try makeApp(hub)
        try #require(app.openOwnLink(link.input.url) == .opened)
        let lookup = app.archivedLinkLookup
        Task { await lookup?.value; ask.finish() } // a lookup that ends without that read ends the wait too
        for await _ in asked { break }
        await app.refreshAssistant()
        app.selectAssistantMain(after: app.assistantNewChat)
        #expect(app.assistantCurrent?.sessionID == "main")
        open.yield()
        open.finish()
        await lookup?.value
        #expect(app.assistantCurrent?.sessionID == link.expected.sessionID)
        #expect(app.messageJump?.item == link.expected.item)
    }

    private func makeApp(_ hub: FakeHub) throws -> AppModel {
        let app = AppModel(stateFolder: FileManager.default.temporaryDirectory.appending(path: UUID().uuidString))
        let client = hub.client
        app.apiForTests = client
        app.linkHooksForTests = (transport: try #require(client.transport), socket: { SyncSocket() })
        app.connectOnly(ServerConfig(url: hub.url, token: "fixture"))
        return app
    }
}
