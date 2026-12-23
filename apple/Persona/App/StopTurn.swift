import Foundation
import PersonaWire

extension AppModel {
    /// Stop: asked once, for one that is still on its way too (the row and the chat both offer it), and answered or failed
    /// within `OpRetry.stopLimit`, as the web app does (`interruptAgent`). It is never asked again by itself: another turn
    /// may run by then, and only the owner can tell whether that one is to stop.
    func interrupt(_ key: SessionKey) async {
        guard session(key)?.canInterrupt == true, let api = api(key.group), interrupting.insert(key).inserted else { return }
        defer { interrupting.remove(key) }
        do {
            try await api.interrupt(key, clock: clock)
            Haptics.tap()
        } catch { notInterrupted(error) }
    }

    /// Said for a gap too, which `show` leaves to the title or to the next try: nothing takes over a Stop, the agent works on.
    private func notInterrupted(_ error: Error) {
        guard error.isGap || error.isTimeout else { return show(error) }
        toast = Toast(String(localized: "Couldn't interrupt. If it's still working, try again."), style: .error)
        Haptics.error()
    }
}
