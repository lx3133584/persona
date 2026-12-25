import Foundation
import Testing
@testable import Persona
import PersonaWire

/// What the app had on its way when it was ended comes back at the next launch (`AppModel.saveOutbox` /
/// `restoreOutbox`): a message the hub took and whose transcript copy has not come yet too (#1455), and not one whose
/// copy the chat already has.
@MainActor
@Suite(.serialized)
struct OutboxRestoreTests {
    private let key = SessionKey(machineID: "box", sessionID: "outbox-restore")
    /// The app's disk: a folder of the test's own, not the simulator's app's (#1637).
    private let folder = FileManager.default.temporaryDirectory.appending(path: "outbox-restore-\(UUID().uuidString)")

    private func message(_ state: PendingMessage.State, age: TimeInterval = 0) -> PendingMessage {
        var p = PendingMessage(text: "Is the museum open on Sunday?", images: [])
        p.state = state
        p.createdAt = Date().addingTimeInterval(-age).rounded()
        return p
    }

    /// The transcript's copy of `p`, tied to it by the hub.
    private func copy(of p: PendingMessage) -> Item {
        var it = Item(id: "l4#0", seq: 4, ts: Date(), role: "user", kind: .text, text: p.text, toolUseID: nil, toolName: nil,
                      toolInput: nil, isError: nil, image: nil)
        it.clientMsgID = p.id.uuidString
        return it
    }

    private func clean() {
        try? FileManager.default.removeItem(at: folder)
    }

    /// The app with `pending` in the chat is ended once its outbox is written (300 ms after a change) and starts again.
    private func relaunchModel(with pending: [PendingMessage], cached: [Item] = [], hub: FakeHub? = nil) async throws -> AppModel {
        clean()
        let before = AppModel(stateFolder: folder)
        before.chat(key).pending = pending
        before.saveOutbox()
        try await Task.sleep(for: .milliseconds(600))
        if !cached.isEmpty { ChatCache.save(key, items: cached, hasMore: false, in: folder) }
        let after = AppModel(stateFolder: folder)
        if let hub {
            after.apiForTests = hub.client
            after.linksUpForTests = true
        }
        after.restoreOutbox()
        try await Task.sleep(for: .milliseconds(600)) // what the restore writes back, before the next test starts
        return after
    }

    private func relaunched(with pending: [PendingMessage], cached: [Item] = [], hub: FakeHub? = nil) async throws -> [PendingMessage] {
        let after = try await relaunchModel(with: pending, cached: cached, hub: hub)
        let restored = after.chat(key).pending
        clean()
        return restored
    }

    @Test func oversizedLegacyPreviewStillSuppliesReceiptIDs() throws {
        defer { clean() }
        let pending = message(.sending)
        let directory = folder.appending(path: ChatCache.folder)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let items = Array(repeating: copy(of: pending), count: ChatCache.maxCount + 1)
        let bytes = try JSONEncoder().encode(["items": items])
        try bytes.write(to: directory.appending(path: "box_outbox-restore.json"))
        #expect(ChatCache.cachedReceipts(key, in: folder) == [pending.id])
    }

    @Test func aSentMessageWaitingForItsCopyComesBackAsSent() async throws {
        let p = message(.sent)
        let back = try await relaunched(with: [p])
        #expect(back.map(\.id) == [p.id])
        #expect(back.first?.state == .sent) // the hub has it: it is not sent again
    }

    @Test func aSentMessageWhoseCopyIsCachedDoesNotComeBack() async throws {
        let p = message(.sent)
        #expect(try await relaunched(with: [p], cached: [copy(of: p)]).isEmpty)
    }

    /// The request was out when the app ended, and the copy reached the chat's cache: it arrived.
    @Test func aMessageInFlightWhoseCopyIsCachedDoesNotComeBack() async throws {
        let p = message(.sending)
        #expect(try await relaunched(with: [p], cached: [copy(of: p)]).isEmpty)
    }

    @Test func aMessageInFlightComesBackWaiting() async throws {
        let p = message(.sending)
        let back = try await relaunched(with: [p])
        #expect(back.map(\.id) == [p.id])
        #expect(back.first?.state == .waiting)
    }

