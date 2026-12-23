#if DEBUG && os(iOS)
import SwiftUI
import WidgetKit

/// `-showHomeWidgets quota:<page>`: the Quota Board widget in one state, light and dark, at the two sizes it is designed
/// for (docs/apple/home-widgets.md「Screenshots」). `sizes` has the other phones' sizes, `mono` the tinted and clear looks.
/// One column, so a large iPhone's screen holds a page. The simulator's own text size setting applies.
struct QuotaBoardGallery: View {
    var page: String
    private let now = Date.now

    private struct Cell: Identifiable {
        var id: String
        var board: QuotaBoard?
        var size = CGSize(width: 364, height: 170)
        var look = HomeGallery.Look.dark
    }

    private static let small = CGSize(width: 338, height: 158)

    private var cells: [Cell] {
        switch page {
        case "sizes":
            [(364, 170), (348, 159), (329, 155), (321, 148), (305, 141)].map { (w, h) in
                Cell(id: "\(w) × \(h)", board: samples.low, size: CGSize(width: w, height: h))
            }
        case "mono":
            [("week", samples.week), ("low", samples.low), ("apart", samples.apart)].flatMap { (name, board) in
                [HomeGallery.Look.tinted, .clear].map { Cell(id: "\(name) · \($0.title)", board: board, size: Self.small, look: $0) }
            }
        default:
            [HomeGallery.Look.dark, .light].flatMap { look in
                [Cell(id: "\(look.title) · 364 × 170", board: board, look: look), Cell(id: "\(look.title) · 338 × 158", board: board, size: Self.small, look: look)]
            }
        }
    }

    private var board: QuotaBoard? {
        switch page {
        case "low": samples.low
        case "paused": samples.paused
        case "old": samples.old
        case "missing": samples.missing
        case "apart": samples.apart
        case "partial": samples.partial
        case "kept": samples.kept
        case "stopped": samples.stopped
        case "full": samples.full
        case "widest": samples.widest
        case "none": nil
        default: samples.week
        }
    }

    var body: some View {
        ForEach(cells) { cell in
            VStack(alignment: .leading, spacing: 2) {
                Text(verbatim: "quota · \(page) · \(cell.id)").font(.system(size: 9)).foregroundStyle(.black.opacity(0.6))
                QuotaBoardView(board: cell.board, date: now)
                    .frame(width: cell.size.width, height: cell.size.height)
                    .background {
                        if cell.look.mode == .fullColor { QuotaBoardBackground() } else {
                            HomeGalleryWallpaper(look: cell.look).overlay(cell.look == .tinted ? HomeWidgetTokens.Gallery.tintedSurface : Color.white.opacity(0.12))
                        }
                    }
                    .containerShape(RoundedRectangle(cornerRadius: HomeGallery.corner, style: .continuous))
                    .clipShape(RoundedRectangle(cornerRadius: HomeGallery.corner, style: .continuous))
                    .environment(\.colorScheme, cell.look.scheme)
                    .environment(\.widgetRenderingMode, cell.look.mode)
            }
        }
    }

    // MARK: - Made-up accounts

    private struct Samples {
        var week, low, paused, old, missing, apart, partial, kept, stopped, full, widest: QuotaBoard
    }

