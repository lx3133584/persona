import Foundation
import Observation
import SwiftUI

/// Per-chat coordinator for in-place message editing and read-only historical branch viewing (#18238).
/// Held as a single `@State` object on `ChatView` with a trivial `init()` so `ChatView` stays shallow and fast.
@Observable
@MainActor
final class ChatRewindEditController {
    /// Structured wrapper metadata preserved around the user's editable text during an in-place edit.
    struct EditablePayload: Equatable, Sendable {
        var editableText: String
        var quotes: [ContextRef]
        var hiddenContexts: [ContextRef]
        var attachedFiles: [AttachedFile]
        var comments: [MessageComment]
        var commentLead: String?
        var trailingImageNote: String
        var hasImages: Bool
        var reuseImagesFromItemID: String?

        /// Parses a transcript user item into editable plain prose while preserving structured wrappers.
        nonisolated static func prepare(item: Item, items: [Item], fullText: String? = nil, canReuseImages: Bool) -> Self {
            let raw = fullText ?? item.text ?? ""
            let ctx = ContextRef.parse(raw)
            let quotes = ContextRef.quotes(ctx.refs) ?? []
            let hiddenContexts = quotes.isEmpty ? ctx.refs : []
            let filesParsed = AttachedFile.parse(ctx.rest)
            let (withoutNote, note) = Self.extractImageNote(filesParsed.rest)
            let cleaned = withoutNote.replacingOccurrences(of: #"\[Image #\d+\]\s*"#, with: "", options: .regularExpression)
                .trimmingCharacters(in: .whitespacesAndNewlines)
            let split = MessageComments.inBubble(cleaned)
            let comments = split?.comments ?? []
            let commentLead = split?.quote
            let editableText = split?.rest ?? cleaned

            let entry = item.id.split(separator: "#").first.map(String.init) ?? item.id
            let hasBinaryImage = items.contains {
                $0.role == "user" && $0.kind == .image && $0.toolUseID == nil
                    && (($0.id.split(separator: "#").first.map(String.init) ?? $0.id) == entry)
            }
            let hasImages = hasBinaryImage || !note.isEmpty || !UserBubble.imagePaths(raw).isEmpty

            return Self(
                editableText: editableText,
                quotes: quotes,
                hiddenContexts: hiddenContexts,
                attachedFiles: filesParsed.files,
                comments: comments,
                commentLead: commentLead,
                trailingImageNote: note,
                hasImages: hasImages,
                reuseImagesFromItemID: (hasBinaryImage && canReuseImages) ? item.id : nil
            )
        }

        /// Reconstructs the wire text from the edited prose, preserving quotes, contexts, comments, files, and image notes.
        nonisolated func buildWireText(_ nextText: String) -> String {
            let trimmed = nextText.trimmingCharacters(in: .whitespacesAndNewlines)
            var core = trimmed
            if !comments.isEmpty {
                let leadPrefix = commentLead.map { lead in
                    lead.components(separatedBy: "\n").map { "> " + $0 }.joined(separator: "\n")
                }
                let combined = [leadPrefix, core].compactMap { $0 }.filter { !$0.isEmpty }.joined(separator: "\n\n")
                core = MessageComments.message(comments, text: combined)
            }
            if !attachedFiles.isEmpty {
                core = AttachedFile.message(core, files: attachedFiles)
            }
            if !trailingImageNote.isEmpty {
                core = core.isEmpty ? trailingImageNote : "\(core)\n\(trailingImageNote)"
            }
            let allRefs = quotes.isEmpty ? hiddenContexts : quotes
            return ContextRef.message(allRefs, body: core)
        }

        nonisolated private static func extractImageNote(_ text: String) -> (rest: String, note: String) {
            let patterns = [
                #"\s*<attached_images>[\s\S]*?</attached_images>\s*"#,
                #"(?:\A|\n)\s*相关图片：[^\n]*\z"#, // i18n-ignore: legacy hub/app image note marker
                #"\s*（我从手机发来了图片，请用 Read 查看：[^）]*）\s*\z"#, // i18n-ignore: legacy hub/app image note marker
            ]
            for pattern in patterns {
                if let range = text.range(of: pattern, options: .regularExpression) {
                    let note = String(text[range]).trimmingCharacters(in: .whitespacesAndNewlines)
                    var rest = text
                    rest.replaceSubrange(range, with: "\n")
                    return (rest.trimmingCharacters(in: .whitespacesAndNewlines), note)
                }
            }
            return (text, "")
        }
    }