    @Test func aFailedMessageComesBackAfterADay() async throws {
        let p = message(.failed, age: 86400 + 60)
        let hub = FakeHub()
        let back = try await relaunched(with: [p], hub: hub)
        #expect(back.map(\.id) == [p.id])
        #expect(back.first?.state == .failed)
        #expect(back.first?.text == p.text)
        #expect(hub.requests.isEmpty) // restoring input never sends it
    }

    @Test func waitingAndSendingMessagesComeBackAfterAWeek() async throws {
        for state in [PendingMessage.State.sending, .waiting] {
            let p = message(state, age: 7 * 86400 + 60)
            let hub = FakeHub()
            let back = try await relaunched(with: [p], hub: hub)
            #expect(back.map(\.id) == [p.id], "\(state)")
            #expect(back.first?.state == .waiting, "\(state)")
            #expect(back.first?.text == p.text, "\(state)")
            #expect(hub.requests.isEmpty, "\(state)") // restoring input never sends it
        }
    }

    /// A missing cached row alone does not prove deletion (the list can be paged). Once the ordinary connected-retry
    /// path gives up with no destination, the restored words remain available with the reason and recovery actions.
    @Test func aRestoredMessageWhoseDestinationIsMissingFailsWithoutLosingItsText() async throws {
        let p = message(.waiting)
        let hub = FakeHub()
        let after = try await relaunchModel(with: [p], hub: hub)
        defer { clean() }
        #expect(after.chat(key).pending.map(\.state) == [.waiting])
        #expect(after.outboxRetry.isEmpty)
        #expect(hub.requests.isEmpty) // restore itself neither sends nor schedules a retry

        after.chat(key).pending[0].stalledSince = Date().addingTimeInterval(-OutboxWait.connectedLimit)
        #expect(after.settleSend(key, p.id, .waiting) == .failed)

        let failed = try #require(after.chat(key).pending.first)
        #expect(failed.id == p.id)
        #expect(failed.text == p.text)
        #expect(failed.failure == String(localized: "Waiting messages weren't sent: their chat wasn't found on the hub."))
        #expect(after.toast?.message == failed.failure)
        #expect(hub.requests.isEmpty)
        try await Task.sleep(for: .milliseconds(600)) // the failure's outbox write finishes before cleanup
    }

    /// Longer ago than a sent message ever waits for its copy: it had its copy or gave up then.
    @Test func aSentMessageFromLongAgoDoesNotComeBack() async throws {
        #expect(try await relaunched(with: [message(.sent, age: AppModel.sentWait + 60)]).isEmpty)
    }

    /// Unless its computer took it as queued: that can have given it up since, and the chat has to say so.
    @Test func aSentMessageItsComputerMayHoldComesBackForAWeek() async throws {
        var held = message(.sent, age: 12 * 60 * 60), old = message(.sent, age: AppModel.queuedWait + 60)
        held.queuedAt = held.createdAt
        old.queuedAt = old.createdAt
        let back = try await relaunched(with: [old, held])
        #expect(back.map(\.id) == [held.id])
        #expect(back.first?.state == .sent && back.first?.queuedAt == held.queuedAt)
    }

    // MARK: Started again while the hub has the message and its agent wrote nothing since

    private func line(_ seq: Int, role: String = "assistant", _ text: String? = nil) -> Item {
        Item(id: "l\(seq)#0", seq: seq, ts: Date(), role: role, kind: .text, text: text ?? "Line \(seq)", toolUseID: nil,
             toolName: nil, toolInput: nil, isError: nil, image: nil)
    }

    private func row(_ more: String = "") throws -> [MachineRef: [Session]] {
        let json = #"{"machine_id":"box","session_id":"outbox-restore","title":"t","cwd":"/tmp/p","status":"idle","state":"idle"\#(more)}"#
        return [MachineRef(group: "", id: "box"): [try JSON.decoder.decode(Session.self, from: Data(json.utf8))]]
    }

    /// The hub's page of the chat.
    private func read(_ model: AppModel, _ lines: [Item], history: String = "h1") {
        _ = model.chat(key).apply(lines, span: ItemSpan(history: history, to: lines.last?.seq ?? 0), backlog: true, hasMore: false)
    }

    /// The agent writes a line.
    private func write(_ model: AppModel, _ line: Item) {
        _ = model.chat(key).apply([line], span: ItemSpan(history: "h1", from: line.seq - 1, to: line.seq))
    }

