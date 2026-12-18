import SwiftUI

/// What the composer has picked for the next new conversation: the launcher and model Persona's own page starts on,
/// the spaces' pair where several managers are configured (#13500), and the effort picked on one page — the space it
/// was picked in, or nil for Persona's own.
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
}
