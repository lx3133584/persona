import Foundation
import PersonaWire
import SwiftUI
import TasksKernel
import TaskWorkspace
import Testing
import UIKit
@testable import Persona

/// Task lists longer than a page, from the cases the web replays too (`spec/fixtures/task-paging/README.md`,
/// `web/src/modules/task-workspace/task-paging.fixture.test.tsx`).
@MainActor
struct TaskPagingFixtureTests {
    private struct Fixture: Decodable {
        struct ListCase: Decodable {
            struct Input: Decodable { var filter: String, total: Int, page: Int }
            struct Expected: Decodable, Equatable { var rows: Int, first: String, last: String }
            var name: String, input: Input, expected: Expected
        }
        struct TitleCase: Decodable {
            struct Input: Decodable { var open: Int, page: Int }
            struct Expected: Decodable { var titled: Int }
            var name: String, input: Input, expected: Expected
        }
        var operation: String, list: [ListCase], titles: [TitleCase]
    }

    private static func fixture() throws -> Fixture {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let read = try JSONDecoder().decode(Fixture.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/task-paging/cases.json")))
        #expect(read.operation == "task_paging")
        return read
    }

    /// A hub with `total` tasks of one phase, given a page at a time by its cursor, at most `most` a page.
    private actor Hub {
        let total: Int, phase: String, most: Int
        private(set) var pages: [Int] = []
        init(total: Int, phase: String, most: Int = 200) { self.total = total; self.phase = phase; self.most = most }

        func answer(_ request: URLRequest) throws -> (Data, HTTPURLResponse) {
            let url = try #require(request.url)
            func reply(_ json: String) throws -> (Data, HTTPURLResponse) {
                (Data(json.utf8), try #require(HTTPURLResponse(url: url, statusCode: 200, httpVersion: nil,
                                                               headerFields: ["X-Persona-Tasks-Revision": "rev-1"])))
            }
            switch url.path {
            case "/api/v1/tasks": break
            case "/api/v1/managers":
                return try reply(#"{"default":"assistant","managers":[{"id":"assistant","online":true,"tasks_contracts_v1":true,"tasks_write_routes_v1":true,"module_features":["modules","module.personal-todos","module.task-workspace"]}]}"#)
            case "/api/v1/modules/task-workspace/board": return try reply(board)
            default: return try reply(#"{"items":[]}"#)
            }
            let asked = URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems ?? []
            let limit = min(asked.first { $0.name == "limit" }?.value.flatMap(Int.init) ?? 50, most)
            let from = asked.first { $0.name == "cursor" }?.value.flatMap { Int($0.dropFirst("after-".count)) } ?? 0
            // The page's own list (50 rows) is of another filter: it has none of these.
            guard limit == most || phase == "done" else { return try reply(#"{"tasks":[],"counts":{"open":0,"closed":0,"needs_you":0}}"#) }
            pages.append(from)
            let rows = (from ..< min(from + limit, total)).map {
                #"{"id":"todo_\#($0 + 1)","manager":"assistant","title":"Task \#($0 + 1)","phase":"\#(phase)","updated_at":"2026-12-01T10:00:00Z"}"#
            }
            let next = from + limit < total ? #","next_cursor":"after-\#(from + limit)""# : ""
            return try reply(#"{"tasks":[\#(rows.joined(separator: ","))],"counts":{"open":\#(total),"closed":\#(total),"needs_you":0}\#(next)}"#)
        }

        private var board: String {
            let entries = (1 ... total).map { #"{"todo_id":"todo_\#($0)"}"# }.joined(separator: ",")
            let ids = (1 ... total).map { #""todo_\#($0)""# }.joined(separator: ",")
            return #"{"status_groups":[{"key":"in_progress","total_count":\#(total),"visible_count":\#(total),"entries":[\#(entries)]}],"direction_groups":[{"direction_id":"","label":"","todo_ids":[\#(ids)]}],"sidebar_tree":[],"counts":{"open_total":\#(total)}}"#
        }

        nonisolated var transport: TaskTransport {
            TaskTransport(baseURL: URL(string: "https://hub.example")!) { try await self.answer($0) }
        }
    }

    @Test func aListPagedToItsEndHasEveryRow() async throws {
        let cases = try Self.fixture().list
        #expect(cases.count >= 2)
        for c in cases {
            let store = CoreTasksStore(client: CoreTasksClient(transport: Hub(total: c.input.total, phase: "done").transport),
                                       scope: .manager(TaskManagerID("assistant")), filter: try #require(CoreTaskFilter(rawValue: c.input.filter)))
            await store.send(.refresh)
            var left = 100
            while store.list.value?.canLoadMore == true, left > 0 {
                await store.send(.loadNextPage)
                left -= 1
            }
            let rows = try #require(store.list.value?.rows)
            let got = Fixture.ListCase.Expected(rows: rows.count, first: rows.first?.id.rawValue ?? "", last: rows.last?.id.rawValue ?? "")
            #expect(got == c.expected, "\(c.name)")
            #expect(Set(rows.map(\.id)).count == rows.count, "\(c.name)")
        }
    }

    /// The page reads on at the list's end by itself, and the list stays where it stands: built anew it would be back at its
    /// top after every page, so nobody could scroll to the end.
    @Test func theListStaysWhereItStandsWhileItReadsOn() async throws {
        let scene = try #require(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first)
        let hub = Hub(total: 230, phase: "done")
        let store = CoreTasksStore(client: CoreTasksClient(transport: hub.transport), scope: .manager(TaskManagerID("assistant")), filter: .closed)
        await store.send(.refresh)
        let page = NavigationStack {
            CoreTasksListView(store: store, session: TasksKernelSession(), openDetail: { _ in }, showCreate: .constant(false))
        }
        let window = UIWindow(windowScene: scene)
        window.frame = CGRect(x: 0, y: 0, width: 390, height: 800)
        window.rootViewController = UIHostingController(rootView: page.environment(AppModel.shared))
        window.isHidden = false
        defer { window.isHidden = true }
        func list() throws -> UICollectionView {
            window.layoutIfNeeded()
            return try #require(Self.collectionView(in: window), "no list on the page")
        }
        let first = try list()
        func lastShown() -> Int { first.indexPathsForVisibleItems.map(\.item).max() ?? 0 }
        for read in stride(from: 100, through: 200, by: 50) {
            var before = lastShown()
            // Rows are measured as they come on screen, so the end moves off a little until they are.
            for _ in 0 ..< 200 where store.list.value?.rows.count ?? 0 < read {
                first.contentOffset.y = first.contentSize.height - first.bounds.height + first.adjustedContentInset.bottom
                window.layoutIfNeeded()
                before = lastShown()
                try await Task.sleep(for: .milliseconds(20))
            }
            try await Task.sleep(for: .milliseconds(200))
            #expect(store.list.value?.rows.count ?? 0 >= read, "no page read at the end of \(read - 50) rows")
            #expect(try list() === first, "another list after \(read) rows")
            // By the row, not the offset: the rows' heights settle under it.
            #expect(abs(lastShown() - before) < 15, "from row \(before) to \(lastShown()) after \(read) rows")
        }
        #expect(lastShown() > 100)
    }

    private static func collectionView(in view: UIView) -> UICollectionView? {
        if let list = view as? UICollectionView { return list }
        return view.subviews.lazy.compactMap { collectionView(in: $0) }.first
    }

    @Test func everyOpenTaskOnTheBoardHasItsTitle() async throws {
        let cases = try Self.fixture().titles
        #expect(cases.count >= 2)
        for c in cases {
            let hub = Hub(total: c.input.open, phase: "working", most: c.input.page)
            let session = TasksKernelSession()
            session.configure(.init(makeTransport: { _ in hub.transport }, toast: { _ in }))
            await session.activate(
                scopeKey: TasksKernelScopeKey(group: "", hubURL: "https://hub.example", tokenFingerprint: "tok-1",
                                              scope: .manager(TaskManagerID("assistant"))),
                helloFeatures: ["tasks_contracts_v1", "tasks_write_routes_v1", "modules", "module.task-workspace"])
            let store = try #require(session.workspaceStore)
            await store.send(.refresh)
            let board = try #require(store.board.value)
            await session.hydrateWorkspaceTasksIfNeeded(for: board, manager: TaskManagerID("assistant"))
            let columns = TaskWorkspaceBoardProjection.buildDirectionColumns(
                board: board, manager: TaskManagerID("assistant"), taskLookup: session.workspaceTaskSummaries, managerLabel: nil,
                directionOverride: { _ in nil }, isReorganizing: false)
            #expect(columns.flatMap(\.cards).filter { $0.title.hasPrefix("Task ") }.count == c.expected.titled, "\(c.name)")
            // A page is read once, and a board whose tasks all have a title asks for nothing more.
            let read = await hub.pages
            #expect(read == Array(stride(from: 0, to: c.input.open, by: c.input.page)), "\(c.name)")
            await session.hydrateWorkspaceTasksIfNeeded(for: board, manager: TaskManagerID("assistant"))
            #expect(await hub.pages == read, "\(c.name)")
            await session.teardown()
        }
    }
}
