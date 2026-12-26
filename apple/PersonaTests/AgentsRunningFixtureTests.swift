import Foundation
import Testing
@testable import Persona
import PersonaWire

/// Replays spec/fixtures/agents-running, which the web replays too (`agents-running-fixture.test.ts`): which Agents run,
/// how many Working counts, and which are only under Recent because their computer is offline.
@MainActor struct AgentsRunningFixtureTests {
    private struct Fixture: Decodable {
        struct Case: Decodable {
            struct Input: Decodable { var sessions: [Session], machines: [Machine] }
            struct Expected: Decodable { var running: [String], recent: [String], working: Int }
            var name: String, input: Input, expected: Expected
        }
        var cases: [Case]
    }

    /// Every grouping but Recently Used and By App, which list each agent whether it runs or not.
    private static let running = ["repo", "space", "todo", "direction", "state", "machine"]

    private static func cases() throws -> [Fixture.Case] {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let cases = try JSON.decoder.decode(Fixture.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/agents-running/cases.json"))).cases
        #expect(cases.count >= 7)
        return cases
    }

    private func build(_ c: Fixture.Case, _ grouping: String, change: (inout AgentListProjection.Settings) -> Void = { _ in }) -> AgentListProjection {
        var settings = AgentListProjection.Settings()
        settings.grouping = grouping
        change(&settings)
        return AgentListProjection.build(.init(sessions: c.input.sessions, machines: c.input.machines, settings: settings))
    }

    private func ids(_ sessions: [Session]) -> [String] { sessions.map { "\($0.machineID)/\($0.sessionID)" } }

    @Test func everyGroupingListsWhatRunsAndTheRestUnderRecent() throws {
        for c in try Self.cases() {
            for grouping in Self.running {
                let p = build(c, grouping), at: Comment = "\(c.name), by \(grouping)"
                #expect(ids(p.unpinned.filter { $0.state.isLive }).sorted() == c.expected.running.sorted(), at)
                #expect(ids(p.stopped) == c.expected.recent, at)
                #expect(p.filterCounts[.working] == c.expected.working, at)
                let drawn = switch grouping {
                case "repo": p.tree.flatMap(\.sessions)
                case "space": (p.active + p.quiet).flatMap(\.sessions)
                default: p.unpinned.filter { $0.state.isLive }
                }
                #expect(ids(drawn).sorted() == c.expected.running.sorted(), at)
            }
        }
    }

    @Test func aQuickFilterLeavesThemOut() throws {
        for c in try Self.cases() {
            for grouping in Self.running {
                // Held in the filter from before its computer went, too.
                let p = build(c, grouping) {
                    $0.filter = .working
                    $0.kept = Set(c.input.sessions.map(\.key))
                }
                #expect(ids(p.filtered).allSatisfy { !c.expected.recent.contains($0) }, "\(c.name), by \(grouping)")
                #expect(p.stopped.isEmpty && p.matching.count == c.expected.working, "\(c.name), by \(grouping)")
            }
        }
    }

    @Test func theListsThatHaveEveryAgentStayWhole() throws {
        for c in try Self.cases() {
            for grouping in ["recent", "app"] {
                let p = build(c, grouping)
                #expect(Set(ids(p.unpinned)) == Set(c.expected.running + c.expected.recent) && p.stopped.isEmpty, "\(c.name), by \(grouping)")
            }
        }
    }

    /// Pinned is the owner's own list: an agent stays in it, but it is not counted as working either.
    @Test func aPinnedAgentKeepsItsPlace() throws {
        let c = try #require(try Self.cases().first { $0.name == "one_working_agent_on_an_offline_computer" })
        let p = build(c, "state") { settings in
            var pins = Pins()
            pins.sessions = ["studio/a"]
            settings.preferences[""] = .init(pins: pins)
        }
        #expect(ids(p.pinnedAgents) == ["studio/a"] && p.stopped.isEmpty && p.filterCounts[.working] == 0)
    }

    /// The computers can come after the agents, and one of another hub may never be listed: neither is offline.
    @Test func aComputerNotListedIsNotOffline() throws {
        let c = try #require(try Self.cases().first { $0.name == "one_working_agent_on_an_offline_computer" })
        let p = AgentListProjection.build(.init(sessions: c.input.sessions, machines: [], settings: .init()))
        #expect(p.filterCounts[.working] == 1 && p.stopped.isEmpty)
    }

    /// A paged hub counts the state an agent was last in: the offline computers' are taken off, by their own counts where
    /// those are read, else by the rows the list has.
    @Test func thePagedWorkingNumberLeavesThemOut() throws {
        #expect(RuntimeSessionLists.working(total: 5, offline: []) == 5)
        #expect(RuntimeSessionLists.working(total: 5, offline: [2, 1]) == 2)
        #expect(RuntimeSessionLists.working(total: 1, offline: [2]) == 0)
        let c = try #require(try Self.cases().first { $0.name == "the_other_computers_agents_go_on" })
        #expect(build(c, "state").awayWorking == [MachineRef(group: "", id: "studio"): 1])
    }

    /// Forward to lists the Agents as the list does, the offline computers' at its end.
    @Test func forwardToHasThemAtTheEnd() throws {
        let c = try #require(try Self.cases().first { $0.name == "the_other_computers_agents_go_on" })
        let p = build(c, "state")
        let sections = AgentListSections.build(p, grouping: .state, order: AgentListProjection.Settings().order, machines: c.input.machines)
        #expect(sections.last.map { ids($0.sessions) } == c.expected.recent && sections.last?.title == p.stoppedTitle)
        #expect(sections.dropLast().flatMap { ids($0.sessions) }.sorted() == c.expected.running.sorted())
        #expect(p.stoppedTitle != String(localized: "Recently Stopped"))
    }
}
