import Foundation
import Observation
import UIKit
import UserNotifications

/// The number on the app's icon on the home screen (#5824; Apple Vision Pro runs the same): the Agents that wait for the
/// user and Persona's cards. The Inbox's unread items are not in it. The system clears the icon at zero, and when neither
/// part is known.
nonisolated enum AppIconBadge {
    /// How long a change waits for the ones after it before the icon is set: pushes land in bursts, and a number on
    /// the icon is not watched tick by tick (docs/apple/performance.md P7).
    static let coalesce: TimeInterval = 0.25

    /// The tabs' sum, used only for a hub that lacks counts.
    static func count(_ tabs: TabBadges, paired: Bool) -> Int {
        guard paired else { return 0 }
        return max(0, tabs.assistant ?? 0) + max(0, tabs.agents ?? 0)
    }

    /// The Dock's label: none at zero.
    static func label(_ n: Int) -> String? { n > 0 ? "\(n)" : nil }

    /// One serial queue: numbers set one after another reach the system in that order. Off the main actor, as
    /// `setBadgeCount` is a call to the notification daemon (docs/apple/performance.md P1). Without the user's
    /// permission for badges (asked with the notifications, `PushRegistrar`) the system shows nothing.
    private static let queue = DispatchQueue(label: "persona.app-icon-badge", qos: .utility)

    @MainActor static func show(_ n: Int) {
        queue.async { UNUserNotificationCenter.current().setBadgeCount(n) }
    }
}

/// Keeps the icon's number in step with the tabs while the app runs, window open or not. The app sets it itself, so a
/// build without remote push has it too; while the app is not running the icon keeps the last number set.
@MainActor final class AppIconBadgeWatcher {
    static let shared = AppIconBadgeWatcher(wait: AppIconBadge.coalesce, show: AppIconBadge.show)

    private let wait: TimeInterval
    private let show: @MainActor (Int) -> Void
    private var read: (() -> Int)?
    /// The number last handed to the system; nil before the first.
    private(set) var shown: Int?

    init(wait: TimeInterval, show: @escaping @MainActor (Int) -> Void) {
        self.wait = wait
        self.show = show
    }

    func start(_ model: AppModel) {
        start { model.appIconCount() }
    }

    /// Reads the total again after a burst of changes and tells the system only when the number moves.
    func start(reading read: @escaping () -> Int) {
        guard self.read == nil else { return }
        self.read = read
        observe()
        // A number set before the user allowed badges (the question comes after pairing, when the counts arrive) is
        // dropped; the answer, or the Badges switch turned on in Settings, brings the app back to the front.
        NotificationCenter.default.addObserver(forName: UIApplication.didBecomeActiveNotification, object: nil, queue: .main) {
            @Sendable [weak self] _ in MainActor.assumeIsolated { self?.resend() }
        }
    }

    /// Tells the system the current number again, moved or not.
    func resend() {
        guard let shown else { return }
        show(shown)
    }

    private func observe() {
        guard let read else { return }
        let n = withObservationTracking(read) { [weak self, wait] in
            // Called once, before the change lands: whatever else changes until the read below is taken with it.
            DispatchQueue.main.asyncAfter(deadline: .now() + wait) { MainActor.assumeIsolated { self?.observe() } }
        }
        guard n != shown else { return }
        shown = n
        show(n)
    }
}
