import XCTest

/// An Agent opened from inside a page is a secondary page (#9971, #12006): it is pushed over that page, it has Back, Back
/// returns to the page, and the sidebar's root and its selected row stay where they were. A task's card already did this
/// (#9987, `SecondaryPageBackTests`); here the other ways in:
/// - a Brief card's Open, in the main conversation (pushed on the conversation's path);
/// - a to-do page's Agent row (the to-do pushed from the To-dos list);
/// - a knowledge project's "Agents on This Project" row (the entry pushed by view, so the chat is pushed by the page).
/// - a computer's page a link opened, from the conversation, an Agent's chat or a subagent's: its Agent rows, one after
///   another, its Terminal and tabs rows, and what the chats opened there open in turn (their space, a link).
/// Before the fix each made the Agent a root: no Back beside the sidebar, the sidebar's selection on the Agent; on the
/// iPhone it went to the Agents tab instead.
///
/// Against scripts/mock/mock_hub.py with MOCK_TASKS=1 MOCK_TASKS_NO_ASKS=1 MOCK_MANAGERS=0 (PERSONA_MOCK_HUB), the Sidebar
/// layout; the task page's test also needs MOCK_TASKS_SENT=1, and the computer's MOCK_HUB_LINKS=<the mock's own address>
/// MOCK_TERMINAL_PANES=1 MOCK_HOME_TERMINAL=1, from a subagent MOCK_TOPBAR=1 as well (each skips without). `-sideBars YES` (PERSONA_SIDE_BARS=1)
/// lays the pages out as under the open Duo's side bars on any simulator;
/// PERSONA_ORIENTATION=landscape turns the device on its side. PERSONA_SHOTS=<dir> keeps the screens (PERSONA_SHOTS_DEVICE
/// names the device, PERSONA_SHOTS_APPEARANCE the appearance).
final class PageAgentPushTests: XCTestCase {
    private var app: XCUIApplication!
    private var hub = ""
    private static let main = "server/b2e4d6f8-0000-4000-8000-000000000001"
    /// The tests to-do's chat, named by the Brief card's waiting question.
    private static let testsAgent = "macbook/a1f3c2d4-0000-4000-8000-000000000002"
    /// The widget to-do's Agent and one of the weather project's.
    private static let widgetAgent = "macbook/a1f3c2d4-0000-4000-8000-000000000001"
    private static let widgetTitle = "给天气 App 加主屏幕小组件"
    /// The tests Agent's row title in the sidebar.
    private static let testsTitle = "补齐网络层的单元测试"
    /// The widget task's title (its page hosts the widget Agent's chat).
    private static let taskTitle = "修小组件横屏崩溃"
    /// The orders to-do in the list and its one Agent, sharing a title.
    private static let ordersAgent = "server/a1f3c2d4-0000-4000-8000-000000000004"
    private static let ordersTitle = "排查 /orders 接口变慢"
    /// The links of `MOCK_HUB_LINKS=<origin>`, and two Agents on the computer they name.
    private static let computerLink = "放博客的电脑"
    private static let agentLink = "做小组件的 Agent"
    private static let testsLink = "补测试的 Agent"
    /// The row of the conversation's card that opens the widget Agent over it.
    private static let agentCard = "在这里看小组件的 Agent"
    private static let computersAgents = [("blog", "studio/a1f3c2d4-0000-4000-8000-000000000003", "博客迁移到 Astro"),
                                          ("photos", "studio/a1f3c2d4-0000-4000-8000-000000000005", "照片同步脚本支持 HEIC")]
    /// The first one's own message, and its link to the computer it is on.
    private static let blogsMessage = "把博客从 Jekyll 迁移到 Astro"
    private static let ownComputerLink = "这台电脑"
    /// The first one's space.
    private static let computersSpace = "blog"

    private struct Page: Decodable, CustomStringConvertible {
        var root: String
        var path: Int
        var depth: Int
        var description: String { "root \(root), path \(path), depth \(depth)" }
    }

    override func setUpWithError() throws {
        continueAfterFailure = false
        guard let h = ProcessInfo.processInfo.environment["PERSONA_MOCK_HUB"] else {
            throw XCTSkip("needs scripts/mock/mock_hub.py with MOCK_TASKS=1 MOCK_TASKS_NO_ASKS=1 MOCK_MANAGERS=0 (PERSONA_MOCK_HUB)")
        }
        hub = h
        XCUIDevice.shared.orientation = ProcessInfo.processInfo.environment["PERSONA_ORIENTATION"] == "landscape" ? .landscapeLeft : .portrait
    }

    override func tearDown() {
        XCUIDevice.shared.orientation = .portrait
        super.tearDown()
    }

    // MARK: - Tests

    /// A Brief card's Open pushes the chat it names over the main conversation.
    @MainActor func testABriefCardPushesItsAgentWithBack() throws {
        launch()
        let open = app.buttons["打开：Mock 用协议注入还是保留单例？"]
        reveal(open)
        try drillDown(from: "brief", tap: open, agent: Self.testsAgent) {
            app.descendants(matching: .any)["brief.card"].firstMatch
        }
    }

