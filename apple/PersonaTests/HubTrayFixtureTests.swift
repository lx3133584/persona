import Foundation
import Testing
@testable import Persona
import PersonaWire

/// Replays spec/fixtures/entries (cases.json, tray/cases.json and tray/drawn.json) through what the action bar draws: the
/// stores filled as the app fills them, the hub's tray over them, and `AssistantActionBar`'s own content, collapsed and
/// open. The web replays the same files (assistant-tray-drawn-fixture.test.tsx). Only the hub is faked.
@MainActor
struct HubTrayFixtureTests {
    struct Drawn: Decodable {
        var n: Int
        var rows: [String]
        /// The to-dos listed that this device has yet to read.
        var unread: [String]?
        var fresh: [String]?
        /// Everything the device is to read of these rows' cards, plans and messages.
        var reads: [String]?
    }

    private struct Entries: Decodable {
        /// cases.json keeps plain lists of ids under some of these names: only tray/drawn.json's are entries.
        private struct Maybe: Decodable {
            var drawn: Drawn?
            init(from decoder: Decoder) throws { drawn = try? Drawn(from: decoder) }
        }

        private enum CodingKeys: String, CodingKey { case tray, needs_you, running, verify, parked, review, finished, composer }
        var entries: [ActionTray: Drawn] = [:]
        var composer: [String]?
        var tray: ConversationTrayEntries?

        init(from decoder: Decoder) throws {
            let c = try decoder.container(keyedBy: CodingKeys.self)
            composer = try c.decodeIfPresent([String].self, forKey: .composer)
            tray = try c.decodeIfPresent(ConversationTrayEntries.self, forKey: .tray)
            let names: [(ActionTray, CodingKeys)] = [(.needsYou, .needs_you), (.running, .running), (.verify, .verify),
                                                     (.parked, .parked), (.review, .review), (.finished, .finished)]
            for (entry, key) in names { entries[entry] = try c.decodeIfPresent(Maybe.self, forKey: key)?.drawn }
        }
    }

    private struct Case: Decodable {
        struct Input: Decodable {
            struct View: Decodable {
                var id: String
                var view: TodoSummary?
            }

            var conversation: String
            var main: String?
            var now: String
            var todos: [TodoItem]
            var views: [View]
            var sessions: [Session]
            var interactions: [Interaction]

            private enum CodingKeys: String, CodingKey { case conversation, main, now, todos, sessions, interactions }
            init(from decoder: Decoder) throws {
                let c = try decoder.container(keyedBy: CodingKeys.self)
                conversation = try c.decode(String.self, forKey: .conversation)
                main = try c.decodeIfPresent(String.self, forKey: .main)
                now = try c.decode(String.self, forKey: .now)
                todos = try c.decode([TodoItem].self, forKey: .todos)
                views = try c.decode([View].self, forKey: .todos)
                sessions = try c.decode([Session].self, forKey: .sessions)
                interactions = try c.decode([Interaction].self, forKey: .interactions)
            }
        }

        struct Here: Decodable {
            var answered: [String]?
            /// What the hub's whole lists did not have when this device read them for the tray.
            var absent: [String]?
            /// The hub answered the read of its plans and message cards with `conversation_deleted`.
            var deleted: Bool?
        }

        var name: String
        var input: Input
        var tray: ConversationTray?
        /// What happened on this device since the tray.
        var here: Here?
        var expected: Entries
    }

    private struct Fixture: Decodable { var cases: [Case] }

