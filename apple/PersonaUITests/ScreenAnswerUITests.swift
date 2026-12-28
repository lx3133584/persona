import XCTest

/// Loopback mocks only: apple/verify/screen_answer_mock.py --list for the list, MOCK_AGENTS=1 MOCK_TASKS=1 MOCK_DOCK=1 for the pager.
/// Set TEST_RUNNER_PERSONA_SCREEN_LIST_HUB and TEST_RUNNER_PERSONA_SCREEN_DOCK_HUB for the two mocks.
final class ScreenAnswerUITests: XCTestCase {
    override func setUpWithError() throws { continueAfterFailure = false }

    @MainActor func testListOpensAnAnswerableCardAndSubmitsOnce() throws {
        let hub = try UITestHub.url("PERSONA_SCREEN_LIST_HUB", flags: "apple/verify/screen_answer_mock.py --list")
        let id = "scr_fixture_hooks_list"
        try call(hub, "screen-answer-reset")
        try call(hub, "resolve-mode?mode=slow")
        let app = launch(hub, look: "light", arguments: ["-app.tab", "chats", "-tab", "dev", "-dev.openChat", "", "-openAgentsFresh", "YES"])
        defer { app.terminate() }
        let needsYou = app.buttons["agents.filter.needsYou"].firstMatch
        XCTAssertTrue(needsYou.waitForExistence(timeout: 15), "需要你筛选未载入")
        needsYou.tap()
        let header = app.descendants(matching: .any).matching(NSPredicate(format: "label CONTAINS %@", "Hooks need review")).firstMatch
        XCTAssertTrue(header.waitForExistence(timeout: 15), "列表没有终端卡：\n\(app.debugDescription)")
        header.tap()
        let detail = app.descendants(matching: .any)["chat.card." + id].firstMatch
        let answer = detail.buttons.matching(NSPredicate(format: "label CONTAINS %@", "Continue without trusting")).firstMatch
        try answerOnce(answer, option: "3", id: id, app: app, hub: hub, shot: "detail-light")
    }

    @MainActor func testPagerCanAnswerHereAndShowsTheHubReceipt() throws {
        let hub = try UITestHub.url("PERSONA_SCREEN_DOCK_HUB", flags: "MOCK_AGENTS=1 MOCK_TASKS=1 MOCK_DOCK=1")
        let id = "scr_studio_blog_6a1d0e9c"
        try call(hub, "reset")
        try call(hub, "resolve-mode?mode=slow")
        let app = launch(hub, look: "dark", arguments: ["-app.tab", "assistant", "-tab", "assistant", "-openAssistant",
                                                        "server/b2e4d6f8-0000-4000-8000-000000000001", "-app.navigation", "sidebar"])
        defer { app.terminate() }
        let dock = app.otherElements["question-dock"].firstMatch
        XCTAssertTrue(dock.waitForExistence(timeout: 20), "没有待决定分页器")
        let answer = dock.buttons.matching(NSPredicate(format: "label CONTAINS %@", "保留旧链接")).firstMatch
        let next = app.buttons["question-dock.next"]
        let previous = app.buttons["question-dock.previous"]
        for _ in 0..<8 where !answer.exists && previous.exists && previous.isEnabled { previous.tap() }
        for _ in 0..<8 where !answer.exists && next.exists && next.isEnabled { next.tap() }
        try answerOnce(answer, option: "1", id: id, app: app, hub: hub, shot: "pager-dark")
    }

