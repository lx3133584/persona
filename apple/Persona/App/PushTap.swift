import Foundation
import UserNotifications

/// What tapping a push opens, first to last, as the web's service worker reads it (`pushUrl`, web/src/lib/sw-push.ts;
/// both replay spec/fixtures/push-open): the page it names, else its conversation, the card of no conversation, the
/// to-do. The web has a page for each; the app goes on to the next where it has none. A push about none of them only
/// brings the app forward.
nonisolated struct PushTap: Sendable, Equatable {
    enum Target: Sendable, Equatable {
        /// The app path the push names (`PushLink.path`).
        case page(String)
        case session(PushRef)
        /// An interaction's id.
        case card(String)
        case todo(String)
    }

    var targets: [Target]
    /// A turn that finished opens at its answer; a card's conversation at the card.
    var latestAnswer: Bool
    /// The hub that sent it and the group whose key opened it, when it says.
    var hubID: String?
    var keyGroup: String?

    init(_ info: [AnyHashable: Any]) {
        let card = Self.text(info["interaction_id"])
        targets = [PushLink.path(info).map(Target.page), PushRef(info).map(Target.session),
                   card.map(Target.card), NotificationWithdrawal.todoID(in: info).map(Target.todo)].compactMap(\.self)
        latestAnswer = card == nil
        hubID = Self.text(info["hub_id"])
        keyGroup = PushCrypto.group(from: info)
    }

    /// What a response to the push opens: a plain tap, what it is about; nil for one about nothing the app has a page for, for a
    /// dismissal, and for a button, which does what it says.
    static func opened(_ info: [AnyHashable: Any], action: String) -> PushTap? {
        guard action == UNNotificationDefaultActionIdentifier else { return nil }
        let tap = PushTap(info)
        return tap.targets.isEmpty ? nil : tap
    }

    private static func text(_ value: Any?) -> String? { (value as? String).flatMap { $0.isEmpty ? nil : $0 } }
}

extension AppModel {
    /// Opens the first of a tapped push's targets the app has, the way a link from outside the app opens; when it has none
    /// of them the user is told. The hub on screen stays: a page of another hub opens where a link to it would.
    func openPush(_ tap: PushTap) {
        guard let target = tap.targets.first else { return }
        if case .session = target {} else if registryUnreadable {
            deferredPush = tap // launched before the first unlock: opened once the pairings read
            return
        }
        let next: @MainActor () -> Void = { [weak self] in
            var rest = tap
            rest.targets.removeFirst()
            guard rest.targets.isEmpty else { self?.openPush(rest); return }
            self?.toast = Toast(String(localized: "Couldn’t open what this notification is about"), style: .error)
        }
        if !open(target, of: tap, elsewhere: next) { next() }
    }

    /// The pairings read now: the push tapped before then opens.
    func resumePush() {
        guard let tap = deferredPush else { return }
        deferredPush = nil
        openPush(tap)
    }

    /// False: the app has no such page. `elsewhere`: it turned out so later (`openConversationByID`).
    private func open(_ target: PushTap.Target, of tap: PushTap, elsewhere: @escaping @MainActor () -> Void) -> Bool {
        switch target {
        case .page(let path):
            if let url = PushLink.moduleURL(path), Modules.registry.handle(url) { return true } // a module's own page comes first
            guard let page = PushLink.page(path), let group = pageGroup(tap) else { return false }
            return openOutsidePage(page, group: group, elsewhere: elsewhere)
        case .session(let ref):
            openExternal(machineID: ref.machine, sessionID: ref.session, group: ref.sourceGroup(self), latestAnswer: tap.latestAnswer)
            return true
        case .card(let id):
            guard let group = pageGroup(tap, card: id) else { return false }
            presentLinkSheet(.card(id: id, group: group))
            return true
        case .todo(let id):
            guard let group = pageGroup(tap) else { return false }
            return openOutsidePage(.todo(id: id), group: group)
        }
    }

    /// The group whose page a push opens: the one it came from, else, when it does not say, the one that has its card, or
    /// the one on screen. Nil: it came from a hub this device is not paired with.
    private func pageGroup(_ tap: PushTap, card: String? = nil) -> String? {
        var info: [AnyHashable: Any] = [:]
        if let hubID = tap.hubID { info["hub_id"] = hubID }
        if let keyGroup = tap.keyGroup { info[PushCrypto.groupKey] = keyGroup }
        if let group = pushGroup(info) { return group }
        guard info.isEmpty else { return nil }
        return card.flatMap { id in pendingInteractions.first { $0.id == id }?.group } ?? hub?.group
    }
}
