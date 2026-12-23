#if os(iOS)
import SwiftUI
import WidgetKit

/// The Quota Board widget's medium face (docs/apple/home-widgets.md「Quota Board」): a jar for GPT, two tubes for Claude
/// and a ring of three arcs for Google, each filled to what is left of the account's week.
struct QuotaBoardView: View {
    var board: QuotaBoard?
    var date: Date

    var body: some View {
        GeometryReader { proxy in
            QuotaBoardFace(board: board, date: date, m: QuotaBoardMetrics(size: proxy.size))
        }
    }
}

/// The whole widget: the board, or a line that says why there is none yet.
struct QuotaBoardWidgetView: View {
    var entry: QuotaEntry

    var body: some View {
        Group {
            if entry.paired {
                QuotaBoardView(board: entry.board, date: entry.date)
            } else {
                HomeEmpty(text: "Open Persona to connect [Home Widgets]", horizontal: true).padding(HomeWidgetTokens.halves)
            }
        }
        .widgetURL(HomeLink.widget("usage"))
        .containerBackground(for: .widget) { QuotaBoardBackground() }
    }
}

/// The widget's background; the system takes it away in the tinted and clear modes and in StandBy.
struct QuotaBoardBackground: View {
    @Environment(\.colorScheme) private var scheme

    var body: some View {
        let p = QuotaBoardPalette.of(scheme)
        ZStack {
            p.canvas
            glow(p.glows[0], x: 0.13, y: 0.21)
            glow(p.glows[1], x: 0.50, y: 0.97)
            glow(p.glows[2], x: 0.84, y: 0.30)
            p.card
            ContainerRelativeShape().strokeBorder(LinearGradient(colors: [p.cardShine, p.cardEdge], startPoint: .top, endPoint: UnitPoint(x: 0.5, y: 0.1)), lineWidth: 1)
        }
    }

    /// A soft light behind the card: three stops down a bell curve, no blur filter.
    private func glow(_ color: Color, x: CGFloat, y: CGFloat) -> some View {
        GeometryReader { proxy in
            RadialGradient(stops: [.init(color: color, location: 0), .init(color: color.opacity(0.78), location: 0.25),
                                   .init(color: color.opacity(0.36), location: 0.5), .init(color: color.opacity(0.1), location: 0.75),
                                   .init(color: color.opacity(0), location: 1)],
                           center: UnitPoint(x: x, y: y), startRadius: 0, endRadius: proxy.size.height * 0.78)
        }
    }
}

private struct QuotaBoardFace: View {
    var board: QuotaBoard?
    var date: Date
    var m: QuotaBoardMetrics
    @Environment(\.colorScheme) private var scheme
    @Environment(\.widgetRenderingMode) private var mode
    @ScaledMetric(relativeTo: .caption2) private var textSize: CGFloat = 1

    var body: some View {
        let look = QuotaLook(now: date, p: .of(scheme), mono: mode != .fullColor, m: m, text: min(max(textSize, 1), QuotaBoardMetrics.largestText))
        ZStack(alignment: .topTrailing) {
            HStack(spacing: 0) {
                QuotaGPTZone(face: faces(.gpt)[0], look: look)
                    .padding(.trailing, 5)
                    .frame(width: m.gptZone)
                    .quotaSpoken("GPT", faces(.gpt), at: date)
                QuotaClaudeZone(faces: faces(.claude), look: look)
                    .padding(.horizontal, 6)
                    .frame(width: m.claudeZone)
                    .quotaSpoken("Claude", faces(.claude), at: date)
                    .overlay(alignment: .leading) { divider(look) }
                QuotaGoogleZone(faces: faces(.google), look: look)
                    .padding(.leading, 5).padding(.trailing, 2)
                    .frame(width: m.googleZone)
                    .quotaSpoken("Google", faces(.google), at: date)
                    .overlay(alignment: .leading) { divider(look) }
            }
            badge(look)
        }
        .padding(EdgeInsets(top: m.top, leading: m.side, bottom: m.bottom, trailing: m.side))
        .frame(width: m.size.width, height: m.size.height)
    }

    private func faces(_ maker: QuotaMaker) -> [QuotaFace] {
        board?.faces(maker, at: date) ?? Array(repeating: .missing, count: maker.places)
    }

    private func divider(_ look: QuotaLook) -> some View {
        LinearGradient(stops: [.init(color: .clear, location: 0), .init(color: look.p.divider, location: 0.22),
                               .init(color: look.p.divider, location: 0.76), .init(color: .clear, location: 1)],
                       startPoint: .top, endPoint: .bottom)
            .frame(width: 1)
            .padding(.top, 20).padding(.bottom, 12)
    }

    /// What the numbers count and, once they are old, since when: under it, in the corner the ring leaves free.
    private func badge(_ look: QuotaLook) -> some View {
        VStack(alignment: .trailing, spacing: 2) {
            badge(QuotaWords.weekLeft, ink: look.p.badge, fill: look.p.badgeFill, look)
            if let board, board.isOld(at: date) {
                badge(QuotaWords.old + " " + QuotaWords.since(Date(timeIntervalSince1970: board.readAt), at: date), ink: look.p.old, fill: look.p.oldFill, look)
            }
        }
    }

