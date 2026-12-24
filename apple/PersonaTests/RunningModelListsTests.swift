import Foundation
import SwiftUI
import Testing
@testable import Persona
import PersonaWire

/// A running Claude Code session's model menus offer the launcher's list (#3754), New Agent's rows for that launcher,
/// instead of the fixed Default / Opus / Sonnet / Haiku: Fable and the versions a gateway serves too.
@MainActor @Suite struct RunningModelListsTests {
    private let list = [
        AgentModel(id: "default", name: "Default (recommended)", resolved: "claude-opus-5-5", isDefault: true),
        AgentModel(id: "opus", name: "Opus", resolved: "claude-opus-5-5"),
        AgentModel(id: "claude-fable-5-1", name: "Fable 5.1", resolved: "claude-fable-5-1"),
        AgentModel(id: "claude-fable-5-2", name: "Fable 5.2", resolved: "claude-fable-5-2"),
        AgentModel(id: "claude-opus-4-8", name: "Opus 4.8"),
        AgentModel(id: "claude-sonnet-5-5", name: "Sonnet 5.5", aliases: ["sonnet", "fable"]),
        AgentModel(id: "vendor/typed", name: "vendor/typed", custom: true),
    ]

    private func session(_ extra: String = "") throws -> Session {
        try JSON.decoder.decode(Session.self, from: Data(
            #"{"machine_id":"box","session_id":"s1","status":"idle","state":"idle","pane_id":"p1"\#(extra)}"#.utf8))
    }

    @Test func theMenuIsTheList() {
        #expect(PromptItems.runningModels(nil, list: list).map(\.id) == list.map(\.id))
        let names = Dictionary(uniqueKeysWithValues: PromptItems.runningModels(nil, list: list).map { ($0.id, $0.name) })
        #expect(names["claude-fable-5-2"] == "Fable 5.2")
        // An alias is named by the version it stands for; Default and typed IDs keep their names.
        #expect(names["opus"] == "Opus 5.5")
        #expect(names["default"] == "Default (recommended)")
        #expect(names["vendor/typed"] == "vendor/typed")
        #expect(PromptItems.runningModels(nil, list: list).first { $0.id == "opus" }?.tag == "opus → claude-opus-5-5")
        #expect(PromptItems.composerModels(running: nil, list: list).last?.id == PromptItems.otherModel.id)
        // No list (not read yet, or none): the fixed aliases.
        #expect(PromptItems.runningModels(nil, list: nil).map(\.id) == PromptItems.claudeModels.map(\.id))
        #expect(PromptItems.runningModels(nil, list: []).map(\.id) == PromptItems.claudeModels.map(\.id))
    }

    /// Ticked by its exact ID, else the alias that stands for it (not Default); a version is never folded into its family.
    @Test func theRunningModelIsTickedByItsID() {
        #expect(PromptItems.runningModelID("claude-fable-5-2", list: list) == "claude-fable-5-2")
        #expect(PromptItems.runningModelID("claude-opus-5-5", list: list) == "opus")
        #expect(PromptItems.runningModelID("claude-opus-4-8", list: list) == "claude-opus-4-8")
        #expect(PromptItems.runningModelID("sonnet", list: list) == "claude-sonnet-5-5")
        #expect(PromptItems.runningModelID("FABLE", list: list) == "claude-sonnet-5-5")
        #expect(PromptItems.unlistedModel("sonnet", list: list) == nil, "a folded alias is not a second Current row")
        #expect(PromptItems.runningModelID(nil, list: list) == "default")
        #expect(PromptItems.runningModelID("<synthetic>", list: list) == "default")
        // One the list doesn't have is a row of its own, the one ticked.
        #expect(PromptItems.unlistedModel("claude-sonnet-4-6", list: list) == "claude-sonnet-4-6")
        #expect(PromptItems.runningModels("claude-sonnet-4-6", list: list).last?.id == "claude-sonnet-4-6")
        #expect(PromptItems.unlistedModel("claude-fable-5-1", list: list) == nil)
        #expect(PromptItems.unlistedModel(nil, list: list) == nil)
    }

    @Test func pickingSendsTheVersion() {
        #expect(PromptItems.modelPick("claude-fable-5-1", running: "claude-fable-5-2", list: list) == .send("/model claude-fable-5-1"))
        #expect(PromptItems.modelPick("opus", running: "claude-opus-5-5", list: list) == .keep)
        #expect(SessionModes.modelPatch("claude-opus-4-8", current: "claude-opus-5-5", list: list) == "claude-opus-4-8")
        #expect(SessionModes.modelPatch("opus", current: "claude-opus-5-5", list: list) == nil)
        #expect(PromptItems.modelPick("claude-sonnet-5-5", running: "sonnet", list: list) == .keep)
        #expect(SessionModes.modelPatch("claude-sonnet-5-5", current: "fable", list: list) == nil)
        #expect(SessionModes.modelPatch("default", current: "claude-fable-5-2", list: list) == "default")
    }

    /// Read once per computer and launcher; a launcher that passes its own --model, or no list, keeps the fixed aliases.
    @Test func readsTheSessionsLauncherList() async throws {
        let hub = FakeHub()
        hub.on("GET", "/api/v1/machines/box/launchers/claude/models", json: """
            {"agent":"claude","models":[{"id":"default","name":"Default","default":true},{"id":"claude-fable-5-2","name":"Fable 5.2"}]}
            """)
        hub.on("GET", "/api/v1/machines/box/launchers/pinned/models", json: """
            {"agent":"claude","models":[{"id":"opus","name":"Opus"}],"locked":"it passes its own --model"}
            """)
        let lists = RunningModelLists(deps: .init(api: { _ in hub.client }))
        let key = SessionKey(machineID: "box", sessionID: "s1")
        let s = try session()
        #expect(lists.models(key, s) == nil)
        await lists.load(key, s)
        #expect(lists.models(key, s)?.map(\.id) == ["default", "claude-fable-5-2"])
        await lists.load(key, s)
        #expect(hub.sent("GET", "/api/v1/machines/box/launchers/claude/models").count == 1)
        let pinned = try session(#","launcher":"pinned""#)
        await lists.load(key, pinned)
        #expect(lists.models(key, pinned) == nil)
        // A session that can't switch (Codex) has no list.
        #expect(lists.models(key, try session(#","agent":"codex""#)) == nil)
    }

    /// A chat that stays open: its hub's answers one after another (nil: the hub is away), and the clock.
    @MainActor private final class OpenChat {
        private let hub = FakeHub(), path = "/api/v1/machines/box/launchers/claude/models"
        private let key = SessionKey(machineID: "box", sessionID: "s1"), session: Session
        private var answers: [String?], now = Date.now
        private let opened: Date
        private(set) var lists: RunningModelLists!

        init(_ session: Session, _ answers: [String?]) {
            self.session = session
            self.answers = answers
            opened = now
            lists = RunningModelLists(deps: .init(api: { [hub] _ in hub.client }, now: { [unowned self] in now }))
            hub.on("GET", path) { [unowned self] _ in
                guard let extra = self.answers.removeFirst() else { throw APIError(status: 503, message: "away") }
                return Data(#"{"agent":"claude","models":[{"id":"default","name":"Default","default":true},{"id":"claude-fable-5-2","name":"Fable 5.2"}]\#(extra)}"#.utf8)
            }
        }

        var asked: Int { hub.sent("GET", path).count }

        /// Why Fable can't be picked, `after` seconds into the chat.
        func why(_ after: TimeInterval) async -> String? {
            now = opened.addingTimeInterval(after)
            await lists.load(key, session)
            return PromptItems.unavailable("claude-fable-5-2", list: lists.models(key, session))
        }
    }

    /// The hub's word is asked for again while the chat is open: a used-up model whose quota is back can be picked.
    @Test func aUsedUpModelCanBePickedOnceTheHubSaysSo() async throws {
        let usedUp = #","unavailable_models":{"claude-fable-5-2":null}"#
        let chat = OpenChat(try session(), [usedUp, usedUp, ""])
        #expect(await chat.why(0) != nil)
        #expect(await chat.why(59) != nil)
        #expect(chat.asked == 1)
        #expect(await chat.why(61) != nil, "the hub still says it is used up")
        #expect(await chat.why(122) == nil, "the hub no longer does")
        #expect(chat.asked == 3)
    }

    /// An estimate that has passed is not the hub's word: it is still waiting for a check.
    @Test func anEstimatedResetThatPassedFreesNothing() async throws {
        let past = #","unavailable_models":{"claude-fable-5-2":"2020-01-01T00:00:00Z"}"#
        let chat = OpenChat(try session(), [past, past])
        #expect(await chat.why(0) != nil)
        #expect(await chat.why(61) != nil)
    }

    /// A hub that can't be asked: its last word holds over one missed read, then holds nothing back. The rows stay.
    @Test func anOldWordKeepsNoModelBack() async throws {
        let chat = OpenChat(try session(), [#","pending_quota_models":["claude-fable-5-2"]"#, nil, nil])
        #expect(await chat.why(0) != nil)
        #expect(await chat.why(61) != nil)
        #expect(await chat.why(91) == nil)
        #expect(chat.lists.lists.values.first?.map(\.id) == ["default", "claude-fable-5-2"])
        #expect(chat.lists.lists.values.first?.allSatisfy { $0.quotaLimit == nil } == true, "a menu on screen is drawn again")
    }

    /// Reads of one list that are out at once, answered in any order.
    @MainActor private final class SlowReads {
        let held = HeldHub("GET", "/api/v1/machines/box/launchers/claude/models")
        /// What stays the same as long as the hub does (`AppModel.link`).
        var link = NSObject()
        private let key = SessionKey(machineID: "box", sessionID: "s1"), session: Session
        private var now = Date.now
        private let opened: Date
        private(set) var lists: RunningModelLists!

        init(_ session: Session) {
            self.session = session
            opened = now
            lists = RunningModelLists(deps: .init(api: { [held] _ in held.hub.client }, now: { [unowned self] in now }, link: { [unowned self] _ in link }))
        }

        /// Reads the list `after` seconds into the chat.
        func read(_ after: TimeInterval) -> Task<Void, Never> {
            now = opened.addingTimeInterval(after)
            return Task { await lists.load(key, session) }
        }

        func answer(_ i: Int, _ said: Said) { held.answer(i, said.json) }

        var rows: [String]? { lists.models(key, session)?.map(\.id) }
        var usedUp: Bool { PromptItems.unavailable("claude-fable-5-2", list: lists.models(key, session)) != nil }
    }

    /// What the hub says of Fable.
    enum Said {
        case usedUp, runs, nothing

        var json: String? {
            guard self != .nothing else { return nil }
            let mark = self == .usedUp ? #","unavailable_models":{"claude-fable-5-2":null}"# : ""
            return #"{"agent":"claude","models":[{"id":"default","name":"Default","default":true},{"id":"claude-fable-5-2","name":"Fable 5.2"}]\#(mark)}"#
        }
    }

    /// A chat asks again after a minute, an answer can take longer: the read asked last counts, whatever the earlier one
    /// brings after it, a failure too.
    @Test(arguments: [(Said.runs, Said.usedUp), (.runs, .nothing), (.usedUp, .runs), (.usedUp, .nothing)])
    func anEarlierReadChangesNothingOnceALaterOneIsAsked(later: Said, earlier: Said) async throws {
        let chat = SlowReads(try session())
        let first = chat.read(0)
        #expect(await chat.held.asked(1))
        let second = chat.read(61)
        #expect(await chat.held.asked(2))
        chat.answer(1, later)
        await second.value
        #expect(chat.usedUp == (later == .usedUp))
        chat.answer(0, earlier)
        await first.value
        #expect(chat.usedUp == (later == .usedUp) && chat.rows == ["default", "claude-fable-5-2"])
        // Nor does it make the later one's answer be asked for again before its minute is over.
        let third = chat.read(62)
        #expect(await chat.held.asked(3, within: .milliseconds(100)) == false)
        if await chat.held.asked(3, within: .zero) { chat.answer(2, later) }
        await third.value
    }

    /// An earlier read that ends while the later one is still out leaves the asking to it, too.
    @Test func theLaterReadIsStillWaitedFor() async throws {
        let chat = SlowReads(try session())
        let first = chat.read(0)
        #expect(await chat.held.asked(1))
        let second = chat.read(61)
        #expect(await chat.held.asked(2))
        chat.answer(0, .usedUp)
        await first.value
        #expect(chat.rows == nil)
        chat.answer(1, .runs)
        await second.value
        #expect(chat.rows == ["default", "claude-fable-5-2"] && !chat.usedUp)
    }

    /// The chat was left, or covered, and the answer comes all the same: nothing is written, and the next chat asks at once.
    @Test func aReadNobodyWaitsForWritesNothing() async throws {
        let chat = SlowReads(try session())
        let left = chat.read(0)
        #expect(await chat.held.asked(1))
        left.cancel()
        chat.answer(0, .usedUp)
        await left.value
        #expect(chat.rows == nil)
        let next = chat.read(1)
        #expect(await chat.held.asked(2))
        chat.answer(1, .runs)
        await next.value
        #expect(chat.rows == ["default", "claude-fable-5-2"] && !chat.usedUp)
    }

    /// Paired anew while the read was out: that answer was the last hub's.
    @Test func theLastHubsAnswerIsNotTheNewOnes() async throws {
        let chat = SlowReads(try session())
        let before = chat.read(0)
        #expect(await chat.held.asked(1))
        chat.link = NSObject()
        chat.answer(0, .usedUp)
        await before.value
        #expect(chat.rows == nil)
        let next = chat.read(1)
        #expect(await chat.held.asked(2))
        chat.answer(1, .runs)
        await next.value
        #expect(chat.rows == ["default", "claude-fable-5-2"] && !chat.usedUp)
    }

    #if os(iOS)
    /// More or a pin over the phone's Agents page, which stays the picked one: the chat under it asks nothing and gives
    /// up what was out; back at the chat it asks at once.
    @Test func aCoveredChatAsksNothingUntilItIsBack() async throws {
        let hub = FakeHub(), path = "/api/v1/machines/box/launchers/claude/models"
        var givenUp = 0
        hub.onAsync("GET", path) { _ in
            do { try await Task.sleep(for: .seconds(60)) } catch { givenUp += 1 }
            throw CancellationError()
        }
        func settles(_ what: () -> Bool) async -> Bool {
            for _ in 0..<150 where !what() { try? await Task.sleep(for: .milliseconds(20)) }
            return what()
        }
        let asked = { hub.sent("GET", path).count }
        let shell = ShellState(page: 1)
        let chat = Color.clear
            .modifier(RunningModelsKeptFresh(key: SessionKey(machineID: "box", sessionID: "s1"), session: try session(),
                                             lists: RunningModelLists(deps: .init(api: { _ in hub.client }))))
            .modifier(ShellPageSlide(shell: shell, index: 1))
            .environment(\.scenePhase, .active)
        let scene = try #require(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first)
        let window = UIWindow(windowScene: scene)
        window.rootViewController = UIHostingController(rootView: chat)
        window.isHidden = false
        defer {
            window.isHidden = true
            window.rootViewController = nil
        }
        #expect(await settles { asked() == 1 })

        shell.showMore()
        #expect(await settles { givenUp == 1 }, "the read that was out went on under More")
        try await Task.sleep(for: .milliseconds(1500)) // the wait for the next one is at least a second
        #expect(asked() == 1)
        shell.leaveMore()
        #expect(await settles { asked() == 2 }, "back at the chat it was not asked again")

        shell.pinShown = "example"
        #expect(await settles { givenUp == 2 }, "the read that was out went on under a pin")
        #expect(asked() == 2)
        shell.pinShown = nil
        #expect(await settles { asked() == 3 })
    }
    #endif
}
