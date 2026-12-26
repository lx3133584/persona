import Foundation
import SwiftUI
import Testing
@testable import Persona
import PersonaWire

/// Codex's speeds: every case of spec/fixtures/session-speed/cases.json, which the web runs too
/// (`web/src/lib/session-speed.test.ts`, `web/src/views/chat/AssistantModelPill.test.tsx`).
@MainActor struct SessionSpeedTests {
    private struct Fixture: Decodable {
        let `switch`: [Switch]
        let start: [Start]
        let models: [String: LauncherModels]
        let conversations: [Conversation]
    }

    private struct Switch: Decodable {
        let name: String
        let tiers: [SessionServiceTier]
        let service_tier: String
        /// Each a speed and the tier it sends, in the menu's order.
        let options: [[String]]
        let selected: String
    }

    private struct Start: Decodable {
        let name: String
        let tiers: [SessionServiceTier]
        let options: [[String]]
    }

    private struct Conversation: Decodable {
        struct Step: Decodable { let pick: String; var launcher, model, value: String? }
        struct Sent: Decodable, Equatable { let launcher, model, effort, service_tier: String }
        let name: String
        let `default`: LauncherDefault
        let steps: [Step]
        let offered: [String]
        let expected: Sent
    }

    private static func fixture() throws -> Fixture {
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().appending(path: "spec/fixtures/session-speed/cases.json")
        return try JSONDecoder().decode(Fixture.self, from: Data(contentsOf: url))
    }