    private func badge(_ text: String, ink: Color, fill: Color, _ look: QuotaLook) -> some View {
        Text(verbatim: text)
            .font(.system(size: QuotaBoardMetrics.badgeType, weight: .bold)).monospacedDigit()
            .lineLimit(1)
            .foregroundStyle(look.ink(ink))
            .padding(.horizontal, 5)
            .frame(height: QuotaBoardMetrics.brandLine)
            .background(Capsule().fill(look.fill(fill, mono: 0.16)))
    }
}

private extension View {
    func quotaSpoken(_ maker: String, _ faces: [QuotaFace], at now: Date) -> some View {
        accessibilityElement(children: .ignore).accessibilityLabel(Text(verbatim: QuotaWords.spoken(maker, faces, at: now)))
    }
}

/// Everything a part needs to draw itself: the moment, the colors, the sizes, and whether the system paints it in one color.
struct QuotaLook {
    var now: Date
    var p: QuotaBoardPalette
    /// Tinted, clear and Lock Screen modes: the system keeps only how opaque each pixel is, so parts are told apart by
    /// outline, by opacity and by space, never by color.
    var mono: Bool
    var m: QuotaBoardMetrics
    /// The reader's larger text, as far as the widget has room for it.
    var text: CGFloat

    /// Larger text goes back to its plain size before it gets any smaller, and is never cut where plain text is not.
    var wordMinScale: CGFloat { QuotaBoardMetrics.wordMinScale / text }

    func ink(_ color: Color) -> Color { mono ? .white : color }
    func fill(_ color: Color, mono opacity: Double) -> Color { mono ? .white.opacity(opacity) : color }
    func stops(_ stops: [Gradient.Stop], mono opacity: Double) -> LinearGradient {
        LinearGradient(stops: mono ? [.init(color: .white.opacity(opacity), location: 0), .init(color: .white.opacity(opacity), location: 1)] : stops,
                       startPoint: .top, endPoint: .bottom)
    }

    func tone(_ face: QuotaFace, ok: Color) -> Color {
        switch face.level {
        case .ok: ink(ok)
        case .low, .out: ink(p.alarm)
        case .unknown: ink(p.muted)
        }
    }

    func lineTone(_ line: QuotaFace.Line) -> Color {
        switch line {
        case .weekBack, .weekResets, .fiveHourLow, .off: ink(p.alarm)
        case .fiveHourBack, .paused: ink(p.ice)
        case .old: ink(p.old)
        case .noData, .fiveHourUnknown: ink(p.muted)
        case .fiveHourLeft, .fiveHourUnlimited: ink(p.name)
        }
    }

    /// The words that stand for the week's number.
    func weekTone(_ face: QuotaFace) -> Color {
        switch face.level {
        case .ok: ink(p.name)
        case .low, .out: ink(p.alarm)
        case .unknown: ink(p.muted)
        }
    }
}

// MARK: - Shared parts

private struct QuotaBrand: View {
    var maker: QuotaMaker
    var look: QuotaLook

    var body: some View {
        HStack(spacing: QuotaBoardMetrics.brandGap) {
            QuotaMark(maker: maker)
                .stroke(look.ink(color), style: StrokeStyle(lineWidth: maker == .google ? 1.05 : 0.9, lineCap: .round, lineJoin: .round))
                .frame(width: QuotaBoardMetrics.brandMark, height: QuotaBoardMetrics.brandMark)
                .widgetAccentable()
            Text(verbatim: name).font(.system(size: QuotaBoardMetrics.brandType, weight: .bold)).tracking(0.45)
                .foregroundStyle(look.ink(look.p.name))
        }
        .lineLimit(1)
        .frame(height: QuotaBoardMetrics.brandLine)
    }

    private var name: String {
        switch maker {
        case .gpt: "GPT"
        case .claude: "CLAUDE"
        case .google: "GOOGLE"
        }
    }

    private var color: Color {
        switch maker {
        case .gpt: look.p.gpt
        case .claude: look.p.claude
        case .google: look.p.google
        }
    }
}

/// "55%", or a dash when there is no number to show.
private struct QuotaNumber: View {
    var face: QuotaFace
    var size: CGFloat
    var full: CGFloat
    var tracking: CGFloat
    var color: Color
    var look: QuotaLook

    var body: some View {
        // The "Old" tag takes the room larger digits would need.
        let size = (face.percent == 100 ? full : size) * (face.hasOldTag ? 1 : look.text)
        HStack(alignment: face.percent == nil ? .center : .firstTextBaseline, spacing: 2) {
            Text(words(size)).minimumScaleFactor(0.7)
                .opacity(face.dimmed ? QuotaBoardMetrics.oldNumber : 1)
            if face.hasOldTag { QuotaOldTag(look: look).fixedSize() }
        }
        .monospacedDigit()
        .lineLimit(1)
        .fixedSize(horizontal: !face.hasOldTag, vertical: true)
        .foregroundStyle(color)
    }

    /// One text, so the digits and the smaller "%" shrink together.
    private func words(_ size: CGFloat) -> AttributedString {
        guard let percent = face.percent else {
            var dash = AttributedString("—")
            dash.font = .system(size: size, weight: .heavy)
            return dash
        }
        var digits = AttributedString("\(percent)")
        digits.font = .system(size: size, weight: .bold)
        digits.tracking = tracking * size
        var sign = AttributedString("%")
        sign.font = .system(size: size * 0.68, weight: .bold)
        return digits + sign
    }
}

private struct QuotaOldTag: View {
    var look: QuotaLook

