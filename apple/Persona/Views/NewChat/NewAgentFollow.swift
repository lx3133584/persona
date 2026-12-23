import Foundation

/// What New Agent runs with nothing picked over it. One answer for the default row's words, the model list, its efforts and
/// an orchestrator's roles, so they never name two models; the start itself sends none of it, the hub resolves it (#12379).
nonisolated extension LauncherDefault {
    /// As the web's `resolveFollowBinding` (`web/src/lib/new-agent-follow.ts`): the computer's own `default` first, which its
    /// hub resolved for this computer; Model Settings' New Agent (`purpose`) only when an older hub's answer has none.
    /// `saysNone`: the answer has a null one, so nothing is known to run there. Nil: no default to follow (an older hub).
    static func followed(_ computer: LauncherDefault?, saysNone: Bool, purpose: ModelBinding?) -> LauncherDefault? {
        var followed: LauncherDefault
        if let computer, computer.launcher != nil {
            followed = computer
            followed.orchestrator = computer.orchestrator ?? purpose?.orchestrator
        } else if let purpose {
            followed = LauncherDefault(provider: purpose.provider, model: purpose.model, effort: purpose.effort,
                                       orchestrator: purpose.orchestrator, permissionMode: purpose.permissionMode)
            // Not known what runs there: no model is named either.
            guard !saysNone, followed.launcher != nil else { return LauncherDefault(permissionMode: purpose.permissionMode) }
        } else {
            return nil
        }
        followed.orchestrator = followed.orchestrator?.normalized()
        // An orchestrator's roles take their own efforts.
        if OrchestratorModelLogic.isOrchestratorModelID(followed.model) { followed.effort = nil }
        return followed
    }

    /// 「默认：jv_strong · glm-5 · High · 只规划」; nil when there is no default launcher. `permission`: what a start on it gets
    /// here, not the configured mode, which one remembered for the computer goes over.
    func label(_ permission: StartPermission) -> String? {
        guard let launcher else { return nil }
        let words = [launcher, model.flatMap { Fmt.model($0) ?? $0 }, effort.flatMap { SessionModes.effortLabel($0) },
                     permission.runs.isEmpty && permission.refused == nil ? nil : permission.words]
        return String(localized: "Default: \(words.compactMap { $0?.isEmpty == false ? $0 : nil }.joined(separator: " · "))")
    }
}
