import SwiftUI
import PersonaWire

// Sending into a terminal safely (docs/protocol/protocol.md「Sending messages」): the node refuses a message — nothing typed — when the
// computer's Claude input box holds a draft or a dialog has the keyboard. Each pending message carries its id as
// client_msg_id, so a retry after a lost response is not typed twice. A refused one goes again under a new id: the
// hub answers an id it refused with that refusal, without asking the computer again (#6425).

/// A send refused because the computer's input box holds a draft: the app shows it and may clear it and send.
struct SendRefusal: Identifiable {
    let key: SessionKey
    let messageID: UUID
    /// The input box as shown on the computer.
    let draft: String
    /// The draft the node can clear (one row of typed text); nil: only the user at the computer can.
    let clearable: String?
    var id: UUID { messageID }
}

/// The same operation can have a check-only Retry first and a send-anyway Retry later.
nonisolated struct HeldActionTarget: Hashable, Codable {
    let session: SessionKey
    let id: String
    let manager: String?
    let pairing: String
    let credential: String
}

nonisolated struct HeldRetryOffer: Hashable, Codable {
    let target: HeldActionTarget
    let instruction: String

    init?(_ target: HeldActionTarget?, _ message: UndeliveredMessage) {
        guard let target, message.heldForComputer, message.canRetry else { return nil }
        self.target = target
        // The wire supplies the manager's delivery instruction in error. The receipt needs no message or status text.
        self.instruction = DeviceCredentialTrade.fingerprint(message.error ?? "")
    }

    private static let name = "held-retry-receipts"

    static func read(in folder: URL?) -> Set<Self> {
        let data: Data?
        if let folder { data = try? Data(contentsOf: folder.appending(path: name)) }
        else { data = UserDefaults.standard.data(forKey: name) }
        return data.flatMap { try? JSONDecoder().decode(Set<Self>.self, from: $0) } ?? []
    }

    static func save(_ receipts: Set<Self>, in folder: URL?) {
        guard let data = try? JSONEncoder().encode(receipts) else { return }
        if let folder {
            try? FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
            try? data.write(to: folder.appending(path: name), options: .atomic)
        } else if receipts.isEmpty {
            UserDefaults.standard.removeObject(forKey: name)
        } else {
            UserDefaults.standard.set(data, forKey: name)
        }
    }
}

/// The one startup read, plus the receipt changes and session rows that arrive before it finishes.
/// Everything but the detached file read stays on AppModel's main actor.
final class HeldRetryRestoration {
    let read: Task<Set<HeldRetryOffer>, Never>
    var done: Task<Void, Never>?
    var changes: [(Set<HeldRetryOffer>) -> Set<HeldRetryOffer>] = []
    var reconciliations: [[MachineRef: [Session]]] = []
    var recordsChanges = true

    init(in folder: URL?) {
        read = Task.detached(priority: .utility) { HeldRetryOffer.read(in: folder) }
    }
}

extension AppModel {
    func startHeldRetryRestoration() {
        let restoration = HeldRetryRestoration(in: stateFolder)
        heldRetryRestoration = restoration
        restoration.done = Task { [weak self] in
            let stored = await restoration.read.value
            self?.finishHeldRetryRestoration(stored)
        }
    }

    private func waitForHeldRetryRestoration() async {
        if let done = heldRetryRestoration?.done { await done.value }
    }

    private func finishHeldRetryRestoration(_ stored: Set<HeldRetryOffer>) {
        guard let restoration = heldRetryRestoration else { return }
        var restored = stored
        for change in restoration.changes { restored = change(restored) }
        let reconciliations = restoration.reconciliations
        // Publish without rewriting an unchanged file or recording the restoration as another change.
        restoration.recordsChanges = false
        heldRetryReceipts = restored
        heldRetryRestoration = nil
        if restored != stored { HeldRetryOffer.save(restored, in: stateFolder) }
        for rows in reconciliations { reconcileHeldRetries(rows) }
    }

