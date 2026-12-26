import Foundation
import Testing
@testable import Persona
import PersonaWire

/// Replays `rows.json` and `badge.json` under `spec/fixtures/inbox`, which the web replays too
/// (`inbox-rows-fixture.test.ts`, `inbox-badge-fixture.test.tsx`): what an Inbox row is filed under and tagged with, and
/// the number on the Inbox's entries before its list is read, after, and while its last read failed.
@MainActor
struct InboxCountsFixtureTests {
    private static func fixture<T: Decodable>(_ name: String) throws -> T {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        return try JSON.decoder.decode(T.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/inbox/" + name)))
    }

    private struct Rows: Decodable {
        struct Case: Decodable {
            struct Input: Decodable { var items: [InboxItem] }
            struct Group: Decodable, Equatable { var key: String, ids: [String] }
            struct Expected: Decodable { var tags: [String: String?], groups: [Group], connectors: [String] }
            var name: String, input: Input, expected: Expected
        }
        var operation: String, cases: [Case]
    }

    @Test func rowsAreFiledAndTaggedAsOnTheWeb() throws {
        let fixture: Rows = try Self.fixture("rows.json")
        #expect(fixture.operation == "inbox_rows" && fixture.cases.count >= 4)
        let tags = ["at_me": "@我", "at_all": "@所有人"]
        for c in fixture.cases {
            for (id, tag) in c.expected.tags {
                let item = try #require(c.input.items.first { $0.id == id }, "\(c.name): \(id)")
                #expect(item.kindLabel == tag.flatMap { tags[$0] }, "\(c.name): \(id)")
            }
            let groups = InboxGroups.bySource(c.input.items, order: [], mailName: { $0 }).map { Rows.Case.Group(key: $0.key, ids: $0.items.map(\.id)) }
            #expect(groups == c.expected.groups, "\(c.name)")
            #expect(InboxProjection(items: c.input.items, filter: .init()).connectorSources.map(\.id) == c.expected.connectors, "\(c.name)")
        }
    }

    /// The choice a build before kept for lark-cli's own chip is Lark's now, not a filter nothing on the page names.
    @Test func aSourceKeptForTheCLIIsLarks() {
        #expect(InboxProjection.Filter.current(source: "larkcli") == InboxProjection.Filter.lark)
        for source in ["", "feishu", "acc1", "github"] { #expect(InboxProjection.Filter.current(source: source) == source) }
    }

    private struct Badge: Decodable {
        struct Case: Decodable {
            struct Input: Decodable { var list: String, items: [InboxItem], roster: Int? }
            struct Expected: Decodable { var badge: Int? }
            var name: String, input: Input, expected: Expected
        }
        var operation: String, cases: [Case]
    }

    @Test func theBadgeIsTheRostersUntilTheListIsRead() throws {
        let fixture: Badge = try Self.fixture("badge.json")
        #expect(fixture.operation == "inbox_badge" && fixture.cases.count >= 6)
        for c in fixture.cases {
            let own = c.input.items.filter(\.isUnreadAction).count
            let badge = InboxStore.badge(loaded: c.input.list == "read", own: own, roster: c.input.roster)
            // Where no hub number is known the web writes none; the app writes the items it has, as it always did.
            #expect(badge == c.expected.badge ?? own, "\(c.name)")
        }
    }
}