    /// The Agent pushed over the main conversation belongs to the conversation's stack: another Agent picked in the
    /// sidebar is shown at once, not hidden under the pushed chat; the main conversation picked again comes back with the
    /// pushed chat in front, and Back returns to the conversation itself.
    @MainActor func testAnAgentPushedOverTheConversationStaysWithIt() throws {
        launch()
        try skipWithoutColumnBeside()
        let open = app.buttons["打开：Mock 用协议注入还是保留单例？"]
        reveal(open)
        open.tap()
        assertChat(Self.testsAgent)
        let pushed = settled { $0.root == "conversation" && $0.path == 1 }
        XCTAssertEqual(pushed?.path, 1, "the Agent's chat was not pushed over the conversation: \(pushed.map(\.description) ?? "-")")
        shot("stack-0-pushed")

        // Another Agent from the sidebar: the page is that Agent's chat, its root, nothing pushed on it.
        guard let row = sidebarAgentRow(Self.widgetTitle) else { return }
        row.tap()
        assertChat(Self.widgetAgent)
        let picked = settled { $0.root == "agent" && $0.path == 0 }
        XCTAssertEqual(picked?.root, "agent", "the picked Agent is not the page's root: \(picked.map(\.description) ?? "-")")
        XCTAssertEqual(picked?.path, 0, "the conversation's pushed chat is still on the page: \(picked.map(\.description) ?? "-")")
        app.assertOneSelectedSidebarRow("agents.row", containing: Self.widgetTitle, "the Agent picked in the sidebar")
        shot("stack-1-picked")

        // The main conversation again: back as it was left, the pushed chat in front with its Back.
        app.descendants(matching: .any)["sidebar-main"].firstMatch.tap()
        assertChat(Self.testsAgent)
        let back = settled { $0.root == "conversation" && $0.path == 1 }
        XCTAssertEqual(back?.root, "conversation", "the main conversation is not the root: \(back.map(\.description) ?? "-")")
        XCTAssertEqual(back?.path, 1, "the conversation lost its pushed chat: \(back.map(\.description) ?? "-")")
        app.assertOneSelectedSidebarRow("sidebar-main", "the main conversation picked again")
        shot("stack-2-conversation")
        oneBack("the conversation's pushed chat").tap()
        let card = app.descendants(matching: .any)["brief.card"].firstMatch
        XCTAssertTrue(card.waitForExistence(timeout: 10), "Back did not return to the conversation:\n\(app.debugDescription)")
        let root = settled { $0.root == "conversation" && $0.path == 0 }
        XCTAssertEqual(root?.path, 0, "Back left something on the conversation: \(root.map(\.description) ?? "-")")
        shot("stack-3-back")
    }

    /// A task's page opened from the main conversation (the header of a message Persona sent to it, MOCK_TASKS_SENT=1) is the
    /// conversation's too (#13156): before the fix it was pushed by view, outside the path, and stayed in front of the
    /// Agent picked in the sidebar.
    @MainActor func testATaskPageOpenedFromTheConversationStaysWithIt() throws {
        launch()
        try skipWithoutColumnBeside()
        // The rework Persona sent to the widget task: its header ("Persona → @task") opens the task's page.
        let sent = app.descendants(matching: .any).matching(identifier: "exchange.routed")
        guard sent.firstMatch.waitForExistence(timeout: 30) else {
            throw XCTSkip("no message sent to a task: start the mock with MOCK_TASKS_SENT=1")
        }
        let header = sent.buttons.matching(NSPredicate(format: "label CONTAINS %@", Self.taskTitle)).firstMatch
        reveal(header)
        header.tap()
        XCTAssertTrue(waitFor { taskOnPage().map { $0.isHittable } ?? false }, "the task's page did not open:\n\(app.debugDescription)")
        let pushed = settled { $0.root == "conversation" && $0.path == 1 }
        XCTAssertEqual(pushed?.path, 1, "the task's page is not on the conversation's path: \(pushed.map(\.description) ?? "-")")
        shot("task-0-pushed")

        guard let row = sidebarAgentRow(Self.testsTitle) else { return }
        row.tap()
        assertChat(Self.testsAgent)
        let picked = settled { $0.root == "agent" && $0.path == 0 }
        XCTAssertEqual(picked?.root, "agent", "the picked Agent is not the page's root: \(picked.map(\.description) ?? "-")")
        XCTAssertEqual(picked?.path, 0, "something is still pushed on the picked Agent: \(picked.map(\.description) ?? "-")")
        XCTAssertNil(taskOnPage(), "the task's page stayed in front of the picked Agent:\n\(app.debugDescription)")
        shot("task-1-picked")

        app.descendants(matching: .any)["sidebar-main"].firstMatch.tap()
        let back = settled { $0.root == "conversation" && $0.path == 1 }
        XCTAssertEqual(back?.path, 1, "the conversation lost the task's page: \(back.map(\.description) ?? "-")")
        XCTAssertTrue(waitFor { taskOnPage().map { $0.isHittable } ?? false }, "the task's page did not come back:\n\(app.debugDescription)")
        shot("task-2-conversation")
        oneBack("the task's page").tap()
        let root = settled { $0.root == "conversation" && $0.path == 0 }
        XCTAssertEqual(root?.path, 0, "Back did not return to the conversation: \(root.map(\.description) ?? "-")")
        XCTAssertTrue(waitFor { taskOnPage() == nil }, "the task's page is still up after Back:\n\(app.debugDescription)")
        shot("task-3-back")
    }

    /// A to-do's Agent row pushes the Agent's chat over the to-do's page.
    @MainActor func testAToDoPushesItsAgentWithBack() throws {
        launch(["-openShellPage", "todos"])
        XCTAssertTrue(app.staticTexts["补齐网络层的单元测试"].firstMatch.waitForExistence(timeout: 20), "no to-dos:\n\(app.debugDescription)")
        hideOverlaidSidebar()
        // Under In Progress, below the ones that need the owner: scrolled to.
        scrolledTo(app.staticTexts[Self.ordersTitle].firstMatch, "the orders to-do").tap()
        let handTo = app.descendants(matching: .any)["todo.handToAgent"].firstMatch
        XCTAssertTrue(handTo.waitForExistence(timeout: 10), "the to-do's page did not open:\n\(app.debugDescription)")
        // The Agent's row: the one button carrying its title (the to-do's own title is a field).
        let row = scrolledTo(app.buttons.matching(NSPredicate(format: "label CONTAINS %@", Self.ordersTitle)).firstMatch, "the orders Agent's row")
        try drillDown(from: "todo", tap: row, agent: Self.ordersAgent) { handTo }
    }

    /// A knowledge project's Agent row pushes the Agent's chat over the project's page (pushed by view).
    @MainActor func testAKnowledgeProjectPushesItsAgentWithBack() throws {
        // Its row tapped, not `-showKnowledgeEntry`: that pushes the project while this page still comes in, dropped now and then.
        launch(["-openShellPage", "knowledge", "-showKnowledgeKind", "projects"])
        let project = app.buttons.matching(NSPredicate(format: "label BEGINSWITH '天气 App'")).firstMatch
        XCTAssertTrue(project.waitForExistence(timeout: 20), "no project in the list:\n\(app.debugDescription)")
        project.tap()
        let row = agentRow()
        try drillDown(from: "knowledge", tap: row, agent: Self.widgetAgent) { agentRow() }
    }