    /// Apply a change now and replay it over the older disk snapshot if the startup read is still pending.
    /// Unlike a property observer, this also records a clear or removal which is a no-op on the initially empty set.
    func updateHeldRetryReceipts(_ change: @escaping (Set<HeldRetryOffer>) -> Set<HeldRetryOffer>) {
        guard let restoration = heldRetryRestoration else {
            heldRetryReceipts = change(heldRetryReceipts)
            return
        }
        restoration.changes.append(change)
        restoration.recordsChanges = false
        heldRetryReceipts = change(heldRetryReceipts)
        restoration.recordsChanges = true
    }

    /// Managing a held copy belongs to this device's own credential at the hub that advertised it.
    func canManageHeld(_ group: String) -> Bool {
        heldPairing(group) != nil
    }

    private func heldPairing(_ group: String) -> PairedHub? {
        guard let link = link(group), link.features.contains(UndeliveredMessage.agentHoldFeature),
              link.surfaceCapabilitiesConfig == link.config else { return nil }
        return registry.hubs.first { $0.group == group && $0.config.token == link.config.token && $0.deviceID?.isEmpty == false }
    }

    func heldTarget(_ key: SessionKey, _ id: String, row: Session?) -> HeldActionTarget? {
        guard let row, let pairing = heldPairing(key.group) else { return nil }
        let owner = machine(key.machineRef)?.manager ?? row.manager
        return HeldActionTarget(session: key, id: id, manager: owner?.isEmpty == false ? owner : nil,
                                pairing: pairing.id, credential: DeviceCredentialTrade.fingerprint(pairing.config.token))
    }

    func heldRetryDisabled(_ offer: HeldRetryOffer?) -> Bool {
        guard let offer else { return false }
        return heldActionRequests.contains(offer.target) || heldRetryReceipts.contains(offer)
    }

    /// Reconcile only the receipt's own operation, on its paired manager. A paged/filtered list can omit a whole chat.
    func reconcileHeldRetries(_ rows: [MachineRef: [Session]]) {
        if let restoration = heldRetryRestoration {
            restoration.reconciliations.append(rows)
            return
        }
        guard !heldRetryReceipts.isEmpty else { return }
        let remaining = heldRetryReceipts.filter { offer in
            let target = offer.target, key = target.session
            guard let row = rows[key.machineRef]?.first(where: { $0.sessionID == key.sessionID }),
                  heldTarget(key, target.id, row: row) == target else { return true }
            return row.undelivered?.first { $0.id == target.id }.flatMap { HeldRetryOffer(target, $0) } == offer
        }
        if remaining != heldRetryReceipts { updateHeldRetryReceipts { _ in remaining } }
    }

    /// Only the computer being away is recoverable by holding a message. Its manager must still be reachable.
    func offlineAgent(_ session: Session) -> (line: String, canHold: Bool)? {
        #if os(iOS)
        guard !session.assistant, session.canSend, !session.isStopped, let computer = machine(session.machineRef), !computer.online else { return nil }
        let canHold = !session.isTerminalOnly && session.starting != true && offlineManager(of: session) == nil
            && offlineManager(of: computer, group: session.group) == nil && canManageHeld(session.group)
        let line = canHold ? String(localized: "\(computer.name) is offline. Sends when it's back.")
                           : String(localized: "\(computer.name) is offline. Messages can be sent once it's back.")
        return (line, canHold)
        #else
        return nil
        #endif
    }

    /// A card can arrive while offline. Check it once, then persist the exact decision before the hub can claim the ID.
    private func pendingDelivery(_ key: SessionKey, _ msg: PendingMessage) async -> FollowUpDelivery {
        let store = chat(key)
        let index = store.pending.firstIndex { $0.id == msg.id }
        if let index, let saved = store.pending[index].delivery { return saved }
        let delivery = FollowUpDelivery(steer: msg.steer.flatMap { followUpSteer(key, text: msg.text, choice: $0) },
                                        launcher: assistantLaunchers[key], model: assistantModels[key])
        if let index, msg.steer != nil {
            store.pending[index].delivery = delivery
            writeOutbox()
            await CacheWrites.drain()
        }
        return delivery
    }

