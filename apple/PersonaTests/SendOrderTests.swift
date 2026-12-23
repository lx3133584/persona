import Foundation
import Testing
@testable import Persona
import PersonaWire

/// One conversation's messages reach the hub in the order they were written (SendTurns.swift). The whole stories are
/// spec/fixtures/sync (`two_sends_go_in_order`).
@MainActor
@Suite(.serialized)
struct SendOrderTests {
    private let key = SessionKey(machineID: "m", sessionID: "in-order")
    private var path: String { "/api/v1/sessions/m/in-order/messages" }

    private func app(_ hub: FakeHub, _ msg: PendingMessage) throws -> AppModel {
        let model = AppModel(stateFolder: FileManager.default.temporaryDirectory.appending(path: "send-order-\(UUID().uuidString)"))
        model.forgetRestoredForTests()
        model.apiForTests = hub.client
        model.linksUpForTests = true
        let json = #"{"machine_id":"m","session_id":"in-order","title":"Agent","cwd":"/tmp/p","status":"idle","state":"idle"}"#
        model.applySessions([MachineRef(group: "", id: "m"): [try JSON.decoder.decode(Session.self, from: Data(json.utf8))]])
        model.chat(key).pending = [msg]
        return model
    }

    private func settle(_ model: AppModel) async throws {
        for _ in 0..<40 { try await Task.sleep(for: .milliseconds(10)) }
        for _ in 0..<200 where !model.flushingOutbox.isEmpty { try await Task.sleep(for: .milliseconds(10)) }
    }

    /// Messages of one chat go one at a time; one that failed does not hold the next back, one that waits does.
    @Test func turnsAreInOrder() async {
        let turns = SendTurns(), other = SessionKey(machineID: "m", sessionID: "other")
        var log: [String] = []
        let first = turns.take(key), second = turns.take(key), elsewhere = turns.take(other)
        let b = Task { @MainActor in await turns.run(second) { log.append("second") } }
        let c = Task { @MainActor in await turns.run(elsewhere) { log.append("other chat") } }
        await c.value
        #expect(log == ["other chat"])
        struct Failed: Error {}
        let a = Task { @MainActor in
            try? await turns.run(first) {
                log.append("first")
                await Task.yield()
                throw Failed()
            }
        }
        await a.value
        await b.value
        #expect(log == ["other chat", "first", "second"])
        await turns.run(turns.take(key)) { log.append("third") }
        #expect(log.last == "third")
    }

    @Test func oneWrittenBehindAWaitingMessageWaitsToo() async throws {
        let hub = FakeHub()
        hub.on("POST", path, json: #"{"ok":true}"#)
        let first = PendingMessage(text: "First", images: [], state: .waiting)
        let model = try app(hub, first)
        #expect(model.sendNow(key, text: "Second"))
        #expect(model.chat(key).pending.map(\.text) == ["First", "Second"])
        try await settle(model)
        let texts = try hub.sent("POST", path).map { try JSONDecoder().decode(JSONValue.self, from: #require($0.body))["text"]?.string }
        #expect(texts == ["First", "Second"])
        #expect(model.chat(key).pending.map(\.state) == [.sent, .sent])
    }
}
