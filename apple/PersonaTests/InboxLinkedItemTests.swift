import Foundation
import PersonaWire
import Testing
@testable import Persona

/// The item a link opens, listed or not (`InboxStore.linkedItem`): the cases it shares with the web in
/// spec/fixtures/inbox/linked_item.json, and the waiting that is the app's own.
@MainActor @Suite(.serialized) struct InboxLinkedItemTests {
    private struct Fixture: Decodable {
        struct Ref: Codable, Equatable {
            var id: String
            var manager: String?
        }
        struct Answer: Decodable {
            var item: Ref?
            var status: Int?
        }
        struct Case: Decodable {
            var name: String
            var link: Ref
            var list: [Ref]
            var history: [Ref]
            var hub: Answer?
            var opens: Ref?
            var says: String?
        }
        var operation: String
        var cases: [Case]
    }

    private static let repo = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()

    @Test func opensWhatTheWebOpens() async throws {
        let data = try Data(contentsOf: Self.repo.appending(path: "spec/fixtures/inbox/linked_item.json"))
        let fixture = try JSONDecoder().decode(Fixture.self, from: data)
        #expect(fixture.operation == "inbox_linked_item")
        for c in fixture.cases {
            let hub = FakeHub()
            let path = "/api/v1/inbox/" + c.link.id
            if let item = c.hub?.item {
                hub.on("GET", path, json: json(item, done: true))
            } else if let status = c.hub?.status {
                hub.on("GET", path) { _ in throw APIError(status: status, message: "No") }
            }
            let app = try makeApp(hub)
            let store = InboxStore(saved: .init(items: try c.list.map { try item($0) }, cursor: nil, hub: nil), cacheFolder: nil,
                                   history: try c.history.map { try item($0, done: true) })
            let found = await store.linkedItem(InboxOpenRequest(id: c.link.id, manager: c.link.manager), in: app)
            #expect(hub.sent("GET", path).count == (c.hub == nil ? 0 : 1), "\(c.name)")
            switch found {
            case .found(let item)?:
                #expect(Fixture.Ref(id: item.id, manager: item.manager) == c.opens, "\(c.name)")
                // Kept, so what is done to it on its page finds it, as on the web.
                #expect((store.items + store.history).contains { $0.key == item.key }, "\(c.name)")
            case .gone?: #expect(c.opens == nil && c.says == "gone", "\(c.name)")
            case .unread?: #expect(c.opens == nil && c.says == "unread", "\(c.name)")
            case nil: Issue.record("\(c.name): no answer")
            }
        }
    }

    /// Just launched, the hub is not reached at once: asked again, not given up at the first failure.
    @Test func aPassingFailureIsTriedAgain() async throws {
        let hub = FakeHub()
        var asked = 0
        let answer = json(.init(id: "m1"), done: true)
        hub.on("GET", "/api/v1/inbox/m1") { _ in
            asked += 1
            if asked == 1 { throw URLError(.notConnectedToInternet) }
            return Data(answer.utf8)
        }
        let store = InboxStore(saved: .init(items: [], cursor: nil, hub: nil), cacheFolder: nil)
        let found = await store.linkedItem(InboxOpenRequest(id: "m1"), in: try makeApp(hub))
        #expect(asked == 2)
        #expect(found == .found(try item(.init(id: "m1"), done: true)))
    }

    @Test func offlineItSaysSoInTheEnd() async throws {
        let hub = FakeHub()
        hub.on("GET", "/api/v1/inbox/m1") { _ in throw URLError(.notConnectedToInternet) }
        let store = InboxStore(saved: .init(items: [], cursor: nil, hub: nil), cacheFolder: nil)
        let found = await store.linkedItem(InboxOpenRequest(id: "m1"), in: try makeApp(hub), for: 0.6)
        #expect(found == .unread)
        #expect(store.history.isEmpty)
    }

    /// The link is taken once: its item handed over, or the user told there is none, and nothing left to open again.
    @Test func aLinkIsOpenedOnceOrTheUserIsTold() async throws {
        let hub = FakeHub()
        hub.on("GET", "/api/v1/inbox/m2") { _ in throw APIError(status: 404, message: "No") }
        let store = InboxStore(saved: .init(items: [try item(.init(id: "m1"))], cursor: nil, hub: nil), cacheFolder: nil)
        let app = try makeApp(hub)
        var opened: [String] = []
        await store.openLinkedItem(in: app) { opened.append($0.id) }
        #expect(opened.isEmpty, "no link, nothing to open")

        app.inboxToOpen = InboxOpenRequest(id: "m1")
        await store.openLinkedItem(in: app) { opened.append($0.id) }
        #expect(opened == ["m1"] && app.inboxToOpen == nil && app.toast == nil)

        app.inboxToOpen = InboxOpenRequest(id: "m2")
        await store.openLinkedItem(in: app) { opened.append($0.id) }
        #expect(opened == ["m1"] && app.inboxToOpen == nil && app.toast != nil)
    }

    /// A second link while the hub is asked about the first: the first neither opens nor takes the second's place.
    @Test func aLaterLinkWins() async throws {
        let hub = FakeHub()
        let store = InboxStore(saved: .init(items: [try item(.init(id: "m2"))], cursor: nil, hub: nil), cacheFolder: nil)
        let app = try makeApp(hub)
        let later = InboxOpenRequest(id: "m2")
        let answer = json(.init(id: "m1"), done: true)
        hub.on("GET", "/api/v1/inbox/m1") { _ in
            app.inboxToOpen = later
            return Data(answer.utf8)
        }
        var opened: [String] = []
        app.inboxToOpen = InboxOpenRequest(id: "m1")
        await store.openLinkedItem(in: app) { opened.append($0.id) }
        #expect(opened.isEmpty && app.inboxToOpen == later)
        await store.openLinkedItem(in: app) { opened.append($0.id) }
        #expect(opened == ["m2"] && app.inboxToOpen == nil)
    }

    private func json(_ ref: Fixture.Ref, done: Bool = false) -> String {
        let manager = ref.manager.map { #","manager":"\#($0)""# } ?? ""
        let doneAt = done ? #","done_at":"2026-11-01T10:00:00Z""# : ""
        return #"{"id":"\#(ref.id)","source":"lark","kind":"dm","account":"feishu","account_name":"Lark","title":"T","preview":"P","count":1,"#
            + #""updated_at":"2026-11-01T09:00:00Z","tier":"action"\#(manager)\#(doneAt)}"#
    }

    private func item(_ ref: Fixture.Ref, done: Bool = false) throws -> InboxItem {
        try JSON.decoder.decode(InboxItem.self, from: Data(json(ref, done: done).utf8))
    }

    private func makeApp(_ hub: FakeHub) throws -> AppModel {
        let registry = HubRegistry(hubs: [PairedHub(config: ServerConfig(url: hub.url, token: "sample"), group: "", deviceID: "sample")])
        let folder = FileManager.default.temporaryDirectory.appending(path: "linked-item-" + UUID().uuidString)
        let app = AppModel(stateFolder: folder, readHubRegistry: { .registry(registry) })
        app.linkHooksForTests = (transport: try #require(hub.client.transport), socket: { SyncSocket() })
        for link in app.links { link.transportForTests = hub.client.transport }
        return app
    }
}