    /// A computer the conversation links opens over it beside the sidebar, and what that page opens goes over it in turn:
    /// an Agent, then another, the home terminal, the terminals. Each has Back to the computer, and the computer Back to
    /// the conversation. Before the fix an Agent went straight back to the conversation, the computer's page gone too.
    @MainActor func testALinkedComputerPushesItsRowsWithBack() throws {
        launch()
        let link = try computerLink()
        let conversation = probe()
        try openComputer(link)
        for (name, agent, title) in Self.computersAgents {
            let row = computersRow(title)
            try drillDown(from: "computer-\(name)", tap: scrolledTo(row, "\(title)'s row"), agent: agent, title: title) { row }
        }
        for (name, row, page) in [("computer-terminal", "machine.homeTerminal", app.descendants(matching: .any)["home-terminal.all-terminals"].firstMatch),
                                  ("computer-tabs", "machine.terminals", app.navigationBars["标签页"].firstMatch)] {
            let row = app.descendants(matching: .any)[row].firstMatch
            scrolledTo(row, name).tap()
            XCTAssertTrue(page.waitForExistence(timeout: 10), "\(name): its page did not open:\n\(app.debugDescription)")
            let back = pageBack(name)
            shot("\(name)-1-pushed")
            back.tap()
            XCTAssertTrue(waitFor { row.exists && row.isHittable && !page.exists }, "\(name): Back did not return to the computer:\n\(app.debugDescription)")
        }
        pageBack("the computer's page").tap()
        XCTAssertTrue(waitFor { link.exists && !computersFiles.exists }, "Back did not return to the conversation:\n\(app.debugDescription)")
        if let conversation { assertSettled(conversation, "something is left over the conversation") }
        shot("computer-2-conversation")
    }

    /// The same from an Agent's chat that is the first page of the Separate layout's Agents tab. Before the fix the
    /// computer's page was pushed by view there, and the Agents tapped on it landed under it: nothing seemed to happen.
    @MainActor func testAComputerLinkedInTheAgentsTabPushesItsAgents() throws {
        launchInTheAgentsTab()
        let link = try computerLink()
        let chat = probe()
        try openComputer(link)
        for (name, agent, title) in Self.computersAgents {
            let row = computersRow(title)
            try drillDown(from: "tab-computer-\(name)", tap: scrolledTo(row, "\(title)'s row"), agent: agent, title: title) { row }
        }
        pageBack("the computer's page").tap()
        XCTAssertTrue(waitFor { link.exists && !computersFiles.exists }, "Back did not return to the Agent's chat:\n\(app.debugDescription)")
        if let chat { assertSettled(chat, "something is left over the Agent's chat") }
    }

    /// A subagent's chat is pushed by view over its Agent's: the computer it links is a sheet with its own stack, and an Agent
    /// opened there has its own title and Back, not the subagent's. The Agent's chat is a page's first (its overview beside it).
    @MainActor func testAComputerLinkedByASubagentOpensItsAgentsOverItself() throws {
        launch()
        hideOverlaidSidebar()
        try skipOnAPhone()
        let link = app.descendants(matching: .any).matching(NSPredicate(format: "label == %@", Self.agentLink)).firstMatch
        guard link.waitForExistence(timeout: 30) else { throw XCTSkip("no link to an Agent: MOCK_HUB_LINKS=<the mock's own address>") }
        reveal(link, hittable: false)
        tapLink(link)
        let subagent = try openSubagentsComputer()
        openComputersAgents(over: subagent)
        leaveSubagentsComputer(subagent)
    }

    /// The same where that Agent's chat is the first page of the Separate layout's Agents tab.
    @MainActor func testAComputerLinkedByASubagentInTheAgentsTabOpensItsAgentsOverItself() throws {
        launchInTheAgentsTab()
        try skipOnAPhone()
        let subagent = try openSubagentsComputer()
        openComputersAgents(over: subagent)
        leaveSubagentsComputer(subagent)
    }

    /// The same where that Agent's chat is itself a value over the main conversation (a card opened it): its overview is a
    /// sheet, the subagent is picked there, and Back from the subagent brings it up again, which nothing before that does.
    @MainActor func testAComputerLinkedByAPushedAgentsSubagentOpensItsAgentsOverItself() throws {
        launch()
        let (card, conversation) = try openTheCardsAgent()
        let pushed = settled { $0.root == "conversation" && $0.path == 1 }
        XCTAssertEqual(pushed?.root, "conversation", "the Agent's chat is not over the conversation: \(pushed.map(\.description) ?? "-")")
        XCTAssertEqual(pushed?.path, 1, "the Agent's chat is not a value over the conversation: \(pushed.map(\.description) ?? "-")")
        let subagent = try openSubagentsComputer(fromOverview: true)
        openComputersAgents(over: subagent)
        leaveSubagentsComputer(subagent)
        oneBack("the Agent's chat over the conversation").tap()
        XCTAssertTrue(waitFor { card.exists }, "Back did not return to the conversation:\n\(app.debugDescription)")
        if let conversation { assertSettled(conversation, "something is left over the conversation") }
    }

