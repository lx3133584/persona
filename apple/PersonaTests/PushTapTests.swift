#if os(iOS)
import Foundation
import PersonaWire
import Testing
import UIKit
import UserNotifications
@testable import Persona

/// What a tap on a push opens (`PushTap`, `AppModel.openPush`). The order is the web's: both replay
/// spec/fixtures/push-open/cases.json.
@MainActor @Suite(.serialized) struct PushTapTests {
    private struct Fixture: Decodable {
        struct Case: Decodable {
            var name: String
            var push: [String: String]
            var opens: String
            var next: [String]?
        }
        var version: Int
        var cases: [Case]
    }

    private static let repo = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()

    private static func fixture() throws -> Fixture {
        try JSONDecoder().decode(Fixture.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/push-open/cases.json")))
    }

    private static func path(_ target: PushTap.Target) -> String {
        switch target {
        case .page(let path): path
        case .session(let ref): "/s/" + ref.machine + "/" + ref.session
        case .card(let id): "/requests/" + id
        case .todo(let id): "/todos/" + id
        }
    }

    @Test func opensWhatTheWebOpens() throws {
        let fixture = try Self.fixture()
        #expect(fixture.version == 1)
        for c in fixture.cases {
            let paths = PushTap(c.push).targets.map(Self.path)
            #expect(paths.first ?? "/" == c.opens, "\(c.name)")
            #expect(Array(paths.dropFirst()) == c.next ?? [], "\(c.name)")
        }
    }

    /// A button does what it says and a dismissal nothing, whatever the push is about: only a plain tap opens it.
    @Test func onlyAPlainTapOpens() throws {
        let buttons = [NotificationActions.allow, NotificationActions.deny, NotificationActions.approvePlan, NotificationActions.rejectPlan,
                       NotificationActions.takeRecommendation, NotificationActions.reply, UNNotificationDismissActionIdentifier]
        for c in try Self.fixture().cases {
            for action in buttons { #expect(PushTap.opened(c.push, action: action) == nil, "\(c.name): \(action)") }
            #expect((PushTap.opened(c.push, action: UNNotificationDefaultActionIdentifier) == nil) == (c.opens == "/"), "\(c.name)")
        }
    }

    /// A decision's push names its to-do in `todo`, from a hub before `todo_id` only there.
    @Test func aDecisionsToDo() {
        #expect(PushTap(["todo": ["id": "todo-1", "asked_at": "t"]]).targets == [.todo("todo-1")])
        #expect(PushTap(["todo": ["id": "todo-1"], "todo_id": "todo-1"]).targets == [.todo("todo-1")])
        #expect(PushTap(["machine_id": "m", "session_id": "s"]).latestAnswer)
        #expect(!PushTap(["machine_id": "m", "session_id": "s", "interaction_id": "ix"]).latestAnswer)
    }

    @Test func aCardOfNoConversationOpens() throws {
        let (app, _) = try makeApp()
        app.openPush(PushTap(["machine_id": "macbook", "session_id": "", "interaction_id": "ix-1"]))
        #expect(app.linkSheet == .card(id: "ix-1", group: ""))
        #expect(app.toast == nil)
    }

    @Test func aToDoOfNoConversationOpens() async throws {
        let (app, _) = try makeApp()
        app.openPush(PushTap(["todo_id": "todo-1"]))
        try await until { app.linkSheet != nil }
        #expect(app.linkSheet == .todo("todo-1"))
    }

    @Test func theNamedPageOpensBeforeTheConversation() throws {
        let (app, _) = try makeApp()
        app.openPush(PushTap(["link": "/machines/macbook"]))
        #expect(app.linkSheet == .machine(MachineRef(group: "", id: "macbook")))
        app.linkSheet = nil
        app.openPush(PushTap(["machine_id": "macbook", "session_id": "s-1", "link": "/machines/macbook"]))
        #expect(app.linkSheet == .machine(MachineRef(group: "", id: "macbook")))
        #expect(app.openChat == nil)
    }

    @Test func anInboxItemOpensFromItsLink() async throws {
        let (app, router) = try makeApp()
        app.openPush(PushTap(["link": "/inbox/m1"]))
        try await until { app.inboxToOpen != nil }
        #expect(app.inboxToOpen?.id == "m1")
        #expect(router.request?.page == .inbox)
    }

    /// A page only the web has, or a path that is no link: the conversation opens, as before a push could name its page.
    @Test func aLinkTheAppCannotOpenLeavesTheConversation() throws {
        for link in ["/review-center/rev-70", "/reviews/../settings", "//example.com/x"] {
            let (app, _) = try makeApp()
            app.openPush(PushTap(["machine_id": "macbook", "session_id": "s-1", "link": link]))
            #expect(app.openChat == SessionKey(machineID: "macbook", sessionID: "s-1"), "\(link)")
            #expect(app.toast == nil, "\(link)")
        }
    }

    @Test func aLinkTheAppCannotOpenAloneSaysSo() throws {
        let (app, _) = try makeApp()
        app.openPush(PushTap(["link": "/review-center/rev-70"]))
        #expect(app.linkSheet == nil)
        #expect(app.toast?.style == .error)
        // One about nothing at all only brings the app forward.
        app.toast = nil
        app.openPush(PushTap(["id": "a-1"]))
        #expect(app.toast == nil)
    }

    /// A conversation the hub cannot place turns out to be no page only after the hub was asked: the session opens then.
    @Test func aConversationTheHubDoesNotKnowLeavesTheSession() async throws {
        let (app, _) = try makeApp()
        app.openPush(PushTap(["machine_id": "macbook", "session_id": "s-1", "link": "/persona/c-404"]))
        #expect(app.openChat == nil)
        try await until { app.openChat != nil }
        #expect(app.openChat == SessionKey(machineID: "macbook", sessionID: "s-1"))
        #expect(app.toast == nil)
    }

    /// As a link does (`presentLinkSheet`): Settings closes first, and text not saved yet keeps its page.
    @Test func anOpenPageIsTreatedAsALinkTreatsIt() throws {
        let (app, _) = try makeApp()
        app.shellSettings = true
        app.openPush(PushTap(["interaction_id": "ix-1"]))
        #expect(!app.shellSettings)
        #expect(app.linkSheet == nil)
        app.consumePendingLinkSheet()
        #expect(app.linkSheet == .card(id: "ix-1", group: ""))

        app.linkSheet = .todo("todo-42")
        app.unsavedTodoNotes = ["todo-42"]
        app.openPush(PushTap(["interaction_id": "ix-1"]))
        #expect(app.linkSheet == .todo("todo-42"))
        #expect(app.toast != nil)
        app.linkSheet = nil // the user closes it
        app.consumePendingLinkSheet()
        #expect(app.linkSheet == .card(id: "ix-1", group: ""))
    }

    /// A tap never changes the hub on screen: another hub's card opens as it is, its to-do is not one this hub has.
    @Test func anotherHubsPush() throws {
        let (app, _) = try makeApp(others: [("hub-b", "b")])
        let shown = app.hub?.group
        app.openPush(PushTap(["interaction_id": "ix-1", "hub_id": "hub-b"]))
        #expect(app.linkSheet == .card(id: "ix-1", group: "b"))
        app.linkSheet = nil
        app.openPush(PushTap(["link": "/machines/nas", "hub_id": "hub-b"]))
        #expect(app.linkSheet == .machine(MachineRef(group: "b", id: "nas")))
        app.linkSheet = nil
        #expect(app.toast == nil)
        app.openPush(PushTap(["todo_id": "todo-1", "hub_id": "hub-b"]))
        #expect(app.linkSheet == nil)
        #expect(app.toast?.style == .error)
        app.toast = nil
        app.openPush(PushTap(["interaction_id": "ix-1", "hub_id": "hub-gone"]))
        #expect(app.linkSheet == nil)
        #expect(app.toast?.style == .error)
        #expect(app.hub?.group == shown)
    }

    /// Launched before the first unlock, the pairings cannot be read: the push opens once they can.
    @Test func aPushTappedBeforeThePairingsReadOpensAfter() throws {
        var readable = false
        let hub = FakeHub()
        let registry = HubRegistry(hubs: [PairedHub(config: ServerConfig(url: hub.url, token: "sample"), group: "", deviceID: "sample")])
        let app = AppModel(stateFolder: Self.folder(), readHubRegistry: { readable ? .registry(registry) : .unreadable })
        app.linkHooksForTests = (transport: try #require(hub.client.transport), socket: { SyncSocket() })
        app.openPush(PushTap(["interaction_id": "ix-1"]))
        #expect(app.linkSheet == nil)
        #expect(app.toast == nil)
        readable = true
        app.retryRegistry()
        #expect(app.linkSheet == .card(id: "ix-1", group: ""))
    }

    /// The card's page counts as holding text while an editable field in it does.
    @Test func typedTextIsFoundInAnyField() {
        let root = UIView(), inner = UIView(), field = UITextField(), text = UITextView(), shown = UITextView()
        shown.isEditable = false
        shown.text = "What it asks"
        root.addSubview(inner)
        for view in [field, text, shown] { inner.addSubview(view) }
        #expect(!AppModel.hasTypedText(root))
        field.text = "a"
        #expect(AppModel.hasTypedText(root))
        field.text = ""
        text.text = "an answer"
        #expect(AppModel.hasTypedText(root))
    }

    // MARK: -

    private static func folder() -> URL { FileManager.default.temporaryDirectory.appending(path: "push-tap-" + UUID().uuidString) }

    private func makeApp(others: [(id: String, group: String)] = []) throws -> (AppModel, PadRouter) {
        let hub = FakeHub()
        hub.on("GET", "/api/v1/navigation", json: #"{"pages":{"hidden":[]}}"#)
        var hubs = [PairedHub(config: ServerConfig(url: hub.url, token: "sample"), group: "", deviceID: "sample")]
        for other in others {
            var paired = PairedHub(config: ServerConfig(url: URL(string: "https://\(other.id).invalid")!, token: "sample"), group: other.group, deviceID: other.id)
            paired.hubID = other.id
            hubs.append(paired)
        }
        let registry = HubRegistry(hubs: hubs)
        let app = AppModel(stateFolder: Self.folder(), readHubRegistry: { .registry(registry) })
        app.linkHooksForTests = (transport: try #require(hub.client.transport), socket: { SyncSocket() })
        for link in app.links { link.transportForTests = hub.client.transport }
        let router = PadRouter(unified: true)
        router.attach(to: app)
        return (app, router)
    }

    private func until(_ done: () -> Bool) async throws {
        for _ in 0..<200 where !done() { try await Task.sleep(for: .milliseconds(20)) }
        #expect(done())
    }
}
#endif