    @Test(arguments: [("cases.json", 48), ("tray/cases.json", 25), ("tray/drawn.json", 21)])
    func everyCaseIsDrawnAsTheHubSortsIt(_ file: String, atLeast: Int) async throws {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let data = try Data(contentsOf: repo.appending(path: "spec/fixtures/entries/\(file)"))
        let cases = try JSON.decoder.decode(Fixture.self, from: data).cases
        // plans and feed are handed to the store as the hub sends them
        let raw = try #require((JSONSerialization.jsonObject(with: data) as? [String: Any])?["cases"] as? [[String: Any]])
        #expect(cases.count >= atLeast && cases.count == raw.count)
        for (c, raw) in zip(cases, raw) { try await replay(c, input: #require(raw["input"] as? [String: Any])) }
    }

    private func top(_ rows: [ConversationTrayRow]?) -> [String] { (rows ?? []).filter { $0.root == nil }.map(\.key.rawValue) }

    private func replay(_ c: Case, input raw: [String: Any]) async throws {
        let i = c.input, now = try #require(JSON.parseDate(i.now), "\(c.name)")
        // A case of the hub's own sort has its tray under `expected`: the tray it sends, and what is drawn of it.
        let tray = c.expected.tray.map {
            ConversationTray(epoch: ConversationTrayEpoch("fixture"), rev: 1, asOf: Int64(now.timeIntervalSince1970 * 1000), entries: $0)
        } ?? c.tray

        let hub = FakeHub()
        var answer: [String: Any] = ["items": raw["feed"] ?? [], "plans": raw["plans"] ?? [:], "watermark": i.now]
        if let tray { answer["tray"] = try JSONSerialization.jsonObject(with: JSONEncoder().encode(tray)) }
        let body = try JSONSerialization.data(withJSONObject: answer)
        hub.on("GET", "/api/v1/assistant/conversations/\(i.conversation)/feed") { _ in body }

        let views = Dictionary(uniqueKeysWithValues: i.views.compactMap { row in row.view.map { (row.id, $0) } })
        let todoStore = TodoStore(cachedTodos: [], cacheWriter: nil, hubListChanged: {}, read: { _, _ in TodosPage(list: i.todos, views: views) })
        defer { todoStore.forget() }
        await todoStore.refresh(api: hub.client)
        let model = AppModel()
        model.applySessions(Dictionary(grouping: i.sessions) { MachineRef(group: "", id: $0.machineID) })
        model.replaceInteractions("", i.interactions)
        let store = TasksStore(todoStore: todoStore, toast: { _ in }, sessionLookup: { model.session($0) }, refreshCards: { _ in true })
        let page = UUID()
        await store.showFeed(i.conversation, owner: page, api: hub.client, main: i.main == i.conversation, tail: false, refreshTodos: false)?.value
        if c.here?.deleted == true {
            hub.on("GET", "/api/v1/assistant/conversations/\(i.conversation)/feed") { _ in
                throw APIError(status: 410, message: "deleted", fields: ["code": "conversation_deleted"])
            }
        }
        for id in c.here?.answered ?? [] { model.handle(.interactionResolved(id, assistant: nil), group: "") }
        await store.readTrayContents(for: i.conversation, keys: c.here?.absent ?? [])

        // the conversation's own cards are those of its session
        let key = i.interactions.first { $0.sessionID == i.conversation }?.sessionKey
        let shown = AssistantViewsStore()
        let open = AssistantActionBar.content(i.conversation, key: key, main: i.main ?? "", now: now, store: store, model: model, viewStore: shown)
        let folded = AssistantActionBar.collapsedSummary(i.conversation, key: key, main: i.main ?? "", now: now, store: store, model: model, viewStore: shown)

        func check(_ entry: ActionTray, _ want: Drawn) {
            let ids = open.rows(entry).map { $0.id.hasPrefix("ask:") ? "card:" + $0.id.dropFirst("ask:".count) : $0.id }
            #expect(ids.filter { !open.unread.contains($0) } == want.rows, "\(c.name): \(entry.rawValue) rows")
            // a to-do is read by its id, a card, plan or message by its row's key
            let unread = want.unread ?? []
            #expect(ids.filter(open.unread.contains) == unread.map { $0.contains(":") ? $0 : "task:" + $0 }, "\(c.name): \(entry.rawValue) rows still read")
            #expect(unread.allSatisfy { $0.contains(":") ? open.toRead.contains($0) : open.missing[entry]?.contains($0) == true },
                    "\(c.name): \(entry.rawValue) read by id")
            if let reads = want.reads { #expect(open.toRead == reads, "\(c.name): \(entry.rawValue) contents to read") }
            #expect(open.count(entry) == want.n, "\(c.name): \(entry.rawValue) number")
            if entry == .finished {
                #expect(open.finished.filter(\.fresh).map(\.id) == want.fresh ?? ids, "\(c.name): new")
            } else {
                #expect(folded.count(entry) == want.n, "\(c.name): \(entry.rawValue) number, folded")
                #expect(ids.count == want.n || entry == .review, "\(c.name): \(entry.rawValue) has as many rows as its number says")
            }
        }
        if let hub = c.expected.tray {
            let entries: [(ActionTray, ConversationTrayEntry?)] = [(.needsYou, hub.needsYou), (.running, hub.running), (.verify, hub.verify),
                                                                   (.parked, hub.parked), (.review, hub.review), (.finished, hub.finished)]
            for (entry, sorted) in entries {
                check(entry, Drawn(n: sorted?.n ?? 0, rows: top(sorted?.rows),
                                   fresh: (sorted?.rows ?? []).filter { $0.fresh == true }.map(\.key.rawValue)))
            }
            #expect(open.backlog.map(\.id) == top(hub.running?.backlog), "\(c.name): backlog")
        } else {
            for (entry, want) in c.expected.entries { check(entry, want) }
        }
        if let composer = c.expected.composer {
            #expect(store.dockCards(own: [], conversation: i.conversation, model: model).map(\.id) == composer, "\(c.name): over the composer")
        }
    }
}
