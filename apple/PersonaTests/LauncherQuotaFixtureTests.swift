import Foundation
import PersonaWire
import Testing
@testable import Persona

/// Replays spec/fixtures/usage-windows/launchers.json, which the hub and the web replay too (quota.TestShownFixture,
/// launcher-quota-fixture.test.tsx): the week beside a launcher, the window Settings shows, why a model can't be picked,
/// and which IDs typed for a new agent can be started.
@MainActor
struct LauncherQuotaFixtureTests {
    private static func fixture() throws -> [String: Any] {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let data = try Data(contentsOf: repo.appending(path: "spec/fixtures/usage-windows/launchers.json"))
        return try #require(try JSONSerialization.jsonObject(with: data) as? [String: Any])
    }

    private static func decode<T: Decodable>(_ type: T.Type, _ value: Any) throws -> T {
        try JSON.decoder.decode(type, from: JSONSerialization.data(withJSONObject: value))
    }

    #if os(iOS)
    @Test func settingsShowsTheWindowTheHubPicks() throws {
        let reports = try #require(try Self.fixture()["reports"] as? [[String: Any]])
        for c in reports {
            let name = c["name"] as? String ?? ""
            let report = try #require(c["report"] as? [String: Any])
            let want = try #require(c["tightest"] as? [String: Any])
            let weekly = c["weekly"] as? [String: Any]
            let left = try #require(want["remaining_percent"] as? Int)
            // The hub's pick, with the window's own amounts as its answer carries them.
            let pools = report["pools"] as? [[String: Any]] ?? []
            let windows = (report["budget"] as? [[String: Any]] ?? []) + pools.flatMap { pool in
                (pool["windows"] as? [[String: Any]] ?? []) + (pool["models"] as? [[String: Any]] ?? []).flatMap { $0["windows"] as? [[String: Any]] ?? [] }
            }
            let own = try #require(windows.first { $0["label"] as? String == want["label"] as? String && (left > 0 || $0["exhausted"] as? Bool == true) })
            var answer: [String: Any] = ["quota": report, "tightest": own.merging(want) { _, told in told }]
            if let weekly { answer["weekly"] = weekly }
            let decoded = try Self.decode(LauncherQuotaAnswer.self, answer)
            let card = try #require(LauncherQuotaSummary(decoded))
            // What the card draws is the hub's number and level as they are.
            let row = QuotaWindowRow(window: card.window, shown: card.shown, showsReset: false)
            #expect(row.window.label == want["label"] as? String, "\(name)")
            #expect(row.used.map { Int(($0 * 100).rounded()) } == 100 - left, "the bar: \(name)")
            #expect(row.level == want["level"] as? String, "\(name)")
            #expect(row.amount == c["zh-Hans"] as? String, "\(name)")
            #expect(decoded.weekly?.remainingPercent == weekly?["remaining_percent"] as? Int, "\(name)")
        }
    }
    #endif

    @Test func eachModelSaysWhyItCannotBePicked() throws {
        let models = try #require(try Self.fixture()["models"] as? [String: Any])
        let reasons = try #require(models["zh-Hans"] as? [String: String])
        var list = try #require(models["list"] as? [String: Any])
        // The fixture's times are the reader's own: as the hub sends them, in UTC.
        let local = DateFormatter()
        local.locale = Locale(identifier: "en_US_POSIX")
        local.dateFormat = "yyyy-MM-dd'T'HH:mm:ss"
        let now = try #require((models["now"] as? String).flatMap(local.date))
        let times = try #require(list["unavailable_models"] as? [String: Any])
        list["unavailable_models"] = try times.mapValues { value -> Any in
            guard let text = value as? String else { return NSNull() }
            return try #require(local.date(from: text)).formatted(.iso8601)
        }
        list["agent"] = "claude"
        list["models"] = try #require(list["models"] as? [[String: Any]]).map { $0.merging(["name": $0["id"] ?? ""]) { a, _ in a } }
        let decoded = try Self.decode(LauncherModels.self, list)
        let eight = try #require(local.date(from: "2027-01-01T08:00:00")).formatted(date: .omitted, time: .shortened)
        for m in decoded.models {
            #expect(m.quotaLimit?.reason(now: now) == reasons[m.id]?.replacing("08:00", with: eight), "\(m.id)")
        }
        #expect(PromptItems.unavailable("used-up", list: decoded.models) != nil && PromptItems.unavailable("open", list: decoded.models) == nil)
        #expect(PromptItems.modelPick("used-up", running: "open", list: decoded.models) == .keep)
        #expect(PromptItems.modelPick("open", running: "used-up", list: decoded.models) == .send("/model open"))
        // Typed for a new agent, by the list's button or New Agent's own; a setting for later takes them all.
        let start = LauncherModelChoice(list: decoded, startLauncher: Launcher(name: "claude")), setting = LauncherModelChoice(list: decoded)
        for (id, starts) in try #require(models["typed"] as? [String: Bool]) {
            #expect(start.blocks(id) == !starts && (start.startLimit(id) == nil) == starts, "\(id)")
            #expect(!setting.blocks(id), "\(id)")
        }
        // An older hub says nothing, and every model can be picked.
        list["unavailable_models"] = nil
        list["pending_quota_models"] = nil
        #expect(try Self.decode(LauncherModels.self, list).models.allSatisfy { $0.quotaLimit == nil })
    }
}
