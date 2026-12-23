import Foundation

/// The Quota Board widget (docs/apple/home-widgets.md「Quota Board」): six subscription accounts on one medium widget, each
/// with what is left of its week. This file is the pure part: what the widget keeps between refreshes (`QuotaBoard`) and
/// what one account shows at one moment (`QuotaFace`). The week and the 5-hour window are judged separately.
nonisolated enum QuotaMaker: String, Codable, CaseIterable, Sendable {
    case gpt, claude, google

    /// How many accounts of this maker the widget has room for.
    var places: Int {
        switch self {
        case .gpt: 1
        case .claude: 2
        case .google: 3
        }
    }
}

/// One rate-limit window as last read. It carries all there is to know of the reading, so one that later answers come
/// without can stay just as it is.
nonisolated struct QuotaWindow: Codable, Hashable, Sendable {
    /// Percent left, 0...100. 0 only when it is used up: a rounded-down remainder is kept at 1 (`QuotaFeed.reading`).
    var left: Int
    /// When the source read it, and when it says the window starts over.
    var readAt: Double?
    var resetsAt: Double?
    /// When the window is over at the latest, also where the source did not say.
    var endsAt: Double
    /// The gateway sends the account nothing more in this window although some of it is left: the owner's own line.
    var stopped = false
    /// How long the hub's answers have come without it (`QuotaFeed.board`); nil: the latest one has it.
    var missing: TimeInterval?

    var usedUp: Bool { left <= 0 || stopped }

    /// The window, unless it has started over since: then its number says nothing about the new one.
    func running(at now: Date) -> QuotaWindow? { endsAt > now.timeIntervalSince1970 ? self : nil }
}

/// The 5-hour window. "No limit" and "no number" are two answers and never drawn alike.
nonisolated enum QuotaFiveHour: Codable, Hashable, Sendable {
    case metered(QuotaWindow)
    case unlimited
    case unknown
}

/// Why an account takes no work, when no window's number says so.
nonisolated enum QuotaStop: Codable, Hashable, Sendable {
    /// The gateway lets it rest; until when, if it said.
    case paused(until: Double?)
    /// Not in use at the gateway: switched off, or turned away.
    case off
}

nonisolated struct QuotaSeat: Codable, Hashable, Sendable {
    /// The hub's own key for the account, a digest: the same account in the next answer. Empty: it cannot be followed.
    var id = ""
    var maker: QuotaMaker
    /// A short label, unique within its maker (`QuotaNames`); never an email address.
    var name: String
    /// nil: the hub has no number for the week.
    var week: QuotaWindow?
    var fiveHour: QuotaFiveHour
    /// The source says its readings are old, or when they turn old if nothing newer comes.
    var old = false
    var oldAt: Double?
    var stop: QuotaStop?
    /// How much its source knows of the account (`QuotaFeed.rank`).
    var rank = 0
    /// How long the hub's answers have left this account out: everything here is from before.
    var missing: TimeInterval?

    /// The last reading of the 5-hour window.
    var five: QuotaWindow? { if case .metered(let window) = fiveHour { window } else { nil } }

    func isOld(at now: Date) -> Bool {
        old || missing != nil || oldAt.map { $0 <= now.timeIntervalSince1970 } == true
    }
}

/// What the widget keeps in the App Group between refreshes: the last answer it understood, and what that one lacked from
/// the ones before (`QuotaFeed.seats`). No email, token or address.
nonisolated struct QuotaBoard: Codable, Hashable, Sendable {
    static let currentVersion = 1
    static let widgetKind = "persona.home.quota"
    /// Below this much left, a window is low.
    static let lowBelow = 20
    /// An answer older than this is marked as old even when no refresh failed.
    static let oldAfter: TimeInterval = 60 * 60

    var version = QuotaBoard.currentVersion
    /// When the hub gave these numbers.
    var readAt: Double
    /// When the widget last asked, if that was later and brought no number: the hub named no account then, or
    /// (`refreshFailed`) did not answer.
    var triedAt: Double?
    var refreshFailed = false
    var seats: [QuotaSeat]
    /// The pairing it came from (`ExtensionSurfaceGroup.generation`): another hub's numbers are never shown for this one's.
    var pairing = UUID()

    /// When the refresh began that left the board like this.
    var refreshedAt: Double { triedAt ?? readAt }

    func isOld(at now: Date) -> Bool {
        triedAt != nil || now.timeIntervalSince1970 - readAt >= Self.oldAfter
    }

    /// The answer this was made from named an account.
    var hasNews: Bool { seats.contains { $0.missing == nil } }

    /// The hub's latest answer came without some of this, and may still be about to have it.
    var isPartial: Bool {
        seats.flatMap { [$0.missing, $0.week?.missing, $0.five?.missing] }.compactMap(\.self).contains { $0 < QuotaFeed.holdsPlace }
    }

    /// The accounts of one maker, always as many as it has places: a missing one shows as "no data", not as a gap.
    func faces(_ maker: QuotaMaker, at now: Date) -> [QuotaFace] {
        let known = seats.filter { $0.maker == maker }.prefix(maker.places).map { QuotaFace.of($0, at: now) }
        return known + Array(repeating: QuotaFace.missing, count: maker.places - known.count)
    }

    /// The moments something on the widget changes by itself: a window starts over, a reading turns old.
    func changes(after now: Date, limit: Int = 8) -> [Date] {
        var times: Set<Double> = [readAt + Self.oldAfter]
        for seat in seats {
            for window in [seat.week, seat.five].compactMap(\.self) { times.insert(window.endsAt) }
            if case .paused(let at?) = seat.stop { times.insert(at) }
            if let at = seat.oldAt { times.insert(at) }
        }
        return times.filter { $0 > now.timeIntervalSince1970 }.sorted().prefix(limit).map(Date.init(timeIntervalSince1970:))
    }
}

