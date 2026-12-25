import Foundation
import Synchronization
import Testing
@testable import Persona
import PersonaWire

/// Was the message delivered? The same cases as the hub and the web app: spec/fixtures/send-delivery (README there).
@MainActor
@Suite(.serialized)
struct SendDeliveryTests {
    struct Cases: Decodable {
        struct Client: Decodable { var name: String; var receipt: SendDelivery.Receipt; var shows: String; var stays: Bool? }
        struct Timeline: Decodable { var name: String; var answer: String; var receipts: [String]; var shows: String }
        var recheck_seconds: [TimeInterval]
        var recheck_for_seconds: TimeInterval
        var quiet_after_seconds: TimeInterval
        var clients: [Client]
        var timelines: [Timeline]
    }

    private static let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
    private func cases() throws -> Cases {
        try JSONDecoder().decode(Cases.self, from: Data(contentsOf: Self.repo.appending(path: "spec/fixtures/send-delivery/delivery.json")))
    }

    private let folder = FileManager.default.temporaryDirectory.appending(path: "send-delivery-\(UUID().uuidString)")
    private let key = SessionKey(machineID: "m", sessionID: "send-delivery-\(UUID().uuidString)")
    private var messagesPath: String { "/api/v1/sessions/m/\(key.sessionID)/messages" }

    private func opened(_ hub: FakeHub, _ clock: StepClock) throws -> AppModel {
        let model = AppModel(stateFolder: folder)
        model.forgetRestoredForTests()
        model.apiForTests = hub.client
        model.linksUpForTests = true
        model.clock = clock
        let row = #"{"machine_id":"m","session_id":"\#(key.sessionID)","title":"t","cwd":"/tmp/p","status":"idle","state":"idle"}"#
        model.applySessions([MachineRef(group: "", id: "m"): [try JSON.decoder.decode(Session.self, from: Data(row.utf8))]])
        return model
    }

    private func item(_ seq: Int, role: String = "assistant") -> Item {
        Item(id: "\(seq)#0", seq: seq, ts: .now, role: role, kind: .text, text: "example",
             toolUseID: nil, toolName: nil, toolInput: nil, isError: nil, image: nil)
    }

    /// Sends one message through the outbox, as the app does.
    private func sent(_ text: String, _ model: AppModel) async throws -> UUID {
        var message = PendingMessage(text: text, images: [])
        message.state = .waiting
        model.chat(key).pending = [message]
        model.flushOutbox()
        for _ in 0..<300 where !model.flushingOutbox.isEmpty { try await Task.sleep(for: .milliseconds(10)) }
        try #require(model.flushingOutbox.isEmpty, "the pass did not end within 3 s")
        return message.id
    }

    /// `GET /ops/{id}` as this hub answers it (`delivered`), or as an older one (the operation's state alone).
    private func receipt(_ delivered: String, older: Bool = false) -> String {
        let state = ["yes": "done", "queued": "done", "later": "done", "none": "failed", "pending": "pending"][delivered] ?? "unknown"
        return older ? #"{"kind":"message","state":"\#(state)"}"# : #"{"kind":"message","state":"\#(state)","delivered":"\#(delivered)"}"#
    }

    private func opPath(_ id: UUID) -> String { "/api/v1/ops/\(id.uuidString.lowercased())" }

    @Test func asksAgainOnTheSharedScheduleAndStops() throws {
        let cases = try cases()
        #expect(SendDelivery.recheckSeconds == cases.recheck_seconds)
        #expect(SendDelivery.recheckFor == cases.recheck_for_seconds)
        #expect(ChatSendFeedback.acceptanceWindow == cases.quiet_after_seconds)
        #expect(SendDelivery.gap(99, elapsed: 0) == cases.recheck_seconds.last)
        #expect(SendDelivery.gap(0, elapsed: cases.recheck_for_seconds) == nil)
    }

    @Test func aReceiptShowsAsOnTheWeb() throws {
        for c in try cases().clients {
            #expect(c.receipt.shows.rawValue == c.shows, "\(c.name)")
            #expect(c.receipt.stays == (c.stays == true), "\(c.name)")
        }
    }

