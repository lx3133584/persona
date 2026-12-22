import Foundation
import Testing
@testable import Persona
import PersonaWire

/// The app's to-do store is first made while `AppModel.shared` is still being made (its badges read `quiet`). Whose the
/// to-dos are is then the model's to say only once it is made (`TodoStore.bindAfterLaunch`): asked for sooner,
/// `AppModel.shared` waits on itself and the app traps at every cold start, this test host included, before any test
/// runs. Made-up values.
@MainActor
struct TodoStoreLaunchTests {
    /// The default is not `assistant`, which is whose an unstamped to-do is before the roster is known.
    private static let roster = ManagerRoster(managers: [
        HubManager(id: "home", name: "Home", online: true, isDefault: true),
        HubManager(id: "work", name: "Work", online: true),
    ], defaultID: "home")

    private static let rows = [
        TodoItem(id: "root", title: "Root"),
        TodoItem(id: "child", title: "Home child", partOf: "root"),
        TodoItem(id: "same", title: "Home's", manager: "home"),
        TodoItem(id: "same", title: "Work's", manager: "work"),
        TodoItem(id: "work-child", title: "Work child", manager: "work", partOf: "root"),
    ]

    @Test func theAppsStoreGoesByTheModelBoundAtLaunch() {
        let app = AppModel.shared
        let live = TodoStore.Managers.live
        #expect(live.naming("example") == app.itemManager("example"))
        #expect(live.scope() == app.assistantScope)
        #expect(live.known() == app.rosterAsked)
    }

    @Test func keptRowsAreEachManagersOwnOnceTheModelIsMade() async {
        var scope: AssistantScope?
        var told = 0
        let store = TodoStore(cachedTodos: Self.rows, cacheWriter: nil, hubListChanged: { told += 1 },
                              managers: .init(scope: { scope }, naming: { $0 }),
                              read: { _, _ in TodosPage(list: Self.rows) })
        defer { store.forget() }
        #expect(store.todos.count == 5 && store.quiet == QuietTasks(Self.rows), "what the badges read is there before the model is")

        scope = AssistantScope(roster: Self.roster, pick: nil, group: "")
        // A page that asked before the rows were indexed again hears of it.
        let early = store.descendants(of: "root", manager: nil).map(\.id)
        store.indexAfterLaunch()
        #expect(early.isEmpty)
        #expect(store.descendants(of: "root", manager: nil).map(\.id) == ["child"], "an unstamped row is the default manager's")
        #expect(store.descendants(of: "root", manager: "home").map(\.id) == ["child"])
        #expect(store.descendants(of: "root", manager: "work").map(\.id) == ["work-child"])
        #expect(store.byID["same"]?.title == "Home's" && store.byIDNow["same"]?.title == "Home's", "the current assistant's, by a bare id")
        #expect(store.item("same", manager: "home")?.title == "Home's")
        #expect(store.item("same", manager: "work")?.title == "Work's")
        #expect(store.item("child", manager: "work") == nil)

        // The hub answers the same rows: nothing indexes them again, and they are no news for the watch and the widgets.
        await store.refresh(api: FakeHub().client)
        #expect(store.hasLoadedOnce)
        #expect(store.descendants(of: "root", manager: "home").map(\.id) == ["child"])
        #expect(told == 0)
    }

    @Test func aRealChangeAfterLaunchIsStillTold() async {
        var scope: AssistantScope?
        var told = 0
        var answer = Self.rows
        let store = TodoStore(cachedTodos: Self.rows, cacheWriter: nil, hubListChanged: { told += 1 },
                              managers: .init(scope: { scope }, naming: { $0 }),
                              read: { _, _ in TodosPage(list: answer) })
        defer { store.forget() }
        scope = AssistantScope(roster: Self.roster, pick: "work", group: "")
        store.indexAfterLaunch()
        #expect(store.byID["same"]?.title == "Work's", "the picked assistant's")

        answer.append(TodoItem(id: "new", title: "New", manager: "work"))
        await store.refresh(api: FakeHub().client)
        #expect(told == 1)
    }

    @Test func oneManagersRowsStandAsTheyWereKept() {
        let store = TodoStore(cachedTodos: Self.rows, cacheWriter: nil, hubListChanged: {})
        defer { store.forget() }
        store.indexAfterLaunch()
        #expect(store.descendants(of: "root", manager: nil).map(\.id) == ["child"])
        #expect(store.item("child", manager: nil)?.title == "Home child")
    }
}
