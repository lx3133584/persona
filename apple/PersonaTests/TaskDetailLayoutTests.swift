import Foundation
import PersonaWire
import SwiftUI
import TasksKernel
import Testing
import UIKit
@testable import Persona

/// The two pages a task opens on, drawn whole in a window and read through the same accessibility tree as the UI tests:
/// `CoreTaskDetailView` (the Tasks page's) and `TodoDetailView` (a chat's). Each says the task's title once, has the
/// linked Agents right under the notes, and takes one line for "nothing decided yet".
@Suite(.serialized) @MainActor
struct TaskDetailLayoutTests {
    private static let title = "Collect the release screenshots"
    private static let notes = "Ten pages, light and dark."
    private static let agent = "Screenshot Agent"
    private static let id = "layout-task"

    enum Page: String, CaseIterable, Sendable { case tasksPage, fromChat }

    @Test(arguments: Page.allCases) func theTitleIsSaidOnce(_ page: Page) async throws {
        let drawn = try await elements(page)
        let said = drawn.filter { $0.label == Self.title || $0.value == Self.title }
        #expect(said.count == 1, "\(page): the title is on the page \(said.count) times: \(said.map { ($0.label, $0.value, $0.frame) })")
    }

    @Test(arguments: Page.allCases) func theLinkedAgentsAreRightUnderTheNotes(_ page: Page) async throws {
        let drawn = try await elements(page)
        let notes = try #require(drawn.first { $0.label.contains(Self.notes) }, "no notes: \(drawn.map(\.label))")
        let agent = try #require(drawn.first { $0.label.contains(Self.agent) }, "no linked Agent: \(drawn.map(\.label))")
        let decisions = try #require(drawn.first { $0.id == "todo.decisions.add" }, "no Decisions: \(drawn.map(\.label))")
        #expect(notes.frame.maxY <= agent.frame.minY, "\(page): the Agent is above the notes")
        #expect(agent.frame.maxY <= decisions.frame.minY, "\(page): the Agent is under Decisions")
    }

