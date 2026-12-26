import Foundation

/// What a computer's Redeploy would do to the Persona it runs, by which build is newer (docs/operations/node-update.md
/// "Which build is newer"): the words of its card, its button, and what is asked first. The web's `lib/machine-deploy.ts`.
nonisolated struct MachineDeployOffer: Equatable, Sendable {
    /// `node_build_order`: the computer's build against the one Redeploy installs.
    enum Order: String, Sendable {
        case older, newer, unclear
    }

    /// nil: the same build, a hub that does not say, or a word this app does not know.
    var order: Order?
    var builds: NodeBuilds

    init(_ m: Machine) {
        order = m.nodeBuildOrder.flatMap(Order.init(rawValue:))
        builds = NodeBuilds(nodeVersion: m.nodeVersion ?? "", nodeTarget: m.nodeTarget ?? "")
    }

    private var version: String { builds.nodeVersion.isEmpty ? "—" : builds.nodeVersion }
    private var target: String { builds.nodeTarget.isEmpty ? "—" : builds.nodeTarget }

    /// Whether the card says so and offers the button: also for an update that failed and left the build as it was. Newer
    /// than the hub is nothing to update: only the computer's own page says it, next to the way back.
    static func isShown(for m: Machine, ownPage: Bool) -> Bool {
        m.nodeMismatch == true || m.deployRunning || m.deployFailure != nil || (ownPage && MachineDeployOffer(m).goesBack)
    }

    /// The computer runs a newer build than Redeploy would install: no update is offered, and going back is asked for by
    /// name. The hub refuses it without a yes to these two `builds`.
    var goesBack: Bool { order == .newer }

    var action: String {
        goesBack ? String(localized: "Go Back to Older Version") : String(localized: "Redeploy")
    }

    var message: String {
        switch order {
        case .newer: String(localized: "Persona on this computer is newer than the Persona server. It doesn't need an update.")
        case .unclear: String(localized: "Persona on this computer and the Persona server are different versions, and it isn't clear which is newer.")
        case .older, nil: String(localized: "Persona on this computer isn't from the same deploy as the hub")
        }
    }

    /// What has to be said before the computer's build is replaced, when it is or may be a newer one; nil goes on at once.
    var warning: String? {
        switch order {
        case .newer: String(localized: "This computer runs the newer \(version). Going on replaces it with the older \(target).")
        case .unclear: String(localized: "This computer runs \(version). Going on replaces it with \(target). The versions differ and it isn't clear which is newer, so this may put an older one back.")
        case .older, nil: nil
        }
    }

    func title(_ name: String) -> String {
        goesBack ? String(localized: "Put an older version on \(name)?") : String(localized: "Redeploy Persona on \(name)?")
    }
}
