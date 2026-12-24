import Foundation
import Observation

/// The lists behind a running Claude Code session's model menus (#3754): what New Agent offers for the session's
/// launcher on its computer (`GET /api/v1/machines/{mid}/launchers/{name}/models`: Default, the agent's models with
/// their versions, the IDs typed before). The fixed aliases (`PromptItems.claudeModels`) had no Fable and no versions.
/// Read once a chat that can switch shows, kept per computer and launcher so a menu draws at once; until a list is read,
/// or when it can't be, the menus keep the fixed aliases. The rows last; that a model is used up does not (a reset, a
/// check that went through), so while the chat is in front the list is asked for again every `fresh` (the hub keeps the
/// CLI's answer and says the quotas as they are now), and a mark not said again within `lapse` holds no model back.
@Observable final class RunningModelLists {
    struct Deps {
        /// The hub of a group of hubs (`MachineRef.group`); nil: not connected.
        var api: (_ group: String) -> APIClient?
        var now: () -> Date = { .now }
        /// What stays the same as long as the group's hub does (`ReadTurns`).
        var link: (_ group: String) -> AnyObject? = { _ in nil }
        static var live: Deps { .init(api: { AppModel.shared.api($0) }, link: { AppModel.shared.link($0) }) }
    }

    static let shared = RunningModelLists()
    /// How long a list read is used before it is read again: as often as the sidebar asks for the quotas.
    static let fresh: TimeInterval = 60
    /// How long a read has: one that failed is tried again after it, one still out no longer keeps old marks.
    static let retry: TimeInterval = 30
    /// How long the hub's word that a model is used up keeps it from being picked: one missed read, not two.
    static let lapse: TimeInterval = fresh + retry

    /// By `LauncherModelsModel.key`: the rows of that launcher's list.
    private(set) var lists: [String: [AgentModel]] = [:]
    @ObservationIgnored private var asked: [String: Date] = [:]
    /// When the hub last answered for a list, so when its marks are of.
    @ObservationIgnored private var answered: [String: Date] = [:]
    /// Two reads of one list can be out at once: a chat asks again after `fresh`, an answer can take longer.
    @ObservationIgnored private var turns = ReadTurns()
    @ObservationIgnored private let deps: Deps

    init(deps: Deps = .live) { self.deps = deps }

    /// The list a session's menus offer; nil: not read (yet), or the session can't switch.
    func models(_ key: SessionKey, _ session: Session?) -> [AgentModel]? {
        guard SessionModes.switchesModel(session) else { return nil }
        let k = LauncherModelsModel.key(key.machineRef, SessionModes.launcher(session))
        return lapsed(k) ? lists[k].map(Self.unmarked) : lists[k]
    }

    /// Reads the session's list unless it was read within `fresh`. A failure is asked again next time. One that a later
    /// read has overtaken leaves everything to that one (`ReadTurns`).
    func load(_ key: SessionKey, _ session: Session?) async {
        guard SessionModes.switchesModel(session) else { return }
        let machine = key.machineRef, launcher = SessionModes.launcher(session)
        let k = LauncherModelsModel.key(machine, launcher)
        if let at = asked[k], deps.now().timeIntervalSince(at) < Self.fresh { return }
        guard let api = deps.api(machine.group) else { return unmark(k) }
        let link = deps.link(machine.group), turn = turns.begin(k)
        asked[k] = deps.now()
        let answer = try? await api.launcherModels(machine: machine.id, launcher: launcher, refresh: false)
        let ending = turns.ending(turn, sameHub: deps.link(machine.group) === link)
        if ending == .superseded { return }
        guard ending == .stands, let answer else {
            asked[k] = nil
            return unmark(k)
        }
        answered[k] = deps.now()
        // An empty list (the agent offers none) or a launcher that passes its own --model: the fixed aliases stay.
        let rows = answer.models.isEmpty || answer.locked != nil ? nil : answer.models
        if lists[k] != rows { lists[k] = rows } // the same again redraws no menu
    }

    /// `load` again and again until cancelled, for a chat that stays in front: a used-up model can be picked once the hub
    /// no longer says it is.
    func keepFresh(_ key: SessionKey, _ session: Session?) async {
        guard SessionModes.switchesModel(session) else { return }
        let k = LauncherModelsModel.key(key.machineRef, SessionModes.launcher(session))
        while !Task.isCancelled {
            async let read: Void = load(key, session)
            try? await Task.sleep(for: .seconds(Self.retry))
            unmark(k)
            await read
            let left = asked[k].map { Self.fresh - deps.now().timeIntervalSince($0) } ?? 0
            try? await Task.sleep(for: .seconds(max(1, left)))
        }
    }

    private func lapsed(_ k: String) -> Bool {
        answered[k].map { deps.now().timeIntervalSince($0) >= Self.lapse } ?? true
    }

    /// Drops marks that have lapsed, so a menu on screen draws without them too.
    private func unmark(_ k: String) {
        guard lapsed(k), let rows = lists[k], rows.contains(where: { $0.quotaLimit != nil }) else { return }
        lists[k] = Self.unmarked(rows)
    }

    private static func unmarked(_ rows: [AgentModel]) -> [AgentModel] {
        rows.map { row in
            var row = row
            row.quotaLimit = nil
            return row
        }
    }
}
