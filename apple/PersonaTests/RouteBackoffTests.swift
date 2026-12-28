import Foundation
import Testing
@testable import Persona

/// The route rechecks while connected (#41143): an address that failed waits longer each time, and only a different
/// network path counts as a change.
@MainActor
struct RouteBackoffTests {
    private let home = HubRoute.Candidate(config: ServerConfig(url: URL(string: "http://home.invalid:8787")!, token: "test"))
    private let away = HubRoute.Candidate(config: ServerConfig(url: URL(string: "https://away.invalid")!, token: "test"))

    private func tried(_ candidate: HubRoute.Candidate, _ outcome: HubOutcome) -> HubRoute.Tried {
        .init(candidate: candidate, outcome: outcome, at: .distantPast)
    }

    @Test func aFailedAddressWaitsThirtySecondsThenOneTwoFiveAndTenMinutes() {
        var backoff = HubRoute.Backoff()
        let start = ContinuousClock.now
        var now = start
        var waits: [Duration] = []
        for _ in 0..<7 {
            backoff.record([tried(home, .unreachable)], at: now)
            var waited = Duration.zero
            while backoff.waiting(home, at: now.advanced(by: waited)) { waited += .seconds(1) }
            waits.append(waited)
            now = now.advanced(by: waited)
        }
        #expect(waits == [.seconds(30), .seconds(60), .seconds(120), .seconds(300), .seconds(600), .seconds(600), .seconds(600)])
        #expect(!backoff.waiting(away, at: start), "each address waits on its own")
    }

    @Test func anAnswerClearsItsWaitAndACutShortProbeChangesNothing() {
        var backoff = HubRoute.Backoff()
        let now = ContinuousClock.now
        backoff.record([tried(home, .unreachable), tried(away, .untrusted)], at: now)
        backoff.record([tried(home, .unknown)], at: now)
        #expect(backoff.waiting(home, at: now.advanced(by: .seconds(29))))
        #expect(!backoff.waiting(home, at: now.advanced(by: .seconds(30))), "the cut-short probe did not add a failure")
        backoff.record([tried(home, .answers)], at: now)
        #expect(!backoff.waiting(home, at: now))
        backoff.record([tried(home, .unreachable)], at: now)
        #expect(!backoff.waiting(home, at: now.advanced(by: .seconds(30))), "after an answer it starts again at 30 s")
        #expect(backoff.waiting(away, at: now))
        backoff.clear()
        #expect(backoff.isEmpty && !backoff.waiting(away, at: now))
    }

    private func path(_ interfaces: [String], gateways: [String] = ["gw-a"], status: String = "satisfied",
                      expensive: Bool = false, constrained: Bool = false) -> PathSignature {
        PathSignature(status: status, interfaces: interfaces, gateways: gateways, ipv4: true, ipv6: true, dns: true,
                      expensive: expensive, constrained: constrained)
    }

    /// Synchronous on the main actor throughout, so the real monitor's own first update cannot land in between.
    @Test func theSamePathSaidAgainIsNotAChangeButAnotherNetworkIs() {
        let status = ConnectionStatus()
        var changes = 0, pings = 0
        status.onPathChange = { changes += 1 }
        status.pingSocketsForTests = { pings += 1 }
        func say(_ signature: PathSignature, _ transport: HubRoute.Transport = .wifi) {
            let up = signature.status == "satisfied"
            status.received(signature, up: up, transport: transport)
        }
        let wifi = path(["wifi:en-test"])
        say(wifi)
        changes = 0
        let generation = status.pathGeneration
        for _ in 0..<100 { say(wifi) }
        #expect(changes == 0 && status.pathGeneration == generation)
        #expect(pings == 100, "each update still pings the sockets: a change the signature cannot see")
        let down = path([], gateways: [], status: "unsatisfied")
        say(down)
        pings = 0
        say(down)
        #expect(pings == 0, "nothing to ping while the network is down")

        let steps: [(PathSignature, HubRoute.Transport, String)] = [
            (path(["cellular:pdp-test"], gateways: [], expensive: true), .cellular, "Wi-Fi to cellular"),
            (path(["wifi:en-test"], gateways: ["gw-b"]), .wifi, "another Wi-Fi network"),
            (path(["other:utun-test", "wifi:en-test"], gateways: ["gw-b"]), .wifi, "a VPN on"),
            (path(["wifi:en-test"], gateways: ["gw-b"]), .wifi, "the VPN off"),
            (path(["wifi:en-test"], gateways: ["gw-b"], constrained: true), .wifi, "Low Data Mode"),
        ]
        for (signature, transport, what) in steps {
            changes = 0
            say(signature, transport)
            say(signature, transport)
            #expect(changes == 1, "\(what)")
        }
    }
}