    private static func bodies(_ hub: FakeHub, _ path: String) throws -> [[String: Any]] {
        try hub.sent("POST", path).map { try #require(try JSONSerialization.jsonObject(with: $0.body ?? Data()) as? [String: Any]) }
    }

    /// The running conversation's Speed menu: its choices, what each sends, and the one checked.
    @Test func everySwitch() throws {
        let cases = try Self.fixture().switch
        #expect(cases.count >= 10)
        for c in cases {
            var session = try JSON.decoder.decode(Session.self, from: Data(#"{"machine_id":"box","session_id":"s1","status":"idle","state":"idle","assistant":true,"agent":"codex"}"#.utf8))
            session.serviceTiers = c.tiers
            session.serviceTier = c.service_tier.isEmpty ? nil : c.service_tier
            let options = SessionModes.speedOptions(session, mainConversation: true)
            #expect(options.map { [$0.id, $0.tier] } == c.options, "\(c.name)")
            #expect(session.serviceTier.map(SessionSpeed.id) ?? "" == c.selected, "\(c.name)")
            #expect(options.allSatisfy { !$0.title.isEmpty }, "\(c.name)")
        }
    }

    @Test func everyStart() throws {
        for c in try Self.fixture().start {
            let model = AgentModel(id: "gpt", name: "GPT", serviceTiers: c.tiers)
            #expect(SessionSpeed.startChoices(model).map { [$0.id, $0.tier] } == c.options, "\(c.name)")
            #expect(SessionSpeed.agentStartChoices(model).map { [$0.id, $0.tier] } == c.options.filter { $0[0] != "standard" },
                    "\(c.name): New Agent offers the faster ones alone, as a computer refuses a start that names Standard")
        }
    }

    /// A new Persona conversation from its page: what the menu offers after each case's picks, and the request it sends.
    @Test func everyConversation() async throws {
        let fixture = try Self.fixture()
        let box = MachineRef(group: "", id: "box")
        for c in fixture.conversations {
            let hub = FakeHub()
            for (name, list) in fixture.models { hub.on("GET", "/api/v1/machines/box/launchers/\(name)/models") { _ in try JSONEncoder().encode(list) } }
            hub.on("POST", "/api/v1/assistant/conversations", json: #"{"session":{"machine_id":"box","session_id":"new","title":"","status":"idle","state":"idle","assistant":true}}"#)
            let launchers = try JSON.decoder.decode([Launcher].self, from: Data(#"[{"name":"claude","agent":"claude"},{"name":"codex","agent":"codex","agent_type":"codex"}]"#.utf8))
            let cache = AssistantStarterCache()
            let starter = AssistantStarterModels(deps: .init(launchers: { _, _, _ in .init(launchers: launchers, default: c.default, unavailable: nil) },
                                                             api: { _ in hub.client }, cache: cache))
            let picks = AssistantStarterPicks()
            let modes = StarterComposer.ShellModes(launcher: picks.launcherBinding, launcherModel: picks.modelBinding, mode: .constant(""),
                                                   effort: picks.effortBinding(in: nil), speed: picks.speedBinding(in: nil))
            var source: String { AssistantStarterModels.source(box, launcher: picks.launcher, model: picks.model, fallback: "claude") }
            #expect(await starter.load(box, launcher: nil, fallback: "claude"), "\(c.name)")
            for step in c.steps {
                switch step.pick {
                case "model":
                    let runs = picks.launcher ?? c.default.launcher
                    modes.choose(launcher: step.launcher, model: step.model, keepsLauncher: step.launcher == runs)
                    #expect(await starter.load(box, launcher: picks.launcher, model: picks.model, fallback: "claude"), "\(c.name)")
                case "effort":
                    let effort = try #require(step.value)
                    #expect(starter.options(for: source).contains { $0.id == effort }, "\(c.name)")
                    modes.effort = effort
                case "speed":
                    modes.speed = try #require(starter.speeds(for: source).first { $0.id == step.value }, "\(c.name)").tier
                default: Issue.record("unknown pick \(step.pick)")
                }
            }
            #expect(starter.speeds(for: source).map(\.id) == c.offered, "\(c.name)")
            let pick = AssistantStarterChoice.request(launcher: picks.launcher, model: picks.model)
            func choice(takesSpeed: Bool) -> FailedStart.Choice {
                picks.oneStart(.init(launcher: pick.launcher, model: pick.model, permissionMode: nil, main: true), space: nil,
                               takesSpeed: takesSpeed, source: source, fallback: "claude", cache: cache)
            }
            #expect(choice(takesSpeed: false).serviceTier == nil && choice(takesSpeed: false).launcher == pick.launcher,
                    "\(c.name): a hub or manager without start speeds is told none, and nothing else changes")
            let first = choice(takesSpeed: true)
            for start in [
                { _ = try await AssistantStarts().typed(api: hub.client, receipts: false, text: "Hi", images: [], choice: first, space: nil, op: UUID()) },
                { _ = try await StarterCall.start(api: hub.client, choice: first, receipts: false) },
            ] as [() async throws -> Void] {
                try await start()
                let sent = try #require(Self.bodies(hub, "/api/v1/assistant/conversations").last, "\(c.name)")
                let field = { (name: String) in sent[name] as? String ?? "" }
                #expect(Conversation.Sent(launcher: field("launcher"), model: field("model"), effort: field("effort"),
                                          service_tier: field("service_tier")) == c.expected, "\(c.name)")
            }
            picks.dropOneStart()
            #expect(picks.effort == nil && picks.speed == nil, "\(c.name): both are for one start")
        }
    }

    /// The speed belongs to the page it was picked on, and a message sent again keeps the one it went with.
    @Test func aSpeedIsItsPagesAndItsMessages() throws {
        let picks = AssistantStarterPicks()
        picks.speedBinding(in: "health").wrappedValue = "priority"
        #expect(picks.speedBinding(in: nil).wrappedValue == nil && picks.speedBinding(in: "health").wrappedValue == "priority")
        picks.speedBinding(in: nil).wrappedValue = nil
        #expect(picks.speed?.tier == "priority", "none picked on one page leaves another's")

        let choice = FailedStart.Choice(launcher: "codex", model: "gpt", effort: "high", permissionMode: nil, serviceTier: "priority", main: false)
        #expect(try JSONDecoder().decode(FailedStart.Choice.self, from: JSONEncoder().encode(choice)) == choice)
        let older = try JSONDecoder().decode(FailedStart.Choice.self, from: Data(#"{"launcher":"codex","main":false}"#.utf8))
        #expect(older.serviceTier == nil && older.effort == nil, "kept by an app from before speeds")
    }

    /// What New Agent sends to the computer, by name.
    @Test func newAgentsStartNamesItsSpeed() async throws {
        let hub = FakeHub()
        hub.on("POST", "/api/v1/sessions", json: #"{"session":{"machine_id":"box","session_id":"new","title":"","status":"idle","state":"idle"}}"#)
        _ = try await hub.client.start(.init(machineID: "box", cwd: "/a", launcher: "codex", prompt: "Hi", effort: "high", serviceTier: "priority"))
        _ = try await hub.client.start(.init(machineID: "box", cwd: "/a", launcher: "codex", prompt: "Hi"))
        let sent = try Self.bodies(hub, "/api/v1/sessions")
        #expect(sent.first?["service_tier"] as? String == "priority" && sent.first?["effort"] as? String == "high")
        #expect(sent.last?.keys.contains("service_tier") == false && sent.last?.keys.contains("effort") == false)
    }
}
