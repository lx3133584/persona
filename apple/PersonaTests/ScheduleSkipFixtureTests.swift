import Foundation
import PersonaWire
import Testing
@testable import Persona

/// Replays spec/fixtures/schedule-skip/cases.json: when a scheduled task's next run can be skipped or a skip taken back,
/// what its row says, whether it is coming up, what today still lists, what a save sends for the next run, and what a tap
/// sends and tells the owner. The web replays the same cases (Routines.skip.fixture.test.tsx).
@MainActor struct ScheduleSkipFixtureTests {
    private struct Fixture: Decodable {
        struct State: Decodable {
            var name: String
            var task: APIClient.ScheduledTask
            var offers: String?
            var at: String?
            var says: String?
            var comingUp: Bool
            enum CodingKeys: String, CodingKey { case name, task, offers, at, says, comingUp = "coming_up" }
        }
        struct Today: Decodable {
            var name: String
            var now: Date
            var task: APIClient.ScheduledTask
            var lists: [Date]
        }
        struct Save: Decodable {
            var name: String
            var draft: APIClient.ScheduledTask
            var sendsAt: Date?
            enum CodingKeys: String, CodingKey { case name, draft, sendsAt = "sends_at" }
        }
        struct Sent: Decodable, Equatable {
            var method: String
            var at: String?
            var token: String?
        }
        struct Tap: Decodable {
            var name: String
            var listed: JSONValue
            var meanwhile: JSONValue?
            var tap: String
            /// `{"status", "body"}`, `"unreachable"`, or null when the hub is never asked.
            var answer: JSONValue?
            var after: JSONValue?
            var sent: [Sent]
            var notice: String?
            var offers: String?
            var says: String?
        }
        var states: [State]
        var today: [Today]
        var saves: [Save]
        var taps: [Tap]
    }

    private static let fixture: Fixture = {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let data = try! Data(contentsOf: repo.appending(path: "spec/fixtures/schedule-skip/cases.json"))
        return try! JSON.decoder.decode(Fixture.self, from: data)
    }()

    private func offers(_ t: APIClient.ScheduledTask) -> String? { t.skipTarget.map { $0.token == nil ? "skip" : "cancel" } }

    /// The row's line, by the fixture's word for it.
    private func expect(_ t: APIClient.ScheduledTask, says: String?, _ name: String) {
        let line = AssistantScheduleText.next(t), short = AssistantScheduleText.next(t, countdown: false)
        switch says {
        case "off": #expect(line == "已关闭" && short == "已关闭", "\(name)")
        case "will_skip":
            let words = t.skipNextAt.map { "将跳过 " + AssistantScheduleText.moment($0) }
            #expect(words != nil && line == words && short == words, "\(name)")
        case "until":
            let words = t.until.map { "截止 " + AssistantScheduleText.moment($0) }
            #expect(words != nil && line == words && short == words, "\(name)")
        case "next":
            let moment = (t.nextRun ?? t.at).map { AssistantScheduleText.moment($0) } ?? "?"
            #expect(line?.hasPrefix("下次 \(moment) · ") == true && short == "下次 \(moment)", "\(name)")
        default: #expect(line == nil && short == nil, "\(name)")
        }
    }

    @Test func everyStateOffersAndSaysWhatTheWebDoes() {
        #expect(Self.fixture.states.count >= 17)
        for s in Self.fixture.states {
            #expect(offers(s.task) == s.offers, "\(s.name)")
            #expect(s.task.skipTarget?.at == s.at, "\(s.name)")
            #expect(AssistantUpcoming.merge([s.task]).count == (s.comingUp ? 1 : 0), "\(s.name)")
            expect(s.task, says: s.says, s.name)
        }
    }

