import Foundation
import PersonaWire

/// Reads the Quota Board from the hub's `GET /api/v1/usage/windows` (docs/server/usage-windows.md), by the rules of the web
/// quota board (`projectQuotaBoard` in web/src/views/quota-board/model.ts). It decodes only what the widget shows.
nonisolated enum QuotaFeed {
    static let path = "/api/v1/usage/windows"

    struct Answer: Decodable, Sendable {
        var accounts: [Account]
        /// Providers the owner left out of the usage bars: their accounts are missing on purpose.
        var hiddenProviders: [String]?

        enum CodingKeys: String, CodingKey { case accounts, hiddenProviders = "hidden_providers" }

        /// The key has to be there (its value may be null): some other JSON is not "no accounts".
        init(from decoder: Decoder) throws {
            let c = try decoder.container(keyedBy: CodingKeys.self)
            guard c.contains(.accounts) else {
                throw DecodingError.keyNotFound(CodingKeys.accounts, .init(codingPath: c.codingPath, debugDescription: "not a usage answer"))
            }
            accounts = try c.decodeIfPresent([Account].self, forKey: .accounts) ?? []
            hiddenProviders = try c.decodeIfPresent([String].self, forKey: .hiddenProviders)
        }
    }

    struct Account: Decodable, Sendable {
        var id: String?
        var provider: String?
        var name: String?
        var plan: String?
        var accountLabel: String?
        var windows: [Window]?
        var sampledAt: String?
        var stale: Bool?
        var staleAt: String?
        var problem: String?
        var readingSource: String?
        var use: Use?
        var board: Board?

        enum CodingKeys: String, CodingKey {
            case id, use, provider, name, plan, windows, stale, problem, board
            case accountLabel = "account_label", sampledAt = "sampled_at", staleAt = "stale_at"
            case readingSource = "reading_source"
        }

        /// The hub's key for the account, a digest. It is kept in the App Group, so an address never passes for one.
        var key: String? { id.flatMap { $0.isEmpty || $0.contains("@") ? nil : $0 } }
    }

    struct Use: Decodable, Sendable {
        var state: String?
        var coolingUntil: String?

        enum CodingKeys: String, CodingKey { case state, coolingUntil = "cooling_until" }
    }

    struct Board: Decodable, Sendable {
        var emailPrefix: String?
        var planFamily: String?
        var seatState: String?
        var fiveHourPolicy: String?
        var isStale: Bool?
        var fetchedAtUnix: Double?

        enum CodingKeys: String, CodingKey {
            case emailPrefix = "email_prefix", planFamily = "plan_family", seatState = "seat_state"
            case fiveHourPolicy = "five_hour_policy", isStale = "is_stale", fetchedAtUnix = "fetched_at_unix"
        }
    }

    struct Window: Decodable, Sendable {
        var windowMinutes: Int?
        var usedPercent: Double?
        var resetsAt: String?
        var model: String?
        /// The used percentage at which the source stops sending work to the account.
        var protectPercent: Double?
        var board: WindowBoard?

        enum CodingKeys: String, CodingKey {
            case model, board
            case windowMinutes = "window_minutes", usedPercent = "used_percent", resetsAt = "resets_at"
            case protectPercent = "protect_percent"
        }
    }

    struct WindowBoard: Decodable, Sendable {
        var role: String?
        var poolGroup: String?
        var remainingPct: Double?
        var remainingFraction: Double?
        var checkedAtUnix: Double?
        var resetsAtUnix: Double?
        var expired: Bool?
        var thresholdBreached: Bool?

        enum CodingKeys: String, CodingKey {
            case role, expired, thresholdBreached = "threshold_breached"
            case poolGroup = "pool_group", remainingPct = "remaining_pct", remainingFraction = "remaining_fraction"
            case checkedAtUnix = "checked_at_unix", resetsAtUnix = "resets_at_unix"
        }
    }

    /// The board after an answer. `previous` is the one before it, which fills what this answer lacks; another pairing's
    /// is not looked at.
    static func board(_ answer: Answer, after previous: QuotaBoard? = nil, pairing: UUID, at now: Date) -> QuotaBoard {
        let now = now.timeIntervalSince1970
        let last = previous.flatMap { $0.pairing == pairing ? $0 : nil }
        let before = last.map { last in last.seats.map { $0.missed(for: counted(since: last, at: now)) } } ?? []
        let hidden = Set((answer.hiddenProviders ?? []).compactMap(maker))
        return QuotaBoard(readAt: now, seats: QuotaMaker.allCases.filter { !hidden.contains($0) }.flatMap { maker in
            seats(maker, answer.accounts.filter { Self.maker($0.provider) == maker }, before: before.filter { $0.maker == maker }, at: now)
        }, pairing: pairing)
    }

    // MARK: - What an answer lacks

    // Nothing in an answer says that it is not complete: an account or a reading that is missing from it may be gone, or only
    // not read yet. So it stays as the last answer that had it left it, marked as old, until the answers have come without it
    // for long enough.

    /// Only the time from one answer to the next counts. After a failed refresh, or a silence as long as the one that makes
    /// the whole board old, the first answer adds nothing: it is where the count goes on from.
    private static func counted(since last: QuotaBoard, at now: Double) -> TimeInterval {
        let time = now - last.refreshedAt
        return last.refreshFailed || time < 0 || time >= QuotaBoard.oldAfter ? 0 : time
    }

    /// How long an account the answers leave out keeps its place from one that is there. A hub that has just started
    /// answers with what it has read so far, and a gateway that has just started leaves out the accounts it has not read;
    /// both are over within minutes, and the widget asks again every quarter of an hour.
    static let holdsPlace: TimeInterval = 2 * 3600
    /// How long such an account, or a reading the answers come without, is shown at all. The longest such gap is a computer
    /// that is off overnight while its hub restarts. After it the account is taken for removed.
    static let keeps: TimeInterval = 24 * 3600

    // MARK: - Which accounts

    private static func maker(_ provider: String?) -> QuotaMaker? {
        switch provider?.trimmingCharacters(in: .whitespaces).lowercased() {
        case "codex": .gpt
        case "claude": .claude
        case "antigravity", "agy": .google
        default: nil
        }
    }

    /// One maker's places. `before`: the seats from the last answer, as they are if this one has nothing of them.
    private static func seats(_ maker: QuotaMaker, _ accounts: [Account], before: [QuotaSeat], at now: Double) -> [QuotaSeat] {
        // A saved Codex session's old reading may belong to no account that still exists.
        var rows = accounts.filter { !(maker == .gpt && $0.readingSource == "rollout" && $0.stale == true) }
        let here = Set(rows.compactMap(\.key))
        var gone = before.filter { !$0.id.isEmpty && !here.contains($0.id) && ($0.missing ?? 0) < keeps }
        func holds(_ seat: QuotaSeat) -> Bool { (seat.missing ?? 0) < holdsPlace }
        let places = Dictionary(before.enumerated().filter { !$1.id.isEmpty }.map { ($1.id, $0) }, uniquingKeysWith: { first, _ in first })
        func place(_ id: String?) -> Int? { id.flatMap { places[$0] } }

        // Two sources can name the same account twice, so only those that know the most of it count, here or just gone. An
        // account that comes back bare is still the one it was.
        func rank(_ row: Account) -> Int { max(Self.rank(row, maker), place(row.key).map { before[$0].rank } ?? 0) }
        let ranks = rows.map(rank) + gone.filter(holds).map(\.rank)
        if let best = ranks.max() ?? gone.map(\.rank).max() {
            rows.removeAll { rank($0) != best }
            gone.removeAll { $0.rank != best }
        }
        // In the hub's order, so an account keeps its place; one that is switched off gives way when there are too many.
        rows = rows.filter { $0.board?.seatState != "down" } + rows.filter { $0.board?.seatState == "down" }
        let bare = rows.contains { row in place(row.key).map { before[$0].week != nil } == true && window(row, maker, role: "weekly", minutes: 10_080) == nil }
        guard bare || !gone.isEmpty else {
            rows = Array(rows.prefix(maker.places))
            return zip(rows, QuotaNames.short(rows.map(source))).map { row, name in seat(row, maker, name: name, before: before, at: now) }
        }

        // With something missing, everyone on the board stays where they were and under the same name.
        let held = gone.filter(holds)
        rows = Array((rows.filter { place($0.key) != nil } + rows.filter { place($0.key) == nil }).prefix(maker.places - held.count))
        let late = gone.filter { !holds($0) }.prefix(maker.places - held.count - rows.count)
        let known = rows.compactMap { row in place(row.key).map { seat(row, maker, name: before[$0].name, before: before, at: now) } }
        let new = rows.filter { place($0.key) == nil }
        let names = QuotaNames.short(new.map(source), besides: before.map(\.name))
        return (known + held + late).sorted { place($0.id)! < place($1.id)! } + zip(new, names).map { seat($0, maker, name: $1, before: [], at: now) }
    }

    private static func source(_ account: Account) -> QuotaNames.Source {
        .init(plan: planName(account), account: account.board?.emailPrefix ?? account.accountLabel ?? account.name ?? "")
    }

    /// The gateway's rows and a computer's own samples can name the same account: the gateway's win. Generic rows may stand
    /// beside Google's own feed, which is the one that knows the plan or the pools.
    private static func rank(_ account: Account, _ maker: QuotaMaker) -> Int {
        (account.board != nil ? 2 : 0) + (maker == .google && isOwnFeed(account) ? 1 : 0)
    }

    private static func isOwnFeed(_ account: Account) -> Bool {
        account.board?.planFamily?.isEmpty == false || (account.windows ?? []).contains { ["primary", "partner"].contains($0.board?.poolGroup) }
    }

    private static func planName(_ account: Account) -> String? {
        let family = account.board?.planFamily.flatMap { $0.isEmpty || $0 == "unknown" ? nil : $0 }
        guard let plan = family ?? account.plan, let first = plan.first else { return nil }
        return first.uppercased() + plan.dropFirst()
    }

    // MARK: - One account

    private static func seat(_ account: Account, _ maker: QuotaMaker, name: String, before: [QuotaSeat], at now: Double) -> QuotaSeat {
        let state = account.board?.seatState
        let readAt = account.board?.fetchedAtUnix ?? time(account.sampledAt)
        func reading(_ role: String, minutes: Int, stopped: Bool) -> QuotaWindow? {
            window(account, maker, role: role, minutes: minutes).flatMap { Self.reading($0, minutes: minutes, stopped: stopped, accountReadAt: readAt, at: now) }
        }
        let week = reading("weekly", minutes: 10_080, stopped: state == "week_exhausted")
        let five = reading("five_hour", minutes: 300, stopped: state == "five_exhausted")
        // A gateway says "unlimited" of a plan it has no 5-hour reading for: a window that is used up outranks the word.
        let unlimited = account.board?.fiveHourPolicy == "unlimited"
        var seat = QuotaSeat(
            id: account.key ?? "", maker: maker, name: name, week: week, fiveHour: unlimited ? .unlimited : five.map { .metered($0) } ?? .unknown,
            // A failed read keeps the numbers from before it, and an account that is switched off is read no more.
            old: account.stale == true || account.board?.isStale == true || account.problem?.isEmpty == false || state == "down",
            oldAt: time(account.staleAt), stop: stop(account, maker, week: week, five: five), rank: rank(account, maker))
        if unlimited, let five { seat.keepUsedUp(five, at: now) }
        if !seat.id.isEmpty, let last = before.first(where: { $0.id == seat.id }) { seat.fill(from: last, at: now) }
        return seat
    }

    /// What the gateway says of the account itself (`seat_state`; `use` for an account a computer signs in to), when no
    /// window's number explains it. Google's own feed calls an account "down" when only the reading failed.
    private static func stop(_ account: Account, _ maker: QuotaMaker, week: QuotaWindow?, five: QuotaWindow?) -> QuotaStop? {
        let until = QuotaStop.paused(until: time(account.use?.coolingUntil))
        return switch account.board?.seatState ?? account.use?.state {
        case "down": maker == .google && account.stale == true ? nil : .off
        case "cooling": maker == .google && account.use?.coolingUntil == nil && isSliver(account, maker) ? nil : until
        case "week_exhausted": week == nil ? until : nil
        case "five_exhausted": five == nil ? until : nil
        default: nil
        }
    }

    /// Google's own feed calls an account "cooling" when all its numbers, rounded down, are 0. That is no rest while a little
    /// is left.
    private static func isSliver(_ account: Account, _ maker: QuotaMaker) -> Bool {
        [window(account, maker, role: "weekly", minutes: 10_080), window(account, maker, role: "five_hour", minutes: 300)].contains { window in
            window?.board?.remainingPct == 0 && (window?.board?.remainingFraction ?? 0) > 0
        }
    }

    private static func window(_ account: Account, _ maker: QuotaMaker, role: String, minutes: Int) -> Window? {
        let windows = (account.windows ?? []).filter { w in
            if let said = w.board?.role, !said.isEmpty { return said == role }
            return w.windowMinutes == minutes && (maker == .google || (w.model ?? "").isEmpty)
        }
        guard maker == .google else { return windows.first }
        // A Google account has Google's own allowance and one for the other makers' models: the widget shows Google's.
        func pool(_ w: Window) -> String { w.board?.poolGroup ?? "" }
        func model(_ w: Window, _ part: String) -> Bool { w.model?.lowercased().contains(part) == true }
        return windows.first { pool($0) == "primary" || (pool($0).isEmpty && model($0, "gemini")) }
            ?? windows.first { pool($0) != "partner" && !model($0, "claude") && !model($0, "gpt") }
    }

    /// nil when the window carries no number at all: that is "no data", not a full or an empty allowance.
    private static func reading(_ w: Window, minutes: Int, stopped: Bool, accountReadAt: Double?, at now: Double) -> QuotaWindow? {
        guard let left = w.board?.remainingPct ?? w.usedPercent.map({ 100 - $0 }) else { return nil }
        let exact = w.board?.remainingFraction.map { $0 * 100 } ?? left
        var shown = Int(min(100, max(0, left)).rounded())
        // The hub rounds Google's down: under one percent is still some, and only 0 may read as used up.
        if shown == 0, exact > 0 { shown = 1 }
        let line = w.protectPercent.map { 100 - left >= $0 } ?? false
        let readAt = w.board?.checkedAtUnix ?? accountReadAt
        let resetsAt = time(w.resetsAt) ?? w.board?.resetsAtUnix.flatMap { $0 > 0 ? $0 : nil }
        // Where the source does not say when the window starts over, it runs no longer than its length from that reading.
        let endsAt = w.board?.expired == true ? now : resetsAt ?? (readAt ?? now) + Double(minutes) * 60
        return QuotaWindow(left: shown, readAt: readAt, resetsAt: resetsAt, endsAt: endsAt,
                           stopped: stopped || line || w.board?.thresholdBreached == true)
    }

    private static func time(_ text: String?) -> Double? {
        text.flatMap(JSON.parseDate).map(\.timeIntervalSince1970).flatMap { $0 > 0 ? $0 : nil }
    }
}

