import Foundation
import PersonaWire
import PersonalTodos
import SwiftUI
import TasksKernel
import Testing
import UIKit
@testable import Persona

/// The two pages a task opens on, drawn whole in a window and read through the same accessibility tree as the UI tests:
/// `CoreTaskDetailView` (the Tasks page's) and `TodoDetailView` (a chat's). Each says the task's title once, has the
/// linked Agents right under the notes, takes one line for "nothing decided yet", and opens the form that records or
/// revises a decision. Each linked Agent says where it stands and opens its conversation, and a question put off says so
/// and comes back. A personal to-do's page says its title once too.
@Suite(.serialized) @MainActor
struct TaskDetailLayoutTests {
    private static let title = "Collect the release screenshots"
    private static let notes = "Ten pages, light and dark."
    private static let agent = "Screenshot Agent"
    private static let id = "layout-task"
    /// How often the Tasks page's detail was read.
    private static var detailReads = 0

    enum Page: String, CaseIterable, Sendable {
        case tasksPage, fromChat

        /// A linked Agent's row.
        func agent(_ id: String) -> String { (self == .tasksPage ? "tasksKernel.core.detail.agent." : "todo.agent.") + id }
    }

    /// The hub a page is drawn over: its task's linked Agents, and what it knows of their sessions.
    @MainActor private struct Hub {
        var agents: [(id: String, title: String)] = [("layout-agent", TaskDetailLayoutTests.agent)]
        /// By session id: the row's fields but for its names. An Agent without one is not on the hub any more.
        var sessions: [String: String] = [:]
        /// Decisions (JSON objects), and the to-do's further fields.
        var decisions = "", more = ""
        var idle: String?
        var features: [String] = []
        /// Whether the task's manager keeps Later.
        var keepsLater = false

