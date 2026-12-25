import PersonaWire
import SwiftUI

/// A decision put off with Later, on its task's page, whichever device it was put off on: when it shows again, and Show Now
/// to have it back (the web's `DecisionLaterNotice`). Nothing for a round that was not.
struct DecisionLaterNotice: View {
    let todo: TodoItem?
    /// Whether the hub takes it back from this page: the task's own manager on the Tasks page, as on the web's, and every
    /// manager (`TasksStore.hubKeepsLater`) on the page a chat opens.
    let canTakeBack: Bool

    private var tasks: TasksStore { .shared }

    var body: some View {
        if let todo, let later = todo.activeDecisionLater {
            Section(String(localized: "Later [Task Views 9d2ca2]")) {
                ViewThatFits(in: .horizontal) {
                    HStack(spacing: Theme.Space.m) {
                        words(later).lineLimit(1).fixedSize()
                        Spacer(minLength: 0)
                        showNow(todo, later)
                    }
                    VStack(alignment: .leading, spacing: Theme.Space.s) {
                        words(later)
                        showNow(todo, later)
                    }
                }
                .padding(.vertical, Theme.Space.xxs)
                .themedRow()
            }
        }
    }

    private func words(_ later: DecisionLater) -> some View {
        let time = JSON.parseDate(later.laterUntil).map { TasksKernelFormat.shortDateTime($0) } ?? ""
        return Text("Shows again at \(time) [Decision Later]")
            .font(Theme.Font.secondary)
            .foregroundStyle(.secondary)
            .accessibilityIdentifier("task.later.until")
    }

    @ViewBuilder private func showNow(_ todo: TodoItem, _ later: DecisionLater) -> some View {
        if canTakeBack, let receipt = later.receipt {
            Button {
                Task { await tasks.showNow(todo, later: later, receipt: receipt) }
            } label: {
                Text("Show Now [Decision Later]").lineLimit(1)
            }
            .themedButton()
            .disabled(tasks.busyDecisions.contains(todo.id))
            .accessibilityIdentifier("task.later.showNow")
        }
    }
}