    /// In the computer's sheet an Agent's space goes on the sheet's own stack, and so does what that page opens. Opened from the
    /// list of the space's Agents; ⋯ › More › Space Agents opens it the same, but More does not unfold in the iPad's sheet (iOS 18.6).
    /// Before the fix the space went on the stack under the sheet, and the sheet and the subagent's chat went away.
    @MainActor func testASpaceOpenedInAComputersSheetStaysInIt() throws {
        launchInTheAgentsTab()
        try skipOnAPhone()
        let subagent = try openSubagentsComputer()
        let (_, agent, title) = Self.computersAgents[0]
        let row = computersRow(title)
        scrolledTo(row, "\(title)'s row").tap()
        assertChat(agent, title: title)
        let space = app.navigationBars[Self.computersSpace].firstMatch
        openSpaceFromItsAgents()
        XCTAssertTrue(space.waitForExistence(timeout: 10) && waitFor { space.isHittable }, "the Agent's space did not open in the sheet:\n\(app.debugDescription)")
        assertUnder(subagent, pages: 3, "the space went on the stack under the sheet")
        shot("sheet-space")
        // Its Agent again, and from there the space: the page already there, not another one over it.
        scrolledTo(computersRow(title), "\(title) in its space").tap()
        assertChat(agent, title: title)
        openSpaceFromItsAgents()
        XCTAssertTrue(waitFor { space.exists && space.isHittable }, "the space did not come back:\n\(app.debugDescription)")
        // The computer's own list of spaces.
        let computer = app.buttons.matching(NSPredicate(format: "label IN %@", ["Mac Studio 上的所有项目", "All projects on Mac Studio"])).firstMatch
        computer.tap()
        XCTAssertTrue(waitFor { !space.exists }, "the space's computer did not open:\n\(app.debugDescription)")
        assertUnder(subagent, pages: 4, "the computer's spaces went on the stack under the sheet")
        pageBack("the computer's spaces").tap()
        XCTAssertTrue(waitFor { space.exists && space.isHittable }, "Back did not return to the space:\n\(app.debugDescription)")
        pageBack("the space").tap()
        assertChat(agent, title: title)
        oneBack("\(title): the Agent's chat").tap()
        XCTAssertTrue(waitFor { row.exists && row.isHittable && computersFiles.exists }, "Back did not return to the computer:\n\(app.debugDescription)")
        leaveSubagentsComputer(subagent)
    }

    /// A link in the computer's sheet to an Agent, whose chat opens in the Separate layout's other tab: the sheet, which would
    /// cover it, goes. (In its own tab the page's first chat changes, and the sheet over the old one goes with it.)
    @MainActor func testALinkInAComputersSheetClosesIt() throws {
        _ = try openAnAgentInAComputersSheet()
        tapLink(chatLink(Self.testsLink))
        assertSheetClosed()
        shot("sheet-link")
    }

    /// A link takes the chat away at once, and the sheet, over a message being edited there too: the words are there at that
    /// message's next Edit. Given up, it starts from the message again.
    @MainActor func testAnEditKeepsItsWordsOverAJumpInTheSidebarLayout() throws { try editOverAJump(layout: "sidebar") }

    /// The Agent opens in the other tab, and the sheet closes by itself.
    @MainActor func testAnEditKeepsItsWordsOverAJumpInTheSeparateLayout() throws { try editOverAJump(layout: "separate") }

    @MainActor private func editOverAJump(layout: String) throws {
        _ = try openAnAgentInAComputersSheet(layout: layout)
        let (_, agent, title) = Self.computersAgents[0], words = "，周五前"
        func hasWords(_ field: XCUIElement) -> Bool { (field.value as? String)?.contains(words) == true }
        var field = editBlogsMessage()
        field.typeText(words) // it comes with the keyboard, and a tap in it puts that down
        XCTAssertTrue(waitFor { hasWords(field) }, "nothing was typed: \(field.value ?? "-")")
        shot("edit-\(layout)-0-typed")
        tapLink(chatLink(Self.testsLink))
        assertSheetClosed()
        XCTAssertFalse(field.exists, "the editor is still up:\n\(app.debugDescription)")
        shot("edit-\(layout)-1-jumped")

        XCUIDevice.shared.system.open(URL(string: "persona://session/" + agent)!) // as a notification does
        let ask = XCUIApplication(bundleIdentifier: "com.apple.springboard").buttons.matching(NSPredicate(format: "label IN %@", ["打开", "Open"])).firstMatch
        if ask.waitForExistence(timeout: 3) { ask.tap() }
        assertChat(agent, title: title)
        field = editBlogsMessage()
        XCTAssertTrue(waitFor { hasWords(field) }, "the words are gone: \(field.value ?? "-")")
        shot("edit-\(layout)-2-again")
        app.buttons["chat.inlineEdit.cancel"].firstMatch.tap()
        XCTAssertTrue(waitFor { !field.exists }, "the edit did not close:\n\(app.debugDescription)")
        field = editBlogsMessage()
        XCTAssertFalse(hasWords(field), "given up, and still there: \(field.value ?? "-")")
    }

    /// A computer linked by a chat in a computer's sheet goes on the sheet's stack, with Back to the chat. In a sheet over that
    /// one, as before the fix, a link in a chat opened there showed its Agent under both.
    @MainActor func testAComputerLinkedInAComputersSheetGoesOnItsStack() throws {
        let subagent = try openAnAgentInAComputersSheet()
        let (_, agent, title) = Self.computersAgents[0]
        for step in ["there and back", "again"] {
            tapLink(chatLink(Self.ownComputerLink))
            XCTAssertTrue(computersFiles.waitForExistence(timeout: 10), "\(step): the computer's page did not open:\n\(app.debugDescription)")
            assertUnder(subagent, pages: 3, "\(step): the computer's page is not on the sheet's stack")
            shot("sheet-computer")
            guard step != "again" else { break }
            pageBack("the computer's page").tap()
            XCTAssertTrue(waitFor { !computersFiles.exists }, "Back did not leave the computer's page:\n\(app.debugDescription)")
            assertChat(agent, title: title)
        }
        scrolledTo(computersRow(title), "\(title)'s row").tap()
        assertUnder(subagent, pages: 4, "the Agent's chat is not on the sheet's stack")
        tapLink(chatLink(Self.testsLink))
        assertSheetClosed()
    }

    // MARK: - Steps

    /// The widget Agent's chat, the first page of the Separate layout's Agents tab.
    @MainActor private func launchInTheAgentsTab() {
        probeName = "sidebar-page-agents-stack"
        launch(inTheAgentsTab: Self.widgetAgent)
        assertChat(Self.widgetAgent, title: Self.widgetTitle)
    }

