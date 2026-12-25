import Foundation
import PersonaWire
import TasksKernel
import Testing
@testable import Persona

/// Replays spec/fixtures/task-detail/cases.json, which the web's task page (`TaskDetailView.fixture.test.tsx`) replays too:
/// which linked Agents are still there and where each stands, whether the task can be handed over, and whether the page
/// says that its question was put off. What only the app does is under it.
@MainActor struct TaskDetailFixtureTests {
    private struct Fixture: Decodable { var agents: [AgentsCase] }

    private struct AgentsCase: Decodable {
        struct Task: Decodable {
            var phase: CoreTaskPhase
            var idle: CoreTaskIdle?
            var doneAt: Date?
            var agents: [TodoItem.Agent]
            private enum CodingKeys: String, CodingKey { case phase, idle, doneAt = "done_at", agents }
        }
        struct Active: Decodable, Hashable {
            var sessionID: String
            var state: AgentState
            private enum CodingKeys: String, CodingKey { case sessionID = "session_id", state }
        }
        var name: String
        var task: Task
        var sessions: [Session]
        var cards: [Interaction]?
        var active: [Active]
        var past: [String]
        var first: String?
        var handOver: Bool
        private enum CodingKeys: String, CodingKey { case name, task, sessions, cards, active, past, first, handOver = "hand_over" }

        /// `more`: what the app knows beyond the fixture's rows, by session id.
        func linked(_ more: [String: TaskLinkedAgents.Known] = [:]) -> TaskLinkedAgents {
            TaskLinkedAgents(task.agents, closed: task.doneAt != nil) { agent in
                more[agent.sessionID] ?? sessions.first { $0.sessionID == agent.sessionID }.map { .row($0) } ?? .unread
            } cards: { session in
                // as `AppModel.interactions(for:)` keeps them
                (cards ?? []).filter { $0.sessionKey == session.key || $0.requestHomeKey == session.key }
            }
        }

        func offersHandOff(_ linked: TaskLinkedAgents) -> Bool {
            CoreTaskDetailView.offersHandOff(phase: task.phase, done: task.doneAt != nil, hasActiveAgent: linked.attended(idle: task.idle?.reason))
        }
    }

    private static func data() throws -> Data {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        return try Data(contentsOf: repo.appending(path: "spec/fixtures/task-detail/cases.json"))
    }

    private static func agents() throws -> [AgentsCase] { try JSON.decoder.decode(Fixture.self, from: data()).agents }

    private static func agents(_ name: String) throws -> AgentsCase { try #require(agents().first { $0.name == name }, "no case “\(name)”") }

    @Test func theLinkedAgentsStandAsOnTheWeb() throws {
        let cases = try Self.agents()
        #expect(cases.count > 15)
        for c in cases {
            let linked = c.linked(), active = linked.rows.filter(\.isActive)
            // The web's order, but that the ones waiting for the owner come first here
            let want = c.active.filter { $0.state == .needsYou } + c.active.filter { $0.state != .needsYou }
            #expect(active.map { row in
                guard case .active(let state) = row.standing else { return nil }
                return AgentsCase.Active(sessionID: row.agent.sessionID, state: state)
            } == want.map(Optional.some), "\(c.name)")
            #expect(linked.rows.dropFirst(active.count).map(\.agent.sessionID) == c.past, "\(c.name)")
            if want.first?.state == .needsYou { #expect(linked.rows.first?.agent.sessionID == c.first, "\(c.name): the web opens another") }
        }
    }

