import Foundation
import PersonaWire
import Testing
@testable import Persona

/// Replays spec/fixtures/schedule-list/cases.json: what a scheduled task is called, how its interval and its end are said,
/// what the tags filter, which tasks come up next, how its last run ended, and what a save leaves a task's tags as. The web
/// replays the same cases (Routines.list.fixture.test.tsx), and the hub the writes.
@MainActor struct ScheduleListFixtureTests {
    private typealias Task = APIClient.ScheduledTask
    private typealias Editor = AssistantTaskEditor.EditorState
    private struct Fixture: Decodable {
        struct Titled: Decodable {
            var name: String
            var task: Task
            var says: String
        }
        struct Interval: Decodable {
            var minutes: Int
            var says: String
            enum CodingKeys: String, CodingKey { case minutes = "every_minutes", says }
        }
        struct Row: Decodable {
            var name: String
            var task: Task
            var says: [String]
        }
        struct End: Decodable {
            var days: Int
            var says: String
        }
        struct Filter: Decodable {
            var name: String
            var tasks: JSONValue
            var choose: String
            var offers: [String]
            var active: String
            var lists: [String]
        }
        struct ComingUp: Decodable {
            var name: String
            var tasks: JSONValue
            var lists: [String]
        }
        struct Write: Decodable {
            var name: String
            var saved: [String]
            var typed: [String]?
            var keeps: [String]
            var refused: String?
        }
        struct LastRun: Decodable {
            var name: String
            var task: JSONValue
            var runs: JSONValue
            var says: String?
            var at: Date?
            var error: String?
        }
        var titles: [Titled]
        var intervals: [Interval]
        var rows: [Row]
        var ends: [End]
        var filters: [Filter]
        var comingUp: [ComingUp]
        var writes: [Write]
        var lastRuns: [LastRun]
        enum CodingKeys: String, CodingKey { case titles, intervals, rows, ends, filters, writes, lastRuns = "last_runs", comingUp = "coming_up" }
    }

    private static let fixture: Fixture = {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let data = try! Data(contentsOf: repo.appending(path: "spec/fixtures/schedule-list/cases.json"))
        return try! JSON.decoder.decode(Fixture.self, from: data)
    }()

