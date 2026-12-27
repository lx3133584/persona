import Foundation
import PersonaWire

/// What is wrong with a computer, as its card says it and Machines orders it: the web's `machineAlerts` and `concernOf`
/// (`web/src/lib/machine-alerts.ts`). spec/fixtures/machine-status holds the cases the web replays too.
nonisolated struct MachineStatus: Equatable, Sendable {
    /// Its card's chips, worst first: values too high now, then launchers that fail.
    var alerts: [MetricAlert] = []
    /// The worst of its values: what Machines' summary counts as running high.
    var reading = MetricLevel.normal
    /// The worst of all that is wrong with it, a failed update included (its row says that one): where its card goes.
    var level = MetricLevel.normal

    /// `launchers`: how many fail there (`LauncherFaultsLoader`). A computer that waits to be confirmed, was never connected
    /// or is offline with its assistant (`managerOffline`) says that instead.
    init(_ m: Machine, metrics: MachineMetrics?, launchers: Int = 0, managerOffline: Bool = false) {
        guard !m.isPending, !m.neverConnected, !managerOffline else { return }
        let values = Self.sample(m, metrics).map { MetricAlert.of($0, cores: (metrics?.system ?? m.system)?.cores) } ?? []
        reading = values.first?.level ?? .normal
        alerts = values + [MetricAlert.launchers(launchers)].compactMap { $0 }
        level = max(alerts.map(\.level).max() ?? .normal, m.deployFailure == nil ? .normal : .warning)
    }

    /// Its values now; nil while it is offline, or online again with the values from before it went away
    /// (`metrics.online` false): what it last sent says nothing about now. A sample without the memory's total takes the
    /// computer's, as the web's `readings` does.
    static func sample(_ m: Machine, _ metrics: MachineMetrics?) -> MetricSample? {
        guard m.online, let metrics, metrics.online else { return nil }
        return metrics.latest?.fillingMemory(memory(m, metrics))
    }

    /// The memory the computer has, from its metrics or else the list; nil when neither says.
    static func memory(_ m: Machine?, _ metrics: MachineMetrics?) -> Int64? {
        [metrics?.system?.memory, m?.system?.memory].compactMap { $0 }.first { $0 > 0 }
    }

    /// The total its memory charts are shares of: the last sample's own, else the computer's; 0 while neither is known.
    static func memoryTotal(_ m: Machine?, _ metrics: MachineMetrics?) -> Double {
        let own = metrics?.latest?.memTotal ?? 0
        return Double(own > 0 ? own : memory(m, metrics) ?? 0)
    }
}

extension Machine {
    /// The word for a computer an update or a switch to Persona Link disconnected (`disconnectExpected`).
    static var returningWord: String {
        String(localized: "machine.returning", defaultValue: "Reconnecting", comment: "A computer's state while an update restarts Persona on it or it is moved to Persona Link: not Offline, it comes back by itself")
    }

    /// The word for a computer that is not connected.
    var awayWord: String { away(String(localized: "Offline [Machine Entity be1b4f]")) }

    /// `sentence`, which says something waits for this offline computer, or just the word while it comes back by itself.
    func away(_ sentence: String) -> String { disconnectExpected ? Self.returningWord : sentence }

    /// Whether its page offers Reconnect while it is not connected: not while it comes back by itself, waits to be
    /// confirmed, or is offline with its assistant (Reconnect goes through that one).
    func offersReconnect(managerOffline: Bool) -> Bool { !online && !disconnectExpected && !isPending && !managerOffline }
}
