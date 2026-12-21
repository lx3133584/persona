#if os(iOS)
import CoreGraphics
import SwiftUI
import Testing
@testable import Persona

/// Sub-pixel tolerance and `LayoutEchoGuard` oscillation coverage for `ShellHome`'s `NeedsRoom`.
@MainActor struct NeedsRoomEchoTests {
    @Test func subHalfPointJitterIsIgnoredAcrossAllMetrics() {
        var room = NeedsRoom()
        let f0 = room.updateFold(240, now: 1.0)
        let e0 = room.updateError(32, now: 1.0)
        let c0 = room.updateCard(84, now: 1.0)
        let p0 = room.pageAtRest(CGSize(width: 390, height: 844), now: 1.0)
        let m0 = room.composerAtRest(52, typeSize: .large, now: 1.0)
        #expect(f0)
        #expect(e0)
        #expect(c0)
        #expect(p0)
        #expect(m0)

        // Jitter below `LayoutEchoGuard.tolerance` (0.5 pt) must be rejected without mutating state.
        let fj1 = room.updateFold(240.3, now: 1.1)
        let fj2 = room.updateFold(239.7, now: 1.2)
        let ej1 = room.updateError(32.4, now: 1.1)
        let cj1 = room.updateCard(83.6, now: 1.1)
        let pj1 = room.pageAtRest(CGSize(width: 390.2, height: 844.4), now: 1.1)
        let mj1 = room.composerAtRest(51.7, typeSize: .large, now: 1.1)
        #expect(!fj1)
        #expect(!fj2)
        #expect(!ej1)
        #expect(!cj1)
        #expect(!pj1)
        #expect(!mj1)

        #expect(room.fold == 240)
        #expect(room.error == 32)
        #expect(room.card == 84)
        #expect(room.page == 844)
        #expect(room.composer == 52)
    }

    @Test func rapidEchoOscillationWithinWindowIsRejectedAndLaterRealChangeAccepted() {
        var room = NeedsRoom()
        let f1 = room.updateFold(240, now: 10.0)
        let f2 = room.updateFold(252, now: 10.05)
        // Rapid A -> B -> A bounce within 0.5 s window is refused.
        let fBounce = room.updateFold(240, now: 10.2)
        #expect(f1)
        #expect(f2)
        #expect(!fBounce)
        #expect(room.fold == 252)

        // Same for card and error heights.
        let c1 = room.updateCard(80, now: 10.0)
        let c2 = room.updateCard(96, now: 10.1)
        let cBounce = room.updateCard(80, now: 10.3)
        #expect(c1)
        #expect(c2)
        #expect(!cBounce)
        #expect(room.card == 96)

        let e1 = room.updateError(28, now: 10.0)
        let e2 = room.updateError(42, now: 10.1)
        let eBounce = room.updateError(28, now: 10.3)
        #expect(e1)
        #expect(e2)
        #expect(!eBounce)
        #expect(room.error == 42)

        // After the 0.5 s echo window passes, a genuine return to A is accepted.
        let fLater = room.updateFold(240, now: 10.7)
        #expect(fLater)
        #expect(room.fold == 240)
        let cZero = room.updateCard(0, now: 10.7)
        #expect(cZero)
        #expect(room.card == 0)
        let cZeroAgain = room.updateCard(0, now: 10.8)
        #expect(!cZeroAgain, "clearing an already zero card height must be a no-op")
    }

    @Test func pageAndComposerRespectRestBoundsWidthResetsAndInvalidValues() {
        var room = NeedsRoom()
        // Reject non-finite or non-positive measurements.
        let badNan = room.updateFold(CGFloat.nan, now: 1.0)
        let badInf = room.updateFold(CGFloat.infinity, now: 1.0)
        let badNeg = room.updateFold(-1, now: 1.0)
        let badZeroW = room.pageAtRest(CGSize(width: 0, height: 844), now: 1.0)
        let badNanH = room.pageAtRest(CGSize(width: CGFloat(390), height: CGFloat.nan), now: 1.0)
        let badCompZero = room.composerAtRest(0, typeSize: .large, now: 1.0)
        let badCompInf = room.composerAtRest(CGFloat.infinity, typeSize: .large, now: 1.0)
        #expect(!badNan)
        #expect(!badInf)
        #expect(!badNeg)
        #expect(!badZeroW)
        #expect(!badNanH)
        #expect(!badCompZero)
        #expect(!badCompInf)

        // Page keeps its tallest height at the same width (keyboard rising shrinks the page, must not update).
        let pTall = room.pageAtRest(CGSize(width: 390, height: 844), now: 1.0)
        let pShrink = room.pageAtRest(CGSize(width: 390.2, height: 520), now: 1.2)
        #expect(pTall)
        #expect(!pShrink)
        #expect(room.page == 844)
        // Turning the phone / unfolding changes width >= 0.5 pt and resets the resting height.
        let pTurn = room.pageAtRest(CGSize(width: 844, height: 390), now: 2.0)
        #expect(pTurn)
        #expect(room.page == 390)

        // Composer keeps its minimum (single-line) height at a given Dynamic Type size.
        let mInit = room.composerAtRest(56, typeSize: .large, now: 1.0)
        let mGrow = room.composerAtRest(120, typeSize: .large, now: 1.1)
        #expect(mInit)
        #expect(!mGrow, "typing multi-line must not grow resting composer")
        #expect(room.composer == 56)
        let mShorter = room.composerAtRest(52, typeSize: .large, now: 1.2)
        #expect(mShorter)
        #expect(room.composer == 52)
        // Changing Dynamic Type size resets the resting composer height.
        let mTypeChange = room.composerAtRest(64, typeSize: .xxLarge, now: 2.0)
        #expect(mTypeChange)
        #expect(room.composer == 64)

        // `needs(withError:top:)` computes finite remaining space once all three are measured.
        let fOk = room.updateFold(180, now: 2.0)
        #expect(fOk)
        let space = room.needs(withError: false, top: 70)
        #expect(space.isFinite)
    }

    @Test func widthOrTypeSizeChangeWithSameHeightStillCommitsBaselineMetadata() {
        var room = NeedsRoom()
        let p0 = room.pageAtRest(CGSize(width: 390, height: 844), now: 1.0)
        #expect(p0)
        // Width changes (e.g. unfolding / split resize) while height happens to match: must return true so the new
        // width baseline is committed by `ShellHome.updateRoom` instead of discarded.
        let pWiderSameHeight = room.pageAtRest(CGSize(width: 500, height: 844), now: 2.0)
        #expect(pWiderSameHeight)
        // Subsequent keyboard shrinkage at the new width must be treated as same-width and keep resting max (844).
        let pKeyboard = room.pageAtRest(CGSize(width: 500, height: 520), now: 2.5)
        #expect(!pKeyboard)
        #expect(room.page == 844)

        let c0 = room.composerAtRest(52, typeSize: .large, now: 1.0)
        #expect(c0)
        // Dynamic Type changes while single-line height happens to match: must commit new `composerSize`.
        let cNewTypeSameHeight = room.composerAtRest(52, typeSize: .xLarge, now: 2.0)
        #expect(cNewTypeSameHeight)
        // Subsequent multi-line growth at the new type size must keep resting min (52).
        let cMultiline = room.composerAtRest(120, typeSize: .xLarge, now: 2.5)
        #expect(!cMultiline)
        #expect(room.composer == 52)
    }
}
#endif