    /// Both pages show the same section; here it has read a hub with no decisions.
    @Test(arguments: [375, 402]) func nothingDecidedYetTakesOneLine(_ width: Int) async throws {
        let hub = FakeHub()
        for route in ["todos", "tasks"] { hub.on("GET", "/api/v1/\(route)/\(Self.id)/decisions", json: #"{"decisions":[]}"#) }
        let decisions = TodoDecisionsModel(deps: .init(api: { hub.client }, report: { _ in }, toast: { _ in }))
        decisions.select(Self.id)
        await decisions.load()
        try #require(decisions.all?.isEmpty == true, "the decisions never came")
        let todo = try JSONDecoder().decode(TodoItem.self, from: Data(#"{"id":"\#(Self.id)","title":"\#(Self.title)"}"#.utf8))
        let section = List { TodoDecisionsSection(todo: todo, lookup: TodosLogic.makeSessionLookup([]), decisions: decisions) }
        // The row on the phone is as tall as in a window where the words surely take one line.
        var heights: [CGFloat] = []
        for wide in [CGFloat(width), 1200] {
            let drawn = try await drawn(section, width: wide) { $0.contains { $0.id == "todo.decisions.empty" } }
            heights.append(try #require(drawn.first { $0.id == "todo.decisions.empty" }, "no words: \(drawn.map(\.label))").frame.height)
        }
        #expect(heights[0] == heights[1], "\(heights[0]) pt high, one line is \(heights[1])")
        // The other languages' words are as short: the row of a 375 pt wide phone is about 295 pt.
        for language in ["en", "ja", "zh-Hans"] {
            let path = try #require(Bundle.main.path(forResource: language, ofType: "lproj"))
            let words = try #require(Bundle(path: path)).localizedString(forKey: "Answers to agents are saved here.", value: "", table: nil)
            let size = (words as NSString).size(withAttributes: [.font: UIFont.preferredFont(forTextStyle: .subheadline, compatibleWith: UITraitCollection(preferredContentSizeCategory: .large))])
            #expect(!words.isEmpty && size.width <= 295, "\(language): “\(words)” is \(size.width) pt wide")
        }
    }

    // MARK: - Helpers

    /// The page's elements once its linked Agent and its Decisions are drawn.
    private func elements(_ page: Page) async throws -> [RuntimeCLI.Element] {
        let model = AppModel.shared, store = TodoStore.shared, before = model.apiForTests
        let hub = FakeHub()
        let agents = #"[{"machine_id":"layout-mac","session_id":"layout-agent","title":"\#(Self.agent)","linked_at":"2026-12-05T09:30:00Z"}]"#
        hub.on("GET", "/api/v1/todos", json: #"""
        {"todos":[{"id":"\#(Self.id)","title":"\#(Self.title)","notes":"\#(Self.notes)","created_at":"2026-12-05T09:00:00Z",
                   "updated_at":"2026-12-05T10:00:00Z","agents":\#(agents)}]}
        """#)
        model.apiForTests = hub.client
        await store.refresh(api: hub.client)
        defer {
            model.apiForTests = before
            store.forget()
        }
        try #require(store.todo(id: Self.id) != nil)

        let session = await session(agents)
        let root = NavigationStack {
            switch page {
            case .tasksPage: CoreTaskDetailView(address: TaskAddress(manager: TaskManagerID("assistant"), id: TaskID(Self.id)), session: session)
            case .fromChat: TodoDetailView(todoID: Self.id)
            }
        }
        let all = try await drawn(root, width: 402) { all in
            all.contains { $0.id == "todo.decisions.add" } && all.contains { $0.label.contains(Self.agent) }
        }
        #expect(all.contains { $0.id == "todo.decisions.add" }, "\(page): not drawn: \(all.map { ($0.id, $0.label) })")
        return all
    }

    /// The view's elements once they are `ready` (or a while has passed). The window is taller than the phone's, so that
    /// every row of a list is drawn.
    private func drawn(_ view: some View, width: CGFloat, ready: ([RuntimeCLI.Element]) -> Bool) async throws -> [RuntimeCLI.Element] {
        try automation(true)
        defer { try? automation(false) }
        let scene = try #require(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first)
        let window = UIWindow(windowScene: scene)
        defer {
            window.isHidden = true
            window.rootViewController = nil
        }
        window.frame = CGRect(x: 0, y: 0, width: width, height: 1800)
        window.windowLevel = .alert + 1
        window.rootViewController = UIHostingController(rootView: view.environment(AppModel.shared)
            .environment(\.tabIsActive, true).environment(\.dynamicTypeSize, .large))
        window.makeKeyAndVisible()
        var drawn: [RuntimeCLI.Element] = []
        for _ in 0..<100 {
            window.layoutIfNeeded()
            try await Task.sleep(for: .milliseconds(50))
            drawn = RuntimeCLI.allElements().filter { RuntimeCLI.view(of: $0.object)?.isDescendant(of: window) == true }
            if ready(drawn) { break }
        }
        return drawn
    }

    /// The Tasks page's store with this one task, answered in memory.
    private func session(_ agents: String) async -> TasksKernelSession {
        let row = #""id":"\#(Self.id)","manager":"assistant","title":"\#(Self.title)","phase":"working","updated_at":"2026-12-05T10:00:00Z""#
        let answers = [
            "/api/v1/managers": #"{"default":"assistant","managers":[{"id":"assistant","online":true,"tasks_contracts_v1":true,"tasks_write_routes_v1":true}]}"#,
            "/api/v1/tasks": #"{"tasks":[{\#(row)}],"counts":{"open":1,"closed":0,"needs_you":0}}"#,
            "/api/v1/tasks/\(Self.id)": #"""
            {"task":{\#(row),"notes":"\#(Self.notes)","created_at":"2026-12-05T09:00:00Z","quiet":false,"agents":\#(agents)},
             "criteria":[],"rounds":[],"decisions":[]}
            """#,
        ]
        let hub = URL(string: "https://hub.example")!
        let session = TasksKernelSession()
        session.configure(.init(makeTransport: { _ in TaskTransport(baseURL: hub) { request in
            let url = request.url ?? hub, answer = answers[url.path]
            let response = HTTPURLResponse(url: url, statusCode: answer == nil ? 404 : 200, httpVersion: nil,
                                           headerFields: ["X-Persona-Tasks-Revision": "rev-1"])!
            return (Data((answer ?? #"{"code":"not_found"}"#).utf8), response)
        } }, toast: { _ in }))
        await session.activate(scopeKey: TasksKernelScopeKey(group: "", hubURL: hub.absoluteString, tokenFingerprint: "tok-1",
                                                             scope: .manager(TaskManagerID("assistant"))),
                               helloFeatures: ["tasks_contracts_v1", "tasks_write_routes_v1"])
        return session
    }

    private func automation(_ on: Bool) throws {
        let handle = try #require(dlopen("/usr/lib/libAccessibility.dylib", RTLD_NOW))
        let set = try #require(dlsym(handle, "_AXSSetAutomationEnabled"))
        typealias Enable = @convention(c) (Int32) -> Void
        unsafeBitCast(set, to: Enable.self)(on ? 1 : 0)
    }
}
