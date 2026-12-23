import Foundation
import PersonaWire

/// What New Agent's form has picked for a start (`NewChatView`) and what each pick changes, as on the web
/// (`web/src/views/NewAgent.tsx`): the last pick counts, a preset's permission mode goes over the one remembered for the
/// computer, a mode picked by hand after it goes over the preset's, and following the default leaves nothing picked before.
/// What a start then sends and what the form says of it is `NewAgentRun`. Both clients run spec/fixtures/new-agent/picks.json.
nonisolated struct NewAgentPicks: Equatable {
    /// "": follows Model Configuration.
    var launcher = ""
    /// "": the launcher's default.
    var model = ""
    /// Claude Code's thinking effort picked by hand; "": the launcher's.
    var effort = ""
    /// The effort for a launcher that takes only those its model lists: picked here and never remembered, so the
    /// remembered `effort` stays Claude Code's (#8261).
    var providerEffort = ""
    /// Claude Code's permission mode, whichever of its launchers runs, remembered per computer; "": the launcher's.
    var mode = ""
    /// The modes picked for the other launchers, by name: each one's own, for this sheet alone (#8144, #8261).
    private var otherModes: [String: String] = [:]
    /// The Agent preset whose fields are still intact. Its effort is read from it, so it goes with it.
    private(set) var preset: AgentPreset?
    /// The preset's permission mode, over the launcher's in `subscript(modeOf:)`, which waits underneath and is back once the
    /// preset is dropped; "": its launcher's own. Nil: it sets none, or a mode was picked by hand after it.
    fileprivate var presetMode: String?

    /// The model the form opens with on a computer whose launcher is restored: the last one that launcher ran there.
    /// Following the default opens with none, so what runs is what the form says, whatever was last picked over it.
    func openingModel(_ recents: [RecentSetup], machine: String) -> String {
        launcher.isEmpty ? "" : RecentSetups.model(recents, machine: machine, launcher: launcher)
    }

    /// The mode picked for a launcher. Every pick is kept and read here, so none reaches a launcher it wasn't picked for.
    fileprivate subscript(modeOf launcher: Launcher?) -> String {
        get {
            guard let launcher, !StartModes.isClaudeCode(launcher) else { return mode }
            return otherModes[launcher.name] ?? ""
        }
        set {
            guard let launcher, !StartModes.isClaudeCode(launcher) else { return mode = newValue }
            otherModes[launcher.name] = newValue
        }
    }

    // MARK: Picks by hand

    /// A launcher by hand; "" follows the default, which leaves no model or effort picked before it, also where the
    /// default runs the launcher picked until now. The launcher already picked changes nothing.
    mutating func pick(launcher next: String) {
        if next.isEmpty {
            dropPreset()
            launcher = ""
            model = ""
            effort = ""
            providerEffort = ""
        } else if next != launcher {
            dropPreset()
            launcher = next
        }
    }

    /// Another model leaves an effort picked by hand; a preset's was its model's and goes.
    mutating func pick(model next: String) {
        guard next != model else { return }
        dropPreset()
        model = next
    }

    /// `scoped`: the launcher takes only the efforts its model lists (`providerEffort`).
    mutating func pick(effort next: String, scoped: Bool) {
        guard next != picked(effort: scoped) else { return }
        dropPreset()
        if scoped { providerEffort = next } else { effort = next }
    }

    /// A mode by hand goes over the preset's; the preset stays marked, its other fields are intact. The launcher's own ("") is
    /// asked for by name where it takes one, as a preset's is, so nothing configured runs in its place: only a start with
    /// nothing picked sends none. Picked instead of a preset's mode it can't run it leaves the remembered mode; that mode's own
    /// row picks nothing.
    mutating func pick(mode next: String, for launcher: Launcher?) {
        let refused = presetMode.flatMap { StartModes.permission($0, asked: true, for: launcher).refused }
        guard refused == nil || next != refused else { return }
        let mode = next.isEmpty ? StartModes.own(launcher) ?? "" : next
        if refused != nil, next.isEmpty { return presetMode = mode }
        presetMode = nil
        self[modeOf: launcher] = mode
    }

    // MARK: Presets

    /// Fills a preset's launcher, model, effort and permission mode; `entry` is its launcher as the computer lists it.
    mutating func pick(preset next: AgentPreset, on entry: Launcher?) {
        let named = next.permissionMode ?? ""
        // One that names none starts Claude Code in the mode from before it, another launcher in its own.
        presetMode = named.isEmpty && StartModes.isClaudeCode(entry) ? nil : named
        preset = next
        launcher = next.launcher
        model = next.model ?? ""
        effort = ""
        providerEffort = ""
    }

    /// Something else was picked by hand: the preset is no longer marked, its effort and mode go, the mode from before is back.
    mutating func dropPreset() {
        preset = nil
        presetMode = nil
    }

    /// A recent setup's card: its launcher (its model waits for that launcher's list), and Claude Code's mode and effort;
    /// another agent's card leaves the computer's own.
    mutating func pick(card fill: RecentSetupCard.Fill) {
        dropPreset()
        launcher = fill.launcher
        if let mode = fill.mode { self.mode = mode }
        if let effort = fill.effort { self.effort = effort }
    }

    // MARK: What the picks come to

    /// The effort picked: the preset's, else the one by hand for that kind of launcher (`scoped`).
    func picked(effort scoped: Bool) -> String {
        if let preset { return OrchestratorModelLogic.isOrchestratorModelID(preset.model) ? "" : preset.effort ?? "" }
        return scoped ? providerEffort : effort
    }
}

