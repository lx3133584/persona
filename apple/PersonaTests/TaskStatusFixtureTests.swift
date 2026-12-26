import Foundation
import Testing
@testable import Persona
import PersonaWire

/// Replays spec/fixtures/task-status/cases.json, which the hub (`TestTheTaskStatusCases`) and the web's Tasks page
/// (status.fixture.test.ts) replay too: the tray over the composer, its subtasks and the to-do's page, which have the
/// to-do as the lists carry it, say the status the Tasks pages are sent, in the web's words.
@MainActor struct TaskStatusFixtureTests {
    private struct Fixture: Decodable { var cases: [Case], clients: [Case] }

    private struct Case: Decodable {
        struct Viewed: Decodable { var view: TodoSummary? }
        struct Status: Decodable {
            var phase: CoreTaskPhase
            var idle: CoreTaskIdleReason?
        }
        private enum CodingKeys: String, CodingKey { case name, todo, sessions, status, words }
        var name: String
        var todo: TodoItem
        var view: TodoSummary?
        var sessions: [Session]
        var status: Status
        var words: [String: String]

        init(from decoder: Decoder) throws {
            let c = try decoder.container(keyedBy: CodingKeys.self)
            name = try c.decode(String.self, forKey: .name)
            todo = try c.decode(TodoItem.self, forKey: .todo)
            view = try c.decode(Viewed.self, forKey: .todo).view
            sessions = try c.decodeIfPresent([Session].self, forKey: .sessions) ?? []
            status = try c.decode(Status.self, forKey: .status)
            words = try c.decode([String: String].self, forKey: .words)
        }

        /// As the tray's row, a subtask under it and the to-do's page come to it.
        var said: CoreTaskStatus? { CoreTaskStatus(todo) }

        /// The to-do as a subtask of `parent`.
        func child(of parent: String) -> TodoItem {
            var child = todo
            child.partOf = parent
            return child
        }

        /// As the Tasks pages have it.
        var page: CoreTaskStatus {
            CoreTaskStatus(TaskSummary(phase: status.phase, idle: status.idle.map { CoreTaskIdle(reason: $0) }))
        }
    }

    private static let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()

    /// What the hub sends, then what only a newer one does.
    private static func cases() throws -> [Case] {
        let data = try Data(contentsOf: repo.appending(path: "spec/fixtures/task-status/cases.json"))
        let fixture = try JSON.decoder.decode(Fixture.self, from: data)
        #expect(!fixture.clients.isEmpty)
        return fixture.cases + fixture.clients
    }

    /// The catalog keys of every word `CoreTaskStatus.title` can say.
    private static let keys = [
        "Working [State Names]", "Task Waiting [State Names]", "Needs You [State Names]", "Awaiting review", "Done [State Names]",
        "Cancelled [State Names]", "Queued [State Names]", "Didn't start [State Names]", "Follow-Up [State Names]",
        "Nobody is working on this", "Computer offline [State Names]", "Task Not Started [State Names]", "Unknown [State Names]",
    ]

    private static func words(_ language: String) throws -> [String] {
        let path = try #require(Bundle.main.path(forResource: language, ofType: "lproj"), "no \(language) strings")
        let bundle = try #require(Bundle(path: path))
        return keys.map { bundle.localizedString(forKey: $0, value: "no \($0)", table: nil) }
    }

