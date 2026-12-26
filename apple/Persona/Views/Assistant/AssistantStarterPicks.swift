import SwiftUI

/// What the composer has picked for the next new conversation: the launcher and model Persona's own page starts on,
/// the spaces' pair where several managers are configured (#13500), and the effort and speed picked on one page — the
/// space each was picked in, or nil for Persona's own.
///
/// A page built outside `RootView` (a unit test, a preview, the debug hosting controller) finds none in the
/// environment and keeps a set of its own.
@MainActor @Observable final class AssistantStarterPicks {
    /// Persona's own page: the launcher the next conversation starts on; nil, the hub's setting.
    var launcher: String?
    /// The model picked under `launcher` (#11472); nil: its default entry, or nothing picked.
    var model: String?
    /// Spaces follow the default manager even when the page shows another manager.
    var spaceLauncher: String?
    var spaceModel: String?
    /// The effort picked for the next conversation and the page it was picked on (nil: Persona's own). One slot: a
    /// pick made on one page is not carried to another's composer.
    var effort: (space: String?, value: String)?
    /// The Codex speed picked for the next conversation, the native tier it sends (`SessionSpeed`), kept as `effort` is.
    var speed: (space: String?, tier: String)?

    var launcherBinding: Binding<String?> { Binding(get: { self.launcher }, set: { self.launcher = $0 }) }
    var modelBinding: Binding<String?> { Binding(get: { self.model }, set: { self.model = $0 }) }

    /// With one manager, spaces share Persona's pick.
    func spaceLauncherBinding(multi: Bool) -> Binding<String?> {
        multi ? Binding(get: { self.spaceLauncher }, set: { self.spaceLauncher = $0 }) : launcherBinding
    }

    func spaceModelBinding(multi: Bool) -> Binding<String?> {
        multi ? Binding(get: { self.spaceModel }, set: { self.spaceModel = $0 }) : modelBinding
    }

    /// The effort for one page's composer: what was picked there, and "" on every other page.
    func effortBinding(in space: String?) -> Binding<String> {
        Binding(get: { self.effort?.space == space ? self.effort?.value ?? "" : "" }, set: { value in
            if value.isEmpty {
                if self.effort?.space == space { self.effort = nil }
            } else {
                self.effort = (space, value)
            }
        })
    }

    /// The speed for one page's composer, as `effortBinding`; nil: none picked, the launcher's own.
    func speedBinding(in space: String?) -> Binding<String?> {
        Binding(get: { self.speed?.space == space ? self.speed?.tier : nil }, set: { tier in
            if let tier {
                self.speed = (space, tier)
            } else if self.speed?.space == space {
                self.speed = nil
            }
        })
    }

    /// `choice`, the page's launcher and model, with the effort and speed picked there, each only while the model it starts on
    /// takes it. `source`: whose choices those are (`AssistantStarterModels.source`). `takesSpeed`: `AppModel.startsAtSpeed`.
    /// A speed is one of the model shown, so a start that follows Main chat's default names what that is, its effort
    /// included, as the web's does: the page after Clear Context would otherwise carry on the last conversation's launcher.
    func oneStart(_ choice: FailedStart.Choice, space: String?, takesSpeed: Bool, source: String, fallback: String?,
                  cache: AssistantStarterCache) -> FailedStart.Choice {
        var out = choice
        let effort = cache.retained(effortBinding(in: space).wrappedValue, source: source)
        out.effort = effort.isEmpty ? nil : effort
        out.serviceTier = takesSpeed ? cache.retained(speed: speedBinding(in: space).wrappedValue, source: source) : nil
        let main = cache.entry(for: source)?.mainDefault
        guard out.serviceTier != nil, choice.launcher == nil,
              let runs = AssistantStarterChoice.effective(launcher: nil, model: nil, fallback: fallback, mainDefault: main) else { return out }
        out.launcher = runs.launcher
        out.model = runs.model
        out.effort = out.effort ?? main?.effort.flatMap { $0.isEmpty ? nil : $0 }
        return out
    }

    /// What was picked for one start only goes with it, and with a fresh page: the effort and the speed.
    func dropOneStart() {
        if effort != nil { effort = nil }
        if speed != nil { speed = nil }
    }
}