    /// Sends a pending message, telling apart why it failed: a draft on the computer (an alert offers to clear it), an
    /// open dialog, a failure after typing began (it may have arrived; a retry with the same id cannot double it), or
    /// no answer at all (no network, the hub out of reach, a timeout): then it waits and goes again by itself, which
    /// the same id makes safe too.
    /// Returns nil when the pairing changed while the request was in flight (unpair + re-pair): the reply and every
    /// post-send write are dropped so a late "hub kept it" answer cannot land on the next pairing's same-key session.
    func sendPending(_ key: SessionKey, _ msg: PendingMessage, clearDraft: String? = nil,
                     pairingGeneration: UInt64? = nil) async -> SendOutcome? {
        let generation = pairingGeneration ?? self.pairingGeneration
        let targetStore = chat(key)
        @MainActor func current() -> Bool { pairingStillCurrent(generation) && existingChat(key) === targetStore }
        noteFailure(key, msg.id, nil)
        // Restored outbox entries wait for metadata; opaque IDs do not identify a writable source.
        guard let session = latest(key) else { return .waiting }
        if let effort = effortRequests[key] ?? session.pendingEffort {
            holdForEffort(key, msg.id, effort: effort)
            return .effortWaiting
        }
        if let effort = msg.requiredEffort, session.effort != effort {
            noteFailure(key, msg.id, String(localized: "Thinking effort could not be confirmed. Choose it again before resending."))
            return .failed
        }
        guard session.canSend else {
            noteFailure(key, msg.id, session.sourceSubtitle ?? String(localized: "This session is view-only"))
            return .failed
        }
        guard msg.mayHaveArrived != true else {
            noteFailure(key, msg.id, Self.uncertainDelivery)
            return .failed
        }
        if let away = offlineAgent(session), !away.canHold {
            noteFailure(key, msg.id, away.line)
            return .failed
        }
        #if canImport(PersonaAgentSwitch)
        if let intent = AgentSwitchAdapter.decodeIntent(msg.switchIntent) {
            guard current() else { return nil }
            return await sendSwitchHandoff(key, msg, intent: intent, clearDraft: clearDraft,
                                           pairingGeneration: generation, targetStore: targetStore)
        }
        #endif
        guard let api = api(key.group) else {
            noteFailure(key, msg.id, String(localized: "Can't reach the hub"))
            return .failed
        }
        let socket = socket(key.group)
        let receiptKey = SendReceipt.Key(group: key.group, kind: .message, id: msg.id.uuidString)
        sendReceipts.expect(receiptKey, target: .session(machineID: key.machineID, sessionID: key.sessionID))
        defer { sendReceipts.forget(receiptKey) }
        do {
            // The message's id is its op id too (docs/protocol/protocol.md「Operation receipts」): however often it arrives, the hub
            // types it once. Through a short drop (a hub restart) it keeps trying with that id instead of going to
            // the outbox's clock; once the drop's grace is over the outbox takes it (flushOutbox).
            let delivery = await pendingDelivery(key, msg)
            guard current() else { return nil }
            #if os(iOS)
            let holds = !session.assistant && msg.requiredEffort == nil && canManageHeld(key.group)
            #else
            let holds = false
            #endif
            let effectiveClearDraft = clearDraft ?? msg.editClearDraft
            let reply = try await OpRetry.untilDelivered(keepTrying: { socket?.takesWrites == true }) {
                do {
                    return try await api.sendReply(key, text: msg.text, images: msg.images, launcher: delivery.launcher, model: delivery.model,
                                                   clientMsgID: msg.id.uuidString, clearDraft: effectiveClearDraft, via: msg.via, opID: msg.id,
                                                   holdsAgentMessages: holds, waitForEffort: session.agent == "claude", steer: delivery.steer,
                                                   editGroupID: msg.editGroupID, reuseImagesFromItemID: msg.reuseImagesFromItemID)
                } catch let e as APIError where e.code == OpReceipt.pendingCode {
                    // The first try still runs: its receipt is read until it is through, and nothing goes again.
                    let receiptReply = try await self.outcome(of: msg.id, pending: e, api: api) { socket?.takesWrites == true }
                    return receiptReply
                }
            }
            guard current() else { return nil }
            if reply.kept {
                // The manager kept it. Its row now carries its status to every device.
                keptUndelivered(key, msg.id, reply.undelivered)
                return .kept
            }
            if let i = chat(key).pending.firstIndex(where: { $0.id == msg.id }) { chat(key).pending[i].queuedAt = reply.queued == true ? .now : nil }
            let waits = reply.waitsOnComputer == true
            if waits, visibleSession == key {
                // Sent, but the Agent reads it only after the question on the computer is answered (#5890). Only on
                // that chat's screen: the toast does not name the chat, and an outbox flush can run from anywhere.
                toast = Toast(String(localized: "Sent. The Agent will read it after the question on the computer is answered."))
            }
            return .sent
        } catch let e as APIError where e.code == "effort_change_pending" {
            guard current() else { return nil }
            // The node refused before typing. The operation receipt keeps the refusal under this ID.
            markRefused(key, msg.id, code: e.code)
            guard let effort = e.fields["effort"] else {
                noteFailure(key, msg.id, e.shown ?? e.localizedDescription)
                return .failed
            }
            holdForEffort(key, msg.id, effort: effort)
            return .effortWaiting
        } catch let e as APIError where e.code == "input_draft" {
            guard current() else { return nil }
            Haptics.attention()
            markRefused(key, msg.id, code: e.code)
            noteFailure(key, msg.id, e.shown ?? e.localizedDescription)
            sendRefusal = SendRefusal(key: key, messageID: msg.id, draft: e.fields["draft"] ?? "", clearable: e.fields["clearable"])
            return .failed
        } catch let e as APIError where e.fields["delivered"] == "unknown" || e.code == OpReceipt.unknownCode || e.code == "op_id_reused" {
            guard current() else { return nil }
            // op_id_reused: this id went once with other words (Clear and Send's clear_draft, then a resend of the
            // waiting message without it); what became of that try is the op's to say, as for an unknown outcome.
            let reason = Self.uncertainDelivery
            noteFailure(key, msg.id, reason)
            toast = Toast(reason, style: .error)
            if let i = chat(key).pending.firstIndex(where: { $0.id == msg.id }) { chat(key).pending[i].mayHaveArrived = true }
            followDelivery(key, msg.id)
            return .failed
        } catch where error.isOffline || error.isTimeout || error.isGap {
            guard current() else { return nil }
            return .waiting
        } catch let e as APIError where e.code == "dialog_open" {
            guard current() else { return nil }
            // A dialog holds the computer's terminal (#3752): nothing was typed. Say which one, and open the terminal
            // from here: answering at the computer is no way out for someone away from it.
            Haptics.attention()
            markRefused(key, msg.id, code: e.code)
            let head = e.fields["dialog"]?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            let reason = head.isEmpty ? (e.shown ?? e.localizedDescription) : String(localized: "The terminal is waiting on “\(head)”.")
            noteFailure(key, msg.id, reason)
            toast = Toast(reason, style: .error, action: Toast.Action(title: String(localized: "Open terminal")) { [weak self] in
                self?.terminalAsk = key
            })
            return .failed
        } catch {
            guard current() else { return nil }
            if (error as? APIError)?.fields["delivered"] == "none" { markRefused(key, msg.id, code: (error as? APIError)?.code) } // a dialog open, say
            noteFailure(key, msg.id, error.shown ?? error.localizedDescription)
            show(error)
            return .failed
        }
    }

