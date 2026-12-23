import Foundation
import Testing
@testable import Persona
import PersonaWire
import SwiftUI
import UIKit

/// Replays spec/fixtures/entries/tray/number.json, which the web replays too (assistant-tray-number-fixture.test.tsx): the
/// In Progress number over the composer is the hub's while trays arrive with the feed and as pushes, across a dropped
/// connection, a restarted hub, answers and pushes that arrive late, and a hub without trays. Only the hub is faked.
@MainActor
struct RunningTrayNumberTests {
    private struct Fixture: Decodable {
        var conversation: String
        var now: String
        var cases: [Case]
    }

    struct Case: Decodable, CustomTestStringConvertible {
        var name: String
        var todos: [TodoItem]
        var sessions: [Session]
        var steps: [Step]
        var testDescription: String { name }
    }

    struct Step: Decodable {
        struct Race: Decodable {
            var push: ConversationTray
            var answer: ConversationTray?
        }

        enum Kind { case feed(ConversationTray?), push(ConversationTray, hub: ConversationTray?), offline, reconnect(ConversationTray?), race(Race, hub: ConversationTray) }
        enum CodingKeys: String, CodingKey { case feed, push, offline, reconnect, race, hub, fails, resumed, number }
        var kind: Kind
        /// How many of the next reads the hub cannot answer.
        var fails: Int
        /// The connection that came back brought what was missed.
        var resumed: Bool
        var number: Int?

        init(from decoder: Decoder) throws {
            let c = try decoder.container(keyedBy: CodingKeys.self)
            number = try c.decodeIfPresent(Int.self, forKey: .number)
            fails = try c.decodeIfPresent(Int.self, forKey: .fails) ?? 0
            resumed = try c.decodeIfPresent(Bool.self, forKey: .resumed) ?? false
            kind = if let push = try c.decodeIfPresent(ConversationTray.self, forKey: .push) {
                // `hub`: what a read after a late push gets; the pushed tray itself where the step names none.
                .push(push, hub: c.contains(.hub) ? try c.decodeIfPresent(ConversationTray.self, forKey: .hub) : push)
            } else if let race = try c.decodeIfPresent(Race.self, forKey: .race) {
                .race(race, hub: try c.decode(ConversationTray.self, forKey: .hub))
            } else if c.contains(.reconnect) {
                .reconnect(try c.decodeIfPresent(ConversationTray.self, forKey: .reconnect))
            } else if c.contains(.feed) {
                .feed(try c.decodeIfPresent(ConversationTray.self, forKey: .feed))
            } else {
                .offline
            }
        }
    }

