import Foundation

/// Origin is copied on the system callback queue; an unknown source never falls back to the selected hub.
nonisolated struct WorkspaceNotificationOrigin: Sendable {
    var hubID: String?
    var sealedGroup: String?
    init(_ info: [AnyHashable: Any]) {
        hubID = info["hub_id"] as? String
        sealedGroup = info[PushCrypto.groupKey] as? String
    }

    func group(hubGroups: [String: String], groups: [String]) -> String? {
        if let hubID {
            guard let group = hubGroups[hubID], groups.contains(group), sealedGroup == nil || sealedGroup == group else { return nil }
            return group
        }
        if let sealedGroup { return groups.contains(sealedGroup) ? sealedGroup : nil }
        return groups.count == 1 ? groups.first : nil
    }

    @MainActor func group(_ model: AppModel) -> String? {
        var mapping: [String: String] = [:]
        if let hubID, let group = model.registry.group(hubID: hubID) { mapping[hubID] = group }
        return group(hubGroups: mapping, groups: model.groupIDs)
    }
}
