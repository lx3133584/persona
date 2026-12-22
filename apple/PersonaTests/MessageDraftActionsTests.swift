import Foundation
import Testing
@testable import Persona
import PersonaWire

@MainActor
struct MessageDraftActionsTests {
    private func card(_ id: String = "feed_1", dismissed: Bool = false, filed: Bool = false) -> FeedItem {
        var body: [String: JSONValue] = ["todo_id": .string("todo_1"), "draft": .string("Original draft")]
        if filed { body["filed_at"] = .string("2026-11-01T08:00:00Z") }
        if dismissed {
            body["dismissed_at"] = .string("2026-11-01T08:00:00Z")
            body["dismissal_id"] = .string("receipt_1")
        }
        return FeedItem(id: id, conversation: "c1", at: Date(timeIntervalSince1970: 100), kind: .message,
                        ref: "lark:item_1", body: .object(body))
    }

    private func response(_ item: FeedItem, receipt: Bool = false) throws -> Data {
        var object: [String: Any] = ["item": try JSONSerialization.jsonObject(with: JSON.encoder.encode(item))]
        if receipt { object["dismissal_id"] = "receipt_1" }
        return try JSONSerialization.data(withJSONObject: object)
    }

    /// Later goes by the card's own id, which Needs You and the chat's feed both ask (#6002): its Inbox item differs.
    @Test func laterPutsOffTheCardByItsOwnID() {
        let store = TasksStore(toast: { _ in })
        let draft = card()
        #expect(!store.isLater(draft))
        store.later(draft.id)
        #expect(store.isLater(draft))
        #expect(!store.isLater(card("feed_2")), "another card on the same Inbox item stays")
        store.unlater(draft.id)
        #expect(!store.isLater(draft))
    }

    /// The hub's push alone puts away a card whose message was dealt with elsewhere, here one this phone's Inbox list
    /// does not have (merged into another), and brings it back with the message.
    @Test func aPushPutsAwayACardWhoseMessageWasHandledAndBringsItBack() {
        let store = TasksStore(toast: { _ in })
        let shown = card()
        store.received(shown)
        #expect(store.messageState(shown, itemID: "lark:item_1") == .open)
        store.received(card(filed: true))
        #expect(store.messageState(shown, itemID: "lark:item_1") == .filed)
        store.received(shown)
        #expect(store.messageState(shown, itemID: "lark:item_1") == .open)
    }

    @Test func aReconnectPutsAwayACardWhoseMessageWasHandledMeanwhile() async throws {
        let hub = FakeHub()
        let store = TasksStore(toast: { _ in })
        let shown = card()
        try loads(hub, shown)
        await store.load("c1", refreshTodos: false, api: hub.client)?.value
        #expect(store.messageState(shown, itemID: "lark:item_1") == .open)
        try loads(hub, card(filed: true))
        for refresh in store.reconnected(api: hub.client) { await refresh.value }
        #expect(store.messageState(shown, itemID: "lark:item_1") == .filed)
    }

