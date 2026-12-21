import XCTest

/// Regression suite for the iOS sidebar drawer New Chat freeze and close-window tap-through:
/// 1. Separate layout on clean `ShellHome` (where top-bar `assistant-new` is disabled): tapping drawer footer
///    `sidebar-new` closes the drawer promptly without freezing, leaving `shell-composer-field` and reopening the
///    drawer to tap `sidebar-inbox` responsive within 3 s.
/// 2. Tapping `sidebar-new` while `assistant-sidebar-search` is focused dismisses the keyboard, resets search,
///    and leaves the composer responsive.
/// 3. Tapping `sidebar-new` from Main Chat, a side conversation, and a pushed non-root place (Inbox) returns to
///    `ShellHome` cleanly.
/// 4. Rapid taps over the underlying trailing-edge `shell-composer-mic` during the 0.32 s drawer close animation
///    are absorbed by the close overlay and never trigger dictation.
///
/// Against scripts/mock/mock_hub.py (TEST_RUNNER_PERSONA_MOCK_HUB=http://127.0.0.1:<port>).
final class DrawerNewChatFreezeTests: XCTestCase {
    private var hub = ""
    private let mainChat = "server/b2e4d6f8-0000-4000-8000-000000000001"
    private let sideChat = "server/b2e4d6f8-0000-4000-8000-000000000003"

    override func setUpWithError() throws {
        continueAfterFailure = false
        guard UIDevice.current.userInterfaceIdiom == .phone else { throw XCTSkip("iPhone only") }
        guard let h = ProcessInfo.processInfo.environment["PERSONA_MOCK_HUB"] else {
            throw XCTSkip("needs scripts/mock/mock_hub.py (PERSONA_MOCK_HUB)")
        }
        hub = h
    }

    @MainActor private func launch(_ extra: [String]) -> XCUIApplication {
        let app = XCUIApplication()
        let pair = "persona://pair?url=" + hub.addingPercentEncoding(withAllowedCharacters: .alphanumerics)! + "&token=mock"
        app.launchArguments = [
            "-pairURL", pair,
            "-app.tab", "assistant",
            "-app.navigation", "separate",
            "-dev.openChat", "",
            "-openChatsFresh", "YES",
            "-probes", "YES",
        ] + extra
        app.launchPinned()
        dismissAlerts()
        return app
    }

    @MainActor private func welcome(_ app: XCUIApplication) -> XCUIElement {
        app.descendants(matching: .any)["assistant-welcome"].firstMatch
    }

    @MainActor private func sidebar(_ app: XCUIApplication) -> XCUIElement {
        app.descendants(matching: .any)["assistant-sidebar"].firstMatch
    }

    @MainActor private func composer(_ app: XCUIApplication) -> XCUIElement {
        app.descendants(matching: .any)["shell-composer-field"].firstMatch
    }

    @MainActor private func openDrawer(_ app: XCUIApplication, timeout: TimeInterval = 15) {
        let button = app.buttons["assistant-sidebar-button"].firstMatch
        XCTAssertTrue(button.waitForExistence(timeout: timeout), "missing assistant-sidebar-button:\n\(app.debugDescription)")
        XCTAssertTrue(waitUntil(timeout) { button.isHittable }, "assistant-sidebar-button not hittable")
        button.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
        XCTAssertTrue(app.drawerNewChatButton.waitForExistence(timeout: 5), "drawer did not open:\n\(app.debugDescription)")
    }

    @MainActor private func waitDrawerClosed(_ app: XCUIApplication, timeout: TimeInterval = 3, _ message: String) {
        XCTAssertTrue(waitUntil(timeout) { !self.sidebar(app).exists }, "\(message)\n\(app.debugDescription)")
    }

    /// 1:1 reproduction of the reported screenshot state: Separate layout on clean `ShellHome` where `assistant-new`
    /// is disabled, open drawer, tap blue `sidebar-new`, and verify zero freeze.
    @MainActor func testDrawerNewChatFromCleanShellHomeStaysResponsive() throws {
        let app = launch(["-newAssistant", "YES"])
        defer { app.terminate() }

        XCTAssertTrue(welcome(app).waitForExistence(timeout: 20), "did not launch on ShellHome welcome")
        let topNew = app.buttons["assistant-new"].firstMatch
        XCTAssertTrue(topNew.waitForExistence(timeout: 5), "missing top-bar assistant-new")
        XCTAssertFalse(topNew.isEnabled, "top-bar assistant-new should be disabled on clean ShellHome")

        openDrawer(app)
        let drawerNew = app.drawerNewChatButton
        XCTAssertTrue(drawerNew.isHittable, "drawer sidebar-new should be hittable")
        drawerNew.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()

        // Drawer must close cleanly within 3 s without hanging the main thread.
        waitDrawerClosed(app, timeout: 3, "drawer did not close after tapping sidebar-new on ShellHome")
        XCTAssertTrue(welcome(app).exists, "should remain on ShellHome welcome")

        // Underlying composer must remain immediately interactive within 3 s.
        let field = composer(app)
        XCTAssertTrue(field.waitForExistence(timeout: 3) && field.isHittable, "shell-composer-field unresponsive after sidebar-new")
        field.tap()
        XCTAssertTrue(app.keyboards.firstMatch.waitForExistence(timeout: 3), "keyboard did not appear for shell-composer-field")
        field.typeText("ok")

        // Reopen drawer and navigate to Inbox within 3 s.
        openDrawer(app, timeout: 5)
        let inbox = app.descendants(matching: .any)["sidebar-inbox"].firstMatch
        XCTAssertTrue(inbox.waitForExistence(timeout: 3), "missing sidebar-inbox in reopened drawer")
        inbox.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
        waitDrawerClosed(app, timeout: 3, "drawer did not close after tapping sidebar-inbox")
        XCTAssertTrue(waitUntil(3) { !self.welcome(app).exists }, "did not navigate to Inbox within 3 s")
    }