private nonisolated extension QuotaSeat {
    /// The seat as it is when an answer has nothing of it: everything here has been missing for that much longer.
    func missed(for time: TimeInterval) -> QuotaSeat {
        func missed(_ window: QuotaWindow?) -> QuotaWindow? {
            guard var window else { return nil }
            let missing = window.missing.map { $0 + time } ?? 0
            window.missing = missing
            return missing < QuotaFeed.keeps ? window : nil
        }
        var seat = self
        seat.missing = missing.map { $0 + time } ?? 0
        seat.week = missed(week)
        if let five { seat.fiveHour = missed(five).map { .metered($0) } ?? .unknown }
        return seat
    }

    /// The answer has the account but not every reading: the ones it lacks stay.
    mutating func fill(from last: QuotaSeat, at now: Double) {
        rank = max(rank, last.rank)
        week = week ?? last.week
        guard let window = last.five else { return }
        switch fiveHour {
        case .metered: break
        case .unknown: fiveHour = .metered(window)
        // For want of a reading: a window that was used up stays so until it starts over.
        case .unlimited: keepUsedUp(window, at: now)
        }
    }

    mutating func keepUsedUp(_ window: QuotaWindow, at now: Double) {
        if window.usedUp, window.endsAt > now { fiveHour = .metered(window) }
    }
}
