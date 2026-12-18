import Foundation
import Testing
@testable import Persona

struct WorkspaceNotificationOriginTests {
    @Test func originNeverFallsBackAcrossHubs() {
        #expect(WorkspaceNotificationOrigin([:]).group(hubGroups: [:], groups: ["one"]) == "one")
        #expect(WorkspaceNotificationOrigin([:]).group(hubGroups: [:], groups: ["one", "two"]) == nil)
        #expect(WorkspaceNotificationOrigin(["hub_id": "unknown"]).group(hubGroups: [:], groups: ["one"]) == nil)
        #expect(WorkspaceNotificationOrigin(["hub_id": "hub", PushCrypto.groupKey: "two"]).group(hubGroups: ["hub": "one"], groups: ["one", "two"]) == nil)
        #expect(WorkspaceNotificationOrigin(["hub_id": "hub"]).group(hubGroups: ["hub": "one"], groups: ["one", "two"]) == "one")
    }
}