    /// The row draws a kept send at once, over this phone's own (`followHeld`); the hub supplies its later status. With no
    /// row to say so yet, this phone's own stays drawn, as sent.
    func keptUndelivered(_ key: SessionKey, _ id: UUID, _ kept: UndeliveredMessage?) {
        let onRow = kept != nil && session(key) != nil
        holdForHub(chat(key), id, covered: onRow)
        if let kept, onRow {
            patchListedSession(key) { row in
                var list = row.undelivered ?? []
                if !list.contains(where: { $0.id == kept.id }) { list.append(kept) }
                row.undeliveredSaved.on = !row.tellsUndelivered // what the row left out is still not known
                row.undelivered = list
            }
        } else {
            followHeld(key, session(key)?.undelivered, current: false)
        }
        saveOutbox()
    }

    func retryUndelivered(_ key: SessionKey, _ id: String, shown: HeldRetryOffer? = nil) async {
        await changeUndelivered(key, id, retry: true, target: shown?.target, offer: shown)
    }

    func deleteUndelivered(_ key: SessionKey, _ id: String, target: HeldActionTarget? = nil) async {
        await changeUndelivered(key, id, retry: false, target: target, offer: nil)
    }

    func isStoppingBackgroundUndelivered(_ key: SessionKey) -> Bool {
        stoppingBackgroundUndelivered.contains(key)
    }