    var body: some View {
        Text(verbatim: QuotaWords.old)
            .font(.system(size: QuotaBoardMetrics.badgeType, weight: .heavy))
            .foregroundStyle(look.ink(look.p.old))
            .padding(.horizontal, 2.5).padding(.vertical, 0.5)
            .background(RoundedRectangle(cornerRadius: 3, style: .continuous).fill(look.fill(look.p.oldFill, mono: 0.16)))
    }
}

private struct QuotaNameLine: View {
    var name: String
    var look: QuotaLook
    var dot: Color?

    var body: some View {
        HStack(spacing: 2.5) {
            if let dot { QuotaDot(color: dot, look: look) }
            Text(verbatim: name.isEmpty ? "—" : name)
                .font(.system(size: look.m.name * look.text, weight: .semibold))
                .foregroundStyle(look.ink(look.p.name))
                .minimumScaleFactor(look.wordMinScale)
        }
        .lineLimit(1)
        .frame(height: look.m.nameLine)
    }
}

private struct QuotaNoteLine: View {
    var text: String
    var color: Color
    var look: QuotaLook

    var body: some View {
        Text(verbatim: text)
            .font(.system(size: look.m.note * look.text, weight: .bold)).monospacedDigit()
            .foregroundStyle(color)
            .lineLimit(1)
            .minimumScaleFactor(look.wordMinScale)
            .frame(height: look.m.nameLine)
    }
}

private struct QuotaDot: View {
    var color: Color
    var look: QuotaLook

    var body: some View {
        Circle().fill(look.ink(color)).frame(width: QuotaBoardMetrics.dot, height: QuotaBoardMetrics.dot).widgetAccentable()
    }
}

// MARK: - GPT: a jar

private struct QuotaGPTZone: View {
    var face: QuotaFace
    var look: QuotaLook

    var body: some View {
        VStack(spacing: 0) {
            QuotaBrand(maker: .gpt, look: look)
            Spacer(minLength: 0)
            QuotaJar(face: face, look: look)
            if !face.calm {
                QuotaNoteLine(text: QuotaWords.whole(face, at: look.now), color: look.lineTone(face.line), look: look).padding(.top, 3)
            }
            if let old = QuotaWords.stoppedSince(face, at: look.now) {
                QuotaNoteLine(text: old, color: look.ink(look.p.old), look: look)
            }
            Spacer(minLength: 0)
            QuotaNameLine(name: face.name, look: look)
        }
        .frame(maxWidth: .infinity)
    }
}

private struct QuotaJar: View {
    var face: QuotaFace
    var look: QuotaLook

    var body: some View {
        let size = CGSize(width: look.m.cup.width, height: look.m.cup.height - (face.calm ? 0 : 6))
        let glass = QuotaBoardMetrics.cupGlass
        let shape = UnevenRoundedRectangle(topLeadingRadius: 12, bottomLeadingRadius: 15, bottomTrailingRadius: 15, topTrailingRadius: 12, style: .continuous)
        let room = CGSize(width: size.width - glass.leading - glass.trailing, height: size.height - glass.top - glass.bottom)
        ZStack {
            QuotaGlass(shape: shape, face: face, stops: look.p.glass, look: look)
            QuotaLiquid(face: face, size: room, stops: look.p.gptLiquid, sides: look.p.liquidSides, wave: 28.75, crest: 2.25,
                        back: look.p.gptWaveBack, front: look.p.gptWaveFront, look: look)
                .clipShape(UnevenRoundedRectangle(topLeadingRadius: 10.5, bottomLeadingRadius: 13, bottomTrailingRadius: 13, topTrailingRadius: 10.5, style: .continuous))
                .padding(glass)
            marks(room).padding(glass)
            QuotaShine(look: look, near: 4.5, width: 2)
        }
        .frame(width: size.width, height: size.height)
        .overlay(alignment: readoutPlace) { readout.padding(readoutInset) }
    }

    /// The number keeps clear of the surface: low in a jar that is at least 40 % full, high above a lower one.
    private var readoutPlace: Alignment {
        guard let percent = face.percent, percent > 0 else { return .center }
        return percent < 40 ? .top : .bottom
    }

    private var readoutInset: EdgeInsets {
        guard let percent = face.percent, percent > 0 else { return EdgeInsets(top: 0, leading: 0, bottom: 10, trailing: 0) }
        return percent < 40 ? EdgeInsets(top: 14, leading: 0, bottom: 0, trailing: 0) : EdgeInsets(top: 0, leading: 0, bottom: 10.5, trailing: 0)
    }

    @ViewBuilder private var readout: some View {
        if face.needsWeekWords {
            QuotaNoteLine(text: QuotaWords.week(face), color: look.weekTone(face), look: look).padding(.horizontal, 3)
        } else {
            number
        }
    }

    private var number: some View {
        let color = face.level == .ok ? look.p.pillNumber : face.level == .unknown ? look.p.muted : look.p.pillAlarm
        return QuotaNumber(face: face, size: look.m.cupNumber, full: look.m.cupNumberFull, tracking: -0.04, color: look.ink(color), look: look)
            .padding(.horizontal, face.hasOldTag ? 4 : face.percent == 100 ? 5 : 7).padding(.vertical, 2.5)
            .background {
                // One color cannot tell a plate from the digits on it, so there the digits stand on the faint liquid alone.
                if !look.mono {
                    Capsule().fill(look.p.pill)
                        .overlay(Capsule().strokeBorder(look.p.pillEdge, lineWidth: 0.5))
                        .background(Capsule().stroke(look.p.pillOutline, lineWidth: 1.5))
                        .shadow(color: look.p.pillShade, radius: 3, y: 2)
                }
            }
    }