        var linked: String {
            "[" + agents.map { #"{"machine_id":"layout-mac","session_id":"\#($0.id)","title":"\#($0.title)","linked_at":"2026-12-05T09:30:00Z"}"# }.joined(separator: ",") + "]"
        }

        /// The answer to the to-do lists' read.
        func todos(_ more: String) -> String {
            #"""
            {"todos":[{"id":"\#(TaskDetailLayoutTests.id)","title":"\#(TaskDetailLayoutTests.title)","notes":"\#(TaskDetailLayoutTests.notes)",
                       "created_at":"2026-12-05T09:00:00Z","updated_at":"2026-12-05T10:00:00Z","agents":\#(linked)\#(more.isEmpty ? "" : "," + more)}]}
            """#
        }
    }

    @Test(arguments: Page.allCases) func theTitleIsSaidOnce(_ page: Page) async throws {
        let drawn = try await elements(page)
        let said = drawn.filter { $0.label == Self.title || $0.value == Self.title }
        #expect(said.count == 1, "\(page): the title is on the page \(said.count) times: \(said.map { ($0.label, $0.value, $0.frame) })")
    }

    @Test func aPersonalToDosTitleIsSaidOnce() async throws {
        let session = await session("[]"), item = PersonalTodoID(Self.id)
        let store = try #require(session.personalStore, "no personal to-dos")
        let root = NavigationStack { PersonalTodoDetailView(itemID: item, store: store, session: session) }
        let drawn = try await drawn(root, width: 402) { $0.contains { $0.label == Self.notes } }
        #expect(drawn.contains { $0.label == Self.notes }, "not drawn: \(drawn.map { ($0.id, $0.label) })")
        let said = drawn.filter { $0.label == Self.title }
        #expect(said.count == 1, "the title is on the page \(said.count) times: \(said.map { ($0.label, $0.frame) })")
    }

    /// Add with nothing decided yet, and Revise on a decision: pressed, filled in and saved, on both pages.
    @Test(arguments: Page.allCases, [false, true]) func theDecisionFormOpensAndSaves(_ page: Page, revising: Bool) async throws {
        let was = #"{"id":"d1","question":"Which look first?","choice":"Light","source":"manual","created_at":"2026-12-05T09:30:00Z"}"#
        let button = revising ? "Revise" : "Add", revise = String(localized: "Revise [Todo Decisions]")
        try await opened(page, on: Hub(decisions: revising ? was : "")) { window, hub in
            let path = "/api/v1/todos/\(Self.id)/decisions"
            hub.on("POST", path) { _ in Data(#"{"decision":{"id":"d2","question":"Which look first?","choice":"Dark"}}"#.utf8) }
            // Revise by its words: its row's identifier covers its own.
            let pressed = try #require(await waited(window) { $0.first { revising ? $0.label == revise : $0.id == "todo.decisions.add" } }, "\(page): no \(button)")
            #expect(pressed.object.accessibilityActivate())
            let save = { (all: [RuntimeCLI.Element]) in all.first { $0.id == "todo.decision.save" } }
            try #require(await waited(window, save) != nil, "\(page): \(button) opens no form")

            // The form's fields, top to bottom: question (a revision has it filled in), choice, reason. Each takes its
            // words once the form has come up and the field has the focus.
            let form = try #require(window.rootViewController?.presentedViewController)
            try #require(await waited(window) { _ in form.isBeingPresented ? nil : true } == true)
            let fields = inputs(in: form.view).sorted { $0.convert($0.bounds, to: nil).minY < $1.convert($1.bounds, to: nil).minY }
            try #require(fields.count == 3, "\(fields)")
            for (field, words) in zip(fields, [revising ? "" : "Which look first?", "Dark", "Easier at night"]) where !words.isEmpty {
                try #require(await waited(window) { _ in field.isFirstResponder || field.becomeFirstResponder() ? true : nil } == true)
                (field as? any UIKeyInput)?.insertText(words)
                #expect(await waited(window) { _ in (field as? UITextView)?.text == words ? true : nil } == true, "“\(words)” isn't in the form")
            }
            let ready = try #require(await waited(window) { save($0).flatMap { $0.traits.contains(.notEnabled) ? nil : $0 } }, "Save stays off")
            #expect(ready.object.accessibilityActivate())

            #expect(await waited(window) { $0.contains { $0.id == "todo.decision.save" } ? nil : true } == true, "\(page): the form stays open")
            let sent = try #require(hub.sent("POST", path).first?.body, "\(page): nothing was saved")
            var want = ["question": "Which look first?", "choice": "Dark", "reason": "Easier at night"]
            if revising { want["supersedes_id"] = "d1" }
            #expect(try JSONSerialization.jsonObject(with: sent) as? [String: String] == want)
        }
    }

    @Test(arguments: Page.allCases) func theLinkedAgentsAreRightUnderTheNotes(_ page: Page) async throws {
        let drawn = try await elements(page)
        let notes = try #require(drawn.first { $0.label.contains(Self.notes) }, "no notes: \(drawn.map(\.label))")
        let agent = try #require(drawn.first { $0.label.contains(Self.agent) }, "no linked Agent: \(drawn.map(\.label))")
        let decisions = try #require(drawn.first { $0.id == "todo.decisions.add" }, "no Decisions: \(drawn.map(\.label))")
        #expect(notes.frame.maxY <= agent.frame.minY, "\(page): the Agent is above the notes")
        #expect(agent.frame.maxY <= decisions.frame.minY, "\(page): the Agent is under Decisions")
    }

    /// The one that waits for the owner comes first, each says where it stands, and a tap opens that one's conversation. The
    /// app's list has neither of them: they are asked for by id.
    @Test(arguments: Page.allCases) func eachLinkedAgentSaysWhereItStandsAndOpens(_ page: Page) async throws {
        var openedAgents: [SessionKey] = []
        let hub = Hub(agents: [("draft", "Draft the page"), ("check", "Check the links")], sessions: [
            "draft": #""status":"working","state":"working","view":{"phase":"working","reason":{"kind":"turn"},"rank":30}"#,
            "check": #""status":"blocked","state":"needs_you","view":{"phase":"needs_you","reason":{"kind":"cards","n":1},"rank":10}"#,
        ])
        try await opened(page, on: hub, onOpenAgent: { openedAgents.append($0) }) { window, _ in
            let words = [AgentState.needsYou.label, AgentState.working.label]
            let rows = await waited(window) { all -> [RuntimeCLI.Element]? in
                let rows = [page.agent("check"), page.agent("draft")].compactMap { id in all.first { $0.id == id } }
                guard rows.count == 2, zip(rows, words).allSatisfy({ $0.label.contains($1) }) else { return nil }
                return rows[0].frame.maxY <= rows[1].frame.minY ? rows : nil
            }
            let found = try #require(rows, "\(page): \(self.elements(in: window).map { ($0.id, $0.label, $0.frame) })")
            #expect(found.allSatisfy { $0.traits.contains(.button) })
            #expect(zip(found, words).allSatisfy { $0.label.components(separatedBy: $1).count == 2 }, "\(page): a state is said twice")
            #expect(found[0].object.accessibilityActivate())
            #expect(await waited(window) { _ in openedAgents.isEmpty ? nil : true } == true, "\(page): the row opens nothing")
            #expect(openedAgents.map(\.sessionID) == ["check"])

            // A card on a row folded under the other one: that one waits for the owner too, although the list lacks its row
            let model = AppModel.shared, group = model.hub?.group ?? ""
            let card = #"{"id":"layout-card-\#(page)","machine_id":"layout-mac","session_id":"child","folded_under":"draft","kind":"permission","title":"Bash","created_at":"2026-12-05T10:00:00Z"}"#
            model.handle(.interaction(try JSON.decoder.decode(Interaction.self, from: Data(card.utf8))), group: group)
            defer { model.handle(.interactionResolved("layout-card-\(page)", assistant: nil), group: group) }
            let asks = await waited(window) { all in all.contains { $0.id == page.agent("draft") && $0.label.contains(words[0]) } ? true : nil }
            #expect(asks == true, "\(page): \(self.elements(in: window).map { ($0.id, $0.label) })")
        }
    }

    /// Nobody works on the task any more and its Agent is still linked: one that stopped, one that ended on an error, one
    /// the hub no longer has. With one at work there is no second way to hand it over.
    @Test(arguments: [
        ("its Agent stopped", #""status":"offline","state":"offline","view":{"phase":"idle","reason":{"kind":"not_running"},"rank":42}"#, "stopped", true),
        ("it stopped on an error", #""status":"offline","state":"offline","turn_error":"400","view":{"phase":"error","reason":{"kind":"model"},"rank":0}"#, "stopped", true),
        ("the hub has it no more", "", "stopped", true),
        ("its Agent works", #""status":"working","state":"working","view":{"phase":"working","reason":{"kind":"turn"},"rank":30}"#, "", false),
    ]) func aTaskNobodyIsOnCanBeHandedOver(_ name: String, session: String, idle: String, offered: Bool) async throws {
        let hub = Hub(agents: [("draft", "Draft the page")], sessions: session.isEmpty ? [:] : ["draft": session], idle: idle.isEmpty ? nil : idle)
        try await opened(.tasksPage, on: hub) { window, api in
            _ = await waited(window) { all in all.contains { $0.id == Page.tasksPage.agent("draft") } ? true : nil }
            // once its session was asked for by id, and the answer drawn
            _ = await waited(window) { _ in api.requests.contains { $0.path == "/api/v1/sessions" && $0.query["session_id"] == "draft" } ? true : nil }
            let settled = await waited(window) { all in
                all.contains { $0.id == "tasksKernel.core.detail.handToAgent" } == offered && all.contains { $0.id == "tasksKernel.core.detail.toggleDone" } ? true : nil
            }
            #expect(settled == true, "\(name): \(self.elements(in: window).map { ($0.id, $0.label) })")
        }
    }

    /// Later pressed on another device: the page says when the question shows again, not the question, and Show Now takes it
    /// back on every device. The Tasks page goes by the task's own manager, as the hub does not say it for all of them here.
    @Test(arguments: Page.allCases) func aPutOffQuestionSaysSoAndComesBack(_ page: Page) async throws {
        let round = "2026-12-25T09:30:00Z", path = "/api/v1/todos/\(Self.id)/decision-later"
        let asked = #""ask":{"outcome":"decide","verdict":"Which look first?","question":"Which look first?","asked_at":"\#(round)"}"#
        let later = #","decision_later":{"round_at":"\#(round)","later_until":"2099-01-02T11:30:00Z","receipt":"later_1"}"#
        let hub = Hub(agents: [("draft", Self.agent)], more: asked + later, features: page == .tasksPage ? [] : [DecisionLater.feature], keepsLater: page == .tasksPage)
        try await opened(page, on: hub) { window, api in
            let notice = try #require(await waited(window) { $0.first { $0.id == "task.later.until" } },
                                      "\(page): \(self.elements(in: window).map { ($0.id, $0.label) })")
            #expect(notice.label.contains(TasksKernelFormat.shortDateTime(try #require(JSON.parseDate("2099-01-02T11:30:00Z")))))
            api.on("DELETE", path, json: "{}")
            api.on("GET", "/api/v1/todos", json: hub.todos(asked))
            let reads = Self.detailReads
            let show = try #require(self.elements(in: window).first { $0.id == "task.later.showNow" }, "\(page): no Show Now")
            #expect(show.object.accessibilityActivate())
            #expect(await waited(window) { $0.contains { $0.id.hasPrefix("task.later") } ? nil : true } == true, "\(page): still says it was put off")
            // the task's status is another one now
            if page == .tasksPage { #expect(await waited(window) { _ in Self.detailReads > reads ? true : nil } == true) }
            let sent = try #require(api.sent("DELETE", path).first?.body)
            #expect(try JSONSerialization.jsonObject(with: sent) as? [String: String] == ["round_at": round, "receipt": "later_1"])
        }
    }

    /// The hub says for all of them that they keep Later, and the task's own manager does not: the page says so, with no Show Now.
    @Test func aLaterItsManagerDoesNotTakeBackHasNoShowNow() async throws {
        let more = #""ask":{"outcome":"decide","verdict":"Q","question":"Q","asked_at":"2026-12-25T09:30:00Z"},"decision_later":{"round_at":"2026-12-25T09:30:00Z","later_until":"2099-01-02T11:30:00Z","receipt":"later_1"}"#
        try await opened(.tasksPage, on: Hub(more: more, features: [DecisionLater.feature])) { window, _ in
            #expect(await waited(window) { $0.contains { $0.id == "task.later.until" } ? true : nil } == true)
            #expect(!self.elements(in: window).contains { $0.id == "task.later.showNow" })
        }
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
        try await opened(page) { window, _ in
            let all = await waited(window) { all in
                all.contains { $0.id == "todo.decisions.add" } && all.contains { $0.label.contains(Self.agent) } ? all : nil
            }
            return try #require(all, "\(page): not drawn: \(self.elements(in: window).map { ($0.id, $0.label) })")
        }
    }

    /// `use` with the page on screen, over a hub that has the task. `onOpenAgent`: takes an Agent opened from the page.
    private func opened<T>(_ page: Page, on what: Hub = Hub(), onOpenAgent: ((SessionKey) -> Void)? = nil,
                           _ use: (UIWindow, FakeHub) async throws -> T) async throws -> T {
        let model = AppModel.shared, store = TodoStore.shared, before = model.registry
        let hub = FakeHub()
        hub.on("GET", "/api/v1/todos", json: what.todos(what.more))
        hub.on("GET", "/api/v1/todos/\(Self.id)/decisions", json: #"{"decisions":[\#(what.decisions)]}"#)
        hub.on("GET", "/api/v1/sessions") { request in
            let id = request.query["session_id"] ?? ""
            let row = what.sessions[id].map {
                #"{"machine_id":"layout-mac","session_id":"\#(id)","title":"\#(id)","cwd":"/home/user/project","agent":"claude","updated_at":"2026-12-05T10:00:00Z",\#($0)}"#
            }
            return Data(#"{"sessions":[\#(row ?? "")],"revision":"1"}"#.utf8)
        }
        // Paired with it: the decisions are read and written through the app's own hub (`AppModel.api`).
        model.linkHooksForTests = (transport: try #require(hub.client.transport), socket: { SyncSocket() })
        model.registry = HubRegistry(hubs: [PairedHub(config: hub.client.config)])
        model.buildLinks()
        model.hub?.received(HubHello(features: ["sessions_lookup"] + what.features))
        // after a read that the app began at launch, not in its place
        await store.refresh(api: hub.client, afterCurrent: true)
        defer {
            model.linkHooksForTests = nil
            model.registry = before
            model.buildLinks()
            store.forget()
        }
        try #require(store.todo(id: Self.id) != nil)

        let session = await session(what.linked, idle: what.idle, keepsLater: what.keepsLater)
        let root = NavigationStack {
            switch page {
            case .tasksPage: CoreTaskDetailView(address: TaskAddress(manager: TaskManagerID("assistant"), id: TaskID(Self.id)), session: session, onOpenAgent: onOpenAgent)
            case .fromChat: TodoDetailView(todoID: Self.id, onOpenAgent: onOpenAgent)
            }
        }
        return try await inWindow(root, width: 402) { try await use($0, hub) }
    }

    /// The view's elements once they are `ready` (or a while has passed).
    private func drawn(_ view: some View, width: CGFloat, ready: ([RuntimeCLI.Element]) -> Bool) async throws -> [RuntimeCLI.Element] {
        try await inWindow(view, width: width) { window in
            await waited(window) { ready($0) ? $0 : nil } ?? elements(in: window)
        }
    }

    /// What `find` finds among the window's elements, a sheet's over it included; nil when a while has passed without it.
    private func waited<T>(_ window: UIWindow, _ find: ([RuntimeCLI.Element]) -> T?) async -> T? {
        for _ in 0..<100 {
            window.layoutIfNeeded()
            try? await Task.sleep(for: .milliseconds(50))
            if let found = find(elements(in: window)) { return found }
        }
        return nil
    }

    private func elements(in window: UIWindow) -> [RuntimeCLI.Element] {
        RuntimeCLI.allElements().filter { RuntimeCLI.view(of: $0.object)?.isDescendant(of: window) == true }
    }

    /// The text fields and views under `view`.
    private func inputs(in view: UIView) -> [UIView] {
        view is UITextField || view is UITextView ? [view] : view.subviews.flatMap(inputs)
    }

    /// `use` with the view in a window of its own, taller than the phone's, so that every row of a list is drawn.
    private func inWindow<T>(_ view: some View, width: CGFloat, _ use: (UIWindow) async throws -> T) async throws -> T {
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
            .environment(\.tabIsActive, true).environment(\.scenePhase, .active).environment(\.dynamicTypeSize, .large))
        window.makeKeyAndVisible()
        return try await use(window)
    }

    /// The Tasks page's stores with this one task, and a personal to-do of the same words, answered in memory.
    private func session(_ agents: String, idle: String? = nil, keepsLater: Bool = false) async -> TasksKernelSession {
        let phase = idle.map { #""idle","idle":{"reason":"\#($0)"}"# } ?? #""working""#
        let row = #""id":"\#(Self.id)","manager":"assistant","title":"\#(Self.title)","phase":\#(phase),"updated_at":"2026-12-05T10:00:00Z""#
        let personal = #"{"id":"\#(Self.id)","title":"\#(Self.title)","notes":"\#(Self.notes)","created_at":"2026-12-05T09:00:00Z","updated_at":"2026-12-05T10:00:00Z"}"#
        let answers = [
            "/api/v1/managers": #"{"default":"assistant","managers":[{"id":"assistant","online":true,"tasks_contracts_v1":true,"tasks_write_routes_v1":true,"tasks_decision_later_v1":\#(keepsLater),"module_features":["modules","module.personal-todos"]}]}"#,
            "/api/v1/tasks": #"{"tasks":[{\#(row)}],"counts":{"open":1,"closed":0,"needs_you":0}}"#,
            "/api/v1/tasks/\(Self.id)": #"""
            {"task":{\#(row),"notes":"\#(Self.notes)","created_at":"2026-12-05T09:00:00Z","quiet":false,"agents":\#(agents)},
             "criteria":[],"rounds":[],"decisions":[]}
            """#,
            "/api/v1/modules/personal-todos/items": #"{"items":[\#(personal)]}"#,
            "/api/v1/modules/personal-todos/items/\(Self.id)": #"{"item":\#(personal)}"#,
        ]
        let hub = URL(string: "https://hub.example")!, detail = "/api/v1/tasks/\(Self.id)"
        let session = TasksKernelSession()
        session.configure(.init(makeTransport: { _ in TaskTransport(baseURL: hub) { request in
            let url = request.url ?? hub, answer = answers[url.path]
            if url.path == detail { await MainActor.run { Self.detailReads += 1 } }
            let response = HTTPURLResponse(url: url, statusCode: answer == nil ? 404 : 200, httpVersion: nil,
                                           headerFields: ["X-Persona-Tasks-Revision": "rev-1"])!
            return (Data((answer ?? #"{"code":"not_found"}"#).utf8), response)
        } }, toast: { _ in }))
        await session.activate(scopeKey: TasksKernelScopeKey(group: "", hubURL: hub.absoluteString, tokenFingerprint: "tok-1",
                                                             scope: .manager(TaskManagerID("assistant"))),
                               helloFeatures: ["tasks_contracts_v1", "tasks_write_routes_v1", "modules", "module.personal-todos"])
        return session
    }

    private func automation(_ on: Bool) throws {
        let handle = try #require(dlopen("/usr/lib/libAccessibility.dylib", RTLD_NOW))
        let set = try #require(dlsym(handle, "_AXSSetAutomationEnabled"))
        typealias Enable = @convention(c) (Int32) -> Void
        unsafeBitCast(set, to: Enable.self)(on ? 1 : 0)
    }
}