    func stopBackgroundUndeliveredError(_ key: SessionKey) -> String? {
        stopBackgroundUndeliveredErrors[key]
    }

    /// Stops running background tasks/monitors for an assistant conversation on explicit owner action and delivers the
    /// queued message (#25101). Single-flight per conversation so repeated taps from bubble or banner never double-submit.
    func stopBackgroundTasksAndSend(_ key: SessionKey, _ id: String) async {
        guard let row = latest(key),
              let message = row.undelivered?.first(where: { $0.id == id }),
              message.isBackgroundBlocked,
              let client = api(key.group) else { return }
        guard !stoppingBackgroundUndelivered.contains(key),
              undeliveredActions[key, default: []].insert(id).inserted else { return }
        stoppingBackgroundUndelivered.insert(key)
        stopBackgroundUndeliveredErrors.removeValue(forKey: key)
        defer {
            stoppingBackgroundUndelivered.remove(key)
            undeliveredActions[key]?.remove(id)
            if undeliveredActions[key]?.isEmpty == true { undeliveredActions.removeValue(forKey: key) }
        }
        do {
            try await client.stopBackgroundTasksAndSend(key, message)
            patchListedSession(key) { row in
                guard var list = row.undelivered else { return }
                for i in list.indices where list[i].id == id || list[i].isBackgroundBlocked {
                    list[i].state = "waiting"
                    list[i].blocker = nil
                    list[i].backgroundTasks = nil
                    list[i].backgroundTasksCount = nil
                    list[i].error = nil
                }
                row.undelivered = list
            }
        } catch {
            if error.isCancellation { return }
            if error.isOffline { notDone(); return }
            if (error as? APIError)?.code == DemoText.code { toast = Toast(DemoText.notSent); return }
            let hasPendingQuestion = !interactions(for: key).isEmpty || latest(key)?.state == .needsYou
            let text = UndeliveredMessage.stopBackgroundTasksRefusalMessage(for: error, hasPendingQuestion: hasPendingQuestion)
            stopBackgroundUndeliveredErrors[key] = text
            toast = Toast(text, style: .error)
            Haptics.error()
        }
    }

    private func changeUndelivered(_ key: SessionKey, _ id: String, retry: Bool, target: HeldActionTarget?, offer: HeldRetryOffer?) async {
        // The existing guards below must see the restored receipt before another Retry or Delete can run.
        await waitForHeldRetryRestoration()
        guard let row = latest(key), let message = row.undelivered?.first(where: { $0.id == id }),
              !retry || message.canRetry, let client = api(key.group) else { return }
        if message.heldForComputer {
            guard let current = heldTarget(key, id, row: row), target == nil || target == current else { return }
            let currentOffer = HeldRetryOffer(current, message)
            guard !retry || (offer == nil || offer == currentOffer) && !heldRetryDisabled(currentOffer) else { return }
            await changeHeld(current, message, retry: retry, api: client.manager(current.manager))
            return
        }
        guard target == nil, undeliveredActions[key, default: []].insert(id).inserted else { return }
        defer {
            undeliveredActions[key]?.remove(id)
            if undeliveredActions[key]?.isEmpty == true { undeliveredActions.removeValue(forKey: key) }
        }
        do {
            if retry {
                try await client.retryUndelivered(key, message)
                patchListedSession(key) { row in
                    guard let i = row.undelivered?.firstIndex(of: message) else { return }
                    row.undelivered?[i].state = "waiting"
                    row.undelivered?[i].error = nil
                }
            } else {
                try await client.deleteUndelivered(key, message)
                dropHeld(key, id)
                patchListedSession(key) { $0.undelivered?.removeAll { $0.id == id } }
                if latest(key)?.undelivered?.contains(where: \.isBackgroundBlocked) != true {
                    stopBackgroundUndeliveredErrors.removeValue(forKey: key)
                }
            }
        } catch { show(error) }
    }

