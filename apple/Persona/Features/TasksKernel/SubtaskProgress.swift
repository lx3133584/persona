import PersonaWire
import SwiftUI
import TasksKernel

/// How a task's direct subtasks stand, as the web's task page counts them (`spec/fixtures/task-detail`, `subtasks`): one
/// that ended, done or cancelled, is behind it, and one of the others may need you.
nonisolated struct SubtaskProgress: Equatable, Sendable {
    var done: Int
    var total: Int
    var needsYou: Int

    /// From the subtasks themselves; nil without any.
    init?(_ subtasks: [TaskSummary]) {
        guard !subtasks.isEmpty else { return nil }
        total = subtasks.count
        done = subtasks.count(where: { TasksKernelFormat.isTerminal($0.phase) })
        needsYou = subtasks.count(where: { $0.phase == .needsYou })
    }

    /// The hub's own count of them (`child_summary`); nil without any.
    init?(_ summary: TodoChildSummary?) {
        guard let summary, summary.total > 0 else { return nil }
        (done, total, needsYou) = (summary.done, summary.total, summary.needsYou)
    }
}

/// "Subtasks 2/5" under a task's title, with "1 needs you" after it when one does.
struct SubtaskProgressLine: View {
    let progress: SubtaskProgress

    var body: some View {
        HStack(spacing: Theme.Space.s) {
            Label("Subtasks \(progress.done)/\(progress.total) [Row Steps]", systemImage: Theme.Icon.todo)
                .foregroundStyle(.secondary)
            if progress.needsYou > 0 {
                Text(StateName.count(.needsYou, progress.needsYou))
                    .fontWeight(.semibold)
                    .foregroundStyle(StatusPalette.needsYou.text)
            }
        }
        .font(Theme.Font.caption)
        .monospacedDigit()
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("task.subtasks.progress")
    }
}
