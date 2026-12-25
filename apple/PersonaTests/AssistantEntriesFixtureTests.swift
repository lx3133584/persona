import XCTest
@testable import Persona
import PersonaWire

/// Replays the shared fixture spec/fixtures/entries/cases.json (#3387) through `AssistantEntries.split`: the iPhone, iPad
/// and Mac action bar splits the same input into Needs You / In Progress / shelved / Finished exactly as the web
/// (`assistant-entries.test.ts`) and Android (`AssistantEntriesFixtureTest`) do.
@MainActor
final class AssistantEntriesFixtureTests: XCTestCase {
    private static let repo = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()

    private struct Fixture: Decodable {
        var version: Int
        var cases: [Case]
    }

    private struct Case: Decodable {
        var name: String
        var input: Input
        var expected: Expected
    }

    private struct Input: Decodable {
        var conversation: String
        var main: String?
        var now: String
        var todos: [TodoItem]
        var sessions: [Session]
        var interactions: [Interaction]
        var plans: [String: TaskPlan]
        var feed: [FeedItem]
    }

    private struct Expected: Decodable {
        var needs_you: [String]
        /// Calm To Verify (`user_check`) rows separated from urgent Needs You (#23511, parity with Web).
        var web_verify: [String]?
        var running: [String]
        var backlog: [String]?
        var shelved: [String]
        var web_review: [String]?
        var tray: ConversationTrayEntries?
        var activity: [String: Activity?]?
        /// The In Progress rows that say their supervisor is reviewing them; nil in a case with none.
        var supervisor_review: [String]?
        /// The Finished rows (#10922), newest finished first, and the ones nobody opened yet; nil in a case with none.
        var finished: [String]?
        var finished_new: [String]?
    }

    private struct Activity: Decodable {
        var tasks: Int
        var subagents: Int
        var workflows: Int
        var phase: String?
        var progress: String?
    }

    /// Where the hub alone tells what goes on from what waits: the app's own sort, for a hub that does not sort Needs You,
    /// keeps its rule (`expected.running`; the web's `HUB_RUNNING`).
    private static let hubSorted: Set<String> = ["stale_task_folded_not_counted", "external_wait_without_background_keeps_clock"]

