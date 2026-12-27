import Foundation
import PersonaWire
import Testing
@testable import Persona

/// Replays spec/fixtures/usage-windows/seats.json, which the web's provider cards (usage-seats-fixture.test.tsx) replay too:
/// how an Antigravity account is used now, and what a quota board says of a seat and of the windows it does not have.
@MainActor struct UsageSeatsFixtureTests {
    nonisolated struct Fixture: Decodable {
        var now: Date
        var timezone: String
        var scenes: [Scene]
    }

    nonisolated struct Scene: Decodable {
        var name: String
        var accounts: [UsageAccount]
        var says: [String: Says]
    }

    nonisolated struct Says: Decodable, Equatable {
        struct Line: Decodable, Equatable {
            var state: String
            var text: String
        }
        var use: Line?
        var seat: Line?
        var credits: String?
        var selected: String?
        var missing: [[String]]?
    }

    /// What the card has of one account (`UsageAccountBlock`), in the fixture's words.
    private static func said(_ a: UsageAccount, of accounts: [UsageAccount], now: Date, calendar: Calendar) -> Says {
        let use = UsageWindows.accountUseLine(a.use, accountsWithUse: accounts.count { $0.use != nil }, now: now, calendar: calendar)
        let selected = UsageWindows.selectedOn(a, use: use)
        let missing = UsageWindows.missingWindows(a).map { [$0.label, $0.text] }
        return Says(use: use.map { .init(state: String(describing: $0.tone), text: $0.text) },
                    seat: a.board?.state.map { .init(state: $0.rawValue, text: UsageWindows.seatLabel($0)) },
                    credits: a.board?.resetCredits.map(UsageWindows.resetCreditsLabel),
                    selected: selected.isEmpty ? nil : selected, missing: missing.isEmpty ? nil : missing)
    }

    @Test func aCardSaysWhatTheWebsDoes() throws {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let f = try JSON.decoder.decode(Fixture.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/usage-windows/seats.json")))
        #expect(f.scenes.count >= 11)
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = try #require(TimeZone(identifier: f.timezone))
        for scene in f.scenes {
            // The cards the page draws: one per provider, with only that provider's accounts counted for standby.
            let cards = UsageWindows.groups(scene.accounts)
            #expect(Set(cards.flatMap(\.accounts).map(\.id)) == Set(scene.says.keys), "\(scene.name)")
            for card in cards {
                for a in card.accounts {
                    #expect(Self.said(a, of: card.accounts, now: f.now, calendar: calendar) == scene.says[a.id], "\(scene.name): \(a.id)")
                }
            }
        }
    }
}