    /// Search field focused in the drawer footer: tapping `sidebar-new` must dismiss the keyboard, reset search,
    /// close the drawer, and keep the page responsive.
    @MainActor func testDrawerNewChatWhileSearchFieldIsFocused() throws {
        let app = launch(["-newAssistant", "YES"])
        defer { app.terminate() }

        XCTAssertTrue(welcome(app).waitForExistence(timeout: 20), "no ShellHome welcome")
        openDrawer(app)

        let search = app.textFields["assistant-sidebar-search"].firstMatch
        XCTAssertTrue(search.waitForExistence(timeout: 5), "missing assistant-sidebar-search")
        search.tap()
        XCTAssertTrue(app.keyboards.firstMatch.waitForExistence(timeout: 5), "search keyboard did not appear")
        search.typeText("FocusProbe")

        let drawerNew = app.drawerNewChatButton
        XCTAssertTrue(drawerNew.isHittable, "drawer sidebar-new not hittable above search keyboard")
        drawerNew.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()

        waitDrawerClosed(app, timeout: 3, "drawer stayed stuck when tapping sidebar-new with search focused")
        XCTAssertTrue(app.keyboards.firstMatch.waitForNonExistence(timeout: 3), "search keyboard did not dismiss")

        // Verify composer works and reopening drawer shows cleared search.
        let field = composer(app)
        XCTAssertTrue(field.waitForExistence(timeout: 3) && field.isHittable)
        field.tap()
        XCTAssertTrue(app.keyboards.firstMatch.waitForExistence(timeout: 3))

        openDrawer(app, timeout: 5)
        XCTAssertTrue(search.waitForExistence(timeout: 3))
        XCTAssertNotEqual(search.value as? String, "FocusProbe", "search query must reset on drawer close")
    }

    /// Non-home entry points (Main Chat, Side Chat, and pushed Inbox): tapping drawer `sidebar-new` always returns
    /// cleanly to `ShellHome` without skipping non-root pages or stalling.
    @MainActor func testDrawerNewChatFromMainSideChatAndInbox() throws {
        let app = launch(["-openAssistant", mainChat])
        defer { app.terminate() }

        let topNew = app.buttons["assistant-new"].firstMatch
        XCTAssertTrue(topNew.waitForExistence(timeout: 20), "did not load Main Chat")
        XCTAssertTrue(waitUntil(15) { topNew.isEnabled && !self.welcome(app).exists }, "not in Main Chat")

        // 1) From Main Chat -> drawer sidebar-new -> ShellHome.
        openDrawer(app)
        app.drawerNewChatButton.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
        waitDrawerClosed(app, timeout: 3, "drawer did not close from Main Chat")
        XCTAssertTrue(welcome(app).waitForExistence(timeout: 3), "did not reach ShellHome from Main Chat")

        // 2) Open a side conversation from drawer -> reopen drawer -> sidebar-new -> ShellHome.
        openDrawer(app)
        let sideRow = app.buttons.matching(identifier: "sidebar-conversation").firstMatch
        XCTAssertTrue(sideRow.waitForExistence(timeout: 5), "missing side conversation row")
        sideRow.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
        waitDrawerClosed(app, timeout: 3, "drawer did not close after picking side conversation")
        XCTAssertTrue(waitUntil(5) { !self.welcome(app).exists }, "did not open side conversation")

        openDrawer(app)
        app.drawerNewChatButton.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
        waitDrawerClosed(app, timeout: 3, "drawer did not close from side conversation")
        XCTAssertTrue(welcome(app).waitForExistence(timeout: 3), "did not return to ShellHome from side conversation")

        // 3) Navigate to pushed non-root place (Inbox) -> open drawer via `shell-place-sidebar` -> `sidebar-new` -> ShellHome.
        openDrawer(app)
        let inbox = app.descendants(matching: .any)["sidebar-inbox"].firstMatch
        XCTAssertTrue(inbox.waitForExistence(timeout: 5), "missing sidebar-inbox")
        inbox.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
        waitDrawerClosed(app, timeout: 3, "drawer did not close after opening Inbox")
        XCTAssertTrue(waitUntil(5) { !self.welcome(app).exists }, "Inbox did not push over ShellHome")

        let placeSidebar = app.buttons["shell-place-sidebar"].firstMatch
        XCTAssertTrue(placeSidebar.waitForExistence(timeout: 5), "missing shell-place-sidebar on pushed Inbox:\n\(app.debugDescription)")
        XCTAssertTrue(waitUntil(5) { placeSidebar.isHittable }, "shell-place-sidebar not hittable on pushed Inbox")
        placeSidebar.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
        XCTAssertTrue(app.drawerNewChatButton.waitForExistence(timeout: 5), "drawer did not open from pushed Inbox")
        app.drawerNewChatButton.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
        waitDrawerClosed(app, timeout: 3, "drawer did not close from pushed Inbox")
        XCTAssertTrue(welcome(app).waitForExistence(timeout: 5), "sidebar-new must pop pushed Inbox back to ShellHome")
    }

