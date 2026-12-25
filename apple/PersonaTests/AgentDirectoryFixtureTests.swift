import Foundation
import PersonaWire
import Testing
@testable import Persona

/// Replays spec/fixtures/agent-directory/stopped.json through the Agents list's projection: with nothing running, every
/// grouping lists the stopped agents the web's directory lists, in its order (AgentsDirectory.fixture.test.tsx). With a
/// roster the list is the current assistant's, by the scope every page filters with (`AppModel.scoped`).
@MainActor struct AgentDirectoryFixtureTests {
    private struct Fixture: Decodable {
        struct Case: Decodable {
            var name: String
            var sessions: [Session]
            var interactions: [Interaction]?
            /// The hub's `GET /managers`, and the assistant picked.
            var roster: APIClient.ManagerList?
            var current: String?
            var listed: [String]
        }
        var cases: [Case]
    }

    private static let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
    /// Every grouping but Recently Used and By App, which list each agent whether anything runs or not.
    private static let running = ["repo", "space", "todo", "direction", "state", "machine"]

    private func session(_ id: String, state: String = "offline", updated: String = "2026-12-01T08:00:00Z") throws -> Session {
        let fields: [String: Any] = ["machine_id": "studio", "session_id": id, "title": id, "cwd": "/home/user/project",
                                    "status": state == "offline" ? "offline" : "idle", "state": state, "updated_at": updated]
        return try JSON.decoder.decode(Session.self, from: JSONSerialization.data(withJSONObject: fields))
    }

    private func pins(_ session: String) -> Pins {
        var pins = Pins()
        pins.sessions = [session]
        return pins
    }

    private func build(_ sessions: [Session], _ grouping: String, pending: [Interaction] = [], change: (inout AgentListProjection.Settings) -> Void = { _ in }) -> AgentListProjection {
        var settings = AgentListProjection.Settings()
        settings.grouping = grouping
        change(&settings)
        return AgentListProjection.build(.init(sessions: sessions, machines: [], settings: settings, cards: AgentListOrder.cards(pending)))
    }

    @Test func withNothingRunningEveryGroupingListsWhatTheWebDoes() throws {
        let data = try Data(contentsOf: Self.repo.appending(path: "spec/fixtures/agent-directory/stopped.json"))
        let cases = try JSON.decoder.decode(Fixture.self, from: data).cases
        #expect(cases.count >= 13)
        #expect(cases.contains { $0.roster.map(ManagerRoster.init)?.isMulti == true })
        for c in cases {
            let scope = AssistantScope(roster: c.roster.map(ManagerRoster.init), pick: c.current, group: "")
            let own = c.sessions.filter { scope.has($0.manager, group: $0.group) }
            for grouping in Self.running {
                let listed = build(own, grouping, pending: c.interactions ?? []).stopped.map { "\($0.machineID)/\($0.sessionID)" }
                #expect(listed == c.listed, "\(c.name), by \(grouping)")
            }
        }
    }

    @Test func anythingRunningLeavesTheGroupingAsItWas() throws {
        let stopped = try session("stopped"), running = try session("running", state: "idle")
        for grouping in Self.running {
            #expect(build([stopped, running], grouping).stopped.isEmpty, "by \(grouping)")
        }
        // Pinned, it is still an agent that runs.
        #expect(build([stopped, running], "repo") { $0.preferences[""] = .init(pins: pins("studio/running")) }.stopped.isEmpty)
    }

    @Test func aStoppedAgentIsListedOnce() throws {
        let one = try session("one"), two = try session("two", updated: "2026-12-01T07:00:00Z")
        for grouping in ["recent", "app"] {
            #expect(build([one, two], grouping).stopped.isEmpty, "by \(grouping): its own rows hold them")
        }
        let pinned = build([one, two], "repo") { $0.preferences[""] = .init(pins: pins("studio/one")) }
        #expect(pinned.pinnedAgents.map(\.sessionID) == ["one"])
        #expect(pinned.stopped.map(\.sessionID) == ["two"], "the pinned one is under Pinned")
    }

    @Test func aSearchFindsAStoppedAgentWhateverTheGrouping() throws {
        let match = try session("export"), other = try session("import")
        let found = build([match, other], "repo") { $0.query = "export" }
        #expect(found.hasSearchResults)
        #expect(found.stopped.map(\.sessionID) == ["export"], "a match was counted as a result and drawn nowhere")
    }
}
