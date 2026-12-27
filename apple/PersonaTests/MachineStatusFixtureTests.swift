import Foundation
import PersonaWire
import Testing
@testable import Persona

/// Replays spec/fixtures/machine-status/cases.json, which the web's Machines page (`Machines.fixture.test.tsx`) replays too:
/// what a computer's card says while an update restarts it, after one failed, when its launchers fail, when its memory
/// runs full and when its values stopped coming, and which cards come first. What only the app does is under it.
@MainActor struct MachineStatusFixtureTests {
    private struct Fixture: Decodable {
        struct Order: Decodable { var hub: [String], page: [String] }
        var now: Date
        var cards: [Card]
        var order: Order
    }

    private struct Card: Decodable {
        struct Want: Decodable {
            var awaitsYou: Bool?
            var returning, reconnect, updateRow, updateFailed: Bool
            var chips: [String]
            var launchersFailing: Int
            var concern: String?
            var memory: Int?
            private enum CodingKeys: String, CodingKey {
                case returning, reconnect, chips, concern, memory
                case awaitsYou = "awaits_you", updateRow = "update_row", updateFailed = "update_failed", launchersFailing = "launchers_failing"
            }
        }
        var name: String
        var machine: Machine
        var metrics: MachineMetrics?
        var launchers: [LauncherHealthRecord]?
        var needsYou: Int?
        var managerOffline: Bool?
        var want: Want
        private enum CodingKeys: String, CodingKey {
            case name, machine, metrics, launchers, want, needsYou = "needs_you", managerOffline = "manager_offline"
        }

        func failing(at now: Date) -> Int { (launchers ?? []).count { $0.machine == machine.id && $0.fails(at: now) } }
        func status(at now: Date) -> MachineStatus {
            MachineStatus(machine, metrics: metrics, launchers: failing(at: now), managerOffline: managerOffline == true)
        }
        @MainActor func concern(at now: Date) -> MachineConcern? { .of(machine, alert: status(at: now).level, waiting: needsYou ?? 0) }
    }