    private static func fixture() throws -> Fixture {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        return try JSON.decoder.decode(Fixture.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/entries/tray/number.json")))
    }

    private func object(_ tray: ConversationTray) throws -> Any { try JSONSerialization.jsonObject(with: JSONEncoder().encode(tray)) }

    /// The whole feed, as an older manager answers it, and its tail.
    @Test(arguments: [false, true])
    func everyCaseWritesTheHubsNumber(_ tail: Bool) async throws {
        let fixture = try Self.fixture()
        #expect(fixture.cases.count >= 24)
        for c in fixture.cases { try await replay(c, tail: tail, conversation: fixture.conversation, now: #require(JSON.parseDate(fixture.now))) }
    }

    /// The bar itself on screen, not the values it is made from: what its entry and its open tray's header say.
    @Test func theBarWritesTheNumberWhole() async throws {
        try automation(true)
        defer { try? automation(false) }
        let conversation = "tray-number-bar"
        let store = TasksStore.shared
        let scene = try #require(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first)
        let window = UIWindow(windowScene: scene)
        defer {
            window.isHidden = true
            window.rootViewController = nil
        }
        window.frame = CGRect(x: 0, y: 0, width: 375, height: 500)
        window.windowLevel = .alert + 1
        window.rootViewController = UIHostingController(rootView: AssistantActionBar(conversation: conversation)
            .environment(AppModel.shared).environment(\.tabIsActive, true))
        window.makeKeyAndVisible()

        /// What the element says once it says `words`, or whatever it says when it never does.
        func said(_ id: String, _ words: String) async throws -> String {
            var last = ""
            for _ in 0..<100 {
                window.layoutIfNeeded()
                last = RuntimeCLI.allElements().first {
                    $0.id == id && RuntimeCLI.view(of: $0.object)?.isDescendant(of: window) == true
                }?.label ?? ""
                if last.contains(words) { break }
                try await Task.sleep(for: .milliseconds(20))
            }
            return last
        }
        func digits(_ words: String) -> String { words.filter { $0.isNumber || $0 == "+" } }
        func tray(_ n: Int, rev: Int) throws -> ConversationTray {
            try JSON.decoder.decode(ConversationTray.self, from: Data(#"{"epoch":"bar","rev":\#(rev),"as_of":1,"entries":{"running":{"n":\#(n)}}}"#.utf8))
        }

        let title = ActionTray.running.title
        let unknown = try await said("action-bar.running", title)
        #expect(unknown.contains(title) && digits(unknown).isEmpty, "\(unknown)")
        store.received(tray: try tray(120, rev: 1), conversation: conversation)
        var entry = try await said("action-bar.running", "120")
        #expect(digits(entry) == "120", "\(entry)")
        store.trayRequest = TrayRequest(conversation: conversation, tray: .running)
        var header = try await said("action-tray.title", "120")
        #expect(header == "\(title) · 120")
        store.received(tray: try tray(1204, rev: 2), conversation: conversation)
        entry = try await said("action-bar.running", "1204")
        #expect(digits(entry) == "1204", "\(entry)")
        header = try await said("action-tray.title", "1204")
        #expect(header == "\(title) · 1204")
    }

    private func automation(_ on: Bool) throws {
        let handle = try #require(dlopen("/usr/lib/libAccessibility.dylib", RTLD_NOW))
        let set = try #require(dlsym(handle, "_AXSSetAutomationEnabled"))
        typealias Enable = @convention(c) (Int32) -> Void
        unsafeBitCast(set, to: Enable.self)(on ? 1 : 0)
    }

    /// What the hub answers, and one answer it can be made to hold back.
    @MainActor private final class Feed {
        var tray: ConversationTray?
        var held: (answer: ConversationTray?, sent: AsyncStream<Void>)?
        var fails = 0
        var asked = 0
    }

    private func replay(_ c: Case, tail: Bool, conversation: String, now: Date) async throws {
        let hub = FakeHub()
        let feed = Feed()
        hub.onAsync("GET", "/api/v1/assistant/conversations/\(conversation)/feed") { _ in
            feed.asked += 1
            var tray = feed.tray
            if let held = feed.held {
                feed.held = nil
                tray = held.answer
                for await _ in held.sent {}
            } else if feed.fails > 0 {
                feed.fails -= 1
                throw APIError(status: 503, message: "the hub is away")
            }
            var answer: [String: Any] = ["items": [], "watermark": "2026-12-23T04:00:00Z"]
            if let tray { answer["tray"] = try object(tray) }
            return try JSONSerialization.data(withJSONObject: answer)
        }
        let todoStore = TodoStore(cachedTodos: c.todos, cacheWriter: nil, hubListChanged: {})
        defer { todoStore.forget() }
        let tasks = TasksStore(todoStore: todoStore, toast: { _ in })
        tasks.trayRetryDelays = tasks.trayRetryDelays.map { _ in .zero }
        let model = AppModel()
        model.applySessions([MachineRef(group: "", id: "desk"): c.sessions])
        let views = AssistantViewsStore()
        let page = UUID()

        func read() -> Task<Void, Never>? {
            tasks.showFeed(conversation, owner: page, api: hub.client, main: false, tail: tail, refreshTodos: false)
        }
        func push(_ tray: ConversationTray) throws {
            let frame = try JSONSerialization.data(withJSONObject: ["type": "assistant_tray", "conversation": conversation, "tray": object(tray)])
            guard case .assistantTray(let to, let pushed)? = ServerEvent.decode(frame) else {
                Issue.record("\(c.name): not an assistant_tray event")
                return
            }
            tasks.received(tray: pushed, conversation: to)
        }
        /// Reads the store starts by itself end some turns later; each asks the hub, so none is left once it stays quiet.
        func settled() async {
            var asked = -1
            while asked != feed.asked {
                asked = feed.asked
                while let retry = tasks.trayRetries[conversation] { await retry.value }
                for _ in 0..<50 { await Task.yield() }
            }
        }

        for (i, step) in c.steps.enumerated() {
            feed.fails = step.fails
            let before = feed.asked
            switch step.kind {
            case .feed(let tray):
                feed.tray = tray
                await read()?.value
            case .push(let tray, let hubNow):
                feed.tray = hubNow
                try push(tray)
            case .offline: break
            case .reconnect(let tray):
                // Nobody asks for the feed here: the store does, as the app tells it the connection missed events.
                feed.tray = tray
                if step.resumed {
                    tasks.resumed()
                } else {
                    let reads = tasks.reconnected()
                    #expect(reads.count == 1, "\(c.name), step \(i + 1)")
                    for read in reads { await read.value }
                }
            case .race(let race, let hubNow):
                feed.tray = hubNow
                let (sent, answer) = AsyncStream.makeStream(of: Void.self)
                feed.held = (race.answer, sent)
                let asked = feed.asked
                let reading = read()
                while feed.asked == asked { await Task.yield() }
                try push(race.push)
                answer.finish()
                await reading?.value
            }
            await settled()
            // A hub that stays away is asked a few times more, not for ever.
            #expect(feed.asked - before < 10 && (step.fails == 0 || feed.asked - before > 1), "\(c.name), step \(i + 1): \(feed.asked - before) reads")
            let folded = AssistantActionBar.collapsedSummary(conversation, now: now, store: tasks, model: model, viewStore: views)
            let open = AssistantActionBar.content(conversation, now: now, store: tasks, model: model, viewStore: views)
            // The words drawn: the entry's digits, and the open tray's after its title.
            let digits = step.number.flatMap { $0 > 0 ? String($0) : nil }
            #expect(folded.number(.running) == step.number, "\(c.name), step \(i + 1): the entry")
            #expect(AssistantActionBar.entryText(folded.number(.running)) == digits, "\(c.name), step \(i + 1): the entry")
            #expect(AssistantActionBar.headerText(open.number(.running)) == (digits.map { " · \($0)" } ?? ""), "\(c.name), step \(i + 1): the open tray's header")
            // Without a number the work is still listed, and the entry's mark still says some is under way.
            if step.number == nil { #expect(open.running.count == c.todos.count && folded.count(.running) > 0, "\(c.name), step \(i + 1)") }
        }
    }
}
