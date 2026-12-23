import Foundation
import Testing
@testable import Persona
import PersonaWire

/// The shared cases of asking the hub again through a gap (spec/fixtures/request-retry), played against the real
/// `APIClient`, `AppModel.interrupt`, which asks once, and the older page a chat asks for again by itself.
@MainActor
@Suite(.serialized)
struct RequestRetryTests {
    nonisolated static let doc: JSONValue = {
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appending(path: "spec/fixtures/request-retry/cases.json")
        return (try? Data(contentsOf: url)).flatMap { try? JSONDecoder().decode(JSONValue.self, from: $0) } ?? .object([:])
    }()
    nonisolated static func names(_ group: String) -> [String] { doc[group]?.array?.compactMap { $0["name"]?.string } ?? [] }
    static func find(_ group: String, _ name: String) throws -> JSONValue {
        try #require(doc[group]?.array?.first { $0["name"]?.string == name })
    }

    /// What each try meets, in order; every request is noted with its op id.
    final class Gap {
        private var meets: [JSONValue]
        private(set) var ops: [String?] = []
        init(_ c: JSONValue) { meets = c["meets"]?.array ?? [] }

        func answer(_ req: LocalRequest) throws -> Data {
            ops.append(req.headers["X-Persona-Op-Id"])
            guard !meets.isEmpty else { throw APIError(status: 500, message: "one request more than the case has") }
            let m = meets.removeFirst()
            guard let status = m["status"]?.int else { throw URLError(.cannotConnectToHost) }
            let data = try m["body"]?.string.map { Data($0.utf8) } ?? JSONEncoder().encode(m["body"] ?? .object([:]))
            if (200..<300).contains(status) { return data }
            throw APIError(status: status, message: APIError.message(in: data) ?? "HTTP \(status)", fields: APIError.fields(in: data))
        }
    }

    @Test func theFixtureIsThere() {
        #expect(Self.names("read").count >= 6 && Self.names("stop").count >= 7 && Self.names("older_page").count >= 6)
        #expect(APIClient.readRetryWaits == Self.doc["read_waits_ms"]?.array?.compactMap(\.int).map { Double($0) / 1000 })
        #expect(OpRetry.stopLimit == Self.doc["stop_limit_s"]?.int.map(Double.init))
        #expect(AppModel.olderPageLimit == Self.doc["older_page_limit_s"]?.int.map { .seconds($0) })
    }

