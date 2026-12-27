import Foundation
import PersonaWire
import Testing
@testable import Persona

/// Replays spec/fixtures/hub-notice/cases.json, which the web (`hub-notice-fixture.test.ts`) replays too: which line about a
/// hub update stands over the Agents list, and what closing it remembers.
@MainActor struct HubNoticeFixtureTests {
    private struct Fixture: Decodable {
        struct Line: Decodable, Equatable {
            var kind: String
            var version: String
            var count: Int?
            var says: String?
        }
        struct Case: Decodable {
            var name: String
            var now: Date
            var status: HubUpdateStatus
            var dismissed: [String]?
            var shows: Line?
            var closes: String?
        }
        var timezone: String
        var cases: [Case]
    }

    private static func line(_ n: HubNotice) -> Fixture.Line? {
        switch n {
        case .clientCompatPaused(let version, _, let count, _): .init(kind: "client_compat_paused", version: version, count: count, says: HubNoticeRow.text(n))
        case .available(let version, _): .init(kind: "available", version: version)
        case .newImage(let version): .init(kind: "new_image", version: version)
        case .appTooOld, .hubTooOld, .updating, .rolledBack, .autoOn: nil
        }
    }

    @Test func theLineAndWhatClosingItRemembersAreTheWebs() throws {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let f = try JSON.decoder.decode(Fixture.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/hub-notice/cases.json")))
        #expect(f.cases.count > 15)
        for identifier in [Calendar.Identifier.gregorian, .buddhist] { // the day it remembers is the same whatever calendar the phone shows
            var calendar = Calendar(identifier: identifier)
            calendar.timeZone = try #require(TimeZone(identifier: f.timezone))
            for c in f.cases {
                let notice = HubNotice.of(c.status, compat: .ok, dismissed: c.dismissed ?? [], now: c.now, calendar: calendar)
                #expect(notice.flatMap(Self.line) == c.shows, "\(c.name)")
                #expect((notice == nil) == (c.shows == nil), "\(c.name)")
                #expect(notice?.dismissKey(now: c.now, calendar: calendar) == c.closes, "\(c.name)")
            }
        }
    }
}