    private func marks(_ room: CGSize) -> some View {
        ZStack(alignment: .topTrailing) {
            Color.clear
            ForEach([0.25, 0.5, 0.75], id: \.self) { at in
                Rectangle().fill(look.fill(look.p.mark, mono: 0.4))
                    .frame(width: at == 0.5 ? 3.5 : 2.5, height: 1)
                    .offset(x: -0.75, y: 9 + (room.height - 18) * at - 0.5)
            }
        }
    }
}

// MARK: - Claude: two tubes

private struct QuotaClaudeZone: View {
    var faces: [QuotaFace]
    var look: QuotaLook

    var body: some View {
        // One account with something to say gives both the same shape, so the two tubes always compare.
        let noted = faces.contains { !$0.calm }
        VStack(spacing: 0) {
            QuotaBrand(maker: .claude, look: look)
            Spacer(minLength: 0)
            HStack(spacing: 8) {
                ForEach(Array(faces.enumerated()), id: \.offset) { i, face in
                    seat(face, noted: noted, flipped: i == 1).frame(minWidth: 0, maxWidth: .infinity)
                }
            }
        }
    }

    private func seat(_ face: QuotaFace, noted: Bool, flipped: Bool) -> some View {
        VStack(spacing: 0) {
            if noted { QuotaNameLine(name: face.name, look: look).padding(.bottom, 1) }
            QuotaTube(face: face, size: noted ? look.m.tubeNoted : look.m.tube, flipped: flipped, look: look)
                .padding(.bottom, noted ? 3 : 4)
            if face.frozen {
                note(QuotaWords.line(face, at: look.now), look.lineTone(face.line))
                note(QuotaWords.week(face), look.weekTone(face)).padding(.top, 2)
            } else if face.needsWeekWords {
                note(QuotaWords.week(face), look.weekTone(face)).frame(height: look.m.nameLine + 3)
                note(QuotaWords.line(face, at: look.now), look.lineTone(face.line))
            } else {
                QuotaNumber(face: face, size: look.m.tubeNumber, full: look.m.tubeNumberFull, tracking: -0.04,
                            color: look.tone(face, ok: look.p.claudeNumber), look: look)
                    .frame(height: noted ? look.m.nameLine + 3 : look.m.nameLine + 6)
                    .padding(.horizontal, -3)
                if noted {
                    note(QuotaWords.line(face, at: look.now), look.lineTone(face.line))
                } else {
                    QuotaNameLine(name: face.name, look: look)
                }
            }
        }
    }

    /// Words, like the number, may use most of the gap between the tubes.
    private func note(_ text: String, _ color: Color) -> some View {
        QuotaNoteLine(text: text, color: color, look: look).padding(.horizontal, -3)
    }
}

private struct QuotaTube: View {
    var face: QuotaFace
    var size: CGSize
    /// The second tube's ice is cut the other way round.
    var flipped: Bool
    var look: QuotaLook

    var body: some View {
        let glass = QuotaBoardMetrics.tubeGlass
        let room = CGSize(width: size.width - glass.leading - glass.trailing, height: size.height - glass.top - glass.bottom)
        ZStack {
            QuotaGlass(shape: Capsule(style: .circular), face: face, stops: look.p.tubeGlass, look: look)
            QuotaLiquid(face: face, size: room, stops: look.p.claudeLiquid, sides: look.p.claudeSides, wave: 37, crest: 1.1,
                        back: look.p.claudeLiquid[0].color.opacity(0.36), front: look.p.claudeCrest.opacity(0.62), look: look,
                        warmth: look.p.claudeWarmth, flipped: flipped)
                .clipShape(Capsule(style: .circular))
                .padding(glass)
            QuotaShine(look: look, near: size.width * 0.17, width: 2)
        }
        .frame(width: size.width, height: size.height)
        .overlay {
            if face.frozen {
                VStack(spacing: 0) {
                    Text(verbatim: QuotaWords.tag(face)).foregroundStyle(look.ink(look.p.iceTag))
                    if face.isLineOld { Text(verbatim: QuotaWords.old).foregroundStyle(look.ink(look.p.old)) }
                }
                .font(.system(size: 8.5, weight: .heavy))
                .lineLimit(1).minimumScaleFactor(0.7)
                .padding(.horizontal, 2).padding(.vertical, 1.5)
                .background {
                    if !look.mono {
                        RoundedRectangle(cornerRadius: 3.5, style: .continuous).fill(look.p.iceTagFill)
                            .strokeBorder(look.p.iceTagEdge, lineWidth: 0.5)
                    }
                }
                .frame(maxWidth: size.width - 1)
                .offset(y: look.mono ? clearOfSurface(room.height) : 0)
            }
        }
    }

    /// In one color the label has no plate to stand on, so it moves off the surface: under it in a tube that is at least half
    /// full, over it in a lower one.
    private func clearOfSurface(_ height: CGFloat) -> CGFloat {
        guard let percent = face.percent, percent > 0 else { return 0 }
        let surface = (0.5 - CGFloat(percent) / 100) * height
        let half: CGFloat = face.isLineOld ? 12 : 7
        guard abs(surface) < half else { return 0 }
        return percent >= 50 ? surface + half : surface - half
    }
}