/// What one account shows at one moment.
nonisolated struct QuotaFace: Hashable, Sendable {
    enum Level: Hashable, Sendable { case ok, low, out, unknown }

    /// The line under the number. Exactly one thing: the limit that stops the owner first.
    enum Line: Hashable, Sendable {
        /// The week is used up; when it starts over.
        case weekBack(Date?)
        /// The week is low; when it starts over.
        case weekResets(Date?)
        /// The 5-hour window is used up; when it starts over. What is known of the week is written beside it.
        case fiveHourBack(Date?)
        case fiveHourLow(Int)
        case fiveHourLeft(Int)
        case fiveHourUnlimited
        case fiveHourUnknown
        /// The gateway lets the account rest, and no window says why; until when, if it said.
        case paused(Date?)
        /// Not in use at the gateway.
        case off
        /// An old reading, and when it is from.
        case old(Date?)
        case noData
    }

    var name: String
    /// Percent of the week left; nil when nobody knows it: never 0.
    var percent: Int?
    var level: Level
    var line: Line
    /// What is said of the week is from an old reading.
    var isOld = false
    /// So is what the line says of the 5 hours, or of the gateway's rest; `lineReadAt`: when a frozen account's was read.
    var isLineOld = false
    var lineReadAt: Date?
    /// Nothing needs saying: the account's name under the number is enough.
    var calm = false

    /// The number of an old reading steps back.
    var dimmed: Bool { isOld && percent != nil }
    /// The 5-hour window is used up while the week, as far as anyone knows, is not.
    var blocked: Bool { if case .fiveHourBack = line { true } else { false } }
    var paused: Bool { if case .paused = line { true } else { false } }
    /// Stopped for now with the week's allowance untouched: drawn as ice.
    var frozen: Bool { blocked || paused }
    /// "Old" stands beside the number, except beside "100%", which leaves no room: the line under it says it then.
    var hasOldTag: Bool { isOld && percent != 100 }
    /// The line is about something else, so where the number would be, words say that the week has none.
    var needsWeekWords: Bool {
        switch line {
        case .old, .noData: false
        default: percent == nil
        }
    }

    static let missing = QuotaFace(name: "", percent: nil, level: .unknown, line: .noData)

    static func of(_ seat: QuotaSeat, at now: Date) -> QuotaFace {
        func date(_ at: Double?) -> Date? { at.map(Date.init(timeIntervalSince1970:)) }
        let old = seat.isOld(at: now)
        // A window that ended after its reading is over: whatever it said, drawing it would pass it off as current.
        let week = seat.week?.running(at: now)
        let five = seat.five?.running(at: now)
        let fiveOld = old || five?.missing != nil
        var face = QuotaFace(name: seat.name, percent: week?.left, level: .unknown, line: .noData)
        if let week { face.level = week.left <= 0 ? .out : week.usedUp || week.left < QuotaBoard.lowBelow ? .low : .ok }
        face.isOld = seat.week != nil && (old || week == nil || week?.missing != nil)

        // What stops the account comes first, each limit judged by its own window: not knowing one never hides the other. Used
        // up stays used up until its window starts over, so an old reading says that as well as a new one does.
        if seat.stop == .off, seat.missing == nil {
            face.line = .off
            return face
        }
        // With both used up, the week is the one that comes back later.
        if let week, week.usedUp {
            face.line = .weekBack(date(week.resetsAt))
            return face
        }
        if let five, five.usedUp {
            face.line = .fiveHourBack(date(five.resetsAt))
            face.isLineOld = fiveOld
            face.lineReadAt = date(five.readAt)
            return face
        }
        if case .paused(let until) = seat.stop, until.map({ $0 > now.timeIntervalSince1970 }) ?? !old {
            face.line = .paused(date(until))
            face.isLineOld = old
            face.lineReadAt = date(seat.week?.readAt)
            return face
        }

        // Then what is left. An old reading's 5 hours are worth saying only where there is no week to say it of.
        if let five, !old || week == nil, week == nil || five.left < QuotaBoard.lowBelow {
            face.line = five.left < QuotaBoard.lowBelow ? .fiveHourLow(five.left) : .fiveHourLeft(five.left)
            face.isLineOld = fiveOld
            return face
        }
        if face.isOld {
            face.line = .old(date(seat.week?.readAt))
            return face
        }
        guard let week else { return face }
        if face.level == .low {
            face.line = .weekResets(date(week.resetsAt))
            return face
        }
        if let five {
            face.line = .fiveHourLeft(five.left)
            face.isLineOld = fiveOld
            face.calm = !fiveOld
        } else if seat.fiveHour == .unlimited {
            face.line = .fiveHourUnlimited
            face.calm = true
        } else {
            // Also for a window that has started over: nobody has read the new one yet.
            face.line = .fiveHourUnknown
        }
        return face
    }
}

