import Foundation
import PersonaWire

// One conversation's sends go one at a time, in the order they were written (the web app's `inSendOrder`): two requests
// in flight can reach the hub in either order. A send that is still trying through a gap holds the later ones back; one
// that went to the outbox takes them with it (`AppModel.waitsBehindAnother`).

@MainActor
final class SendTurns {
    /// A place in a conversation's line, taken when the message is written.
    final class Turn {
        fileprivate let key: SessionKey
        fileprivate var before: Turn?
        fileprivate var over = false
        fileprivate var next: [CheckedContinuation<Void, Never>] = []

        fileprivate init(_ key: SessionKey, after before: Turn?) {
            self.key = key
            self.before = before
        }
    }

    private var last: [SessionKey: Turn] = [:]

    func take(_ key: SessionKey) -> Turn {
        let turn = Turn(key, after: last[key])
        last[key] = turn
        return turn
    }

    /// Runs `send` once every earlier turn of the conversation is over, however it ended.
    func run<T>(_ turn: Turn, _ send: () async throws -> T) async rethrows -> T {
        if let before = turn.before, !before.over { await withCheckedContinuation { before.next.append($0) } }
        turn.before = nil
        defer { end(turn) }
        return try await send()
    }

    private func end(_ turn: Turn) {
        turn.over = true
        if last[turn.key] === turn { last[turn.key] = nil }
        for waiting in turn.next { waiting.resume() }
        turn.next = []
    }
}
