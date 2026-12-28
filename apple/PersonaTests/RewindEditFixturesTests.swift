import Foundation
import Testing
@testable import Persona
import PersonaWire
#if canImport(PersonaAgentSwitch)
import PersonaAgentSwitch
#endif

/// Shared contract fixture replay (`spec/fixtures/rewind-edit/`) and behavioral tests for iOS
/// in-place message editing, Assistant rewind, and read-only historical branches (#18238).
@MainActor
struct RewindEditFixturesTests {
    private static let repo = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent()
        .deletingLastPathComponent()
        .deletingLastPathComponent()

    // MARK: - Shared Contract Fixture: eligibility.json overlaid with assistant-offline/eligibility.json (36 cases)

    private struct EligibilityFixture: Decodable {
        var version: Int
        var cases: [Case]

        struct Case: Decodable {
            var name: String
            var description: String
            var input: RewindEditEligibilityInput
            var expected: RewindEditEligibility
        }
    }

    private func loadEligibilityFixture(_ path: String) throws -> EligibilityFixture {
        let data = try Data(contentsOf: Self.repo.appending(path: path))
        return try JSON.decoder.decode(EligibilityFixture.self, from: data)
    }

    /// `eligibility.json` with each case of `assistant-offline/eligibility.json` replacing the case of the same name and
    /// the rest appended (#22457, spec/fixtures/rewind-edit/README.md), as the web and the hub replay it.
    @Test func replaysEligibilityFixtureWithAssistantOfflineOverlay() throws {
        let base = try loadEligibilityFixture("spec/fixtures/rewind-edit/eligibility.json")
        let overlay = try loadEligibilityFixture("spec/fixtures/rewind-edit/assistant-offline/eligibility.json")
        #expect(base.version == 1 && overlay.version == 1)
        #expect(base.cases.count == 28)
        let replacements = Dictionary(overlay.cases.map { ($0.name, $0) }, uniquingKeysWith: { first, _ in first })
        let baseNames = Set(base.cases.map(\.name))
        let merged = base.cases.map { replacements[$0.name] ?? $0 } + overlay.cases.filter { !baseNames.contains($0.name) }
        #expect(merged.count == 36)

        for testCase in merged {
            let actual = RewindEditEligibility.evaluate(testCase.input)
            #expect(actual == testCase.expected, "eligibility fixture '\(testCase.name)' failed: \(testCase.description)")
        }
    }

    // MARK: - Shared Contract Fixture: branch_view.json (8 cases)

    private struct BranchViewFixture: Decodable {
        var version: Int
        var cases: [Case]

        struct Case: Decodable {
            var name: String
            var description: String
            var input: Input
            var expected: Expected
        }

        struct Input: Decodable {
            var activeItems: [Item]
            var activeFeed: [BranchFeedItem]
            var tailBranches: [BranchSummary]
            var branchPayloads: [String: ConversationBranch]
            var selectedBranch: BranchSelection?

            enum CodingKeys: String, CodingKey {
                case activeItems = "active_items"
                case activeFeed = "active_feed"
                case tailBranches = "tail_branches"
                case branchPayloads = "branch_payloads"
                case selectedBranch = "selected_branch"
            }
        }

        struct Expected: Decodable, Equatable {
            var viewingHistory: Bool
            var composerReadOnly: Bool
            var banner: BranchBannerState?
            var visibleItemIDs: [String]
            var visibleFeedIDs: [String]
            var switchers: [String: BranchSwitcherState]
            var tailDisclosure: TailDisclosureState?

            enum CodingKeys: String, CodingKey {
                case banner, switchers
                case viewingHistory = "viewing_history"
                case composerReadOnly = "composer_read_only"
                case visibleItemIDs = "visible_item_ids"
                case visibleFeedIDs = "visible_feed_ids"
                case tailDisclosure = "tail_disclosure"
            }
        }
    }

    @Test func replaysAll8BranchViewFixtureCases() throws {
        let url = Self.repo.appending(path: "spec/fixtures/rewind-edit/branch_view.json")
        let data = try Data(contentsOf: url)
        let fixture = try JSON.decoder.decode(BranchViewFixture.self, from: data)
        #expect(fixture.cases.count == 8)

        for testCase in fixture.cases {
            let activeFeed = testCase.input.activeFeed.enumerated().map { idx, entry in
                entry.asFeedItem(items: testCase.input.activeItems, conversationID: "conv-fixture", index: idx)
            }
            let projection = BranchView.project(
                activeItems: testCase.input.activeItems,
                activeFeed: activeFeed,
                tailBranches: testCase.input.tailBranches,
                branchPayloads: testCase.input.branchPayloads,
                selectedBranch: testCase.input.selectedBranch,
                conversationID: "conv-fixture"
            )
            let actual = BranchViewFixture.Expected(
                viewingHistory: projection.viewingHistory,
                composerReadOnly: projection.composerReadOnly,
                banner: projection.banner,
                visibleItemIDs: projection.visibleItemIDs,
                visibleFeedIDs: projection.visibleFeedIDs,
                switchers: projection.switchers,
                tailDisclosure: projection.tailDisclosure
            )
            #expect(actual == testCase.expected, "branch_view fixture '\(testCase.name)' failed: \(testCase.description)")
        }
    }

    // MARK: - Assistant & Agent Rewind + MessageActionBar Rules

    private func decodeSession(_ json: String) throws -> Session {
        try JSON.decoder.decode(Session.self, from: Data(json.utf8))
    }

    private func makeModel(with hub: FakeHub, session: Session, items: [Item], history: String = "hist-1") -> (AppModel, SessionKey, ChatStore) {
        let folder = FileManager.default.temporaryDirectory.appending(path: "rewind-edit-\(UUID().uuidString)")
        let model = AppModel(stateFolder: folder, readHubRegistry: { .registry(HubRegistry()) })
        model.apiForTests = hub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let key = session.key
        let store = model.chat(key)
        store.replace(with: items, hasMore: false, span: ItemSpan(history: history, from: nil, to: items.last?.seq ?? 0))
        return (model, key, store)
    }