    /// The app on this test's disk, its agent idle. Nothing of its chats is read yet, as at launch.
    private func launched(_ hub: FakeHub, _ clock: StepClock, row more: String = "") throws -> AppModel {
        let model = AppModel(stateFolder: folder)
        model.apiForTests = hub.client
        model.linksUpForTests = true
        model.clock = clock
        model.applySessions(try row(more))
        model.restoreOutbox()
        return model
    }

    /// The hub takes a message sent into a chat of these lines; the app is ended and starts again.
    private func reopened(_ hub: FakeHub, _ clock: StepClock, _ text: String = "Is the museum open on Sunday?",
                          after lines: [Item]? = nil) async throws -> (model: AppModel, sent: PendingMessage) {
        clean()
        let before = try launched(hub, StepClock()), p = PendingMessage(text: text, images: [])
        read(before, lines ?? [line(3)])
        before.chat(key).pending = [p]
        before.chat(key).beginSendFeedback(p)
        #expect(before.settleSend(key, p.id, .sent) == .sent)
        try await Task.sleep(for: .milliseconds(600)) // its outbox is written
        let after = try launched(hub, clock)
        #expect(after.chat(key).pending.map(\.id) == [p.id])
        return (after, p)
    }

    /// As without a restart (`aDeliveredMessageStaysWhileTheChatIsSilent`): there until the chat goes on without its copy.
    @Test(.timeLimit(.minutes(1))) func aSentMessageStaysPastAMinuteWhileTheChatIsSilent() async throws {
        defer { clean() }
        let clock = StepClock(), (model, p) = try await reopened(FakeHub(), clock)
        read(model, [line(3)])
        for seconds in [50.0, 20, 230] { // short of the minute, past it, long past it
            await clock.advance(by: seconds)
            #expect(model.chat(key).pending.map(\.id) == [p.id], "\(clock.now.offset)")
        }
        #expect(model.chat(key).pending.first?.state == .sent)
        write(model, line(4))
        await clock.advance(by: 20)
        #expect(model.chat(key).pending.isEmpty)
    }

    /// Started again and again: where its chat ended when it went is kept each time.
    @Test(.timeLimit(.minutes(1))) func aSentMessageStaysThroughASecondStart() async throws {
        defer { clean() }
        let hub = FakeHub(), clock = StepClock(), (_, p) = try await reopened(hub, StepClock())
        try await Task.sleep(for: .milliseconds(600)) // what the first start wrote back
        let model = try launched(hub, clock)
        read(model, [line(3)])
        await clock.advance(by: 300)
        #expect(model.chat(key).pending.map(\.id) == [p.id])
    }

    /// An agent that is starting has no transcript yet, and then an empty one.
    @Test(.timeLimit(.minutes(1))) func aSentMessageStaysPastAMinuteInAChatStillEmpty() async throws {
        defer { clean() }
        let clock = StepClock(), (model, p) = try await reopened(FakeHub(), clock, after: [])
        read(model, [])
        await clock.advance(by: 300)
        #expect(model.chat(key).pending.map(\.id) == [p.id])
        write(model, line(1))
        await clock.advance(by: 20)
        #expect(model.chat(key).pending.isEmpty)
    }

    /// The chat went on while the app was away, without the message's copy: a minute, as before.
    @Test(.timeLimit(.minutes(1))) func aSentMessageGoesAfterAMinuteOnceTheChatWentOn() async throws {
        defer { clean() }
        let clock = StepClock(), (model, p) = try await reopened(FakeHub(), clock)
        read(model, [line(3), line(4)])
        await clock.advance(by: 50)
        #expect(model.chat(key).pending.map(\.id) == [p.id])
        await clock.advance(by: 20)
        #expect(model.chat(key).pending.isEmpty)
    }

    /// Nothing is made of a chat that was not read yet; once it is, the message goes by what it says.
    @Test(.timeLimit(.minutes(1))) func aSentMessageIsNotGivenUpBeforeItsChatIsRead() async throws {
        defer { clean() }
        let clock = StepClock(), (model, p) = try await reopened(FakeHub(), clock)
        await clock.advance(by: 300)
        #expect(model.chat(key).pending.map(\.id) == [p.id])
        read(model, [line(3), line(4)])
        await clock.advance(by: 20)
        #expect(model.chat(key).pending.isEmpty)
    }

