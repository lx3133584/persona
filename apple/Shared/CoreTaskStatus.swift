import Foundation
import PersonaWire

/// Where a task stands as the hub says it: its phase, and why an idle one is idle (#24266), in the words of the web's
/// Tasks page (`taskStatusLabel`), so one task never says two things on two pages. The Tasks pages have both on the task
/// itself, the tray over the composer and the to-do's page on the to-do; the app works out neither.
/// spec/fixtures/task-status holds the hub, the web and the app together.
nonisolated struct CoreTaskStatus: Hashable, Sendable {
    var phase: CoreTaskPhase
    /// On an idle task, when the hub knows.
    var idle: CoreTaskIdleReason?

    init(phase: CoreTaskPhase, idle: CoreTaskIdleReason? = nil) {
        self.phase = phase
        self.idle = idle
    }

    init(_ summary: TaskSummary) {
        self.init(phase: summary.phase, idle: summary.idle?.reason)
    }

    /// A to-do's own status, its subtasks aside. Nil from a hub that does not send it: each place then says what it can of
    /// the to-do's Agents.
    init?(_ todo: TodoItem) {
        guard let phase = todo.taskPhase else { return nil }
        self.init(phase: phase, idle: todo.taskIdle)
    }

    /// The status in words: why an idle task is idle, else its phase. A task nobody has started, an older hub that does
    /// not say why, and a reason this build does not know say the idle phase's word.
    var title: String {
        switch phase {
        case .idle: return idleTitle
        case .working: return StateName.working.text
        case .waiting: return StateName.taskWaiting.text
        case .needsYou: return StateName.needsYou.text
        case .pendingReview: return StateName.taskToVerify
        case .done: return StateName.done.text
        case .cancelled: return StateName.taskCancelled
        case .unknown: return StateName.unknown.text // a newer hub's: not known to be at work
        }
    }

    private var idleTitle: String {
        switch idle {
        case .queued: StateName.taskQueued
        case .startFailed: StateName.taskFailed
        case .finished: StateName.followUp.text
        case .stopped: StateName.taskUnattended
        case .computerOffline: StateName.taskComputerOffline
        case .notStarted, .unknown, nil: StateName.taskNotStarted
        }
    }
}