    /// State of the single active inline bubble editor in this chat.
    struct ActiveEdit: Equatable {
        var key: SessionKey
        var itemID: String
        var payload: EditablePayload
        var draftText: String
        var confirmNotice: RewindEditConfirmNotice
        var turnsAfter: Int
        var backgroundTurnsAfter: Int
        var openedHistory: String?
        var openedTailID: String?
        var branchChanged = false
        var submitting = false
        var error: String? = nil
        /// The draft revision this editor last read or wrote; cancel and submit claim exactly this token. nil never
        /// matches a shared entry.
        var revision: UInt64? = nil
        /// Set while Phase 1/2 is in flight so later turns optimistically fold immediately and roll back on Phase-1 error.
        var optimisticCutItemID: String? = nil

        var canSubmit: Bool {
            guard !submitting else { return false }
            let trimmed = draftText.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !trimmed.isEmpty else { return false }
            return trimmed != payload.editableText.trimmingCharacters(in: .whitespacesAndNewlines)
        }
    }

    /// Tracks post-edit silent branch overlay synchronization when the replacement item lands over WebSocket (#19240).
    struct PendingBranchSync: Equatable {
        var key: SessionKey
        var clientMsgID: String
        var groupID: String?
        var attempts: Int = 0
    }

    var activeEdit: ActiveEdit? = nil
    var selectedBranch: BranchSelection? = nil
    private var branchSession: SessionKey?
    private(set) var payloadRevision = 0
    var branchPayloads: [String: ConversationBranch] = [:] {
        didSet { payloadRevision += 1 }
    }
    var loadingBranchID: String? = nil
    var branchError: String? = nil
    var archivedNotice: String? = nil
    var pendingBranchSync: PendingBranchSync? = nil

    /// Trivial initializer for `@State` stability (Performance Rule P3).
    init() {}

    var viewingHistory: Bool { selectedBranch != nil }

    /// Projects active items & feed with any selected historical branch or in-flight optimistic edit cut.
    func projection(activeItems: [Item], activeFeed: [FeedItem], tailBranches: [BranchSummary], key: SessionKey) -> BranchViewProjection {
        if let cutID = activeEdit?.optimisticCutItemID, selectedBranch == nil {
            let cutEntry = cutID.split(separator: "#").first.map(String.init) ?? cutID
            if let cutIndex = activeItems.firstIndex(where: {
                $0.id == cutID || (($0.id.split(separator: "#").first.map(String.init) ?? $0.id) == cutEntry)
            }) {
                // Keep everything strictly up to and including the edited bubble while Phase 1/2 runs.
                var lastOfEntry = cutIndex
                while lastOfEntry + 1 < activeItems.count {
                    let nextEntry = activeItems[lastOfEntry + 1].id.split(separator: "#").first.map(String.init) ?? activeItems[lastOfEntry + 1].id
                    if nextEntry != cutEntry { break }
                    lastOfEntry += 1
                }
                let sliced = Array(activeItems.prefix(lastOfEntry + 1))
                let slicedIDs = Set(sliced.map(\.id))
                let endTs = sliced.last?.ts
                let slicedFeed = activeFeed.filter { entry in
                    if let afterID = entry.afterItemID { return slicedIDs.contains(afterID) }
                    if let endTs { return entry.at <= endTs }
                    return false
                }
                return BranchView.project(
                    activeItems: sliced,
                    activeFeed: slicedFeed,
                    tailBranches: [],
                    branchPayloads: [:],
                    selectedBranch: nil,
                    conversationID: key.sessionID
                )
            }
        }
        return BranchView.project(
            activeItems: activeItems,
            activeFeed: activeFeed,
            tailBranches: tailBranches,
            branchPayloads: branchPayloads,
            selectedBranch: branchSession == key ? selectedBranch : nil,
            conversationID: key.sessionID
        )
    }

