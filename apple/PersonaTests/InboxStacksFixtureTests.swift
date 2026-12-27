import Foundation
import Testing
@testable import Persona
import PersonaWire

/// Replays `spec/fixtures/inbox/stacks.json`, which the web replays too (`inbox-stacks-fixture.test.ts`,
/// `InboxStacks.fixture.test.tsx`): which open items of one chat share a row, what their group counts, and what names each
/// over the opened one.
@MainActor
struct InboxStacksFixtureTests {
    private struct File: Decodable {
        struct Case: Decodable {
            struct Filter: Decodable { var source: String, kind: String, query: String }
            struct Input: Decodable { var filter: Filter, grouping: String?, now: Date?, items: [InboxItem] }
            struct Section: Decodable, Equatable { var count: Int, rows: [[String]] }
            struct Group: Decodable, Equatable { var key: String, count: Int, rows: [[String]] }
            struct Label: Decodable, Equatable { var sender: String?, subject: String? }
            struct Expected: Decodable { var sections: [String: Section], groups: [Group]?, labels: [String: Label]? }
            var name: String, input: Input, expected: Expected
        }
        var operation: String, cases: [Case]
    }

    private static func cases() throws -> [File.Case] {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let file = try JSON.decoder.decode(File.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/inbox/stacks.json")))
        #expect(file.operation == "inbox_stacks" && file.cases.count >= 9)
        return file.cases
    }

    private static func projection(_ c: File.Case) -> InboxProjection {
        InboxProjection(items: c.input.items, filter: .init(source: c.input.filter.source, kind: c.input.filter.kind, query: c.input.filter.query))
    }

    private static func rows(_ items: [InboxItem], _ stacks: InboxStacks) -> [[String]] {
        stacks.rows(items).map { row in (stacks.stack(of: row) ?? [row]).map(\.id) }
    }

    @Test func aChatsOpenItemsShareARowAsOnTheWeb() throws {
        for c in try Self.cases() {
            let shown = Self.projection(c)
            let got = Dictionary(uniqueKeysWithValues: shown.byTier.map { tier, items in
                (tier.rawValue, File.Case.Section(count: items.count, rows: Self.rows(items, shown.stacks[tier] ?? InboxStacks())))
            })
            #expect(got == c.expected.sections, "\(c.name)")
        }
    }

    @Test func aGroupCountsEveryItemOfItsRows() throws {
        var checked = 0
        for c in try Self.cases() {
            guard let groups = c.expected.groups, let now = c.input.now else { continue }
            #expect(c.input.grouping == "time", "\(c.name)")
            let shown = Self.projection(c), items = shown.byTier[.action] ?? [], stacks = shown.stacks[.action] ?? InboxStacks()
            let got = stacks.groups(items) { InboxGroups.byTime($0, now: now, at: \.updatedAt) }
            #expect(got.map { File.Case.Group(key: $0.key, count: $0.items.count, rows: Self.rows($0.items, stacks)) } == groups, "\(c.name)")
            // Each item is in one group: what a group picks or files is never picked or filed by another.
            #expect(got.flatMap(\.items).map(\.id).sorted() == items.map(\.id).sorted(), "\(c.name)")
            checked += 1
        }
        #expect(checked > 0)
    }

    @Test func eachItemOfAChatIsNamedAsOnTheWeb() throws {
        var checked = 0
        for c in try Self.cases() {
            for (id, label) in c.expected.labels ?? [:] {
                let item = try #require(c.input.items.first { $0.id == id }, "\(c.name): \(id)")
                let got = InboxStacks.label(item)
                #expect(File.Case.Label(sender: got.sender, subject: got.subject) == label, "\(c.name): \(id)")
                checked += 1
            }
        }
        #expect(checked > 0)
    }

    /// Done files one item of a stack and the rest keep a row, the next newest in front.
    @Test func filingTheRowsOwnItemLeavesTheOthers() throws {
        let c = try #require(try Self.cases().first { $0.name == "five_from_one_chat_are_one_row" })
        var items = c.input.items
        items[0].doneAt = Date(timeIntervalSince1970: 1_794_200_000)
        let shown = InboxProjection(items: items, filter: .init())
        #expect(Self.rows(shown.byTier[.action] ?? [], shown.stacks[.action] ?? InboxStacks()) == [["dm"], ["a4", "a3", "a2", "a1"]])
    }
}
