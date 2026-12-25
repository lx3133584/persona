import Foundation
import PersonaWire

/// A task's linked Agents as its page lists them, by the web's rule (`splitLinkedAgents`, web/src/views/tasks/task-linked-agents.ts):
/// which are still there and where each stands, and which are past. The task's page and a to-do's page both read it, for
/// their Agent rows and for whether Hand to Agent leads. spec/fixtures/task-detail holds the cases the web replays too.
nonisolated struct TaskLinkedAgents: Sendable {
    /// What the app knows of a linked Agent's session.
    enum Known: Sendable {
        case row(Session)
        /// The hub was asked for it by id and has none.
        case gone
        /// Not read yet, or the read failed.
        case unread
    }

    enum Standing: Hashable, Sendable {
        /// Still there. `unknown` while no row of it is read and while its computer does not say.
        case active(AgentState)
        /// Not running any more; on a closed task, whatever it was at when it was not at work.
        case stopped(AgentState)
        /// Archived, or the hub has no such session any more.
        case ended
        /// The task let go of it.
        case released
    }

    struct Row: Identifiable, Sendable {
        var agent: TodoItem.Agent
        var session: Session?
        var standing: Standing

        var id: String { "\(agent.machineID)/\(agent.sessionID)" }
        var needsYou: Bool { standing == .active(.needsYou) }
        var isActive: Bool { if case .active = standing { true } else { false } }
    }

    /// The ones that wait for the owner first, then the rest still there, then the past ones, each as they were linked: a
    /// row moves only when it starts or stops waiting for the owner, or stops.
    let rows: [Row]

    /// `closed`: the task is done or cancelled. `cards`: the pending cards shown on a session.
    init(_ agents: [TodoItem.Agent], closed: Bool, known: (TodoItem.Agent) -> Known, cards: (Session) -> [Interaction]) {
        let linked = agents.map { agent -> Row in
            guard agent.isActive else { return Row(agent: agent, session: nil, standing: .released) }
            switch known(agent) {
            case .row(let session) where session.isArchivedAgent:
                return Row(agent: agent, session: session, standing: .ended)
            case .row(let session):
                let state = Self.state(session, cards: cards(session))
                let atWork = state == .working || state == .needsYou
                return Row(agent: agent, session: session, standing: state == .offline || (closed && !atWork) ? .stopped(state) : .active(state))
            case .gone:
                return Row(agent: agent, session: nil, standing: .ended)
            case .unread:
                return Row(agent: agent, session: nil, standing: closed ? .ended : .active(.unknown))
            }
        }
        rows = linked.filter(\.needsYou) + linked.filter { $0.isActive && !$0.needsYou } + linked.filter { !$0.isActive }
    }

    /// Whether somebody is on the task, so that Hand to Agent is not its page's main action. `idle` is why the hub says the
    /// task is idle: once it says nobody works on it (`stopped`), an Agent whose own row cannot tell that it is gone (one
    /// that ended on a model error, one not read) does not stand in the way. One at work, or waiting for the owner, does.
    func attended(idle: CoreTaskIdleReason?) -> Bool {
        rows.contains {
            guard case .active(let state) = $0.standing else { return false }
            return idle != .stopped || state == .working || state == .needsYou
        }
    }

    /// Where a session stands for its task (the web's `todoAgentState`): a pending card of its own, or of a row folded under
    /// it, that is the owner's to answer comes first, and one only the task's supervisor holds is work; then the hub's view.
    static func state(_ session: Session, cards: [Interaction]) -> AgentState {
        let own = cards.filter { !$0.isDisplayMirror && ($0.sessionKey == session.key || $0.requestHomeKey == session.key) }
        if own.contains(where: { $0.delegating != true }) { return .needsYou }
        if !own.isEmpty, own.allSatisfy(\.supervisorHeld) { return .working }
        return session.view?.legacyState ?? ChildSessions.foldedState(session)
    }
}