    /// Starts inline editing on `item`, preserving the bottom composer draft untouched. `draft`: what the user had changed it
    /// to when its page went (`AppModel.editDrafts`).
    func beginEdit(key: SessionKey, item: Item, items: [Item], session: Session, store: ChatStore,
                   eligibility: RewindEditEligibility, fullText: String? = nil, draft: String? = nil,
                   model: AppModel? = nil) {
        guard eligibility.canEditInPlace else { return }
        selectedBranch = nil
        loadingBranchID = nil
        branchError = nil
        archivedNotice = nil
        let counts = RewindEditEligibility.turnsAfterMessage(items, messageID: item.id)
        let payload = EditablePayload.prepare(
            item: item,
            items: items,
            fullText: fullText,
            canReuseImages: session.capabilities?.editInPlace == true
        )
        let initialText = draft ?? payload.editableText
        activeEdit = ActiveEdit(
            key: key,
            itemID: item.id,
            payload: payload,
            draftText: initialText,
            confirmNotice: eligibility.confirmNotice ?? (session.assistant ? .assistantBaseline : .agentConversation),
            turnsAfter: counts.turnsAfter,
            backgroundTurnsAfter: counts.backgroundTurnsAfter,
            openedHistory: store.history,
            openedTailID: items.last?.id,
            revision: model?.adoptEditDraftVersion(key, item.id)
        )
    }

    /// The user types: the app keeps the words too, since this editor goes with its page, and as an older version opens in it.
    func type(_ text: String, model: AppModel) {
        guard var edit = activeEdit else { return }
        let sharedRevision = model.editDraftVersion(edit.key, edit.itemID)
        var typed = text
        if edit.revision != sharedRevision {
            // Another layer wrote while this editor was covered (closing a computer sheet does not re-run this page's
            // appear). `text` was built on this editor's stale local copy, so adopt the shared draft and keep only the
            // keystroke suffix: a stale editor must never overwrite the newer words whole.
            let oldText = edit.draftText
            let shared = model.editDrafts[edit.key]?[edit.itemID] ?? edit.payload.editableText
            if text.hasPrefix(oldText), text.count > oldText.count {
                typed = shared + String(text.dropFirst(oldText.count))
            } else {
                typed = shared
            }
        }
        edit.draftText = typed
        edit.revision = model.keepEditDraft(
            typed == edit.payload.editableText ? nil : typed,
            of: edit.itemID,
            in: edit.key
        )
        activeEdit = edit
    }

    /// Takes the words another layer of this same chat wrote for the message while this editor was covered. Two pages
    /// can hold an editor for one message (the root chat and the chat pushed inside a computer sheet); the shared
    /// `AppModel.editDrafts` is the source of truth. A missing entry means the draft was canceled or reverted to the
    /// message's own text. The held revision follows the shared one, including when the text is equal but another layer
    /// wrote it again. Returns whether anything changed.
    @discardableResult
    func syncDraftFromModel(_ model: AppModel) -> Bool {
        guard var edit = activeEdit else { return false }
        let shared = model.editDrafts[edit.key]?[edit.itemID] ?? edit.payload.editableText
        let revision = model.editDraftVersion(edit.key, edit.itemID)
        guard shared != edit.draftText || revision != edit.revision else { return false }
        edit.draftText = shared
        edit.revision = revision
        activeEdit = edit
        return true
    }

    /// Cancels inline editing with zero network requests. Only the draft revision this editor holds goes: another
    /// layer may have updated the shared draft since this editor opened.
    func cancelEdit(model: AppModel) {
        if let edit = activeEdit {
            model.clearEditDraft(
                edit.draftText,
                revision: edit.revision,
                of: edit.itemID,
                in: edit.key
            )
        }
        activeEdit = nil
    }

    /// Flags `branchChanged` if the transcript updated while the user had the inline editor open.
    func noteTranscriptChanged(history: String?, tailID: String?) {
        guard var edit = activeEdit, !edit.submitting else { return }
        if history != edit.openedHistory || tailID != edit.openedTailID {
            if !edit.branchChanged {
                edit.branchChanged = true
                activeEdit = edit
            }
        }
    }

