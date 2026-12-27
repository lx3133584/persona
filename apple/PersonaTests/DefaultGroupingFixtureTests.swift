import Foundation
import Testing
@testable import Persona
import PersonaWire

/// What the Agents list is grouped by on a device that never chose, from the cases the web replays too
/// (`spec/fixtures/sort/default_grouping.json`, `web/src/views/agents/DefaultGrouping.fixture.test.tsx`).
@MainActor struct DefaultGroupingFixtureTests {
    private struct Fixture: Decodable {
        struct Case: Decodable {
            struct Input: Decodable { var hub: String? }
            struct Expected: Decodable { var grouping: String }
            var name: String, input: Input, expected: Expected
        }
        var operation: String, cases: [Case]
    }

    @Test func aDeviceThatNeverChoseGroupsAsTheWeb() throws {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let data = try Data(contentsOf: repo.appending(path: "spec/fixtures/sort/default_grouping.json"))
        let fixture = try JSON.decoder.decode(Fixture.self, from: data)
        #expect(fixture.operation == "agents_default_grouping" && fixture.cases.count >= 5)
        for c in fixture.cases {
            #expect(DevGrouping.chosen("", hub: c.input.hub).rawValue == c.expected.grouping, "\(c.name)")
        }
    }

    /// A grouping chosen on this device stays, whatever the hub keeps.
    @Test func aChoiceMadeHereStays() {
        for grouping in DevGrouping.allCases {
            for hub in [nil, "", "machine", "repo", "state", "someday-grouping"] {
                #expect(DevGrouping.chosen(grouping.rawValue, hub: hub) == grouping)
            }
        }
    }

    /// The hub's grouping is read with the other display settings and kept for the next launch, so the list does not open
    /// by computer and turn to the hub's a moment later.
    @Test func theHubsGroupingIsKeptForTheNextLaunch() throws {
        let read = try JSON.decoder.decode(APIClient.AgentsDisplaySettings.self,
                                           from: Data(#"{"show_botmux":true,"configured":true,"grouping":"state"}"#.utf8))
        #expect(read.grouping == "state")
        let kept = try JSONDecoder().decode(AgentsDisplayStore.Cached.self,
                                            from: JSONEncoder().encode(AgentsDisplayStore.Cached(useHerdrTabName: nil, grouping: "state")))
        #expect(AgentsDisplayStore(deps: .init(api: { nil }, loadCache: { kept })).groupingWord == "state")
        #expect(AgentsDisplayStore(deps: .init(api: { nil }, loadCache: { .init(useHerdrTabName: true) })).groupingWord == nil)
    }
}