// MARK: - Google: a ring of three arcs

private struct QuotaGoogleZone: View {
    var faces: [QuotaFace]
    var look: QuotaLook

    var body: some View {
        let noted = faces.contains { !$0.calm }
        let frozen = faces.contains(where: \.frozen)
        VStack(spacing: 0) {
            QuotaBrand(maker: .google, look: look)
            Spacer(minLength: 0)
            QuotaRing(faces: faces, look: look)
                .frame(width: side(noted, frozen), height: side(noted, frozen))
            Spacer(minLength: 0)
            HStack(alignment: .top, spacing: 3) {
                ForEach(Array(faces.enumerated()), id: \.offset) { i, face in
                    account(face, dot: look.p.ringDots[i], noted: noted).frame(minWidth: 0, maxWidth: .infinity)
                }
            }
        }
    }

    private func side(_ noted: Bool, _ frozen: Bool) -> CGFloat {
        frozen ? look.m.ringBlocked : noted ? look.m.ringNoted : look.m.ring
    }

    @ViewBuilder private func account(_ face: QuotaFace, dot: Color, noted: Bool) -> some View {
        VStack(spacing: 0) {
            if noted {
                QuotaNameLine(name: face.name, look: look, dot: dot)
                if face.frozen {
                    // What stops the account, when it is back, and what is left of the week: three lines, so none reads as another.
                    QuotaNoteLine(text: QuotaWords.stopped(face), color: look.lineTone(face.line), look: look)
                    if let back = QuotaWords.back(face, at: look.now) {
                        QuotaNoteLine(text: back, color: look.lineTone(face.line), look: look)
                    }
                    QuotaNoteLine(text: QuotaWords.week(face), color: look.weekTone(face), look: look)
                } else {
                    Group {
                        if face.needsWeekWords {
                            QuotaNoteLine(text: QuotaWords.week(face), color: look.weekTone(face), look: look)
                        } else {
                            number(face)
                        }
                    }
                    .frame(height: look.m.nameLine + 3)
                    QuotaNoteLine(text: QuotaWords.line(face, at: look.now), color: look.lineTone(face.line), look: look)
                }
            } else {
                HStack(spacing: 2) {
                    QuotaDot(color: dot, look: look)
                    number(face)
                }
                .frame(height: look.m.nameLine + 3.5)
                QuotaNameLine(name: face.name, look: look)
            }
        }
    }

    private func number(_ face: QuotaFace) -> some View {
        QuotaNumber(face: face, size: look.m.ringNumber, full: look.m.ringNumberFull, tracking: -0.03, color: look.tone(face, ok: look.p.number), look: look)
    }
}

private struct QuotaRing: View {
    var faces: [QuotaFace]
    var look: QuotaLook

    var body: some View {
        ZStack {
            ForEach(Array(faces.enumerated()), id: \.offset) { i, face in
                QuotaArcView(face: face, index: i, look: look)
            }
            QuotaG()
                .fill(look.stops(look.p.gBody, mono: 0.3))
                .overlay(QuotaG().stroke(look.stops(look.p.gRim, mono: 0.2), lineWidth: 0.45))
                .overlay {
                    if !look.mono {
                        // A small light on the upper left of the letter, cut to its shape.
                        RadialGradient(colors: [look.p.gShine, .clear], center: UnitPoint(x: 0.4, y: 0.37), startRadius: 0, endRadius: 11).clipShape(QuotaG())
                    }
                }
        }
        .aspectRatio(1, contentMode: .fit)
    }
}

private struct QuotaArcView: View {
    var face: QuotaFace
    var index: Int
    var look: QuotaLook

    var body: some View {
        GeometryReader { proxy in
            // The design's own units: the ring is drawn in a 220-point square.
            let unit = proxy.size.width / 220
            let track = QuotaArc(index: index)
            ZStack {
                switch face.level {
                case .unknown:
                    track.stroke(look.fill(face.frozen ? look.p.ringIce : look.p.ringOld, mono: 0.5), style: StrokeStyle(lineWidth: 11 * unit, lineCap: .round, dash: [10 * unit, 13 * unit]))
                case .out:
                    // Hollow, not dashed: used up is an answer, no data is not.
                    if look.mono {
                        track.stroke(Color.white.opacity(0.7), style: StrokeStyle(lineWidth: 15 * unit, lineCap: .round))
                        track.stroke(Color.black, style: StrokeStyle(lineWidth: 10.5 * unit, lineCap: .round)).blendMode(.destinationOut)
                    } else {
                        track.stroke(look.p.ringOutWall, style: StrokeStyle(lineWidth: 15 * unit, lineCap: .round))
                        track.stroke(look.p.ringOutBore, style: StrokeStyle(lineWidth: 10.5 * unit, lineCap: .round))
                    }
                case .ok, .low:
                    track.stroke(look.fill(look.p.ringWall, mono: 0.18), style: StrokeStyle(lineWidth: 15 * unit, lineCap: .round))
                    if !look.mono, let bore = look.p.ringBore {
                        track.stroke(bore, style: StrokeStyle(lineWidth: 11.5 * unit, lineCap: .round))
                    }
                    filled(unit).opacity(face.dimmed ? 0.55 : 1)
                }
            }
            .compositingGroup()
        }
    }