    private func changeHeld(_ target: HeldActionTarget, _ message: UndeliveredMessage, retry: Bool, api: APIClient) async {
        let key = target.session
        guard heldActionRequests.insert(target).inserted else { return }
        do {
            do {
                defer { heldActionRequests.remove(target) }
                if retry { try await api.retryUndelivered(key, message) }
                else {
                    try await api.deleteUndelivered(key, message)
                    dropHeld(key, target.id)
                }
            } catch let error as URLError where retry && (error.isTimeout || error.code == .networkConnectionLost) {
                // The manager may already have checked the chat. Reconcile its instruction before allowing another Retry.
            }
            let row = latest(key)
            let stillHere = heldTarget(key, target.id, row: row) == target
            if !retry {
                if stillHere { patchListedSession(key) { $0.undelivered?.removeAll { $0.id == target.id } } }
                updateHeldRetryReceipts { receipts in receipts.filter { $0.target != target } }
                return
            }
            guard let offer = HeldRetryOffer(target, message),
                  registry.hubs.contains(where: { $0.id == target.pairing && DeviceCredentialTrade.fingerprint($0.config.token) == target.credential })
            else { return }
            // The POST belongs to this pairing even if its chat is no longer showing. A push on this same
            // target may already have replaced or removed its instruction while the request was in flight.
            if stillHere, row?.undelivered?.first(where: { $0.id == target.id }).flatMap({ HeldRetryOffer(target, $0) }) != offer { return }
            updateHeldRetryReceipts { $0.union([offer]) }
            guard stillHere, let row else { return }
            // The lookup may lag a push about another device's actions. Update only the operation we asked about
            // and keep a change to that operation which landed during the read. A missing session can be temporary.
            let previous = row.undelivered?.first { $0.id == target.id }
            guard let fresh = try await api.sessionListDetail(key, title: row.title),
                  heldTarget(key, target.id, row: latest(key)) == target, heldRetryReceipts.contains(offer),
                  latest(key)?.undelivered?.first(where: { $0.id == target.id }) == previous else { return }
            let next = fresh.undelivered?.first { $0.id == target.id }
            guard next.flatMap({ HeldRetryOffer(target, $0) }) != offer else { return }
            patchListedSession(key) { row in
                guard let index = row.undelivered?.firstIndex(where: { $0.id == target.id }) else { return }
                if let next { row.undelivered?[index] = next }
                else { row.undelivered?.remove(at: index) }
            }
            updateHeldRetryReceipts { $0.subtracting([offer]) }
        } catch {
            if heldTarget(key, target.id, row: latest(key)) == target { show(error) }
        }
    }

    private func holdForEffort(_ key: SessionKey, _ id: UUID, effort: String) {
        guard let i = chat(key).pending.firstIndex(where: { $0.id == id }) else { return }
        chat(key).pending[i].requiredEffort = effort
    }

    func noteFailure(_ key: SessionKey, _ id: UUID, _ reason: String?) {
        guard let i = chat(key).pending.firstIndex(where: { $0.id == id }) else { return }
        chat(key).pending[i].failure = reason
        if reason == nil { chat(key).pending[i].failureCode = nil }
    }

    /// Readies a message for another try. It keeps its id: nothing of it went in, so the hub runs that id again, and a
    /// copy that did go in after all is never typed twice. An Agent switch it carried starts over with it.
    func readyAgain(_ msg: inout PendingMessage) {
        msg.refused = nil
        msg.mayHaveArrived = nil
        msg.switchDispatched = nil
    }

    /// The hub answered that nothing of this message went in: the next try is another one (`retry`).
    func markRefused(_ key: SessionKey, _ id: UUID, code: String? = nil) {
        if let i = chat(key).pending.firstIndex(where: { $0.id == id }) {
            chat(key).pending[i].refused = true
            chat(key).pending[i].failureCode = code
        }
    }

    /// The user chose Clear and Send: the node clears that draft (only if the box still shows it) and sends.
    func clearDraftAndSend(_ r: SendRefusal) {
        guard let msg = chat(r.key).pending.first(where: { $0.id == r.messageID }) else { return }
        retry(r.key, msg, clearDraft: r.clearable)
    }

    private static let draftsName = "drafts"