    /// Executes the two-phase in-place edit: Phase 1 rewind (rolls back on error keeping draft),
    /// then Phase 2 send replacement with `edit_group_id` (keeps Retry send bubble on error without repeating rewind).
    func submitEdit(model: AppModel, items: [Item], currentHistory: String?, currentTailID: String?) async {
        guard activeEdit != nil else { return }
        // A pushed page of the same chat may have edited this message while this layer held its old words. Send the
        // shared draft, and bind this submit to that version so a newer draft written during the rewind is not cleared.
        syncDraftFromModel(model)
        guard var edit = activeEdit, edit.canSubmit else { return }
        // If the conversation updated since opening and the user hasn't acknowledged the warning yet, surface it once.
        if !edit.branchChanged, (currentHistory != edit.openedHistory || currentTailID != edit.openedTailID) {
            edit.branchChanged = true
            activeEdit = edit
            return
        }
        edit.submitting = true
        edit.error = nil
        edit.optimisticCutItemID = edit.itemID
        activeEdit = edit
        // Claim the token this editor itself holds — never re-read the shared dictionary, which another layer may have
        // advanced. The pairing generation fences a sign-out that happens while Phase 1 is in flight.
        let sentRevision = edit.revision
        let pairingGeneration = model.pairingGeneration

        let outcome: AppModel.InPlaceEditRewindOutcome
        do {
            outcome = try await model.rewindForInPlaceEdit(edit.key, items: items, at: edit.itemID)
        } catch {
            // Phase 1 failed: roll back optimistic collapse, preserve draft, and send zero /messages requests.
            if var latest = activeEdit, latest.itemID == edit.itemID {
                latest.submitting = false
                latest.optimisticCutItemID = nil
                latest.error = Rewind.failure(error)
                activeEdit = latest
            }
            Haptics.error()
            return
        }

        // Sign-out (or the last group being removed) ran while the rewind was in flight: the response belongs to the
        // dead pairing. Drop it without creating a pending bubble or sending anything to the next hub.
        guard model.pairingGeneration == pairingGeneration else {
            activeEdit = nil
            return
        }

        // Phase 1 succeeded: close editor and run Phase 2 replacement send.
        let sentDraft = edit.draftText
        let wireText = edit.payload.buildWireText(sentDraft)
        let reuseID = edit.payload.reuseImagesFromItemID
        activeEdit = nil
        // Claim only the exact text and revision this editor read: another layer's newer draft — even one with the same
        // text — belongs to that editor and must stay.
        model.clearEditDraft(sentDraft, revision: sentRevision, of: edit.itemID, in: edit.key)

        // The same pairing identity is checked again when this turn reaches the head of the send queue: a sign-out
        // while it waited behind an earlier send must not deliver the replacement to the hub paired afterwards.
        guard let msgID = await model.sendInPlaceEditReplacement(
            edit.key,
            text: wireText,
            editGroupID: outcome.editGroupID,
            reuseImagesFromItemID: reuseID,
            clearDraft: outcome.clearDraft,
            pairingGeneration: pairingGeneration
        ) else { return }
        pendingBranchSync = PendingBranchSync(
            key: edit.key,
            clientMsgID: msgID.uuidString,
            groupID: outcome.editGroupID,
            attempts: 0
        )
    }

    func useBranchSession(_ key: SessionKey) {
        guard branchSession != key else { return }
        branchSession = key
        branchPayloads = [:]
    }

    /// Switches to a historical branch, fetching lazily if not yet cached.
    func openBranch(_ selection: BranchSelection, key: SessionKey, model: AppModel) {
        useBranchSession(key)
        activeEdit = nil
        selectedBranch = selection
        branchError = nil
        if branchPayloads[selection.branchID] != nil {
            loadingBranchID = nil
            return
        }
        loadingBranchID = selection.branchID
        Task { [weak self] in
            await self?.loadBranch(selection, key: key, model: model)
        }
    }

