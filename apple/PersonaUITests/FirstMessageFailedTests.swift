import XCTest

/// A new conversation's first message whose start failed (#1368) stays on the page as the chat's failed bubble, with the
/// reason, Resend and Delete, and the composer stays empty; Domain spaces draw their own over their composer
/// (#19500). Against scripts/mock/mock_hub.py (TEST_RUNNER_PERSONA_MOCK_HUB; the domain space needs MOCK_SPACES=1), whose
/// `GET /mock/start-fail` cuts the next start off; screenshots in PERSONA_SHOTS, PERSONA_SHOTS_SUFFIX appended.
final class FirstMessageFailedTests: XCTestCase {
    private var app: XCUIApplication!
    private let words = "帮我规划一下周末的行程" // i18n-ignore

    override func setUpWithError() throws {
        continueAfterFailure = false
    }

    override func tearDown() {
        if let app, (testRun?.totalFailureCount ?? 0) > 0 {
            let a = XCTAttachment(screenshot: app.screenshot())
            a.lifetime = .keepAlways
            add(a)
        }
        super.tearDown()
    }

    private var hub: String? { ProcessInfo.processInfo.environment["PERSONA_MOCK_HUB"] }

    private func shot(_ name: String) {
        let env = ProcessInfo.processInfo.environment
        guard let dir = env["PERSONA_SHOTS"] else { return }
        try? XCUIScreen.main.screenshot().pngRepresentation
            .write(to: URL(fileURLWithPath: dir).appendingPathComponent("\(name)\(env["PERSONA_SHOTS_SUFFIX"] ?? "").png"))
    }

    /// Sets the mock's next starts (`GET /mock/start-fail`).
    private func mock(_ query: String) throws {
        let url = try XCTUnwrap(URL(string: try XCTUnwrap(hub) + "/mock/start-fail?" + query))
        let done = expectation(description: "mock")
        URLSession.shared.dataTask(with: url) { _, _, _ in done.fulfill() }.resume()
        wait(for: [done], timeout: 10)
    }