    @ViewBuilder private func filled(_ unit: CGFloat) -> some View {
        let arc = QuotaArc(index: index, fraction: Double(face.percent ?? 0) / 100)
        let body = StrokeStyle(lineWidth: 14 * unit, lineCap: .round)
        if look.mono {
            arc.stroke(Color.white.opacity(face.frozen ? 0.45 : 1), style: body).widgetAccentable()
        } else if face.frozen {
            arc.stroke(look.p.ringIce, style: body)
            arc.stroke(look.p.ringFrost, style: StrokeStyle(lineWidth: 4.5 * unit, lineCap: .round, dash: [2.5 * unit, 8 * unit]))
        } else {
            let color = LinearGradient(stops: face.level == .low ? look.p.lowLiquid : look.p.ringColors[index], startPoint: Self.from[index], endPoint: Self.to[index])
            arc.stroke(color, style: StrokeStyle(lineWidth: 15.5 * unit, lineCap: .round)).blur(radius: 2.2 * unit).opacity(look.p.ringGlow[index])
            arc.stroke(color, style: body)
            arc.stroke(look.p.ringCore[index], style: StrokeStyle(lineWidth: 5 * unit, lineCap: .round))
            QuotaArc(index: index, fraction: Double(face.percent ?? 0) / 100, radius: 93.4, inset: 3.5)
                .stroke(look.p.ringGlint[index], style: StrokeStyle(lineWidth: 1.8 * unit, lineCap: .round))
        }
    }

    private static let from = [UnitPoint(x: 0.25, y: 0.136), UnitPoint(x: 0.882, y: 0.355), UnitPoint(x: 0.436, y: 0.905)]
    private static let to = [UnitPoint(x: 0.795, y: 0.364), UnitPoint(x: 0.564, y: 0.905), UnitPoint(x: 0.118, y: 0.355)]
}

// MARK: - Glass and liquid

/// The vessel itself. Its outline says the state on its own: red and empty is used up, broken is no data, icy is stopped for now.
private struct QuotaGlass<S: InsettableShape>: View {
    var shape: S
    var face: QuotaFace
    var stops: [Gradient.Stop]
    var look: QuotaLook

    var body: some View {
        let glass = look.stops(face.frozen ? look.p.iceGlass : face.level == .unknown ? look.p.glassOld : stops, mono: 0.08)
        ZStack {
            if look.mono {
                shape.fill(glass)
            } else {
                shape.fill(look.p.glassShade).blur(radius: 4).padding(.horizontal, 3).offset(y: 3).mask(alignment: .bottom) {
                    // Only the shadow that falls below the glass; behind it, it would gray the glass.
                    Rectangle().padding(-12).overlay(shape.blendMode(.destinationOut)).compositingGroup()
                }
                shape.fill(glass.shadow(.inner(color: look.p.glassInnerDark, radius: 2.6, y: -2.6)).shadow(.inner(color: look.p.glassInnerLight, radius: 0.9, y: 1)))
            }
            if face.frozen, !look.mono { shape.stroke(look.p.iceGlow, lineWidth: 1.6).blur(radius: 1.8) }
            shape.strokeBorder(edge, style: StrokeStyle(lineWidth: width, dash: face.level == .unknown ? [3, 2.6] : []))
        }
    }

    private var width: CGFloat { face.level == .out ? 1.4 : look.mono ? 1.1 : QuotaBoardMetrics.glassEdge }

    private var edge: Color {
        if look.mono { return .white.opacity(face.level == .out ? 0.95 : 0.5) }
        if face.frozen { return look.p.iceEdge }
        return switch face.level {
        case .ok: look.p.glassEdge
        case .low: look.p.alarmEdge
        case .out: look.p.outEdge
        case .unknown: look.p.glassOldEdge
        }
    }
}

/// What is left, as a liquid with a still wave on top; frozen while the account is stopped for now. Nothing at all is drawn for 0 % or no data: no glow, no last drop.
private struct QuotaLiquid: View {
    var face: QuotaFace
    var size: CGSize
    var stops: [Gradient.Stop]
    var sides: [Gradient.Stop]
    /// The wave's length and how high its crest stands over the surface.
    var wave: CGFloat
    var crest: CGFloat
    var back: Color
    var front: Color
    var look: QuotaLook
    var warmth: Color = .clear
    var flipped = false