    /// Another transcript took the chat's place, its lines numbered from the start: a lower number is no silence.
    @Test(.timeLimit(.minutes(1))) func aSentMessageGoesAfterAMinuteInAnotherTranscript() async throws {
        defer { clean() }
        let clock = StepClock(), (model, p) = try await reopened(FakeHub(), clock)
        read(model, [line(1, role: "user", "Opening hours?"), line(2)], history: "h2")
        await clock.advance(by: 50)
        #expect(model.chat(key).pending.map(\.id) == [p.id])
        await clock.advance(by: 20)
        #expect(model.chat(key).pending.isEmpty)
    }

    /// The same words were typed at the computer just before it was sent, which nothing ties to a message.
    @Test(.timeLimit(.minutes(1))) func aSentMessageIsNotTakenForAnOlderLineWithItsWords() async throws {
        defer { clean() }
        let words = "Is the museum open on Sunday?", older = [line(2, role: "user", words), line(3)]
        let clock = StepClock(), (model, p) = try await reopened(FakeHub(), clock, words, after: older)
        read(model, older)
        #expect(model.chat(key).pending.map(\.id) == [p.id])
        write(model, copy(of: p))
        #expect(model.chat(key).pending.isEmpty)
        #expect(model.chat(key).items.map(\.seq) == [2, 3, 4])
    }

    /// A command may leave no line of its own: a minute, as without a restart.
    @Test(.timeLimit(.minutes(1))) func aSentCommandGoesAfterAMinute() async throws {
        defer { clean() }
        let clock = StepClock(), (model, _) = try await reopened(FakeHub(), clock, "/context")
        read(model, [line(3)])
        await clock.advance(by: 70)
        #expect(model.chat(key).pending.isEmpty)
    }