    static func savedDrafts(in folder: URL? = nil) -> [SessionKey: String] {
        let list = StateCache.load(draftsName, as: [SavedDraft].self, in: folder) ?? []
        return Dictionary(list.map { ($0.key, $0.text) }, uniquingKeysWith: { a, _ in a })
    }

    func saveDrafts() {
        draftWriter.run { [weak self] in
            guard let self else { return }
            // Queue the writes on the same serial queue as `removeDraftFilesInWriteOrder` so a save already in
            // flight cannot land after the cleanup of a Disconnect All Hubs (#unpair-edit-drafts).
            let drafts = self.drafts.filter { !$0.value.isEmpty }
            let editDrafts = self.editDrafts
            let folder = self.stateFolder
            let draftsName = Self.draftsName
            let editDraftsName = Self.editDraftsName
            CacheWrites.enqueue {
                StateCache.saveNow(draftsName, drafts.map { SavedDraft(key: $0.key, text: $0.value) }, in: folder)
                StateCache.saveNow(editDraftsName, editDrafts.map { SavedEditDrafts(key: $0.key, texts: $0.value) }, in: folder)
            }
        }
    }

    private static let editDraftsName = "edit-drafts"

    /// Deletes both draft files after every write already queued for them, in write order.
    static func removeDraftFilesInWriteOrder(in folder: URL?) {
        StateCache.removeInWriteOrder(draftsName, in: folder)
        StateCache.removeInWriteOrder(editDraftsName, in: folder)
    }

    /// Fences off queued draft writes, then deletes both draft files before returning. `unpair()` must call this before
    /// it persists the empty pairing: a kill right after sign-out then cannot cold-start into the old hub's drafts.
    static func removeDraftFilesSynchronously(in folder: URL?) {
        let draftsName = Self.draftsName
        let editDraftsName = Self.editDraftsName
        CacheWrites.syncBarrier {
            StateCache.removeNow(draftsName, in: folder)
            StateCache.removeNow(editDraftsName, in: folder)
        }
    }

    static func savedEditDrafts(in folder: URL? = nil) -> [SessionKey: [String: String]] {
        let list = StateCache.load(editDraftsName, as: [SavedEditDrafts].self, in: folder) ?? []
        return Dictionary(list.map { ($0.key, $0.texts) }, uniquingKeysWith: { a, _ in a })
    }

    /// `text` nil removes the draft. Returns the new globally unique revision, or nil when the entry is removed or the
    /// write changed nothing. Revision numbers are never reused: deleting and rewriting the same message mints a fresh
    /// number, so an in-flight old claim cannot match the new draft.
    @discardableResult
    func keepEditDraft(_ text: String?, of itemID: String, in key: SessionKey) -> UInt64? {
        var texts = editDrafts[key] ?? [:]
        guard texts[itemID] != text else { return editDraftVersions[key]?[itemID] }
        var versions = editDraftVersions[key] ?? [:]
        if let text {
            texts[itemID] = text
            nextEditDraftVersion += 1
            versions[itemID] = nextEditDraftVersion
        } else {
            texts[itemID] = nil
            versions[itemID] = nil
        }
        editDrafts[key] = texts.isEmpty ? nil : texts
        editDraftVersions[key] = versions.isEmpty ? nil : versions
        return versions[itemID]
    }

    /// The current revision token, or nil when this process never wrote the entry (loaded from disk).
    func editDraftVersion(_ key: SessionKey, _ itemID: String) -> UInt64? {
        editDraftVersions[key]?[itemID]
    }

    /// Adopts the token of a draft loaded from disk, minting a fresh global one when it has none. Returns nil when there
    /// is no draft entry.
    @discardableResult
    func adoptEditDraftVersion(_ key: SessionKey, _ itemID: String) -> UInt64? {
        if let current = editDraftVersions[key]?[itemID] { return current }
        guard editDrafts[key]?[itemID] != nil else { return nil }
        nextEditDraftVersion += 1
        var versions = editDraftVersions[key] ?? [:]
        versions[itemID] = nextEditDraftVersion
        editDraftVersions[key] = versions
        return nextEditDraftVersion
    }