    var body: some View {
        ZStack(alignment: .bottom) {
            Color.clear
            if let percent = face.percent, percent > 0 {
                let height = max(7, size.height * CGFloat(percent) / 100)
                Group {
                    if look.mono {
                        // Faint enough for the jar's digits to stand on it in the same tint; the line on top marks the level.
                        Rectangle().fill(.white.opacity(face.frozen ? 0.13 : 0.24)).widgetAccentable()
                    } else if face.frozen {
                        Rectangle().fill(LinearGradient(stops: look.p.iceLiquid, startPoint: .top, endPoint: .bottom))
                            .overlay { RadialGradient(colors: [look.p.iceFoot, look.p.iceFoot.opacity(0)], center: .bottom, startRadius: 0, endRadius: size.width * 0.5) }
                            .overlay { LinearGradient(stops: look.p.iceSides, startPoint: .leading, endPoint: .trailing) }
                            .overlay { QuotaIce(flipped: flipped).clipped() }
                    } else {
                        Rectangle().fill(LinearGradient(stops: face.level == .low ? look.p.lowLiquid : stops, startPoint: .top, endPoint: .bottom))
                            .overlay { LinearGradient(stops: sides, startPoint: .leading, endPoint: .trailing) }
                            .overlay {
                                if face.level == .ok {
                                    RadialGradient(colors: [warmth, warmth.opacity(0)], center: UnitPoint(x: 0.36, y: 0.92), startRadius: 0, endRadius: size.width * 0.62)
                                }
                            }
                    }
                }
                .frame(height: height)
                .overlay(alignment: .top) {
                    if look.mono {
                        Rectangle().fill(.white).frame(height: 1).widgetAccentable()
                    } else if face.frozen {
                        QuotaSnow(flipped: flipped, thin: height < 16)
                    } else {
                        ZStack {
                            QuotaWave(length: wave, phase: 0.96).fill(face.level == .low ? look.p.lowWaveBack : back)
                            QuotaWave(length: wave, phase: 0.24, up: false).fill(face.level == .low ? look.p.lowWaveFront : front)
                        }
                        .frame(height: crest * 2).offset(y: -crest)
                    }
                }
                .opacity(face.dimmed ? 0.55 : 1)
            }
        }
        .frame(width: size.width, height: size.height)
    }
}

/// The facets the ice is cut into: a sheet 46 wide and 150 high, standing on the vessel's foot.
private struct QuotaIce: View {
    var flipped: Bool

    var body: some View {
        Canvas { context, size in
            if flipped {
                context.translateBy(x: size.width, y: 0)
                context.scaleBy(x: -1, y: 1)
            }
            context.translateBy(x: 0, y: size.height - 150 + (flipped ? 26 : 0))
            context.scaleBy(x: size.width / 46, y: 1)
            for (points, light, opacity) in Self.facets {
                context.fill(Path { $0.addLines(points); $0.closeSubpath() }, with: .color((light ? QuotaBoardPalette.facetLight : QuotaBoardPalette.facetDark).opacity(opacity)))
            }
            for (points, opacity) in Self.edges {
                context.stroke(Path { $0.addLines(points) }, with: .color(.white.opacity(opacity)), lineWidth: 0.7)
            }
        }
    }

    private static func p(_ x: CGFloat, _ y: CGFloat) -> CGPoint { CGPoint(x: x, y: y) }
    private static let facets: [(points: [CGPoint], light: Bool, opacity: Double)] = [
        ([p(0, 0), p(46, 0), p(0, 30)], false, 0.22), ([p(0, 30), p(46, 0), p(46, 13), p(0, 68)], true, 0.4),
        ([p(0, 68), p(16, 72), p(14, 94), p(0, 102)], false, 0.16), ([p(46, 13), p(46, 66), p(14, 94), p(16, 72), p(0, 68)], false, 0.5),
        ([p(0, 102), p(14, 94), p(22, 116), p(0, 128)], true, 0.58), ([p(14, 94), p(46, 66), p(46, 92), p(22, 116)], true, 0.4),
        ([p(0, 128), p(22, 116), p(8, 150), p(0, 150)], false, 0.1), ([p(22, 116), p(46, 92), p(46, 124), p(8, 150)], false, 0.38),
        ([p(8, 150), p(46, 124), p(46, 150)], true, 0.5)]
    private static let edges: [(points: [CGPoint], opacity: Double)] = [
        ([p(0, 102), p(14, 94), p(46, 66)], 0.8), ([p(0, 128), p(22, 116), p(46, 92)], 0.5), ([p(0, 68), p(46, 13)], 0.5),
        ([p(16, 72), p(14, 94), p(22, 116), p(8, 150)], 0.3)]
}

/// The rim of snow on the ice, with three small peaks: 46 wide and 24 high, its line 6 below the top.
private struct QuotaSnow: View {
    var flipped: Bool
    /// Over the last few percent there is only room for a thin one.
    var thin: Bool

    var body: some View {
        Canvas { context, size in
            if flipped {
                context.translateBy(x: size.width, y: 0)
                context.scaleBy(x: -1, y: 1)
            }
            context.scaleBy(x: size.width / 46, y: size.height / 24)
            for (points, color) in Self.parts { context.fill(Path { $0.addLines(points); $0.closeSubpath() }, with: .color(color)) }
        }
        .frame(height: thin ? 7 : 24)
        .offset(y: thin ? -2 : -6)
        .opacity(thin ? 0.62 : 1)
    }

    private static func p(_ x: CGFloat, _ y: CGFloat) -> CGPoint { CGPoint(x: x, y: y) }
    private static let parts: [(points: [CGPoint], color: Color)] = [
        ([p(0, 7.4), p(19, 7.4), p(0, 23)], QuotaBoardPalette.facetLight.opacity(0.4)), ([p(46, 7.4), p(34.5, 7.4), p(46, 15.5)], QuotaBoardPalette.facetLight.opacity(0.28)),
        ([p(0, 5.2), p(46, 5.2), p(46, 7.4), p(0, 7.4)], .white),
        ([p(30.5, 5.4), p(34.1, 0.4), p(38, 5.4)], .white), ([p(34.1, 0.4), p(38, 5.4), p(35.1, 5.4)], QuotaBoardPalette.snowShade),
        ([p(25.2, 5.4), p(27.5, 2.5), p(30.4, 5.4)], .white), ([p(27.5, 2.5), p(30.4, 5.4), p(28.3, 5.4)], QuotaBoardPalette.snowShade),
        ([p(7, 5.4), p(8.6, 3.7), p(10.6, 5.4)], .white)]
}