/// Short account names, never two alike within a maker. The plan says it best ("Ultra", "Pro"); accounts on the same
/// plan take the start of their own names instead, and a number when those starts are the same too.
nonisolated enum QuotaNames {
    /// The longest name a Google column holds at the smallest type the widget uses, in ordinary letters.
    static let longest = 8

    struct Source: Hashable, Sendable {
        var plan: String?
        /// The account's own name; anything after an "@" is dropped here, whatever the hub sent.
        var account: String
    }

    /// `others`: names already on the board, which these must not repeat.
    static func short(_ sources: [Source], besides others: [String] = []) -> [String] {
        let plans = sources.map { local($0.plan ?? "") }
        let stems = sources.indices.map { i in
            if !plans[i].isEmpty, plans.count(where: { same($0, plans[i]) }) == 1 { return plans[i] }
            let own = local(sources[i].account)
            return own.isEmpty ? plans[i] : own
        }
        let starts = stems.map { clip($0) }
        var taken = others
        for i in starts.indices {
            var name = starts[i]
            var n = 0
            while name.isEmpty || taken.contains(where: { same($0, name) }) || starts.indices.contains(where: { $0 != i && same(starts[$0], name) }) {
                n += 1
                name = (clip(stems[i], room: longest - 2) + " \(n)").trimmingCharacters(in: .whitespaces)
            }
            taken.append(name)
        }
        return Array(taken.dropFirst(others.count))
    }

    /// Names that differ only in case read as one at this size.
    private static func same(_ a: String, _ b: String) -> Bool { a.caseInsensitiveCompare(b) == .orderedSame }

    private static func local(_ name: String) -> String {
        String(name.prefix { $0 != "@" }).trimmingCharacters(in: .whitespacesAndNewlines)
    }

    /// The start of a name that fits `room` ordinary letters. Counted in tenths of a letter: a column is a width, and
    /// eight m's are half again as wide as eight e's.
    static func clip(_ name: String, room: Int = longest) -> String {
        var left = room * 10
        var out = ""
        for c in name {
            left -= width(c)
            guard left >= 0 else { break }
            out.append(c)
        }
        return out.trimmingCharacters(in: CharacterSet(charactersIn: " ._-"))
    }

    private static func width(_ c: Character) -> Int {
        if c.unicodeScalars.contains(where: { $0.value >= 0x2E80 }) { return 19 }
        if "mwMW".contains(c) { return 17 }
        if c.isUppercase { return 13 }
        return 10
    }
}

nonisolated extension QuotaBoard {
    /// Made-up numbers for the widget gallery.
    static func sample(at now: Date) -> QuotaBoard {
        let week = now.timeIntervalSince1970 + 4 * 86_400
        func seat(_ maker: QuotaMaker, _ name: String, _ left: Int) -> QuotaSeat {
            QuotaSeat(maker: maker, name: name, week: QuotaWindow(left: left, readAt: now.timeIntervalSince1970, resetsAt: week, endsAt: week), fiveHour: .unlimited)
        }
        return QuotaBoard(readAt: now.timeIntervalSince1970, seats: [
            seat(.gpt, "Pro", 55), seat(.claude, "Ultra", 60), seat(.claude, "Pro", 40),
            seat(.google, "Ultra", 80), seat(.google, "Pro", 65), seat(.google, "Plus", 45)])
    }
}