/// What a start with the picks on the form sends and what the form says of it: the rows, a preset's line, why it can't
/// start and the request all read this, so none of them says what another one doesn't do.
nonisolated struct NewAgentRun: Equatable {
    var picks: NewAgentPicks
    /// The launcher that will run, as its computer lists it; nil: not in its list.
    var entry: Launcher?
    /// That launcher's models; nil: not read.
    var choice: LauncherModelChoice?
    /// The model that will run is an orchestrator, whose roles take their own efforts.
    var orchestrated = false
    /// The permission mode Model Configuration names, which the hub gives a start that sends none, whichever launcher it picks.
    var configured: String?

    /// How the launcher takes an effort: its list says, else as the web's `effortRule`: a Codex takes those its model reports.
    private var effortRule: String? { choice?.effortRule ?? (entry?.isCodex == true ? "listed" : nil) }

    /// It takes only the efforts its model lists, if any: picked for this start alone, never Claude Code's remembered one.
    var scopesEffort: Bool { StartModes.limited(entry) || effortRule == "listed" || effortRule == "none" }

    /// The efforts the model that will run takes: rendered directly from server-supplied `effort_options` / `effort_rule`
    /// when present, otherwise falling back to legacy launcher rules (`StartModes.efforts`).
    var efforts: [SessionModes.Option] {
        StartModes.efforts(known: choice?.efforts, for: entry, rule: effortRule, serverSupplied: choice?.hasServerEffortOptions == true)
    }

    /// The `effort` the start sends: the preset's or the one by hand, when the model takes it. A Codex that lists no modes
    /// has no field for one: only a preset names it.
    var effort: String? {
        guard !orchestrated, picks.preset != nil || entry?.isCodex != true || StartModes.listed(entry) != nil else { return nil }
        let picked = picks.picked(effort: scopesEffort)
        return efforts.contains { $0.id == picked } ? picked : nil
    }

    /// The preset's mode, else the one picked for that launcher, for Claude Code also remembered.
    var permission: StartPermission {
        StartModes.permission(picks.presetMode ?? picks[modeOf: entry], asked: picks.presetMode != nil, configured: configured, for: entry)
    }

    /// The mode the computer remembers after the start: Claude Code's. Nil: another launcher's start, which leaves it as it was.
    var remembers: String? { StartModes.isClaudeCode(entry) ? permission.sends ?? picks.mode : nil }

    /// The picked preset under the form: its own words, else what it runs on, then the mode the start runs in.
    var presetLine: String? {
        guard let preset = picks.preset else { return nil }
        let about = preset.description.flatMap { $0.isEmpty ? nil : $0 } ?? preset.setup
        let mode = permission.runs.isEmpty && preset.permissionMode?.isEmpty != false ? nil : permission.words
        return [String(localized: "Preset \(preset.name)"), about, mode].compactMap { $0 }.joined(separator: " · ")
    }
}

nonisolated extension AgentPreset {
    /// What it starts, in a line: launcher, model, effort and an orchestrator's roles.
    fileprivate var setup: String {
        let orchestrates = OrchestratorModelLogic.isOrchestratorModelID(model)
        let effort = orchestrates ? nil : effort.flatMap { $0.isEmpty ? nil : SessionModes.effortLabel($0) ?? $0 }
        let roles = orchestrates ? OrchestratorModelLogic.formatSummary(orchestrator) : nil
        return [launcher, model, effort, roles].compactMap { $0?.isEmpty == false ? $0 : nil }.joined(separator: " · ")
    }

    /// The same with its permission mode as its launcher takes it: that launcher's own, or that it has no such mode.
    func runs(on entry: Launcher?) -> String {
        guard let mode = permissionMode, !mode.isEmpty else { return setup }
        return "\(setup) · \(StartModes.permission(mode, asked: true, for: entry).words)"
    }
}