    @Test func dismissUsesOriginalDraftAndReceiptUndoClearsTheWholeBody() async throws {
        let hub = FakeHub()
        var toasts: [Toast] = []
        let store = TasksStore(toast: { toasts.append($0) })
        let original = card()
        store.received(original)
        hub.on("POST", "/api/v1/assistant/feed/feed_1/dismiss") { _ in try response(card(dismissed: true), receipt: true) }
        hub.on("POST", "/api/v1/assistant/feed/feed_1/undo-dismiss") { _ in try response(original) }
        #expect(await store.dismissMessage(original, api: hub.client.manager("owner")))
        #expect(store.messageCard(original).dismissedAt != nil)
        #expect(TasksStore.messageState(store.messageCard(original), inbox: nil, sentHere: false, refused: false) == .dismissed)
        let request = try #require(hub.sent("POST", "/api/v1/assistant/feed/feed_1/dismiss").first)
        #expect(request.headers[APIClient.managerHeader] == "owner")
        let body = try JSONSerialization.jsonObject(with: #require(request.body)) as? [String: String]
        #expect(body == ["draft": "Original draft"])
        #expect(toasts.last?.action != nil)
        #expect(toasts.last?.duration == Theme.Motion.draftUndo)
        #expect(await store.undoDismissMessage(original, receipt: "receipt_1", api: hub.client.manager("owner")))
        #expect(store.messageCard(original).dismissedAt == nil)
        #expect(store.messageCard(original).dismissalID == nil)
        let undo = try #require(hub.sent("POST", "/api/v1/assistant/feed/feed_1/undo-dismiss").first)
        #expect(undo.headers[APIClient.managerHeader] == "owner")
        #expect(try JSONSerialization.jsonObject(with: #require(undo.body)) as? [String: String] == ["dismissal_id": "receipt_1"])
        #expect(hub.sent("POST", "/api/v1/inbox/lark:item_1/reply").isEmpty)
        #expect(hub.sent("POST", "/api/v1/inbox/lark:item_1/done").isEmpty)
        #expect(hub.requests.count == 2)
    }

    @Test func theLoadedCardOwnerIsPinnedForDismissAndTheToastUndo() async throws {
        let hub = FakeHub()
        let original = card()
        var toasts: [Toast] = []
        let store = TasksStore(toast: { toasts.append($0) })
        let snapshot = String(decoding: try JSON.encoder.encode(APIClient.FeedResponseFixture(items: [original])), as: UTF8.self)
        hub.on("GET", "/api/v1/assistant/conversations/c1/feed", json: snapshot)
        hub.on("GET", "/api/v1/assistant/conversations/c2/feed", json: #"{"items":[]}"#)
        hub.on("POST", "/api/v1/assistant/feed/feed_1/dismiss") { _ in try response(card(dismissed: true), receipt: true) }
        hub.on("POST", "/api/v1/assistant/feed/feed_1/undo-dismiss") { _ in try response(original) }
        await store.load("c1", refreshTodos: false, api: hub.client.manager("owner"))?.value
        #expect(await store.dismissMessage(original))
        await store.load("c2", refreshTodos: false, api: hub.client.manager("other"))?.value
        let action = try #require(toasts.last?.action)
        action.run()
        for _ in 0..<1000 where hub.sent("POST", "/api/v1/assistant/feed/feed_1/undo-dismiss").isEmpty { await Task.yield() }
        #expect(hub.sent("POST", "/api/v1/assistant/feed/feed_1/dismiss").first?.headers[APIClient.managerHeader] == "owner")
        #expect(hub.sent("POST", "/api/v1/assistant/feed/feed_1/undo-dismiss").first?.headers[APIClient.managerHeader] == "owner")
    }

    @Test func dismissedCardStaysDismissedWithAnOpenInboxAndNewProgressStillWaits() {
        let dismissed = card(dismissed: true)
        let item = InboxItem(id: "lark:item_1", source: "lark", kind: "dm", account: "example", accountName: "Example",
                             title: "Example", preview: "", count: 1)
        #expect(TasksStore.messageState(dismissed, inbox: item, sentHere: false, refused: false) == .dismissed)
        #expect(TasksStore.messageState(card("feed_2"), inbox: item, sentHere: false, refused: false) == .open)
        let store = TasksStore(toast: { _ in })
        store.later(dismissed.id)
        #expect(store.isLater(dismissed))
        #expect(!store.isLater(card("feed_2")))
    }

    @Test func refreshedSnapshotRestoresPersistedDismissalAndUndo() async throws {
        let hub = FakeHub()
        let original = card()
        let filed = card(dismissed: true)
        hub.on("GET", "/api/v1/assistant/conversations/c1/feed", json: String(decoding: try JSON.encoder.encode(APIClient.FeedResponseFixture(items: [filed])), as: UTF8.self))
        let store = TasksStore(toast: { _ in })
        await store.load("c1", refreshTodos: false, api: hub.client)?.value
        #expect(store.messageCard(original).dismissedAt != nil)
        store.received(original)
        #expect(store.messageCard(original).body == original.body)
        #expect(store.feed("c1").count == 1)
    }

    @Test func failedDismissAndUndoLeaveThePreviousStateAndAllowRetry() async throws {
        let hub = FakeHub()
        var toasts: [Toast] = []
        let store = TasksStore(toast: { toasts.append($0) })
        let original = card()
        store.received(original)
        hub.on("POST", "/api/v1/assistant/feed/feed_1/dismiss") { _ in throw APIError(status: 503, message: "Unavailable") }
        #expect(!(await store.dismissMessage(original, api: hub.client)))
        #expect(store.messageCard(original).dismissedAt == nil)
        #expect(store.busyMessages.isEmpty)
        #expect(toasts.last?.style == .error)
        hub.on("POST", "/api/v1/assistant/feed/feed_1/dismiss") { _ in try response(card(dismissed: true), receipt: true) }
        #expect(await store.dismissMessage(original, api: hub.client))
        hub.on("POST", "/api/v1/assistant/feed/feed_1/undo-dismiss") { _ in throw APIError(status: 503, message: "Unavailable") }
        #expect(!(await store.undoDismissMessage(original, receipt: "receipt_1", api: hub.client)))
        #expect(store.messageCard(original).dismissedAt != nil)
        #expect(store.busyMessages.isEmpty)
        #expect(hub.sent("POST", "/api/v1/inbox/lark:item_1/reply").isEmpty)
    }

    private func loads(_ hub: FakeHub, _ item: FeedItem) throws {
        hub.on("GET", "/api/v1/assistant/conversations/c1/feed",
               json: String(decoding: try JSON.encoder.encode(APIClient.FeedResponseFixture(items: [item])), as: UTF8.self))
    }

    /// The card was settled elsewhere: Don't Handle puts it away at once, says so without an error, and reads the feed
    /// again. The hub still calling it waiting does not bring it back; saying it was sent shows that.
    @Test func aRefusedDismissPutsTheCardAwayAndReadsTheFeedAgain() async throws {
        let hub = FakeHub()
        var toasts: [Toast] = []
        let store = TasksStore(toast: { toasts.append($0) })
        let original = card()
        store.received(original)
        try loads(hub, original)
        hub.on("POST", "/api/v1/assistant/feed/feed_1/dismiss") { _ in
            throw APIError(status: 409, message: "Changed", fields: ["code": "task_draft_stale"])
        }
        #expect(!(await store.dismissMessage(original, api: hub.client)))
        #expect(store.messageState(original, itemID: original.ref!) == .filed)
        #expect(toasts.count == 1)
        #expect(toasts.last?.style == .info)
        #expect(store.busyMessages.isEmpty)
        for _ in 0..<1000 where hub.sent("GET", "/api/v1/assistant/conversations/c1/feed").isEmpty { await Task.yield() }
        await store.load("c1", refreshTodos: false, api: hub.client)?.value
        #expect(!hub.sent("GET", "/api/v1/assistant/conversations/c1/feed").isEmpty)
        #expect(store.messageState(original, itemID: original.ref!) == .filed)
        #expect(store.messageState(card("feed_2"), itemID: original.ref!) == .open, "a newer draft on the item waits")
        // Put away: nothing more is asked of the hub for it.
        #expect(!(await store.dismissMessage(original, api: hub.client)))
        #expect(hub.sent("POST", "/api/v1/assistant/feed/feed_1/dismiss").count == 1)

        guard case .object(var body)? = original.body else { return }
        body["sent_at"] = .string("2026-11-01T08:00:00Z")
        var sent = original
        sent.body = .object(body)
        store.received(sent)
        #expect(store.messageState(original, itemID: original.ref!) == .sent)
    }

    /// Send and Reject put away a card the hub says is gone; any other refusal leaves it with its buttons.
    @Test func sendAndRejectPutAwayOnlyAGoneCard() async throws {
        for (code, away) in [("task_draft_stale", true), ("task_draft_dismissed", true), ("inbox_item_done", true),
                             ("suggestion_busy", false)] {
            for sending in [true, false] {
                let hub = FakeHub()
                var toasts: [Toast] = []
                let store = TasksStore(toast: { toasts.append($0) })
                let original = card()
                store.received(original)
                try loads(hub, original)
                hub.on("POST", "/api/v1/inbox/lark:item_1/" + (sending ? "reply" : "suggestion")) { _ in
                    throw APIError(status: 409, message: "Refused", fields: ["code": code])
                }
                if sending {
                    await store.sendMessage(original, itemID: original.ref!, text: "On it", api: hub.client)
                } else {
                    #expect(!(await store.rejectMessage(original, reason: "Too vague", api: hub.client)))
                }
                #expect(store.messageState(original, itemID: original.ref!) == (away ? .filed : .open), "\(code) sending \(sending)")
                #expect(toasts.map(\.style) == [away ? .info : .error], "\(code) sending \(sending)")
                #expect(store.busyMessages.isEmpty)
            }
        }
    }

    /// The hub took the dismissal but its message can no longer be replied to, so there is no Undo to offer.
    @Test func aDismissalOfAClosedItemOffersNoUndo() async throws {
        let hub = FakeHub()
        var toasts: [Toast] = []
        let store = TasksStore(toast: { toasts.append($0) })
        let original = card()
        store.received(original)
        guard case .object(var body)? = card(dismissed: true).body else { return }
        body["filed_at"] = .string("2026-11-01T07:00:00Z")
        var closed = original
        closed.body = .object(body)
        hub.on("POST", "/api/v1/assistant/feed/feed_1/dismiss") { _ in try response(closed, receipt: true) }
        #expect(await store.dismissMessage(original, api: hub.client))
        #expect(store.messageState(original, itemID: original.ref!) == .dismissed)
        #expect(toasts.last?.style == .success)
        #expect(toasts.last?.action == nil)
    }

    /// Reject with a reason names the card and carries the owner's words to the item's suggestion; it dismisses nothing
    /// and replies to nobody, and the card says what was asked. The rewrite is another card.
    @Test func rejectSendsTheReasonAndPutsOnlyThisCardAway() async throws {
        let hub = FakeHub()
        var toasts: [Toast] = []
        let store = TasksStore(toast: { toasts.append($0) })
        let original = card()
        store.received(original)
        hub.on("POST", "/api/v1/inbox/lark:item_1/suggestion", json: "{}")
        #expect(!(await store.rejectMessage(original, reason: "  \n", api: hub.client)), "no reason, nothing sent")
        #expect(hub.requests.isEmpty)
        #expect(await store.rejectMessage(original, reason: " Say which release \n", api: hub.client.manager("owner")))
        let request = try #require(hub.sent("POST", "/api/v1/inbox/lark:item_1/suggestion").first)
        #expect(request.headers[APIClient.managerHeader] == "owner")
        let sent = try #require(request.body)
        let body = try #require(try JSONSerialization.jsonObject(with: sent) as? [String: Any])
        #expect(body["action"] as? String == "instruct")
        #expect(body["text"] as? String == "Say which release")
        #expect(body["card"] as? String == "feed_1")
        #expect(body["version"] as? Int == 0)
        #expect(hub.requests.count == 1)
        #expect(store.messageState(original, itemID: original.ref!) == .dismissed)
        #expect(store.messageCard(original).rejectReason == "Say which release")
        #expect(store.messageCard(original).dismissalID == nil)
        #expect(toasts.last?.style == .success)
        #expect(toasts.last?.action == nil)
        let rewrite = card("feed_2")
        store.received(rewrite)
        #expect(store.messageState(rewrite, itemID: rewrite.ref!) == .open)
        #expect(!(await store.rejectMessage(original, reason: "Again", api: hub.client)), "answered already")
        #expect(hub.requests.count == 1)
    }

    @Test func concurrentSendAndDismissOnlyAdmitOneOperation() async throws {
        let gate = DraftGate()
        var api = FakeHub().client
        api.transport = { try await gate.answer($0) }
        let store = TasksStore(toast: { _ in })
        let original = card()
        store.received(original)
        let first = Task { await store.dismissMessage(original, api: api) }
        for _ in 0..<1000 where gate.pending == nil { await Task.yield() }
        #expect(store.busyMessages.contains(original.id))
        await store.sendMessage(original, itemID: original.ref!, text: "Local edit", api: api)
        #expect(!(await store.dismissMessage(original, api: api)))
        gate.finish(try response(card(dismissed: true), receipt: true))
        #expect(await first.value)
        #expect(gate.requests.count == 1)
        #expect(store.busyMessages.isEmpty)
    }

    @Test func aReadStartedBeforeDismissCannotResurrectTheDraft() async throws {
        let hub = FakeHub()
        let gate = DraftGate()
        var readAPI = hub.client
        readAPI.transport = { try await gate.answer($0) }
        let store = TasksStore(toast: { _ in })
        let original = card()
        store.received(original)
        let loading = store.load("c1", refreshTodos: false, api: readAPI)
        for _ in 0..<1000 where gate.pending == nil { await Task.yield() }
        hub.on("POST", "/api/v1/assistant/feed/feed_1/dismiss") { _ in try response(card(dismissed: true), receipt: true) }
        #expect(await store.dismissMessage(original, api: hub.client))
        gate.finish(try JSON.encoder.encode(APIClient.FeedResponseFixture(items: [original])))
        await loading?.value
        #expect(store.messageCard(original).dismissedAt != nil)
    }

    @Test func anAuthoritativePushWinsOverAnOlderReadEvenWhenItsBodyIsUnchanged() async throws {
        let original = card()
        for noOp in [false, true] {
            let gate = DraftGate()
            var api = FakeHub().client
            api.transport = { try await gate.answer($0) }
            let store = TasksStore(toast: { _ in })
            store.received(original)
            let loading = store.load("c1", refreshTodos: false, api: api)
            for _ in 0..<1000 where gate.pending == nil { await Task.yield() }
            let authoritative = noOp ? original : card(dismissed: true)
            let stale = noOp ? card(dismissed: true) : original
            store.received(authoritative)
            gate.finish(try JSON.encoder.encode(APIClient.FeedResponseFixture(items: [stale])))
            await loading?.value
            #expect(store.messageCard(original).body == authoritative.body)
        }
    }

    @Test func leavingTheHubFencesLateReceiptsAndUndo() async throws {
        let gate = DraftGate()
        var api = FakeHub().client
        api.transport = { try await gate.answer($0) }
        var toasts: [Toast] = []
        let store = TasksStore(toast: { toasts.append($0) })
        let original = card()
        store.received(original)
        let first = Task { await store.dismissMessage(original, api: api) }
        for _ in 0..<1000 where gate.pending == nil { await Task.yield() }
        store.forget()
        gate.finish(try response(card(dismissed: true), receipt: true))
        #expect(!(await first.value))
        #expect(store.feed("c1").isEmpty)
        #expect(store.busyMessages.isEmpty)
        #expect(toasts.isEmpty)
    }
}

private extension APIClient {
    struct FeedResponseFixture: Encodable { var items: [FeedItem] }
}

@MainActor
private final class DraftGate {
    var requests: [LocalRequest] = []
    var pending: CheckedContinuation<Data, any Error>?
    func answer(_ request: LocalRequest) async throws -> Data {
        requests.append(request)
        return try await withCheckedThrowingContinuation { pending = $0 }
    }
    func finish(_ data: Data) { pending?.resume(returning: data); pending = nil }
}
