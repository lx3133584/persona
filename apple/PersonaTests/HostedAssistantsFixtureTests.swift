import Foundation
import PersonaWire
import Testing
@testable import Persona

/// Replays spec/fixtures/hosted-assistants/cases.json, which the web (hosted-assistants-fixture.test.ts) replays too: which
/// assistants run on a computer, and which of them wait to restart or are older than Persona there.
@MainActor struct HostedAssistantsFixtureTests {
    private struct Case: Decodable {
        struct Says: Decodable, Equatable {
            var id: String
            var attention: HostedManagerAttention.RawValue?
        }
        var name: String
        var machine: Machine
        var roster: APIClient.ManagerList
        var says: [Says]
    }

    @Test func theAssistantsOfAComputerAreTheWebs() throws {
        struct Fixture: Decodable { var cases: [Case] }
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let f = try JSON.decoder.decode(Fixture.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/hosted-assistants/cases.json")))
        #expect(f.cases.count >= 14)
        for c in f.cases {
            let said = ManagerRoster(c.roster).hosted(on: c.machine).map {
                Case.Says(id: $0.id, attention: HostedManagerAttention.of($0, nodeVersion: c.machine.nodeVersion)?.rawValue)
            }
            #expect(said == c.says, "\(c.name)")
        }
    }

    @Test func eachIsSaidInTheWebsWords() {
        #expect(HostedManagerAttention.pendingRestart.title == "待空闲重启" && HostedManagerAttention.versionLag.title == "版本落后")
        #expect(HostedManagerAttention.pendingRestart.hint == "程序已随重新部署更新，该助手将在空闲后自动重启并生效。")
        #expect(HostedManagerAttention.versionLag.hint == "该助手仍在运行低于这台电脑上 Persona 的旧版本，请重启其管理服务以应用更新。")
    }
}