    private static func fixture() throws -> Fixture {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let f = try JSON.decoder.decode(Fixture.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/machine-status/cases.json")))
        #expect(f.cards.count > 30)
        return f
    }

    private static func word(_ kind: MetricAlert.Kind) -> String {
        switch kind {
        case .processes: "processes"
        case .openFiles: "open_files"
        case .cpu: "cpu"
        case .memory: "memory"
        case .disk: "disk"
        case .load: "load"
        case .launcher: "launcher"
        case .other: "other"
        }
    }

    private static func word(_ concern: MachineConcern?) -> String? {
        switch concern {
        case .pending: "pending"
        case .offline: "offline"
        case .critical: "critical"
        case .warning: "warning"
        case .needsYou: "needs_you"
        case .mismatch: "mismatch"
        case nil: nil
        }
    }

    @Test func aComputerThatComesBackByItselfIsNotOffline() throws {
        for c in try Self.fixture().cards {
            #expect(c.machine.disconnectExpected == c.want.returning, "\(c.name)")
            if !c.machine.online { #expect(c.machine.awayWord == (c.want.returning ? "等待重连" : "离线"), "\(c.name)") }
            #expect(c.machine.offersReconnect(managerOffline: c.managerOffline == true) == c.want.reconnect, "\(c.name)")
            if c.want.returning { #expect(AddComputerText.machineLines(c.machine) == nil, "\(c.name): the error of a planned disconnect") }
        }
    }

    /// Its card and its page say Waiting for You in place of the state.
    @Test func aComputerNobodyConfirmedWaitsForTheOwner() throws {
        let cards = try Self.fixture().cards
        #expect(cards.contains { $0.want.awaitsYou == true })
        for c in cards { #expect(c.machine.isPending == (c.want.awaitsYou == true), "\(c.name)") }
    }

    @Test func theUpdatesRowIsThereWhenTheWebsIs() throws {
        for c in try Self.fixture().cards {
            #expect(MachineDeployOffer.isShown(for: c.machine, ownPage: false) == c.want.updateRow, "\(c.name)")
            #expect((c.machine.deployFailure != nil) == c.want.updateFailed, "\(c.name)")
        }
    }

    @Test func theChipsAndThePlaceAreTheWebs() throws {
        let f = try Self.fixture()
        for c in f.cards {
            #expect(c.failing(at: f.now) == c.want.launchersFailing, "\(c.name)")
            let status = c.status(at: f.now)
            #expect(status.alerts.map { Self.word($0.kind) } == c.want.chips, "\(c.name)")
            #expect(Self.word(c.concern(at: f.now)) == c.want.concern, "\(c.name)")
            if let memory = c.want.memory { #expect(status.alerts.first { $0.kind == .memory }?.label == "内存占用 · \(memory)%", "\(c.name)") }
            if c.want.launchersFailing > 1, c.want.chips.contains("launcher") {
                #expect(status.alerts.last?.label == "启动器异常 · \(c.want.launchersFailing)", "\(c.name)")
            }
        }
    }

    @Test func whatNeedsALookComesFirstAsOnTheWeb() throws {
        let f = try Self.fixture()
        let hub = try f.order.hub.map { name in try #require(f.cards.first { $0.name == name }) }
        let concerns = Dictionary(uniqueKeysWithValues: hub.map { ($0.name, $0.concern(at: f.now)) })
        let machines = hub.map { c in
            var m = c.machine
            m.id = c.name
            return m
        }
        #expect(MachineConcern.ordered(machines) { concerns[$0.id] ?? nil }.map(\.id) == f.order.page)
    }

    // MARK: - The app's own

    /// Launchers and a failed update are no value: the summary's "running high" counts neither.
    @Test func onlyValuesCountAsRunningHigh() throws {
        let f = try Self.fixture()
        for c in f.cards {
            let status = c.status(at: f.now)
            #expect((status.reading > .normal) == status.alerts.contains { $0.kind != .launcher }, "\(c.name)")
        }
    }

    /// The Overview's and Resources' tiles say the same of a computer as its card, not Offline.
    @Test func theTilesDoNotCallAReturningComputerOffline() throws {
        for c in try Self.fixture().cards where !c.machine.online {
            let m = ResourcesFleetMachine(id: c.machine.id, name: c.machine.name, online: false, returning: c.machine.disconnectExpected)
            let fleet = ResourcesFleetSummary.compute([m])
            #expect(fleet.exceptions.map(\.level) == [c.want.returning ? .returning : .offline], "\(c.name)")
            #expect(fleet.busyCount == 0 && fleet.offlineCount == (c.want.returning ? 0 : 1) && fleet.returningCount == (c.want.returning ? 1 : 0), "\(c.name)")
        }
    }

    /// Those tiles name a computer as busy when its card has a chip for the same value: not on values that stopped coming.
    @Test func theTilesCountOnlyValuesThatStillCome() throws {
        for c in try Self.fixture().cards where c.machine.online && !c.machine.isPending {
            let m = ResourcesFleetMachine(id: c.machine.id, name: c.machine.name, online: true, cores: c.machine.system?.cores, memory: c.machine.system?.memory, metrics: c.metrics)
            let busy = c.want.chips.contains { $0 == "cpu" || $0 == "memory" }
            #expect(ResourcesFleetSummary.compute([m]).busyCount == (busy ? 1 : 0), "\(c.name)")
        }
    }

    // MARK: - Reading the launchers

    private static let path = "/api/v1/launchers/health"

    private static func computer(_ id: String, manager: String?) -> Machine {
        var m = Machine(id: id, name: id, kind: "link", online: true)
        m.manager = manager
        return m
    }

    private static func records(_ ids: [String]) -> Data {
        Data(#"{"records":[\#(ids.map { #"{"machine":"\#($0)","launcher":"claude","state":"failing","checked_at":"2026-12-26T05:30:00Z"}"# }.joined(separator: ","))]}"#.utf8)
    }

    /// Each manager is asked for its own computers, one answer it can't read is left out, and a read that fails keeps
    /// the last answer until it has run out.
    @Test func launchersAreReadFromEachComputersOwnManager() async throws {
        let hub = FakeHub()
        var down = false
        hub.on("GET", Self.path) { request in
            if down { throw APIError(status: 500, message: "down") }
            return request.headers[APIClient.managerHeader] == "work" ? Self.records(["pc", "pc"])
                : Data(#"{"records":[{"launcher":"codex","state":"failing"},{"machine":"mac","launcher":"codex","state":"blocked"},{"machine":"mac","launcher":"claude","state":"ok"}]}"#.utf8)
        }
        let mac = Self.computer("mac", manager: nil)
        var pc = Self.computer("pc", manager: "work")
        pc.group = "far" // of another hub, which can be out of reach alone
        let now = try #require(JSON.parseDate("2026-12-26T06:00:00Z"))
        let loader = LauncherFaultsLoader()
        #expect(loader.count(mac) == 0)
        func load(_ machines: [Machine], at now: Date, up: Bool = true) async {
            await loader.load(machines, now: now, connected: { up || $0 != "far" }) { hub.client.manager($0.manager) }
        }
        await load([mac, pc], at: now)
        #expect(loader.count(mac) == 1 && loader.count(pc) == 2)
        var other = pc
        other.manager = nil
        #expect(loader.count(other) == 0) // the same id under another manager is another computer
        down = true
        for up in [false, true] { // the other hub is not connected, and is not asked; the read fails
            await load([mac, pc], at: now.addingTimeInterval(60), up: up)
            #expect(loader.count(mac) == 1 && loader.count(pc) == 2, "connected: \(up)")
            await load([mac, pc], at: now.addingTimeInterval(LauncherHealthRecord.staleAfter), up: up)
            #expect(loader.count(mac) == 1 && loader.count(pc) == 0, "connected: \(up)") // mac's has no time of its own
        }
        await load([mac], at: now)
        #expect(loader.count(pc) == 0)
    }
}
