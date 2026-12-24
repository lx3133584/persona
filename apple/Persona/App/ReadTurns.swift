import Foundation

/// Which of the reads that are out for one thing may still write what it got: a launcher's models
/// (`RunningModelLists`), the hubs' quotas (`UsageWindowsStore`). Only the one asked last, while someone still waits for
/// it and the hub is still the one it was asked of (`AppModel.link`, which a new credential replaces and a new address
/// does not). An answer can take more than a minute, long enough for a later read to be asked and answered first.
struct ReadTurns {
    struct Turn {
        fileprivate let key: String
        fileprivate let number: Int
    }

    enum Ending {
        /// It writes what it got, or says it failed.
        case stands
        /// Nobody waits for it, or its hub was replaced: it writes nothing, and the next one need not wait.
        case dropped
        /// A later read was asked: answered or failed, it changes nothing, the later one's state neither.
        case superseded
    }

    private var last: [String: Int] = [:]
    private var count = 0

    /// A read of `key` is asked: the ones still out no longer write.
    mutating func begin(_ key: String = "") -> Turn {
        count += 1
        last[key] = count
        return Turn(key: key, number: count)
    }

    func isLast(_ turn: Turn) -> Bool { last[turn.key] == turn.number }

    /// How a read ends, asked in its own task. `sameHub`: what it was asked of is still there.
    func ending(_ turn: Turn, sameHub: Bool) -> Ending {
        guard isLast(turn) else { return .superseded }
        return sameHub && !Task.isCancelled ? .stands : .dropped
    }
}