    @Test(.timeLimit(.minutes(2))) func everySharedTimelineEndsAsOnTheWeb() async throws {
        let cases = try cases()
        for timeline in cases.timelines {
            for older in timeline.receipts.isEmpty ? [false] : [false, true] {
                let hub = FakeHub(), clock = StepClock()
                let model = try opened(hub, clock)
                if timeline.answer == "delivered" {
                    hub.on("POST", messagesPath, json: #"{"ok":true}"#)
                } else {
                    hub.on("POST", messagesPath) { _ in throw APIError(status: 502, message: "?", fields: ["code": "node_unreachable", "delivered": "unknown"]) }
                }
                let id = try await sent("Hello", model)
                var asked = 0
                hub.on("GET", opPath(id)) { [receipt] _ in
                    asked += 1
                    return Data(receipt(timeline.receipts[min(asked, timeline.receipts.count) - 1], older).utf8)
                }
                let name = Comment(rawValue: timeline.name + (older ? ", an older hub" : ""))
                await clock.advance(by: timeline.answer == "delivered" ? 3 * cases.quiet_after_seconds : cases.recheck_for_seconds + 120)

                let message = try #require(model.chat(key).pending.first { $0.id == id }, name)
                switch timeline.shows {
                case "sent":
                    #expect(message.state == .sent, name)
                    #expect(message.mayHaveArrived == nil && message.failure == nil, name)
                    #expect(asked == timeline.receipts.count, name)
                case "failed":
                    #expect(message.state == .failed && message.mayHaveArrived == nil && message.refused == true, name)
                default:
                    #expect(message.state == .failed && message.mayHaveArrived == true, name)
                    #expect(message.failure == AppModel.uncertainDelivery, name)
                    let before = asked
                    await clock.advance(by: 3600)
                    #expect(asked == before, name) // it stops asking, and the notice stays
                }
                #expect(hub.sent("POST", messagesPath).count == 1, name) // no step sends the message again
            }
        }
    }

    /// Resend keeps the message's id. While nobody knows what became of it nothing goes again; once the hub says that
    /// nothing went in, the same id does.
    @Test(.timeLimit(.minutes(1))) func aResendKeepsItsIDAndWaitsForProof() async throws {
        let hub = FakeHub(), clock = StepClock()
        let model = try opened(hub, clock)
        var known = "unknown"
        var attempts = 0
        hub.on("POST", messagesPath) { _ in
            attempts += 1
            if attempts == 1 { throw APIError(status: 502, message: "?", fields: ["code": "node_unreachable", "delivered": "unknown"]) }
            return Data(#"{"ok":true}"#.utf8)
        }
        let id = try await sent("in doubt", model)
        hub.on("GET", opPath(id)) { _ in
            if known.isEmpty { throw APIError(status: 503, message: "?") }
            return Data(receipt(known).utf8)
        }
        known = "" // the receipt cannot be read: that says nothing
        model.retry(key, try #require(model.chat(key).pending.first))
        try await Task.sleep(for: .milliseconds(200))
        #expect(attempts == 1 && model.chat(key).pending.first?.mayHaveArrived == true)
        known = "unknown"
        model.retry(key, try #require(model.chat(key).pending.first))
        try await Task.sleep(for: .milliseconds(200))
        #expect(attempts == 1 && model.chat(key).pending.first?.mayHaveArrived == true)
        known = "none"
        model.retry(key, try #require(model.chat(key).pending.first))
        for _ in 0..<300 where attempts < 2 {
            model.flushOutbox()
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(attempts == 2 && model.chat(key).pending.first?.id == id)
        #expect(Set(hub.sent("POST", messagesPath).compactMap { $0.headers[OpRetry.header]?.lowercased() }) == [id.uuidString.lowercased()])
    }

    /// The computer took a message behind the running turn and let go of it later: it no longer shows as sent.
    @Test(.timeLimit(.minutes(1))) func aMessageItsComputerLetGoOfIsNotSent() async throws {
        let hub = FakeHub(), clock = StepClock()
        let model = try opened(hub, clock)
        hub.on("POST", messagesPath, json: #"{"ok":true,"queued":true}"#)
        let id = try await sent("behind the turn", model)
        #expect(model.chat(key).pending.first?.state == .sent)
        hub.on("GET", opPath(id), json: receipt("none"))
        model.messageLetGo(SendReceipt(key: .init(group: key.group, kind: .message, id: id.uuidString),
                                       target: .session(machineID: "m", sessionID: key.sessionID), state: .failed))
        await clock.advance(by: 5)
        let message = try #require(model.chat(key).pending.first)
        #expect(message.id == id && message.state == .failed && message.refused == true && message.mayHaveArrived == nil)
        await clock.advance(by: 1200) // the bubble of a sent message goes after a while; this one is not sent any more
        #expect(model.chat(key).pending.first?.id == id)
    }

    /// The hub answers a repeat with `pending` while the first try still runs: its receipt is read, nothing goes again.
    @Test(.timeLimit(.minutes(1))) func aSendStillRunningIsReadNotRepeated() async throws {
        let hub = FakeHub(), clock = StepClock(), id = UUID()
        let model = try opened(hub, clock)
        let pending = APIError(status: 202, message: "", fields: ["code": OpReceipt.pendingCode])
        var answers = [receipt("pending"), receipt("pending"), receipt("yes")]
        hub.on("GET", opPath(id)) { _ in Data(answers.removeFirst().utf8) }
        async let reply = model.outcome(of: id, pending: pending, api: hub.client) { true }
        await clock.advance(by: 60)
        #expect(try await reply.kept == false)
        #expect(answers.isEmpty)

        // the manager kept it and delivered it since: the hub's word goes before the answer it recorded first
        let since = try #require(try cases().clients.first { $0.name == "kept_and_delivered_since" }).receipt
        let first = try #require(since.result?.body).base64EncodedString()
        hub.on("GET", opPath(id), json: #"{"state":"done","delivered":"yes","result":{"status":202,"body":"\#(first)"}}"#)
        async let landed = model.outcome(of: id, pending: pending, api: hub.client) { true }
        await clock.advance(by: 60)
        #expect(try await landed.kept == false)

        // body: {"code":"dialog_open","error":"A dialog is open","delivered":"none"}
        let body = Data(#"{"code":"dialog_open","error":"A dialog is open","delivered":"none"}"#.utf8).base64EncodedString()
        hub.on("GET", opPath(id), json: #"{"state":"failed","delivered":"none","result":{"status":409,"body":"\#(body)"}}"#)
        async let refused = model.outcome(of: id, pending: pending, api: hub.client) { true }
        await clock.advance(by: 60)
        do { _ = try await refused; Issue.record("a refusal passed as sent") } catch let e as APIError {
            #expect(e.code == "dialog_open" && e.status == 409)
        }

        // the link went meanwhile: the message waits for it, as before
        async let gone = model.outcome(of: id, pending: pending, api: hub.client) { false }
        await clock.advance(by: 60)
        do { _ = try await gone; Issue.record("a send nobody answered passed as sent") } catch { #expect(error.isGap) }
        #expect(hub.requests.allSatisfy { $0.method == "GET" })
    }

    /// A Codex App chat's turn can take hours, and what is sent to it meanwhile waits on its computer: the bubble stays,
    /// and says so once the hub hears that the message was given up, or that nobody knows where it is.
    @Test(.timeLimit(.minutes(1)), arguments: ["none", "unknown"]) func aMessageItsComputerHoldsStaysUntilTheHubKnows(end: String) async throws {
        let hub = FakeHub(), clock = StepClock()
        let model = try opened(hub, clock)
        hub.on("POST", messagesPath, json: #"{"ok":true,"queued":true}"#)
        _ = model.chat(key).apply([item(3)], span: ItemSpan())
        let id = try await sent("Behind the turn", model)
        hub.on("GET", opPath(id), json: #"{"kind":"message","state":"done","delivered":"queued","held":true}"#)
        _ = model.chat(key).apply([item(4)], span: ItemSpan(from: 3, to: 4)) // the turn goes on
        await clock.advance(by: 60 * 60)
        #expect(model.chat(key).pending.map(\.id) == [id])
        #expect(model.chat(key).pending.first?.state == .sent)
        hub.on("GET", opPath(id), json: receipt(end))
        await clock.advance(by: 61)
        let now = try #require(model.chat(key).pending.first)
        #expect(now.id == id && now.state == .failed && now.failure != nil)
        #expect(now.mayHaveArrived == (end == "unknown" ? true : nil))
        #expect(now.refused == (end == "none" ? true : nil)) // Resend goes with the same id
        #expect(hub.requests.count { $0.method == "POST" } == 1)
    }

    /// The same when a receipt says that it waits: its send was still on its way, or in doubt.
    @Test(.timeLimit(.minutes(1)), arguments: [
        APIError(status: 202, message: "?", fields: ["code": OpReceipt.pendingCode]),
        APIError(status: 502, message: "?", fields: ["code": "node_unreachable", "delivered": "unknown"]),
    ]) func aMessageFoundHeldStays(answer: APIError) async throws {
        let hub = FakeHub(), clock = StepClock()
        let model = try opened(hub, clock)
        hub.on("POST", messagesPath) { _ in throw answer }
        _ = model.chat(key).apply([item(3)], span: ItemSpan())
        var message = PendingMessage(text: "Behind the turn", images: [])
        message.state = .waiting
        hub.on("GET", opPath(message.id), json: #"{"kind":"message","state":"done","delivered":"queued","held":true}"#)
        model.chat(key).pending = [message]
        model.flushOutbox()
        for _ in 0..<50 where model.chat(key).pending.first?.state != .sent { await clock.advance(by: 2) }
        _ = model.chat(key).apply([item(4)], span: ItemSpan(from: 3, to: 4)) // the turn goes on
        for _ in 0..<60 { await clock.advance(by: 60) }
        #expect(model.chat(key).pending.map(\.state) == [.sent])
        hub.on("GET", opPath(message.id), json: receipt("yes"))
        for _ in 0..<50 where !model.chat(key).pending.isEmpty { await clock.advance(by: 10) }
        #expect(model.chat(key).pending.isEmpty)
        #expect(hub.requests.count { $0.method == "POST" } == 1)
    }

    /// For a week since its computer took it, however long it waited here before. Then its bubble goes, not as one that
    /// was not delivered, and the hub is asked no more.
    @Test(.timeLimit(.minutes(1)), arguments: [true, false]) func aHeldMessageGoesAfterAWeek(over: Bool) async throws {
        let hub = FakeHub(), clock = StepClock()
        let model = try opened(hub, clock)
        var message = PendingMessage(text: "Behind the turn", images: [])
        message.state = .sent
        message.createdAt = Date().addingTimeInterval(-AppModel.queuedWait - 60 * 60)
        message.queuedAt = Date().addingTimeInterval(over ? -AppModel.queuedWait - 1 : -60 * 60)
        model.chat(key).pending = [message]
        hub.on("GET", opPath(message.id), json: #"{"kind":"message","state":"done","delivered":"queued","held":true}"#)
        model.settleSend(key, message.id, .sent)
        for _ in 0..<5 { await clock.advance(by: 60) }
        #expect(model.chat(key).pending.map(\.state) == (over ? [] : [.sent]))
        #expect(hub.requests.isEmpty == over)
    }

    /// It went on to its Agent, or the hub is too old to say: it goes as any sent message.
    @Test(.timeLimit(.minutes(1))) func aQueuedMessageNoComputerHoldsGoes() async throws {
        let hub = FakeHub(), clock = StepClock()
        let model = try opened(hub, clock)
        hub.on("POST", messagesPath, json: #"{"ok":true,"queued":true}"#)
        _ = model.chat(key).apply([item(3)], span: ItemSpan())
        let id = try await sent("Behind the turn", model)
        hub.on("GET", opPath(id), json: receipt("queued"))
        _ = model.chat(key).apply([item(4)], span: ItemSpan(from: 3, to: 4))
        await clock.advance(by: 61)
        #expect(model.chat(key).pending.isEmpty)
        #expect(hub.requests.count { $0.path == opPath(id) } == 1)
    }

    /// The app was closed when the hub heard of it: it asks once the link is up.
    @Test(.timeLimit(.minutes(1))) func aMessageGivenUpWhileTheAppWasClosedIsNotShownAsSent() async throws {
        let hub = FakeHub(), clock = StepClock()
        let model = try opened(hub, clock)
        var message = PendingMessage(text: "Behind the turn", images: [])
        message.state = .sent
        message.queuedAt = Date().addingTimeInterval(-5 * 60 * 60)
        model.chat(key).pending = [message]
        hub.on("GET", opPath(message.id), json: receipt("none"))
        model.followDeliveries()
        await clock.advance(by: 1)
        #expect(model.chat(key).pending.map(\.state) == [.failed])
        #expect(hub.requests.allSatisfy { $0.method == "GET" })
    }

    /// A delivered message stays while its chat is silent (an agent still starting), and goes a minute after it was sent
    /// once the chat went on without its copy.
    @Test(.timeLimit(.minutes(1))) func aDeliveredMessageStaysWhileTheChatIsSilent() async throws {
        let hub = FakeHub(), clock = StepClock()
        let model = try opened(hub, clock)
        hub.on("POST", messagesPath, json: #"{"ok":true}"#)
        _ = model.chat(key).apply([item(3)], span: ItemSpan())
        let id = try await sent("Hello", model)
        await clock.advance(by: 300)
        #expect(model.chat(key).pending.map(\.id) == [id])
        _ = model.chat(key).apply([item(4)], span: ItemSpan(from: 3, to: 4))
        await clock.advance(by: 20)
        #expect(model.chat(key).pending.isEmpty)
    }

    /// Another transcript that took the chat's place numbers its lines from the start: a lower number is no silence.
    @Test(.timeLimit(.minutes(1))) func aDeliveredMessageGoesAfterAMinuteInAnotherTranscript() async throws {
        let hub = FakeHub(), clock = StepClock()
        let model = try opened(hub, clock)
        hub.on("POST", messagesPath, json: #"{"ok":true}"#)
        _ = model.chat(key).apply([item(12)], span: ItemSpan(history: "h1", to: 12), backlog: true, hasMore: false)
        let id = try await sent("Hello", model)
        await clock.advance(by: 120)
        #expect(model.chat(key).pending.map(\.id) == [id])
        _ = model.chat(key).apply([item(2)], span: ItemSpan(history: "h2", to: 2), backlog: true, hasMore: false)
        await clock.advance(by: 20)
        #expect(model.chat(key).pending.isEmpty)
    }
}

/// A clock that moves only when told to, one waiter at a time.
final class StepClock: Clock {
    struct Instant: InstantProtocol {
        var offset: Duration
        func advanced(by duration: Duration) -> Instant { Instant(offset: offset + duration) }
        func duration(to other: Instant) -> Duration { other.offset - offset }
        static func < (lhs: Instant, rhs: Instant) -> Bool { lhs.offset < rhs.offset }
    }
    private struct State {
        var now = Instant(offset: .zero)
        var sleepers: [(deadline: Instant, wake: CheckedContinuation<Void, Never>)] = []
    }
    private let state = Mutex(State())
    var now: Instant { state.withLock { $0.now } }
    var minimumResolution: Duration { .zero }

    func sleep(until deadline: Instant, tolerance: Duration?) async throws {
        await withCheckedContinuation { wake in state.withLock { $0.sleepers.append((deadline, wake)) } }
    }

    func advance(by seconds: TimeInterval) async {
        let end = now.advanced(by: .seconds(seconds))
        while true {
            try? await Task.sleep(for: .milliseconds(10)) // what the last step woke runs, and waits again
            let next = state.withLock { state -> CheckedContinuation<Void, Never>? in
                guard let i = state.sleepers.indices.min(by: { state.sleepers[$0].deadline < state.sleepers[$1].deadline }),
                      state.sleepers[i].deadline <= end else { return nil }
                state.now = max(state.now, state.sleepers[i].deadline)
                return state.sleepers.remove(at: i).wake
            }
            guard let next else { break }
            next.resume()
        }
        state.withLock { $0.now = end }
    }
}
