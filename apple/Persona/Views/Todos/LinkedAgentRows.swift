import PersonaWire
import SwiftUI

/// The sessions of a task's linked Agents, for the page that lists them (`TaskLinkedAgents`). The app's list of Agents is a
/// window (`sessions_list`): one that stopped a while ago is outside it, and an archived one is in none. Those are asked
/// for by id while the page is open, as the web's `lookUpTaskAgents` does, and kept here, not in the app's list.
@Observable final class LinkedAgentRows {
    private var answers: [SessionKey: TaskLinkedAgents.Known] = [:]

    /// `agents` as their task's page lists them. `listed`: a page that follows every Agent's latest line has its own rows.
    func linked(_ agents: [TodoItem.Agent], closed: Bool, in model: AppModel, listed: ((SessionKey) -> Session?)? = nil) -> TaskLinkedAgents {
        TaskLinkedAgents(agents, closed: closed) { agent in
            let key = Self.key(agent, in: model)
            return (listed?(key) ?? model.session(key)).map { .row($0) } ?? answers[key] ?? .unread
        } cards: { model.interactions(for: $0.key, known: true) }
    }

    /// The linked ones the app has no row of, once the hub says that it answers for a session by its id.
    func missing(_ agents: [TodoItem.Agent], in model: AppModel) -> [TodoItem.Agent] {
        guard model.hubFeatures.contains("sessions_lookup") else { return [] }
        return agents.filter { $0.isActive && model.session(Self.key($0, in: model)) == nil }
    }

    /// Asks for each of `agents` by id. A read that fails leaves what was known: the next one asks again.
    func read(_ agents: [TodoItem.Agent], in model: AppModel) async {
        guard !agents.isEmpty, let api = model.hub.flatMap({ model.api($0.group) }) else { return }
        await withTaskGroup(of: (SessionKey, TaskLinkedAgents.Known?).self) { reads in
            for agent in agents {
                let key = Self.key(agent, in: model), title = agent.title ?? ""
                reads.addTask {
                    guard let answer = try? await api.sessionListDetailAnswer(key, title: title, includingArchived: true) else { return (key, nil) }
                    return (key, answer.row.map { .row($0) } ?? .gone)
                }
            }
            for await (key, known) in reads { if let known { answers[key] = known } }
        }
    }

    /// The Agent's session: a to-do's Agents are on the hub-level group's computers (`AppModel.hubRef`).
    static func key(_ agent: TodoItem.Agent, in model: AppModel) -> SessionKey {
        SessionKey(group: model.hub?.group ?? "", machineID: agent.machineID, sessionID: agent.sessionID)
    }
}

extension TaskLinkedAgents.Row {
    /// Where it stands in the app's state words, as the web's row says it. An error says which: the hub's own reason.
    var words: String {
        switch standing {
        case .released: String(localized: "Released [Tasks Kernel]")
        case .ended: String(localized: "Ended")
        case .active(let state), .stopped(let state): error?.reasonText(muted: false) ?? state.label
        }
    }

    var look: Chip.Look {
        switch standing {
        case .released, .ended: .neutral
        case .active(let state), .stopped(let state): .tone(error == nil ? state.tone : StatusPalette.error)
        }
    }

    /// What its dot is drawn as.
    var dot: AgentState {
        switch standing {
        case .active(let state), .stopped(let state): state
        case .ended: .offline
        case .released: .idle
        }
    }

    /// The hub's view of a session whose last turn or start went wrong, unless a card on it already says more.
    var error: AgentView? {
        guard let view = session?.view, view.phase == .error, dot == view.legacyState else { return nil }
        return view
    }
}
