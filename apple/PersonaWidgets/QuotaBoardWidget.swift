import SwiftUI
import WidgetKit

/// The Quota Board (docs/apple/home-widgets.md「Quota Board」): what is left of six subscription accounts' week, on one
/// medium widget. Unlike the other home widgets it reads the hub itself, so it needs no push and no open app.
struct QuotaBoardHomeWidget: Widget {
    var body: some WidgetConfiguration {
        StaticConfiguration(kind: QuotaBoard.widgetKind, provider: QuotaBoardProvider()) { entry in
            QuotaBoardWidgetView(entry: entry)
                .environment(\.locale, LanguageStore.drawingLocale)
        }
        .configurationDisplayName(Text("Quota Left [Quota Board]"))
        .description(Text("How much of each subscription's week is left: GPT, Claude and Google. [Quota Board]"))
        .supportedFamilies([.systemMedium])
        // The board draws to its own measures; the system's margins would squeeze it on small phones.
        .contentMarginsDisabled()
    }
}

struct QuotaBoardProvider: TimelineProvider {
    /// Empty glass: the system hides a placeholder's words but not its shapes, and made-up levels would pass for real ones.
    func placeholder(in context: Context) -> QuotaEntry { QuotaEntry(date: .now, board: nil) }

    func getSnapshot(in context: Context, completion: @escaping @Sendable (QuotaEntry) -> Void) {
        // The widget gallery shows what it will look like, not an empty board.
        if context.isPreview { return completion(QuotaEntry(date: .now, board: QuotaBoard.sample(at: .now))) }
        Task { completion(await QuotaRefresh.current()) }
    }

    func getTimeline(in context: Context, completion: @escaping @Sendable (Timeline<QuotaEntry>) -> Void) {
        Task { completion(QuotaRefresh.timeline(await QuotaRefresh.refreshed())) }
    }
}
