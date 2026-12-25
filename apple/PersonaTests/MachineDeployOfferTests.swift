import Foundation
import Testing
@testable import Persona

/// What Redeploy offers by which build is newer (docs/operations/node-update.md "Which build is newer"), as the web's
/// `machine-deploy.test.ts` has it.
@MainActor struct MachineDeployOfferTests {
    private func machine(_ order: String?, mismatch: Bool = true) throws -> Machine {
        let word = order.map { #","node_build_order":"\#($0)","node_target":"v2""# } ?? ""
        let json = #"{"id":"a","name":"工作站","kind":"ssh","online":true,"node_version":"v1","node_mismatch":\#(mismatch)\#(word)}"#
        return try JSONDecoder().decode(Machine.self, from: Data(json.utf8))
    }

    /// Newer than the hub: no update is offered on the card, and its own page names the way back and both versions.
    @Test func aNewerComputerIsNotOfferedAnUpdate() throws {
        let m = try machine("newer", mismatch: false)
        #expect(!MachineDeployOffer.isShown(for: m, ownPage: false))
        #expect(MachineDeployOffer.isShown(for: m, ownPage: true))
        #expect(MachineConcern.of(m, alert: .normal, waiting: 0) == nil)
        let offer = MachineDeployOffer(m)
        #expect(offer.goesBack)
        #expect(offer.message == "这台电脑上的 Persona 比 Persona 服务器新，不用更新。")
        #expect(offer.action == "换回旧版")
        #expect(offer.title(m.name) == "把 工作站 换回旧版？")
        #expect(offer.warning == "这台电脑现在是较新的 v1，继续会换回较旧的 v2。")
    }

    /// Nobody can tell which is newer: the card says just that, and asks before it replaces the build.
    @Test func buildsNobodyCanOrderSaySo() throws {
        let m = try machine("unclear")
        #expect(MachineDeployOffer.isShown(for: m, ownPage: false))
        let offer = MachineDeployOffer(m)
        #expect(!offer.goesBack)
        #expect(offer.message == "这台电脑上的 Persona 与 Persona 服务器版本不同，分不清哪个更新。")
        #expect(offer.action == "重新部署")
        #expect(offer.title(m.name) == "重新部署 工作站？")
        #expect(offer.warning == "这台电脑现在是 v1，继续会换成 v2。两个版本不同，分不清哪个更新，有可能换回旧版。")
        #expect(offer.builds == NodeBuilds(nodeVersion: "v1", nodeTarget: "v2")) // a yes is for the two it names
    }

    /// An older computer, a hub that does not say, and a word this app does not know update at once, as before.
    @Test(arguments: ["older", nil, "sideways"]) func theRestUpdatesAtOnce(_ order: String?) throws {
        let m = try machine(order)
        #expect(MachineDeployOffer.isShown(for: m, ownPage: false))
        let offer = MachineDeployOffer(m)
        #expect(!offer.goesBack && offer.warning == nil)
        #expect(offer.action == "重新部署")
        #expect(offer.message == "这台电脑上的 Persona 和 Persona 服务器不是同一次部署")
    }

    /// The same build has nothing to say anywhere.
    @Test func theSameBuildSaysNothing() throws {
        let m = try machine(nil, mismatch: false)
        #expect(!MachineDeployOffer.isShown(for: m, ownPage: true))
    }
}
