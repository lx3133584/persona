import Foundation

extension HubRoute {
    /// Addresses that failed a recheck while the socket was connected, each waiting before the next one on the same
    /// network path (#41143): 30 s, then 1, 2, 5 and 10 minutes. An address that never answers on this network (a home
    /// network's address over cellular) was asked again on every path update and waited out the 3 s timeout each time.
    ///
    /// Only the rechecks wait (`AppModel.recheckDirectRoutes`): a dial (the socket dropped, a reconnect, the app back in
    /// front) still tries every address at once. A real path change, coming back to the app, the person's Retry and the
    /// address answering clear it. Never persisted; one per hub link.
    struct Backoff {
        static let steps: [Duration] = [.seconds(30), .seconds(60), .seconds(120), .seconds(300), .seconds(600)]

        private var waits: [String: (failures: Int, until: ContinuousClock.Instant)] = [:]

        /// Whether `candidate` still waits at `now`.
        func waiting(_ candidate: Candidate, at now: ContinuousClock.Instant) -> Bool {
            waits[HubRoute.key(candidate.url)].map { now < $0.until } ?? false
        }

        /// What a recheck found: an answer clears the address's wait, a failure doubles it (up to the last step); an
        /// unknown outcome (cut short by the background) changes nothing.
        mutating func record(_ tried: [Tried], at now: ContinuousClock.Instant) {
            for attempt in tried {
                let key = HubRoute.key(attempt.candidate.url)
                switch attempt.outcome {
                case .answers: waits[key] = nil
                case .unknown: continue
                case .untrusted, .notYourHub, .unreachable:
                    let failures = (waits[key]?.failures ?? 0) + 1
                    waits[key] = (failures, now.advanced(by: Self.steps[min(failures, Self.steps.count) - 1]))
                }
            }
        }

        mutating func clear() { waits = [:] }

        var isEmpty: Bool { waits.isEmpty }
    }
}