    /// Loads a branch payload into cache and returns whether it succeeded.
    @discardableResult
    func loadBranch(_ selection: BranchSelection, key: SessionKey, model: AppModel) async -> Bool {
        guard branchSession == key else { return false }
        loadingBranchID = selection.branchID
        branchError = nil
        do {
            let payload = try await model.conversationBranch(key, branchID: selection.branchID)
            guard branchSession == key else { return false }
            branchPayloads[selection.branchID] = payload
            if loadingBranchID == selection.branchID { loadingBranchID = nil }
            return true
        } catch {
            guard branchSession == key else { return false }
            if loadingBranchID == selection.branchID { loadingBranchID = nil }
            if selectedBranch == selection {
                branchError = error.shown ?? error.localizedDescription
            }
            return false
        }
    }

    /// Steps backward (`delta = -1`) or forward (`delta = +1`) across a message's versions (`‹ 2/2 ›`).
    func navigateVersion(group: BranchGroup, delta: Int, key: SessionKey, model: AppModel) {
        let currentIndex: Int
        if let sel = selectedBranch, sel.groupID == group.groupID {
            currentIndex = group.versions.first(where: { $0.branchID == sel.branchID })?.versionIndex
                ?? branchPayloads[sel.branchID]?.versionIndex
                ?? 1
        } else {
            currentIndex = group.currentIndex
        }
        let target = currentIndex + delta
        guard target >= 1, target <= group.total else { return }
        if target == group.currentIndex {
            returnToCurrent()
        } else if let selection = BranchView.selectVersion(in: group, targetIndex: target) {
            openBranch(selection, key: key, model: model)
        }
    }

    /// Opens a detached rewound tail branch (`RewoundTailRow`).
    func openTailBranch(_ summary: BranchSummary, key: SessionKey, model: AppModel) {
        openBranch(BranchSelection(groupID: summary.groupID, branchID: summary.branchID), key: key, model: model)
    }

    /// Retries loading the currently selected branch after a fetch error.
    func retrySelectedBranch(key: SessionKey, model: AppModel) {
        guard let selection = selectedBranch else { return }
        Task { [weak self] in
            await self?.loadBranch(selection, key: key, model: model)
        }
    }

    /// Returns from read-only historical view to the live active version, leaving the bottom composer draft intact.
    func returnToCurrent() {
        selectedBranch = nil
        loadingBranchID = nil
        branchError = nil
        archivedNotice = nil
    }

    /// Clears transient edit and history view state when switching chats.
    func resetForSessionSwitch() {
        activeEdit = nil
        selectedBranch = nil
        branchSession = nil
        branchPayloads = [:]
        loadingBranchID = nil
        branchError = nil
        archivedNotice = nil
        pendingBranchSync = nil
    }

    /// Triggers a single silent overlay refresh once the edited message lands over WebSocket without `branch_group` (#19240).
    func syncBranchOverlayIfNeeded(key: SessionKey, store: ChatStore, model: AppModel) async {
        guard var sync = pendingBranchSync, sync.key == key, sync.attempts < 3 else { return }
        let items = store.itemsWithBranchGroups
        guard let landed = items.first(where: { item in
            item.clientMsgID?.caseInsensitiveCompare(sync.clientMsgID) == .orderedSame
        }) else { return }
        if landed.branchGroup != nil {
            pendingBranchSync = nil
            return
        }
        sync.attempts += 1
        pendingBranchSync = sync
        await model.refreshBranchOverlay(key)
        if store.itemsWithBranchGroups.first(where: { $0.id == landed.id })?.branchGroup != nil {
            pendingBranchSync = nil
        }
    }

    /// Fallback for jumping to a deep-linked or quoted item that now lives inside an archived branch (`branch_ref`).
    func openArchivedItemIfFound(key: SessionKey, itemID: String, model: AppModel) async -> Bool {
        guard let api = model.api(key.group) else { return false }
        useBranchSession(key)
        guard let full = try? await api.fullItem(key, id: itemID), branchSession == key, let ref = full.branchRef else { return false }
        let selection = BranchSelection(groupID: ref.groupID, branchID: ref.branchID)
        selectedBranch = selection
        activeEdit = nil
        let loaded = await loadBranch(selection, key: key, model: model)
        if loaded {
            archivedNotice = String(localized: "This message was edited (version \(ref.versionIndex)/\(ref.total)).")
        }
        return loaded
    }
}
