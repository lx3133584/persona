import SwiftUI

/// What follows a task row's words on the right: nothing (its end is a control of its own), › when the row opens something
/// elsewhere, or the shared fold's chevron when it opens in place (3.10.1).
enum TaskRowTrail { case none, open, folded, expanded }

/// The Assistant's one task row (the action tray's rows, and the Today card's and a brief's since the card audit's S16;
/// the web's `TaskRowFrame`): its mark, its title with its state word or time on the right, a line under it, and its
/// trail. `below`: what a row shows under its line that is not a line (a stage bar, several lines).
struct TaskRowLine<Mark: View, Below: View>: View {
    var title: String
    var detail: String
    var tint: Color? = nil
    var subtitle: String? = nil
    var subtitleTint: Color? = nil
    var subtitleLines: Int? = 1
    /// The second line's identifier (the tray's tests read it).
    var subtitleID = "action-tray.subtitle"
    var trail: TaskRowTrail = .open
    var activity: AssistantTrayActivity = .init()
    /// A digest's row: its title on one line, the state column (a time, always short) beside it. Else a tray's: a title
    /// of up to two lines (three at the interface's two largest sizes, where two hold only a few words), and state words
    /// that go under it when beside it they would leave it less than most of the row.
    var hugsDetail = false
    /// The mark and the trail on the title's line (a digest's rows, as the web's), not in the middle of the row.
    var marksTitleLine = false
    @ViewBuilder var mark: () -> Mark
    @ViewBuilder var below: () -> Below
    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        HStack(alignment: marksTitleLine ? .top : .center, spacing: Theme.Space.s) {
            titleLine { mark() }.scaledFrame(width: Theme.Size.markM)
            VStack(alignment: .leading, spacing: Theme.Space.xxs) {
                if hugsDetail {
                    HStack(spacing: Theme.Space.s) {
                        Text(title).font(Theme.Font.body).lineLimit(1)
                        Spacer(minLength: Theme.Space.s)
                        if !detail.isEmpty { state.fixedSize() }
                    }
                } else {
                    // Never wider than the row (#13656): under the title the words have its whole width, cut at the tail.
                    BesideOrUnder(gap: Theme.Space.s, lineGap: Theme.Space.xxs, alignment: .firstTextBaseline, minShare: 0.6) {
                        Text(title).font(Theme.Font.body).lineLimit(typeSize >= .xxLarge ? 3 : 2)
                            .accessibilityIdentifier("action-tray.row.title")
                        state.truncationMode(.tail)
                    }
                }
                if let subtitle {
                    Text(subtitle).font(Theme.Font.caption).lineLimit(subtitleLines)
                        .foregroundStyle(subtitleTint.map { AnyShapeStyle($0) } ?? AnyShapeStyle(.secondary))
                        .accessibilityIdentifier(subtitleID)
                }
                if activity.isActive {
                    AssistantTrayActivityLine(activity: activity)
                }
                below()
            }
            // A row that opens in place turns the shared fold's chevron (3.10.1, as the web's trays since #24685); one
            // that opens elsewhere keeps its ›.
            if trail == .folded || trail == .expanded {
                titleLine {
                    DisclosureChevron(open: trail == .expanded)
                        .font(Theme.Font.labelStrong).foregroundStyle(.secondary)
                }
            } else if trail == .open {
                titleLine {
                    ThemedIcon(Theme.Icon.disclosure)
                        .font(Theme.Font.labelStrong).foregroundStyle(.secondary)
                        .accessibilityHidden(true)
                }
            }
        }
        .padding(.horizontal, Theme.Space.m)
        .padding(.vertical, Theme.Space.s)
        .contentShape(.rect)
        .accessibilityElement(children: .combine)
    }
}

extension TaskRowLine {
    private var state: some View {
        Text(detail).font(Theme.Font.caption).lineLimit(1)
            .foregroundStyle(tint.map { AnyShapeStyle($0) } ?? AnyShapeStyle(.secondary))
    }

    /// `content` as tall as the title's line, centred on it, when the row keeps its mark there; else as it is.
    @ViewBuilder fileprivate func titleLine<Content: View>(@ViewBuilder _ content: () -> Content) -> some View {
        if marksTitleLine {
            Text(verbatim: " ").font(Theme.Font.body).hidden().overlay { content() }.accessibilityHidden(true)
        } else {
            content()
        }
    }
}

extension TaskRowLine where Below == EmptyView {
    init(title: String, detail: String, tint: Color? = nil, subtitle: String? = nil, subtitleTint: Color? = nil,
         subtitleLines: Int? = 1, subtitleID: String = "action-tray.subtitle", trail: TaskRowTrail = .open,
         activity: AssistantTrayActivity = .init(), hugsDetail: Bool = false, marksTitleLine: Bool = false,
         @ViewBuilder mark: @escaping () -> Mark) {
        self.init(title: title, detail: detail, tint: tint, subtitle: subtitle, subtitleTint: subtitleTint,
                  subtitleLines: subtitleLines, subtitleID: subtitleID, trail: trail, activity: activity,
                  hugsDetail: hugsDetail, marksTitleLine: marksTitleLine, mark: mark, below: { EmptyView() })
    }
}