    /// Rapid double-tap on the trailing-edge `shell-composer-mic` coordinates while the drawer is open:
    /// - Tap 1 hits `assistant-drawer-close` and starts the 0.32 s close animation.
    /// - Tap 2 lands ~100 ms later (inside the 0.32 s close settle, without an XCUITest idle wait in between)
    ///   and MUST be absorbed by the extended close overlay (`blocksUnderlyingTaps`), never starting dictation.
    /// - Paired pass-through check: once the drawer has settled closed, a normal tap on `shell-composer-mic`
    ///   still opens dictation cleanly and leaves the composer interactive.
    @MainActor func testRapidTapsOnTrailingEdgeDuringCloseDoNotTriggerDictation() throws {
        let app = launch(["-newAssistant", "YES", "-showDictationSample", "unexpected dictation"])
        defer { app.terminate() }

        XCTAssertTrue(welcome(app).waitForExistence(timeout: 20), "no ShellHome welcome")
        let mic = app.buttons["shell-composer-mic"].firstMatch
        XCTAssertTrue(mic.waitForExistence(timeout: 10), "missing shell-composer-mic")
        let micFrame = mic.frame
        XCTAssertFalse(micFrame.isEmpty, "shell-composer-mic frame is empty")
        let micPoint = app.windows.firstMatch.coordinate(withNormalizedOffset: .zero)
            .withOffset(CGVector(dx: micFrame.midX, dy: micFrame.midY))

        openDrawer(app)
        // Suppression side: single synthesized double-tap fires tap 2 ~100 ms after tap 1 starts closing the drawer.
        micPoint.doubleTap()

        waitDrawerClosed(app, timeout: 3, "drawer did not finish closing after trailing-edge double-tap")
        RunLoop.current.run(until: Date().addingTimeInterval(0.35))

        XCTAssertFalse(app.buttons["dictation-bar-cancel"].firstMatch.exists,
                       "second tap inside 0.32 s drawer close window leaked into dictation bar")
        XCTAssertFalse(app.buttons["dictation-bar-stop"].firstMatch.exists,
                       "second tap inside 0.32 s drawer close window started dictation")

        // Pass-through side: once settled closed, tapping `shell-composer-mic` works normally.
        XCTAssertTrue(mic.waitForExistence(timeout: 3) && mic.isHittable, "mic should be hittable after drawer settles")
        micPoint.tap()
        let cancelDictation = app.buttons["dictation-bar-cancel"].firstMatch
        XCTAssertTrue(cancelDictation.waitForExistence(timeout: 5), "settled mic tap should start sample dictation")
        cancelDictation.tap()
        XCTAssertTrue(cancelDictation.waitForNonExistence(timeout: 5), "dictation bar should dismiss cleanly")

        // Composer remains fully interactive afterwards.
        let field = composer(app)
        XCTAssertTrue(field.waitForExistence(timeout: 3) && field.isHittable)
        field.tap()
        XCTAssertTrue(app.keyboards.firstMatch.waitForExistence(timeout: 3))
    }

    @MainActor private func dismissAlerts() {
        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        for _ in 0..<2 {
            let ok = springboard.alerts.buttons.matching(NSPredicate(format: "label IN %@", ["Allow", "允许", "OK", "好"])).firstMatch
            if ok.waitForExistence(timeout: 2) { ok.tap() }
        }
    }

    @MainActor private func waitUntil(_ timeout: TimeInterval, _ ok: () -> Bool) -> Bool {
        let end = Date().addingTimeInterval(timeout)
        while Date() < end {
            if ok() { return true }
            RunLoop.current.run(until: Date().addingTimeInterval(0.1))
        }
        return ok()
    }
}
