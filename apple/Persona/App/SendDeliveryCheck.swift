import Foundation
import PersonaWire

// A message nobody answered for (`mayHaveArrived`): the hub is asked again by itself what became of it, on the same
// schedule as the web app (Shared/SendDelivery.swift). Only reads: nothing here sends a message again.

extension AppModel {
    static var uncertainDelivery: String {
        String(localized: "It may have reached the computer already. Check the chat before sending it again.")
    }

    /// The answer of a send whose first try still runs, read from its receipt. Throws what the send ended with, or
    /// `OpReceipt.unknownCode` when nobody learns it; `pending` again once `keepTrying` says stop (the link is gone: the
    /// message waits, and goes with the same id once it is back).
    func outcome(of id: UUID, pending: APIError, api: APIClient, keepTrying: () -> Bool) async throws -> APIClient.SendReply {
        var elapsed: TimeInterval = 0, n = 0
        while let gap = SendDelivery.gap(n, elapsed: elapsed) {
            try? await clock.sleep(for: .seconds(gap))
            guard keepTrying(), !Task.isCancelled else { throw pending }
            n += 1
            elapsed += gap
            guard let receipt = try? await api.opReceipt(id) else { continue }
            switch receipt.shows {
            case .waiting: continue
            case .sent, .kept:
                var reply = receipt.result?.body.flatMap { try? JSON.decoder.decode(APIClient.SendReply.self, from: $0) } ?? APIClient.SendReply()
                // the hub's word goes before the first answer's: one the manager kept may have been delivered since
                reply.delivered = receipt.shows == .kept ? "later" : "yes"
                if receipt.stays { reply.queued = true }
                return reply
            case .failed: throw receipt.refusal ?? APIError(status: 502, message: String(localized: "Not sent. Tap to resend"), fields: ["delivered": "none"])
            case .inDoubt: throw APIError(status: 202, message: Self.uncertainDelivery, fields: ["code": OpReceipt.unknownCode])
            }
        }
        throw APIError(status: 202, message: Self.uncertainDelivery, fields: ["code": OpReceipt.unknownCode])
    }

    /// `failed` for a message shown as sent: its computer had queued it, and let go of it without putting it in. The
    /// hub's receipt says so, and settles it as not sent.
    func messageLetGo(_ receipt: SendReceipt) {
        guard receipt.state == .failed, case .session(let machineID, let sessionID) = receipt.target,
              let id = UUID(uuidString: receipt.key.id) else { return }
        let key = SessionKey(group: receipt.key.group, machineID: machineID, sessionID: sessionID)
        guard existingChat(key) != nil else { return }
        lostSight(key, id)
    }

    /// A message shown as sent of which nobody can say any more that it is: in doubt until its receipt says.
    private func lostSight(_ key: SessionKey, _ id: UUID) {
        guard let i = chat(key).pending.firstIndex(where: { $0.id == id && $0.state == .sent }) else { return }
        chat(key).pending[i].mayHaveArrived = true
        noteFailure(key, id, Self.uncertainDelivery)
        settleSend(key, id, .failed)
        followDelivery(key, id)
    }

    /// Every message still in doubt, once its hub's link is up (an app restart, a reconnect), and those a computer may
    /// have held and given up meanwhile.
    func followDeliveries() {
        for (key, store) in chats where isLive(key.group) {
            for msg in store.pending where msg.mayHaveArrived == true { followDelivery(key, msg.id) }
            // not one just sent: its computer's word that it holds the message can still be on the way to the hub
            for msg in store.pending where msg.state == .sent && (msg.queuedAt ?? .now) < Date().addingTimeInterval(-60) {
                Task { await staysQueued(key, msg.id) }
            }
        }
    }

    /// Whether a sent message is still on the computer that took it as queued (a Codex App chat's turn can take hours):
    /// its bubble stays, and the hub is asked again in a minute, for a week. One that did not go in, or of which nobody
    /// knows, stops being shown as sent here; one that went on has no more to wait for than any sent message.
    @discardableResult
    func staysQueued(_ key: SessionKey, _ id: UUID) async -> Bool {
        func queued() -> Int? { chat(key).pending.firstIndex { $0.id == id && $0.state == .sent && $0.queuedAt != nil } }
        guard let i = queued(), let at = chat(key).pending[i].queuedAt else { return false }
        if at < Date().addingTimeInterval(-Self.queuedWait) {
            chat(key).pending.remove(at: i)
            saveOutbox()
            return false
        }
        guard isLive(key.group), let api = api(key.group) else { return true } // nobody to ask now
        let receipt: SendDelivery.Receipt?
        do { receipt = try await api.opReceipt(id) } catch { return true }
        guard let i = queued() else { return false } // its copy came meanwhile, or its notice
        if let receipt, receipt.shows != .sent {
            if !settleDelivery(key, id, receipt) { lostSight(key, id) }
            return false
        }
        if receipt?.stays == true { return true }
        chat(key).pending[i].queuedAt = nil
        saveOutbox()
        return false
    }

    /// Asks after one message in doubt until the hub knows, the message is gone or resent, or its time is up. An engine
    /// switch's hand-off is settled by the switch (`AgentSwitchCoordinator`), not here.
    func followDelivery(_ key: SessionKey, _ id: UUID) {
        func inDoubt() -> Bool {
            chat(key).pending.contains { $0.id == id && $0.mayHaveArrived == true && $0.switchIntent == nil }
        }
        guard inDoubt(), followingDeliveries.insert(id).inserted else { return }
        Task {
            defer { followingDeliveries.remove(id) }
            var elapsed: TimeInterval = 0, n = 0
            while let gap = SendDelivery.gap(n, elapsed: elapsed) {
                try? await clock.sleep(for: .seconds(gap))
                guard !Task.isCancelled, inDoubt(), isLive(key.group), let api = api(key.group) else { return } // `flushOutbox` asks again once connected
                n += 1
                elapsed += gap
                do {
                    guard let receipt = try await api.opReceipt(id) else { return } // no such operation: Resend is the user's call
                    guard inDoubt() else { return }
                    if settleDelivery(key, id, receipt) { return }
                } catch { continue }
            }
        }
    }

    /// Shows what the hub says became of a message in doubt. False: it does not know yet.
    @discardableResult
    func settleDelivery(_ key: SessionKey, _ id: UUID, _ receipt: SendDelivery.Receipt) -> Bool {
        guard let i = chat(key).pending.firstIndex(where: { $0.id == id }) else { return true }
        switch receipt.shows {
        case .waiting, .inDoubt: return false
        case .sent:
            chat(key).pending[i].mayHaveArrived = nil
            chat(key).pending[i].queuedAt = receipt.stays ? chat(key).pending[i].queuedAt ?? .now : nil
            noteFailure(key, id, nil)
            agentSwitch.noteSendEchoed(key, id: id)
            settleSend(key, id, .sent)
        case .kept:
            keptUndelivered(key, id, nil)
        case .failed:
            chat(key).pending[i].mayHaveArrived = nil
            markRefused(key, id, code: receipt.refusal?.code)
            noteFailure(key, id, receipt.refusal.map { $0.shown ?? $0.localizedDescription } ?? String(localized: "Not sent. Tap to resend"))
            settleSend(key, id, .failed)
        }
        return true
    }
}