    @Test(arguments: names("read")) func read(_ name: String) async throws {
        let c = try Self.find("read", name), gap = Gap(c), hub = FakeHub()
        hub.on("GET", "/api/v1/sessions") { try gap.answer($0) }
        var client = hub.client
        client.readRetries = APIClient.readRetryWaits
        let start = ContinuousClock.now
        let ok = (try? await client.request("GET", "/api/v1/sessions")) != nil
        #expect(ok == c["ok"]?.bool)
        #expect(gap.ops.count == c["tries"]?.int)
        let waited = Double(try #require(Self.doc["read_waits_ms"]?.array).prefix(gap.ops.count - 1).compactMap(\.int).reduce(0, +)) / 1000
        #expect(ContinuousClock.now - start >= .seconds(waited))
    }

    /// All of a read's tries stay within its own time.
    @Test func aReadsTriesShareItsTime() async {
        let hub = FakeHub()
        hub.on("GET", "/api/v1/sessions") { _ in throw URLError(.cannotConnectToHost) }
        var client = hub.client
        client.readRetries = [0.1, 5]
        await #expect(throws: URLError.self) { try await client.request("GET", "/api/v1/sessions", timeout: 1) }
        let tries = hub.sent("GET", "/api/v1/sessions")
        #expect(tries.count == 2 && tries[0].timeout == 1 && tries[1].timeout < 1)
    }

    private func app(_ hub: FakeHub, id: String) throws -> (AppModel, SessionKey) {
        let model = AppModel(stateFolder: FileManager.default.temporaryDirectory.appending(path: "request-retry-\(UUID().uuidString)"))
        model.forgetRestoredForTests()
        model.apiForTests = hub.client
        let json = #"{"machine_id":"box","session_id":"\#(id)","title":"Agent","cwd":"/tmp/p","status":"working","state":"working"}"#
        let row = try JSON.decoder.decode(Session.self, from: Data(json.utf8))
        model.applySessions([row.key.machineRef: [row]])
        return (model, row.key)
    }

    /// Waits, on the wall clock, until `what` holds; the app's own waits are on the test's clock.
    private func settle(_ what: () -> Bool) async throws {
        for _ in 0..<300 where !what() { try await Task.sleep(for: .milliseconds(10)) }
        try await Task.sleep(for: .milliseconds(60)) // it sleeps on the test's clock by now, asked too often, or is done
    }

    /// Asked once whatever it meets, over within its time from the tap, and a failure is said.
    @Test(arguments: names("stop")) func stop(_ name: String) async throws {
        let c = try Self.find("stop", name), hub = FakeHub(), clock = SyncClock()
        let limit = try #require(Self.doc["stop_limit_s"]?.int), after = c["meet"]?.string == "silence" ? limit : c["after_s"]?.int ?? 0
        let gap = Gap(.object(["meets": .array([try #require(c["meet"])])]))
        hub.onAsync("POST", "/api/v1/sessions/box/\(name)/interrupt") { req in
            try await clock.sleep(for: .seconds(c["meet"]?.string == "silence" ? 86_400 : after))
            return try gap.answer(req)
        }
        let (model, key) = try app(hub, id: name)
        model.clock = clock
        let asked = { hub.sent("POST", "/api/v1/sessions/box/\(name)/interrupt") }
        var over = false
        let stop = Task { await model.interrupt(key); over = true }
        try await settle { !asked().isEmpty }
        if after > 0 {
            clock.advance(by: .seconds(after - 1))
            try await settle { over }
            #expect(!over && model.toast == nil)
            clock.advance(by: .seconds(1))
        }
        await stop.value
        #expect((model.toast?.style == .error) == (c["end"]?.string == "failed"))
        for _ in 0..<4 {
            clock.advance(by: .seconds(150)) // no other try, whatever runs by then
            try await Task.sleep(for: .milliseconds(20))
        }
        #expect(asked().count == 1 && asked().first?.headers["X-Persona-Op-Id"]?.isEmpty == false)
        #expect(model.interrupting.isEmpty)
    }

    /// The way to the hub counts too, and work that does not answer its cancellation is left behind.
    @Test func aLimitCountsTheWholeWork() async {
        let clock = SyncClock(), never = AsyncStream<Void>.makeStream()
        let run = Task {
            try await OpRetry.within(.seconds(60), clock: clock) {
                await withCheckedContinuation { (go: CheckedContinuation<Void, Never>) in
                    Task.detached { for await _ in never.stream {}; go.resume() }
                }
            }
        }
        for _ in 0..<5 { try? await Task.sleep(for: .milliseconds(20)); clock.advance(by: .seconds(12)) }
        await #expect(throws: URLError(.timedOut)) { try await run.value }
        never.continuation.finish()
    }

    /// A message written while a Stop is on its way does not wait for it.
    @Test func aStopHoldsBackNoMessage() async throws {
        let hub = FakeHub(), clock = SyncClock()
        hub.onAsync("POST", "/api/v1/sessions/box/then/interrupt") { _ in
            try await clock.sleep(for: .seconds(30))
            return Data("{}".utf8)
        }
        hub.on("POST", "/api/v1/sessions/box/then/messages", json: #"{"ok":true}"#)
        let (model, key) = try app(hub, id: "then")
        model.linksUpForTests = true
        model.clock = clock
        let stop = Task { await model.interrupt(key) }
        try await settle { !hub.sent("POST", "/api/v1/sessions/box/then/interrupt").isEmpty }
        #expect(model.sendNow(key, text: "Now write the notes"))
        try await settle { model.chat(key).pending.first?.state == .waiting } // no socket here: the outbox sends it
        model.flushOutbox()
        try await settle { !hub.sent("POST", "/api/v1/sessions/box/then/messages").isEmpty }
        #expect(hub.sent("POST", "/api/v1/sessions/box/then/messages").count == 1 && !model.interrupting.isEmpty)
        clock.advance(by: .seconds(30))
        await stop.value
    }

    /// The row and the chat both offer Stop: asked twice while it is on its way, it is one.
    @Test func stopAskedTwiceIsOne() async throws {
        let hub = FakeHub()
        hub.onAsync("POST", "/api/v1/sessions/box/twice/interrupt") { _ in
            try await Task.sleep(for: .milliseconds(100))
            return Data("{}".utf8)
        }
        let (model, key) = try app(hub, id: "twice")
        async let a: Void = model.interrupt(key)
        async let b: Void = model.interrupt(key)
        _ = await (a, b)
        #expect(hub.sent("POST", "/api/v1/sessions/box/twice/interrupt").count == 1)
    }

    /// The older page while the hub is away: asked for again by itself after 3 s, 6 s, 12 s… while the list's far end is on
    /// screen, its failure said once; no more once the page is there, the hub refused it, or five minutes went by since the
    /// first request, which one still under way does not outlast.
    @Test(arguments: names("older_page")) func theOlderPage(_ name: String) async throws {
        let c = try Self.find("older_page", name), hub = FakeHub(), clock = SyncClock(), takes = c["takes_s"]?.int ?? 0
        var meets = try #require(c["meets"]?.array), tries = 0
        hub.onAsync("GET", "/api/v1/sessions/box/\(name)/items") { req in
            tries += 1
            if takes > 0 { try await clock.sleep(for: .seconds(takes)) }
            guard !meets.isEmpty else { throw APIError(status: 500, message: "one read more than the case has") }
            if meets[0].string == "page" {
                return Data(#"{"items":[{"id":"3#0","seq":3,"role":"assistant","kind":"text","text":"Older"}],"has_more":false,"history":"h","to_seq":8}"#.utf8)
            }
            return try Gap(.object(["meets": .array([meets.removeFirst()])])).answer(req)
        }
        let (model, key) = try app(hub, id: name)
        let store = model.chat(key), limit = try #require(Self.doc["older_page_limit_s"]?.int)
        model.clock = clock
        store.apply([Item(id: "8#0", seq: 8, role: "assistant", kind: .text, text: "Latest")], span: ItemSpan(history: "h", from: nil, to: 8), backlog: true, hasMore: true)
        var over = false, spent = 0, toasts = 0
        let loading = Task { await model.keepLoadingOlder(key); over = true }
        func pass(_ s: Int) {
            clock.advance(by: .seconds(s))
            spent += s
        }
        let waits = try #require(c["asked_after_s"]?.array).compactMap(\.int)
        for (n, wait) in waits.enumerated() {
            if wait > 0 {
                pass(wait - 1)
                try await settle { tries > n }
                #expect(tries == n, "not before \(wait) s")
                pass(1)
            }
            try await settle { tries > n }
            #expect(tries == n + 1)
            if takes > 0 {
                let left = min(takes, limit - spent)
                pass(left - 1)
                try await settle { over }
                #expect(!over && store.isLoadingOlder, "still under way")
                pass(1)
                try await settle { !store.isLoadingOlder }
            }
            if model.toast != nil { toasts += 1; model.toast = nil }
        }
        try await settle { over }
        #expect(over, "it is done by itself")
        #expect(tries == waits.count && toasts <= 1 && spent <= limit)
        #expect((store.items.map(\.seq) == [3, 8]) == (c["comes"]?.bool == true))
        loading.cancel()
    }

    /// Off screen, it stops asking.
    @Test func theOlderPageIsLeftOnceItsEndIsOffScreen() async throws {
        let hub = FakeHub()
        hub.on("GET", "/api/v1/sessions/box/gone/items") { _ in throw URLError(.cannotConnectToHost) }
        let (model, key) = try app(hub, id: "gone")
        model.clock = SyncClock()
        model.chat(key).apply([Item(id: "8#0", seq: 8, role: "assistant", kind: .text, text: "Latest")], span: ItemSpan(history: "h", from: nil, to: 8), backlog: true, hasMore: true)
        let loading = Task { await model.keepLoadingOlder(key) }
        for _ in 0..<200 where hub.sent("GET", "/api/v1/sessions/box/gone/items").isEmpty { try await Task.sleep(for: .milliseconds(10)) }
        loading.cancel()
        await loading.value
        #expect(hub.sent("GET", "/api/v1/sessions/box/gone/items").count == 1)
    }
}