    /// The shell's new conversation, its first message sent while the mock cuts the start off.
    @MainActor private func sendAndFail() throws {
        guard let hub else { throw XCTSkip("needs scripts/mock/mock_hub.py (PERSONA_MOCK_HUB)") }
        try mock("n=1&delay=0")
        app = XCUIApplication()
        let pair = "persona://pair?url=" + hub.addingPercentEncoding(withAllowedCharacters: .alphanumerics)! + "&token=mock"
        app.launchArguments = ["-pairURL", pair, "-app.tab", "assistant", "-tab", "assistant",
                               "-dev.openChat", "", "-newAssistant", "YES", "-showHomeState", "empty"]
        app.launchPinned()
        let field = app.textFields["shell-composer-field"].firstMatch
        XCTAssertTrue(field.waitForExistence(timeout: 30), app.debugDescription)
        field.tap()
        field.typeText(words)
        app.buttons["shell-composer-send"].tap()
        XCTAssertTrue(failedMark.waitForExistence(timeout: 15), app.debugDescription)
        XCTAssertTrue(app.staticTexts[words].exists, "the words stay on the page")
        XCTAssertFalse((field.value as? String ?? "").contains(words), "the composer stays empty")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "可能已经发出去了")).firstMatch.exists, // i18n-ignore
                      "the reason over the composer")
    }

    private var failedMark: XCUIElement { app.buttons["发送失败，重发或删除"].firstMatch } // i18n-ignore

    @MainActor func testResendStartsTheConversationOnce() throws {
        try sendAndFail()
        shot("failed")
        failedMark.tap()
        let resend = app.buttons["重发"].firstMatch // i18n-ignore
        XCTAssertTrue(resend.waitForExistence(timeout: 5))
        shot("menu")
        try mock("n=0&delay=4") // long enough to see it spin up again
        resend.tap()
        // The first message's typing line (`FirstMessagePending`): Sending…, since #5315.
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label ENDSWITH %@", "正在发送…")).firstMatch.waitForExistence(timeout: 3), // i18n-ignore
                      "spinning up again")
        XCTAssertFalse(failedMark.exists)
        shot("resending")
        XCTAssertTrue(failedMark.waitForNonExistence(timeout: 15))
        // The conversation opened: the welcome and the spinning-up line are gone, the words are there once.
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label ENDSWITH %@", "正在发送…")).firstMatch.waitForNonExistence(timeout: 15)) // i18n-ignore
        sleep(2)
        XCTAssertEqual(app.staticTexts.matching(NSPredicate(format: "label == %@", words)).count, 1, "shown once")
        shot("resent")
        try mock("n=0&delay=0")
    }

    /// The app launched on Persona's page (`page` empty) or on a space's page (a domain
    /// space's `-openAssistantPage space:<slug>`); the scheme for its screenshots from PERSONA_SHOTS_APPEARANCE.
    @MainActor private func launchPage(_ hub: String, _ page: [String]) -> XCUIApplication {
        let app = XCUIApplication()
        let pair = "persona://pair?url=" + hub.addingPercentEncoding(withAllowedCharacters: .alphanumerics)! + "&token=mock"
        app.launchArguments = ["-pairURL", pair, "-tab", "assistant", "-app.tab", "assistant", "-demo.on", "NO", "-dev.openChat", "",
                               "-newAssistant", "YES"]
            + page + ["-ui.scheme", ProcessInfo.processInfo.environment["PERSONA_SHOTS_APPEARANCE"] ?? "light"]
        app.launchPinned()
        return app
    }

    /// A domain space's home does the same with its own (#19500). Needs the mock's spaces (MOCK_SPACES=1); the first one
    /// listed, whose rows stay clear of the sidebar's foot (New Chat and Settings float over the list's last rows).
    @MainActor func testDomainSpaceShowsItsOwnFailedFirstMessage() throws {
        try pageShowsItsOwnFailedFirstMessage(row: "sidebar-space-home-qa-finance", section: "sidebar-space-qa-finance",
                                              launch: ["-openAssistantPage", "space:qa-finance"], ready: "space-privacy", shots: "space",
                                              skipWithout: "needs the mock hub's domain spaces (MOCK_SPACES=1)")
    }

    /// The first message is sent from the page opened from the sidebar (`row`), as a person does; the second launch opens
    /// the page itself (`launch`), and nothing goes back to Persona's page after it. Looked up inside the page's
    /// `failed-first-message`: Persona's page under it draws the same message. `refusal`: the start is refused with that
    /// code (a coded failure), else cut off on its way (the mock's `assistant_in_doubt`).
    @MainActor private func pageShowsItsOwnFailedFirstMessage(row: String, section: String? = nil, launch: [String], ready: String,
                                                               shots: String, skipWithout: String? = nil,
                                                               refusal: String? = nil) throws {
        guard let hub else { throw XCTSkip("needs scripts/mock/mock_hub.py (PERSONA_MOCK_HUB)") }
        try mock("n=0&delay=0")
        app = launchPage(hub, [])
        try openFromSidebar(row, section: section, skipWithout: skipWithout)
        XCTAssertTrue(app.descendants(matching: .any)[ready].firstMatch.waitForExistence(timeout: 30), app.debugDescription)
        XCTAssertTrue(composerField.waitForExistence(timeout: 40), "no composer on the page:\n\(app.debugDescription)")
        if pageFailed.waitForExistence(timeout: 3) { // what an earlier run left
            pageFailedMark.tap()
            XCTAssertTrue(deleteItem.waitForExistence(timeout: 5))
            deleteItem.tap()
            XCTAssertTrue(pageFailed.waitForNonExistence(timeout: 5))
        }
        try mock("n=1&delay=0&code=\(refusal ?? "assistant_in_doubt")")
        type(words, into: composerField)
        app.buttons["shell-composer-send"].tap()
        XCTAssertTrue(failedMark.waitForExistence(timeout: 15), "Persona's page keeps it:\n\(app.debugDescription)")
        // Persona's page says why once: over its composer, or a refusal on its readiness card alone (onboarding 5.2; a
        // space's refusal was said on both, #19633).
        let why = "可能已经发出去了" // i18n-ignore
        XCTAssertTrue(app.descendants(matching: .any).matching(NSPredicate(format: "label CONTAINS %@", why)).firstMatch
            .waitForExistence(timeout: 5), "why:\n\(app.debugDescription)")
        if refusal != nil {
            XCTAssertTrue(app.descendants(matching: .any)["readiness-card"].firstMatch.waitForExistence(timeout: 5),
                          "a refusal's readiness card:\n\(app.debugDescription)")
        }
        XCTAssertEqual(places(saying: why), 1, "said once on Persona's page:\n\(app.debugDescription)")
        shot("\(shots)-persona")
        app.terminate()

        app = launchPage(hub, launch)
        XCTAssertTrue(app.descendants(matching: .any)[ready].firstMatch.waitForExistence(timeout: 30), app.debugDescription)
        XCTAssertTrue(pageFailed.waitForExistence(timeout: 10), "the page draws its own failed first message:\n\(app.debugDescription)")
        XCTAssertTrue(pageFailedMark.exists, "with the failed mark's Resend and Delete")
        XCTAssertTrue(pageFailed.staticTexts[words].exists, "its words")
        XCTAssertTrue(pageFailed.descendants(matching: .any).matching(NSPredicate(format: "label CONTAINS %@", "可能已经发出去了")).firstMatch.exists, // i18n-ignore
                      "the reason")
        type("再问一句", into: composerField) // i18n-ignore
        XCTAssertFalse(app.buttons["shell-composer-send"].waitForExistence(timeout: 2), "Send waits for Resend or Delete")
        shot("\(shots)-failed")

        pageFailedMark.tap()
        XCTAssertTrue(deleteItem.waitForExistence(timeout: 5))
        deleteItem.tap()
        XCTAssertTrue(pageFailed.waitForNonExistence(timeout: 5))
        XCTAssertTrue(app.buttons["shell-composer-send"].waitForExistence(timeout: 5), "the composer sends again, its draft kept")
        shot("\(shots)-deleted")
    }

    /// The places the app draws `text`: the elements whose label holds it with none inside them that does. A combined
    /// element is listed with its parts still under it, its text with the same label (BeautifulUI's line over the
    /// composer, `ShellErrorNote`), so every match would count that line twice.
    @MainActor private func places(saying text: String) -> Int {
        let saying = NSPredicate(format: "label CONTAINS %@", text)
        return app.descendants(matching: .any).matching(saying).allElementsBoundByIndex
            .filter { $0.descendants(matching: .any).matching(saying).count == 0 }.count
    }

    /// Opens a space's page from the sidebar, as a person does. A launch argument would open the page again each time
    /// Persona's page comes back (AssistantView's debug task), over the failed message this test looks for there.
    /// `section`: a domain space's row, which unfolds its rows when it is collapsed.
    @MainActor private func openFromSidebar(_ row: String, section: String?, skipWithout: String?) throws {
        let target = app.buttons[row].firstMatch
        if !(target.exists && target.isHittable) {
            let button = app.buttons["assistant-sidebar-button"].firstMatch
            XCTAssertTrue(button.waitForExistence(timeout: 20), "no sidebar button:\n\(app.debugDescription)")
            button.tap()
        }
        // By one of the list's rows: the foot's buttons carry the sidebar's identifier too (`drawerSettingsButton`).
        let anchor = app.buttons["sidebar-machines"].firstMatch
        let scroll = { if anchor.exists && anchor.isHittable { anchor.swipeUp() } else { self.app.swipeUp() } }
        if let section {
            let header = app.buttons[section].firstMatch
            _ = header.waitForExistence(timeout: 10)
            for _ in 0..<6 where !(header.exists && header.isHittable) { scroll() }
            guard header.exists, header.isHittable else {
                if let skipWithout { throw XCTSkip(skipWithout) }
                return XCTFail("no \(section) in the sidebar:\n\(app.debugDescription)")
            }
            if (header.value as? String)?.contains("已收起") == true { header.tap() } // i18n-ignore
        }
        _ = target.waitForExistence(timeout: 10)
        for _ in 0..<6 where !(target.exists && target.isHittable) { scroll() }
        XCTAssertTrue(target.exists && target.isHittable, "no \(row) in the sidebar:\n\(app.debugDescription)")
        target.tap()
    }

    /// A space page's own failed first message (`FailedFirstMessage`), its failed mark, the mark's Delete and the page's
    /// composer, read from the app launched last.
    private var pageFailed: XCUIElement { app.descendants(matching: .any)["failed-first-message"].firstMatch }
    private var pageFailedMark: XCUIElement { pageFailed.buttons["发送失败，重发或删除"].firstMatch } // i18n-ignore
    private var deleteItem: XCUIElement { app.buttons["删除"].firstMatch } // i18n-ignore
    private var composerField: XCUIElement { app.descendants(matching: .any)["shell-composer-field"].firstMatch }

    /// Types into the composer once it has the keyboard (the page may still be settling).
    @MainActor private func type(_ text: String, into field: XCUIElement) {
        for _ in 0..<3 where !app.keyboards.firstMatch.exists {
            field.tap()
            _ = app.keyboards.firstMatch.waitForExistence(timeout: 4)
        }
        field.typeText(text)
    }

    @MainActor func testDeleteLeavesAnEmptyNewConversation() throws {
        try sendAndFail()
        failedMark.tap()
        let delete = app.buttons["删除"].firstMatch // i18n-ignore
        XCTAssertTrue(delete.waitForExistence(timeout: 5))
        delete.tap()
        XCTAssertTrue(failedMark.waitForNonExistence(timeout: 5))
        XCTAssertFalse(app.staticTexts[words].exists, "gone")
        XCTAssertTrue(app.descendants(matching: .any)["assistant-welcome"].firstMatch.waitForExistence(timeout: 5), "the welcome again")
        shot("deleted")
    }
}