    @MainActor func testSameConversationExplainsBlockedAnswerAndOpensTheTerminal() throws {
        let hub = try UITestHub.url("PERSONA_SCREEN_BLOCKED_HUB", flags: "apple/verify/screen_answer_mock.py")
        try call(hub, "screen-answer-reset")
        for look in ["light", "dark"] {
            let app = launch(hub, look: look, arguments: ["-app.tab", "assistant", "-tab", "assistant", "-openAssistant",
                                                            "server/b2e4d6f8-0000-4000-8000-000000000001", "-app.navigation", "sidebar"])
            defer { app.terminate() }
            if !app.otherElements["question-dock"].firstMatch.waitForExistence(timeout: 5) {
                let entry = app.buttons["action-bar.to-decide"].firstMatch
                XCTAssertTrue(entry.waitForExistence(timeout: 15), "同会话终端卡没有进入待决定")
                entry.tap()
            }
            let blocked = app.staticTexts["screen-answer-blocked"].firstMatch
            XCTAssertTrue(blocked.waitForExistence(timeout: 8), "没有说明为何只能在终端审查 Hooks")
            XCTAssertFalse(app.buttons["interaction-source"].exists, "此卡没有来源消息")
            let terminal = app.buttons["screen-card-open-terminal"].firstMatch
            XCTAssertTrue(terminal.waitForExistence(timeout: 8), "没有打开终端的入口：\n\(app.debugDescription)")
            dismissIconAlert(app)
            XCTAssertTrue(terminal.isEnabled && terminal.isHittable, "打开终端的独立入口不可用：\n\(app.debugDescription)")
            screenshot(app, "blocked-" + look)
            terminal.tap()
            XCTAssertTrue(app.buttons["terminal-close"].firstMatch.waitForExistence(timeout: 8), "没有打开实际终端页面")
            screenshot(app, "terminal-" + look)
            let log = try JSONSerialization.jsonObject(with: call(hub, "resolved")) as? [String: Any]
            XCTAssertEqual((log?["resolved"] as? [[String: Any]])?.count, 0, "打开终端不提交或自动放行")
        }
    }

    @MainActor private func launch(_ hub: String, look: String, arguments: [String]) -> XCUIApplication {
        let app = XCUIApplication()
        let pair = "persona://pair?url=" + hub.addingPercentEncoding(withAllowedCharacters: .alphanumerics)! + "&token=mock"
        app.launchArguments = ["-pairURL", pair, "-ui.scheme", look, "-openChatsFresh", "YES", "-ui.questionCardHeight", "",
                               "-persona.language", "zh-Hans", "-AppleLanguages", "(zh-Hans)"] + arguments
        app.launchPinned()
        dismissIconAlert(app)
        return app
    }

    @MainActor private func dismissIconAlert(_ app: XCUIApplication) {
        let title = NSPredicate(format: "label CONTAINS %@ OR label CONTAINS %@", "的图标", "the icon")
        let confirm = NSPredicate(format: "label IN %@", ["OK", "好", "确定"])
        // After a theme change, iOS may present this system alert in the app's window, not SpringBoard's.
        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        for owner in [app, springboard] {
            for alert in owner.alerts.allElementsBoundByIndex where alert.staticTexts.matching(title).firstMatch.exists {
                let button = alert.buttons.matching(confirm).firstMatch
                if button.exists { button.tap(); return }
            }
        }
    }

    @MainActor private func answerOnce(_ answer: XCUIElement, option: String, id: String, app: XCUIApplication, hub: String, shot: String) throws {
        XCTAssertTrue(answer.waitForExistence(timeout: 10), "终端选项不可见")
        XCTAssertTrue(answer.isEnabled, "终端选项不可答")
        screenshot(app, shot)
        answer.tap()
        let sending = app.staticTexts["screen-answer-sending"].firstMatch
        XCTAssertTrue(sending.waitForExistence(timeout: 3), "发送中没有可见状态")
        XCTAssertFalse(answer.isEnabled, "发送中仍可重复点选")
        screenshot(app, shot + "-sending")
        let receipt = app.descendants(matching: .any)["toast"].firstMatch
        XCTAssertTrue(receipt.waitForExistence(timeout: 10), "缺少 Hub 回执")
        XCTAssertFalse(answer.exists, "成功回执后选项没有撤下")
        let log = try JSONSerialization.jsonObject(with: call(hub, "resolved")) as? [String: Any]
        let rows = (log?["resolved"] as? [[String: Any]] ?? []).filter { $0["id"] as? String == id }
        XCTAssertEqual(rows.count, 1, "只提交一次")
        XCTAssertEqual((rows.first?["resolution"] as? [String: Any])?["option"] as? String, option)
    }

    @MainActor private func screenshot(_ app: XCUIApplication, _ name: String) {
        let shot = app.screenshot()
        let attachment = XCTAttachment(screenshot: shot)
        attachment.name = name
        attachment.lifetime = .keepAlways
        add(attachment)
        if let dir = ProcessInfo.processInfo.environment["PERSONA_SHOTS"] {
            try? shot.pngRepresentation.write(to: URL(fileURLWithPath: dir).appending(path: name + ".png"))
        }
    }

    @discardableResult private func call(_ hub: String, _ path: String) throws -> Data {
        let url = try XCTUnwrap(URL(string: hub + "/mock/" + path))
        XCTAssertEqual(url.host, "127.0.0.1", "测试只能访问回环假 Hub")
        return try Data(contentsOf: url)
    }
}
