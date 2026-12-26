import Foundation
import Observation
import PersonaWire

/// One launcher's health on one computer in the hub's list of all (`GET /api/v1/launchers/health`, docs/server/launcher-health.md),
/// with what tells whether it fails now: the web's `LauncherHealthRecord` and `launcherFailing` (`web/src/lib/machine-alerts.ts`).
nonisolated struct LauncherHealthRecord: Decodable, Hashable, Sendable {
    var machine: String
    var launcher: String
    var agent: String?
    var state: String
    var kind: String?
    var checkedAt: Date?
    var resetsAt: Date?
    var limitResets: [Date]

    private enum CodingKeys: String, CodingKey {
        case machine, launcher, agent, state, kind
        case checkedAt = "checked_at", resetsAt = "resets_at", limitResets = "limit_resets"
    }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        machine = try c.decode(String.self, forKey: .machine)
        launcher = (try? c.decodeIfPresent(String.self, forKey: .launcher)) ?? ""
        agent = try? c.decodeIfPresent(String.self, forKey: .agent)
        state = (try? c.decodeIfPresent(String.self, forKey: .state)) ?? ""
        kind = try? c.decodeIfPresent(String.self, forKey: .kind)
        checkedAt = try? c.decodeIfPresent(Date.self, forKey: .checkedAt)
        resetsAt = try? c.decodeIfPresent(Date.self, forKey: .resetsAt)
        limitResets = ((try? c.decodeIfPresent([String: String].self, forKey: .limitResets)) ?? nil)?.values.compactMap(JSON.parseDate) ?? []
    }

    /// How long a failure counts after its check: the hub's `HealthStale`.
    static let staleAfter: TimeInterval = 6 * 3600
    /// The furthest a usage limit's reset is believed after the check that read it.
    private static let limitMax: TimeInterval = 8 * 24 * 3600

    /// Whether it says the launcher fails at `now`. Not signed in is no fault.
    func fails(at now: Date) -> Bool { (state == "failing" || state == "blocked") && !isStale(at: now) }

    private func isStale(at now: Date) -> Bool {
        let limited = kind == "usage_limit"
        if limited, agent == "agy" || launcher == "agy" { return false } // its own quota says when that ends
        func believed(_ reset: Date) -> Bool { checkedAt.map { reset.timeIntervalSince($0) <= Self.limitMax } ?? true }
        if limited, let resetsAt, believed(resetsAt) { return now >= resetsAt }
        if limited, limitResets.contains(where: { now < $0 && believed($0) }) { return false }
        return checkedAt.map { now.timeIntervalSince($0) >= Self.staleAfter } ?? false
    }
}

extension APIClient {
    /// Every launcher's health on every computer of the manager this client names; `machine`: on that one.
    func launchersHealth(machine: String? = nil) async throws -> [LauncherHealthRecord] {
        nonisolated struct R: Decodable, Sendable { var records: [Lossy<LauncherHealthRecord>]? }
        return try await get("/api/v1/launchers/health", query: machine.map { ["machine": $0] } ?? [:], as: R.self).records?.compactMap(\.value) ?? []
    }
}

/// How many launchers fail on each computer now, for its card and its place in Machines. Read from each computer's own
/// manager, once a minute while the page is in front as on the web; a hub without the list has no such alert.
@MainActor
@Observable
final class LauncherFaultsLoader {
    /// A hub group and one manager of it, whose computers one request covers.
    nonisolated struct Scope: Hashable, Sendable {
        var group: String
        var manager: String?

        init(_ m: Machine) { (group, manager) = (m.group, m.manager) }
    }

    /// Restarts the page's reads: in front again, or computers of another manager came.
    nonisolated struct Poll: Hashable, Sendable {
        var active: Bool
        var scopes: Set<Scope>

        init(_ machines: [Machine], active: Bool) { (self.active, scopes) = (active, active ? Set(machines.map(Scope.init)) : []) }
    }

    static let every = Duration.seconds(60)

    /// By computer id, in each scope.
    private var failing: [Scope: [String: Int]] = [:]
    /// The last answers: a failed read keeps them, and each load counts them again for what has run out since.
    @ObservationIgnored private var records: [Scope: [LauncherHealthRecord]] = [:]
    @ObservationIgnored private var read = 0

    func count(_ m: Machine) -> Int { failing[Scope(m)]?[m.id] ?? 0 }

    /// The computers a page shows, through the app's own clients; `only`: the one a computer's page is about.
    func load(_ machines: [Machine], in model: AppModel, only: String? = nil) async {
        await load(machines, only: only, connected: { model.socket($0)?.looksConnected == true }) { scope in
            model.api(scope.group)?.manager(model.managerRosters[scope.group]?.naming(scope.manager))
        }
    }

    func load(_ machines: [Machine], only: String? = nil, now: Date? = nil, connected: (String) -> Bool, api: (Scope) -> APIClient?) async {
        read += 1
        let current = read
        let scopes = Set(machines.map(Scope.init))
        records = records.filter { scopes.contains($0.key) }
        recount(at: now) // whatever answers next: a hub out of reach is not asked, and its failures run out too
        let groups = Set(HubFanOut.asked(Array(Set(scopes.map(\.group))), up: connected))
        let apis = Dictionary(uniqueKeysWithValues: scopes.filter { groups.contains($0.group) }.compactMap { s in api(s).map { (s, $0) } })
        await HubFanOut.run(Array(apis.keys), fetch: { try await apis[$0]!.launchersHealth(machine: only) }) { scope, result in
            guard self.read == current, !Task.isCancelled, case .success(let fresh) = result else { return }
            self.records[scope] = fresh
            self.recount(at: now)
        }
    }

    private func recount(at now: Date?) {
        let counts = records.mapValues { Dictionary($0.filter { $0.fails(at: now ?? .now) }.map { ($0.machine, 1) }, uniquingKeysWith: +) }
        if failing != counts { failing = counts }
    }
}