    func testEveryCaseSplitsAsTheWebAndAndroid() throws {
        let data = try Data(contentsOf: Self.repo.appending(path: "spec/fixtures/entries/cases.json"))
        let fixture = try JSON.decoder.decode(Fixture.self, from: data)
        XCTAssertEqual(fixture.version, 1)
        XCTAssertGreaterThanOrEqual(fixture.cases.count, 13)
        for c in fixture.cases {
            let i = c.input
            let now = try XCTUnwrap(JSON.parseDate(i.now), c.name)
            let got = AssistantEntries.split(conversation: i.conversation, main: i.main, todos: i.todos, sessions: i.sessions,
                                             interactions: i.interactions, plans: i.plans, feed: i.feed, now: now)
            let expectedVerify = c.expected.web_verify ?? []
            let expectedNeeds = c.expected.needs_you.filter { !expectedVerify.contains($0) }
            XCTAssertEqual(got.needsYou.map(\.id), expectedNeeds, "\(c.name): needs you")
            XCTAssertEqual(got.verify.map(\.id), expectedVerify, "\(c.name): verify")
            let sorted = Self.hubSorted.contains(c.name) ? nil : c.expected.tray?.running
            let expectedRunning = sorted.map { ($0.rows ?? []).map(\.key.rawValue) } ?? c.expected.running
            let expectedBacklog = sorted.map { ($0.backlog ?? $0.shelved ?? []).map(\.key.rawValue) } ?? c.expected.backlog ?? c.expected.shelved
            let expectedParked = c.expected.tray?.parked?.rows?.map(\.key.rawValue) ?? []
            let expectedReview = c.expected.supervisor_review ?? []
            XCTAssertEqual(got.running.map(\.id), expectedRunning, "\(c.name): running")
            XCTAssertEqual(got.backlog.map(\.id), expectedBacklog, "\(c.name): backlog")
            XCTAssertEqual(got.parked.map(\.id), expectedParked, "\(c.name): parked")
            XCTAssertEqual(got.review.map(\.id), expectedReview, "\(c.name): review")
            XCTAssertEqual(got.finished.map(\.id), c.expected.finished ?? [], "\(c.name): finished")
            XCTAssertEqual(got.finished.filter(\.fresh).map(\.id), c.expected.finished_new ?? [], "\(c.name): finished, new")
            // each thing once, and each count matches its top-level rows
            var all: [String] = []
            all.append(contentsOf: got.needsYou.map(\.id))
            all.append(contentsOf: got.verify.map(\.id))
            all.append(contentsOf: got.running.map(\.id))
            all.append(contentsOf: got.backlog.map(\.id))
            all.append(contentsOf: got.parked.map(\.id))
            all.append(contentsOf: got.review.map(\.id))
            all.append(contentsOf: got.finished.map(\.id))
            XCTAssertEqual(Set(all).count, all.count, "\(c.name): a thing in two places: \(all)")
            var content = ActionTrayContent(got)
            let todosByID = Dictionary(i.todos.map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a })
            content.foldRunning { todosByID[$0]?.partOf }
            if let hubEntries = c.expected.tray {
                let lookup = TodosLogic.makeSessionLookup(i.sessions)
                let hubTray = ConversationTray(epoch: ConversationTrayEpoch("fixture"), rev: 1, asOf: 0, entries: hubEntries)
                content.applyServerTray(hubTray, todos: todosByID, going: DockAgent.going(i.sessions), lookup: lookup, plans: i.plans, group: "")
                if let hubRunning = hubEntries.running {
                    XCTAssertEqual(content.count(.running), hubRunning.n, "\(c.name): server running count")
                    XCTAssertEqual(content.running.count, hubRunning.n, "\(c.name): top-level running rows equal count")
                }
            }
            XCTAssertEqual(content.count(.needsYou), expectedNeeds.count, c.name)
            // Finished counts its new rows only (#25668, the web's): the hub's seen_at, not every row listed
            XCTAssertEqual(content.count(.finished), (c.expected.finished_new ?? []).count, c.name)
            // the badge is the list: grouped by supervising conversation (the main chat folding background rounds), the
            // tray lists every Needs You row once and nothing else (#12974)
            let groups = ActionTrayContent.grouped(content.needsYou, conversation: i.conversation,
                                                   origin: { id in i.todos.first { $0.id == id }?.origin }, title: { _ in nil })
            if !groups.isEmpty {
                XCTAssertEqual(groups.flatMap(\.rows).map(\.id).sorted(), content.needsYou.map(\.id).sorted(), "\(c.name): grouped rows")
            }
            XCTAssertEqual(got.review.map(\.id), expectedReview, "\(c.name): rows saying Supervisor reviewing")
            if let expected = c.expected.activity {
                for row in got.running where expected.keys.contains(row.id) {
                    let sessions: [Session]
                    switch row {
                    case .task(let id, _, _):
                        let bindings = i.todos.first { $0.id == id }?.activeAgents ?? []
                        sessions = bindings.compactMap { binding in
                            i.sessions.first { $0.machineID == binding.machineID && $0.sessionID == binding.sessionID }
                        }
                    case .agent(let agent):
                        sessions = i.sessions.filter { $0.key == agent.key }
                    default: sessions = []
                    }
                    let activity = AssistantTrayActivity(sessions: sessions)
                    guard let value = expected[row.id] ?? nil else {
                        XCTAssertFalse(activity.isActive, "\(c.name): \(row.id) is a real wait")
                        continue
                    }
                    XCTAssertEqual(activity.backgroundTasks, value.tasks, c.name)
                    XCTAssertEqual(activity.subagents, value.subagents, c.name)
                    XCTAssertEqual(activity.workflowCount, value.workflows, c.name)
                    if let phase = value.phase { XCTAssertTrue(activity.workflows.first?.phase?.hasPrefix(phase) == true, c.name) }
                    if let progress = value.progress { XCTAssertEqual(activity.workflows.first?.counts, progress, c.name) }
                }
            }
        }
    }
}