    @Test func assistantRewindSupportIsCapabilityDrivenAndConversationOnly() throws {
        let supported = try decodeSession(#"""
        {
          "machine_id": "hub",
          "session_id": "conv-main",
          "assistant": true,
          "status": "idle",
          "state": "idle",
          "capabilities": { "read": true, "send": true, "rewind": true, "rewind_code": false, "edit_in_place": true }
        }
        """#)
        #expect(Rewind.block(supported) == "")
        let offer = Rewind.offer(supported)
        #expect(offer.assistant == true)
        #expect(offer.declared == true)
        #expect(offer.code == false)
        #expect(offer.editInPlace == true)

        // Never assumes support when capabilities.rewind is missing or false.
        let unsupported = try decodeSession(#"""
        {
          "machine_id": "hub",
          "session_id": "conv-legacy",
          "assistant": true,
          "status": "idle",
          "state": "idle",
          "capabilities": { "read": true, "send": true }
        }
        """#)
        #expect(Rewind.block(unsupported) == nil)
    }

    @Test func rewindTargetSupportsImageOnlyMessagesWhenEditInPlaceEnabled() {
        let items = [
            Item(id: "u1#0", seq: 1, role: "user", kind: .image, text: nil),
            Item(id: "u2#0", seq: 2, role: "user", kind: .text, text: "Follow up"),
        ]
        #expect(Rewind.target(items, id: "u1#0", anyLine: true, allowImageOnly: false) == nil)
        let target = Rewind.target(items, id: "u1#0", anyLine: true, allowImageOnly: true)
        #expect(target == Rewind.Target(prompt: "", occurrence: 1, promptsAfter: 1))
    }

    @Test func rewindFailureExplainsBoundaryErrors() {
        let compactMsg = Rewind.failure(APIError(status: 409, message: "compact", fields: ["code": "before_compact"]))
        let retiredMsg = Rewind.failure(APIError(status: 409, message: "retired", fields: ["code": "retired_segment"]))
        #expect(!compactMsg.isEmpty && compactMsg != "compact")
        #expect(!retiredMsg.isEmpty && retiredMsg != "retired")
    }

    // MARK: - Idle Assistant conversations (#22457)

    /// A session row as the hub lists it; `extra` adds fields after `state`.
    private func liveSession(assistant: Bool, state: String, _ extra: String = "") throws -> Session {
        try decodeSession(#"""
        {
          "machine_id": "hub",
          "session_id": "conv-main",
          "assistant": \#(assistant),
          "status": "\#(state)",
          "state": "\#(state)"\#(extra),
          "capabilities": { "read": true, "send": true, "rewind": true, "rewind_code": false, "edit_in_place": true }
        }
        """#)
    }

    private func liveEligibility(_ session: Session, localSending: Bool = false, localQueued: Bool = false) -> RewindEditEligibility {
        let items = [
            Item(id: "u1#0", seq: 1, role: "user", kind: .text, text: "Draft a reply"),
            Item(id: "a1#0", seq: 2, role: "assistant", kind: .text, text: "Here is a draft"),
        ]
        return RewindEditEligibility.evaluate(session: session, item: items[0], items: items,
                                              localSending: localSending, localQueued: localQueued)
    }

    @Test func idleAssistantConversationAtRestAllowsEditAndRewind() throws {
        // Headless assistant conversations release their process when idle and are listed offline (not running).
        let offline = liveEligibility(try liveSession(assistant: true, state: "offline"))
        #expect(offline.blockReason == nil)
        #expect(offline.canEditInPlace == true)
        #expect(offline.canRewind == true)
        #expect(offline.canRewindCode == false)
        #expect(offline.confirmNotice == .assistantBaseline)
        for state in ["idle", "unread", "done"] {
            let eligibility = liveEligibility(try liveSession(assistant: true, state: state))
            #expect(eligibility.canEditInPlace && eligibility.canRewind, "assistant \(state) should allow edit and rewind")
        }
        // A failed undelivered message is no longer on its way: only a waiting one holds the conversation.
        let failed = liveEligibility(try liveSession(assistant: true, state: "offline",
            #","undelivered":[{"id":"m1","text":"Hi","at":"2026-12-01T00:00:00Z","state":"failed"}]"#))
        #expect(failed.canEditInPlace && failed.canRewind)
    }

    @Test func busyAssistantConversationStaysBlocked() throws {
        let cases: [(String, RewindEditEligibility, RewindEditBlockReason)] = [
            ("working", liveEligibility(try liveSession(assistant: true, state: "working")), .working),
            ("starting", liveEligibility(try liveSession(assistant: true, state: "offline", #","starting":true"#)), .working),
            ("compacting", liveEligibility(try liveSession(assistant: true, state: "offline", #","compaction":{"state":"running"}"#)), .working),
            ("sending here", liveEligibility(try liveSession(assistant: true, state: "offline"), localSending: true), .working),
            ("needs you", liveEligibility(try liveSession(assistant: true, state: "needs_you")), .needsYou),
            ("pending interaction", liveEligibility(try liveSession(assistant: true, state: "offline", #","pending_interactions":1"#)), .needsYou),
            ("switching", liveEligibility(try liveSession(assistant: true, state: "offline", #","switching":true"#)), .switching),
            ("queued", liveEligibility(try liveSession(assistant: true, state: "offline", #","queued":["next"]"#)), .queued),
            ("pending input", liveEligibility(try liveSession(assistant: true, state: "offline", #","pending_input":true"#)), .queued),
            ("waiting undelivered", liveEligibility(try liveSession(assistant: true, state: "offline",
                #","undelivered":[{"id":"m1","text":"Hi","at":"2026-12-01T00:00:00Z","state":"waiting"}]"#)), .queued),
            ("waiting here", liveEligibility(try liveSession(assistant: true, state: "offline"), localQueued: true), .queued),
        ]
        for (name, eligibility, reason) in cases {
            #expect(eligibility.blockReason == reason, "assistant \(name): \(String(describing: eligibility.blockReason))")
            #expect(eligibility.canEditInPlace == false && eligibility.canRewind == false, "assistant \(name) must stay blocked")
            #expect(eligibility.actionLabel == .edit, "assistant \(name) keeps a dimmed Edit")
        }
        // Relayed messages from other conversations are not the user's queue.
        let relayed = liveEligibility(try liveSession(assistant: true, state: "offline", #","queued":["relayed"],"queued_relayed":1"#))
        #expect(relayed.blockReason == nil)
    }

    @Test func agentSessionOfflineOrStartingStillBlocksAsNotRunning() throws {
        let offline = liveEligibility(try liveSession(assistant: false, state: "offline"))
        #expect(offline.blockReason == .offline)
        #expect(offline.canEditInPlace == false && offline.canRewind == false)
        let starting = liveEligibility(try liveSession(assistant: false, state: "idle", #","starting":true"#))
        #expect(starting.blockReason == .offline)
        let idle = liveEligibility(try liveSession(assistant: false, state: "idle"))
        #expect(idle.blockReason == nil && idle.canEditInPlace && idle.canRewind)
    }

    @Test func messageBarOffersEnabledEditAndRewindOnIdleAssistantConversation() throws {
        let session = try liveSession(assistant: true, state: "offline")
        let items = [Item(id: "u1#0", seq: 1, role: "user", kind: .text, text: "Draft a reply")]
        let menu = MessageMenu()
        menu.rewind = { _, _, _ in }
        menu.rewindOffer = { Rewind.offer(session) }
        menu.rewindBlock = { Rewind.block(session) }
        menu.editEligibility = { id in
            guard let it = items.first(where: { $0.id == id }) else { return nil }
            return RewindEditEligibility.evaluate(session: session, item: it, items: items)
        }
        let edit = try #require(MessageActionBar.editAction(id: "u1#0", isUser: true, menu: menu, pending: false))
        #expect(edit.title == String(localized: "Edit [Message Menu 051836]"))
        #expect(edit.dimmed == false)
        #expect(MessageActionBar.rewinds(id: "u1#0", isUser: true, menu: menu) == true)
        #expect(menu.editEligibility("u1#0")?.canRewind == true)
    }

    @Test func messageActionBarUsesHonestEditLabelsAndHidesMutationsInHistory() throws {
        let assistantSession = try decodeSession(#"""
        {
          "machine_id": "hub",
          "session_id": "conv-main",
          "assistant": true,
          "status": "idle",
          "state": "idle",
          "capabilities": { "read": true, "send": true, "rewind": true, "rewind_code": false, "edit_in_place": true }
        }
        """#)
        let workingSession = try decodeSession(#"""
        {
          "machine_id": "hub",
          "session_id": "conv-main",
          "assistant": true,
          "status": "working",
          "state": "working",
          "capabilities": { "read": true, "send": true, "rewind": true, "rewind_code": false, "edit_in_place": true }
        }
        """#)
        let legacySession = try decodeSession(#"""
        {
          "machine_id": "hub",
          "session_id": "conv-old",
          "assistant": true,
          "status": "idle",
          "state": "idle",
          "capabilities": { "read": true, "send": true }
        }
        """#)

        let u1 = Item(id: "u1#0", seq: 1, role: "user", kind: .text, text: "Hello")
        let uCompact = Item(id: "u0#0", seq: 0, role: "user", kind: .text, text: "Old", beforeCompact: true)
        let uImg = Item(id: "uImg#0", seq: 2, role: "user", kind: .image, text: nil)
        let items = [uCompact, u1, uImg]

        // Eligible assistant message: "Edit" (not dimmed) + Rewind offered.
        let menu = MessageMenu()
        menu.rewind = { _, _, _ in }
        menu.rewindOffer = { Rewind.offer(assistantSession) }
        menu.editEligibility = { id in
            guard let it = items.first(where: { $0.id == id }) else { return nil }
            return RewindEditEligibility.evaluate(session: assistantSession, item: it, items: items)
        }
        let normalEdit = try #require(MessageActionBar.editAction(id: "u1#0", isUser: true, menu: menu, pending: false))
        #expect(normalEdit.title == String(localized: "Edit [Message Menu 051836]"))
        #expect(normalEdit.dimmed == false)
        #expect(MessageActionBar.rewinds(id: "u1#0", isUser: true, menu: menu) == true)
        #expect(MessageActionBar.count(id: "u1#0", isUser: true, menu: menu) == 6)

        // Boundary-blocked (before_compact): "Edit as new", no Rewind.
        let compactEdit = try #require(MessageActionBar.editAction(id: "u0#0", isUser: true, menu: menu, pending: false))
        #expect(compactEdit.title == String(localized: "Edit as new [Message Menu]"))
        #expect(MessageActionBar.rewinds(id: "u0#0", isUser: true, menu: menu) == false)

        // Image-only with edit_in_place: no Edit action, Rewind offered.
        #expect(MessageActionBar.editAction(id: "uImg#0", isUser: true, menu: menu, pending: false) == nil)
        #expect(MessageActionBar.rewinds(id: "uImg#0", isUser: true, menu: menu) == true)
        #expect(MessageActionBar.count(id: "uImg#0", isUser: true, menu: menu) == 5)

        // Transiently blocked (working): keeps "Edit" (dimmed) and never degrades to "Edit as new".
        menu.editEligibility = { id in
            guard let it = items.first(where: { $0.id == id }) else { return nil }
            return RewindEditEligibility.evaluate(session: workingSession, item: it, items: items)
        }
        let workingEdit = try #require(MessageActionBar.editAction(id: "u1#0", isUser: true, menu: menu, pending: false))
        #expect(workingEdit.title == String(localized: "Edit [Message Menu 051836]"))
        #expect(workingEdit.dimmed == true)

        // Unsupported legacy session: strictly "Edit as new" and no Rewind.
        menu.editEligibility = { id in
            guard let it = items.first(where: { $0.id == id }) else { return nil }
            return RewindEditEligibility.evaluate(session: legacySession, item: it, items: items)
        }
        let legacyEdit = try #require(MessageActionBar.editAction(id: "u1#0", isUser: true, menu: menu, pending: false))
        #expect(legacyEdit.title == String(localized: "Edit as new [Message Menu]"))
        #expect(MessageActionBar.rewinds(id: "u1#0", isUser: true, menu: menu) == false)

        // Read-only history view: hides Edit, Rewind, and Fork completely.
        menu.viewingHistory = { true }
        menu.editEligibility = { id in
            guard let it = items.first(where: { $0.id == id }) else { return nil }
            return RewindEditEligibility.evaluate(session: assistantSession, item: it, items: items)
        }
        #expect(MessageActionBar.editAction(id: "u1#0", isUser: true, menu: menu, pending: false) == nil)
        #expect(MessageActionBar.rewinds(id: "u1#0", isUser: true, menu: menu) == false)
    }

    // MARK: - Two-Phase In-Place Edit Flows

    @Test func cancelInlineEditSendsZeroRequestsAndKeepsComposerDraft() throws {
        let hub = FakeHub()
        let session = try decodeSession(#"""
        {
          "machine_id": "hub",
          "session_id": "conv-1",
          "assistant": true,
          "status": "idle",
          "state": "idle",
          "capabilities": { "read": true, "send": true, "rewind": true, "rewind_code": false, "edit_in_place": true }
        }
        """#)
        let items = [
            Item(id: "u1#0", seq: 1, role: "user", kind: .text, text: "Original prompt"),
            Item(id: "a1#0", seq: 2, role: "assistant", kind: .text, text: "Original answer"),
        ]
        let (model, key, store) = makeModel(with: hub, session: session, items: items)
        model.drafts[key] = "Unsent composer draft"

        let controller = ChatRewindEditController()
        let eligibility = RewindEditEligibility.evaluate(session: session, item: items[0], items: items)
        controller.beginEdit(key: key, item: items[0], items: items, session: session, store: store, eligibility: eligibility)
        #expect(controller.activeEdit?.draftText == "Original prompt")
        #expect(controller.activeEdit?.canSubmit == false, "unchanged text cannot submit")

        controller.type("Changed prompt", model: model)
        #expect(controller.activeEdit?.canSubmit == true)
        #expect(model.editDrafts[key] == ["u1#0": "Changed prompt"])
        controller.cancelEdit(model: model)

        #expect(controller.activeEdit == nil)
        #expect(model.editDrafts[key] == nil, "the next Edit starts from the message")
        #expect(hub.requests.isEmpty, "cancel must send zero network requests")
        #expect(model.drafts[key] == "Unsent composer draft", "bottom composer draft must stay untouched")
    }

    @Test func phase1RewindFailureRollsBackPreservesDraftAndNeverSendsMessages() async throws {
        let hub = FakeHub()
        hub.on("POST", "/api/v1/sessions/hub/conv-1/rewind") { _ in
            throw APIError(status: 409, message: "before compact", fields: ["code": "before_compact"])
        }
        let session = try decodeSession(#"""
        {
          "machine_id": "hub",
          "session_id": "conv-1",
          "assistant": true,
          "status": "idle",
          "state": "idle",
          "capabilities": { "read": true, "send": true, "rewind": true, "rewind_code": false, "edit_in_place": true }
        }
        """#)
        let items = [
            Item(id: "u1#0", seq: 1, role: "user", kind: .text, text: "First"),
            Item(id: "a1#0", seq: 2, role: "assistant", kind: .text, text: "Reply"),
            Item(id: "u2#0", seq: 3, role: "user", kind: .text, text: "Second"),
        ]
        let (model, key, store) = makeModel(with: hub, session: session, items: items)
        let controller = ChatRewindEditController()
        let eligibility = RewindEditEligibility.evaluate(session: session, item: items[0], items: items)
        controller.beginEdit(key: key, item: items[0], items: items, session: session, store: store, eligibility: eligibility)
        controller.type("First edited", model: model)

        await controller.submitEdit(model: model, items: items, currentHistory: store.history, currentTailID: items.last?.id)

        #expect(hub.sent("POST", "/api/v1/sessions/hub/conv-1/rewind").count == 1)
        #expect(hub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").isEmpty, "Phase 2 must not fire when Phase 1 fails")
        let edit = try #require(controller.activeEdit, "editor remains open on Phase 1 failure")
        #expect(edit.draftText == "First edited", "user draft must be preserved")
        #expect(model.editDrafts[key] == ["u1#0": "First edited"], "not sent: kept past this page too")
        #expect(edit.optimisticCutItemID == nil, "optimistic collapse must roll back")
        #expect(edit.submitting == false)
        #expect(edit.error != nil)
    }

    @Test func phase2SendFailureKeepsRetrySendBubbleAndRetriesOnlyMessagesWithoutRepeatingRewind() async throws {
        let hub = FakeHub()
        var sendAttempts = 0
        hub.on("POST", "/api/v1/sessions/hub/conv-1/rewind", json: #"{"prompt":"Plan Osaka","restore":"conversation","branch_id":"br_1","branch_group_id":"bg_1","history":"hist-2"}"#)
        hub.on("POST", "/api/v1/sessions/hub/conv-1/messages") { _ in
            sendAttempts += 1
            if sendAttempts == 1 {
                throw APIError(status: 500, message: "temporary hub error")
            }
            return Data(#"{"delivered":"sent"}"#.utf8)
        }
        hub.on("GET", "/api/v1/sessions/hub/conv-1/items", json: #"""
        {
          "items": [
            {
              "id": "u1_v2#0",
              "seq": 2,
              "role": "user",
              "kind": "text",
              "text": "Plan Kyoto",
              "branch_group": {
                "group_id": "bg_1",
                "anchor_item_id": "",
                "current_index": 2,
                "total": 2,
                "versions": [
                  { "branch_id": "br_1", "version_index": 1, "kind": "edit", "preview": "Plan Osaka", "item_count": 2 },
                  { "version_index": 2, "current": true, "item_id": "u1_v2#0", "preview": "Plan Kyoto" }
                ]
              }
            }
          ],
          "has_more": false,
          "history": "hist-2",
          "to_seq": 2
        }
        """#)

        let session = try decodeSession(#"""
        {
          "machine_id": "hub",
          "session_id": "conv-1",
          "assistant": true,
          "status": "idle",
          "state": "idle",
          "capabilities": { "read": true, "send": true, "rewind": true, "rewind_code": false, "edit_in_place": true }
        }
        """#)
        let items = [
            Item(id: "u1#0", seq: 1, role: "user", kind: .text, text: "Plan Osaka"),
            Item(id: "a1#0", seq: 2, role: "assistant", kind: .text, text: "Osaka itinerary"),
        ]
        let (model, key, store) = makeModel(with: hub, session: session, items: items)
        let controller = ChatRewindEditController()
        let eligibility = RewindEditEligibility.evaluate(session: session, item: items[0], items: items)
        controller.beginEdit(key: key, item: items[0], items: items, session: session, store: store, eligibility: eligibility)
        controller.type("Plan Kyoto", model: model)

        await controller.submitEdit(model: model, items: items, currentHistory: store.history, currentTailID: items.last?.id)

        // Phase 1 succeeded once with reason="edit"; Phase 2 attempted once and left a failed PendingMessage carrying edit_group_id.
        let rewinds = hub.sent("POST", "/api/v1/sessions/hub/conv-1/rewind")
        #expect(rewinds.count == 1)
        let firstRewind = try #require(rewinds.first)
        let rewindData = try #require(firstRewind.body)
        let rewindBody = try #require(try JSONSerialization.jsonObject(with: rewindData) as? [String: Any])
        #expect(rewindBody["target_item_id"] as? String == "u1#0")
        #expect(rewindBody["expected_history"] as? String == "hist-1")
        #expect(rewindBody["reason"] as? String == "edit")
        #expect(rewindBody["restore"] as? String == "conversation")

        let failedMsg = try #require(store.pending.first)
        #expect(failedMsg.state == .failed)
        #expect(failedMsg.editGroupID == "bg_1")
        #expect(failedMsg.text == "Plan Kyoto")
        #expect(model.editDrafts[key] == nil, "sent: the bubble has the words now")

        // Retry send must retry ONLY /messages with the exact same edit_group_id, NEVER calling /rewind again.
        model.retry(key, failedMsg)
        for _ in 0..<50 where hub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").count < 2 {
            try await Task.sleep(for: .milliseconds(20))
        }
        #expect(hub.sent("POST", "/api/v1/sessions/hub/conv-1/rewind").count == 1, "Retry send must never repeat rewind")
        let sends = hub.sent("POST", "/api/v1/sessions/hub/conv-1/messages")
        #expect(sends.count == 2)
        let secondSend = try #require(sends.count >= 2 ? sends[1] : nil)
        let retryData = try #require(secondSend.body)
        let retryBody = try #require(try JSONSerialization.jsonObject(with: retryData) as? [String: Any])
        #expect(retryBody["edit_group_id"] as? String == "bg_1")
        #expect(retryBody["clear_draft"] == nil, "assistant session sends immediately without terminal clear_draft")
    }

    @Test func liveTranscriptChangeRequiresConfirmationAndLivePushPreservesBranchGroup() async throws {
        let hub = FakeHub()
        let session = try decodeSession(#"""
        {
          "machine_id": "hub",
          "session_id": "conv-1",
          "assistant": true,
          "status": "idle",
          "state": "idle",
          "capabilities": { "read": true, "send": true, "rewind": true, "rewind_code": false, "edit_in_place": true }
        }
        """#)
        let bg = BranchGroup(
            groupID: "bg_live",
            anchorItemID: "a1#0",
            currentIndex: 2,
            total: 2,
            versions: [
                BranchVersion(branchID: "br_1", versionIndex: 1, kind: "edit", preview: "v1"),
                BranchVersion(versionIndex: 2, current: true, itemID: "u2#0", preview: "v2"),
            ]
        )
        let u1 = Item(id: "u1#0", seq: 1, role: "user", kind: .text, text: "Hi")
        let a1 = Item(id: "a1#0", seq: 2, role: "assistant", kind: .text, text: "Hello")
        let u2 = Item(id: "u2#0", seq: 3, role: "user", kind: .text, text: "v2", branchGroup: bg)
        let (model, key, store) = makeModel(with: hub, session: session, items: [u1, a1, u2])

        // Simulate a live WS push replacing u2 without branch_group: ChatStore preserves branch_group in its overlay.
        let pushedU2 = Item(id: "u2#0", seq: 3, role: "user", kind: .text, text: "v2", branchGroup: nil)
        store.apply([pushedU2], span: ItemSpan(history: "hist-1", from: 2, to: 3))
        #expect(store.itemsWithBranchGroups.first(where: { $0.id == "u2#0" })?.branchGroup == bg)

        // Start editing u1, then simulate a new message arriving before submit.
        let controller = ChatRewindEditController()
        let eligibility = RewindEditEligibility.evaluate(session: session, item: u1, items: store.itemsWithBranchGroups)
        controller.beginEdit(key: key, item: u1, items: store.itemsWithBranchGroups, session: session, store: store, eligibility: eligibility)
        controller.activeEdit?.draftText = "Hi edited"
        controller.noteTranscriptChanged(history: "hist-1", tailID: "a2#0")
        #expect(controller.activeEdit?.branchChanged == true)
    }

    @Test func editablePayloadPreservesQuotesAttachedImageNoteAndReuseID() {
        let quote = ContextRef.quote("Earlier answer", from: "Persona", msg: "a1#0")
        let raw = ContextRef.message([quote], body: "Describe this\n<attached_images>\n/tmp/pic.jpg\n</attached_images>")
        let textItem = Item(id: "u2#0", seq: 3, role: "user", kind: .text, text: raw)
        let imgItem = Item(id: "u2#1", seq: 3, role: "user", kind: .image, text: nil)
        let payload = ChatRewindEditController.EditablePayload.prepare(
            item: textItem,
            items: [textItem, imgItem],
            canReuseImages: true
        )
        #expect(payload.editableText == "Describe this")
        #expect(payload.quotes.count == 1)
        #expect(payload.hasImages == true)
        #expect(payload.reuseImagesFromItemID == "u2#0")

        let rebuilt = payload.buildWireText("Describe this in detail")
        #expect(rebuilt.contains("Describe this in detail"))
        #expect(rebuilt.contains("<attached_images>"))
        #expect(rebuilt.contains("Earlier answer"))
    }

    @Test func historyBranchLazyFetchCacheErrorRetryAndArchivedJump() async throws {
        let hub = FakeHub()
        var branchFetches = 0
        hub.on("GET", "/api/v1/assistant/conversations/hub/conv-1/branches/node%3Abr_1") { _ in
            branchFetches += 1
            if branchFetches == 1 {
                throw APIError(status: 500, message: "backend unavailable")
            }
            return Data(#"""
            {
              "branch_id": "node:br_1",
              "group_id": "bg_1",
              "anchor_item_id": "a1#0",
              "replaced_item_id": "u2_v1#0",
              "superseded_by_item_id": "u2_v2#0",
              "version_index": 1,
              "kind": "edit",
              "source": "node",
              "read_only": true,
              "partial": true,
              "item_count": 2,
              "items": [
                { "id": "u2_v1#0", "seq": 3, "role": "user", "kind": "text", "text": "Old prompt" },
                { "id": "a2_v1#0", "seq": 4, "role": "assistant", "kind": "text", "text": "Old reply" }
              ],
              "feed": []
            }
            """#.utf8)
        }
        // The item id as `APIClient.fullItem` puts it in the path, percent-encoded (#21178): `#` would start a fragment.
        hub.on("GET", "/api/v1/sessions/hub/conv-1/items/u2_v1%230/full", json: #"""
        {
          "id": "u2_v1#0",
          "seq": 3,
          "role": "user",
          "kind": "text",
          "text": "Old prompt",
          "branch_ref": { "branch_id": "node:br_1", "group_id": "bg_1", "version_index": 1, "total": 2 }
        }
        """#)

        let session = try decodeSession(#"""
        {
          "machine_id": "hub",
          "session_id": "conv-1",
          "assistant": true,
          "status": "idle",
          "state": "idle",
          "capabilities": { "read": true, "send": true, "rewind": true, "rewind_code": false, "edit_in_place": true }
        }
        """#)
        let group = BranchGroup(
            groupID: "bg_1",
            anchorItemID: "a1#0",
            currentIndex: 2,
            total: 2,
            versions: [
                BranchVersion(branchID: "node:br_1", versionIndex: 1, kind: "edit", preview: "Old prompt"),
                BranchVersion(versionIndex: 2, current: true, itemID: "u2_v2#0", preview: "New prompt"),
            ]
        )
        let items = [
            Item(id: "u1#0", seq: 1, role: "user", kind: .text, text: "Start"),
            Item(id: "a1#0", seq: 2, role: "assistant", kind: .text, text: "Ready"),
            Item(id: "u2_v2#0", seq: 5, role: "user", kind: .text, text: "New prompt", branchGroup: group),
            Item(id: "a2_v2#0", seq: 6, role: "assistant", kind: .text, text: "New reply"),
        ]
        let (model, key, store) = makeModel(with: hub, session: session, items: items)
        model.drafts[key] = "Keep my draft"

        let controller = ChatRewindEditController()
        let sel = BranchSelection(groupID: "bg_1", branchID: "node:br_1")

        // First fetch fails -> records error.
        controller.useBranchSession(key)
        let firstOK = await controller.loadBranch(sel, key: key, model: model)
        #expect(firstOK == false)
        controller.selectedBranch = sel

        // Retry succeeds -> populates read-only projection.
        let secondOK = await controller.loadBranch(sel, key: key, model: model)
        #expect(secondOK == true)
        let proj = controller.projection(activeItems: store.itemsWithBranchGroups, activeFeed: [], tailBranches: [], key: key)
        #expect(proj.viewingHistory == true)
        #expect(proj.composerReadOnly == true)
        #expect(proj.visibleItemIDs == ["u1#0", "a1#0", "u2_v1#0", "a2_v1#0"])
        #expect(proj.activePayload?.partial == true)
        #expect(proj.switchers["u2_v1#0"]?.currentIndex == 1)
        #expect(proj.switchers["u2_v1#0"]?.canNext == true)

        // Return to current preserves composer draft.
        controller.returnToCurrent()
        #expect(controller.viewingHistory == false)
        #expect(model.drafts[key] == "Keep my draft")

        // Re-opening uses cache without another HTTP request.
        controller.openBranch(sel, key: key, model: model)
        #expect(branchFetches == 2)

        // Archived item deep-link fallback resolves branch_ref and sets archived notice. A message being edited gives way to it,
        // and its words are there at the next Edit.
        controller.returnToCurrent()
        let shown = store.itemsWithBranchGroups, first = try #require(shown.first)
        let eligibility = RewindEditEligibility.evaluate(session: session, item: first, items: shown)
        controller.beginEdit(key: key, item: first, items: shown, session: session, store: store, eligibility: eligibility)
        controller.type("Half an edit", model: model)
        let jumped = await controller.openArchivedItemIfFound(key: key, itemID: "u2_v1#0", model: model)
        #expect(jumped == true)
        #expect(controller.selectedBranch == sel)
        #expect(controller.archivedNotice != nil)
        #expect(controller.activeEdit == nil)
        controller.returnToCurrent()
        controller.beginEdit(key: key, item: first, items: shown, session: session, store: store, eligibility: eligibility,
                             draft: model.editDrafts[key]?[first.id])
        #expect(controller.activeEdit?.draftText == "Half an edit")
    }

    /// The words of an edit are the app's, not its page's: they are there for a chat built again, in the app started again too,
    /// each message's its own, and gone with the text back as it was.
    @Test func theWordsOfAnEditOutliveItsPage() async throws {
        let session = try decodeSession(#"""
        {
          "machine_id": "hub",
          "session_id": "conv-1",
          "assistant": true,
          "status": "idle",
          "state": "idle",
          "capabilities": { "read": true, "send": true, "rewind": true, "rewind_code": false, "edit_in_place": true }
        }
        """#)
        let items = [
            Item(id: "u1#0", seq: 1, role: "user", kind: .text, text: "First"),
            Item(id: "a1#0", seq: 2, role: "assistant", kind: .text, text: "Reply"),
            Item(id: "u2#0", seq: 3, role: "user", kind: .text, text: "Second"),
        ]
        let (model, key, store) = makeModel(with: FakeHub(), session: session, items: items)
        func edit(_ item: Item) -> ChatRewindEditController {
            let controller = ChatRewindEditController()
            controller.beginEdit(key: key, item: item, items: items, session: session, store: store,
                                 eligibility: RewindEditEligibility.evaluate(session: session, item: item, items: items),
                                 draft: model.editDrafts[key]?[item.id], model: model)
            return controller
        }
        edit(items[0]).type("First, half", model: model)
        let again = edit(items[0])
        #expect(again.activeEdit?.draftText == "First, half")
        #expect(again.activeEdit?.canSubmit == true)
        #expect(edit(items[2]).activeEdit?.draftText == "Second")

        for _ in 0..<200 where AppModel.savedEditDrafts(in: model.stateFolder).isEmpty { try await Task.sleep(for: .milliseconds(20)) }
        let next = AppModel(stateFolder: model.stateFolder, readHubRegistry: { .registry(HubRegistry()) })
        #expect(next.editDrafts == [key: ["u1#0": "First, half"]])

        again.type("First", model: model)
        #expect(model.editDrafts.isEmpty)
    }

    @Test func terminalClaudeAgentNeedsSettleWhileAssistantAndCodexDoNot() throws {
        let claudeTerm = try decodeSession(#"{"machine_id":"m","session_id":"s1","agent":"claude","status":"idle","state":"idle"}"#)
        let assistant = try decodeSession(#"{"machine_id":"hub","session_id":"c1","assistant":true,"agent":"claude","status":"idle","state":"idle"}"#)
        let codex = try decodeSession(#"{"machine_id":"m","session_id":"s2","agent":"codex","source_kind":"codex_app_server","status":"idle","state":"idle"}"#)
        let agy = try decodeSession(#"{"machine_id":"m","session_id":"s3","agent":"agy","source_kind":"runtime","status":"idle","state":"idle"}"#)

        #expect(RewindEditEligibility.needsTerminalDraftSettle(claudeTerm) == true)
        #expect(RewindEditEligibility.needsTerminalDraftSettle(assistant) == false)
        #expect(RewindEditEligibility.needsTerminalDraftSettle(codex) == false)
        #expect(RewindEditEligibility.needsTerminalDraftSettle(agy) == false)
    }

    @Test func loadInitialPreservesTailBranchesAndBranchGroupsAcrossHistoryReset() async throws {
        let hub = FakeHub()
        hub.on("GET", "/api/v1/sessions/hub/conv-1/items", json: #"""
        {
          "items": [
            { "id": "u1#0", "seq": 1, "role": "user", "kind": "text", "text": "Hi" },
            { "id": "a1#0", "seq": 2, "role": "assistant", "kind": "text", "text": "Hello" }
          ],
          "history": "hist-2",
          "has_more": false,
          "tail_branches": [
            {
              "branch_id": "br_tail_1",
              "group_id": "bg_tail_1",
              "anchor_item_id": "a1#0",
              "kind": "rewind",
              "preview": "Plan Osaka",
              "item_count": 3,
              "source": "hub"
            }
          ]
        }
        """#)
        let session = try decodeSession(#"""
        {
          "machine_id": "hub",
          "session_id": "conv-1",
          "assistant": true,
          "status": "idle",
          "state": "idle",
          "capabilities": { "read": true, "send": true, "rewind": true, "rewind_code": false, "edit_in_place": true }
        }
        """#)
        let initialItems = [
            Item(id: "u1#0", seq: 1, role: "user", kind: .text, text: "Hi"),
            Item(id: "a1#0", seq: 2, role: "assistant", kind: .text, text: "Hello"),
            Item(id: "u2#0", seq: 3, role: "user", kind: .text, text: "Plan Osaka"),
        ]
        let (model, key, store) = makeModel(with: hub, session: session, items: initialItems, history: "hist-1")

        // History changes from hist-1 -> hist-2 (triggers store.reset()); tail_branches must survive!
        await model.loadInitial(key)
        #expect(store.history == "hist-2")
        #expect(store.items.count == 2)
        #expect(store.tailBranches.count == 1)
        #expect(store.tailBranches.first?.branchID == "br_tail_1")
    }

    // MARK: - Two navigation layers editing the same message share one draft (#iPad machine page)

    private static let editSessionJSON = #"""
    {
      "machine_id": "hub",
      "session_id": "conv-1",
      "assistant": true,
      "status": "idle",
      "state": "idle",
      "capabilities": { "read": true, "send": true, "rewind": true, "rewind_code": false, "edit_in_place": true }
    }
    """#

    private func editItems() -> [Item] {
        [
            Item(id: "u1#0", seq: 1, role: "user", kind: .text, text: "First"),
            Item(id: "a1#0", seq: 2, role: "assistant", kind: .text, text: "Reply"),
        ]
    }

    /// Model with Phase 1/2 wired: rewind succeeds and messages either succeed or fail on the first attempt.
    private func sendingEditModel(messagesFailOnce: Bool = false) async throws -> (AppModel, SessionKey, ChatStore, FakeHub) {
        let hub = FakeHub()
        hub.on("POST", "/api/v1/sessions/hub/conv-1/rewind", json: #"{"prompt":"First","restore":"conversation","branch_id":"br_1","branch_group_id":"bg_1","history":"hist-2"}"#)
        var sends = 0
        hub.on("POST", "/api/v1/sessions/hub/conv-1/messages") { _ in
            sends += 1
            if messagesFailOnce, sends == 1 { throw APIError(status: 500, message: "temporary hub error") }
            return Data(#"{"delivered":"sent"}"#.utf8)
        }
        let session = try decodeSession(Self.editSessionJSON)
        let (model, key, store) = makeModel(with: hub, session: session, items: editItems())
        return (model, key, store, hub)
    }

    private func sentTexts(_ hub: FakeHub, _ key: SessionKey) -> [String] {
        hub.sent("POST", "/api/v1/sessions/\(key.machineID)/\(key.sessionID)/messages").compactMap { req in
            guard let body = req.body,
                  let obj = try? JSONSerialization.jsonObject(with: body) as? [String: Any],
                  let text = obj["text"] as? String else { return nil }
            return text
        }
    }

    private func beginEdit(_ controller: ChatRewindEditController, key: SessionKey, item: Item,
                           session: Session, store: ChatStore, model: AppModel, draft: String? = nil) {
        let eligibility = RewindEditEligibility.evaluate(session: session, item: item, items: store.itemsWithBranchGroups)
        controller.beginEdit(key: key, item: item, items: store.itemsWithBranchGroups, session: session,
                             store: store, eligibility: eligibility, draft: draft ?? model.editDrafts[key]?[item.id],
                             model: model)
    }

    /// The first layer's editor still holds the old words while the pushed layer updated the shared draft: sending from
    /// the old layer must send the newer words, and clearing must not remove the version another editor wrote.
    @Test func twoPagesSameMessageSendLatestDraftAndOnlyClaimThatVersion() async throws {
        let (model, key, store, hub) = try await sendingEditModel()
        let session = try decodeSession(Self.editSessionJSON)
        let item = try #require(editItems().first)
        let first = ChatRewindEditController()
        beginEdit(first, key: key, item: item, session: session, store: store, model: model)
        first.type("First half", model: model)

        // The same message opened again in the pushed page: it starts from the shared draft and appends.
        let second = ChatRewindEditController()
        beginEdit(second, key: key, item: item, session: session, store: store, model: model)
        second.type("First half and more", model: model)
        #expect(first.activeEdit?.draftText == "First half", "the old layer keeps its own text until it reads the draft")

        await first.submitEdit(model: model, items: store.itemsWithBranchGroups,
                               currentHistory: store.history, currentTailID: store.items.last?.id)

        #expect(sentTexts(hub, key) == ["First half and more"], "the stale layer must send the newer shared words")
        #expect(model.editDrafts[key] == nil, "the version sent was the shared one, so its draft is claimed")
    }

    /// If another layer updates the draft while Phase 1 is in flight, this send claims only the version it bound to.
    @Test func submitDoesNotClearADraftNewerThanTheSentVersion() async throws {
        let hub = FakeHub()
        let session = try decodeSession(Self.editSessionJSON)
        let items = editItems()
        let (model, key, store) = makeModel(with: hub, session: session, items: items)
        hub.onAsync("POST", "/api/v1/sessions/hub/conv-1/rewind") { [model, key] _ in
            // Another layer keeps editing after this editor started its rewind.
            model.keepEditDraft("Newer while rewinding", of: "u1#0", in: key)
            return Data(#"{"prompt":"First","restore":"conversation","branch_id":"br_1","branch_group_id":"bg_1"}"#.utf8)
        }
        hub.on("POST", "/api/v1/sessions/hub/conv-1/messages", json: #"{"delivered":"sent"}"#)

        let item = try #require(items.first)
        let controller = ChatRewindEditController()
        beginEdit(controller, key: key, item: item, session: session, store: store, model: model)
        controller.type("First half", model: model)
        // Another editor's words are already there before submit starts.
        model.keepEditDraft("First half and more", of: "u1#0", in: key)

        await controller.submitEdit(model: model, items: items, currentHistory: store.history, currentTailID: items.last?.id)

        #expect(sentTexts(hub, key) == ["First half and more"])
        #expect(model.editDrafts[key]?["u1#0"] == "Newer while rewinding",
                "a draft newer than the sent version belongs to the other editor and must survive")
    }

    /// Phase 2 failure leaves the replacement bubble with the latest words; Retry resends them without rewinding again.
    @Test func staleEditorRetryKeepsTheLatestDraftAndDoesNotRewindAgain() async throws {
        let (model, key, store, hub) = try await sendingEditModel(messagesFailOnce: true)
        let session = try decodeSession(Self.editSessionJSON)
        let item = try #require(editItems().first)
        let first = ChatRewindEditController()
        beginEdit(first, key: key, item: item, session: session, store: store, model: model)
        first.type("First half", model: model)
        let second = ChatRewindEditController()
        beginEdit(second, key: key, item: item, session: session, store: store, model: model)
        second.type("First half and more", model: model)

        await first.submitEdit(model: model, items: store.itemsWithBranchGroups,
                               currentHistory: store.history, currentTailID: store.items.last?.id)

        let failed = try #require(store.pending.first)
        #expect(failed.state == .failed)
        #expect(failed.text == "First half and more", "the retry bubble must carry the newer words, not the stale layer's")
        #expect(hub.sent("POST", "/api/v1/sessions/hub/conv-1/rewind").count == 1)

        model.retry(key, failed)
        for _ in 0..<50 where hub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").count < 2 {
            try await Task.sleep(for: .milliseconds(20))
        }
        #expect(sentTexts(hub, key) == ["First half and more", "First half and more"])
        #expect(hub.sent("POST", "/api/v1/sessions/hub/conv-1/rewind").count == 1, "retry sends only /messages")
    }

    /// Canceling the old layer must not erase the newer draft the pushed layer is still editing.
    @Test func cancelOfAStaleEditorKeepsTheNewerDraft() async throws {
        let session = try decodeSession(Self.editSessionJSON)
        let (model, key, store) = makeModel(with: FakeHub(), session: session, items: editItems())
        let item = try #require(editItems().first)
        let first = ChatRewindEditController()
        beginEdit(first, key: key, item: item, session: session, store: store, model: model)
        first.type("First half", model: model)
        let second = ChatRewindEditController()
        beginEdit(second, key: key, item: item, session: session, store: store, model: model)
        second.type("First half and more", model: model)

        first.cancelEdit(model: model)
        #expect(model.editDrafts[key]?["u1#0"] == "First half and more", "the stale editor's cancel must not claim the newer draft")
        second.cancelEdit(model: model)
        #expect(model.editDrafts[key] == nil)
    }

    /// Another layer reverts the message to its original text, removing the shared entry: the stale layer must
    /// reconcile to the original too and have nothing to send (nil means "back to the message", not "unknown").
    @Test func revertToOriginalInAnotherLayerResetsTheStaleEditor() async throws {
        let session = try decodeSession(Self.editSessionJSON)
        let (model, key, store) = makeModel(with: FakeHub(), session: session, items: editItems())
        let item = try #require(editItems().first)
        let first = ChatRewindEditController()
        beginEdit(first, key: key, item: item, session: session, store: store, model: model)
        first.type("First half", model: model)
        let second = ChatRewindEditController()
        beginEdit(second, key: key, item: item, session: session, store: store, model: model)
        second.type("First", model: model) // equals the original: the shared draft is removed
        #expect(model.editDrafts[key] == nil)

        first.syncDraftFromModel(model)
        #expect(first.activeEdit?.draftText == "First")
        #expect(first.activeEdit?.canSubmit == false, "the stale layer must not send text the other layer reverted")
    }

    /// A newer draft that ends at the same text as the sent version is still a different revision and must survive:
    /// text equality alone cannot tell the sent version from a later write.
    @Test func aSameTextWriteDuringRewindIsANewerRevisionAndSurvives() async throws {
        let hub = FakeHub()
        let session = try decodeSession(Self.editSessionJSON)
        let items = editItems()
        let (model, key, store) = makeModel(with: hub, session: session, items: items)
        hub.onAsync("POST", "/api/v1/sessions/hub/conv-1/rewind") { [model, key] _ in
            // Another layer edits through an intermediate value and lands back on the sent text while rewind is in flight.
            model.keepEditDraft("Changed mid-rewind", of: "u1#0", in: key)
            model.keepEditDraft("First half", of: "u1#0", in: key)
            return Data(#"{"prompt":"First","restore":"conversation","branch_id":"br_1","branch_group_id":"bg_1"}"#.utf8)
        }
        hub.on("POST", "/api/v1/sessions/hub/conv-1/messages", json: #"{"delivered":"sent"}"#)

        let item = try #require(items.first)
        let controller = ChatRewindEditController()
        beginEdit(controller, key: key, item: item, session: session, store: store, model: model)
        controller.type("First half", model: model)

        await controller.submitEdit(model: model, items: items, currentHistory: store.history, currentTailID: items.last?.id)

        #expect(sentTexts(hub, key) == ["First half"])
        #expect(model.editDrafts[key]?["u1#0"] == "First half", "the later revision is not the one this submit claimed")
    }

    /// Deleting and rewriting the same message mints a fresh global revision: an old submit that held the first token
    /// must not clear the rewritten draft even though the text is identical.
    @Test func revisionIsNeverReusedAfterDeleteAndRewriteDuringRewind() async throws {
        let hub = FakeHub()
        let session = try decodeSession(Self.editSessionJSON)
        let items = editItems()
        let (model, key, store) = makeModel(with: hub, session: session, items: items)
        hub.onAsync("POST", "/api/v1/sessions/hub/conv-1/rewind") { [model, key] _ in
            // Another layer reverts (removing the entry) and then rewrites the same text while rewind is in flight.
            model.keepEditDraft(nil, of: "u1#0", in: key)
            model.keepEditDraft("First half", of: "u1#0", in: key)
            return Data(#"{"prompt":"First","restore":"conversation","branch_id":"br_1","branch_group_id":"bg_1"}"#.utf8)
        }
        hub.on("POST", "/api/v1/sessions/hub/conv-1/messages", json: #"{"delivered":"sent"}"#)

        let item = try #require(items.first)
        let controller = ChatRewindEditController()
        beginEdit(controller, key: key, item: item, session: session, store: store, model: model)
        controller.type("First half", model: model)

        await controller.submitEdit(model: model, items: items, currentHistory: store.history, currentTailID: items.last?.id)

        #expect(sentTexts(hub, key) == ["First half"])
        #expect(model.editDrafts[key]?["u1#0"] == "First half", "the rewritten revision is not the old submit's token")
    }

    /// The editor holds its own token: another layer's A→B→A write must not be deleted when the stale layer cancels.
    @Test func cancelUsesHeldRevisionNotTheSharedOne() {
        let session = try! decodeSession(Self.editSessionJSON)
        let (model, key, store) = makeModel(with: FakeHub(), session: session, items: editItems())
        let item = try! #require(editItems().first)
        let first = ChatRewindEditController()
        beginEdit(first, key: key, item: item, session: session, store: store, model: model)
        first.type("A", model: model)
        let second = ChatRewindEditController()
        beginEdit(second, key: key, item: item, session: session, store: store, model: model)
        second.type("B", model: model)
        second.type("A", model: model) // A→B→A: newest revision, same text as the old layer's token

        first.cancelEdit(model: model)
        #expect(model.editDrafts[key]?["u1#0"] == "A", "cancel with the old held token must not claim the newer ABA draft")
        second.cancelEdit(model: model)
        #expect(model.editDrafts[key] == nil)
    }

    /// A retained page that re-syncs before typing adopts the new text and token; its first keystroke then builds on the
    /// new draft instead of overwriting it with stale text.
    @Test func syncAdoptsSharedRevisionAndTypingBuildsOnIt() {
        let session = try! decodeSession(Self.editSessionJSON)
        let (model, key, store) = makeModel(with: FakeHub(), session: session, items: editItems())
        let item = try! #require(editItems().first)
        let retained = ChatRewindEditController()
        beginEdit(retained, key: key, item: item, session: session, store: store, model: model)
        retained.type("A", model: model)
        let pushed = ChatRewindEditController()
        beginEdit(pushed, key: key, item: item, session: session, store: store, model: model)
        pushed.type("B", model: model)

        #expect(retained.syncDraftFromModel(model) == true)
        #expect(retained.activeEdit?.draftText == "B")

        retained.type("B!", model: model)
        #expect(model.editDrafts[key]?["u1#0"] == "B!", "typing after sync extends the new draft, not the stale one")
    }

    // MARK: - Signing out of hubs clears edit drafts (#iPad machine page)

    private func pairedDraftModel(folder: URL? = nil, groups: [String] = [""]) throws -> (AppModel, URL) {
        let dir = folder ?? FileManager.default.temporaryDirectory.appending(path: "edit-drafts-\(UUID().uuidString)")
        let hubs = groups.enumerated().map { index, group in
            let url = URL(string: "https://hub-\(index).invalid")!
            return PairedHub(config: ServerConfig(url: url, token: "fixture-\(index)"), group: group)
        }
        let defaults = try #require(UserDefaults(suiteName: dir.lastPathComponent))
        let model = AppModel(stateFolder: dir, readHubRegistry: { .registry(HubRegistry(hubs: hubs)) },
                             hubSelectionDefaults: defaults)
        model.saveRegistryForTests = { _ in }
        return (model, dir)
    }

    /// Disconnecting one group removes only that group's drafts; the other group's stay in memory and on disk.
    @Test func removingOneGroupKeepsTheOtherGroupsEditDrafts() async throws {
        let (model, folder) = try pairedDraftModel(groups: ["", "second"])
        let firstKey = SessionKey(group: "", machineID: "m1", sessionID: "s1")
        let secondKey = SessionKey(group: "second", machineID: "m2", sessionID: "s2")
        model.editDrafts[firstKey] = ["u1#0": "keep me"]
        model.editDrafts[secondKey] = ["u2#0": "forget me"]
        #expect(model.links.count == 2)

        model.removeGroup("second")

        #expect(model.editDrafts[firstKey]?["u1#0"] == "keep me")
        #expect(model.editDrafts[secondKey] == nil)
        for _ in 0..<200 where AppModel.savedEditDrafts(in: folder)[firstKey]?["u1#0"] != "keep me" {
            try await Task.sleep(for: .milliseconds(20))
        }
        await CacheWrites.drain()
        let disk = AppModel.savedEditDrafts(in: folder)
        #expect(disk[firstKey]?["u1#0"] == "keep me")
        #expect(disk[secondKey] == nil)
    }

    /// Disconnect All Hubs (`unpair`) clears edit drafts; after restart a newly paired first hub reuses the default
    /// group and the same machine/session/message ids and must not read the old hub's words.
    @Test func unpairClearsEditDraftsAndRepairSameKeyDoesNotRestore() async throws {
        let (model, folder) = try pairedDraftModel(groups: [""])
        let key = SessionKey(machineID: "hub", sessionID: "conv-1")
        model.editDrafts[key] = ["u1#0": "old hub words"]
        model.drafts[key] = "old composer words"

        // The debounced save of those words may still be pending when Disconnect runs.
        model.unpair()
        try await Task.sleep(for: .milliseconds(1200))
        await CacheWrites.drain()

        #expect(model.editDrafts.isEmpty)
        #expect(model.drafts.isEmpty)
        #expect(AppModel.savedEditDrafts(in: folder).isEmpty)
        #expect(AppModel.savedDrafts(in: folder).isEmpty)

        // Restart: the folder is the same, and the next hub takes the default group again.
        let (next, _) = try pairedDraftModel(folder: folder, groups: [""])
        #expect(next.editDrafts.isEmpty)
        #expect(next.drafts.isEmpty)

        let session = try decodeSession(Self.editSessionJSON)
        let hub = FakeHub()
        next.apiForTests = hub.client
        next.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        next.landPendingSessions()
        let store = next.chat(session.key)
        store.replace(with: editItems(), hasMore: false, span: ItemSpan(history: "hist-1", from: nil, to: 2))
        let controller = ChatRewindEditController()
        beginEdit(controller, key: session.key, item: store.items[0], session: session, store: store, model: next)
        #expect(controller.activeEdit?.draftText == "First", "same ids on the new hub start from its message")
    }

    /// A save already queued before `unpair` is removed in write order and cannot bring the draft file back.
    @Test func aSaveQueuedBeforeUnpairIsDeletedInWriteOrder() async throws {
        let (model, folder) = try pairedDraftModel(groups: [""])
        let file = folder.appending(path: "edit-drafts.json")
        CacheWrites.enqueue { StateCache.saveNow("edit-drafts", ["stale": "x"], in: folder) }
        model.unpair()
        await CacheWrites.drain()
        #expect(!FileManager.default.fileExists(atPath: file.path), "the queued write must be deleted in order")
    }

    /// Draft files are deleted synchronously before `unpair` returns: an immediate cold start with a newly paired hub
    /// (no debounce sleep, no queue drain) must not read the old hub's drafts.
    @Test func unpairDeletesDraftFilesBeforeReturnSoImmediateColdStartIsClean() async throws {
        let (model, folder) = try pairedDraftModel(groups: [""])
        let key = SessionKey(machineID: "hub", sessionID: "conv-1")
        model.editDrafts[key] = ["u1#0": "old hub words"]
        model.drafts[key] = "old composer words"
        for _ in 0..<200 where AppModel.savedEditDrafts(in: folder)[key]?["u1#0"] != "old hub words" {
            try await Task.sleep(for: .milliseconds(20))
        }
        #expect(AppModel.savedEditDrafts(in: folder)[key]?["u1#0"] == "old hub words", "the draft reached disk before sign-out")

        model.unpair() // synchronous delete of both files happens inside

        #expect(!FileManager.default.fileExists(atPath: folder.appending(path: "edit-drafts.json").path))
        #expect(!FileManager.default.fileExists(atPath: folder.appending(path: "drafts.json").path))

        let (next, _) = try pairedDraftModel(folder: folder, groups: [""])
        #expect(next.editDrafts.isEmpty)
        #expect(next.drafts.isEmpty)
    }

    /// A Phase 1 response arriving after `unpair` is discarded even when a fresh hub has already taken the default
    /// group and the same session ids: no replacement bubble and no `/messages` request reaches the new pairing.
    @Test func lateRewindAfterUnpairIsDroppedWithoutReplacement() async throws {
        let (model, folder) = try pairedDraftModel(groups: [""])
        model.saveRegistryForTests = { _ in }
        let session = try decodeSession(Self.editSessionJSON)
        let oldHub = FakeHub(url: "https://old-hub.invalid")
        model.apiForTests = oldHub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let key = session.key
        let store = model.chat(key)
        store.replace(with: editItems(), hasMore: false, span: ItemSpan(history: "hist-1", from: nil, to: 2))

        var releaseRewind: (() -> Void)?
        oldHub.onAsync("POST", "/api/v1/sessions/hub/conv-1/rewind") { _ in
            await withCheckedContinuation { continuation in
                releaseRewind = { continuation.resume(returning: Data(#"{"branch_group_id":"bg_1"}"#.utf8)) }
            }
        }

        let item = try #require(store.items.first)
        let controller = ChatRewindEditController()
        beginEdit(controller, key: key, item: item, session: session, store: store, model: model)
        controller.type("First half", model: model)
        let task = Task {
            await controller.submitEdit(model: model, items: store.itemsWithBranchGroups,
                                        currentHistory: store.history, currentTailID: store.items.last?.id)
        }
        for _ in 0..<100 where oldHub.sent("POST", "/api/v1/sessions/hub/conv-1/rewind").isEmpty {
            try await Task.sleep(for: .milliseconds(20))
        }
        #expect(!oldHub.sent("POST", "/api/v1/sessions/hub/conv-1/rewind").isEmpty)

        model.unpair()

        // A fresh hub takes the default group again and its session list lands with the same ids before the late
        // rewind response is released.
        let newHub = FakeHub(url: "https://new-hub.invalid")
        newHub.on("POST", "/api/v1/sessions/hub/conv-1/messages", json: #"{"delivered":"sent"}"#)
        model.apiForTests = newHub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let newStore = model.chat(key)
        newStore.replace(with: editItems(), hasMore: false, span: ItemSpan(history: "hist-1", from: nil, to: 2))

        releaseRewind?()
        await task.value

        #expect(oldHub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").isEmpty, "the dead pairing gets no replacement")
        #expect(newHub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").isEmpty,
                "a late response must not send a replacement to the new pairing")
        #expect(newStore.pending.isEmpty, "no outbox bubble from a dead pairing")
        _ = folder
    }

    /// The computer sheet closes while the underlying chat stays mounted (no tab-visibility appear): its retained
    /// editor still shows the old words, but the first keystroke must build on the draft the sheet wrote, not overwrite it.
    @Test func staleEditorFirstKeystrokeAfterSheetClosesBuildsOnSharedDraft() {
        let session = try! decodeSession(Self.editSessionJSON)
        let (model, key, store) = makeModel(with: FakeHub(), session: session, items: editItems())
        let item = try! #require(editItems().first)

        let underlying = ChatRewindEditController()
        beginEdit(underlying, key: key, item: item, session: session, store: store, model: model)
        underlying.type("A", model: model)

        let covered = ChatRewindEditController()
        beginEdit(covered, key: key, item: item, session: session, store: store, model: model)
        covered.type("B", model: model)

        // Closing the sheet fires no appear on the retained page. Its field still shows "A"; the keystroke binding
        // delivers the whole stale text "A!". The entry guard must merge the suffix onto the shared "B".
        underlying.type("A!", model: model)

        #expect(model.editDrafts[key]?["u1#0"] == "B!")
        #expect(underlying.activeEdit?.draftText == "B!")
    }

    /// Holds the conversation's send queue behind a blocker turn, then runs an in-place replacement. The blocker is
    /// resumed by the test; `unpair` and a fresh pairing happen while the replacement waits.
    private func queueBlockedEditSubmission(
        model: AppModel, key: SessionKey, store: ChatStore, session: Session, hub: FakeHub
    ) async throws -> (task: Task<Void, Never>, releaseBlocker: () -> Void) {
        var releaseBlocker: (() -> Void)?
        let blocker = model.sendTurns.take(key)
        let blockerTask = Task {
            await model.sendTurns.run(blocker) {
                await withCheckedContinuation { continuation in
                    releaseBlocker = { continuation.resume() }
                }
            }
        }

        var releaseRewind: (() -> Void)?
        hub.onAsync("POST", "/api/v1/sessions/hub/conv-1/rewind") { _ in
            await withCheckedContinuation { continuation in
                releaseRewind = { continuation.resume(returning: Data(#"{"branch_group_id":"bg_1"}"#.utf8)) }
            }
        }

        let item = try #require(store.items.first)
        let controller = ChatRewindEditController()
        beginEdit(controller, key: key, item: item, session: session, store: store, model: model)
        controller.type("First half", model: model)
        let task = Task {
            await controller.submitEdit(model: model, items: store.itemsWithBranchGroups,
                                        currentHistory: store.history, currentTailID: store.items.last?.id)
        }
        // The blocker must be installed and the rewind route reached before the caller proceeds.
        for _ in 0..<100 where releaseBlocker == nil || releaseRewind == nil {
            try await Task.sleep(for: .milliseconds(20))
        }
        releaseRewind?()
        for _ in 0..<100 where store.pending.isEmpty {
            try await Task.sleep(for: .milliseconds(20))
        }
        #expect(!store.pending.isEmpty)
        _ = blockerTask
        return (task: task, releaseBlocker: { releaseBlocker?() })
    }

    /// A replacement queued behind an earlier send after `unpair` is dropped at dispatch time: no request reaches the
    /// freshly paired hub and no old bubble is rebuilt in its chat.
    @Test func queuedReplacementAfterUnpairIsDroppedBeforeSendToNewHub() async throws {
        let (model, folder) = try pairedDraftModel(groups: [""])
        model.saveRegistryForTests = { _ in }
        let session = try decodeSession(Self.editSessionJSON)
        let oldHub = FakeHub(url: "https://old-hub.invalid")
        model.apiForTests = oldHub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let key = session.key
        let store = model.chat(key)
        store.replace(with: editItems(), hasMore: false, span: ItemSpan(history: "hist-1", from: nil, to: 2))

        let submission = try await queueBlockedEditSubmission(model: model, key: key, store: store,
                                                          session: session, hub: oldHub)
        #expect(!oldHub.sent("POST", "/api/v1/sessions/hub/conv-1/rewind").isEmpty)
        #expect(store.pending.count == 1, "the replacement bubble waits behind the blocker turn")

        model.unpair()

        let newHub = FakeHub(url: "https://new-hub.invalid")
        newHub.on("POST", "/api/v1/sessions/hub/conv-1/messages", json: #"{"delivered":"sent"}"#)
        model.apiForTests = newHub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let newStore = model.chat(key)
        newStore.replace(with: editItems(), hasMore: false, span: ItemSpan(history: "hist-1", from: nil, to: 2))

        submission.releaseBlocker()
        await submission.task.value

        #expect(oldHub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").isEmpty)
        #expect(newHub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").isEmpty,
                "the queued replacement must not reach the new pairing")
        #expect(newStore.pending.isEmpty, "no old bubble is rebuilt in the new pairing")
        _ = folder
    }

    /// Positive side of the queue-generation guard: without sign-out, a replacement that waited behind an earlier
    /// turn is still sent once the queue frees.
    @Test func queuedReplacementWithoutUnpairStillSendsAfterEarlierTurn() async throws {
        let (model, _) = try pairedDraftModel(groups: [""])
        model.saveRegistryForTests = { _ in }
        let session = try decodeSession(Self.editSessionJSON)
        let hub = FakeHub(url: "https://hub.invalid")
        hub.on("POST", "/api/v1/sessions/hub/conv-1/messages", json: #"{"delivered":"sent"}"#)
        model.apiForTests = hub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let key = session.key
        let store = model.chat(key)
        store.replace(with: editItems(), hasMore: false, span: ItemSpan(history: "hist-1", from: nil, to: 2))

        let submission = try await queueBlockedEditSubmission(model: model, key: key, store: store,
                                                          session: session, hub: hub)
        submission.releaseBlocker()
        await submission.task.value

        #expect(hub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").count == 1,
                "the queue still sends the replacement when the pairing is unchanged")
    }

    /// Installs a turn that blocks the conversation's send queue until `release`.
    private func heldSendTurn(_ model: AppModel, _ key: SessionKey) async -> (release: () -> Void, task: Task<Void, Never>) {
        var release: (() -> Void)?
        let turn = model.sendTurns.take(key)
        let task = Task {
            await model.sendTurns.run(turn) {
                await withCheckedContinuation { continuation in
                    release = { continuation.resume() }
                }
            }
        }
        for _ in 0..<100 where release == nil {
            try? await Task.sleep(for: .milliseconds(20))
        }
        return (release: { release?() }, task: task)
    }

    /// Phase 2 fails once and leaves a retry bubble; the Retry turn is then blocked behind a held queue turn.
    private func failedEditRetrySetup(model: AppModel, key: SessionKey, store: ChatStore, hub: FakeHub) async throws {
        hub.on("POST", "/api/v1/sessions/hub/conv-1/rewind", json: #"{"branch_group_id":"bg_1"}"#)
        var attempts = 0
        hub.on("POST", "/api/v1/sessions/hub/conv-1/messages") { _ in
            attempts += 1
            if attempts == 1 { throw APIError(status: 500, message: "temporary") }
            return Data(#"{"delivered":"sent"}"#.utf8)
        }
        let session = try decodeSession(Self.editSessionJSON)
        let item = try #require(editItems().first)
        let controller = ChatRewindEditController()
        beginEdit(controller, key: key, item: item, session: session, store: store, model: model)
        controller.type("First half", model: model)
        await controller.submitEdit(model: model, items: store.itemsWithBranchGroups,
                                     currentHistory: store.history, currentTailID: store.items.last?.id)
        for _ in 0..<100 where store.pending.isEmpty || store.pending.first?.state != .failed {
            try await Task.sleep(for: .milliseconds(20))
        }
        #expect(store.pending.first?.state == .failed)
        #expect(hub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").count == 1)
    }

    /// A Retry queued behind an earlier turn is dropped when unpair + re-pair happen before the turn runs.
    @Test func retryQueuedBehindTurnAfterUnpairIsDroppedToNewHub() async throws {
        let (model, folder) = try pairedDraftModel(groups: [""])
        model.saveRegistryForTests = { _ in }
        let session = try decodeSession(Self.editSessionJSON)
        let oldHub = FakeHub(url: "https://old-hub.invalid")
        model.apiForTests = oldHub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let key = session.key
        let store = model.chat(key)
        store.replace(with: editItems(), hasMore: false, span: ItemSpan(history: "hist-1", from: nil, to: 2))

        try await failedEditRetrySetup(model: model, key: key, store: store, hub: oldHub)
        let failedID = try #require(store.pending.first?.id)
        let blocker = await heldSendTurn(model, key)
        model.retry(key, store.pending[0])
        for _ in 0..<100 where store.pending.first?.state != .sending {
            try await Task.sleep(for: .milliseconds(20))
        }

        model.unpair()

        let newHub = FakeHub(url: "https://new-hub.invalid")
        newHub.on("POST", "/api/v1/sessions/hub/conv-1/messages", json: #"{"delivered":"sent"}"#)
        model.apiForTests = newHub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let newStore = model.chat(key)
        newStore.replace(with: editItems(), hasMore: false, span: ItemSpan(history: "hist-1", from: nil, to: 2))

        blocker.release()
        for _ in 0..<75 where newHub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").isEmpty {
            try await Task.sleep(for: .milliseconds(20))
        }

        #expect(oldHub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").count == 1, "the old attempt is the only old-hub request")
        #expect(newHub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").isEmpty,
                "a queued Retry must not reach the new pairing")
        #expect(newStore.pending.isEmpty, "the old retry bubble is not rebuilt in the new pairing")
        _ = failedID
        _ = folder
    }

    /// Positive side: with the same pairing, a Retry that waited behind an earlier turn still sends once the queue frees.
    @Test func retryQueuedBehindTurnWithoutUnpairStillSends() async throws {
        let (model, _) = try pairedDraftModel(groups: [""])
        model.saveRegistryForTests = { _ in }
        let session = try decodeSession(Self.editSessionJSON)
        let hub = FakeHub(url: "https://hub.invalid")
        model.apiForTests = hub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let key = session.key
        let store = model.chat(key)
        store.replace(with: editItems(), hasMore: false, span: ItemSpan(history: "hist-1", from: nil, to: 2))

        try await failedEditRetrySetup(model: model, key: key, store: store, hub: hub)
        let blocker = await heldSendTurn(model, key)
        model.retry(key, store.pending[0])
        for _ in 0..<100 where store.pending.first?.state != .sending {
            try await Task.sleep(for: .milliseconds(20))
        }

        blocker.release()
        for _ in 0..<100 where hub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").count < 2 {
            try await Task.sleep(for: .milliseconds(20))
        }
        #expect(hub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").count == 2,
                "the queued Retry sends when the pairing is unchanged")
        #expect(hub.sent("POST", "/api/v1/sessions/hub/conv-1/rewind").count == 1, "Retry never rewinds again")
    }

    /// The outbox file is gone at the exact moment the empty pairing is persisted (a debounced rewrite was queued).
    @Test func unpairDeletesOutboxBeforePersistingEmptyPairing() async throws {
        let (model, folder) = try pairedDraftModel(groups: [""])
        let key = SessionKey(machineID: "hub", sessionID: "conv-1")
        model.chat(key).pending.append(PendingMessage(text: "queued", images: []))
        model.writeOutbox()
        await CacheWrites.drain()
        let outboxFile = folder.appending(path: "outbox.json")
        #expect(FileManager.default.fileExists(atPath: outboxFile.path), "seed outbox reached disk")

        model.saveOutbox() // queue a debounced rewrite that unpair must cancel

        var outboxGoneAtRegistrySave = false
        model.saveRegistryForTests = { _ in
            outboxGoneAtRegistrySave = !FileManager.default.fileExists(atPath: outboxFile.path)
        }
        model.unpair()

        #expect(outboxGoneAtRegistrySave, "outbox must be deleted before the empty registry is saved")
        #expect(!FileManager.default.fileExists(atPath: outboxFile.path))
    }

    /// A flush batch already holding the old ChatStore across a history fetch must not send to a hub paired after unpair.
    @Test func outboxFlushAcrossUnpairDoesNotSendOldWaitingMessageToNewHub() async throws {
        let (model, folder) = try pairedDraftModel(groups: [""])
        model.saveRegistryForTests = { _ in }
        model.linksUpForTests = true
        let session = try decodeSession(Self.editSessionJSON)
        let oldHub = FakeHub(url: "https://old-hub.invalid")
        model.apiForTests = oldHub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let key = session.key
        let store = model.chat(key)
        var queued = PendingMessage(text: "old waiting", images: [])
        queued.state = .waiting
        store.pending.append(queued)

        let itemsPath = "/api/v1/sessions/hub/conv-1/items"
        var releaseItems: (() -> Void)?
        oldHub.onAsync("GET", itemsPath) { _ in
            await withCheckedContinuation { continuation in
                releaseItems = { continuation.resume(returning: Data(#"{"items":[],"has_more":false}"#.utf8)) }
            }
        }

        model.flushOutbox()
        for _ in 0..<100 where oldHub.sent("GET", itemsPath).isEmpty {
            try await Task.sleep(for: .milliseconds(20))
        }
        #expect(!oldHub.sent("GET", itemsPath).isEmpty)

        model.unpair()

        let newHub = FakeHub(url: "https://new-hub.invalid")
        newHub.on("POST", "/api/v1/sessions/hub/conv-1/messages", json: #"{"delivered":"sent"}"#)
        model.apiForTests = newHub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let newStore = model.chat(key)

        releaseItems?()
        for _ in 0..<75 where newHub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").isEmpty {
            try await Task.sleep(for: .milliseconds(20))
        }

        #expect(newHub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").isEmpty,
                "the stale flush batch must not send the old waiting message to the new hub")
        #expect(newStore.pending.isEmpty, "no bubble is rebuilt in the new pairing")
        _ = folder
    }

    /// Positive side: without unpair, an outbox flush across its history fetch still sends the waiting message.
    @Test func outboxFlushWithoutUnpairSendsWaitingMessage() async throws {
        let (model, _) = try pairedDraftModel(groups: [""])
        model.saveRegistryForTests = { _ in }
        model.linksUpForTests = true
        let session = try decodeSession(Self.editSessionJSON)
        let hub = FakeHub(url: "https://hub.invalid")
        hub.on("GET", "/api/v1/sessions/hub/conv-1/items", json: #"{"items":[],"has_more":false}"#)
        hub.on("POST", "/api/v1/sessions/hub/conv-1/messages", json: #"{"delivered":"sent"}"#)
        model.apiForTests = hub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let key = session.key
        let store = model.chat(key)
        var queued = PendingMessage(text: "waiting", images: [])
        queued.state = .waiting
        store.pending.append(queued)

        model.flushOutbox()
        for _ in 0..<100 where hub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").isEmpty {
            try await Task.sleep(for: .milliseconds(20))
        }
        #expect(hub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").count == 1,
                "the flush sends when the pairing is unchanged")
    }

    /// A "hub kept it" reply arriving after unpair must not write the held message into the new hub's same-key session.
    @Test func lateKeptReplyAfterUnpairDoesNotLandOnNewHubSession() async throws {
        let keptID = "kept-late-1"
        let keptJSON = #"{"delivered":"later","undelivered":{"id":"\#(keptID)","text":"held by old hub","at":"2026-12-28T08:00:00Z","state":"waiting"}}"#
        let (model, folder) = try pairedDraftModel(groups: [""])
        model.saveRegistryForTests = { _ in }
        let session = try decodeSession(Self.editSessionJSON)
        let oldHub = FakeHub(url: "https://old-hub.invalid")
        model.apiForTests = oldHub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let key = session.key
        let store = model.chat(key)
        var msg = PendingMessage(text: "old", images: [])
        msg.state = .sending
        store.pending.append(msg)

        var releaseKept: (() -> Void)?
        oldHub.onAsync("POST", "/api/v1/sessions/hub/conv-1/messages") { _ in
            await withCheckedContinuation { continuation in
                releaseKept = { continuation.resume(returning: Data(keptJSON.utf8)) }
            }
        }
        let sendTask = Task { _ = await model.sendPending(key, msg) }
        for _ in 0..<100 where oldHub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").isEmpty {
            try await Task.sleep(for: .milliseconds(20))
        }

        model.unpair()
        let newHub = FakeHub(url: "https://new-hub.invalid")
        newHub.on("POST", "/api/v1/sessions/hub/conv-1/messages", json: #"{"delivered":"sent"}"#)
        model.apiForTests = newHub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let newStore = model.chat(key)

        releaseKept?()
        await sendTask.value

        let ref = MachineRef(group: session.group, id: session.machineID)
        let row = model.sessionsByMachine[ref]?.first { $0.sessionID == session.sessionID }
        let leaked = row?.undelivered?.contains { $0.id == keptID } == true
        #expect(!leaked, "the late kept reply must not patch the new hub's session row")
        #expect(newHub.sent("POST", "/api/v1/sessions/hub/conv-1/messages").isEmpty)
        #expect(newStore.pending.isEmpty)
        _ = folder
    }

    /// Positive side: on the same pairing, a kept reply lands on the session row and moves the bubble to held.
    @Test func keptReplyOnSamePairingLandsOnSession() async throws {
        let keptID = "kept-same-1"
        let keptJSON = #"{"delivered":"later","undelivered":{"id":"\#(keptID)","text":"held","at":"2026-12-28T08:00:00Z","state":"waiting"}}"#
        let (model, _) = try pairedDraftModel(groups: [""])
        model.saveRegistryForTests = { _ in }
        let session = try decodeSession(Self.editSessionJSON)
        let hub = FakeHub(url: "https://hub.invalid")
        model.apiForTests = hub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let key = session.key
        let store = model.chat(key)
        var msg = PendingMessage(text: "old", images: [])
        msg.state = .sending
        store.pending.append(msg)
        hub.on("POST", "/api/v1/sessions/hub/conv-1/messages") { _ in Data(keptJSON.utf8) }

        let outcome = await model.sendPending(key, msg)
        #expect(outcome == .kept)

        let ref = MachineRef(group: session.group, id: session.machineID)
        let row = model.sessionsByMachine[ref]?.first { $0.sessionID == session.sessionID }
        #expect(row?.undelivered?.contains { $0.id == keptID } == true)
        #expect(store.held.contains { $0.id == msg.id })
    }

    private static let pngBase64 =
        "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

    /// The old hub's machine photo read can outlive unpair; the restored words must not be appended to the
    /// re-paired same-key composer draft.
    @Test func restoreQueuedAfterUnpairDoesNotWriteNewHubDraft() async throws {
        let (model, _) = try pairedDraftModel(groups: [""])
        model.saveRegistryForTests = { _ in }
        let session = try decodeSession(Self.editSessionJSON)
        let oldHub = FakeHub(url: "https://hub-0.invalid")
        model.apiForTests = oldHub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let key = session.key
        let generation = model.pairingGeneration
        let store = model.chat(key)
        let fileJSON = #"""
        {"path":"old.png","name":"old.png","size":100,"mime":"image/png","data":"\#(Self.pngBase64)","truncated":false,"is_dir":false}
        """#
        var release: (() -> Void)?
        let filePath = "/api/v1/machines/\(session.machineID)/file"
        oldHub.onAsync("GET", filePath) { _ in
            await withCheckedContinuation { continuation in
                release = { continuation.resume(returning: Data(fileJSON.utf8)) }
            }
        }
        let draft = QueuedDraft("old words\n<attached_images>\npath: /old.png\n</attached_images>")
        let task = Task {
            await model.restoreQueued(key, draft, sent: [], preservePayloads: true,
                                      pairingGeneration: generation, targetStore: store)
        }
        for _ in 0..<100 where oldHub.sent("GET", filePath).isEmpty {
            try await Task.sleep(for: .milliseconds(20))
        }

        model.unpair()
        let newHub = FakeHub(url: "https://hub-0.invalid") // same URL and session key after re-pair
        model.apiForTests = newHub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()

        release?()
        let result = await task.value
        #expect(result == (0, 0), "stale restoration writes nothing and counts nothing restored")
        #expect(model.drafts[key]?.contains("old words") != true,
                "the old hub's words must not land in the new pairing's draft")
        #expect(model.composerAttachments(key).images.isEmpty)
    }

    /// Positive side: on the same pairing the queued words and photo are restored into the composer.
    @Test func restoreQueuedOnSamePairingWritesDraftAndPhotos() async throws {
        let (model, _) = try pairedDraftModel(groups: [""])
        model.saveRegistryForTests = { _ in }
        let session = try decodeSession(Self.editSessionJSON)
        let hub = FakeHub(url: "https://hub-0.invalid")
        model.apiForTests = hub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let key = session.key
        let generation = model.pairingGeneration
        let store = model.chat(key)
        let payload = ImagePayload(mime: "image/png", data: Self.pngBase64)
        let draft = QueuedDraft("kept words")

        let result = await model.restoreQueued(key, draft, sent: [payload], preservePayloads: true,
                                               pairingGeneration: generation, targetStore: store)

        #expect(result.left == 0)
        #expect(model.drafts[key]?.contains("kept words") == true)
        #expect(model.composerAttachments(key).images.count == 1)
    }

    /// The switch handoff's first-dispatch row refresh can outlive unpair + same-URL re-pair; the late detail must
    /// not patch the new pairing's session row or feed the switch state.
    @Test func switchRowRefreshAfterUnpairDoesNotPatchNewPairingRow() async throws {
        let (model, _) = try pairedDraftModel(groups: [""])
        model.saveRegistryForTests = { _ in }
        let session = try decodeSession(Self.editSessionJSON)
        let oldHub = FakeHub(url: "https://hub-0.invalid")
        model.apiForTests = oldHub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let key = session.key
        let ref = MachineRef(group: session.group, id: session.machineID)
        let generation = model.pairingGeneration
        let store = model.chat(key)
        let detailJSON = #"""
        {"sessions":[{"machine_id":"hub","session_id":"conv-1","assistant":true,"status":"idle","state":"idle","title":"detail-marker","capabilities":{"read":true,"send":true}}]}
        """#
        var release: (() -> Void)?
        oldHub.onAsync("GET", "/api/v1/sessions") { _ in
            await withCheckedContinuation { continuation in
                release = { continuation.resume(returning: Data(detailJSON.utf8)) }
            }
        }
        let task = Task {
            await model.refreshSwitchSessionRow(key, expectedEpoch: 0,
                                               pairingGeneration: generation, targetStore: store)
        }
        for _ in 0..<100 where oldHub.sent("GET", "/api/v1/sessions").isEmpty {
            try await Task.sleep(for: .milliseconds(20))
        }

        model.unpair()
        let newHub = FakeHub(url: "https://hub-0.invalid") // same URL: the old URL-only check still passes
        model.apiForTests = newHub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()

        release?()
        await task.value
        let row = model.sessionsByMachine[ref]?.first { $0.sessionID == session.sessionID }
        #expect(row?.title != "detail-marker", "a late detail from the old pairing must not overwrite the new row")
    }

    /// Positive side: without unpair the refresh patches the complete row and observes the switch detail.
    @Test func switchRowRefreshOnSamePairingPatchesRow() async throws {
        let (model, _) = try pairedDraftModel(groups: [""])
        model.saveRegistryForTests = { _ in }
        let session = try decodeSession(Self.editSessionJSON)
        let hub = FakeHub(url: "https://hub-0.invalid")
        model.apiForTests = hub.client
        model.handle(.sessions(machineID: session.machineID, [session]), group: session.group)
        model.landPendingSessions()
        let key = session.key
        let ref = MachineRef(group: session.group, id: session.machineID)
        let generation = model.pairingGeneration
        let store = model.chat(key)
        let detailJSON = #"""
        {"sessions":[{"machine_id":"hub","session_id":"conv-1","assistant":true,"status":"idle","state":"idle","title":"detail-marker","capabilities":{"read":true,"send":true}}]}
        """#
        hub.on("GET", "/api/v1/sessions") { _ in Data(detailJSON.utf8) }

        await model.refreshSwitchSessionRow(key, expectedEpoch: 0,
                                            pairingGeneration: generation, targetStore: store)

        let row = model.sessionsByMachine[ref]?.first { $0.sessionID == session.sessionID }
        #expect(row?.title == "detail-marker")
    }

    /// A waiting outcome from the first shell-refused message stops the batch; later messages are not sent.
    @Test func shellWaitingBatchStopsAfterWaitingOutcome() async throws {
        let hub = FakeHub()
        let path = "/api/v1/sessions/box/s1/messages"
        hub.on("POST", path) { _ in throw URLError(.cannotConnectToHost) }
        let app = AppModel(stateFolder: FileManager.default.temporaryDirectory
            .appending(path: "shell-stop-\(UUID().uuidString)"))
        app.forgetRestoredForTests()
        app.apiForTests = hub.client
        app.linksUpForTests = true
        let row = try decodeSession(#"""
        {"machine_id":"box","session_id":"s1","status":"idle","state":"idle","capabilities":{"read":true,"send":true}}
        """#)
        app.applySessions([row.key.machineRef: [row]])
        func refused(_ text: String) -> PendingMessage {
            var message = PendingMessage(text: text, images: [], state: .failed)
            message.failureCode = TaskStartRemedy.shellWaiting
            return message
        }
        app.chat(row.key).pending = [refused("first"), refused("second")]
        defer { app.outboxRetry.values.forEach { $0.cancel() } }

        await app.resendShellWaiting(row.key)

        #expect(hub.sent("POST", path).count == 1, "the batch stops when the first send waits")
    }

    #if canImport(PersonaAgentSwitch)
    /// Real engine-switch handoff: the POST accepted receipt finishes the send and the coordinator asks for a
    /// complete row refresh. Returns the model plus a release hook for the detail GET.
    private func switchHandoffModel(hangDetail: Bool) async throws
        -> (model: AppModel, key: SessionKey, ref: MachineRef, hub: FakeHub,
            releaseDetail: (() -> Void)?) {
        let hub = FakeHub(url: "https://switch.invalid")
        let model = AppModel(stateFolder: FileManager.default.temporaryDirectory
            .appending(path: "switch-handoff-\(UUID().uuidString)"))
        model.forgetRestoredForTests()
        let socket = SyncSocket()
        model.linkHooksForTests = (transport: try #require(hub.client.transport), socket: { socket })
        model.connectOnly(.demo)
        socket.deliver?(Data(#"{"type":"hello","features":["engine_switch","sessions_list"]}"#.utf8))
        model.apiForTests = hub.client
        for _ in 0..<100 where !model.features("").contains(SwitchAccess.feature) {
            try await Task.sleep(for: .milliseconds(20))
        }
        let session = try decodeSession(#"""
        {
          "machine_id": "m1", "session_id": "s-claude", "title": "Before",
          "cwd": "/repo", "status": "idle", "agent": "claude", "launcher": "claude",
          "pane_id": "herdr:1",
          "capabilities": {"read": true, "send": true, "model": true},
          "pending_switch": {"launcher": "codex", "agent": "codex", "at": "2026-11-12T10:00:00Z"}
        }
        """#)
        model.applySessions([session.key.machineRef: [session]])
        model.agentSwitch.reopen(session.key, session: session,
                                hubFeatures: [SwitchAccess.feature])

        let path = "/api/v1/sessions/m1/s-claude/messages"
        var releasePost: (() -> Void)?
        hub.onAsync("POST", path) { _ in
            await withCheckedContinuation { continuation in
                releasePost = { continuation.resume(returning: Data(#"{"ok":true}"#.utf8)) }
            }
        }
        let detailJSON = #"""
        {"sessions":[{"machine_id":"m1","session_id":"s-claude","title":"Detail Marker",
          "cwd":"/repo","status":"idle","agent":"claude","launcher":"claude","pane_id":"herdr:1",
          "capabilities":{"read":true,"send":true,"model":true},
          "pending_switch":{"launcher":"codex","agent":"codex","at":"2026-11-12T10:00:00Z"}}]}
        """#
        var detailCalls = 0
        var releaseDetail: (() -> Void)?
        hub.onAsync("GET", "/api/v1/sessions") { _ in
            detailCalls += 1
            // The first GET is the pre-dispatch row refresh; the second is the receipt-triggered one.
            if hangDetail, detailCalls > 1 {
                return await withCheckedContinuation { continuation in
                    releaseDetail = { continuation.resume(returning: Data(detailJSON.utf8)) }
                }
            }
            return Data(detailJSON.utf8)
        }

        let msgID = UUID()
        guard case .handoff(let intent) = model.agentSwitch.planSend(
            session.key, origin: .ownerComposer, id: msgID, session: session,
            hubFeatures: [SwitchAccess.feature]) else {
            Issue.record("expected a handoff plan")
            throw CancellationError()
        }
        var msg = PendingMessage(text: "handoff", images: [])
        msg.id = msgID
        msg.switchIntent = AgentSwitchAdapter.encodeIntent(intent)
        let generation = model.pairingGeneration
        let targetStore = model.chat(session.key)
        let task = Task {
            await model.sendSwitchHandoff(session.key, msg, intent: intent,
                                          pairingGeneration: generation, targetStore: targetStore)
        }
        for _ in 0..<100 where hub.sent("POST", path).isEmpty {
            try await Task.sleep(for: .milliseconds(20))
        }
        releasePost?()
        let outcome = await task.value
        #expect(outcome == .sent)
        if hangDetail {
            for _ in 0..<100 where hub.sent("GET", "/api/v1/sessions").count < 2 {
                try await Task.sleep(for: .milliseconds(20))
            }
        }
        return (model, session.key, MachineRef(group: session.group, id: session.machineID),
                hub, releaseDetail)
    }

    /// A row refresh started by the accepted switch-send receipt must not patch the new pairing's row after
    /// unpair + same-URL, same-key re-pair, even though the URL check alone would pass.
    @Test func switchHandoffRowRefreshAfterUnpairDoesNotPatchNewRow() async throws {
        let setup = try await switchHandoffModel(hangDetail: true)
        let model = setup.model
        let key = setup.key
        let ref = setup.ref
        // The detail GET is already suspended in the old pairing; tear down and re-pair first.
        model.unpair()
        let newHub = FakeHub(url: "https://switch.invalid")
        model.apiForTests = newHub.client
        let row = try decodeSession(#"""
        {"machine_id":"m1","session_id":"s-claude","title":"Before",
         "status":"idle","state":"idle","capabilities":{"read":true,"send":true}}
        """#)
        model.applySessions([ref: [row]])

        // Only now resume the old pairing's detail answer.
        setup.releaseDetail?()
        try await Task.sleep(for: .milliseconds(300))

        let landed = model.sessionsByMachine[ref]?.first { $0.sessionID == key.sessionID }
        #expect(landed?.title != "Detail Marker", "the old pairing's refresh must not overwrite the new row")
        #expect(newHub.sent("POST", "/api/v1/sessions/m1/s-claude/messages").isEmpty)
        #expect(newHub.sent("GET", "/api/v1/sessions").isEmpty)
    }

    /// Positive side: with no unpair the receipt-triggered refresh patches the row.
    @Test func switchHandoffRowRefreshOnSamePairingPatchesRow() async throws {
        let setup = try await switchHandoffModel(hangDetail: false)
        let model = setup.model
        let key = setup.key
        let ref = setup.ref
        for _ in 0..<100 {
            let row = model.sessionsByMachine[ref]?.first { $0.sessionID == key.sessionID }
            if row?.title == "Detail Marker" { break }
            try await Task.sleep(for: .milliseconds(20))
        }
        let row = model.sessionsByMachine[ref]?.first { $0.sessionID == key.sessionID }
        #expect(row?.title == "Detail Marker")
    }
    #endif
}
