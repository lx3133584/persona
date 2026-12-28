import Foundation
import Testing
@testable import Persona

/// The assistant's pager over the composer (#12831): the order of its cards, which one shows after an answer, when it
/// stays collapsed, the entry's "+N", the dots' window and which cards have no Skip.
struct QuestionDockTests {
    private let t0 = Date(timeIntervalSince1970: 1_800_000_000)
    private func item(_ id: String, _ minutes: Double?) -> QuestionDockLogic.Item {
        .init(id: id, createdAt: minutes.map { t0 + $0 * 60 })
    }

    @Test func theConversationsOwnCardsComeFirstThenTheTasksOldestFirst() {
        let order = QuestionDockLogic.order(own: [item("own2", 9), item("own1", 1)],
                                            tasks: [item("t3", 5), item("t1", 2), item("t2", 2), item("old", nil)])
        // own as the chat lists them; tasks by age, a tie keeping their order, one without a time first
        #expect(order == ["own2", "own1", "old", "t1", "t2", "t3"])
    }

    @Test func aCardInBothPlacesShowsOnce() {
        #expect(QuestionDockLogic.order(own: [item("a", 1)], tasks: [item("a", 1), item("b", 2)]) == ["a", "b"])
    }

    @Test func answeringACardMovesOnToTheNext() {
        // on the second of three; it is answered: the one after it takes its place
        #expect(QuestionDockLogic.shown(["a", "c"], current: "b", index: 1) == 1)
        // the last answered: the one before
        #expect(QuestionDockLogic.shown(["a", "b"], current: "c", index: 2) == 1)
        // the one shown stays when another goes or comes
        #expect(QuestionDockLogic.shown(["new", "a", "b"], current: "b", index: 1) == 2)
        #expect(QuestionDockLogic.shown([], current: "a", index: 0) == nil)
        #expect(QuestionDockLogic.shown(["a"], current: nil, index: 0) == 0)
    }

    @Test func collapsedStaysCollapsedUntilAFreshRound() {
        let seen: Set<String> = ["a", "b"]
        #expect(QuestionDockLogic.collapsed(["a", "b"], folded: true, seen: seen))
        // a new card while one the owner put away still waits: still collapsed, the entry says +1
        #expect(QuestionDockLogic.collapsed(["b", "c"], folded: true, seen: seen))
        #expect(QuestionDockLogic.arrived(["b", "c"], seen: seen) == 1)
        // all of those gone, a fresh one: open again
        #expect(!QuestionDockLogic.collapsed(["c"], folded: true, seen: seen))
        #expect(!QuestionDockLogic.collapsed([], folded: true, seen: seen))
        #expect(!QuestionDockLogic.collapsed(["a"], folded: false, seen: seen))
    }

    @MainActor @Test func theStateOpensFoldsAndSteps() {
        let state = QuestionDockState()
        let ids = ["a", "b", "c"]
        #expect(state.showing(ids))
        state.fold(ids)
        #expect(!state.showing(ids))
        state.show("c")
        #expect(state.showing(ids) && state.current == "c")
        state.go(to: 1, in: ids)
        #expect(state.current == "b" && state.index == 1)
        state.go(to: 5, in: ids)
        #expect(state.current == "b")
        state.trayOpen = true
        #expect(!state.showing(ids))
        #expect(!QuestionDockState().showing([]))
    }

    @Test func skipIsUnavailableForTerminalQuestionsPermissionsAndPlans() {
        #expect(QuestionDockLogic.noSkip(kind: .screen, command: false, canSkip: false) == .terminal)
        #expect(QuestionDockLogic.noSkip(kind: .screen, command: true, canSkip: false) == .permission)
        #expect(QuestionDockLogic.noSkip(kind: .permission, command: false, canSkip: false) == .permission)
        #expect(QuestionDockLogic.noSkip(kind: .plan, command: false, canSkip: false) == .plan)
        // the rest as today: Skip where the request can be cancelled, nothing otherwise
        #expect(QuestionDockLogic.noSkip(kind: .question, command: false, canSkip: false) == nil)
        #expect(QuestionDockLogic.noSkip(kind: .question, command: false, canSkip: true) == nil)
        #expect(QuestionDockLogic.noSkip(kind: .elicitation, command: false, canSkip: false) == nil)
        #expect(QuestionDockLogic.noSkip(kind: .screen, command: false, canSkip: true) == nil)
    }