    /// The widget Agent's chat pushed over the main conversation by a card in it: the card, and the conversation's page before.
    @MainActor private func openTheCardsAgent() throws -> (card: XCUIElement, conversation: Page?) {
        hideOverlaidSidebar()
        try skipOnAPhone()
        let card = app.buttons.matching(NSPredicate(format: "label CONTAINS %@", Self.agentCard)).firstMatch
        guard card.waitForExistence(timeout: 30) else { throw XCTSkip("no card for an Agent: MOCK_HUB_LINKS=<the mock's own address>") }
        reveal(card, hittable: false)
        let conversation = probe()
        card.tapCenter() // in place, and still not hittable
        assertChat(Self.widgetAgent, title: Self.widgetTitle)
        return (card, conversation)
    }

    /// The blog Agent's chat over the page of its computer, in a sheet over a subagent's chat in the Separate layout's Persona
    /// tab, or the Sidebar layout's column. What the sheet is over.
    @MainActor private func openAnAgentInAComputersSheet(layout: String = "separate") throws -> SubagentsComputer {
        launch(layout: layout)
        _ = try openTheCardsAgent()
        let subagent = try openSubagentsComputer()
        let (_, agent, title) = Self.computersAgents[0]
        scrolledTo(computersRow(title), "\(title)'s row").tap()
        assertChat(agent, title: title)
        return subagent
    }

