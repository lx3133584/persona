import Foundation
import PersonaWire
import Testing
@testable import Persona

@MainActor
struct NavigationCountsTests {
    private let folder = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
    private static let feature = CountsViewMessage.feature
    private static let offered = HubHello(features: [feature])

    @Test func theAppSocketAdvertisesAndDecodesCounts() async throws {
        let hub = FakeHub()
        hub.on("GET", "/api/v1/managers", json: Self.roster(["assistant"]))
        let socket = SyncSocket()
        var clientFeatures: [String] = []
        socket.onReceive = { if $0["type"] as? String == "client_hello" { clientFeatures = $0["features"] as? [String] ?? [] } }
        let model = try await app([])
        model.linkHooksForTests = (transport: try #require(hub.client.transport), socket: { socket })
        model.connectOnly(.demo)

        // A socket cannot deliver a view until its own hello establishes the capability.
        let deliver = try #require(socket.deliver)
        deliver(Self.frame("assistant", agents: 9, rev: 2))
        #expect(model.agentsWaiting == nil)
        deliver(Data(#"{"type":"hello","features":["counts_view"]}"#.utf8))
        #expect(clientFeatures.contains(Self.feature))
        await model.refreshManagerRoster("")
        deliver(Self.frame("assistant", agents: 1))
        #expect(model.agentsWaiting == 1, "the view received before hello never took its revision")

        let full = LiveConnection.queryItems(EventCursor(), countsView: true).first?.value
        let other = LiveConnection.queryItems(EventCursor()).first?.value
        #expect(full?.split(separator: ",").contains(Substring(Self.feature)) == true)
        #expect(other?.split(separator: ",").contains(Substring(Self.feature)) == false)
        model.link("")?.live.disconnect()
        deliver(Self.frame("assistant", agents: 9, rev: 3))
        #expect(model.agentsWaiting == 1, "a superseded socket cannot deliver a count")
    }

    @Test func tabsIncludeOtherHubsAndTodosFollowTheCurrentAssistant() async throws {
        let primary = try paired("home")
        let other = try paired("other", group: "other")
        let model = try await app([primary, other])
        try await roster(["assistant", "work"], group: "", model: model)
        try await roster(["assistant", "work"], group: "other", model: model)
        try push(Self.frame("assistant", agents: 2, todos: 5, persona: 1), group: "", model: model)
        try push(Self.frame("work", agents: 7, todos: 9, persona: 3), group: "", model: model)
        try push(Self.frame("assistant", agents: 10, todos: 30, persona: 4), group: "other", model: model)
        #expect(model.badges == TabBadges(assistant: 5, agents: 12), "a view still on its way takes nothing from the others")
        #expect(model.todoNavigationCount == 5)

        try push(Self.frame("work", agents: 20, todos: 40, persona: 6), group: "other", model: model)
        #expect(model.badges == TabBadges(assistant: 11, agents: 32))
        model.selectAssistantManager("work")
        #expect(model.badges == TabBadges(assistant: 13, agents: 37))
        #expect(model.todoNavigationCount == 9)
        #expect(model.assistantBadges == ["assistant": 3, "work": 10], "a roster that tells no Inbox count leaves the rest")
        #expect(model.othersWaiting)
        #expect(model.appIconCount() == 53, "every paired hub's Agents and Persona cards")
    }

    @Test func zeroIsAuthoritativeAndOnlyAnOldHelloEnablesFallback() async throws {
        let model = try await app([try paired("home")])
        let waiting = try JSON.decoder.decode(Session.self, from: Data(
            #"{"machine_id":"fixture","session_id":"agent","state":"needs_you"}"#.utf8))
        model.applySessions([waiting.machineRef: [waiting]])
        #expect(model.badges == TabBadges())
        model.countsHello(HubHello(), group: "")
        #expect(model.tabCount(.agentsNeedsYou) == .legacyHub)
        #expect(model.agentsWaiting == 1)
        #expect(model.appIconCount() == 1)

        try await roster(["assistant"], group: "", model: model)
        #expect(model.tabCount(.agentsNeedsYou) == .authoritative(1), "until its view is here, the app's own count")
        try push(Self.frame("assistant", agents: 0), group: "", model: model)
        #expect(model.tabCount(.agentsNeedsYou) == .authoritative(0))
        #expect(model.agentsWaiting == 0)
        #expect(model.todoNavigationCount == nil && model.badges.assistant == 0)
        try push(Self.frame("assistant", agents: 0, todos: 0, persona: 0, rev: 2), group: "", model: model)
        #expect(model.todoNavigationCount == 0 && model.badges.assistant == 0)

        // The same roster may explicitly report an online manager that lacks the capability.
        try await roster(["assistant"], group: "", model: model, capable: false)
        #expect(model.tabCount(.agentsNeedsYou) == .authoritative(1))
        #expect(model.agentsWaiting == 1)
    }

    /// The hub's count of what needs the user is written out; an older hub's total of open to-dos is not, by sight or by
    /// VoiceOver: one of them may be only "Water the plants".
    @Test func onlyACountOfWhatNeedsTheUserSaysSo() async throws {
        let model = try await app([try paired("home")])
        try await roster(["assistant"], group: "", model: model)
        try push(Self.frame("assistant", agents: 0, todos: 3), group: "", model: model)
        #expect(model.todoNavigation == TodoNavigationCount(count: 3, needsYou: true))
        #expect(model.todoNavigation?.words == StateName.count(.needsYou, 3))

        let plants = try JSON.decoder.decode(TodoItem.self, from: Data(#"{"id":"plants","title":"Water the plants"}"#.utf8))
        let store = TodoStore(cachedTodos: [plants], cacheWriter: nil, hubListChanged: {})
        let total = store.legacyNavigation(listCounts: false)
        #expect(total == TodoNavigationCount(count: 1, needsYou: false) && total.words == nil)
        #expect(store.legacyNavigation(listCounts: true) == TodoNavigationCount(count: store.countsSource.needsYou, needsYou: true))
        func card(_ n: TodoNavigationCount) -> MorePage.Card {
            MorePage.Card(id: "todos", title: "To-dos", symbol: "checklist", color: .blue, count: n.count, needs: true, saysNeedsYou: n.needsYou, target: .messages)
        }
        #expect(card(total).countWords == nil && card(total).spokenCount == "1")
        #expect(card(TodoNavigationCount(count: 3, needsYou: true)).spokenCount == StateName.count(.needsYou, 3))
    }

    /// A hub from before counts views adds what this app counts there; it takes nothing from the hub that sends them.
    @Test func anOlderHubBesideANewOneAddsItsOwn() async throws {
        let model = try await app([try paired("home"), try paired("old", group: "old")])
        var waiting = try JSON.decoder.decode(Session.self, from: Data(#"{"machine_id":"fixture","session_id":"agent","state":"needs_you"}"#.utf8))
        waiting.group = "old"
        model.applySessions([waiting.machineRef: [waiting]])
        model.countsHello(HubHello(), group: "old")
        #expect(model.tabCount(.agentsNeedsYou) == .authoritative(1), "nothing heard from the other hub yet")
        try await roster(["assistant"], group: "", model: model)
        try push(Self.frame("assistant", agents: 5, todos: 4), group: "", model: model)
        #expect(model.agentsWaiting == 6)
        #expect(model.appIconCount() == 6)
        #expect(model.todoNavigationCount == 4)
        model.countsHello(HubHello(), group: "")
        #expect(model.tabCount(.agentsNeedsYou) == .legacyHub)
    }

    /// The number beside each assistant and on the app's icon, from the views and the roster the hub sent
    /// (spec/fixtures/counts/README.md, "badges.json"); the web replays the switcher's half.
    @Test func theSwitcherAndTheIconShowTheSharedBadges() async throws {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let data = try Data(contentsOf: repo.appending(path: "spec/fixtures/counts/badges.json"))
        let file = try #require(try JSONSerialization.jsonObject(with: data) as? [String: Any])
        let cases = try #require(file["cases"] as? [[String: Any]])
        #expect(!cases.isEmpty)
        for one in cases {
            let name = Comment(rawValue: one["name"] as? String ?? "")
            let input = try #require(one["input"] as? [String: Any]), expected = try #require(one["expected"] as? [String: Any])
            let model = try await app([try paired("home")], folder: folder.appending(path: UUID().uuidString))
            let hub = FakeHub()
            hub.on("GET", "/api/v1/managers", json: try Self.json(input["roster"]))
            let link = try #require(model.link(""))
            link.transportForTests = hub.client.transport
            let features = input["features"] as? [String]
            model.countsHello(features.map { HubHello(features: $0) } ?? Self.offered, group: "")
            await model.refreshManagerRoster("")
            let sessions = try JSON.decoder.decode([Session].self, from: Data(Self.json(input["sessions"]).utf8))
            model.applySessions(Dictionary(grouping: sessions, by: \.machineRef))
            model.replaceInteractions("", try JSON.decoder.decode([Interaction].self, from: Data(Self.json(input["interactions"]).utf8)))
            for (manager, view) in try #require(input["views"] as? [String: Any]) {
                try push(Data(Self.json(["type": "counts", "manager": manager, "view": view]).utf8), group: "", model: model)
            }
            if let tabs = expected["tabs"] as? [String: Int] {
                #expect(model.badges == TabBadges(assistant: tabs["assistant"], agents: tabs["agents"]), name)
            }
            #expect(model.assistantBadges == expected["switcher"] as? [String: Int], name)
            #expect(model.appIconCount() == expected["app_icon"] as? Int, name)
        }
    }

    @Test func relaunchKeepsTheLastViewThroughReconnect() async throws {
        let pairing = try paired("home")
        let first = try await app([pairing])
        try await roster(["assistant"], group: "", model: first)
        try push(Self.frame("assistant", agents: 4, todos: 2, persona: 3, rev: 2), group: "", model: first)

        // No explicit disk drain: restoration itself follows the preceding queued write.
        let reopened = try await app([pairing])
        #expect(reopened.todoNavigationCount == 2)
        #expect(reopened.badges == TabBadges(assistant: 3, agents: 4))
        reopened.countsHello(Self.offered, group: "")
        try push(Data(#"{"type":"counts","manager":"assistant","view":null}"#.utf8), group: "", model: reopened)
        try push(Self.frame("assistant", agents: 9, rev: 1), group: "", model: reopened)
        #expect(reopened.agentsWaiting == 4)
        try push(Self.frame("assistant", agents: 0, epoch: "restart"), group: "", model: reopened)
        #expect(reopened.agentsWaiting == 0)
    }

    @Test func rosterFromASupersededConnectionCannotPruneTheNewView() async throws {
        let model = try await app([try paired("home")])
        try await roster(["assistant"], group: "", model: model)
        try push(Self.frame("assistant", agents: 5), group: "", model: model)
        let link = try #require(model.link(""))
        let suspended = AsyncStream<Void>.makeStream()
        let answer = AsyncStream<Data>.makeStream()
        link.transportForTests = { _ in
            suspended.continuation.yield(())
            suspended.continuation.finish()
            for await data in answer.stream { return data }
            throw CancellationError()
        }
        let reading = Task { await model.refreshManagerRoster("") }
        for await _ in suspended.stream { break }
        link.live.disconnect()
        model.countsHello(Self.offered, group: "")
        answer.continuation.yield(Data(Self.roster([]).utf8))
        answer.continuation.finish()
        await reading.value
        #expect(model.agentsWaiting == 5 && model.managerRoster?.installed.map(\.id) == ["assistant"])
    }

    @Test func replacingACredentialAndSigningOutClearItsCache() async throws {
        let original = try paired("home")
        let other = try paired("other", group: "other")
        let model = try await app([original, other])
        try await roster(["assistant"], group: "", model: model)
        try await roster(["assistant"], group: "other", model: model)
        try push(Self.frame("assistant", agents: 4, todos: 2), group: "", model: model)
        try push(Self.frame("assistant", agents: 5), group: "other", model: model)
        var replacement = original
        replacement.config.token = "replacement-fixture"
        model.registry.hubs = [replacement, other]
        model.buildLinks()
        #expect(model.todoNavigationCount == nil)
        #expect(model.agentsWaiting == 5, "the other hub's alone: the four of the replaced credential are gone")
        try push(Self.frame("assistant", agents: 9, todos: 9, rev: 9), group: "", model: model)
        #expect(model.todoNavigationCount == nil && model.agentsWaiting == 5, "the old hello cannot admit a frame for the new credential")
        await CacheWrites.drain()
        let kept = try #require(StateCache.load(NavigationCounts.cacheName, as: CountsViewStore.Snapshot.self, in: folder))
        #expect(Set(kept.keys) == [NavigationCounts.key(other)])

        // Queue another save before signing out so no earlier write can bring the cache back.
        try await roster(["assistant"], group: "", model: model)
        try push(Self.frame("assistant", agents: 1, todos: 1), group: "", model: model)
        model.unpair()
        #expect(model.badges == TabBadges() && model.todoNavigationCount == nil)
        await CacheWrites.drain()
        #expect(StateCache.load(NavigationCounts.cacheName, as: CountsViewStore.Snapshot.self, in: folder) == nil)
    }

    /// Neither another credential in the same group nor another account after signing out shows a number of the last one:
    /// not on the tabs, not on the app's icon, not beside an assistant, whose Inbox count comes with the roster.
    @Test func anotherCredentialShowsNoneOfTheLastOnesNumbers() async throws {
        let original = try paired("home")
        let model = try await app([original])
        try await roster(["assistant", "work"], group: "", model: model, inbox: 3)
        try push(Self.frame("assistant", agents: 2, persona: 1), group: "", model: model)
        try push(Self.frame("work", agents: 4, persona: 0), group: "", model: model)
        #expect(model.assistantBadges == ["assistant": 6, "work": 7] && model.appIconCount() == 7)

        var replacement = original
        replacement.config.token = "replacement-fixture"
        model.registry.hubs = [replacement]
        model.buildLinks()
        #expect(model.badges == TabBadges() && model.appIconCount() == 0)
        #expect(model.assistantBadges.isEmpty && !model.othersWaiting, "the Inbox counts went with the credential")
        try await roster(["assistant", "work"], group: "", model: model, inbox: 1)
        #expect(model.assistantBadges == ["assistant": 1, "work": 1])

        model.unpair()
        #expect(model.badges == TabBadges() && model.assistantBadges.isEmpty && model.appIconCount() == 0)
        model.registry.hubs = [try paired("next")]
        model.buildLinks()
        #expect(model.badges == TabBadges() && model.assistantBadges.isEmpty && model.appIconCount() == 0, "another account in the first group")
    }

    /// The sessions in Needs You this app read to count an older assistant's Agents itself are the credential's too.
    @Test func theSessionsReadForTheCountsGoWithTheirCredential() async throws {
        let original = try paired("home")
        let model = try await app([original])
        try await roster(["assistant", "work"], group: "", model: model, capable: false)
        let hub = FakeHub()
        hub.on("GET", "/api/v1/sessions", json: Self.sessions(["near": "assistant", "far": "work"]))
        try #require(model.link("")).transportForTests = hub.client.transport
        await model.readNeedsYou()
        #expect(model.assistantBadges == ["assistant": 1, "work": 1])
        #expect(model.agentsWaiting == 1, "the current assistant's own")
        #expect(model.appIconCount() == 2)

        var replacement = original
        replacement.config.token = "replacement-fixture"
        model.registry.hubs = [replacement]
        model.buildLinks()
        #expect(model.needsYou == nil)
        try await roster(["assistant", "work"], group: "", model: model, capable: false)
        #expect(model.assistantBadges.isEmpty)
        #expect(model.agentsWaiting == 0)
        #expect(model.appIconCount() == 0)
    }

    /// What the last credential's hub listed is not counted for an assistant the app counts itself: not before the new
    /// hub's own lists are in, and not by a read that was still out. The other groups keep their numbers.
    @Test func whatTheLastCredentialsHubListedIsNotCounted() async throws {
        let original = try paired("home"), other = try paired("other", group: "other")
        let model = try await app([original, other])
        try await roster(["assistant"], group: "other", model: model)
        try push(Self.frame("assistant", agents: 5), group: "other", model: model)
        try await roster(["assistant", "work"], group: "", model: model, capable: false)
        let hub = FakeHub(), cards = Held()
        hub.on("GET", "/api/v1/managers", json: Self.roster(["assistant", "work"], capable: false))
        hub.on("GET", "/api/v1/machines", json: #"{"machines":[]}"#)
        hub.on("GET", "/api/v1/sessions", json: Self.sessions(["near": "assistant", "far": "work"]))
        hub.onAsync("GET", "/api/v1/interactions") { _ in
            await cards.wait()
            return Data(#"{"interactions":[{"id":"card","kind":"question","machine_id":"desk","session_id":"near","manager":"assistant"}]}"#.utf8)
        }
        try #require(model.link("")).transportForTests = hub.client.transport
        await model.readNeedsYou()
        model.applySessions(Dictionary(grouping: try #require(model.needsYou).rows, by: \.machineRef))
        #expect(model.assistantBadges == ["assistant": 1, "work": 1])
        #expect(model.agentsWaiting == 6 && model.appIconCount() == 7)
        let late = Task { await model.refresh() }
        await cards.asked()

        var replacement = original
        replacement.config.token = "replacement-fixture"
        model.registry.hubs = [replacement, other]
        model.buildLinks()
        #expect(model.assistantBadges.isEmpty && model.agentsWaiting == 5 && model.appIconCount() == 5)
        // The new hub says its assistants before its lists.
        try await roster(["assistant", "work"], group: "", model: model, capable: false)
        #expect(model.assistantBadges.isEmpty && model.agentsWaiting == 5 && model.appIconCount() == 5)
        cards.release()
        await late.value
        #expect(model.interactions.isEmpty && model.allSessions.isEmpty, "the last hub's answer came after the change")
        #expect(model.assistantBadges.isEmpty && model.agentsWaiting == 5 && model.appIconCount() == 5)

        let next = FakeHub()
        next.on("GET", "/api/v1/sessions", json: Self.sessions(["new": "work"]))
        try #require(model.link("")).transportForTests = next.client.transport
        await model.readNeedsYou()
        #expect(model.assistantBadges == ["work": 1] && model.agentsWaiting == 5 && model.appIconCount() == 6)
    }

    /// A group of several hubs has the numbers of the one it is on: they stay when another of its hubs goes and when that
    /// one's token is traded, and go when that one is paired again.
    @Test func aGroupsNumbersGoWithTheHubThatAnswered() async throws {
        func onMember() async throws -> (model: AppModel, first: PairedHub, member: PairedHub) {
            let first = try paired("first"), member = try paired("member")
            let model = try await app([first, member])
            let link = try #require(model.link(""))
            link.live.suspended = true // no socket is opened here
            link.live.connect(member.config)
            try await roster(["assistant", "work"], group: "", model: model, capable: false, inbox: 3)
            let hub = FakeHub()
            hub.on("GET", "/api/v1/sessions", json: Self.sessions(["far": "work"]))
            link.transportForTests = hub.client.transport
            await model.readNeedsYou()
            #expect(model.assistantBadges == ["assistant": 3, "work": 4] && model.appIconCount() == 1)
            return (model, first, member)
        }
        let removed = try await onMember(), link = try #require(removed.model.link(""))
        removed.model.removeHub(removed.first.id)
        #expect(removed.model.link("") === link && link.config == removed.member.config)
        #expect(removed.model.assistantBadges == ["assistant": 3, "work": 4] && removed.model.appIconCount() == 1)

        var traded = removed.member
        traded.config.token = "device-fixture"
        removed.model.tradedTokens[removed.member.config.token] = traded.config.token
        removed.model.registry.hubs = [traded]
        removed.model.buildLinks()
        #expect(removed.model.link("") === link, "the same credential, traded for this device's own")
        #expect(removed.model.inboxNeedsYou[""] == ["assistant": 3, "work": 3] && removed.model.needsYou?.rows.count == 1)

        let replaced = try await onMember()
        var again = replaced.member
        again.config.token = "replacement-fixture"
        replaced.model.registry.hubs = [replaced.first, again]
        replaced.model.buildLinks()
        #expect(replaced.model.link("")?.config == replaced.first.config)
        #expect(replaced.model.assistantBadges.isEmpty && replaced.model.appIconCount() == 0)
    }

    /// The Inbox's own number and, on an older hub, the To-dos' are the hub-level hub's: another credential and signing out
    /// take them, with a read still out; the same pairing again does not.
    @Test func theInboxAndTheTodosGoWithTheirCredential() async throws {
        let inbox = InboxStore.shared, todos = TodoStore.shared
        defer {
            inbox.forget()
            todos.forget()
        }
        let hub = FakeHub()
        hub.on("GET", "/api/v1/inbox", json: Self.inbox)
        hub.on("GET", "/api/v1/todos", json: #"{"todos":[{"id":"mine","title":"Water the plants"}]}"#)
        func filled(_ model: AppModel) async {
            inbox.forget()
            await inbox.reload(from: hub.client).value
            #expect(inbox.unreadCount == 1)
            todos.forget()
            await todos.refresh(api: hub.client)
            #expect(todos.legacyNavigation(listCounts: false).count == 1)
            model.buildLinks() // the same pairing: a reconnect keeps what is shown
            #expect(todos.legacyNavigation(listCounts: false).count == 1)
        }
        let original = try paired("home")
        let model = try await app([original])
        await filled(model)
        await inbox.reload(from: hub.client).value
        #expect(inbox.unreadCount == 1)

        let held = Held(), slow = FakeHub()
        slow.onAsync("GET", "/api/v1/inbox") { _ in
            await held.wait()
            return Data(Self.inbox.utf8)
        }
        let late = inbox.reload(from: slow.client)
        await held.asked()
        var replacement = original
        replacement.config.token = "replacement-fixture"
        model.registry.hubs = [replacement]
        model.buildLinks()
        #expect(inbox.unreadCount == 0 && todos.legacyNavigation(listCounts: false).count == 0)
        held.release()
        await late.value
        #expect(inbox.unreadCount == 0, "the last hub's answer came after the change")

        await filled(model)
        model.unpair()
        #expect(inbox.unreadCount == 0 && todos.legacyNavigation(listCounts: false).count == 0)
    }

    /// A new link's first hello asks for its snapshot and for what the socket missed at once: that is one read of the
    /// cards, and the last link's, still out, neither lands nor ends the wait for it.
    @Test func aNewLinksFirstHelloReadsTheCardsOnce() async throws {
        let original = try paired("home"), model = try await app([original])
        let before = FakeHub(), old = Held()
        before.onAsync("GET", "/api/v1/interactions") { _ in
            await old.wait()
            return Self.cards("old")
        }
        let last = try #require(model.link(""))
        last.transportForTests = before.client.transport
        last.live.onConnected?()
        await old.asked()

        pairAgain(original, in: model)
        let link = try #require(model.link("")), hub = listing(), cards = Held()
        hub.onAsync("GET", "/api/v1/interactions") { _ in
            await cards.wait()
            return Self.cards("new")
        }
        link.transportForTests = hub.client.transport
        link.live.onConnected?()
        model.handle(.hello(HubHello(features: ["sessions_list"])), group: "")
        await cards.asked()
        try await until { !hub.sent("GET", "/api/v1/machines").isEmpty } // the snapshot has asked too
        old.release()
        for _ in 0..<50 { await Task.yield() }
        #expect(model.connection.catchingUp && model.interactions.isEmpty, "the last link's read came")
        cards.release()
        try await until { !model.connection.catchingUp }
        #expect(hub.sent("GET", "/api/v1/interactions").count == 1)
        #expect(Set(model.interactions.keys) == ["new"])
    }

    /// Two reads of the cards on one link: an answer asked before the one shown does not replace it.
    @Test func anOlderReadOfTheCardsDoesNotReplaceANewerOne() async throws {
        let model = try await app([try paired("home")]), hub = listing(), first = Held()
        hub.onAsync("GET", "/api/v1/interactions") { [unowned hub] _ in
            guard hub.sent("GET", "/api/v1/interactions").count == 1 else { return Self.cards("new") }
            await first.wait()
            return Self.cards()
        }
        let link = try #require(model.link(""))
        link.transportForTests = hub.client.transport
        let snapshot = Task { await model.refresh() }
        await first.asked()
        link.live.onConnected?()
        try await until { !model.interactions.isEmpty }
        first.release()
        await snapshot.value
        #expect(Set(model.interactions.keys) == ["new"])
    }

    /// What came while the cards were being read stays: the hub may have listed them before it.
    @Test func whatCameWhileTheCardsWereReadStays() async throws {
        let model = try await app([try paired("home")]), hub = listing(), read = Held()
        func card(_ id: String, terminalOnly: Bool? = nil) -> Interaction {
            var card = Interaction(id: id, machineID: "desk", sessionID: "s", kind: .question)
            card.terminalOnly = terminalOnly
            return card
        }
        hub.onAsync("GET", "/api/v1/interactions") { _ in
            await read.wait()
            return Self.cards("listed", "changed", "answered")
        }
        try #require(model.link("")).transportForTests = hub.client.transport
        model.replaceInteractions("", [card("changed"), card("answered"), card("over")])
        let reading = Task { try await model.refreshInteractions("") }
        await read.asked()
        model.handle(.interaction(card("new")), group: "")
        model.handle(.interaction(card("changed", terminalOnly: true)), group: "")
        model.handle(.interactionResolved("answered", assistant: nil), group: "")
        read.release()
        #expect(try await reading.value)
        #expect(Set(model.interactions.keys) == ["listed", "changed", "new"])
        #expect(model.interactions["changed"]?.terminalOnly == true)
        // the next list was asked after it: a card it does not have is over
        hub.onAsync("GET", "/api/v1/interactions") { _ in Self.cards("listed") }
        #expect(try await model.refreshInteractions(""))
        #expect(Set(model.interactions.keys) == ["listed"])
    }

    /// Two trays read the cards at once: the answer asked first comes last, is not shown, and tells nothing of what is gone.
    @Test func aTraysOlderReadOfTheCardsTellsNothing() async throws {
        let model = try await app([try paired("home")]), hub = listing(), first = Held()
        hub.onAsync("GET", "/api/v1/interactions") { [unowned hub] _ in
            guard hub.sent("GET", "/api/v1/interactions").count == 1 else { return Self.cards("new") }
            await first.wait()
            return Self.cards()
        }
        try #require(model.link("")).transportForTests = hub.client.transport
        let older = Task { try await model.refreshInteractions("") }
        await first.asked()
        #expect(try await model.refreshInteractions(""))
        first.release()
        #expect(try await !older.value)
        #expect(Set(model.interactions.keys) == ["new"])
    }

    /// A tray's read of the cards that is still out when the credential changes: its answer is another login's.
    @Test func aTraysReadOfTheCardsGoesWithItsCredential() async throws {
        let pairing = try paired("home"), model = try await app([pairing]), hub = listing(), read = Held()
        hub.onAsync("GET", "/api/v1/interactions") { _ in
            await read.wait()
            return Self.cards("old")
        }
        try #require(model.link("")).transportForTests = hub.client.transport
        let reading = Task { try await model.refreshInteractions("") }
        await read.asked()
        pairAgain(pairing, in: model)
        read.release()
        #expect(try await !reading.value)
        #expect(model.interactions.isEmpty)
    }

    /// The hub of a new link answers the same assistants as the last one's: its list is still asked by assistant, though
    /// the roster comes after what the hello itself asked by the kept one.
    @Test func theSameAssistantsOnANewLinkScopeItsList() async throws {
        let original = try paired("home"), model = try await app([original])
        func connect() async throws {
            let hub = listing(), roster = Held()
            hub.onAsync("GET", "/api/v1/managers") { _ in
                await roster.wait()
                return Data(Self.roster(["assistant", "work"]).utf8)
            }
            try #require(model.link("")).transportForTests = hub.client.transport
            model.handle(.hello(HubHello(features: ["sessions_list", SessionListQuery.sessionsManagerFeature])), group: "")
            await roster.asked()
            for _ in 0..<50 { await Task.yield() }
            #expect(model.sessionLists.lists[""]?.query.manager == "", "no list is asked by a roster not read yet")
            roster.release()
            try await until { model.rosterAsked }
        }
        try await connect()
        await model.sessionLists.select(SessionListQuery(), hub: nil, model: model)
        try await until { model.sessionLists.lists[""]?.query.manager == "assistant" }
        pairAgain(original, in: model)
        try await connect()
        try await until { model.sessionLists.lists[""]?.query.manager == "assistant" }
    }

    /// The side sessions read for an open chat are the last hub's too: they are not listed by themselves once their
    /// parent is gone, and a page of them still out does not come back. Another group keeps its own.
    @Test func theSideSessionsGoWithTheirCredential() async throws {
        let group = UUID().uuidString, other = UUID().uuidString
        let original = try paired("home", group: group), model = try await app([original, try paired("other", group: other)])
        for group in [group, other] {
            model.link(group)?.received(HubHello(features: ["sessions_list", ChildSessions.feature, SideFold.feature]))
            model.childIndex.hold(try Self.side(in: group))
        }
        model.refoldSides()
        #expect(Set(model.allSessions.map(\.group)) == [group, other])
        let hub = FakeHub(), page = Held()
        hub.onAsync("GET", "/api/v1/sessions") { _ in
            await page.wait()
            return Data(#"{"sessions":[\#(Self.sideRow)],"remove":[],"has_more":false,"revision":"old","total":1}"#.utf8)
        }
        try #require(model.link(group)).transportForTests = hub.client.transport
        let api = try #require(model.api(group)), parent = SessionKey(group: group, machineID: "desk", sessionID: "parent")
        let late = Task { await model.runChildRefresh(parent, api: api, hint: nil, force: true) }
        await page.asked()

        pairAgain(original, in: model)
        #expect(model.allSessions.map(\.group) == [other] && model.childIndex.knownNow(parent).isEmpty)
        page.release()
        await late.value
        for _ in 0..<50 { await Task.yield() }
        #expect(model.allSessions.map(\.group) == [other] && model.childIndex.knownNow(parent).isEmpty, "the last hub's page came")
    }

    /// The counts of a heading of the Agents list, asked on the last link, do not land under the new one.
    @Test func aHeadingsCountsGoWithTheirCredential() async throws {
        let original = try paired("home"), model = try await app([original]), hub = FakeHub(), counts = Held()
        hub.onAsync("GET", "/api/v1/sessions") { request in
            guard request.query["counts"] == "1" else { return Data(Self.sessions(["one": "assistant"], more: true).utf8) }
            if request.query["machine_id"] == "desk" { await counts.wait() }
            return Data(#"{"total":9,"machine":{},"group":{},"project":{},"state":{"needs_you":9},"revision":"old"}"#.utf8)
        }
        let link = try #require(model.link(""))
        link.transportForTests = hub.client.transport
        link.received(HubHello(features: ["sessions_list"]))
        await model.sessionLists.list(link, model: model).load()
        var query = SessionListQuery()
        query.machine = "desk"
        let heading = RuntimeSessionLists.Scope(hub: "", query: query)
        let late = Task { await model.sessionLists.loadCounts(heading) }
        await counts.asked()
        pairAgain(original, in: model)
        counts.release()
        await late.value
        #expect(model.sessionLists.aggregate(heading) == nil)
    }

    /// The Inbox of the last credential is off the disk at once: the app may be ended before its next write.
    @Test func theLastInboxIsNotReadBackAtTheNextLaunch() async throws {
        let list = try JSON.decoder.decode([InboxItem].self, from: JSONSerialization.data(withJSONObject:
            #require((JSONSerialization.jsonObject(with: Data(Self.inbox.utf8)) as? [String: Any])?["items"])))
        let saved = InboxStore.Saved(items: list, cursor: nil, hub: nil)
        StateCache.saveNow("inbox-items", saved, in: folder)
        #expect(InboxStore.loadSaved(in: folder).items.count == 1)
        InboxStore(saved: saved, cacheFolder: folder).forget()
        await CacheWrites.drain()
        #expect(InboxStore.loadSaved(in: folder).items.isEmpty)
    }

    /// Nor does a write of it still on its way bring it back; the next credential's own list is kept as ever.
    @Test func anInboxWriteOnItsWayGoesWithItsCredential() async throws {
        let old = FakeHub(), next = FakeHub()
        // Long enough that its write is under way well after the removal is asked for.
        let preview = String(repeating: "long ", count: 2_000_000)
        old.on("GET", "/api/v1/inbox", json: Self.inbox.replacing(#""preview":"""#, with: #""preview":"\#(preview)""#))
        next.on("GET", "/api/v1/inbox", json: Self.inbox.replacing(#""id":"ask""#, with: #""id":"next""#))
        let store = InboxStore(saved: .init(items: [], cursor: nil, hub: nil), cacheFolder: folder)
        await store.reload(from: old.client).value
        let late = InboxStore.Saved(items: store.items, cursor: nil, hub: nil)
        #expect(late.items.first?.preview == preview)
        store.saver.flush()
        store.forget()
        await CacheWrites.drain()
        // As long again as that write takes, twice over: were it outside the line, it would be on the disk by now.
        await Task.detached { [folder] in
            for _ in 0..<2 { StateCache.saveNow("as-long", late, in: folder) }
        }.value
        #expect(InboxStore.loadSaved(in: folder).items.isEmpty)

        await store.reload(from: next.client).value
        store.saver.flush()
        await CacheWrites.drain()
        #expect(InboxStore.loadSaved(in: folder).items.map(\.id) == ["next"])
    }

    /// The same credential again, reads that fail and another hub of the group leaving: what is shown stays.
    @Test func nothingGoesWhileTheCredentialStays() async throws {
        let first = try paired("first"), member = try paired("member")
        let model = try await app([first, member]), link = try #require(model.link(""))
        link.live.suspended = true // no socket is opened here
        link.live.connect(member.config)
        let hub = listing()
        hub.on("GET", "/api/v1/interactions") { _ in Self.cards("card") }
        link.transportForTests = hub.client.transport
        await model.refresh()
        model.childIndex.hold(try Self.side(in: ""))
        let list = try #require(model.sessionLists.lists[""])
        let parent = SessionKey(group: "", machineID: "desk", sessionID: "parent")
        func kept(_ when: Comment) {
            #expect(model.link("") === link && model.sessionLists.lists[""] === list, when)
            #expect(Set(model.interactions.keys) == ["card"] && model.childIndex.knownNow(parent).count == 1, when)
        }
        kept("read")
        model.buildLinks()
        kept("the same pairings")
        link.transportForTests = FakeHub().client.transport // every read fails
        link.live.onConnected?()
        await model.refresh()
        try await until { !model.connection.catchingUp }
        kept("failed reads")
        model.removeHub(first.id)
        kept("another hub of the group left")
    }

    private static let inbox = #"""
        {"items":[{"id":"ask","source":"mail","kind":"mail","account":"a","account_name":"A","title":"Ask","preview":"",
                   "count":1,"tier":"action","read":false}]}
        """#

    private static func sessions(_ waiting: [String: String], more: Bool = false) -> String {
        let rows = waiting.map { #"{"machine_id":"desk","session_id":"\#($0)","state":"needs_you","manager":"\#($1)"}"# }
        let next = more ? #""has_more":true,"next_cursor":"next""# : #""has_more":false"#
        return #"{"sessions":[\#(rows.joined(separator: ","))],"remove":[],\#(next),"revision":"r","total":\#(rows.count)}"#
    }

    private static func cards(_ ids: String...) -> Data {
        let cards = ids.map { #"{"id":"\#($0)","kind":"question","machine_id":"desk","session_id":"s","manager":"assistant"}"# }
        return Data(#"{"interactions":[\#(cards.joined(separator: ","))]}"#.utf8)
    }

    private static let sideRow = #"{"machine_id":"desk","session_id":"side","state":"needs_you","folded_under":"parent","folded_as":"side","parent_agent_id":"parent"}"#

    private static func side(in group: String) throws -> Session {
        var row = try JSON.decoder.decode(Session.self, from: Data(sideRow.utf8))
        row.group = group
        return row
    }

    /// A hub with no computers, sessions or cards yet, for the reads of a snapshot.
    private func listing() -> FakeHub {
        let hub = FakeHub()
        hub.on("GET", "/api/v1/interactions") { _ in Self.cards() }
        hub.on("GET", "/api/v1/machines", json: #"{"machines":[]}"#)
        hub.on("GET", "/api/v1/sessions", json: Self.sessions([:]))
        return hub
    }

    /// `pairing`'s place in its group, on another credential.
    private func pairAgain(_ pairing: PairedHub, in model: AppModel) {
        var replacement = pairing
        replacement.config.token = "replacement-fixture"
        model.registry.hubs = model.registry.hubs.map { $0.id == pairing.id ? replacement : $0 }
        model.buildLinks()
    }

    private func until(_ done: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(5)
        while !done(), ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(5)) }
        try #require(done())
    }

    /// An answer held back until the test lets it go.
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

    private static func json(_ value: Any?) throws -> String {
        try String(decoding: JSONSerialization.data(withJSONObject: #require(value)), as: UTF8.self)
    }

    private func app(_ pairings: [PairedHub], folder: URL? = nil) async throws -> AppModel {
        let registry = HubRegistry(hubs: pairings)
        let defaults = try #require(UserDefaults(suiteName: UUID().uuidString))
        let model = AppModel(stateFolder: folder ?? self.folder, readHubRegistry: { .registry(registry) }, hubSelectionDefaults: defaults)
        model.saveRegistryForTests = { _ in }
        await model.navigationCounts.restore()
        model.countBadges()
        return model
    }

    private func paired(_ id: String, group: String = "") throws -> PairedHub {
        let url = try #require(URL(string: "https://\(id).example.invalid"))
        return PairedHub(config: ServerConfig(url: url, token: "fixture-" + id), group: group)
    }

    private func roster(_ ids: [String], group: String, model: AppModel, capable: Bool = true, inbox: Int? = nil) async throws {
        let hub = FakeHub()
        hub.on("GET", "/api/v1/managers", json: Self.roster(ids, capable: capable, inbox: inbox))
        let link = try #require(model.link(group))
        link.transportForTests = hub.client.transport
        model.countsHello(Self.offered, group: group)
        await model.refreshManagerRoster(group)
    }

    private static func roster(_ ids: [String], capable: Bool = true, inbox: Int? = nil) -> String {
        let count = inbox.map { #","inbox_needs_you":\#($0)"# } ?? ""
        let rows = ids.map { #"{"id":"\#($0)","online":true,"counts_view":\#(capable)\#(count)}"# }
        return #"{"default":"assistant","managers":[\#(rows.joined(separator: ","))]}"#
    }

    private static func frame(_ manager: String, agents: Int, todos: Int? = nil, persona: Int? = nil,
                              epoch: String = "first", rev: Int = 1) -> Data {
        let todo = todos.map { #","todos_needs_you":{"n":\#($0)}"# } ?? ""
        let persona = persona.map { #","persona_cards":{"n":\#($0)}"# } ?? ""
        return Data(#"""
            {"type":"counts","manager":"\#(manager)","view":{"epoch":"\#(epoch)","rev":\#(rev),"as_of":1,"build":"fixture",
              "counts":{"agents_needs_you":{"n":\#(agents)}\#(todo)\#(persona)}}}
            """#.utf8)
    }

    private func push(_ data: Data, group: String, model: AppModel) throws {
        model.handle(try #require(ServerEvent.decode(data)), group: group)
    }
}