    /// Removes the draft only while it is still the exact text and the revision this editor holds. A nil revision never
    /// matches, and a newer layer's revision (even on identical text) is untouched.
    func clearEditDraft(_ expectedText: String, revision: UInt64?, of itemID: String, in key: SessionKey) {
        guard let revision,
              var texts = editDrafts[key],
              texts[itemID] == expectedText,
              editDraftVersions[key]?[itemID] == revision else { return }
        texts[itemID] = nil
        editDrafts[key] = texts.isEmpty ? nil : texts
        if var versions = editDraftVersions[key], versions[itemID] != nil {
            versions[itemID] = nil
            editDraftVersions[key] = versions.isEmpty ? nil : versions
        }
    }
}

extension AppModel {
    private static let contextsName = "composer-contexts"

    static func savedContexts(in folder: URL? = nil) -> [SessionKey: [ContextRef]] {
        let list = StateCache.load(contextsName, as: [SavedContexts].self, in: folder) ?? []
        return Dictionary(list.map { ($0.key, $0.refs) }, uniquingKeysWith: { a, _ in a })
    }

    func saveContexts() {
        contextWriter.run { [weak self] in
            guard let self else { return }
            StateCache.save(Self.contextsName, self.composerContexts.filter { !$0.value.isEmpty }.map { SavedContexts(key: $0.key, refs: $0.value) }, in: self.stateFolder)
        }
    }

    private static let commentsName = "composer-comments"

    static func savedComments(in folder: URL? = nil) -> [SessionKey: [MessageComment]] {
        let list = StateCache.load(commentsName, as: [SavedComments].self, in: folder) ?? []
        return Dictionary(list.map { ($0.key, $0.comments) }, uniquingKeysWith: { a, _ in a })
    }

    func saveComments() {
        commentWriter.run { [weak self] in
            guard let self else { return }
            StateCache.save(Self.commentsName, self.composerComments.filter { !$0.value.isEmpty }.map { SavedComments(key: $0.key, comments: $0.value) }, in: self.stateFolder)
        }
    }

    nonisolated static func marks(_ drafts: [SessionKey: String], _ contexts: [SessionKey: [ContextRef]],
                                  _ comments: [SessionKey: [MessageComment]] = [:]) -> Set<SessionKey> {
        Set(drafts.filter { !$0.value.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }.keys)
            .union(contexts.filter { !$0.value.isEmpty }.keys)
            .union(comments.filter { !$0.value.isEmpty }.keys)
    }

    /// `draftMarks` from the drafts, quotes and comments, set only when it differs.
    func markDrafts() {
        let now = Self.marks(drafts, composerContexts, composerComments)
        if now != draftMarks { draftMarks = now }
    }
}

private nonisolated struct SavedComments: Codable, Sendable {
    var key: SessionKey
    var comments: [MessageComment]
}

private nonisolated struct SavedContexts: Codable, Sendable {
    var key: SessionKey
    var refs: [ContextRef]
}

private nonisolated struct SavedDraft: Codable, Sendable {
    var key: SessionKey
    var text: String
}

private nonisolated struct SavedEditDrafts: Codable, Sendable {
    var key: SessionKey
    var texts: [String: String]
}

extension View {
    /// The alert for a send the computer refused because of a draft in its input box.
    func sendRefusalAlert(_ model: AppModel) -> some View {
        alert(String(localized: "There's Text in the Computer's Input Box"), isPresented: Binding(
            get: { model.sendRefusal != nil },
            set: { if !$0 { model.sendRefusal = nil } }
        ), presenting: model.sendRefusal) { r in
            if r.clearable != nil {
                Button("Clear and Send") { model.clearDraftAndSend(r); model.sendRefusal = nil }
            }
            Button("Not Now", role: .cancel) { model.sendRefusal = nil }
        } message: { r in
            let shown = r.draft.count > 200 ? String(r.draft.prefix(200)) + "…" : r.draft
            Text(r.clearable != nil
                 ? String(localized: "“\(shown)”\\nYour message wasn’t sent so it wouldn’t merge with this text. Clear it on the computer and send?")
                 : String(localized: "“\(shown)”\\nYour message wasn’t sent so it wouldn’t merge with this text. Deal with it on the computer, then tap the exclamation mark next to your message to resend."))
        }
    }
}
