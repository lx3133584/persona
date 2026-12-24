import Foundation
import Testing
@testable import Persona

/// Refresh now, the quota cards pulled down (docs/server/usage-windows.md "Refresh now"), against hubs in memory.
@MainActor
struct UsageRefreshTests {
    private static let windows = "/api/v1/usage/windows"
    private static let refresh = "/api/v1/usage/windows/refresh"

    private static func answer(_ used: Int, canRefresh: Bool = true) -> String {
        """
        {"accounts":[{"id":"a","provider":"claude","name":"Example","windows":[{"label":"5h","window_minutes":300,"used_percent":\(used)}]}]\(canRefresh ? #","can_refresh":true"# : "")}
        """
    }

    private func hubs(_ some: [String: FakeHub]) -> UsageWindowsStore.Hubs {
        .init(groups: some.keys.sorted(), multi: some.count > 1, up: some.mapValues(\.client))
    }

    private func used(_ store: UsageWindowsStore) -> [Double] { store.accounts.flatMap { $0.windows.map(\.usedPercent) } }

    @Test func theAnswerReplacesTheNumbers() async {
        let hub = FakeHub(), store = UsageWindowsStore()
        hub.on("GET", Self.windows, json: Self.answer(40))
        hub.on("POST", Self.refresh, json: Self.answer(75))
        await store.load(hubs(["h": hub]))
        #expect(used(store) == [40])
        await store.pulled(hubs(["h": hub]))
        #expect(used(store) == [75] && !store.refreshFailed && !store.refreshing)
    }

    @Test func aFailureKeepsTheNumbersAndSaysSo() async {
        let hub = FakeHub(), store = UsageWindowsStore()
        hub.on("GET", Self.windows, json: Self.answer(40))
        hub.on("POST", Self.refresh) { _ in throw APIError(status: 503, message: "no computer answered") }
        await store.load(hubs(["h": hub]))
        await store.refresh(hubs(["h": hub]))
        #expect(used(store) == [40] && store.refreshFailed)
        await store.load(hubs(["h": hub])) // newer numbers have come since
        #expect(!store.refreshFailed)
    }

    @Test func anOlderHubIsNotAsked() async {
        let old = FakeHub(), new = FakeHub(url: "https://new.invalid"), store = UsageWindowsStore()
        old.on("GET", Self.windows, json: Self.answer(10, canRefresh: false))
        new.on("GET", Self.windows, json: Self.answer(20))
        new.on("POST", Self.refresh, json: Self.answer(30))
        await store.load(hubs(["old": old]))
        await store.pulled(hubs(["old": old])) // read as ever
        #expect(old.sent("GET", Self.windows).count == 2)
        await store.load(hubs(["new": new, "old": old]))
        await store.pulled(hubs(["new": new, "old": old]))
        #expect(used(store) == [30, 10] && !store.refreshFailed)
        #expect(old.sent("POST", Self.refresh).isEmpty)
    }

    @Test func aLoadAskedForBeforeNeverWritesOverIt() async {
        let hub = FakeHub(), store = UsageWindowsStore(), all = hubs(["h": hub])
        hub.on("GET", Self.windows, json: Self.answer(40))
        await store.load(all)
        hub.on("POST", Self.refresh, json: Self.answer(75))
        hub.onAsync("GET", Self.windows) { _ in
            await store.refresh(all) // the refresh starts and ends while this answer is on its way
            return Data(Self.answer(41).utf8)
        }
        await store.load(all)
        #expect(used(store) == [75])
        #expect(hub.sent("POST", Self.refresh).count == 1)
    }

    /// The sidebar and Resources turn due together: one request, whose answer both have; the next one asks again.
    @Test func whoeverAsksMeanwhileSharesTheRead() async {
        let hub = FakeHub(), store = UsageWindowsStore(), all = hubs(["h": hub])
        hub.onAsync("GET", Self.windows) { _ in
            try await Task.sleep(for: .milliseconds(100))
            return Data(Self.answer(40).utf8)
        }
        async let sidebar: Void = store.load(all)
        async let resources: Void = store.load(all)
        _ = await (sidebar, resources)
        #expect(hub.sent("GET", Self.windows).count == 1)
        #expect(used(store) == [40])
        await store.load(all)
        #expect(hub.sent("GET", Self.windows).count == 2)
    }

    /// The page that asked first goes away: the read is no less the other's.
    @Test func leavingThePageThatAskedTakesTheReadFromNobody() async {
        let hub = FakeHub(), store = UsageWindowsStore(), all = hubs(["h": hub])
        hub.onAsync("GET", Self.windows) { _ in
            try await Task.sleep(for: .milliseconds(100))
            return Data(Self.answer(40).utf8)
        }
        let first = Task { await store.load(all) }
        while hub.sent("GET", Self.windows).isEmpty { await Task.yield() }
        let second = Task { await store.load(all) }
        await Task.yield()
        first.cancel()
        await second.value
        #expect(used(store) == [40])
        #expect(hub.sent("GET", Self.windows).count == 1)
    }