    @Test(.timeLimit(.minutes(1))) func aSentMessageThatDidNotGoInStillFailsAfterAMinute() async throws {
        defer { clean() }
        let hub = FakeHub(), clock = StepClock(), (model, p) = try await reopened(hub, clock)
        read(model, [line(3)])
        await clock.advance(by: 300)
        hub.on("GET", "/api/v1/ops/\(p.id.uuidString.lowercased())", json: #"{"kind":"message","state":"failed","delivered":"none"}"#)
        model.messageLetGo(SendReceipt(key: .init(group: "", kind: .message, id: p.id.uuidString),
                                       target: .session(machineID: "box", sessionID: "outbox-restore"), state: .failed))
        await clock.advance(by: 5)
        let failed = try #require(model.chat(key).pending.first)
        #expect(failed.id == p.id && failed.state == .failed && failed.refused == true)
        #expect(failed.failure == String(localized: "Not sent. Tap to resend"))
        await clock.advance(by: 1200) // the wait of the sent bubble does not take it away
        #expect(model.chat(key).pending.map(\.state) == [.failed])
    }

    @Test(.timeLimit(.minutes(1))) func aMessageTakenBackAfterAMinuteStaysGone() async throws {
        defer { clean() }
        let hub = FakeHub(), clock = StepClock(), (model, p) = try await reopened(hub, clock)
        read(model, [line(3)])
        await clock.advance(by: 300)
        #expect(model.chat(key).pending.map(\.id) == [p.id])
        model.applySessions(try row(#","withdrawn_queued_ids":["\#(p.id.uuidString.lowercased())"]"#))
        #expect(model.chat(key).pending.isEmpty)
        await clock.advance(by: 1200)
        #expect(model.chat(key).pending.isEmpty)
        try await Task.sleep(for: .milliseconds(600))
        #expect(try launched(hub, StepClock()).chat(key).pending.isEmpty)
    }

    @Test(.timeLimit(.minutes(1))) func aCopyThatComesAfterAMinuteTakesTheBubblesPlace() async throws {
        defer { clean() }
        let clock = StepClock(), (model, p) = try await reopened(FakeHub(), clock)
        read(model, [line(3)])
        await clock.advance(by: 300)
        #expect(model.chat(key).pending.map(\.id) == [p.id])
        write(model, copy(of: p))
        #expect(model.chat(key).pending.isEmpty)
        #expect(model.chat(key).items.map(\.seq) == [3, 4]) // once, after what was there
        await clock.advance(by: 1200)
        #expect(model.chat(key).pending.isEmpty && model.chat(key).items.count == 2)
    }

    /// The app was ended, and the hub keeps the message to send later: the row's bubble, with its Delete, is the message
    /// (`shown`), whether the row was known at launch or comes later. Taken back on another device, it goes here within a
    /// minute; nothing is sent from here.
    @Test(arguments: [PendingMessage.State.sending, .sent], [true, false])
    func aMessageTheHubKeepsIsTheRows(state: PendingMessage.State, known: Bool) async throws {
        clean()
        defer { clean() }
        let hub = FakeHub(), before = try launched(hub, StepClock()), p = message(state, age: 1), other = message(.failed)
        before.chat(key).pending = [p, other]
        let kept = #","undelivered":[{"id":"\#(p.id.uuidString.lowercased())","text":"\#(p.text)","at":"2026-01-02T03:05:00Z","state":"waiting"}]"#
        before.applySessions(try row(kept)) // the row can list one on its way for a moment: it stays the phone's
        #expect(before.chat(key).pending.map(\.id) == [p.id, other.id])
        before.saveOutbox()
        try await Task.sleep(for: .milliseconds(600))
        let clock = StepClock(), model = try launched(hub, clock, row: known ? kept : "")
        if !known {
            #expect(model.chat(key).pending.map(\.id) == [p.id, other.id])
            model.applySessions(try row(kept))
        }
        #expect(model.chat(key).pending.map(\.id) == [other.id]) // the same words under another id are another message
        try await Task.sleep(for: .milliseconds(600))
        let older = try launched(hub, StepClock()).chat(key).pending // with a row from before the hub had it
        #expect(older.map(\.id) == [p.id, other.id] && older.first?.state == .sent)
        model.applySessions(try row())
        await clock.advance(by: 59)
        #expect(model.chat(key).pending.map(\.id) == [p.id, other.id])
        await clock.advance(by: 2)
        #expect(model.chat(key).pending.map(\.id) == [other.id])
        try await Task.sleep(for: .milliseconds(600))
        #expect(try launched(hub, StepClock()).chat(key).pending.map(\.id) == [other.id])
        #expect(hub.requests.isEmpty)
    }

    /// The app was ended with the message on its way, and the hub kept it to send later.
    private func reopenedWhileKept(_ hub: FakeHub, _ clock: StepClock) async throws -> (model: AppModel, sent: PendingMessage, kept: String) {
        clean()
        let before = try launched(hub, StepClock()), p = message(.sending)
        before.chat(key).pending = [p]
        before.saveOutbox()
        try await Task.sleep(for: .milliseconds(600))
        let kept = #","undelivered":[{"id":"\#(p.id.uuidString.lowercased())","text":"\#(p.text)","at":"2026-01-02T03:05:00Z","state":"waiting"}]"#
        return (try launched(hub, clock, row: kept), p, kept)
    }

    private func tiedCopy(of p: PendingMessage) -> Item {
        var line = copy(of: p)
        line.clientMsgID = p.id.uuidString.lowercased()
        return line
    }

    /// The row lets go of a message once the computer took it, which can be long before the chat has its line. The row known
    /// at launch may be older than that: it neither takes the phone's own away nor sends it again.
    @Test(arguments: [true, false]) func aMessageTheRowLetsGoOfStaysUntilItsCopyComes(endedAgain: Bool) async throws {
        defer { clean() }
        let hub = FakeHub(), clock = StepClock()
        var (model, p, kept) = try await reopenedWhileKept(hub, clock)
        #expect(model.chat(key).pending.isEmpty && model.session(key)?.undelivered?.count == 1)
        model.flushOutbox()
        await clock.advance(by: 300) // only the hub's own row starts its last minute
        if endedAgain {
            try await Task.sleep(for: .milliseconds(600))
            model = try launched(hub, clock, row: kept)
            #expect(model.chat(key).pending.isEmpty)
        }
        model.applySessions(try row())
        #expect(model.chat(key).pending.map(\.id) == [p.id] && model.chat(key).pending.first?.state == .sent)
        model.flushOutbox()
        await clock.advance(by: 30)
        #expect(model.chat(key).pending.map(\.id) == [p.id])
        read(model, [tiedCopy(of: p)])
        #expect(model.chat(key).pending.isEmpty && model.chat(key).items.count == 1)
        try await Task.sleep(for: .milliseconds(600))
        #expect(try launched(hub, StepClock()).chat(key).pending.isEmpty)
        #expect(hub.requests.allSatisfy { $0.method != "POST" })
    }

    /// Its copy may be in the chat before the row lets go of it.
    @Test func aCopyThatComesWhileTheRowStillListsItSettlesIt() async throws {
        defer { clean() }
        let hub = FakeHub(), (model, p, _) = try await reopenedWhileKept(hub, StepClock())
        model.restoreOutbox() // once more: the one covered is there already
        #expect(model.chat(key).pending.isEmpty && model.chat(key).held.map(\.id) == [p.id])
        read(model, [tiedCopy(of: p)])
        model.applySessions(try row())
        #expect(model.chat(key).pending.isEmpty)
        try await Task.sleep(for: .milliseconds(600))
        #expect(try launched(hub, StepClock()).chat(key).pending.isEmpty)
    }

    /// A receipt can say that the hub keeps one before the row lists it: drawn from here until then.
    @Test func aMessageFoundKeptIsDrawnUntilTheRowListsIt() async throws {
        defer { clean() }
        let hub = FakeHub(), (model, p, _) = try await reopenedWhileKept(hub, StepClock()), other = message(.failed, age: 60)
        let kept = #","undelivered":[{"id":"\#(other.id.uuidString.lowercased())","text":"\#(other.text)","at":"2026-01-02T03:05:00Z","state":"waiting"}]"#
        model.chat(key).pending = [other]
        model.keptUndelivered(key, other.id, nil)
        #expect(model.chat(key).pending.map(\.state) == [.sent] && model.chat(key).held.map(\.id) == [p.id])
        model.applySessions(try row(kept))
        #expect(model.chat(key).pending.map(\.id) == [p.id] && model.chat(key).held.map(\.id) == [other.id])
    }

    /// Delete on the row's bubble: gone at once, here and after another start, and never sent.
    @Test func aKeptMessageDeletedHereDoesNotComeBack() async throws {
        defer { clean() }
        let hub = FakeHub(), clock = StepClock(), (model, p, _) = try await reopenedWhileKept(hub, clock), id = p.id.uuidString.lowercased()
        hub.on("DELETE", "/api/v1/assistant/conversations/\(key.sessionID)/undelivered/\(id)", json: #"{"ok":true}"#)
        await model.deleteUndelivered(key, id)
        model.applySessions(try row())
        #expect(model.chat(key).pending.isEmpty && model.session(key)?.undelivered?.isEmpty != false)
        try await Task.sleep(for: .milliseconds(600))
        let again = try launched(hub, clock)
        again.flushOutbox()
        await clock.advance(by: 120)
        #expect(again.chat(key).pending.isEmpty)
        #expect(hub.requests.allSatisfy { $0.method != "POST" })
    }

    /// The last minute is one minute: a start in between does not begin it again, nor does the row known at that start, which
    /// may be from before the hub let go of it. Only a row that lists it now does.
    @Test(arguments: ["no row", "an old row", "an old row, and no other in time", "listed again"])
    func theLastMinuteOfALetGoMessageGoesOnAfterAnotherStart(over: String) async throws {
        clean()
        defer { clean() }
        let hub = FakeHub(), clock = StepClock(), until = Date().addingTimeInterval(20)
        var p = message(.sent), past = message(.sent)
        p.heldUntil = until
        past.heldUntil = Date().addingTimeInterval(-1)
        let before = try launched(hub, StepClock())
        before.chat(key).pending = [p, past]
        before.saveOutbox()
        try await Task.sleep(for: .milliseconds(600))
        let kept = #","undelivered":[{"id":"\#(p.id.uuidString.lowercased())","text":"\#(p.text)","at":"2026-01-02T03:05:00Z","state":"waiting"}]"#
        let model = try launched(hub, clock, row: over == "no row" ? "" : kept), again = over == "listed again"
        #expect(model.chat(key).pending.map(\.id) == (over == "no row" ? [p.id] : [])) // the row's bubble covers it
        if !over.hasSuffix("in time") {
            model.applySessions(try row(again ? kept : ""))
            #expect(model.chat(key).pending.map(\.id) == (again ? [] : [p.id]))
            if !again { #expect(try abs(#require(model.chat(key).pending.first?.heldUntil).timeIntervalSince(until)) < 1) }
        }
        await clock.advance(by: 21)
        #expect(model.chat(key).pending.isEmpty)
        model.applySessions(try row())
        #expect(model.chat(key).pending.map(\.id) == (again ? [p.id] : []))
        try await Task.sleep(for: .milliseconds(600))
        #expect(try launched(hub, StepClock()).chat(key).pending.map(\.id) == (again ? [p.id] : []))
        #expect(hub.requests.isEmpty)
    }

    /// After a start another chat's row can land first, with this chat's as it was saved, and so can a list's summary, which
    /// leaves out what the hub keeps. Neither says what it keeps now: what the saved row lists does not begin a last minute
    /// again, and what it does not list yet begins none.
    @Test(arguments: ["another chat's row", "an Agent's summary", "a Persona chat's summary"], [true, false])
    func aRowSavedBeforeTheStartSaysNothingOfNow(first: String, listed: Bool) async throws {
        clean()
        defer { clean() }
        let hub = FakeHub(), clock = StepClock(), until = Date().addingTimeInterval(20)
        let chat = first.hasPrefix("a Persona") ? #","assistant":true"# : ""
        var p = message(.sent)
        p.heldUntil = listed ? until : .distantFuture
        let kept = #","undelivered":[{"id":"\#(p.id.uuidString.lowercased())","text":"\#(p.text)","at":"2026-01-02T03:05:00Z","state":"waiting"}]"#
        let before = try launched(hub, StepClock())
        before.chat(key).pending = [p]
        before.saveOutbox()
        try await Task.sleep(for: .milliseconds(600))
        let ref = MachineRef(group: "", id: "box"), saved = try #require(row(chat + (listed ? kept : ""))[ref])
        try JSON.encoder.encode(AppModel.DevSnapshot(machines: [], sessions: saved, interactions: [], assistant: nil))
            .write(to: folder.appending(path: AppModel.snapshotName("") + ".json"))
        let transport = try #require(hub.client.transport), model = AppModel(stateFolder: folder, readHubRegistry: { .registry(HubRegistry()) })
        model.linkHooksForTests = (transport: transport, socket: { SyncSocket() })
        model.connectOnly(.demo)
        model.apiForTests = hub.client
        model.clock = clock
        model.restoreSaved()
        let shown = listed ? [] : [p.id]
        #expect(model.session(key)?.undelivered?.count == (listed ? 1 : nil) && model.chat(key).pending.map(\.id) == shown)
        if first.hasSuffix("summary") {
            model.landSessionSummaries(try #require(row(chat + #","waiting":false"#)[ref]), group: "")
        } else {
            var other = saved[0]
            other.sessionID = "another"
            other.undeliveredSaved.on = false
            model.applySessions([ref: AppModel.replacing(other, in: model.sessionsByMachine[ref] ?? [])])
        }
        #expect(model.chat(key).pending.map(\.id) == shown)
        #expect(model.session(key)?.undelivered?.count == (listed ? 1 : nil))
        #expect((model.chat(key).pending + model.chat(key).held).first?.heldUntil.map { abs($0.timeIntervalSince(p.heldUntil!)) < 1 } == true)
        model.applySessions(try row(chat))
        #expect(model.chat(key).pending.map(\.id) == [p.id])
        await clock.advance(by: listed ? 21 : 59)
        #expect(model.chat(key).pending.map(\.id) == (listed ? [] : [p.id]))
        await clock.advance(by: 2)
        #expect(model.chat(key).pending.isEmpty)
        #expect(hub.requests.allSatisfy { $0.method != "POST" })
    }

    /// With another chat open, a Persona chat's row is read whole only much later, and lists' summaries come meanwhile. They
    /// do not say what the hub keeps: its bubble stays, and no minute runs before the whole row says that it let go of it.
    @Test(arguments: [true, false]) func aPersonaChatsSummaryLetsGoOfNothing(stillKept: Bool) async throws {
        defer { clean() }
        let hub = FakeHub(), clock = StepClock(), persona = #","assistant":true"#, ref = MachineRef(group: "", id: "box")
        let (model, p, kept) = try await reopenedWhileKept(hub, clock)
        model.applySessions(try row(persona + kept)) // read whole in this run
        for waiting in [false, true] {
            model.landSessionSummaries(try #require(row(persona + #","waiting":\#(waiting)"#)[ref]), group: "")
            await clock.advance(by: 65)
            #expect(model.session(key)?.undelivered?.count == 1 && model.chat(key).pending.isEmpty)
            #expect(model.chat(key).held.map(\.heldUntil) == [.distantFuture])
        }
        if stillKept {
            model.applySessions(try row(persona + kept))
            await clock.advance(by: 65)
            #expect(model.session(key)?.undelivered?.count == 1 && model.chat(key).pending.isEmpty)
            #expect(model.chat(key).held.map(\.id) == [p.id])
        }
        model.applySessions(try row(persona)) // none is left
        #expect(model.session(key)?.undelivered == nil && model.chat(key).pending.map(\.id) == [p.id])
        model.landSessionSummaries(try #require(row(persona + #","waiting":false"#)[ref]), group: "")
        await clock.advance(by: 59)
        #expect(model.chat(key).pending.map(\.id) == [p.id])
        await clock.advance(by: 2)
        #expect(model.chat(key).pending.isEmpty && model.chat(key).held.isEmpty)
        #expect(hub.requests.allSatisfy { $0.method != "POST" })
    }

    /// What was sent since a row that leaves them out is not all that the hub keeps.
    @Test func oneMoreKeptOnASummaryLetsGoOfNoOther() async throws {
        defer { clean() }
        let hub = FakeHub(), (before, p, _) = try await reopenedWhileKept(hub, StepClock()), other = message(.sending)
        try await Task.sleep(for: .milliseconds(600))
        #expect(before.chat(key).held.map(\.id) == [p.id])
        let summary = #","assistant":true,"waiting":false"#, model = try launched(hub, StepClock(), row: summary)
        model.chat(key).pending.append(other)
        model.keptUndelivered(key, other.id, UndeliveredMessage(id: other.id.uuidString.lowercased(), text: other.text, at: Date(), state: "waiting"))
        model.landSessionSummaries(try #require(row(summary)[MachineRef(group: "", id: "box")]), group: "")
        #expect(model.session(key)?.undelivered?.count == 1 && model.chat(key).held.map(\.id) == [other.id])
        #expect(model.chat(key).pending.map(\.id) == [p.id] && model.chat(key).pending.first?.heldUntil == .distantFuture)
    }

    /// The hub sends on what it kept under its id. The same words typed into the chat meanwhile are another message, with no
    /// id or with their own, whether the row's bubble still covers this one or its last minute runs.
    @Test(arguments: ["no id", "another id", "its id"], [true, false])
    func onlyItsOwnIDSettlesWhatTheHubKept(line: String, covered: Bool) async throws {
        defer { clean() }
        let hub = FakeHub(), clock = StepClock(), (model, p, kept) = try await reopenedWhileKept(hub, clock)
        if !covered { model.applySessions(try row()) }
        var typed = copy(of: p)
        typed.clientMsgID = switch line {
        case "no id": nil
        case "another id": UUID().uuidString.lowercased()
        default: p.id.uuidString.lowercased()
        }
        read(model, [typed])
        let its = line == "its id"
        #expect((model.chat(key).pending + model.chat(key).held).map(\.id) == (its ? [] : [p.id]))
        model.applySessions(try row(covered ? kept : ""))
        model.applySessions(try row())
        #expect(model.chat(key).pending.map(\.id) == (its ? [] : [p.id]) && model.chat(key).items.count == 1)
        try await Task.sleep(for: .milliseconds(600))
        #expect(try launched(hub, StepClock()).chat(key).pending.map(\.id) == (its ? [] : [p.id]))
        var own = tiedCopy(of: p)
        own.id = "own#0"
        own.seq = typed.seq + 1
        write(model, own)
        #expect(model.chat(key).pending.isEmpty && model.chat(key).items.count == 2)
        #expect(hub.requests.allSatisfy { $0.method != "POST" })
    }
}

private extension Date {
    /// Whole seconds, as the outbox keeps it.
    func rounded() -> Date { Date(timeIntervalSince1970: timeIntervalSince1970.rounded(.down)) }
}
