#if os(iOS)
import Foundation
import Testing
import UIKit
@testable import Persona

/// State machine, generation-serial safety, deferred closing, and tap-shielding coverage for `AssistantDrawer`.
@MainActor @Suite(.serialized) struct AssistantDrawerTests {
    private func drainRunLoop(for duration: TimeInterval = 0.05) {
        RunLoop.main.run(mode: .default, before: Date.now.addingTimeInterval(duration))
    }

    private func waitUntil(timeout: TimeInterval = 1.5, _ condition: () -> Bool) -> Bool {
        let deadline = Date.now.addingTimeInterval(timeout)
        while Date.now < deadline {
            if condition() { return true }
            RunLoop.main.run(mode: .default, before: Date.now.addingTimeInterval(0.015))
        }
        return condition()
    }

    @Test func idempotentOpenAndCloseDoNotRestartSettleOrIncrementSerial() {
        let drawer = AssistantDrawer()
        #expect(drawer.progress == 0)
        #expect(!drawer.isOut)
        #expect(!drawer.isSettling)
        #expect(!drawer.blocksUnderlyingTaps)

        let initialSerial = drawer.settleSerial
        drawer.close()
        #expect(drawer.settleSerial == initialSerial, "closing an already closed drawer must be a no-op")
        #expect(!drawer.isSettling)

        drawer.open()
        let openSerial = drawer.settleSerial
        #expect(openSerial == initialSerial + 1)
        #expect(drawer.progress == 1)
        #expect(drawer.isOut)
        #expect(drawer.isSettling)
        #expect(drawer.blocksUnderlyingTaps)

        // Calling open again while already settling to open must not bump serial or restart.
        drawer.open()
        #expect(drawer.settleSerial == openSerial)

        #expect(waitUntil { !drawer.isSettling })
        drawer.open()
        #expect(drawer.settleSerial == openSerial, "opening an already settled open drawer must be a no-op")

        drawer.close()
        let closeSerial = drawer.settleSerial
        #expect(closeSerial == openSerial + 1)
        #expect(drawer.progress == 0)
        #expect(!drawer.isOut)
        #expect(drawer.isClosing)
        #expect(drawer.blocksUnderlyingTaps, "close overlay must keep shielding underlying taps while settling")

        // Repeated close calls during the close animation are idempotent no-ops.
        drawer.close()
        #expect(drawer.settleSerial == closeSerial)
        #expect(waitUntil { !drawer.isSettling })
        #expect(!drawer.blocksUnderlyingTaps)
    }

    private func waitUntilAsync(timeout: TimeInterval = 1.5, _ condition: () -> Bool) async -> Bool {
        let deadline = Date.now.addingTimeInterval(timeout)
        while Date.now < deadline {
            if condition() { return true }
            try? await Task.sleep(for: .milliseconds(25))
        }
        return condition()
    }

    @Test func closeShieldStaysActiveDuringUIKitSpringAndHidesSidebarOnCompletion() async throws {
        let scenes = UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }
        let scene = try #require(scenes.first { $0.activationState == .foregroundActive } ?? scenes.first)
        let window = UIWindow(windowScene: scene)
        window.frame = CGRect(x: 0, y: 0, width: 390, height: 844)
        let rootVC = UIViewController()
        let sidebar = UIView(frame: CGRect(x: 0, y: 0, width: 300, height: 844))
        rootVC.view.addSubview(sidebar)
        window.rootViewController = rootVC
        window.makeKeyAndVisible()
        window.layoutIfNeeded()
        defer {
            window.isHidden = true
            window.rootViewController = nil
        }

        let drawer = AssistantDrawer()
        drawer.width = 300
        drawer.inPlace = true
        drawer.sidebarView = sidebar
        drawer.progress = 1
        #expect(!sidebar.isHidden)
        #expect(sidebar.alpha == 1)

        var completedCount = 0
        drawer.onSettleCompleted = { completedCount += 1 }

        drawer.close()
        #expect(drawer.progress == 0)
        #expect(!drawer.isOut)
        #expect(drawer.isSettling)
        #expect(drawer.isClosing)
        #expect(drawer.blocksUnderlyingTaps, "trailing-edge shield must remain up through the close spring")
        #expect(!sidebar.isHidden, "sidebar must stay visible until the close spring finishes")

