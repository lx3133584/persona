import Foundation
import Testing
@testable import Persona
import PersonaWire

/// Replays spec/fixtures/usage-windows/accounts.json, which the hub and the web replay too (devices.TestUsageAccountsFixture,
/// usage-accounts-fixture.test.tsx): which accounts each place lists, in what order, and which window it reads.
@MainActor
struct UsageAccountsFixtureTests {
    nonisolated struct Fixture: Decodable {
        var now: String
        var scenes: [Scene]
        var resets: [Reset]
    }

    nonisolated struct Scene: Decodable, CustomTestStringConvertible, Sendable {
        var name: String
        var accounts: [UsageAccount]
        var tightest: [String: Tightest?]
        var sidebar: [Row]
        var resources: [String]
        var overview: Overview
        var cards: [Card]
        var shown: [String: [String: String]]?

        var testDescription: String { name }

        /// The accounts as a hub that picks the window answers them; `marked` false, as an older one does.
        func answered(marked: Bool) -> [UsageAccount] {
            accounts.map { a in
                var a = a
                if marked, let at = (tightest[a.id] ?? nil)?.window { a.windows[at].tightest = true }
                return a
            }
        }
    }

    nonisolated struct Tightest: Decodable, Sendable {
        var window: Int
        var left: String
        var tone: String?
        var paused: Bool?
        var resetsAt: String
        enum CodingKeys: String, CodingKey { case window, left, tone, paused; case resetsAt = "resets_at" }
    }

    nonisolated struct Row: Decodable, Equatable, Sendable {
        var account: String
        var left: String?
        var balance: String?
        var text: String?
    }

    nonisolated struct Overview: Decodable, Sendable {
        var account: String
        var left: String
        var resetsAt: String
        enum CodingKeys: String, CodingKey { case account, left; case resetsAt = "resets_at" }
    }

    nonisolated struct Card: Decodable, Equatable, Sendable {
        var provider: String
        var accounts: [String]
        var historical: [String]
    }

    nonisolated struct Reset: Decodable, Sendable {
        var now: String
        var at: String
        var words: String
        var timeline: [Double]
        enum CodingKeys: String, CodingKey { case now, at, timeline; case words = "zh-Hans" }
    }

    nonisolated static func fixture() throws -> Fixture {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        return try JSON.decoder.decode(Fixture.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/usage-windows/accounts.json")))
    }

    nonisolated static let scenes = (try? fixture().scenes) ?? []
    private let now = (try? Self.fixture()).flatMap { JSON.parseDate($0.now) } ?? .distantPast

    @Test func theFixtureIsThere() throws {
        #expect(try Self.fixture().scenes.count == Self.scenes.count && !Self.scenes.isEmpty)
    }

    @Test(arguments: scenes, [true, false])
    func readsOneWindowOfEachAccount(_ scene: Scene, marked: Bool) throws {
        let live = UsageWindows.live(scene.answered(marked: marked), now: now)
        for (id, want) in scene.tightest {
            let account = live.first { $0.id == id }
            let window = account.flatMap(UsageWindows.tightestWindow)
            guard let want else {
                #expect(window == nil, "\(id)")
                continue
            }
            let got = try #require(window, "\(id)")
            let given = try #require(scene.accounts.first { $0.id == id }).windows[want.window]
            #expect(got.key == given.key && got.resetsAt == JSON.parseDate(want.resetsAt), "\(id)")
            #expect(UsageWindows.percentText(UsageWindows.remainingPercent(got.usedPercent)) == want.left, "\(id)")
            let meter = UsageWindows.meter(got, scale: .remaining)
            #expect(meter.paused == (want.paused ?? false), "\(id)")
            if let tone = want.tone { #expect("\(meter.tone)" == tone, "\(id)") }
        }
    }

    @Test(arguments: scenes)
    func listsAndOrdersTheAccounts(_ scene: Scene) throws {
        let accounts = scene.answered(marked: true)
        let displayed = UsageWindows.displayed(accounts, now: now)
        let cards = UsageWindows.groups(displayed).map { g in Card(provider: g.provider, accounts: g.accounts.map(\.id), historical: g.historical.map(\.id)) }
        #expect(cards == scene.cards)
        #expect(UsageWindows.sortedByTightest(displayed).map(\.id) == scene.resources)
        for (id, windows) in scene.shown ?? [:] {
            let account = try #require(displayed.first { $0.id == id }, "\(id)")
            let texts = account.windows.map { ($0.label, UsageWindows.percentText(UsageWindows.remainingPercent($0.usedPercent))) }
            #expect(Dictionary(uniqueKeysWithValues: texts) == windows, "\(id)")
        }
        // The tile shows the first of them that has a window.
        let first = scene.resources.first { id in displayed.contains { $0.id == id && !$0.isBalance && !$0.windows.isEmpty } }
        #expect(ResourcesQuotaTile.tightest(accounts, now: now)?.accountID == first)
    }

    @Test(arguments: scenes)
    func overviewNamesTheWindowItsPercentIsOf(_ scene: Scene) throws {
        let quota = try #require(OverviewSummary.Tokens.compute(hours: nil, accounts: scene.answered(marked: true), now: now).tightestQuota)
        #expect(quota.account.id == scene.overview.account)
        #expect(UsageWindows.percentText(quota.remainingPercent) == scene.overview.left)
        #expect(quota.window.resetsAt == JSON.parseDate(scene.overview.resetsAt))
    }

    @Test(arguments: scenes)
    func theSidebarSaysWhatNeedsALook(_ scene: Scene) {
        let rows = UsageWindows.sidebar(scene.answered(marked: true), now: now).map { item in
            switch item {
            case .window(let a, let w): Row(account: a.id, left: UsageWindows.percentText(UsageWindows.remainingPercent(w.usedPercent)))
            case .balance(let a): Row(account: a.id, balance: a.balance?.text)
            case .line(let a, let line): Row(account: a.id, text: line)
            case .historical(let a): Row(account: a.id, text: "historical")
            }
        }
        #expect(rows == scene.sidebar)
    }

    @Test func timesToAResetHaveNoEmptyUnits() throws {
        let parser = DateFormatter()
        parser.locale = Locale(identifier: "en_US_POSIX")
        parser.dateFormat = "yyyy-MM-dd'T'HH:mm:ss"
        for c in try Self.fixture().resets {
            let now = try #require(parser.date(from: c.now)), at = try #require(parser.date(from: c.at))
            // The clock as this device writes it (12 or 24 hours).
            let clock = String(c.at.dropFirst(11).prefix(5))
            let want = c.words.replacing(clock, with: at.formatted(date: .omitted, time: .shortened))
            #expect(UsageWindows.resetLabel(at, now: now) == want, "\(c.at)")
            guard !c.timeline.isEmpty else { continue }
            let units = UsageWindows.shortDuration(at.timeIntervalSince(now)).split { !($0.isNumber || $0 == ".") }.compactMap { Double($0) }
            #expect(units == c.timeline, "\(c.at)")
        }
    }

    /// Nothing known but a saved session: the sidebar says that instead of a warning about an account.
    @Test func aSavedSessionAloneIsNoWarning() throws {
        let scene = try #require(Self.scenes.first { $0.accounts.contains { $0.id == "session" } })
        let saved = scene.accounts.filter { $0.id == "session" }
        #expect(UsageWindows.sidebar(saved, now: now) == UsageWindows.listed(saved, now: now).map { .historical($0) })
    }
}
