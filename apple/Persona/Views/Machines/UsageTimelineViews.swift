import SwiftUI
import PersonaWire

/// The usage card's reset timeline (#13173): one chart for all of the card's accounts on a shared axis (now, 6h, 12h, 1d,
/// 3d, 5d, 7d; the first day takes 45% of the width), a row per account in the quota list's order: its whole name and plan
/// on a line of their own (beside the bars there was room for "Claude…" only, the same for every Claude account), then a
/// teal 5h bar over a blue 7d bar running from the now line to its reset, a hollow dot at the end and the time left. The
/// geometry is `UsageWindows.timelineRows` (unit-tested); the look is these views only.
/// Large pools lay out their account rows lazily on the shared grid (#32560, P6).
struct UsageResetTimelineChart: View {
    var rows: [UsageTimelineRow]
    var now: Date
    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        VStack(alignment: .leading, spacing: Theme.Space.xs) {
            Text("Reset timeline", comment: "Usage card: the chart of when each account's windows reset")
                .font(Theme.Font.label).foregroundStyle(Color.secondary).lineLimit(1)
            axis
            LazyVStack(spacing: 0) {
                ForEach(Array(rows.enumerated()), id: \.element.id) { i, row in
                    UsageTimelineRowView(row: row, now: now, banded: i % 2 == 0)
                }
            }
            .background { grid }
            legend
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("usage.timeline")
    }

    private var axis: some View {
        GeometryReader { geo in
            let scale = Theme.textScale(typeSize)
            // The 6h tick keeps its line but not its label: on a phone's width it would sit on top of "Now".
            ForEach(UsageWindows.timelineTickHours.filter { $0 != 6 }, id: \.self) { h in
                let x = geo.size.width * UsageWindows.timelinePosition(hours: h)
                Text(Self.tickLabel(h)).font(Theme.Font.label).lineLimit(1).fixedSize()
                    .foregroundStyle(h == 0 ? Color.primary : Color.secondary)
                    .position(x: h == 0 ? x + Theme.Space.l * scale : min(max(x, Theme.Space.l * scale), geo.size.width - Theme.Space.s * scale),
                              y: Theme.Space.s * scale)
            }
        }
        .frame(height: Theme.Space.l * Theme.textScale(typeSize))
        .accessibilityHidden(true)
    }

    /// Vertical lines at the ticks, the now line heavier and in the text colour.
    private var grid: some View {
        GeometryReader { geo in
            ForEach(UsageWindows.timelineTickHours, id: \.self) { h in
                Rectangle().fill(h == 0 ? Color.primary : Theme.Fill.chip)
                    .frame(width: h == 0 ? Theme.Size.rule : Theme.Size.hairline)
                    .offset(x: geo.size.width * UsageWindows.timelinePosition(hours: h))
            }
        }
        .accessibilityHidden(true)
    }

    private var legend: some View {
        FlowLayoutRow(spacing: Theme.Space.m) {
            legendKey(Theme.Hue.teal, String(localized: "5h window resets", comment: "Usage timeline legend"))
            legendKey(Theme.Hue.blue, String(localized: "7d window resets", comment: "Usage timeline legend"))
        }
        .font(Theme.Font.label).foregroundStyle(Color.secondary)
        .accessibilityHidden(true)
    }

    private func legendKey(_ color: Color, _ text: String) -> some View {
        HStack(spacing: Theme.Space.xs) {
            Capsule().fill(color).frame(width: Theme.Space.l, height: Theme.Size.timelineCap)
            Text(text).lineLimit(1)
        }
    }

    static func tickLabel(_ hours: Double) -> String {
        switch hours {
        case 0: String(localized: "Now", comment: "Usage timeline axis: the left edge")
        case ..<24: String(localized: "usage.axis.hours", defaultValue: "\(Int(hours))h", comment: "Usage timeline axis tick: hours, kept short in every language")
        default: String(localized: "usage.axis.days", defaultValue: "\(Int(hours / 24))d", comment: "Usage timeline axis tick: days, kept short in every language")
        }
    }
}

