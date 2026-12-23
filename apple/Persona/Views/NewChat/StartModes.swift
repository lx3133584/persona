import Foundation

/// The permission a start gets, worked out once (`StartModes.permission`): the Permission Mode row, the lines that say it,
/// what holds the start back, the request and the mode remembered all read this one.
nonisolated struct StartPermission: Equatable {
    /// The `permission_mode` it sends; nil: none, which leaves it to the one Model Configuration names, on any launcher.
    var sends: String?
    /// The mode it is held to; "": the launcher's own approval, which may already allow everything: never Ask First.
    var runs = ""
    /// `runs` is Model Configuration's, which the hub gives a start that sends none.
    var inherited = false
    /// A preset's mode its launcher can't run: nothing starts until another is picked, never in one nobody chose.
    var refused: String?
    /// The row marked; "": Use Launcher's.
    var row = ""

    /// 「只规划」, 「跟随启动器」, 「只规划（不支持）」.
    var words: String {
        guard let refused else { return StartModes.words(runs) }
        return String(localized: "\(StartModes.words(refused)) (not supported)")
    }
}

/// What New Agent offers for a start's permission mode and thinking effort, by the launcher that will run (#8144, #8261).
/// Claude Code's launchers take its five modes, and the efforts its model lists. A provider of another agent that Paseo
/// runs (Grok, OpenCode, Paseo's Codex…) takes none of Claude Code's modes: the bridge refuses Plan Only for it
/// (`readonly_unsupported`) and drops Ask First, Auto-Edit and Auto. Its launcher lists the modes a start on it takes
/// (`Launcher.permissionModes`): its own approval (Use Launcher's, sent as no mode) and, where it has one, Allow
/// Everything (Paseo's Auto Accept or full access, docs/integrations/paseo.md "Capabilities"); and it takes only the
/// efforts its model lists. Both are picked on the sheet and never remembered, the same rule as the web and Android
/// (docs/design/DESIGN_SYSTEM.md "Permission modes a provider lists (#8261)"). A computer older than that list says
/// nothing: there a Paseo provider that is neither Claude Code nor Codex is told by its agent instead (#8144). A native
/// omp start takes neither (`Launcher.startsOmp`): omp's own config decides, and the node refuses a start that sets
/// them. A registered omp runtime keeps its own listed modes and efforts (#12173).
nonisolated enum StartModes {
    /// The permission modes a start on it takes when they are not Claude Code's (the node's `permission_modes`, #8261);
    /// nil for Claude Code's launchers, for the others, which take none, and from an older computer.
    static func listed(_ launcher: Launcher?) -> [String]? {
        // A native omp start always uses the launcher's own approval. It does not advertise Claude's controls.
        if launcher?.startsOmp == true { return [SessionModes.ModeID.launcherDefault] }
        guard let modes = launcher?.permissionModes, !modes.isEmpty else { return nil }
        return modes
    }

    /// A known terminal Traex, discovered in the shell or explicitly typed without another runtime source. It takes no
    /// Claude Code start choices; Paseo, desktop and unknown runtime sources keep their own paths (#1842).
    static func terminalTraex(_ launcher: Launcher?) -> Bool {
        guard let launcher, launcher.isTraex else { return false }
        return launcher.source == "zshrc" || launcher.source?.isEmpty != false
    }

    /// Whether a launcher refuses Persona start permission modes: descriptor-declared `refusesStartPermissionModes`
    /// first (when not overridden by runtime-listed modes such as Paseo), else legacy `terminalTraex` / `startsOmp`.
    static func refusesStartModes(_ launcher: Launcher?) -> Bool {
        if launcher?.startsOmp == true { return true }
        if listed(launcher) != nil { return false }
        if launcher?.driver?.refusesStartPermissionModes == true { return true }
        return terminalTraex(launcher)
    }

    /// It takes its own modes, not Claude Code's: it lists them (`listed`), or, from a computer older than that list, it
    /// is a launcher of the Paseo engine (`source` "paseo") whose agent is neither Claude Code nor Codex, which the node
    /// reports with an agent of its own ("paseo", #8144). So do Pi and DSH, which start in their own whatever is sent.
    static func limited(_ launcher: Launcher?) -> Bool {
        if listed(launcher) != nil { return true }
        guard let launcher else { return false }
        let agent = launcher.runtimeAgent ?? ""
        if agent == "pi" || agent == "dsh" { return true }
        return launcher.source == MachineEngine.paseo.rawValue && !agent.isEmpty && !launcher.isClaude && !launcher.isCodex
    }

    /// Claude Code alone: the mode remembered per computer is its, `default` makes it ask first and Auto-Edit ask before
    /// commands. Another agent's own approval decides, set on the computer, and may allow everything.
    static func isClaudeCode(_ launcher: Launcher?) -> Bool { listed(launcher) == nil && launcher?.isClaude != false }

    /// Antigravity, which New Agent opens in a terminal whatever lists it, and the login shell's Cursor, whose computer doesn't
    /// say when a start goes over ACP instead. Only its command holds such a start to a mode, which can't be changed later.
    static func inTerminal(_ launcher: Launcher?) -> Bool {
        launcher?.resolvedFamily == .agy || (launcher?.runtimeAgent == "cursor" && launcher?.isMachineLauncher == true)
    }

    /// The mode a start sent `mode` is held to; "" where a terminal Cursor's command says nothing of it, so its own approval
    /// decides (spec/fixtures/new-agent/terminal-modes.json).
    private static func held(_ mode: String, on launcher: Launcher?) -> String {
        guard inTerminal(launcher), launcher?.runtimeAgent == "cursor" else { return mode }
        return mode == "plan" || mode == SessionModes.ModeID.bypass ? mode : ""
    }

    /// The permission modes offered besides the launcher's own (Use Launcher's): runtime-listed modes first; else the
    /// driver descriptor's declared vocabulary (empty when `refusesStartPermissionModes`); else Claude Code's five or
    /// Allow Everything for a limited launcher that lists none. `default` is a row only where it asks first. Empty: no choice.
    static func modes(for launcher: Launcher?) -> [SessionModes.Option] {
        let modes = taken(launcher)
        guard !isClaudeCode(launcher) else { return modes }
        return modes.filter { $0.id != SessionModes.ModeID.launcherDefault }.map { mode in
            let detail = held(mode.id, on: launcher).isEmpty ? SessionModes.listedOption(SessionModes.ModeID.launcherDefault).detail
                : mode.id != "acceptEdits" ? mode.detail
                : String(localized: "Edits files without asking. Its own approval settings decide about commands, and may already allow them")
            return .init(id: mode.id, title: mode.title, detail: detail, symbol: mode.symbol)
        }
    }

    private static func taken(_ launcher: Launcher?) -> [SessionModes.Option] {
        if refusesStartModes(launcher) { return [] }
        if let listed = listed(launcher) {
            // In a terminal Allow Everything can't be switched back in the chat.
            return listed.compactMap { inTerminal(launcher) ? SessionModes.mode($0) : SessionModes.listedOption($0) }
        }
        if let driver = launcher?.driver, let known = driver.knownPermissionModes, !known.isEmpty {
            return SessionModes.permissionOptions(for: driver)
        }
        return SessionModes.permissionModes.filter { !limited(launcher) || $0.id == SessionModes.ModeID.bypass }
    }

    /// The mode a start sends: the pick when the launcher runs it; nil for the launcher's own, or a mode it can't run.
    static func sent(_ mode: String, for launcher: Launcher?) -> String? {
        guard !mode.isEmpty, modes(for: launcher).contains(where: { $0.id == mode }) else { return nil }
        return mode
    }

    /// Whether it runs a mode. A Codex that lists none runs read-only for Plan Only and takes Allow Everything; the node leaves
    /// its own settings for any other (docs/integrations/codex.md "Read-only tasks"), and for all in the Codex App.
    private static func runs(_ mode: String, on launcher: Launcher?) -> Bool {
        guard let launcher, launcher.isCodex, listed(launcher) == nil else { return sent(mode, for: launcher) != nil }
        return !launcher.startsInDesktopApp && (mode == "plan" || mode == SessionModes.ModeID.bypass)
    }

    /// `default` where a start asks for the launcher's own approval by it, over Model Configuration's and the mode its computer
    /// starts it in. Nil where it is Ask First (Claude Code) or not taken: the node refuses any mode for a login shell's agent
    /// it knows none of.
    static func own(_ launcher: Launcher?) -> String? {
        let own = SessionModes.ModeID.launcherDefault
        guard let launcher, !isClaudeCode(launcher), !refusesStartModes(launcher) else { return nil }
        let takes = !limited(launcher) && (launcher.isCodex || inTerminal(launcher) || !launcher.isMachineLauncher)
        return listed(launcher)?.contains(own) ?? takes ? own : nil
    }

    /// What a start with `mode` picked gets; "": none. `asked`: by a preset, whose mode holds the start when the launcher can't
    /// run it; a remembered one is only left out. `configured`: Model Configuration's, which runs when the start sends none.
    static func permission(_ mode: String, asked: Bool, configured: String? = nil, for launcher: Launcher?) -> StartPermission {
        let own = own(launcher)
        if runs(mode, on: launcher) { return StartPermission(sends: mode, runs: held(mode, on: launcher), row: mode) }
        if mode == own { return StartPermission(sends: mode) }
        if asked, !mode.isEmpty, mode != SessionModes.ModeID.launcherDefault { return StartPermission(refused: mode, row: mode) }
        // None is sent: Model Configuration's, else the one the computer starts the launcher in, not always its own: Allow
        // Everything in a terminal, also where an older hub doesn't say.
        let given = configured.flatMap { $0.isEmpty ? nil : $0 }
        let starts = launcher?.defaultPermissionMode ?? (inTerminal(launcher) ? SessionModes.ModeID.bypass : nil)
        guard let mode = given ?? (own == nil ? nil : starts) else { return StartPermission() }
        // An Antigravity without Auto is started in Allow Everything for it (node/workagent.go, `agyAutoModeUnavailable`).
        let falls = mode == "auto" && launcher?.resolvedFamily == .agy ? SessionModes.ModeID.bypass : ""
        let runs = runs(mode, on: launcher) ? held(mode, on: launcher) : falls
        // Marked where Use Launcher's would send another, so that one is there to pick.
        return StartPermission(runs: runs, inherited: given != nil && !runs.isEmpty, row: own == nil ? "" : runs)
    }

    /// A mode in words; "": the launcher's own.
    static func words(_ mode: String) -> String {
        mode.isEmpty ? String(localized: "Use Launcher's") : SessionModes.modeLabel(mode) ?? mode
    }

    /// What a picked mode does, as the launcher runs it (the section's footer); nil for the launcher's own.
    static func detail(_ mode: String, for launcher: Launcher?) -> String? {
        modes(for: launcher).first { $0.id == mode }?.detail
    }

    /// The efforts offered: when the server supplies `effort_options` or `effort_rule`, those options are rendered
    /// directly without per-agent derivation; otherwise prefers the driver descriptor's known effort vocabulary, falling
    /// back to the legacy launcher rule (all start levels when unknown, or none for a limited launcher). None for native
    /// omp or launchers that refuse start modes.
    static func efforts(
        known: [String]?,
        for launcher: Launcher?,
        rule: String? = nil,
        serverSupplied: Bool = false
    ) -> [SessionModes.Option] {
        if refusesStartModes(launcher) { return [] }
        if rule == "none" { return [] }
        guard let known else {
            if rule == "listed" { return [] }
            if rule == "any" { return SessionModes.startEffortLevels }
            if limited(launcher) { return [] }
            if let driverEfforts = SessionModes.effortOptions(for: launcher?.driver, includeAuto: false) {
                return driverEfforts
            }
            return SessionModes.startEffortLevels
        }
        if serverSupplied || rule != nil {
            return known.map { SessionModes.startEffortOption($0) }
        }
        if let driverEfforts = launcher?.driver?.knownEffortLevels, !driverEfforts.isEmpty {
            return driverEfforts
                .filter { known.contains($0.rawValue) }
                .map { SessionModes.startEffortOption($0.rawValue) }
        }
        return SessionModes.startEffortLevels.filter { known.contains($0.id) }
    }
}
