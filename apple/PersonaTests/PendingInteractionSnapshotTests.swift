import Foundation
import PersonaWire
import Testing
@testable import Persona

@MainActor
struct PendingInteractionSnapshotTests {
    private func app() throws -> AppModel {
        let pairing = PairedHub(config: ServerConfig(url: try #require(URL(string: "https://fixture.invalid")), token: "fixture"), group: "")
        let registry = HubRegistry(hubs: [pairing])
        let defaults = try #require(UserDefaults(suiteName: UUID().uuidString))
        let folder = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        return AppModel(stateFolder: folder, readHubRegistry: { .registry(registry) }, hubSelectionDefaults: defaults)
    }

    private static func cards(_ ids: String...) -> Data {
        let rows = ids.map { #"{"id":"\#($0)","kind":"screen","machine_id":"desk","session_id":"s"}"# }
        return Data(#"{"interactions":[\#(rows.joined(separator: ","))]}"#.utf8)
    }

    @Test func lateEmptySnapshotKeepsTheLiveReplacementButClearsTheOldCard() async throws {
        let model = try app(), hub = FakeHub(), read = Held()
        let id = "scr_desk_dialog"
        let oldTime = "2026-12-29T01:00:00.000000001+08:00"
        let newTime = "2026-12-29T01:00:00.000000002+08:00"
        func card(_ time: String) throws -> Interaction {
            try JSON.decoder.decode(Interaction.self, from: Data(#"{"id":"\#(id)","kind":"screen","machine_id":"desk","session_id":"s","created_at":"\#(time)"}"#.utf8))
        }
        hub.onAsync("GET", "/api/v1/interactions") { _ in
            await read.wait()
            return Self.cards()
        }
        try #require(model.link("")).transportForTests = hub.client.transport
        model.replaceInteractions("", [try card(oldTime), Interaction(id: "old", machineID: "desk", sessionID: "s", kind: .question)])
        let newer = try card(newTime)
        let task = Task { try await model.refreshInteractions("") }
        await read.asked()
        model.handle(.interaction(newer), group: "")
        model.handle(.interactionResolvedOccurrence(id, assistant: nil, createdAt: oldTime), group: "")
        read.release()

        #expect(try await task.value)
        #expect(Set(model.interactions.keys) == [id])
        #expect(model.interactions[id]?.createdAtWire == newTime)
    }

    @Test func aSnapshotFromBeforeDisconnectCannotChangeTheCurrentCards() async throws {
        let model = try app(), hub = FakeHub(), read = Held()
        hub.onAsync("GET", "/api/v1/interactions") { _ in
            await read.wait()
            return Self.cards("from-the-closed-connection")
        }
        let link = try #require(model.link(""))
        link.transportForTests = hub.client.transport
        model.replaceInteractions("", [Interaction(id: "last-known", machineID: "desk", sessionID: "s", kind: .screen)])
        let task = Task { try await model.refreshInteractions("") }
        await read.asked()
        let generation = link.live.generation
        link.live.disconnect()
        #expect(link.live.generation != generation)
        model.handle(.interaction(Interaction(id: "new-live", machineID: "desk", sessionID: "s", kind: .screen)), group: "")
        read.release()

        #expect(try await !task.value)
        #expect(Set(model.interactions.keys) == ["last-known", "new-live"])
        hub.onAsync("GET", "/api/v1/interactions") { _ in Self.cards() }
        #expect(try await model.refreshInteractions(""))
        #expect(model.interactions.isEmpty)
    }

    @MainActor private final class Held {
        private let sent = AsyncStream<Void>.makeStream()
        private let go = AsyncStream<Void>.makeStream()
        func wait() async {
            sent.continuation.finish()
            for await _ in go.stream {}
        }
        func asked() async { for await _ in sent.stream {} }
        func release() { go.continuation.finish() }
    }

}
