import Foundation
import PersonaWire
import Testing
@testable import Persona

/// Replays spec/fixtures/kb-selection/cases.json, which the web's page (KnowledgeSelection.fixture.test.tsx) replays too: one
/// change on the page saves the whole document with only that change in it, whatever else the hub has there.
@MainActor struct KnowledgeSelectionFixtureTests {
    private struct Fixture: Decodable {
        struct Own: Decodable, Equatable {
            var source: String
            var rules: [String]
        }
        struct Edit: Decodable {
            struct Do: Decodable {
                var source: String?
                var rule: String
                var on: Bool?
                var remove: Bool?
            }
            var name: String
            var `do`: Do
            var changes: [String: JSONValue]
        }
        var document: JSONValue
        var sourceRules: [Own]
        var edits: [Edit]
        enum CodingKeys: String, CodingKey { case document, edits, sourceRules = "source_rules" }
    }

    private static func fixture() throws -> Fixture {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        return try JSON.decoder.decode(Fixture.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/kb-selection/cases.json")))
    }

    /// Without null members: one left out and one sent as null are the same to the hub.
    private static func plain(_ v: JSONValue) -> JSONValue {
        switch v {
        case .object(let o): .object(o.compactMapValues { $0 == .null ? nil : plain($0) })
        case .array(let a): .array(a.map(plain))
        default: v
        }
    }

    private static func changed(_ v: JSONValue, _ path: ArraySlice<Substring>, to value: JSONValue) -> JSONValue {
        guard let key = path.first.map(String.init), case .object(var o) = v else { return value }
        o[key] = changed(o[key] ?? .null, path.dropFirst(), to: value)
        return .object(o)
    }

    @Test func theRulesASourceHasOfItsOwnAreListed() throws {
        let f = try Self.fixture()
        let selection = try KBSelection.read(JSON.encoder.encode(f.document))
        #expect(selection.isValid && selection.hasMore)
        #expect(selection.sourceRules.map { Fixture.Own(source: $0.id, rules: $0.names) } == f.sourceRules)
    }

    @Test func aChangeSavesNothingElse() async throws {
        let f = try Self.fixture()
        #expect(f.edits.count >= 5)
        for edit in f.edits {
            let hub = FakeHub()
            var kept = try JSON.encoder.encode(f.document)
            hub.on("GET", "/api/v1/kb/selection") { _ in kept }
            hub.on("PUT", "/api/v1/kb/selection") { request in
                kept = request.body ?? Data()
                return kept
            }
            let api = hub.client
            let model = KnowledgeSelectionModel(deps: .init(load: { try await api.kbSelection() }, save: { try await api.setKBSelection($0) },
                                                            entries: { _ in [] }, meta: { _, _ in nil }))
            await model.load()
            #expect(model.unsupported == nil, "\(edit.name)")
            let what = edit.do
            if what.remove == true {
                #expect(await model.removeRule(what.rule, source: try #require(what.source)) != nil, "\(edit.name)")
            } else {
                let rules = try #require(model.selection?.messages)
                var rule = try #require(what.source.map { rules.sources?[$0]?[what.rule] } ?? rules.rules[what.rule])
                rule.on = try #require(what.on)
                #expect(await model.setRule(what.rule, in: .messages, source: what.source, to: rule), "\(edit.name)")
            }
            let want = edit.changes.reduce(f.document) { Self.changed($0, $1.key.split(separator: "/")[...], to: $1.value) }
            #expect(hub.sent("PUT", "/api/v1/kb/selection").count == 1, "\(edit.name)")
            #expect(try Self.plain(JSON.decoder.decode(JSONValue.self, from: kept)) == Self.plain(want), "\(edit.name)")
        }
    }

    /// Undo puts a source's rule back as it was, with the options this page has no control for.
    @Test func aRemovedRuleComesBackWhole() throws {
        let f = try Self.fixture()
        let before = try KBSelection.read(JSON.encoder.encode(f.document))
        for own in before.sourceRules {
            for name in own.names {
                var s = before
                let rule = try #require(s.messages.sources?[own.id]?[name])
                s.removeRule(name, source: own.id)
                #expect(s != before && s.isValid)
                s.setRule(name, in: .messages, source: own.id, to: rule)
                #expect(s == before, "\(own.id)/\(name)")
            }
        }
    }
}
