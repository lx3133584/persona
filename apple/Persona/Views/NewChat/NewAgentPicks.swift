import Foundation
import PersonaWire

/// What New Agent's form has picked for a start (`NewChatView`) and what each pick changes, as on the web
/// (`web/src/lib/start-permission.ts`). A permission mode and an effort belong to the launcher they were picked for, Claude
/// Code's launchers sharing theirs (`owner`): another launcher shows and sends its own. Only a pick of a mode, a preset that
/// names one and a recent setup's card change the mode; another model, effort, launcher or the default leaves it as it is.
/// A Codex speed is for the launcher, model and engine it was picked on.
/// What a start then sends and what the form says of it is `NewAgentRun`. Both clients run spec/fixtures/new-agent/picks.json.
nonisolated struct NewAgentPicks: Equatable {
    /// "": follows Model Configuration.
    var launcher = ""
    /// "": the launcher's default.
    var model = ""
    /// The modes and efforts picked by hand, by `owner`; "" or none: the launcher's. Claude Code's are remembered per computer,
    /// the others' are for this sheet alone (#8144, #8261).
    private var modes: [String: String] = [:]
    private var efforts: [String: String] = [:]
    /// The modes presets asked for, by the `owner` that ran them, each over the one by hand; "": the launcher's own. They stay
    /// when the preset is no longer marked, until a mode is picked by hand for that owner.
    private var presetModes: [String: String] = [:]
    /// The Agent preset whose fields are still intact. Its effort is read from it, so it goes with it.
    private(set) var preset: AgentPreset?
    /// The Codex speed picked for this start; nil: the launcher's own.
    private(set) var speed: Speed?

    /// A speed (`SessionSpeed.Choice.id`) and what it was picked on. A preset or another effort that keeps those keeps it.
    struct Speed: Equatable {
        struct Target: Equatable { var launcher, model, host: String }
        var id: String
        var target: Target
    }

    /// Whose modes and efforts a launcher takes: "" for all of Claude Code's, else its own name.
    private static func owner(_ launcher: Launcher?) -> String {
        guard let launcher, !StartModes.isClaudeCode(launcher) else { return "" }
        return launcher.name
    }

    /// Claude Code's mode as remembered on the computer.
    var rememberedMode: String {
        get { modes[""] ?? "" }
        set { modes[""] = newValue }
    }

    /// Claude Code's effort as remembered on the computer.
    var rememberedEffort: String {
        get { efforts[""] ?? "" }
        set { efforts[""] = newValue }
    }

    /// The model the form opens with on a computer whose launcher is restored: the last one that launcher ran there.
    /// Following the default opens with none, so what runs is what the form says, whatever was last picked over it.
    func openingModel(_ recents: [RecentSetup], machine: String) -> String {
        launcher.isEmpty ? "" : RecentSetups.model(recents, machine: machine, launcher: launcher)
    }

    // MARK: Picks by hand

    /// A launcher by hand, `entry` as the computer lists the one that runs then; "" follows the default, which leaves no model
    /// or effort picked before it, also where the default runs the launcher picked until now. The launcher already picked
    /// changes nothing. `current`: the one that ran until now.
    mutating func pick(launcher next: String, on entry: Launcher?, from current: Launcher?) {
        guard next.isEmpty || next != launcher else { return }
        carryRefusedMode(from: current, to: entry)
        dropPreset()
        launcher = next
        guard next.isEmpty else { return }
        model = ""
        efforts = [:]
    }

    /// Another model leaves an effort picked by hand; a preset's was its model's and goes.
    mutating func pick(model next: String) {
        guard next != model else { return }
        dropPreset()
        model = next
    }

    mutating func pick(effort next: String, for launcher: Launcher?) {
        guard next != effort(for: launcher) else { return }
        dropPreset()
        efforts[Self.owner(launcher)] = next
    }

    /// Drops the launcher's effort when the model that will run doesn't take it; the other launchers keep theirs.
    mutating func settle(efforts taken: [String], for launcher: Launcher?) {
        let owner = Self.owner(launcher)
        if let effort = efforts[owner], !taken.contains(effort) { efforts[owner] = nil }
    }

    /// "": the launcher's own.
    mutating func pick(speed next: String, on target: Speed.Target) {
        speed = next.isEmpty ? nil : Speed(id: next, target: target)
    }

    /// Drops the speed once the start runs something else; nil: something with no speed to pick.
    mutating func settle(speedOn target: Speed.Target?) {
        if speed?.target != target { speed = nil }
    }

    /// A mode by hand goes over a preset's; the preset stays marked, its other fields are intact. Use Launcher's ("") is none
    /// picked. Picked instead of a mode the launcher can't run it leaves the remembered one. The row marked picks nothing: a
    /// preset's `default` is not dropped by picking it again.
    mutating func pick(mode next: String, for launcher: Launcher?) {
        let owner = Self.owner(launcher), current = permission(on: launcher, configured: nil)
        guard next != current.row else { return }
        if current.refused != nil, next.isEmpty {
            presetModes[owner] = next
        } else {
            presetModes[owner] = nil
            modes[owner] = next
        }
    }

    // MARK: Presets

    /// Fills a preset's launcher, model, effort and permission mode; `entry` is its launcher as the computer lists it, `current`
    /// the one that ran until now. One that names no mode leaves the one its launcher shows.
    mutating func pick(preset next: AgentPreset, on entry: Launcher?, from current: Launcher?) {
        if let mode = next.permissionMode, !mode.isEmpty {
            presetModes[Self.owner(entry)] = mode
        } else {
            carryRefusedMode(from: current, to: entry)
        }
        preset = next
        launcher = next.launcher
        model = next.model ?? ""
        efforts[Self.owner(entry)] = nil // the preset's own counts there, and leaves with it
    }

    /// Something else was picked by hand: the preset is no longer marked and its effort goes. Its mode stays, as the form shows it.
    mutating func dropPreset() {
        preset = nil
    }

    /// The mode a preset asked for that its launcher can't run, which holds the start.
    private func refusedMode(for launcher: Launcher?) -> String? {
        presetModes[Self.owner(launcher)].flatMap { StartModes.permission($0, asked: true, for: launcher).refused }
    }

    /// Another launcher picked to run a mode the last one couldn't is asked for it too, not started in one of its own.
    private mutating func carryRefusedMode(from current: Launcher?, to next: Launcher?) {
        if let mode = refusedMode(for: current) { presetModes[Self.owner(next)] = mode }
    }

    /// A recent setup's card: its launcher (its model waits for that launcher's list), and Claude Code's mode and effort;
    /// another agent's card leaves the computer's own. It is a whole setup: no mode of a preset picked before it is left.
    mutating func pick(card fill: RecentSetupCard.Fill) {
        dropPreset()
        presetModes = [:]
        launcher = fill.launcher
        if let mode = fill.mode { rememberedMode = mode }
        if let effort = fill.effort { rememberedEffort = effort }
    }

    // MARK: What the picks come to

    /// The effort picked: the preset's, else the one by hand for that launcher.
    func effort(for launcher: Launcher?) -> String {
        if let preset { return OrchestratorModelLogic.isOrchestratorModelID(preset.model) ? "" : preset.effort ?? "" }
        return efforts[Self.owner(launcher)] ?? ""
    }

    /// The permission a start on a launcher gets: the preset's mode, else the one by hand, else what `configured` says.
    func permission(on launcher: Launcher?, configured: String?, host: String? = nil) -> StartPermission {
        let owner = Self.owner(launcher), asked = presetModes[owner]
        return StartModes.permission(asked ?? modes[owner] ?? "", asked: asked != nil, configured: configured, host: host, for: launcher)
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
    /// The permission mode Model Configuration names, for a start with none picked, whichever launcher runs it.
    var configured: String?
    /// The engine it opens in: the workspace's, else the computer's default.
    var host: String?
    /// The hub passes a speed on with a start (`session_start_service_tier`).
    var takesSpeed = false

    /// How the launcher takes an effort: its list says, else as the web's `effortRule`: a Codex takes those its model reports.
    private var effortRule: String? { choice?.effortRule ?? (entry?.isCodex == true ? "listed" : nil) }

    /// The efforts the model that will run takes: rendered directly from server-supplied `effort_options` / `effort_rule`
    /// when present, otherwise falling back to legacy launcher rules (`StartModes.efforts`).
    var efforts: [SessionModes.Option] {
        StartModes.efforts(known: choice?.efforts, for: entry, rule: effortRule, serverSupplied: choice?.hasServerEffortOptions == true)
    }

    /// The `effort` the start sends: the preset's or the one by hand, when the model takes it.
    var effort: String? {
        guard !orchestrated else { return nil }
        let picked = picks.effort(for: entry)
        return efforts.contains { $0.id == picked } ? picked : nil
    }

    /// What a speed is picked on now: a Codex, the model it will run and the engine it opens in, where they offer one; nil:
    /// nothing to pick. Not in the desktop app, which keeps its own.
    var speedTarget: NewAgentPicks.Speed.Target? {
        guard takesSpeed, let entry, entry.isCodex, !entry.startsInDesktopApp, let model = choice?.speeds?.model else { return nil }
        return .init(launcher: entry.name, model: model, host: host ?? "")
    }

    /// The speeds to pick besides Use Launcher's.
    var speeds: [SessionSpeed.Choice] { speedTarget == nil ? [] : choice?.speeds?.choices ?? [] }

    /// The speed the start names; nil: none picked, and nothing is sent.
    var speed: SessionSpeed.Choice? {
        guard let picked = picks.speed, picked.target == speedTarget else { return nil }
        return speeds.first { $0.id == picked.id }
    }

    /// The `launcher` the start sends; "": none, it follows the default. A speed is its launcher's, so the start names that.
    var launcher: String { speed == nil ? picks.launcher : speedTarget?.launcher ?? picks.launcher }

    var permission: StartPermission { picks.permission(on: entry, configured: configured, host: host) }

    /// The modes to pick besides Use Launcher's. A Codex that lists none has no field for one: only the one a preset picked is
    /// there, for Use Launcher's to replace. Empty: no choice, the form says `permission` all the same.
    var modes: [SessionModes.Option] {
        let modes = StartModes.modes(for: entry)
        guard entry?.isCodex == true, StartModes.listed(entry) == nil else { return modes }
        return modes.filter { $0.id == permission.row }
    }

    /// Use Launcher's in words. Marked, it says what the start as shown gets, a preset's `default` included; else what picking
    /// it would get: none is picked then, so the mode it names is Model Configuration's or the computer's.
    var followWords: String {
        let start = permission.row.isEmpty ? permission : StartModes.permission("", asked: false, configured: configured, host: host, for: entry)
        if start.inherited { return String(localized: "Model Configuration: \(start.words)") }
        return start.runs.isEmpty ? start.words : String(localized: "Use Launcher's (\(start.words))")
    }

    /// Under the Permission Mode row: what the mode the start runs in does as this launcher runs it (Allow Everything that can be
    /// switched back where the launcher lists its modes), or that Model Configuration's runs with none picked, as the web says.
    /// Else what holds in the launcher's own approval, which may allow everything, whichever agent but Claude Code it is. One
    /// that lists its modes (#8261) can be switched in the chat later, which it says except in a terminal; one from an older
    /// computer promises nothing about that, its mode can't be changed in the chat there (#8144).
    var modeNote: String {
        if permission.refused != nil { return "" }
        if permission.inherited { return String(localized: "Starts in \(permission.words), as Model Configuration says.") }
        if let detail = StartModes.detail(permission.row, for: entry) { return detail }
        if !permission.runs.isEmpty { return String(localized: "Starts in \(permission.words), as this computer is set.") }
        if StartModes.isClaudeCode(entry) {
            return efforts.isEmpty ? String(localized: "This model's thinking effort can't be changed. You can change the permission mode anytime in the chat.")
                : String(localized: "You can change the permission mode and thinking effort anytime in the chat.")
        }
        guard permission.picked == nil, StartModes.limited(entry), !StartModes.inTerminal(entry), !modes.isEmpty else {
            return SessionModes.listedOption(SessionModes.ModeID.launcherDefault).detail
        }
        return StartModes.listed(entry) != nil ? String(localized: "This agent uses its own approval settings unless you choose Allow Everything. You can switch in the chat later.")
            : String(localized: "This agent uses its own approval settings unless you choose Allow Everything.")
    }

    /// The mode the computer remembers after the start: Claude Code's. Nil: another launcher's start, which leaves it as it was.
    var remembersMode: String? { StartModes.isClaudeCode(entry) ? permission.picked ?? picks.rememberedMode : nil }

    /// The effort it remembers, on a hub without Model Configuration: Claude Code's, as `remembersMode`.
    var remembersEffort: String? { StartModes.isClaudeCode(entry) ? effort ?? "" : nil }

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