    @Test func unavailableSkipReasonsUsePlainLanguage() {
        for reason in [QuestionDockLogic.NoSkip.terminal, .permission, .plan] {
            #expect(!InteractionPanel.noSkipReason(reason).lowercased().contains("terminal"))
        }
    }

    @Test func crossConversationCardsOfferViewInChat() {
        #expect(QuestionDockLogic.opensSourceInOtherChat(sessionID: "lead", conversation: "main"))
        #expect(!QuestionDockLogic.opensSourceInOtherChat(sessionID: "main", conversation: "main"))
        #expect(!QuestionDockLogic.opensSourceInOtherChat(sessionID: "", conversation: "main"))
    }

    // MARK: Non-occlusion & scroll-linked collapse (#22140)

    @MainActor @Test func underFooterIsZeroWheneverDockOrTrayIsShowing() {
        // Plain assistant chat with capsules only keeps the under-dock fade room.
        #expect(ChatView.underFooterHeight(isAssistant: true, backgroundActivity: false, viewing: false,
                                           inVoiceCall: false, dockShowing: false, trayOpen: false) == ChatView.underDock)
        // Expanded QuestionDock or open action tray removes underlap so messages and ↓ are never occluded.
        #expect(ChatView.underFooterHeight(isAssistant: true, backgroundActivity: false, viewing: false,
                                           inVoiceCall: false, dockShowing: true, trayOpen: false) == 0)
        #expect(ChatView.underFooterHeight(isAssistant: true, backgroundActivity: false, viewing: false,
                                           inVoiceCall: false, dockShowing: false, trayOpen: true) == 0)
        // Non-assistant chats, voice calls, subagent view, and background activity stay at 0.
        #expect(ChatView.underFooterHeight(isAssistant: false, backgroundActivity: false, viewing: false,
                                           inVoiceCall: false, dockShowing: false, trayOpen: false) == 0)
        #expect(ChatView.underFooterHeight(isAssistant: true, backgroundActivity: false, viewing: false,
                                           inVoiceCall: true, dockShowing: false, trayOpen: false) == 0)
        #expect(ChatView.underFooterHeight(isAssistant: true, backgroundActivity: false, viewing: true,
                                           inVoiceCall: false, dockShowing: false, trayOpen: false) == 0)
        #expect(ChatView.underFooterHeight(isAssistant: true, backgroundActivity: true, viewing: false,
                                           inVoiceCall: false, dockShowing: false, trayOpen: false) == 0)
    }

    @MainActor @Test func scrollUpAutoCollapsesAndReturnToBottomReexpands() {
        let state = QuestionDockState()
        let ids = ["q1", "q2"]
        state.syncCards(ids)
        #expect(state.showing(ids) && state.isShowingCard)

        // Small upward scroll within threshold leaves dock open.
        #expect(!state.handleScroll(gap: 40, userDragging: true, now: 10.0))
        #expect(state.showing(ids) && state.collapseReason == nil)

        // Genuine upward drag past threshold auto-collapses with reason .scroll.
        #expect(state.handleScroll(gap: 80, userDragging: true, now: 10.1))
        #expect(!state.showing(ids) && !state.isShowingCard)
        #expect(state.collapseReason == .scroll)

        // Anti-oscillation guard ignores immediate return-to-bottom within transition window.
        #expect(!state.handleScroll(gap: 0, userDragging: false, now: 10.2))
        #expect(!state.showing(ids))

        // After transition guard settles, returning within expand threshold auto-re-expands.
        #expect(state.handleScroll(gap: 12, userDragging: false, now: 11.0))
        #expect(state.showing(ids) && state.isShowingCard && state.collapseReason == nil)
    }

    @MainActor @Test func manualCollapseIsNeverOverriddenByReturningToBottomOrJumpButton() {
        let state = QuestionDockState()
        let ids = ["q1"]
        state.syncCards(ids)
        state.fold(ids, reason: .manual, now: 10.0)
        #expect(!state.showing(ids) && !state.isShowingCard && state.collapseReason == .manual)

        // Scrolling away and back to bottom must respect manual collapse.
        #expect(!state.handleScroll(gap: 120, userDragging: true, now: 11.0))
        #expect(!state.handleScroll(gap: 0, userDragging: false, now: 12.0))
        #expect(!state.showing(ids) && state.collapseReason == .manual)

        // Tapping Jump to Latest (↓) must also respect manual collapse.
        #expect(!state.canReexpandOnJumpToBottom)
        #expect(!state.handleJumpToBottom(now: 13.0))
        #expect(!state.showing(ids) && state.collapseReason == .manual)
    }

    @MainActor @Test func jumpToBottomReexpandsScrollCollapsedDockImmediately() {
        let state = QuestionDockState()
        let ids = ["q1"]
        state.syncCards(ids)
        #expect(state.handleScroll(gap: 100, userDragging: true, now: 10.0))
        #expect(state.collapseReason == .scroll && !state.isShowingCard)

        // Explicit Jump to Latest tap works even right after auto-collapse.
        #expect(state.canReexpandOnJumpToBottom)
        #expect(state.handleJumpToBottom(now: 10.1))
        #expect(state.showing(ids) && state.isShowingCard && state.collapseReason == nil)
    }

    @MainActor @Test func manualReopenWhileScrolledUpStaysOpenUntilUserScrollsFurtherUp() {
        let state = QuestionDockState()
        let ids = ["q1"]
        state.syncCards(ids)
        #expect(state.handleScroll(gap: 200, userDragging: true, now: 10.0))
        #expect(state.collapseReason == .scroll)

        // User explicitly taps To Decide while still scrolled up at gap 200.
        state.show(now: 11.0)
        #expect(state.showing(ids) && state.isShowingCard)

        // Viewport height change during card expand animation does not immediately re-collapse.
        #expect(!state.handleScroll(gap: 230, userDragging: false, heightChanged: true, now: 11.1))
        #expect(state.showing(ids))

        // Scrolling down toward bottom keeps the manually reopened card open.
        #expect(!state.handleScroll(gap: 180, userDragging: true, now: 12.0))
        #expect(state.showing(ids))

        // A small upward bump below the reopen delta keeps it open.
        #expect(!state.handleScroll(gap: 240, userDragging: true, now: 12.1))
        #expect(state.showing(ids))

        // Actively scrolling further up past anchor + delta auto-collapses again.
        #expect(state.handleScroll(gap: 270, userDragging: true, now: 12.2))
        #expect(!state.showing(ids) && state.collapseReason == .scroll)
    }

    @MainActor @Test func heightChangesAndNonUserScrollDoNotTriggerAutoCollapse() {
        let state = QuestionDockState()
        let ids = ["q1"]
        state.syncCards(ids)

        // Programmatic scroll (userDragging: false) never auto-collapses.
        #expect(!state.handleScroll(gap: 140, userDragging: false, now: 10.0))
        #expect(state.showing(ids))

        // Height change (keyboard / dock resize) never auto-collapses even if gap jumps.
        #expect(!state.handleScroll(gap: 200, userDragging: true, heightChanged: true, now: 11.0))
        #expect(state.showing(ids))
    }

    @MainActor @Test func formDraftMemorySurvivesScrollAutoCollapseAndReexpand() {
        let id = "scroll-draft-\(UUID().uuidString)"
        let draft = QuestionFormMemory.Kept(picks: ["q1": ["option-a"]], other: ["q1": "custom note"], page: 1, reviewing: false)
        let state = QuestionDockState()
        state.syncCards([id])

        // Simulate form disappearing when scroll auto-collapses the dock.
        #expect(state.handleScroll(gap: 90, userDragging: true, now: 10.0))
        QuestionFormMemory.shared.keep(id, draft)
        #expect(!state.showing([id]))

        // Returning to bottom re-expands and the form retrieves its saved draft intact.
        #expect(state.handleScroll(gap: 0, userDragging: false, now: 11.0))
        #expect(state.showing([id]))
        let restored = QuestionFormMemory.shared.take(id)
        #expect(restored?.picks == draft.picks)
        #expect(restored?.other == draft.other)
        #expect(restored?.page == draft.page)

        // Clean up shared in-memory cache entry.
        QuestionFormMemory.shared.keep(id, .init(picks: [:], other: [:], page: 0, reviewing: false))
    }

    @MainActor @Test func freshRoundClearsPreviousCollapseStateAndRestoresVisibility() {
        let state = QuestionDockState()
        state.syncCards(["old"])
        state.fold(["old"], reason: .manual, now: 10.0)
        #expect(!state.isShowingCard)

        state.syncCards(["new"])
        #expect(state.collapseReason == nil)
        #expect(state.showing(["new"]) && state.isShowingCard)
    }

    @MainActor @Test func draggingNearBottomDoesNotAutoExpandUntilScrollSettles() {
        let state = QuestionDockState()
        let ids = ["q1"]
        state.syncCards(ids)

        // Scroll up past collapse threshold auto-collapses with reason .scroll.
        #expect(state.handleScroll(gap: 80, userDragging: true, now: 10.0))
        #expect(!state.showing(ids) && !state.isShowingCard && state.collapseReason == .scroll)

        // Passing through <= 24 pt while the user is still dragging/gliding must not expand mid-gesture.
        #expect(state.evaluateScroll(gap: 24, userDragging: true, now: 11.0) == nil)
        #expect(state.evaluateScroll(gap: 12, userDragging: true, now: 11.05) == nil)
        #expect(state.evaluateScroll(gap: 0, userDragging: true, now: 11.1) == nil)
        #expect(!state.showing(ids) && !state.isShowingCard && state.collapseReason == .scroll)

        // If the user drags back away before letting go, settling far from the bottom keeps the dock collapsed.
        #expect(state.evaluateScroll(gap: 90, userDragging: true, now: 11.2) == nil)
        #expect(state.evaluateScroll(gap: 90, userDragging: false, now: 11.3) == nil)
        #expect(!state.showing(ids) && state.collapseReason == .scroll)

        // Dragging near the bottom still waits until idle, then auto-expands cleanly on settle.
        #expect(state.evaluateScroll(gap: 10, userDragging: true, now: 12.0) == nil)
        let action = state.evaluateScroll(gap: 10, userDragging: false, now: 12.1)
        #expect(action == .expand)
        state.apply(.expand, now: 12.1)
        #expect(state.showing(ids) && state.isShowingCard && state.collapseReason == nil)
    }

    // MARK: Previously shown cards (#40102)

    @MainActor @Test func firstShowIsPersistedAndReenteringTheConversationStartsCollapsed() throws {
        let suite = "QuestionDockShownCache.\(UUID().uuidString)"
        let defaults = try #require(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let cache = QuestionDockShownCache(defaults: defaults)
        let ids = ["q1", "q2"]

        let first = QuestionDockState(shownCache: cache)
        first.syncCards(ids, conversation: "conversation")
        #expect(first.showing(ids) && first.isShowingCard)
        #expect(cache.hasShown("q1", conversation: "conversation"))
        #expect(!cache.hasShown("q2", conversation: "conversation"))

        // Paging to the second card remembers that one too.
        first.go(to: 1, in: ids)
        #expect(cache.hasShown("q2", conversation: "conversation"))

        // A new state, as on leaving and entering again, reads the persisted IDs and stays folded.
        let reloaded = QuestionDockShownCache(defaults: defaults)
        let second = QuestionDockState(shownCache: reloaded)
        second.syncCards(ids, conversation: "conversation")
        #expect(!second.showing(ids) && !second.isShowingCard)
        #expect(second.collapseReason == .manual)
        #expect(second.seen == Set(ids))
    }

    @MainActor @Test func aNewCardWhileCachedCardsWaitOpensOnThatCard() throws {
        let suite = "QuestionDockShownCache.\(UUID().uuidString)"
        let defaults = try #require(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let cache = QuestionDockShownCache(defaults: defaults)
        cache.markShown("old", conversation: "conversation")
        let state = QuestionDockState(shownCache: cache)
        state.syncCards(["old"], conversation: "conversation")
        #expect(!state.showing(["old"]))

        let ids = ["old", "new"]
        state.syncCards(ids, conversation: "conversation")
        #expect(state.showing(ids) && state.isShowingCard)
        #expect(state.collapseReason == nil && state.current == "new")
        #expect(cache.hasShown("new", conversation: "conversation"))
    }

    @MainActor @Test func explicitShowAndInCallAreNeverBlockedByTheCache() throws {
        let suite = "QuestionDockShownCache.\(UUID().uuidString)"
        let defaults = try #require(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let cache = QuestionDockShownCache(defaults: defaults)
        cache.markShown("q1", conversation: "conversation")

        let opened = QuestionDockState(shownCache: cache)
        opened.syncCards(["q1"], conversation: "conversation")
        #expect(!opened.showing(["q1"]))
        opened.show("q1", now: 10)
        #expect(opened.showing(["q1"]) && opened.isShowingCard)
        // Another ID refresh after the explicit open must not fold it again.
        opened.syncCards(["q1"], conversation: "conversation")
        #expect(opened.showing(["q1"]) && opened.collapseReason == nil)

        let calling = QuestionDockState(shownCache: cache)
        calling.syncCards(["q1"], inCall: true, conversation: "conversation")
        #expect(calling.showing(["q1"]) && calling.isShowingCard && calling.collapseReason == nil)
    }

    @MainActor @Test func shownCardCacheIsConversationScopedAndBounded() throws {
        let suite = "QuestionDockShownCache.\(UUID().uuidString)"
        let defaults = try #require(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let cache = QuestionDockShownCache(defaults: defaults, capacity: 2)

        cache.markShown("a", conversation: "one")
        cache.markShown("b", conversation: "one")
        cache.markShown("c", conversation: "one")
        #expect(!cache.hasShown("a", conversation: "one"))
        #expect(cache.hasShown("b", conversation: "one"))
        #expect(cache.hasShown("c", conversation: "one"))
        #expect(!cache.hasShown("b", conversation: "two"))
    }

    @MainActor private func shownCache(_ shown: [String] = []) throws -> (cache: QuestionDockShownCache, forget: () -> Void) {
        let suite = "QuestionDockShownCache.\(UUID().uuidString)"
        let defaults = try #require(UserDefaults(suiteName: suite))
        let cache = QuestionDockShownCache(defaults: defaults)
        for id in shown { cache.markShown(id, conversation: "conversation") }
        return (cache, { defaults.removePersistentDomain(forName: suite) })
    }

    /// One card put off and one never seen: the pager opens on the new one, and the next visit starts folded.
    @MainActor @Test func enteringOpensOnTheFirstCardNotShownYet() throws {
        let (cache, forget) = try shownCache(["seen"])
        defer { forget() }
        let ids = ["seen", "new", "newer"]
        let state = QuestionDockState(shownCache: cache)
        state.syncCards(ids, conversation: "conversation")
        #expect(state.showing(ids) && state.current == "new" && state.index == 1)
        #expect(cache.hasShown("new", conversation: "conversation"))
        #expect(!cache.hasShown("newer", conversation: "conversation"))
        state.go(to: 2, in: ids)

        let again = QuestionDockState(shownCache: cache)
        again.syncCards(ids, conversation: "conversation")
        #expect(!again.showing(ids))
    }

    /// The pager's first draw is of the card at the front; the sync that follows moves on to the new one, which stays.
    @MainActor @Test func theCardDrawnFirstDoesNotTakeTheNewOnesPlace() throws {
        let (cache, forget) = try shownCache(["seen"])
        defer { forget() }
        let ids = ["seen", "new"]
        let state = QuestionDockState(shownCache: cache)
        state.syncCards(ids, conversation: "conversation")
        state.settle(on: "seen", in: ids)
        #expect(state.current == "new" && state.index == 1)
        // The one shown answered: the card drawn in its place is the one it stands on now.
        state.syncCards(["seen"], conversation: "conversation")
        state.settle(on: "seen", in: ["seen"])
        #expect(state.current == "seen" && state.index == 0)
    }

    /// A terminal's question withdrawn and made again under the same id comes back as it was: open while the owner was on it,
    /// folded when it was; a new one still opens.
    @MainActor @Test func aCardGoneForAMomentComesBackAsItWas() throws {
        let (cache, forget) = try shownCache()
        defer { forget() }
        let open = QuestionDockState(shownCache: cache)
        open.syncCards(["q1"], conversation: "conversation")
        open.syncCards([], conversation: "conversation")
        #expect(!open.isShowingCard)
        open.syncCards(["q1"], conversation: "conversation")
        #expect(open.showing(["q1"]) && open.isShowingCard)

        let folded = QuestionDockState(shownCache: cache)
        for ids in [["q1"], [], ["q1"]] { folded.syncCards(ids, conversation: "conversation") }
        #expect(!folded.showing(["q1"]))
        folded.syncCards([], conversation: "conversation")
        folded.syncCards(["q1", "q2"], conversation: "conversation")
        #expect(folded.showing(["q1", "q2"]) && folded.current == "q2")
    }

    /// The same when the owner collapsed it just now; a round of other cards still opens.
    @MainActor @Test func aCardCollapsedByHandAndGoneForAMomentStaysCollapsed() throws {
        let (cache, forget) = try shownCache()
        defer { forget() }
        let state = QuestionDockState(shownCache: cache)
        state.syncCards(["q1"], conversation: "conversation")
        state.fold(["q1"])
        state.syncCards([], conversation: "conversation")
        #expect(!state.isShowingCard)
        state.syncCards(["q1"], conversation: "conversation")
        #expect(!state.showing(["q1"]) && !state.isShowingCard)

        state.syncCards([], conversation: "conversation")
        state.syncCards(["q2"], conversation: "conversation")
        #expect(state.showing(["q2"]) && state.isShowingCard)
        state.settle(on: "q2", in: ["q2"])
        #expect(state.current == "q2" && state.index == 0)
    }

    /// Hidden behind another page, or the app woken by a silent push: nobody saw the card, so the next visit still opens it.
    @MainActor @Test func aCardThatCameWhileThePageWasHiddenIsNotTakenAsShown() throws {
        let (cache, forget) = try shownCache()
        defer { forget() }
        let hidden = QuestionDockState(shownCache: cache, inFront: false)
        hidden.syncCards(["q1"], conversation: "conversation")
        #expect(!cache.hasShown("q1", conversation: "conversation"))

        let next = QuestionDockState(shownCache: cache, inFront: false)
        next.syncCards(["q1"], conversation: "conversation")
        #expect(next.showing(["q1"]))
        next.inFront = true
        #expect(cache.hasShown("q1", conversation: "conversation"))
    }

    /// Where no To Decide entry is drawn (the plain main chat names no conversation) nothing folds: it could not be opened again.
    @MainActor @Test func withNoEntryToOpenItFromThePagerNeverStartsFolded() throws {
        let (cache, forget) = try shownCache()
        defer { forget() }
        for _ in 0..<2 {
            let state = QuestionDockState(shownCache: cache)
            state.syncCards(["q1"], conversation: "")
            #expect(state.showing(["q1"]) && state.isShowingCard)
        }
    }
}