    /// The blog Agent's chat is in front, and the user's message there is edited in place. The editor's field.
    @MainActor private func editBlogsMessage() -> XCUIElement {
        let own = app.staticTexts.matching(NSPredicate(format: "label BEGINSWITH %@", Self.blogsMessage)).firstMatch
        let edit = app.buttons["编辑"].firstMatch
        XCTAssertTrue(own.waitForExistence(timeout: 10), "no message of yours in the chat:\n\(app.debugDescription)")
        sleep(1) // the push
        for _ in 0..<3 where !edit.exists {
            own.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).press(forDuration: 0.6)
            _ = edit.waitForExistence(timeout: 3)
        }
        edit.tap()
        let field = app.descendants(matching: .any)["chat.inlineEdit.field"].firstMatch
        XCTAssertTrue(field.waitForExistence(timeout: 10), "the message is not edited in place:\n\(app.debugDescription)")
        return field
    }

    /// A link in the blog Agent's chat, in view.
    @MainActor private func chatLink(_ label: String) -> XCUIElement {
        let link = app.descendants(matching: .any).matching(NSPredicate(format: "label == %@", label)).firstMatch
        reveal(link, hittable: false, above: 0.88)
        return link
    }

    /// The tests Agent's chat, which a link in the sheet opened, with the sheet gone from over it.
    @MainActor private func assertSheetClosed() {
        assertChat(Self.testsAgent, title: Self.testsTitle)
        let sheets = app.buttons.matching(NSPredicate(format: "identifier == 'chat.title' AND value == %@", Self.computersAgents[0].1)).firstMatch
        XCTAssertTrue(waitFor { !sheets.exists }, "the sheet is still over the chat its link opened:\n\(app.debugDescription)")
    }

    /// The link to the computer in the chat in front, in view.
    @MainActor private func computerLink() throws -> XCUIElement {
        hideOverlaidSidebar()
        try skipOnAPhone()
        let link = app.descendants(matching: .any).matching(NSPredicate(format: "label == %@", Self.computerLink)).firstMatch
        guard link.waitForExistence(timeout: 30) else {
            throw XCTSkip("no link to a computer: start the mock with MOCK_HUB_LINKS=<its own address>")
        }
        reveal(link, hittable: false, above: 0.88) // a short chat does not scroll: just over the composer
        return link
    }

    @MainActor private var computersFiles: XCUIElement { app.descendants(matching: .any)["machine.files"].firstMatch }

    /// A link inside a reply is text to XCUITest, not hittable, and as wide as its line: tapped on its first words.
    @MainActor private func tapLink(_ link: XCUIElement) {
        link.coordinate(withNormalizedOffset: CGVector(dx: 0, dy: 0.5)).withOffset(CGVector(dx: 30, dy: 0)).tap()
    }

    /// Its page is a value on the stack of the chat in front; `sheet`: a sheet, and that stack stays as it was.
    @MainActor private func openComputer(_ link: XCUIElement, sheet: Bool = false) throws {
        let under = probe()
        tapLink(link)
        XCTAssertTrue(computersFiles.waitForExistence(timeout: 10), "the computer's page did not open:\n\(app.debugDescription)")
        guard let under else { return XCTAssertNotEqual(UIDevice.current.userInterfaceIdiom, .pad, "no \(probeName) to read") }
        if sheet {
            sleep(1)
            assertSettled(under, "the computer's page went on the stack under its sheet")
        } else {
            assertSettled(Page(root: under.root, path: under.path + 1, depth: under.depth + 1), "the computer's page is not a value over \(under)")
        }
    }

    /// An Agent's row on the computer's page: not the sidebar's, nor the chat's own title while it slides away after Back, nor
    /// Back itself, named after the chat the computer was linked in.
    @MainActor private func computersRow(_ title: String) -> XCUIElement {
        let names = "label CONTAINS %@ AND NOT identifier IN {'agents.row', 'chat.title', 'chat.compactTitle', 'BackButton'}"
        return app.buttons.matching(NSPredicate(format: names + " AND NOT (identifier == '' AND label == %@)", title, title)).firstMatch
    }

    /// A subagent's chat with the computer it links in front, in a sheet: the Agent's page and the subagent's, as they were, and
    /// whether the subagent was picked in the Agent's overview.
    private struct SubagentsComputer {
        var agent: Page?
        var subagent: Page?
        var link: XCUIElement
        var fromOverview: Bool
    }

    @MainActor private var subagentsPage: XCUIElement { app.descendants(matching: .any)["subagent.detail-page"].firstMatch }
    @MainActor private var overviewsRow: XCUIElement { app.descendants(matching: .any)["overview.subagents.row"].firstMatch }
    /// The sheet's Close.
    @MainActor private var close: XCUIElement? {
        app.buttons.matching(NSPredicate(format: "label IN %@", ["关闭", "Close"])).allElementsBoundByIndex.first { $0.exists && $0.isHittable }
    }

    /// From the Agent's chat in front to its running subagent's, to the computer that one links. `fromOverview`: the subagent
    /// is picked in the Agent's overview, a sheet there.
    @MainActor private func openSubagentsComputer(fromOverview: Bool = false) throws -> SubagentsComputer {
        assertChat(Self.widgetAgent, title: Self.widgetTitle)
        let running = app.buttons["chat.status-line"].firstMatch
        guard running.waitForExistence(timeout: 10) else { throw XCTSkip("no running subagent: start the mock with MOCK_TOPBAR=1") }
        let agent = probe()
        if fromOverview {
            app.buttons.matching(NSPredicate(format: "identifier == 'chat.title' AND value == %@", Self.widgetAgent)).firstMatch.tap()
            XCTAssertTrue(waitFor { close != nil }, "the Agent's overview is not a sheet:\n\(app.debugDescription)")
            sleep(1)
            scrolledTo(overviewsRow, "the overview's subagent").tap()
        } else {
            running.tap()
        }
        XCTAssertTrue(subagentsPage.waitForExistence(timeout: 10), "the subagent's chat did not open:\n\(app.debugDescription)")
        sleep(1)
        let link = try computerLink()
        let subagent = probe()
        try openComputer(link, sheet: true)
        return SubagentsComputer(agent: agent, subagent: subagent, link: link, fromOverview: fromOverview)
    }

    /// Each of the computer's Agents in turn, opened over it in the sheet, with its own title, and Back to the computer.
    @MainActor private func openComputersAgents(over opened: SubagentsComputer) {
        for (name, agent, title) in Self.computersAgents {
            let row = computersRow(title)
            scrolledTo(row, "\(title)'s row").tap()
            assertChat(agent, title: title)
            shot("subagent-\(name)")
            assertUnder(opened, pages: 2, "\(title): pushed on the stack under the sheet")
            oneBack("\(title): the Agent's chat").tap()
            XCTAssertTrue(waitFor { row.exists && row.isHittable && computersFiles.exists }, "\(title): Back did not return to the computer:\n\(app.debugDescription)")
        }
    }

    /// Closes the computer's sheet, back to the subagent's chat, and from there back to the Agent's.
    @MainActor private func leaveSubagentsComputer(_ opened: SubagentsComputer) {
        XCTAssertNotNil(close, "the computer's sheet has no Close:\n\(app.debugDescription)")
        close?.tap()
        XCTAssertTrue(waitFor { !computersFiles.exists && subagentsPage.exists && opened.link.exists }, "Close did not return to the subagent's chat:\n\(app.debugDescription)")
        assertUnder(opened, "the subagent's chat went with the sheet")
        XCTAssertFalse(overviewsRow.exists, "the Agent's overview came up over the subagent's chat")
        oneBack("the subagent's chat").tap()
        XCTAssertTrue(waitFor { !subagentsPage.exists }, "Back did not leave the subagent's chat:\n\(app.debugDescription)")
        if opened.fromOverview {
            XCTAssertTrue(overviewsRow.waitForExistence(timeout: 10), "the overview the subagent was picked in did not come back:\n\(app.debugDescription)")
            sleep(1)
            close?.tap()
            XCTAssertTrue(waitFor { !overviewsRow.exists }, "the overview did not close:\n\(app.debugDescription)")
            sleep(2)
            XCTAssertFalse(overviewsRow.exists, "the overview came up again")
        }
        assertChat(Self.widgetAgent, title: Self.widgetTitle)
        if let agent = opened.agent { assertSettled(agent, "something is left over the Agent's chat") }
    }

    /// The stack under the computer's sheet is as it was. The probe's depth is the deepest stack's: the sheet's own, once it has
    /// more `pages` than the one under it.
    @MainActor private func assertUnder(_ opened: SubagentsComputer, pages: Int = 1, _ what: String) {
        if let under = opened.subagent { assertSettled(Page(root: under.root, path: under.path, depth: max(under.depth, pages)), what) }
    }

    /// The Agent's space from the list of its Agents (the button at the end of their strip), a sheet over the computer's.
    @MainActor private func openSpaceFromItsAgents() {
        let agents = app.buttons.matching(NSPredicate(format: "label BEGINSWITH '同一空间的' OR label CONTAINS 'in this space'")).firstMatch
        XCTAssertTrue(agents.waitForExistence(timeout: 10), "no list of the space's Agents:\n\(app.debugDescription)")
        sleep(1) // the push
        agents.tapCenter()
        let all = app.buttons.matching(NSPredicate(format: "label IN %@", ["空间 \(Self.computersSpace) 的所有 Agent", "All agents in space \(Self.computersSpace)"])).firstMatch
        XCTAssertTrue(all.waitForExistence(timeout: 10), "the list does not name its space:\n\(app.debugDescription)")
        sleep(1)
        all.tapCenter()
    }

    /// The page in front of the sidebar is back to `page`: root, path and depth.
    @MainActor private func assertSettled(_ page: Page, _ what: String) {
        XCTAssertEqual(settled { $0.description == page.description }?.description, page.description, what)
    }

    /// Taps `tap` on the page in front and checks the drill-down: the Agent's chat on top, the sidebar's root and selected
    /// row unchanged, one Back, and Back returns to the page (`page` is there again), the sidebar still unchanged.
    @MainActor private func drillDown(from name: String, tap: XCUIElement, agent: String, title: String? = nil, page: () -> XCUIElement) throws {
        let before = probe()
        let selected = sidebarSelection()
        shot("\(name)-0-page")
        tap.tap()
        assertChat(agent, title: title)
        if let before {
            let pushed = settled { $0.path > before.path || $0.depth > before.depth }
            XCTAssertEqual(pushed?.root, before.root, "\(name): the Agent was made a root: \(before) → \(pushed.map(\.description) ?? "-")")
            XCTAssertTrue((pushed?.path ?? 0) > before.path || (pushed?.depth ?? 0) > before.depth,
                          "\(name): the Agent's chat was not pushed: \(before) → \(pushed.map(\.description) ?? "-")")
        }
        if let selected {
            XCTAssertEqual(sidebarSelection(), selected, "\(name): the sidebar's selection moved to the Agent")
        }
        XCTAssertFalse(app.descendants(matching: .any)["chat-sidebar-button"].exists, "\(name): the sidebar's button on a pushed chat")
        let back = oneBack("\(name): the Agent's chat")
        shot("\(name)-1-pushed")
        back.tap()
        let target = page()
        XCTAssertTrue(waitFor { target.exists && target.isHittable }, "\(name): Back did not return to the page:\n\(app.debugDescription)")
        let chat = app.buttons.matching(NSPredicate(format: "identifier IN {'chat.title', 'chat.compactTitle'}")).firstMatch
        XCTAssertTrue(waitFor { !chat.exists }, "\(name): the Agent's chat is still up")
        if let before { assertSettled(before, "\(name): Back did not leave the stack as it was") }
        if let selected {
            XCTAssertEqual(sidebarSelection(), selected, "\(name): the sidebar's selection moved after Back")
        }
        shot("\(name)-2-back")
    }

    // MARK: - Helpers

    /// In the conversation, in the Sidebar layout; `inTheAgentsTab`: in that Agent's chat there, in the Separate layout.
    @MainActor private func launch(_ extra: [String] = [], inTheAgentsTab agent: String? = nil, layout: String = "sidebar") {
        app = XCUIApplication()
        let url = "persona://pair?url=" + hub.addingPercentEncoding(withAllowedCharacters: .alphanumerics)! + "&token=mock"
        let sideBars = ProcessInfo.processInfo.environment["PERSONA_SIDE_BARS"] == "1"
        app.launchArguments = ["-pairURL", url, "-holdChromeOpen", "YES", "-ui.scheme", "system", "-dev.openChat", "", "-probes", "YES",
                               "-sideBars", sideBars ? "YES" : "NO"]
            + (agent.map { ["-app.navigation", "separate", "-tab", "dev", "-openSession", $0] }
               ?? ["-app.navigation", layout, "-tab", "assistant", "-openAssistant", Self.main]) + extra
        app.launchEnvironment["PERSONA_UI_TEST_SESSION"] = "1"
        app.launchPinned()
        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let allow = springboard.buttons.matching(NSPredicate(format: "label IN %@", ["Allow", "允许"])).firstMatch
        if allow.waitForExistence(timeout: 3) { allow.tap() }
    }

    /// A sidebar laid over the page (the open Duo upright) covers it: slid away with its own button.
    @MainActor private func hideOverlaidSidebar() {
        let fold = app.descendants(matching: .any)["sidebar-fold-column"].firstMatch
        guard fold.exists, fold.isHittable, app.windows.firstMatch.frame.width < 1000 else { return }
        let main = app.descendants(matching: .any)["sidebar-main"].firstMatch
        if main.exists, main.isHittable, main.frame.maxX > app.windows.firstMatch.frame.width * 0.45 { fold.tap() }
    }

    @MainActor private func skipOnAPhone() throws {
        guard app.windows.firstMatch.horizontalSizeClass == .regular else { throw XCTSkip("on a phone the computer's page is a sheet") }
    }

    /// These need the sidebar beside the page (an iPad, the open Duo on its side): on a phone, or the open Duo upright
    /// where the column is laid over the page, it is a drawer, and a task's page rises as a sheet.
    @MainActor private func skipWithoutColumnBeside() throws {
        let main = app.descendants(matching: .any)["sidebar-main"].firstMatch
        let beside = main.waitForExistence(timeout: 20) && main.isHittable && main.frame.maxX < app.windows.firstMatch.frame.width * 0.45
        if !beside { throw XCTSkip("the sidebar is not beside the page on this screen") }
    }

    /// The Agent's row titled `title` in the sidebar's Agents list, the column scrolled to it; nil (skipped) where the
    /// column is not beside the page (a phone's drawer, the open Duo upright's overlay).
    @MainActor private func sidebarAgentRow(_ title: String) -> XCUIElement? {
        let main = app.descendants(matching: .any)["sidebar-main"].firstMatch
        guard main.exists, main.isHittable else {
            XCTFail("the sidebar is not beside the page:\n\(app.debugDescription)")
            return nil
        }
        let row = app.buttons.matching(identifier: "agents.row").matching(NSPredicate(format: "label CONTAINS %@", title)).firstMatch
        let column = app.windows.firstMatch.coordinate(withNormalizedOffset: .zero)
            .withOffset(CGVector(dx: main.frame.midX, dy: app.windows.firstMatch.frame.height * 0.6))
        for _ in 0..<12 where !(row.exists && row.isHittable) {
            column.press(forDuration: 0.05, thenDragTo: column.withOffset(CGVector(dx: 0, dy: -200)))
            usleep(500_000)
        }
        XCTAssertTrue(row.exists && row.isHittable, "no \(title) row in the sidebar:\n\(app.debugDescription)")
        return row
    }

    /// The task's page in front: its header (the hosted chat's `chat.title`, named for the task) on the page beside the
    /// sidebar, hittable; nil while there is none. Not the task's name elsewhere (a message's header in the conversation).
    @MainActor private func taskOnPage() -> XCUIElement? {
        let main = app.descendants(matching: .any)["sidebar-main"].firstMatch
        let pageStart = main.exists ? main.frame.maxX : 0
        return app.buttons.matching(identifier: "chat.title").matching(NSPredicate(format: "label BEGINSWITH %@", Self.taskTitle))
            .allElementsBoundByIndex.first { $0.exists && $0.frame.minX >= pageStart && $0.isHittable }
    }

    @MainActor private func waitFor(_ done: () -> Bool) -> Bool {
        let deadline = Date.now.addingTimeInterval(15)
        while !done() && Date.now < deadline { usleep(300_000) }
        return done()
    }

    /// The weather widget Agent's row on the page in front, scrolled into view.
    @MainActor private func agentRow() -> XCUIElement {
        // Not the sidebar's row, there and out of reach while the sidebar is away.
        let row = app.buttons.matching(NSPredicate(format: "label CONTAINS %@ AND identifier != 'agents.row'", Self.widgetTitle)).firstMatch
        return row.exists ? scrolledTo(row, "the widget Agent's row") : scrolledTo(app.staticTexts[Self.widgetTitle].firstMatch, "the widget Agent's row")
    }

    /// `element`, the page in front dragged up until it is on screen and hittable.
    @MainActor private func scrolledTo(_ element: XCUIElement, _ what: String) -> XCUIElement {
        let deadline = Date.now.addingTimeInterval(30)
        while Date.now < deadline {
            if element.exists, element.isHittable { return element }
            let window = app.windows.firstMatch
            window.coordinate(withNormalizedOffset: CGVector(dx: 0.7, dy: 0.7))
                .press(forDuration: 0.05, thenDragTo: window.coordinate(withNormalizedOffset: CGVector(dx: 0.7, dy: 0.4)))
            usleep(400_000)
        }
        XCTFail("no \(what):\n\(app.debugDescription)")
        return element
    }

    /// Drags the conversation until `element` sits in the middle band of the window, clear of the bars.
    @MainActor private func reveal(_ element: XCUIElement, hittable: Bool = true, above bottom: CGFloat = 0.75) {
        XCTAssertTrue(element.waitForExistence(timeout: 30), "not found: \(element)\n\(app.debugDescription)")
        let window = app.windows.firstMatch.frame
        let band = (window.minY + window.height * 0.2)...(window.minY + window.height * bottom)
        let middle = app.windows.firstMatch.coordinate(withNormalizedOffset: CGVector(dx: 0.7, dy: 0.5))
        for _ in 0..<14 where !(band.contains(element.frame.midY) && (!hittable || element.isHittable)) {
            let to = app.windows.firstMatch.coordinate(withNormalizedOffset: CGVector(dx: 0.7, dy: element.frame.midY < band.lowerBound ? 0.75 : 0.25))
            middle.press(forDuration: 0.1, thenDragTo: to, withVelocity: .slow, thenHoldForDuration: 0.2)
        }
        XCTAssertTrue(band.contains(element.frame.midY) && (!hittable || element.isHittable), "can't bring \(element) into view: \(element.frame)")
    }

    /// The Agents tab of the Separate layout has its own, in its list: the one on its page goes when a page is pushed over it.
    private var probeName = "sidebar-page"
    @MainActor private func probe() -> Page? { app.probe(probeName, as: Page.self) }

    @MainActor private func settled(_ done: (Page) -> Bool) -> Page? {
        let deadline = Date.now.addingTimeInterval(10)
        var last = probe()
        while Date.now < deadline {
            if let p = last, done(p) { return p }
            Thread.sleep(forTimeInterval: 0.3)
            last = probe()
        }
        return last
    }

    /// The sidebar's selected rows, where the column is on screen beside the page; nil where it is away.
    @MainActor private func sidebarSelection() -> [String]? {
        let main = app.descendants(matching: .any)["sidebar-main"].firstMatch
        guard main.exists, main.isHittable else { return nil }
        // Ids, not labels: a row's label carries a relative time ("2 minutes ago") that moves on its own.
        return app.selectedSidebarRows().map(\.id)
    }

    /// The chat of `session` in front, under its own title. Found by its key: under a sheet another chat's header is there
    /// too. A finished turn nobody has seen folds the header as the chat opens (`landUnderInput`), whatever
    /// `-holdChromeOpen` says: its slim bar opens it again. Read from a snapshot, it can go between a check and a read.
    @MainActor private func assertChat(_ session: String, title: String? = nil) {
        let header = app.buttons.matching(NSPredicate(format: "identifier == 'chat.title' AND value == %@", session)).firstMatch
        let slim = app.buttons.matching(identifier: "chat.compactTitle")
        var label: String?
        let up = waitFor {
            if label == nil, header.exists { label = (try? header.snapshot())?.label }
            if label == nil { slim.allElementsBoundByIndex.first { $0.exists && $0.isHittable }?.tap() }
            return label != nil
        }
        XCTAssertTrue(up, "the Agent's chat did not open:\n\(app.debugDescription)")
        if let title { XCTAssertTrue(label?.hasPrefix(title) == true, "the chat of \(title) is titled \(label ?? "-")") }
    }

    /// The page's one way back, hittable, read once the page has settled.
    @MainActor private func oneBack(_ step: String) -> XCUIElement {
        let backs = app.buttons.matching(NSPredicate(format: "identifier == 'BackButton' OR label IN %@", ["返回", "Back"]))
        XCTAssertTrue(backs.firstMatch.waitForExistence(timeout: 10), "\(step): no Back:\n\(app.debugDescription)")
        sleep(1)
        let shown = backs.allElementsBoundByIndex.filter { $0.exists && $0.isHittable }
        XCTAssertEqual(shown.count, 1, "\(step): \(shown.count) Backs:\n\(app.debugDescription)")
        return shown.first ?? backs.firstMatch
    }

    /// The system's Back of a page with a navigation bar beside the sidebar: iOS 18 names it for the page under, with no
    /// identifier, so it is the bar's first button.
    @MainActor private func pageBack(_ step: String) -> XCUIElement {
        sleep(1)
        let bars = app.navigationBars.allElementsBoundByIndex.filter { $0.exists && $0.isHittable }
        let back = bars.last?.buttons.allElementsBoundByIndex.filter { $0.exists && $0.isHittable }.min { $0.frame.minX < $1.frame.minX }
        XCTAssertNotNil(back, "\(step): no Back:\n\(app.debugDescription)")
        return back ?? app.navigationBars.buttons.firstMatch
    }

    @MainActor private func shot(_ name: String) {
        let env = ProcessInfo.processInfo.environment
        guard let dir = env["PERSONA_SHOTS"] else { return }
        let device = env["PERSONA_SHOTS_DEVICE"] ?? (UIDevice.current.userInterfaceIdiom == .pad ? "ipad" : "iphone")
        let appearance = env["PERSONA_SHOTS_APPEARANCE"] ?? "light"
        sleep(1)
        try? app.screenshot().pngRepresentation.write(to: URL(fileURLWithPath: dir).appendingPathComponent("agentpush-\(device)-\(appearance)-\(name).png"))
    }
}