private struct UsageTimelineRowView: View {
    var row: UsageTimelineRow
    var now: Date
    var banded: Bool
    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        #if DEBUG || PERF_SIGNPOST
        let _ = PerfTrace.body("UsageTimelineRow")
        #endif
        VStack(alignment: .leading, spacing: 0) {
            name
            // Only the windows the account has: with the name above, half a row left empty would read as a gap.
            if let cap = row.fiveHour { bar(cap, color: Theme.Hue.teal, height: Theme.Size.timelineCap) }
            if let cap = row.week { bar(cap, color: Theme.Hue.blue, height: Theme.Size.timelineCapWide) }
        }
        .padding(.vertical, Theme.Space.xxs)
        .background { band }
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(spoken)
    }

    /// The whole name, on as many lines as it takes, then the plan: names of one provider often differ at their end only.
    private var name: some View {
        let plan = row.plan.isEmpty ? Text(verbatim: "") : Text(verbatim: " · \(row.plan)").foregroundStyle(.tertiary)
        return Text("\(Text(verbatim: row.name).foregroundStyle(Color.secondary))\(plan)")
            .font(Theme.Font.label)
            .fixedSize(horizontal: false, vertical: true)
            .padding(.leading, Theme.Space.s) // clear of the now line
    }

    /// Every other row has a faint band behind it.
    @ViewBuilder private var band: some View {
        if banded {
            RoundedRectangle(cornerRadius: Theme.Radius.badge).fill(Theme.Fill.chip.opacity(0.4))
        }
    }

    /// "Name, 5h resets in 4 hours, 7d resets in 2 days".
    private var spoken: String {
        var parts: [String] = [row.name]
        if let c = row.fiveHour { parts.append("5h " + Self.left(c)) }
        if let c = row.week { parts.append("7d " + Self.left(c)) }
        return parts.joined(separator: String(localized: ", ", comment: "Separator between the parts of a VoiceOver label"))
    }

    private static func left(_ c: UsageTimelineCap) -> String {
        UsageWindows.resetLabel(c.resetsAt, now: c.resetsAt.addingTimeInterval(-c.seconds))
    }

    /// One window's bar with its time left, as tall as the text size makes them: the time may be written inside the bar.
    private func bar(_ cap: UsageTimelineCap, color: Color, height: CGFloat) -> some View {
        let scale = Theme.textScale(typeSize)
        return GeometryReader { geo in bar(cap, color: color, height: height * scale, width: geo.size.width) }
            .frame(height: Theme.Size.timelineLane * scale)
    }

    /// A bar from the now line to the cap, fading in from the left, a hollow dot at the end and the time left: beside the
    /// dot, or inside the bar in white when the end is far right.
    private func bar(_ cap: UsageTimelineCap, color: Color, height: CGFloat, width: CGFloat) -> some View {
        let dot = Theme.Size.timelineEnd
        let end = width * cap.position
        let inside = cap.position > UsageResetTimelineChart.insideLabelFrom
        let label = Text(UsageWindows.shortDuration(cap.seconds)).font(Theme.Font.labelStrong.monospacedDigit()).lineLimit(1).fixedSize()
        return ZStack(alignment: .leading) {
            Capsule().fill(LinearGradient(colors: [color.opacity(0), color], startPoint: .leading, endPoint: .trailing))
                .frame(width: max(dot, end), height: height)
            Circle().fill(Theme.Fill.chip).overlay(Circle().stroke(color, lineWidth: Theme.Size.rule))
                .frame(width: dot, height: dot)
                .offset(x: end - dot)
            if inside {
                label.foregroundStyle(Color.white).frame(width: max(0, end - dot), alignment: .trailing)
            } else {
                label.foregroundStyle(color).padding(.leading, max(dot, end) + Theme.Space.xs)
            }
        }
        .frame(width: width, alignment: .leading)
        .frame(maxHeight: .infinity)
    }
}

extension UsageResetTimelineChart {
    /// Past this share of the width a bar's time left is written inside it, in white.
    static let insideLabelFrom = 0.8
}