    @Test func theAppHasTheStatusTheHubSends() throws {
        let cases = try Self.cases()
        #expect(cases.count >= 36)
        for c in cases {
            #expect(c.said == c.page, "\(c.name)")
            guard !c.todo.isCancelled else { continue } // no step of its parent's any more
            #expect(RowSteps(todo: TodoItem(id: "t", title: "t", agents: []), lead: nil, children: [c.child(of: "t")], state: { _ in .failed })
                .subtasks.map(\.label) == [c.page.title], "\(c.name), as a subtask")
        }
    }

    /// The row is a subtask's when one leads it: the hub's own two answers for one parent are apart, and the app says
    /// the task's.
    @Test func aSubtaskNeverSpeaksForItsParent() throws {
        let led = try Self.cases().filter { $0.view?.line?.args?["step"] != nil }
        #expect(led.count >= 7 && led.contains { $0.todo.wait?.step != nil })
        for c in led {
            #expect(c.view?.phase.rawValue != c.status.phase.rawValue, "\(c.name): nothing to tell apart")
            #expect(c.said == c.page, "\(c.name)")
        }
    }

    /// A hub from before `task_phase`: the app works out no status in its place. A row says what the task's Agents are at.
    @Test func anOlderHubsRowSaysWhatItsAgentsAreAt() throws {
        for c in try Self.cases() {
            var old = c
            (old.todo.taskPhase, old.todo.taskIdle) = (nil, nil)
            #expect(old.said == nil, "\(c.name)")
            guard !c.todo.isCancelled else { continue }
            #expect(RowSteps(todo: TodoItem(id: "t", title: "t", agents: []), lead: nil, children: [old.child(of: "t")], state: { _ in .waiting })
                .subtasks.map(\.label) == [TaskState.waiting.label], "\(c.name), as a subtask")
        }
        let todo = TodoItem(id: "t", title: "t", agents: [])
        func word(_ status: AssistantEntries.Status, _ todo: TodoItem, starting: Bool = false) -> String {
            AssistantEntries.agentsWord(todo, status, lead: nil, starting: starting, now: .now)
        }
        #expect(word(.interrupted, todo) == "已打断")
        #expect(word(.usageLimit, todo) == "用量上限")
        #expect(word(.notStarted, todo) == TaskState.notStarted.todoLabel && word(.notStarted, todo, starting: true) == TaskState.notStarted.label)
        for status in [AssistantEntries.Status.needsYou, .working, .waiting, .failed, .unread, .followUp, .done] {
            #expect(word(status, todo) == status.taskState.label)
        }
        // The mark follows the hub's word only when there is one.
        #expect(AssistantEntries.markStatus(todo, .notStarted, hub: nil) == .notStarted)
        #expect(AssistantEntries.markStatus(todo, .notStarted, hub: CoreTaskStatus(phase: .working)) == .working)
    }

    /// A write's reply is the to-do without what the list works out: the status stays until the next read, but not across
    /// the close or the reopening the reply says.
    @Test func aWriteReplyKeepsTheStatusItDoesNotChange() throws {
        var listed = TodoItem(id: "t", title: "t", agents: [])
        (listed.taskPhase, listed.taskIdle) = (.idle, .stopped)
        var renamed = TodoItem(id: "t", title: "u", agents: [])
        renamed.keepListClassification(from: listed)
        #expect(CoreTaskStatus(renamed) == CoreTaskStatus(phase: .idle, idle: .stopped))
        var closed = TodoItem(id: "t", title: "t", doneAt: .now, agents: [])
        closed.keepListClassification(from: listed)
        #expect(CoreTaskStatus(closed) == nil)
        var said = TodoItem(id: "t", title: "t", agents: [])
        said.taskPhase = .working
        said.keepListClassification(from: listed)
        #expect(CoreTaskStatus(said) == CoreTaskStatus(phase: .working), "the reply's own status, its idle reason with it")
    }

    @Test func theAppSaysTheWebsWords() throws {
        let here = try Self.words("zh-Hans") // the language this scheme runs in
        for c in try Self.cases() {
            #expect(c.said?.title == c.words["zh-Hans"], "\(c.name), the to-do")
            #expect(TasksKernelFormat.statusTitle(TaskSummary(phase: c.status.phase, idle: c.status.idle.map { CoreTaskIdle(reason: $0) }))
                == c.words["zh-Hans"], "\(c.name), the Tasks page")
            let at = try #require(here.firstIndex(of: c.page.title), "\(c.name): \(c.page.title) is no key's above")
            for language in ["en", "ja"] {
                // Japanese is left out where the web's pages have two words for one state.
                guard let word = c.words[language] else { continue }
                // The web writes a state in sentence case, the apps' names are titles.
                #expect(try Self.words(language)[at].lowercased() == word.lowercased(), "\(c.name), \(language)")
            }
        }
    }
}
