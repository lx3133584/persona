import Foundation
import Testing
@testable import Persona

/// When what a tray lists in Needs You and this device has not got is read again, and what a read says of it (`TrayContents`).
/// The web's tray-contents.test.ts says the same of lib/tray-contents.ts.
@MainActor
struct TrayContentsTests {
    @MainActor private final class Hub {
        private(set) var asked: [TrayContents.Lane] = []
        var now = Date(timeIntervalSince1970: 0)
        var answer: @MainActor () async throws -> Bool = { true }
        /// The connection its hub has, and what the tray was asked for again without.
        var link: Int? = 1
        private(set) var retold: [Set<String>] = []
        private(set) lazy var contents = TrayContents(
            now: { [unowned self] in now }, link: { [unowned self] _ in link }, retell: { [unowned self] in retold.append($1) }
        ) { [unowned self] lane, _ in
            asked.append(lane)
            return try await answer()
        }

        var failed: Set<String> { contents.shown("c").failed }
        var over: Set<String> { contents.shown("c").over }
        var deleted: Bool { contents.shown("c").deleted }

        /// When to look again, in seconds from now.
        func read(_ keys: [String], tray: String = "e:1", force: Bool = false) async -> TimeInterval? {
            await contents.read("c", keys: keys, tray: tray, force: force)?.timeIntervalSince(now)
        }
    }

    @Test func aReadThatFailedIsMadeAgainAfterAWait() async {
        let hub = Hub()
        hub.answer = { throw URLError(.notConnectedToInternet) }
        #expect(await hub.read(["card:a"]) == 15)
        #expect(hub.failed == ["card:a"] && hub.over.isEmpty)
        hub.now += 5
        #expect(await hub.read(["card:a"]) == 10, "not due yet")
        #expect(hub.asked.count == 1)
        for wait in [30.0, 60, 60] {
            hub.now += 60
            #expect(await hub.read(["card:a"]) == wait)
        }
        #expect(hub.asked.count == 4)
        // Retry reads at once; a hub that has no address yet, or an answer that was not used, is the same as offline
        hub.answer = { false }
        #expect(await hub.read(["card:a"], force: true) == 60)
        #expect(hub.asked.count == 5 && hub.failed == ["card:a"] && hub.over.isEmpty)
    }

    @Test(arguments: [401, 403, 404, 410])
    func whatTheHubRefusedIsNotReadAgainByItself(_ status: Int) async {
        let hub = Hub()
        hub.answer = { throw APIError(status: status, message: "no") }
        #expect(await hub.read(["message:a"]) == nil)
        hub.now += 3600
        #expect(await hub.read(["message:a"], tray: "e:2") == nil)
        #expect(hub.asked == [.feed] && hub.failed == ["message:a"] && hub.over.isEmpty, "its row keeps its place and offers Retry")
        hub.answer = { true }
        #expect(await hub.read(["message:a"], force: true) == nil)
        #expect(hub.asked == [.feed, .feed])
    }

    /// Only the hub's own word that the conversation is deleted takes its rows away: another 410 is a refusal.
    @Test(arguments: [("conversation_deleted", true), ("gone", false)])
    func whatADeletedConversationAskedIsOver(_ code: String, isOver: Bool) async {
        let hub = Hub()
        hub.answer = { throw APIError(status: 410, message: "no", fields: ["code": code]) }
        #expect(await hub.read(["message:a", "plan:p"]) == nil)
        #expect(hub.over == (isOver ? ["message:a", "plan:p"] : []) && hub.deleted == isOver)
        hub.now += 3600
        #expect(await hub.read(["message:a", "plan:p"], tray: "e:2") == nil)
        #expect(hub.asked == [.feed] && hub.over.isEmpty == !isOver)
    }

    /// Until a connection said what this device can draw, the hub leaves some cards out: its list is not the last word.
    @Test func aConnectionHasTheSameTraysRowsReadOnceMore() async {
        let hub = Hub()
        hub.link = nil
        #expect(await hub.read(["card:form"]) == 15)
        hub.now += 15
        #expect(await hub.read(["card:form"]) == nil, "once more without a connection")
        #expect(hub.asked.count == 2 && hub.retold.isEmpty)
        hub.link = 1
        #expect(await hub.read(["card:form"]) == nil, "at once, and then no more")
        #expect(hub.asked.count == 3 && hub.retold == [["card:form"]], "the tray is asked for again")
        hub.now += 3600
        #expect(await hub.read(["card:form"]) == nil)
        #expect(hub.asked.count == 3)
        // a connection that went while the list was read: the next one has it read too
        hub.answer = { [unowned hub] in hub.link = 3; return true }
        hub.link = 2
        _ = await hub.read(["card:form"])
        _ = await hub.read(["card:form"])
        #expect(hub.asked.count == 5)
        // plans and message cards are the same for every connection
        hub.link = nil
        hub.answer = { true }
        #expect(await hub.read(["plan:p"]) == nil)
        hub.link = 4
        #expect(await hub.read(["plan:p"]) == nil)
        #expect(hub.asked.suffix(2) == [.cards, .feed])
    }

    @Test func whatTheWholeListDoesNotHaveIsReadOnceForATray() async {
        let hub = Hub()
        #expect(await hub.read(["card:gone", "agent:mac/w"]) == nil)
        #expect(hub.over == ["card:gone", "agent:mac/w"])
        hub.now += 3600
        #expect(await hub.read(["card:gone", "agent:mac/w"]) == nil)
        #expect(hub.asked == [.cards], "the same tray has it read once")
        // a later tray still lists it: read once more, and no sooner than the wait
        #expect(await hub.read(["card:gone", "agent:mac/w"], tray: "e:2") == nil)
        #expect(await hub.read(["card:gone", "agent:mac/w"], tray: "e:3") == 30)
        #expect(hub.asked.count == 2)
        // it came, or its row went
        #expect(await hub.read([], tray: "e:3") == nil)
        #expect(hub.over.isEmpty && hub.failed.isEmpty)
        // and is read at once if it goes missing again
        _ = await hub.read(["card:gone"], tray: "e:3")
        #expect(hub.asked.count == 3)
    }

    @Test func anotherRowIsReadAtOnceAndEachLaneOnItsOwn() async {
        let hub = Hub()
        hub.answer = { throw URLError(.timedOut) }
        _ = await hub.read(["card:a"])
        _ = await hub.read(["card:a", "card:b"])
        #expect(hub.asked == [.cards, .cards])
        _ = await hub.read(["card:a", "card:b", "plan:p"])
        #expect(hub.asked == [.cards, .cards, .feed])
        #expect(hub.failed == ["card:a", "card:b", "plan:p"])
    }

    @Test func anAnswerFromBeforeAnotherLoginTellsNothing() async {
        let hub = Hub(), sent = AsyncStream<Void>.makeStream(), go = AsyncStream<Void>.makeStream()
        hub.answer = {
            sent.continuation.finish()
            for await _ in go.stream {}
            return true
        }
        let read = Task { await hub.read(["card:a"]) }
        for await _ in sent.stream {}
        #expect(hub.failed.isEmpty, "while it is out there is nothing to retry")
        hub.contents.forget()
        go.continuation.finish()
        #expect(await read.value == nil)
        #expect(hub.over.isEmpty && hub.failed.isEmpty)
    }
}