    /// Everyone who asked has left: the read ends with them, and one that comes all the same writes nothing.
    @Test func aReadNobodyWaitsForWritesNothing() async {
        let held = HeldHub("GET", Self.windows), store = UsageWindowsStore(), all = hubs(["h": held.hub])
        let first = Task { await store.load(all) }
        #expect(await held.asked(1))
        let second = Task { await store.load(all) }
        await Task.yield()
        first.cancel()
        second.cancel()
        try? await Task.sleep(for: .milliseconds(20))
        held.answer(0, Self.answer(40))
        await first.value
        await second.value
        #expect(store.accounts.isEmpty && !store.answered)
        let next = Task { await store.load(all) }
        #expect(await held.asked(2))
        held.answer(1, Self.answer(41))
        await next.value
        #expect(used(store) == [41])
    }

    /// The page left behind asked one hub, the one in front asks two: once that answer is in, the first one's, late or
    /// failed, takes neither hub's numbers away.
    @Test(arguments: [true, false], [true, false])
    func aLatePageNeverTakesTheNewOnesNumbersAway(left: Bool, fails: Bool) async {
        let one = HeldHub("GET", Self.windows), two = FakeHub(url: "https://two.invalid"), store = UsageWindowsStore()
        two.on("GET", Self.windows, json: Self.answer(30))
        let old = Task { await store.load(hubs(["one": one.hub])) }
        #expect(await one.asked(1))
        if left { old.cancel() }
        let new = Task { await store.load(hubs(["one": one.hub, "two": two])) }
        #expect(await one.asked(2))
        one.answer(1, Self.answer(20))
        await new.value
        #expect(used(store) == [20, 30])
        one.answer(0, fails ? nil : Self.answer(10))
        await old.value
        #expect(used(store) == [20, 30])
        #expect(store.accounts.map(\.id) == ["one|a", "two|a"])
    }

    /// The same hubs, one of which was not up yet when the first page asked.
    @Test func aHubThatCameUpMeanwhileIsNotReadOver() async {
        let one = HeldHub("GET", Self.windows), two = FakeHub(url: "https://two.invalid"), store = UsageWindowsStore()
        two.on("GET", Self.windows, json: Self.answer(30))
        var before = hubs(["one": one.hub, "two": two])
        before.up["two"] = nil
        let first = Task { await store.load(before) }
        #expect(await one.asked(1))
        let second = Task { await store.load(hubs(["one": one.hub, "two": two])) }
        #expect(await one.asked(2))
        one.answer(1, Self.answer(20))
        await second.value
        one.answer(0, Self.answer(10))
        await first.value
        #expect(used(store) == [20, 30])
    }

    /// Paired anew while a read or a Refresh now was out: that answer was the last hub's, and the hub there is now is
    /// asked at once. A new address of the same hub is no other hub.
    @Test(arguments: [false, true]) func theLastHubsAnswerIsNotTheNewOnes(refreshing: Bool) async throws {
        let original = PairedHub(config: ServerConfig(url: try #require(URL(string: "https://home.example.invalid")), token: "fixture"), group: "")
        let defaults = try #require(UserDefaults(suiteName: UUID().uuidString))
        let folder = FileManager.default.temporaryDirectory.appending(path: "usage-refresh-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: folder) }
        let model = AppModel(stateFolder: folder, readHubRegistry: { .registry(HubRegistry(hubs: [original])) }, hubSelectionDefaults: defaults)
        model.saveRegistryForTests = { _ in }
        let store = UsageWindowsStore(), hub = FakeHub()
        hub.on("GET", Self.windows, json: Self.answer(40))
        try #require(model.link("")).transportForTests = hub.client.transport
        await store.load(model)
        #expect(used(store) == [40])

        let held = HeldHub(refreshing ? "POST" : "GET", refreshing ? Self.refresh : Self.windows)
        try #require(model.link("")).transportForTests = held.hub.client.transport
        let read = Task { if refreshing { await store.pulled(model) } else { await store.load(model) } }
        #expect(await held.asked(1))
        var replacement = original
        replacement.config.token = "replacement-fixture"
        model.registry.hubs = [replacement]
        model.buildLinks()
        let next = FakeHub()
        next.on("GET", Self.windows, json: Self.answer(20))
        try #require(model.link("")).transportForTests = next.client.transport
        held.answer(0, Self.answer(75))
        await read.value
        #expect(used(store) == [20])
        #expect(next.sent("GET", Self.windows).count == 1)
    }

    /// Other hubs than the ones being asked are asked for themselves.
    @Test func anotherHubIsNotLeftOut() async {
        let one = FakeHub(), two = FakeHub(url: "https://two.invalid"), store = UsageWindowsStore()
        one.onAsync("GET", Self.windows) { _ in
            try await Task.sleep(for: .milliseconds(100))
            return Data(Self.answer(10).utf8)
        }
        two.on("GET", Self.windows, json: Self.answer(20))
        async let before: Void = store.load(hubs(["one": one]))
        async let after: Void = store.load(hubs(["one": one, "two": two]))
        _ = await (before, after)
        #expect(two.sent("GET", Self.windows).count == 1)
    }

    @Test func oneAtATime() async {
        let hub = FakeHub(), store = UsageWindowsStore(), all = hubs(["h": hub])
        hub.on("GET", Self.windows, json: Self.answer(40))
        await store.load(all)
        hub.onAsync("POST", Self.refresh) { _ in
            #expect(store.refreshing)
            await store.refresh(all)
            await store.load(all)
            return Data(Self.answer(75).utf8)
        }
        await store.refresh(all)
        #expect(hub.sent("POST", Self.refresh).count == 1 && hub.sent("GET", Self.windows).count == 1)
        #expect(used(store) == [75])
    }
}
