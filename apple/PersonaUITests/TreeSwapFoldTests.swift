import XCTest

/// A fold or an unfold while the app is active (iPhone Duo) builds the whole tree again, the pages' own width class
/// with it: what they held must come back (#2836). `-swapTreeAt` with `-swapTreeWhole YES` flips the whole app's width
/// class a moment while it is active. Regular width only (an iPad, or the iPhone Duo simulator open).
final class TreeSwapFoldTests: XCTestCase {
    private struct Swaps: Decodable { var count: Int; var rebuilt: Int }
    private struct Chat: Decodable { var key: String; var appeared: Int }

    override func setUpWithError() throws {
        continueAfterFailure = false
        XCUIDevice.shared.orientation = ProcessInfo.processInfo.environment["PERSONA_ORIENTATION"] == "landscape" ? .landscapeLeft : .portrait
    }

    /// The weather fixture's chat open on Agents (demo data): after the fold and the unfold, Agents shows it again.
    @MainActor func testAnOpenAgentChatComesBackAfterAFold() throws {
        let app = XCUIApplication()
        let fixture = "macbook/a1f3c2d4-0000-4000-8000-000000000001"
        app.launchArguments = ["-demo.on", "YES", "-app.tab", "chats", "-tab", "dev", "-probes", "YES", "-holdChromeOpen", "YES",
                               "-openAgentsFresh", "YES", "-openSession", fixture, "-swapTreeAt", "30", "-swapTreeWhole", "YES"]
        app.launchPinned()
        guard app.windows.firstMatch.frame.width > 600 else { throw XCTSkip("the tree swaps in regular width only (iPad, iPhone Duo open)") }
        let end = Date.now.addingTimeInterval(25)
        var shown: Chat?
        repeat { shown = app.probe("chat", as: Chat.self, page: "agents"); if shown == nil { sleep(1) } } while shown == nil && Date.now < end
        XCTAssertTrue(shown?.key.hasSuffix(fixture) == true, "the fixture's chat did not open: \(String(describing: shown))")
        XCTAssertEqual(app.probe("tree", as: Swaps.self)?.count, 0, "the width flipped before the chat was open")
        let flipEnd = Date.now.addingTimeInterval(60)
        while app.probe("tree", as: Swaps.self)?.count != 1, Date.now < flipEnd { sleep(1) }
        XCTAssertEqual(app.probe("tree", as: Swaps.self)?.rebuilt, 2, "the tree did not swap to the shell and back")
        // The new tree's chat, read once the trees built before are gone (they live on a moment, and the old Agents page
        // was where the chat opened, unseen).
        sleep(6)
        let again = app.probe("chat", as: Chat.self, page: "agents")
        XCTAssertTrue(again?.key.hasSuffix(fixture) == true, "Agents did not show the chat again after the fold: \(String(describing: again))")
    }
}