        let settled = await waitUntilAsync(timeout: 2.0) { !drawer.isSettling }
        #expect(settled)
        #expect(completedCount == 1)
        #expect(!drawer.blocksUnderlyingTaps)
        #expect(sidebar.isHidden)
        #expect(sidebar.accessibilityElementsHidden)
        #expect(sidebar.alpha == 0)
    }

    @Test func reopenDuringCloseInvalidatesStaleCompletion() async throws {
        let scenes = UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }
        let scene = try #require(scenes.first { $0.activationState == .foregroundActive } ?? scenes.first)
        let window = UIWindow(windowScene: scene)
        window.frame = CGRect(x: 0, y: 0, width: 390, height: 844)
        let rootVC = UIViewController()
        let sidebar = UIView(frame: CGRect(x: 0, y: 0, width: 300, height: 844))
        rootVC.view.addSubview(sidebar)
        window.rootViewController = rootVC
        window.makeKeyAndVisible()
        window.layoutIfNeeded()
        defer {
            window.isHidden = true
            window.rootViewController = nil
        }

        let drawer = AssistantDrawer()
        drawer.width = 300
        drawer.inPlace = true
        drawer.sidebarView = sidebar
        drawer.progress = 1

        drawer.close()
        let closeSerial = drawer.settleSerial
        #expect(drawer.isClosing)

        // Immediately interrupt close with open: stale close completion must not hide the reopened sidebar.
        drawer.open()
        #expect(drawer.settleSerial == closeSerial + 1)
        #expect(drawer.isOut)
        #expect(!drawer.isClosing)

        let settled = await waitUntilAsync(timeout: 2.0) { !drawer.isSettling }
        #expect(settled)
        #expect(drawer.progress == 1)
        #expect(drawer.isOut)
        #expect(!sidebar.isHidden)
        #expect(!sidebar.accessibilityElementsHidden)
        #expect(sidebar.alpha == 1)
    }

    @Test func closeDeferredRunsOnNextRunLoopAndCancelsWhenInterrupted() {
        let drawer = AssistantDrawer()
        drawer.progress = 1
        #expect(drawer.isOut)

        // Deferred close must not synchronously flip `isOut` inside the caller's AttributeGraph turn.
        drawer.closeDeferred()
        #expect(drawer.isOut)
        #expect(drawer.progress == 1)

        // Next run-loop turn performs the close.
        #expect(waitUntil { !drawer.isOut && drawer.progress == 0 && !drawer.isSettling })

        // Reopen, schedule a deferred close, then interrupt via dragBegan before the run-loop turn drains.
        drawer.progress = 1
        drawer.closeDeferred()
        drawer.dragBegan()
        drawer.drag(0)
        drainRunLoop(for: 0.08)
        #expect(drawer.isOut, "intervening dragBegan must cancel the stale deferred close")
        #expect(drawer.progress == 1)
    }

    @Test func directProgressResetDuringSettleClearsShieldAndHidesSidebar() {
        let drawer = AssistantDrawer()
        let sidebar = UIView(frame: CGRect(x: 0, y: 0, width: 300, height: 800))
        drawer.sidebarView = sidebar
        drawer.progress = 1
        drawer.close()
        #expect(drawer.isSettling)
        #expect(drawer.blocksUnderlyingTaps)

        let beforeSerial = drawer.settleSerial
        // Mirrors `DrawerTabBarProbe.didMoveToWindow` when switching tabs mid-settle.
        drawer.progress = 0
        #expect(drawer.settleSerial == beforeSerial + 1)
        #expect(!drawer.isSettling)
        #expect(!drawer.blocksUnderlyingTaps)
        #expect(sidebar.isHidden)
        #expect(sidebar.accessibilityElementsHidden)
    }

    @Test func closeWithoutUIKitAnimationsStillHidesSidebarAndClearsShield() {
        let drawer = AssistantDrawer()
        let sidebar = UIView(frame: CGRect(x: 0, y: 0, width: 300, height: 800))
        drawer.width = 300
        drawer.inPlace = true
        drawer.sidebarView = sidebar
        drawer.progress = 1
        #expect(!sidebar.isHidden)

        UIView.performWithoutAnimation {
            drawer.close()
        }
        #expect(drawer.progress == 0)
        #expect(!drawer.isOut)

        #expect(waitUntil { !drawer.isSettling })
        #expect(!drawer.blocksUnderlyingTaps)
        #expect(sidebar.isHidden)
        #expect(sidebar.accessibilityElementsHidden)
        #expect(sidebar.alpha == 0)
    }
}
#endif
