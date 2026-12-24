import XCTest

/// Real iPhone navigation against Fixtures/dispatch_hub.py: each dispatch names only its own tasks. A live Agent is
/// pushed on the Assistant stack, Back returns to the same conversation, and a task still starting opens its own
/// detail. PERSONA_MOCK_HUB supplies the loopback URL; PERSONA_SHOTS / PERSONA_SHOTS_APPEARANCE save light/dark evidence.
final class DispatchedTaskCardTests: XCTestCase {
    private var hub: String!

    override func setUpWithError() throws {
        continueAfterFailure = false
        guard let hub = ProcessInfo.processInfo.environment["PERSONA_MOCK_HUB"] else {
            throw XCTSkip("needs Fixtures/dispatch_hub.py (PERSONA_MOCK_HUB)")
        }
        self.hub = hub
    }

    /// `layout`: the Separate layout, as the other tests run in, or `tabs`, the one an iPhone has with nothing picked.
    @MainActor private func launch(largestText: Bool = false, layout: String = "separate") -> XCUIApplication {
        let app = XCUIApplication()
        let url = "persona://pair?url=" + hub.addingPercentEncoding(withAllowedCharacters: .alphanumerics)! + "&token=mock"
        app.launchArguments = ["-pairURL", url, "-holdChromeOpen", "YES", "-ui.scheme", "system", "-tab", "assistant", "-dev.openChat", "",
                               "-openAssistant", "server/b2e4d6f8-0000-4000-8000-000000000001",
                               "-app.navigation", layout, "-shell.tabs.noticeSeen", "YES",
                               "-AppleLanguages", "(zh-Hans)", "-AppleLocale", "zh_CN"]
        if largestText { app.launchArguments += ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL"] }
        app.launchEnvironment["PERSONA_UI_TEST_SESSION"] = "1"
        app.launchPinned()
        XCTAssertTrue(app.buttons["action-bar.running"].waitForExistence(timeout: 20), app.debugDescription)
        return app
    }

    /// The icon confirmation is a SpringBoard window, not part of the app's accessibility tree. Dismiss only that
    /// informational confirmation; never automatically answer a permission request for this screenshot fixture.
    @MainActor private func dismissIconConfirmation() {
        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let alert = springboard.alerts.firstMatch
        guard alert.waitForExistence(timeout: 1) else { return }
        let iconText = alert.staticTexts.matching(NSPredicate(format: "label CONTAINS '图标' OR label CONTAINS[c] 'icon'")).firstMatch
        guard iconText.exists else { return }
        for label in ["好", "OK"] where alert.buttons[label].exists {
            alert.buttons[label].tap()
            XCTAssertTrue(alert.waitForNonExistence(timeout: 5), "icon confirmation stayed over the screenshot")
            return
        }
    }

    @MainActor private func shot(_ app: XCUIApplication, _ name: String) throws {
        dismissIconConfirmation()
        guard let dir = ProcessInfo.processInfo.environment["PERSONA_SHOTS"] else { return }
        let appearance = ProcessInfo.processInfo.environment["PERSONA_SHOTS_APPEARANCE"] ?? "unknown"
        try app.screenshot().pngRepresentation.write(to: URL(fileURLWithPath: "\(dir)/iphone-\(appearance)-\(name).png"))
    }

    /// The first card can sit under the Assistant tabs. `isHittable` is then true while a tap lands on the tab, so
    /// keep scrolling until the whole card is between the tab bar and the dock. Their frames come from the app.
    @MainActor private func link(_ app: XCUIApplication, _ id: String) -> XCUIElement {
        let link = app.buttons["dispatch.task.\(id)"]
        let tabs = app.buttons.matching(NSPredicate(format: "identifier IN %@", ["shell-assistant", "assistant-new"])).firstMatch
        let dock = app.otherElements["action-bar"]
        let deadline = Date.now.addingTimeInterval(30)
        while Date.now < deadline {
            if link.exists {
                let frame = link.frame
                let top = tabs.exists ? tabs.frame.maxY : app.frame.minY
                let bottom = dock.exists ? dock.frame.minY : app.frame.maxY
                if link.isHittable, frame.minY >= top, frame.maxY <= bottom { return link }
                if frame.minY < top { app.swipeDown(velocity: .slow) } else { app.swipeUp(velocity: .slow) }
            }
            usleep(400_000)
        }
        XCTFail("no dispatch link for \(id):\n\(app.debugDescription)")
        return link
    }

    @MainActor private func assertPush(_ app: XCUIApplication, title: String, session: String) {
        let header = app.buttons.matching(identifier: "chat.title").firstMatch
        XCTAssertTrue(header.waitForExistence(timeout: 10), app.debugDescription)
        let deadline = Date.now.addingTimeInterval(10)
        while !header.label.hasPrefix(title) && Date.now < deadline { usleep(200_000) }
        XCTAssertTrue(header.label.hasPrefix(title), "opened another Agent: \(header.label)")
        XCTAssertEqual(header.value as? String, session, "the rendered conversation is not the dispatched SessionKey")
        XCTAssertFalse(app.buttons["关闭"].exists, "opened a sheet instead of pushing")
        XCTAssertFalse(app.buttons["task-detail.fullscreen"].exists, "opened the task sheet")
        XCTAssertFalse(app.buttons["action-bar.running"].isHittable, "the Assistant dock shows through the pushed chat")
        XCTAssertFalse(app.otherElements["action-tray.running"].exists, "opened the entire In Progress tray")
    }

    @MainActor private func back(_ app: XCUIApplication) {
        let button = app.buttons["返回"].firstMatch
        XCTAssertTrue(button.waitForExistence(timeout: 5), app.debugDescription)
        button.tap()
        let running = app.buttons["action-bar.running"]
        let deadline = Date.now.addingTimeInterval(10)
        while !running.isHittable && Date.now < deadline { usleep(200_000) }
        XCTAssertTrue(running.isHittable, "Back did not return to the Assistant conversation:\n\(app.debugDescription)")
        XCTAssertFalse(app.buttons["关闭"].exists, "a sheet reopened after Back")
    }

    @MainActor private func taskRow(_ app: XCUIApplication, _ title: String) -> XCUIElement {
        app.trayTasks.matching(NSPredicate(format: "label CONTAINS %@", title)).firstMatch
    }

    /// The number an entry's button says.
    @MainActor private func number(_ entry: XCUIElement) -> Int? {
        entry.label.split(whereSeparator: { !$0.isNumber }).first.flatMap { Int($0) }
    }

    /// Waits until the open tray's rows stay the same for a second: tasks, sessions and states come in separate pulls.
    @MainActor private func waitForStillRows(_ app: XCUIApplication, timeout: TimeInterval = 20) {
        var last = -1
        let deadline = Date.now.addingTimeInterval(timeout)
        while Date.now < deadline {
            let rows = app.trayRows.count + app.trayAgents.count
            if rows == last { return }
            last = rows
            usleep(1_000_000)
        }
    }

    /// todo_create has no dispatch: its one open row is Not started/offline, never Starting or working (#7552). The
    /// unloaded-plan and live-Agent controls keep their old presentation. Run against light/dark for tray evidence.
    @MainActor func testPlainTodoIsStillAndPendingDispatchStartsInProgressTray() throws {
        for largest in [false, true] {
            let app = launch(largestText: largest)
            let running = app.openActionTray("running")
            let plain = taskRow(app, "记录发布决定")
            let pending = taskRow(app, "检查启动状态")
            let working = taskRow(app, "修小组件横屏崩溃")
            // the task just handed out is a row of its own from the first, before its plan or its Agent is here
            XCTAssertTrue(pending.waitForExistence(timeout: 20), app.debugDescription)
            XCTAssertTrue(working.waitForExistence(timeout: 20), app.debugDescription)
            waitForStillRows(app)

            // This hub sends no tray, as one from before trays: the number is that of the rows this app sorted itself, and
            // a to-do nobody works on is under Waiting & to-dos, not counted.
            XCTAssertFalse(plain.exists, "a plain to-do is among the tasks in progress:\n\(app.debugDescription)")
            let rows = app.trayRows.count + app.trayAgents.count
            XCTAssertEqual(number(running), rows, "\(running.label) and \(rows) rows")
            let fold = app.buttons["action-tray.waiting-and-todos"]
            XCTAssertTrue(fold.waitForExistence(timeout: 5), app.debugDescription)
            fold.tap()
            XCTAssertTrue(plain.waitForExistence(timeout: 5), app.debugDescription)
            XCTAssertEqual(app.trayTasks.matching(NSPredicate(format: "label CONTAINS %@", "记录发布决定")).count, 1, app.debugDescription)
            XCTAssertEqual(number(running), rows, "\(running.label) counts the fold's rows")

            // These assertions are semantically red before the fix: every not-started row says Starting and carries its mark.
            XCTAssertTrue(plain.label.contains("未开始"), plain.label)
            XCTAssertTrue(plain.label.contains("未运行"), "the still/offline mark is missing: \(plain.label)")
            XCTAssertFalse(plain.label.contains("启动中"), plain.label)
            XCTAssertFalse(plain.label.contains("工作中"), plain.label)
            XCTAssertEqual(plain.descendants(matching: .any).matching(identifier: "action-tray.starting-mark").count, 0, plain.label)
            XCTAssertEqual(plain.descendants(matching: .any).matching(identifier: "action-tray.working-mark").count, 0, plain.label)

            // plan_id is enough while its plan has not loaded; no plan_id does not demote a real working Agent.
            XCTAssertTrue(pending.label.contains("启动中"), pending.label)
            XCTAssertFalse(pending.label.contains("未开始"), pending.label)
            XCTAssertEqual(pending.descendants(matching: .any).matching(identifier: "action-tray.starting-mark").count, 1, pending.label)
            XCTAssertTrue(working.label.contains("工作中"), working.label)
            XCTAssertEqual(working.descendants(matching: .any).matching(identifier: "action-tray.working-mark").count, 1, working.label)

            try shot(app, "tray-start-in-flight-\(largest ? "largest" : "default")")
            app.terminate()
        }
    }

    @MainActor func testStandaloneOpensItsAgentAndBackReturnsToAssistant() throws {
        let app = launch()
        let one = link(app, "todo_task_widget")
        // one card: the title, how the Agent came to it, when it last moved and its state, in one element
        XCTAssertTrue(one.label.contains("给天气 App 加主屏幕小组件"), one.label)
        XCTAssertFalse(one.label.contains("派出"), "the old \"Dispatched\" line is back: \(one.label)")
        try shot(app, "one")
        one.tap()
        assertPush(app, title: "给天气 App 加主屏幕小组件", session: "macbook/a1f3c2d4-0000-4000-8000-000000000001")
        sleep(2)
        try shot(app, "one-opened")
        back(app)
        XCTAssertTrue(app.buttons["dispatch.task.todo_task_widget"].exists)
        try shot(app, "one-back")
    }

    /// The Tab Bar layout, as an iPhone has it: the system tab bar goes with the push and comes back on Back. Hidden while
    /// the page was on its way into the window, it quit the app at the first tap (iOS 26 and later). The tests above run
    /// in the Separate layout, which has no system tab bar, and never saw it.
    @MainActor func testTheCardOpensItsAgentOverTheSystemTabBar() throws {
        let app = launch(layout: "tabs")
        XCTAssertTrue(app.waitSystemTabBar(true), "no system tab bar:\n\(app.debugDescription)")
        for round in 1...5 {
            link(app, "todo_task_widget").tap()
            assertPush(app, title: "给天气 App 加主屏幕小组件", session: "macbook/a1f3c2d4-0000-4000-8000-000000000001")
            XCTAssertTrue(app.waitSystemTabBar(false), "round \(round): the tab bar stands over the Agent's chat")
            back(app)
            XCTAssertTrue(app.waitSystemTabBar(true), "round \(round): the tab bar did not come back")
        }

        // By the edge swipe: let go near the edge the chat stays, still without the bar; the whole way it goes back.
        link(app, "todo_task_widget").tap()
        XCTAssertTrue(app.waitSystemTabBar(false), "the tab bar stands over the Agent's chat")
        let edge = app.coordinate(withNormalizedOffset: CGVector(dx: 0.01, dy: 0.5))
        edge.press(forDuration: 0.05, thenDragTo: app.coordinate(withNormalizedOffset: CGVector(dx: 0.25, dy: 0.5)), withVelocity: .slow, thenHoldForDuration: 0.5)
        sleep(1)
        assertPush(app, title: "给天气 App 加主屏幕小组件", session: "macbook/a1f3c2d4-0000-4000-8000-000000000001")
        XCTAssertFalse(app.systemTabBarShown, "the tab bar stayed after a Back swipe let go")
        edge.press(forDuration: 0.05, thenDragTo: app.coordinate(withNormalizedOffset: CGVector(dx: 0.9, dy: 0.5)))
        XCTAssertTrue(app.waitSystemTabBar(true), "the tab bar did not come back with the swipe")
        XCTAssertTrue(app.buttons["action-bar.running"].isHittable, "the swipe did not go back to the Assistant")
    }

    @MainActor func testPlanLinksAreIndependentAndStartingTaskOpensDetail() throws {
        let app = launch()
        let starting = link(app, "todo_dispatch_starting")
        starting.tap()
        XCTAssertTrue(app.staticTexts["正在启动 Agent"].firstMatch.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.staticTexts["检查启动状态"].exists, "another task's detail opened")
        XCTAssertFalse(app.otherElements["action-tray.running"].exists)
        try shot(app, "starting")
        app.buttons["关闭"].firstMatch.tap()
        XCTAssertTrue(app.buttons["关闭"].firstMatch.waitForNonExistence(timeout: 5))

        let first = link(app, "todo_task_tests")
        XCTAssertTrue(first.label.contains("补齐网络层的单元测试"), first.label)
        XCTAssertEqual(app.buttons.matching(identifier: "dispatch.task.todo_task_tests").count, 1, "duplicate per-task feed link")
        XCTAssertEqual(app.buttons.matching(identifier: "dispatch.task.todo_task_release").count, 1)
        let unstarted = app.descendants(matching: .any)["dispatch.unstarted"].firstMatch
        XCTAssertTrue(unstarted.exists)
        // A start that failed says so in plain words, the raw error ("Unavailable") staying in the task's details (#8348);
        // with no details to open, the words are 「没开起来」 (#12057).
        XCTAssertTrue(unstarted.label.contains("未启动的计划任务") && unstarted.label.contains("没开起来"), unstarted.label)
        XCTAssertFalse(unstarted.label.contains("Unavailable"), "the raw error is on the card: \(unstarted.label)")
        XCTAssertFalse(app.buttons["dispatch.unstarted"].exists, "failed plan slot has an invented target")
        try shot(app, "many")
        first.tap()
        assertPush(app, title: "补齐网络层的单元测试", session: "macbook/a1f3c2d4-0000-4000-8000-000000000002")
        try shot(app, "many-first-opened")
        back(app)
        link(app, "todo_task_release").tap()
        assertPush(app, title: "整理发布说明", session: "macbook/a1f3c2d4-0000-4000-8000-000000000008")
        try shot(app, "many-second-opened")
        back(app)
    }
}