    /// Overview's Today: the runs of the day `now` is in.
    @Test func todayListsWhatTheWebDoes() {
        #expect(Self.fixture.today.count >= 12)
        for c in Self.fixture.today {
            let items = OverviewScheduleNormalizer.normalize(meetings: [], todos: [], routines: [c.task], extra: [], calendar: .current)
            let runs = items.compactMap { item in if case .timed(let start, _) = item.timing { start } else { nil } }
            #expect(runs.filter { Calendar.current.isDate($0, inSameDayAs: c.now) } == c.lists, "\(c.name)")
        }
    }

    @Test func everySaveSendsTheTimeTheWebDoes() throws {
        #expect(Self.fixture.saves.count >= 6)
        for c in Self.fixture.saves {
            let body = try JSONDecoder().decode(JSONValue.self, from: JSON.encoder.encode(c.draft))
            #expect(body["at"]?.string.flatMap(JSON.parseDate) == c.sendsAt, "\(c.name)")
        }
    }

    @Test func everyTapSendsAndSaysWhatTheWebDoes() async throws {
        #expect(Self.fixture.taps.count >= 12)
        for c in Self.fixture.taps {
            let hub = FakeHub()
            var listed: [JSONValue] = [c.listed]
            hub.on("GET", "/api/v1/assistant/tasks") { _ in try JSON.encoder.encode(["tasks": listed]) }
            hub.on("GET", "/api/v1/assistant/runs", json: #"{"runs":[]}"#)
            let path = "/api/v1/assistant/tasks/task-1/skip-next"
            for method in ["POST", "DELETE"] {
                hub.on(method, path) { _ in
                    listed = c.after.map { [$0] } ?? []
                    guard let status = c.answer?["status"]?.int, let body = c.answer?["body"] else { throw URLError(.cannotConnectToHost) }
                    let data = try JSON.encoder.encode(body)
                    guard status == 200 else {
                        throw APIError(status: status, message: APIError.message(in: data) ?? "", fields: APIError.fields(in: data))
                    }
                    return data
                }
            }
            var toasts: [Toast] = []
            let page = AssistantRoutinesModel(deps: .init(api: { hub.client }, report: { _ in Issue.record("\(c.name): reported") },
                                                          toast: { toasts.append($0) }, open: { _ in }))
            await page.load()
            // What the open menu was drawn from: the tap is about that run, whatever the list has by then.
            let shown = try #require(page.tasks.first, "\(c.name)")
            let target = try #require(shown.skipTarget, "\(c.name)")
            #expect(offers(shown) == c.tap, "\(c.name)")
            if let meanwhile = c.meanwhile {
                listed = [meanwhile]
                await page.load()
            }
            let reads = hub.sent("GET", "/api/v1/assistant/tasks").count
            await page.changeSkip(shown, target)
            #expect(hub.sent("GET", "/api/v1/assistant/tasks").count == reads + 1, "\(c.name): the list is read again")

            let sent = try (hub.sent("POST", path) + hub.sent("DELETE", path)).map { req in
                let body = try req.body.map { try JSONDecoder().decode([String: String].self, from: $0) } ?? [:]
                return Fixture.Sent(method: req.method, at: body["at"] ?? req.query["at"], token: req.query["token"])
            }
            #expect(sent == c.sent, "\(c.name)")
            switch c.notice {
            case "outdated": #expect(toasts.map(\.message) == ["这次运行已经到点，或者刚在别处改过。看一下下次运行时间再试。"], "\(c.name)")
            case "failed":
                #expect(toasts.count == 1 && toasts.first?.message.hasPrefix("没能更新跳过设置：") == true, "\(c.name): \(toasts.map(\.message))")
            default: #expect(toasts.isEmpty, "\(c.name)")
            }
            #expect(toasts.allSatisfy { $0.style == .error }, "\(c.name)")
            #expect(!page.changingSkip, "\(c.name)")
            guard c.after != nil else {
                #expect(page.tasks.isEmpty, "\(c.name)")
                continue
            }
            let row = try #require(page.tasks.first, "\(c.name)")
            #expect(offers(row) == c.offers, "\(c.name)")
            expect(row, says: c.says, c.name)
        }
    }
}