    @Test func everyTaskIsCalledWhatTheWebCallsIt() {
        #expect(Self.fixture.titles.count >= 14)
        for c in Self.fixture.titles { #expect(AssistantScheduleText.title(c.task) == c.says, "\(c.name)") }
    }

    @Test func everyIntervalIsSaidAsOnTheWeb() {
        #expect(Self.fixture.intervals.count >= 12)
        for c in Self.fixture.intervals { #expect(AssistantScheduleText.every(c.minutes) == c.says, "\(c.minutes)") }
    }

    @Test func everyRowSaysWhenItEndsAndRunsNext() {
        #expect(Self.fixture.rows.count >= 10)
        for c in Self.fixture.rows {
            for countdown in [true, false] {
                let lines = AssistantScheduleText.runLines(c.task, countdown: countdown)
                #expect(lines.count == c.says.count, "\(c.name): \(lines)")
                for (line, word) in zip(lines, c.says) {
                    let start = switch word {
                    case "until": c.task.until.map { "截止 " + AssistantScheduleText.moment($0) }
                    case "will_skip": c.task.skipNextAt.map { "将跳过 " + AssistantScheduleText.moment($0) }
                    case "next": c.task.nextRun.map { "下次 " + AssistantScheduleText.moment($0) }
                    default: Optional("已关闭")
                    }
                    #expect(start != nil && line.hasPrefix(start ?? "?"), "\(c.name): \(line)")
                }
            }
        }
        for c in Self.fixture.ends {
            let day = Calendar.current.date(byAdding: .day, value: c.days, to: .now)!
            #expect(AssistantScheduleText.ends(Calendar.current.date(bySettingHour: 18, minute: 0, second: 0, of: day)!) == c.says)
        }
    }

    @Test func everyTagKeepsTheTasksItDoesOnTheWeb() async throws {
        #expect(Self.fixture.filters.count >= 6)
        for c in Self.fixture.filters {
            let page = try Self.page(FakeHub(), listing: .object(["tasks": c.tasks]))
            await page.load()
            page.tag = c.choose
            #expect(page.tags == c.offers, "\(c.name)")
            #expect(page.activeTag == c.active, "\(c.name)")
            #expect((page.repeating + page.oneOff).map(\.id) == c.lists, "\(c.name)")
        }
    }

    /// The row, the task's page and Overview all say it by `AssistantScheduleText.lastRun`.
    @Test func everyLastRunEndedAsOnTheWeb() async throws {
        #expect(Self.fixture.lastRuns.count >= 13)
        for c in Self.fixture.lastRuns {
            let hub = FakeHub()
            let page = try Self.page(hub, listing: .object(["tasks": .array([c.task])]))
            let runs = try JSONEncoder().encode(JSONValue.object(["runs": c.runs]))
            hub.on("GET", "/api/v1/assistant/runs") { _ in runs }
            await page.load()
            let task = try #require(page.tasks.first, "\(c.name)")
            let last = AssistantScheduleText.lastRun(task, latestRun: page.latestRun(for: task.id))
            #expect(last?.at == c.at, "\(c.name)")
            let said: String? = last.map { run in
                if run.ownerSkipped { return "owner_skipped" }
                if run.quiet { return "quiet" }
                return switch run.phase {
                case .succeeded: "succeeded"
                case .failed: "failed"
                case .skipped: "skipped"
                default: "\(run.phase)"
                }
            }
            #expect(said == c.says, "\(c.name)")
            if last?.failed == true { #expect(last?.error == c.error, "\(c.name)") }
        }
    }

    @Test func whatComesUpIsWhatTheWebLists() async throws {
        #expect(Self.fixture.comingUp.count >= 4)
        for c in Self.fixture.comingUp {
            let page = try Self.page(FakeHub(), listing: .object(["tasks": c.tasks]))
            await page.load()
            #expect(page.upcoming.map(\.id) == c.lists.map { "t-" + $0 }, "\(c.name)")
            #expect(AssistantUpcoming.next(page.tasks).map(\.id) == c.lists.map { "t-" + $0 }, "\(c.name)") // the assistant's own page
        }
    }

    @Test func everySaveLeavesTheTagsItDoesOnTheWeb() throws {
        #expect(Self.fixture.writes.count >= 13)
        for c in Self.fixture.writes {
            var editor = Editor(task: Self.tagged(c.saved))
            if let typed = c.typed { Self.write(typed, in: &editor) } else { editor.draft.title = "晚报" }
            #expect(editor.tagsRefused == (c.refused != nil), "\(c.name)")
            guard c.refused == nil else { continue }
            let body = try Self.body(editor.taskForSave())
            // left out unless they changed: the hub keeps the ones it has then
            #expect((body["tags"] == nil) == (c.saved == c.keeps), "\(c.name)")
            #expect((body["tags"]?.array?.compactMap(\.string) ?? c.saved) == c.keeps, "\(c.name)")
        }
    }

    /// Return and a paste write one tag a line, as the web's field does.
    @Test func aLineBreakStartsTheNextTag() throws {
        var editor = Editor(task: Self.tagged(["工作", "早报"]))
        let first = editor.tagFields[0].id
        editor.writeTag(first, "工作\n家里\n")
        let broken = editor.breakTag(first)
        let next = try #require(broken)
        #expect(editor.tagFields.map(\.text) == ["工作", "家里", "", "早报"])
        #expect(editor.tagFields[0].id == first && next == editor.tagFields[2].id)
        #expect(editor.draft.tags == ["工作", "家里", "早报"])
        // Return on an empty one is done writing
        editor.writeTag(next, "\n")
        #expect(editor.breakTag(next) == nil)
        #expect(editor.tagFields.map(\.text) == ["工作", "家里", "", "早报"])
        editor.removeTags { $0.id == first }
        #expect(editor.draft.tags == ["家里", "早报"])
    }

    /// A tag written on another device while the page is open is still there after a save here.
    @Test func aSaveOfSomethingElseKeepsTagsWrittenElsewhere() async throws {
        let hub = FakeHub()
        var listed = Self.tagged(["工作"])
        hub.on("GET", "/api/v1/model-config") { _ in throw APIError(status: 404, message: "not found") }
        hub.on("PUT", "/api/v1/assistant/tasks/task-1") { req in
            let body = try JSONDecoder().decode(JSONValue.self, from: req.body ?? Data())
            listed.title = body["title"]?.string ?? ""
            if let tags = body["tags"]?.array { listed.tags = tags.compactMap(\.string) }
            listed.sendsTags = true // the hub always lists them
            return try JSON.encoder.encode(["task": listed])
        }
        let page = try Self.page(hub, listing: .object(["tasks": .array([Self.body(Self.tagged(["工作"]), tags: true)])]))
        await page.load()
        var editor = Editor(task: try #require(page.tasks.first))
        listed.tags = ["工作", "家里"]
        editor.draft.title = "晚报"
        editor.took(try #require(await page.save(editor.taskForSave())))
        #expect(listed.title == "晚报" && listed.tags == ["工作", "家里"])
        // the page shows them from then on, and its next save does not put the old ones back
        #expect(editor.draft.tags == ["工作", "家里"] && editor.tagFields.map(\.text) == ["工作", "家里"])
        #expect(AssistantTaskEditor.same(editor.draft, listed))
        // the switch on the row sends none either
        var off = try #require(page.tasks.first)
        off.enabled = false
        #expect(try Self.body(off)["tags"] == nil)
    }

    private static func tagged(_ tags: [String]) -> Task {
        var t = Task(id: "task-1", title: "早报", prompt: "看看今天的会")
        t.tags = tags
        return t
    }

    /// Types `lines` over the tags `editor` opened with, a field each.
    private static func write(_ lines: [String], in editor: inout Editor) {
        editor.removeTags { _ in true }
        for line in lines { editor.writeTag(editor.addTag(), line) }
    }

    private static func body(_ t: Task, tags: Bool? = nil) throws -> JSONValue {
        var t = t
        if let tags { t.sendsTags = tags }
        return try JSONDecoder().decode(JSONValue.self, from: JSON.encoder.encode(t))
    }

    private static func page(_ hub: FakeHub, listing: JSONValue) throws -> AssistantRoutinesModel {
        hub.on("GET", "/api/v1/assistant/tasks") { _ in try JSON.encoder.encode(listing) }
        hub.on("GET", "/api/v1/assistant/runs", json: #"{"runs":[]}"#)
        return AssistantRoutinesModel(deps: .init(api: { hub.client }, report: { Issue.record("\($0)") }, toast: { _ in }, open: { _ in }))
    }
}
