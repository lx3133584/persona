import Foundation
import Testing
@testable import Persona
import PersonaWire

/// The watch's inbox rows when the hub merges several managers' lists (`WatchInbox`): two rows with one id are two items,
/// and Done, a reply and Hand to Main Chat each reach the manager of the row they were pressed on. Made-up values.
@MainActor
struct WatchInboxTests {
    private func item(_ id: String, _ manager: String?, tier: String = "action") throws -> InboxItem {
        let stamp = manager.map { #","manager":"\#($0)""# } ?? ""
        return try JSON.decoder.decode(InboxItem.self, from: Data(#"""
        {"id":"\#(id)","source":"lark","kind":"dm","account":"a1","account_name":"","title":"\#(id)","sender":"Reviewer","preview":"ship it?",
         "count":1,"tier":"\#(tier)"\#(stamp)}
        """#.utf8))
    }

    @Test func eachActionReachesTheItemsOwnManager() async throws {
        let hub = FakeHub()
        hub.on("POST", "/api/v1/inbox/x/done", json: "{}")
        hub.on("POST", "/api/v1/inbox/x/reply", json: "{}")
        hub.on("POST", "/api/v1/inbox/x/handoff", json: #"{"item":{"id":"x"},"session":{"machine_id":"server","session_id":"main"}}"#)
        // One id under the default manager, under another, and from a hub that stamps none.
        let rows = [try item("x", "assistant"), try item("x", "m-2"), try item("x", nil)], ids = rows.map { _ in UUID() }
        for (row, id) in zip(rows, ids) {
            try await WatchInbox.done(row, hub.client)
            try await WatchInbox.reply(row, "Yes", hub.client)
            let chat = try await WatchInbox.handToMain(row, ask: "Handle it", id: id, hub.client)
            #expect(chat.sessionID == "main", "the button opens it afterwards")
        }
        for action in ["done", "reply", "handoff"] {
            #expect(hub.sent("POST", "/api/v1/inbox/x/" + action).map { $0.headers[APIClient.managerHeader] } == ["assistant", "m-2", nil], "\(action)")
        }
        let handed = try hub.sent("POST", "/api/v1/inbox/x/handoff").map { try #require(JSONSerialization.jsonObject(with: $0.body ?? Data()) as? [String: Any]) }
        #expect(handed.map { $0["client_id"] as? String } == ids.map { $0.uuidString.lowercased() })
        #expect(handed.allSatisfy { ($0["text"] as? String) == "Reviewer: ship it?\n\nHandle it" && ($0["preset"] as? String) == "handle" })
    }

    @Test func oneIdUnderTwoManagersIsTwoRows() throws {
        let mine = try item("x", "assistant"), other = try item("x", "m-2"), quiet = try item("y", "m-2", tier: "fyi")
        #expect(WatchInbox.without(mine, in: [mine, other]).map(\.key) == [other.key])
        let first = WatchInbox.listing([mine, quiet], after: [mine])
        #expect(first.open.map(\.key) == [mine.key] && !first.hasNew, "nothing the watch did not show")
        let second = WatchInbox.listing([mine, other], after: first.open)
        #expect(second.open.map(\.key) == [mine.key, other.key] && second.hasNew, "the other manager's is new, whatever its id")
    }
}