    private var samples: Samples {
        let now = now.timeIntervalSince1970
        func week(_ left: Int, days: Double = 4) -> QuotaWindow { QuotaWindow(left: left, readAt: now - 300, resetsAt: now + days * 86_400, endsAt: now + days * 86_400) }
        func five(_ left: Int, hours: Double = 2.5) -> QuotaFiveHour { .metered(QuotaWindow(left: left, readAt: now - 300, resetsAt: now + hours * 3600, endsAt: now + hours * 3600)) }
        func seat(_ maker: QuotaMaker, _ name: String, _ week: QuotaWindow?, _ five: QuotaFiveHour, old: Bool = false) -> QuotaSeat {
            var week = week
            if old { week?.readAt = now - 9 * 86_400 }
            return QuotaSeat(maker: maker, name: name, week: week, fiveHour: five, old: old)
        }
        // The longest names the board can meet: three on one plan, all of them wide.
        let long = QuotaNames.short([.init(plan: "Pro", account: "mwmwmwmwmwmw"), .init(plan: "Pro", account: "HOUSEHOLDADMIN"), .init(plan: "Pro", account: "illustrious")])
        let names = QuotaNames.short([.init(plan: "Ultra", account: "first"), .init(plan: "Pro", account: "second"), .init(plan: "Pro", account: "third")])
        let full = QuotaBoard(readAt: now, seats: [
            seat(.gpt, "Pro", week(100), .unlimited), seat(.claude, "Ultra", week(100), .unlimited), seat(.claude, "Pro", week(100), five(100)),
            seat(.google, long[0], week(100), five(100)), seat(.google, long[1], week(100), five(100)), seat(.google, long[2], week(100), five(100))])
        // Everything that takes room at once: 100 %, old, the longest names.
        var widest = full
        widest.seats = full.seats.map { var seat = $0; seat.old = true; return seat }
        widest.triedAt = now
        let usual = QuotaBoard(readAt: now, seats: [
            seat(.gpt, "Pro", week(55), .unlimited), seat(.claude, "Ultra", week(60), .unlimited), seat(.claude, "Pro", week(40), five(86)),
            seat(.google, names[0], week(80), five(100)), seat(.google, names[1], week(65), five(94)), seat(.google, names[2], week(45), five(76))])
        // The answer lacked all but the first Claude and the first Google account.
        var partial = usual
        for i in [0, 2, 4, 5] {
            partial.seats[i].missing = 600
            partial.seats[i].week?.missing = 600
            partial.seats[i].week?.readAt = now - (i == 5 ? 86_400 : 2_400)
        }
        partial.seats[2].fiveHour = five(0)
        // The answer lacked every 5-hour reading, and two accounts altogether, while the 5 hours were used up.
        var kept = usual
        for i in kept.seats.indices {
            guard case .metered(var window) = five(0) else { continue }
            window.missing = 600
            kept.seats[i].fiveHour = .metered(window)
            guard [2, 5].contains(i) else { continue }
            kept.seats[i].missing = 600
            kept.seats[i].week?.missing = 600
        }
        // Stopped by the gateway, with nothing used up.
        var stopped = usual
        stopped.seats[0].stop = .paused(until: now + 5_400)
        stopped.seats[1].stop = .paused(until: nil)
        stopped.seats[2].stop = .off
        stopped.seats[2].old = true
        stopped.seats[3].stop = .paused(until: now + 2 * 86_400)
        stopped.seats[4].stop = .off
        stopped.seats[4].old = true
        return Samples(
            week: usual,
            low: QuotaBoard(readAt: now, seats: [
                seat(.gpt, "Pro", week(3), .unlimited), seat(.claude, "Ultra", week(8), five(6)), seat(.claude, "Pro", week(0), five(100)),
                seat(.google, names[0], week(80), five(100)), seat(.google, names[1], week(12), five(94)), seat(.google, names[2], week(0, days: 3), five(100))]),
            paused: QuotaBoard(readAt: now, seats: [
                seat(.gpt, "Pro", week(55), five(0)), seat(.claude, "Ultra", week(80), five(0)), seat(.claude, "Pro", week(8), five(0)),
                seat(.google, names[0], week(80), five(100)), seat(.google, names[1], week(70), five(0)), seat(.google, names[2], week(45), five(76))]),
            old: QuotaBoard(readAt: now - 6_000, triedAt: now, seats: [
                seat(.gpt, "Pro", week(55, days: -2), .unlimited, old: true), seat(.claude, "Ultra", week(60), .unlimited), seat(.claude, "Pro", week(40), five(86), old: true),
                seat(.google, names[0], week(80), five(100)), seat(.google, names[1], week(65, days: -2), five(94), old: true), seat(.google, names[2], week(45), five(76), old: true)]),
            missing: QuotaBoard(readAt: now, seats: [
                seat(.gpt, "Pro", nil, .unknown), seat(.claude, "Ultra", week(60), .unlimited), seat(.claude, "Pro", week(40), .unknown),
                seat(.google, names[0], week(80), .unlimited), seat(.google, names[1], week(65), .unknown)]),
            // The week unknown or just over beside a 5-hour window that is used up, low or fine; last, a 5-hour window just over.
            apart: QuotaBoard(readAt: now, seats: [
                seat(.gpt, "Pro", nil, five(0)), seat(.claude, "Ultra", week(73, days: 0), five(0)), seat(.claude, "Pro", nil, five(80)),
                seat(.google, names[0], nil, five(0)), seat(.google, names[1], week(73, days: 0), five(6)),
                seat(.google, names[2], week(65), five(0, hours: 0))]),
            partial: partial, kept: kept, stopped: stopped, full: full, widest: widest)
    }
}
#endif