    @Test func handToAgentIsOfferedWhenTheWebOffersIt() throws {
        for c in try Self.agents() { #expect(c.offersHandOff(c.linked()) == c.handOver, "\(c.name)") }
    }

    @Test func aPutOffQuestionSaysSoWhenTheWebDoes() throws {
        let all = try #require(try JSONSerialization.jsonObject(with: Self.data()) as? [String: Any])
        let cases = try #require(all["later"] as? [[String: Any]])
        #expect(cases.count > 5)
        for c in cases {
            let name = try #require(c["name"] as? String), shows = try #require(c["shows"] as? Bool)
            var task = try #require(c["task"] as? [String: Any])
            task["id"] = "t1"
            task["title"] = "T"
            let todo = try JSON.decoder.decode(TodoItem.self, from: JSONSerialization.data(withJSONObject: task))
            #expect((todo.activeDecisionLater != nil) == shows, "\(name)")
        }
    }

    // MARK: - The app's own

    /// The hub says nobody is on the task, and the Agent's own row does not say that it is gone.
    @Test func anAgentThatIsGoneDoesNotStandInTheWay() throws {
        let stopped = try Self.agents("its only Agent stopped and is still linked"), id = try #require(stopped.task.agents.first?.sessionID)
        var failed = try #require(stopped.sessions.first)
        failed.view = AgentView(phase: .error, reason: .model(ReasonModel()), rank: 0)
        var archived = try #require(stopped.sessions.first)
        archived.archived = true
        for (name, known, standing) in [
            ("it stopped on a model error", TaskLinkedAgents.Known.row(failed), TaskLinkedAgents.Standing.active(.idle)),
            ("it was archived", .row(archived), .ended),
            ("the hub has no such session", .gone, .ended),
            ("it could not be read", .unread, .active(.unknown)),
        ] {
            let linked = stopped.linked([id: known])
            #expect(linked.rows.map(\.standing) == [standing], "\(name)")
            #expect(stopped.offersHandOff(linked), "\(name)")
        }
        // one the hub does not call stopped is still on the task
        let resting = try Self.agents("its Agent is at rest, seen")
        #expect(!resting.offersHandOff(resting.linked()))
        // and one at work is, whatever an older answer about the task said
        let working = try Self.agents("one works and one waits for the owner")
        #expect(working.linked().attended(idle: .stopped))
    }

    /// Show Now is offered by the task's own manager, whatever the hub says for all of them.
    @Test func itsOwnManagerSaysWhetherALaterCanBeTakenBack() throws {
        struct Cases: Decodable {
            struct Case: Decodable {
                var name: String
                var features: Set<String>
                var managers: JSONValue
                var offers: Bool
            }
            var showNow: [Case]
            private enum CodingKeys: String, CodingKey { case showNow = "show_now" }
        }
        let cases = try JSON.decoder.decode(Cases.self, from: Self.data()).showNow, manager = TaskManagerID("assistant")
        #expect(cases.count >= 5)
        for c in cases {
            let roster = try JSON.encoder.encode(JSONValue.object(["default": .string("assistant"), "managers": c.managers]))
            let discovery = TasksDiscovery(helloFeatures: c.features, roster: try JSON.decoder.decode(TaskManagerRoster.self, from: roster))
            #expect((discovery.core(for: .manager(manager)).canWrite && discovery.keepsLater(for: manager)) == c.offers, "\(c.name)")
        }
    }

    /// Show Now gives back the Later that any device pressed, with the hub's own receipt.
    @Test func showNowTakesBackALaterPressedElsewhere() async throws {
        let hub = FakeHub(), round = "2026-12-25T09:30:00.123456789Z", path = "/api/v1/todos/t1/decision-later"
        let todo = try JSON.decoder.decode(TodoItem.self, from: Data(#"""
        {"id":"t1","title":"T","decision_review":{"review_at":"\#(round)"},
         "decision_later":{"round_at":"\#(round)","later_until":"2099-01-02T11:30:00Z","receipt":"later_1"}}
        """#.utf8))
        let todos = TodoStore(cachedTodos: [todo], cacheWriter: nil, hubListChanged: {}, read: { _, _ in TodosPage(list: nil) })
        defer { todos.forget() }
        let store = TasksStore(todoStore: todos, toast: { _ in })
        let later = try #require(todos.byID["t1"]?.activeDecisionLater)
        hub.on("DELETE", path) { _ in throw APIError(status: 409, message: "the decision changed") }
        #expect(await !store.showNow(todo, later: later, receipt: "later_1", api: hub.client))
        #expect(todos.byID["t1"]?.activeDecisionLater != nil, "a refused one stays put off")
        hub.on("DELETE", path, json: "{}")
        #expect(await store.showNow(todo, later: later, receipt: "later_1", api: hub.client))
        #expect(try JSONSerialization.jsonObject(with: #require(hub.sent("DELETE", path).last?.body)) as? [String: String]
            == ["round_at": round, "receipt": "later_1"])
        #expect(todos.byID["t1"]?.activeDecisionLater == nil)
        #expect(!store.decisionHidden(try #require(todos.byID["t1"])))
    }

    /// Two managers may each have a task of one id: the page has its own manager's, and Show Now goes to that one.
    @Test func aTaskOfTheSameIDElsewhereIsAnotherOne() async throws {
        let hub = FakeHub(), round = "2026-12-25T09:30:00Z", path = "/api/v1/todos/t1/decision-later"
        let row = { (manager: String) in
            #"{"id":"t1","title":"T","manager":"\#(manager)","decision_review":{"review_at":"\#(round)"},"decision_later":{"round_at":"\#(round)","later_until":"2099-01-02T11:30:00Z","receipt":"later_\#(manager)"}}"#
        }
        let both = try JSON.decoder.decode([TodoItem].self, from: Data("[\(row("home")),\(row("work"))]".utf8))
        let scope = AssistantScope(group: "", current: "home", defaultID: "home", installed: ["home", "work", "lab"])
        let todos = TodoStore(cachedTodos: both, cacheWriter: nil, hubListChanged: {},
                              managers: .init(scope: { scope }, naming: { $0 == "home" ? nil : $0 }), read: { _, _ in TodosPage(list: nil) })
        defer { todos.forget() }
        let receipt = { todos.todo(id: "t1", manager: $0)?.activeDecisionLater?.receipt }
        #expect(receipt("home") == "later_home")
        #expect(receipt("work") == "later_work")
        #expect(receipt("lab") == nil)

        hub.on("DELETE", path, json: "{}")
        for (manager, named) in [("work", "work"), ("home", nil)] {
            let todo = try #require(todos.todo(id: "t1", manager: manager)), later = try #require(todo.activeDecisionLater)
            #expect(await TasksStore(todoStore: todos, toast: { _ in }).showNow(todo, later: later, receipt: "later_\(manager)", api: hub.client))
            #expect(hub.sent("DELETE", path).last?.headers["X-Persona-Manager"] == named, "\(manager)")
            #expect(receipt(manager) == nil)
        }
        #expect(hub.sent("DELETE", path).count == 2)

        // a row that says no manager is the default's, and with one manager it is that one's
        for (one, manager, has) in [(scope, "home", true), (scope, "work", false), (nil, "home", true)] as [(AssistantScope?, String, Bool)] {
            let sole = TodoStore(cachedTodos: [TodoItem(id: "t2", title: "T")], cacheWriter: nil, hubListChanged: {},
                                 managers: .init(scope: { one }, naming: { $0 }), read: { _, _ in TodosPage(list: nil) })
            defer { sole.forget() }
            #expect((sole.todo(id: "t2", manager: manager) != nil) == has, "\(manager)")
        }
    }
}