/// A thin light down the glass, and a thinner one across from it.
private struct QuotaShine: View {
    var look: QuotaLook
    var near: CGFloat
    var width: CGFloat

    var body: some View {
        if !look.mono {
            HStack(spacing: 0) {
                LinearGradient(colors: [look.p.shine, look.p.shine.opacity(0)], startPoint: .leading, endPoint: .trailing).frame(width: width)
                Spacer(minLength: 0)
                look.p.shineFar.frame(width: 1)
            }
            .padding(.horizontal, near)
            .mask(LinearGradient(stops: [.init(color: .clear, location: 0.1), .init(color: .black, location: 0.21),
                                         .init(color: .black, location: 0.76), .init(color: .clear, location: 0.88)], startPoint: .top, endPoint: .bottom))
        }
    }
}

// MARK: - Shapes

/// The liquid's surface: a wave along the top, filled to the bottom of its frame.
nonisolated struct QuotaWave: Shape {
    var length: CGFloat
    /// Where along one wave the left edge falls, 0..<1.
    var phase: CGFloat
    var up = true

    func path(in rect: CGRect) -> Path {
        Path { path in
            let half = length / 2
            var x = rect.minX - phase * length
            var rises = up
            path.move(to: CGPoint(x: x, y: rect.midY))
            while x < rect.maxX {
                path.addQuadCurve(to: CGPoint(x: x + half, y: rect.midY), control: CGPoint(x: x + half / 2, y: rises ? rect.minY : rect.maxY))
                rises.toggle()
                x += half
            }
            path.addLine(to: CGPoint(x: x, y: rect.maxY))
            path.addLine(to: CGPoint(x: rect.minX - phase * length, y: rect.maxY))
            path.closeSubpath()
        }
    }
}

/// One of the ring's three arcs, clockwise from the first at the top, filled to `fraction`.
nonisolated struct QuotaArc: Shape {
    static let gap = 26.0

    var index: Int
    var fraction: Double = 1
    var radius: CGFloat = 90
    /// Degrees left free at both ends.
    var inset: Double = 0

    func path(in rect: CGRect) -> Path {
        let start = 270 + Double(index) * 120 - 60 + Self.gap / 2
        let end = start + (120 - Self.gap) * min(1, max(0, fraction))
        guard end - start > inset * 2 else { return Path() }
        return Path { path in
            path.addArc(center: CGPoint(x: rect.midX, y: rect.midY), radius: rect.width * radius / 220,
                        startAngle: .degrees(start + inset), endAngle: .degrees(end - inset), clockwise: false)
        }
    }
}

/// The letter in the ring's middle.
nonisolated struct QuotaG: Shape {
    func path(in rect: CGRect) -> Path {
        let unit = rect.width / 220 * 0.86
        let center = CGPoint(x: rect.midX, y: rect.midY)
        func at(_ x: CGFloat, _ y: CGFloat) -> CGPoint { CGPoint(x: center.x + (x - 110) * unit, y: center.y + (y - 110) * unit) }
        return Path { path in
            path.move(to: at(139.726, 83.235))
            path.addArc(center: center, radius: 40 * unit, startAngle: .degrees(-42), endAngle: .degrees(-9.352), clockwise: true)
            path.addLine(to: at(111.5, 103.5))
            path.addLine(to: at(111.5, 117.5))
            path.addLine(to: at(133.848, 117.5))
            path.addArc(center: center, radius: 25 * unit, startAngle: .degrees(17.458), endAngle: .degrees(-42), clockwise: false)
            path.closeSubpath()
        }
    }
}

/// The makers' marks, drawn as the web quota board draws them: a flower, a star and a G in a 24-point square.
nonisolated struct QuotaMark: Shape {
    var maker: QuotaMaker

    func path(in rect: CGRect) -> Path {
        let unit = rect.width / 24
        func at(_ x: CGFloat, _ y: CGFloat) -> CGPoint { CGPoint(x: rect.minX + x * unit, y: rect.minY + y * unit) }
        return Path { path in
            func line(_ a: CGPoint, _ b: CGPoint) { path.move(to: a); path.addLine(to: b) }
            switch maker {
            case .gpt:
                path.addEllipse(in: CGRect(origin: at(9, 9), size: CGSize(width: 6 * unit, height: 6 * unit)))
                line(at(12, 2), at(12, 7)); line(at(12, 17), at(12, 22))
                line(at(3.34, 7), at(7.67, 9.5)); line(at(16.33, 14.5), at(20.66, 17))
                line(at(20.66, 7), at(16.33, 9.5)); line(at(7.67, 14.5), at(3.34, 17))
            case .claude:
                line(at(12, 3), at(12, 21)); line(at(3, 12), at(21, 12))
                line(at(5.6, 5.6), at(18.4, 18.4)); line(at(18.4, 5.6), at(5.6, 18.4))
            case .google:
                path.addArc(center: at(12, 12.2), radius: 8 * unit, startAngle: .degrees(-46), endAngle: .degrees(0), clockwise: true)
                line(at(13, 12.2), at(20, 12.2))
            }
        }
    }
}
#endif
