import Foundation

// Subscription rate-limit windows (#2432, #2595, docs/server/usage-windows.md): GET /api/v1/usage/windows lists the accounts the
// machines' agents are signed in to, and those an account-pool gateway keeps, with how much of each window (5h, 7d …)
// is used. The types and the pure helpers (pace, countdown, sample age, which accounts the bars show) are here, as the
// web's lib/usage-windows.ts has them; the views are UsageWindowsViews.swift.

public nonisolated struct UsageWindow: Decodable, Hashable, Sendable {
    public var label: String
    public var windowMinutes: Int
    public var usedPercent: Double
    public var resetsAt: Date?
    /// An allowance a provider keeps for one model next to the plan's own (#2595); nil for the plan's window.
    public var model: String?
    /// The protection line of this window (0...100, #13173): once use reaches it the account is no longer given work.
    /// Per account and per window; nil when the hub does not say (an older hub).
    public var protectPercent: Double?
    /// The hub's pick of the account's one window to look at (`UsageWindows.tightestWindow`); an older hub marks none.
    public var tightest: Bool
    /// Which window a gateway's quota board says it is; nil off a board, and from an older hub.
    public var board: UsageBoardWindow?

    public enum CodingKeys: String, CodingKey {
        case label, model, tightest, board
        case windowMinutes = "window_minutes", usedPercent = "used_percent", resetsAt = "resets_at"
        case protectPercent = "protect_percent"
    }

    public init(label: String, windowMinutes: Int, usedPercent: Double, resetsAt: Date?, model: String? = nil, protectPercent: Double? = nil, tightest: Bool = false, board: UsageBoardWindow? = nil) {
        self.protectPercent = protectPercent
        self.tightest = tightest
        self.board = board
        self.label = label
        self.windowMinutes = windowMinutes
        self.usedPercent = usedPercent
        self.resetsAt = resetsAt
        self.model = model
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        label = try c.decodeIfPresent(String.self, forKey: .label) ?? ""
        windowMinutes = try c.decodeIfPresent(Int.self, forKey: .windowMinutes) ?? 0
        usedPercent = try c.decodeIfPresent(Double.self, forKey: .usedPercent) ?? 0
        resetsAt = (try? c.decodeIfPresent(String.self, forKey: .resetsAt)).flatMap { $0.flatMap(JSON.parseDate) }
        let m = try c.decodeIfPresent(String.self, forKey: .model)?.trimmingCharacters(in: .whitespaces)
        model = m?.isEmpty == false ? m : nil
        protectPercent = (try? c.decodeIfPresent(Double.self, forKey: .protectPercent)).flatMap { $0 }.flatMap { (0...100).contains($0) ? $0 : nil }
        tightest = (try? c.decodeIfPresent(Bool.self, forKey: .tightest)) ?? false
        board = try? c.decodeIfPresent(UsageBoardWindow.self, forKey: .board)
    }

    /// Unique within an account (the same length may come twice: the plan's and one model's).
    public var key: String { "\(label):\(windowMinutes):\(model ?? "")" }
}

/// What a prepaid account has left, in its provider's own amount and currency (#11825): never a percentage.
public nonisolated struct UsageBalance: Decodable, Hashable, Sendable {
    public var amount: String
    public var currency: String

    public init(amount: String, currency: String) {
        self.amount = amount
        self.currency = currency
    }

    /// "CNY 12.34".
    public var text: String { [currency, amount].filter { !$0.isEmpty }.joined(separator: " ") }
}

/// How an Antigravity account is used now (#34632): active on the named computers, cooling until its
/// quota recovers, or waiting in standby. Additive and absent from older responses; a state from a newer
/// response decodes to `State.unknown(raw)` and renders no line rather than failing decoding.
public nonisolated struct UsageAccountUse: Decodable, Hashable, Sendable {
    /// The closed set of account-use states (docs/architecture/evolution-guide.md "A strongly typed core").
    /// A value the hub adds later decodes to `.unknown(raw)`; callers handle it exhaustively.
    public enum State: Codable, Hashable, Sendable {
        case active
        case cooling
        case standby
        /// A state this build does not know, preserving the hub's raw wire value.
        case unknown(String)

        /// The exact wire string this state encodes as.
        public var rawValue: String {
            switch self {
            case .active: return "active"
            case .cooling: return "cooling"
            case .standby: return "standby"
            case .unknown(let raw): return raw
            }
        }

        public init(from decoder: Decoder) throws {
            let container = try decoder.singleValueContainer()
            let raw = (try? container.decode(String.self)) ?? ""
            switch raw {
            case "active": self = .active
            case "cooling": self = .cooling
            case "standby": self = .standby
            default: self = .unknown(raw)
            }
        }

        public func encode(to encoder: Encoder) throws {
            var container = encoder.singleValueContainer()
            try container.encode(rawValue)
        }
    }

    public var state: State
    /// Display names of the computers running on this account while active.
    public var activeOn: [String]
    /// Earliest recovery time while cooling; nil when the response omits it.
    public var coolingUntil: Date?

    public enum CodingKeys: String, CodingKey {
        case state
        case activeOn = "active_on"
        case coolingUntil = "cooling_until"
    }

    public init(state: State, activeOn: [String] = [], coolingUntil: Date? = nil) {
        self.state = state
        self.activeOn = activeOn
        self.coolingUntil = coolingUntil
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        state = (try? c.decodeIfPresent(State.self, forKey: .state)) ?? .unknown("")
        activeOn = (try? c.decodeIfPresent([String].self, forKey: .activeOn)) ?? []
        coolingUntil = (try? c.decodeIfPresent(String.self, forKey: .coolingUntil))
            .flatMap { $0.flatMap(JSON.parseDate) }
    }
}

public nonisolated struct UsageAccount: Decodable, Hashable, Sendable, Identifiable {
    public var id: String
    public var provider: String
    public var name: String
    public var plan: String?
    public var windows: [UsageWindow]
    public var sampledAt: Date?
    public var stale: Bool
    /// When it turns stale if nothing newer comes (#1905): kept numbers are judged again against it (`live`).
    public var staleAt: Date?
    /// Where the numbers came from (#2595): an agent's files on one of the computers, and/or gateways by name.
    public var local: Bool
    public var sources: [String]
    /// The computers (by name) that read it (#1907); an older hub only says `local`.
    public var machines: [String]
    /// Per-machine local launcher names whose readings backed this account (e.g. `{"m1": ["agy", "agy-alt"]}`).
    public var machineLaunchers: [String: [String]]
    /// Why a gateway's numbers are old: "error" (it could not read this account just now) or, when its own last read
    /// failed, "rejected" (the key was turned away), "unreachable" or "failed" (docs/server/usage-windows.md).
    public var problem: String?
    /// The prepaid amount left, from a provider that reports one instead of windows.
    public var balance: UsageBalance?
    /// A usage extension's own lines: what the account is doing, and why it has no numbers ("Sign in again").
    public var headline: String?
    public var notice: String?
    public var board: UsageBoardSeat?
    /// How an Antigravity account is used now (#34632); absent for other providers and from older responses.
    public var use: UsageAccountUse?
    /// "rollout": read from a saved Codex session, not from the account itself.
    public var readingSource: String?

    public enum CodingKeys: String, CodingKey {
        case id, provider, name, plan, windows, stale, local, sources, machines, problem, balance, headline, notice, board, use
        case readingSource = "reading_source"
        case sampledAt = "sampled_at"
        case staleAt = "stale_at"
        case machineLaunchers = "machine_launchers"
    }

    public init(id: String, provider: String, name: String, plan: String? = nil, windows: [UsageWindow], sampledAt: Date?,
         stale: Bool = false, staleAt: Date? = nil, local: Bool = false, sources: [String] = [], machines: [String] = [],
         machineLaunchers: [String: [String]] = [:], problem: String? = nil, balance: UsageBalance? = nil,
         headline: String? = nil, notice: String? = nil, board: UsageBoardSeat? = nil, use: UsageAccountUse? = nil, readingSource: String? = nil) {
        self.id = id
        self.provider = provider
        self.name = name
        self.plan = plan
        self.windows = windows
        self.sampledAt = sampledAt
        self.stale = stale
        self.staleAt = staleAt
        self.local = local
        self.sources = sources
        self.machines = machines
        self.machineLaunchers = machineLaunchers
        self.problem = problem
        self.balance = balance
        self.headline = headline
        self.notice = notice
        self.board = board
        self.use = use
        self.readingSource = readingSource
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        id = try c.decodeIfPresent(String.self, forKey: .id) ?? ""
        provider = try c.decodeIfPresent(String.self, forKey: .provider) ?? ""
        name = try c.decodeIfPresent(String.self, forKey: .name) ?? ""
        plan = try c.decodeIfPresent(String.self, forKey: .plan)
        windows = try c.decodeIfPresent([UsageWindow].self, forKey: .windows) ?? []
        sampledAt = (try? c.decodeIfPresent(String.self, forKey: .sampledAt)).flatMap { $0.flatMap(JSON.parseDate) }
        stale = try c.decodeIfPresent(Bool.self, forKey: .stale) ?? false
        staleAt = (try? c.decodeIfPresent(String.self, forKey: .staleAt)).flatMap { $0.flatMap(JSON.parseDate) }
        local = try c.decodeIfPresent(Bool.self, forKey: .local) ?? false
        sources = try c.decodeIfPresent([String].self, forKey: .sources) ?? []
        machines = try c.decodeIfPresent([String].self, forKey: .machines) ?? []
        machineLaunchers = try c.decodeIfPresent([String: [String]].self, forKey: .machineLaunchers) ?? [:]
        problem = try c.decodeIfPresent(String.self, forKey: .problem)
        func line(_ key: CodingKeys) throws -> String? {
            let text = try c.decodeIfPresent(String.self, forKey: key)?.trimmingCharacters(in: .whitespacesAndNewlines)
            return text?.isEmpty == false ? text : nil
        }
        balance = try? c.decodeIfPresent(UsageBalance.self, forKey: .balance)
        headline = try line(.headline)
        notice = try line(.notice)
        board = try? c.decodeIfPresent(UsageBoardSeat.self, forKey: .board)
        // A malformed `use` must not cost the whole account row: older and newer hubs both keep decoding the rest.
        use = try? c.decodeIfPresent(UsageAccountUse.self, forKey: .use)
        readingSource = try c.decodeIfPresent(String.self, forKey: .readingSource)
    }

    /// A prepaid account: it has a balance, or is a DeepSeek account whose first read failed (#11825).
    public var isBalance: Bool { balance != nil || provider == "deepseek" && windows.isEmpty }

    /// Its own words for why there is nothing to draw, the explanation before the headline.
    public var line: String? { notice ?? headline }

    /// Its source says something is wrong with it.
    var hasProblem: Bool { problem?.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty == false }

    /// Numbers of a saved Codex session, with no newer reading (the web's `isHistoricalCodexReading`): they may be of
    /// any account, so they are listed apart and are none of the accounts counted.
    public var isHistoricalReading: Bool {
        readingSource == "rollout" && stale && UsageWindows.canonicalProvider(provider) == "codex"
    }
}

/// The pure part of the subscription windows: what to show and how it reads (the web's lib/usage-windows.ts).
public nonisolated enum UsageWindows {
    /// Samples older than this are dropped (a source that went quiet for days says nothing about now).
    public static let sampleMaxAge: TimeInterval = 3 * 24 * 3600
    /// From this used percentage ultracode's quota line warns.
    public static let warnPercent: Double = 80
    /// The remaining headroom from which a bar is merely calm, as the web's `REMAINING_OK_HEADROOM`: below it the quota
    /// is close enough to the limit (or its protection line) to earn the sidebar's room.
    public static let remainingOKHeadroom: Double = 20
    /// Below this protection-relative headroom the account reads as danger, matching the web's red band.
    public static let remainingWarnHeadroom: Double = 5
    /// The pace is not judged in the first part of a window: a few minutes in, any use is "ahead".
    public static let paceQuietFraction: Double = 0.05
    /// How far (percentage points) the actual use may be from the expected before it is over / under.
    public static let paceTolerance: Double = 5
    /// How often the bars ask the hub again while they are on screen.
    public static let pollInterval: Duration = .seconds(60)

    /// The window's length in minutes from its label ("5h", "7d", "45m"); the given minutes when the label is not one.
    public static func minutes(_ w: UsageWindow) -> Int {
        let s = w.label.trimmingCharacters(in: .whitespaces).lowercased()
        if let unit = s.last, let mult = ["m": 1.0, "h": 60, "d": 1440, "w": 10080][String(unit)],
           let n = Double(s.dropLast().trimmingCharacters(in: .whitespaces)), n > 0 {
            return Int((n * mult).rounded())
        }
        return max(0, w.windowMinutes)
    }

    public enum PaceState: Equatable, Sendable { case over, under, on }

    public struct Pace: Equatable, Sendable {
        /// Where use would be if it were spread evenly over the window, 0-100.
        public var expected: Double
        public var state: PaceState

        public init(expected: Double, state: PaceState) {
            self.expected = expected
            self.state = state
        }
    }

    /// How use compares with an even spread: expected% = elapsed / length; over when use is more than 5 points above it,
    /// under when more than 5 below. nil with no reset time or length, and in the first 5% of the window.
    public static func pace(_ w: UsageWindow, now: Date = .now) -> Pace? {
        let total = Double(minutes(w)) * 60
        guard total > 0, let resets = w.resetsAt else { return nil }
        let elapsed = total - resets.timeIntervalSince(now)
        guard elapsed >= 0, elapsed <= total, elapsed / total >= paceQuietFraction else { return nil }
        let expected = elapsed / total * 100
        let diff = w.usedPercent - expected
        return Pace(expected: expected, state: diff > paceTolerance ? .over : diff < -paceTolerance ? .under : .on)
    }

    /// The pace of one of an account's windows, as the cards show it. An out-of-date reading says nothing about how fast it
    /// is being used now, so a stale account has none (#12411): its numbers and reset stay, faded and dated.
    public static func pace(_ w: UsageWindow, stale: Bool, now: Date = .now) -> Pace? {
        stale ? nil : pace(w, now: now)
    }

    public static func paceLabel(_ s: PaceState) -> String {
        switch s {
        case .over: String(localized: "Ahead of pace")
        case .under: String(localized: "Behind pace")
        case .on: String(localized: "On pace")
        }
    }

    /// When a window starts over, as a phrase: "resets in 45m" within the hour, "resets 13:05" when it is today, otherwise
    /// "resets in 2d 3h"; "resets soon" when it is due, "" without a time.
    public static func resetLabel(_ resetsAt: Date?, now: Date = .now, calendar: Calendar = .current) -> String {
        guard let at = resetsAt else { return "" }
        let secs = at.timeIntervalSince(now)
        if secs <= 0 { return String(localized: "resets soon") }
        let mins = Int((secs / 60).rounded(.up))
        if mins < 60 { return String(localized: "resets in \(mins)m") }
        if calendar.isDate(at, inSameDayAs: now) {
            let time = at.formatted(Date.FormatStyle(date: .omitted, time: .shortened, calendar: calendar, timeZone: calendar.timeZone))
            return String(localized: "Resets \(time)")
        }
        let hours = mins / 60
        let d = hours / 24
        if d == 0 { return String(localized: "resets in \(hours)h") }
        return hours % 24 == 0 ? String(localized: "resets in \(d)d") : String(localized: "resets in \(d)d \(hours % 24)h")
    }

    /// How long ago a sample was taken ("12 s ago"), coarser past a minute; "" without a time.
    public static func sampleAge(_ at: Date?, now: Date = .now) -> String {
        guard let at, at.isMeaningful else { return "" }
        let s = max(0, Int(now.timeIntervalSince(at).rounded()))
        if s < 60 { return String(localized: "\(s) seconds ago") }
        if s < 3600 { return String(localized: "\(s / 60) min ago") }
        if s < 86400 { return String(localized: "\(s / 3600)h ago") }
        return String(localized: "\(s / 86400)d ago")
    }

    /// The age as the account's header says it: "Outdated · 3 hr ago" when stale.
    public static func ageLabel(_ a: UsageAccount, now: Date = .now) -> String {
        a.stale ? staleLabel(a.sampledAt, now: now) : sampleAge(a.sampledAt, now: now)
    }

    /// "Outdated · 3 hr ago" (just "Outdated" without a time): numbers the hub marked out of date, wherever they are shown.
    public static func staleLabel(_ sampledAt: Date?, now: Date = .now) -> String {
        let age = sampleAge(sampledAt, now: now)
        return age.isEmpty ? String(localized: "Outdated [Usage Windows 2fe0e3]") : String(localized: "Outdated · \(age)")
    }

    /// The accounts a window can be drawn of: samples within three days, windows that have not reset, accounts that
    /// still have one; each stale once its `staleAt` has passed, however long ago the hub said it (#1905: a group whose
    /// refresh fails keeps its last answer, and that answer's own stale mark was the hub's at that moment).
    public static func live(_ accounts: [UsageAccount], now: Date = .now) -> [UsageAccount] {
        accounts.compactMap { current($0, now: now) }.filter { !$0.windows.isEmpty }
    }

    /// The accounts worth listing: `live`, and those that say something without a window: a balance, a line of their own,
    /// a seat on a board (the web's `liveAccounts`).
    public static func listed(_ accounts: [UsageAccount], now: Date = .now) -> [UsageAccount] {
        accounts.compactMap { a in
            guard let kept = current(a, now: now) else { return nil }
            return !kept.windows.isEmpty || a.isBalance || a.line != nil || a.board != nil ? kept : nil
        }
    }

    /// The accounts the quota pages list (the web's `quotaDisplayAccounts`): a board's seats first and as the board has
    /// them, a window just past its reset too, since the gateway may not have read it again yet; then `listed`.
    public static func displayed(_ accounts: [UsageAccount], now: Date = .now) -> [UsageAccount] {
        let seats = accounts.filter { $0.board != nil }.map { a in
            var a = a
            if a.board?.isStale == true || a.staleAt.map({ now >= $0 }) == true { a.stale = true }
            return a
        }
        return seats + listed(accounts.filter { $0.board == nil }, now: now)
    }

    private static func current(_ account: UsageAccount, now: Date) -> UsageAccount? {
        if let t = account.sampledAt, t.isMeaningful, now.timeIntervalSince(t) > sampleMaxAge { return nil }
        var a = account
        a.windows = a.windows.filter { $0.resetsAt.map { $0 > now } ?? true }
        if let at = a.staleAt, now >= at { a.stale = true }
        return a
    }

    /// A provider's one name (the web's `canonicalUsageProvider`): Antigravity's readings come as "agy" too.
    public static func canonicalProvider(_ provider: String) -> String {
        let id = provider.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        return id == "agy" ? "antigravity" : id
    }

    /// The room above protection for this window, on the used-percentage scale: `protect - used`, or `100 - used` when
    /// the hub reports no protection line. The web computes the same value as remaining minus reserve (#13173).
    public static func headroom(_ w: UsageWindow) -> Double {
        WindowTightness(w).headroom
    }

    public static func headroom(_ a: UsageAccount) -> Double {
        tightestWindow(a).map { headroom($0) } ?? 100
    }

    private struct WindowTightness {
        let headroom: Double
        let remaining: Double
        let paused: Bool

        init(_ window: UsageWindow) {
            let remaining = UsageWindows.remainingPercent(window.usedPercent)
            let reserve = UsageWindows.protectReserve(window.protectPercent)
            let headroom = UsageWindows.roundPct(remaining - (reserve ?? 0))
            self.headroom = headroom
            self.remaining = remaining
            self.paused = reserve != nil && headroom <= 0
        }

        /// Mirrors `tightestOf` in `web/src/lib/usage-windows.ts`: smaller headroom, then smaller remaining, then paused.
        func isTighter(than other: Self) -> Bool {
            if headroom != other.headroom { return headroom < other.headroom }
            if remaining != other.remaining { return remaining < other.remaining }
            return paused && !other.paused
        }

        /// Mirrors the cross-pool selection in `tightestRemaining`: larger headroom, then larger remaining, then unpaused.
        func isLooser(than other: Self) -> Bool {
            if headroom != other.headroom { return headroom > other.headroom }
            if remaining != other.remaining { return remaining > other.remaining }
            return !paused && other.paused
        }
    }

    /// The one window that limits the account: the hub's pick (docs/server/usage-windows.md "The window to look at"), so
    /// every app shows the same number and reset. The rule here is for an older hub, and for the time between two answers
    /// once that window has started over: plan windows take precedence; within a pool, ties on equal headroom select the
    /// smaller remaining percentage and then paused over unpaused; across per-model pools the least-constrained pool wins
    /// by the reverse tie-break (matching `tightestRemaining` in `web/src/lib/usage-windows.ts`).
    public static func tightestWindow(_ a: UsageAccount) -> UsageWindow? {
        if let told = a.windows.first(where: \.tightest) { return told }
        var pools: [String: (index: Int, tightness: WindowTightness)] = [:]
        for (index, window) in a.windows.enumerated() {
            let pool = (window.model ?? "").trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
            let candidate = WindowTightness(window)
            if let current = pools[pool], !candidate.isTighter(than: current.tightness) { continue }
            pools[pool] = (index, candidate)
        }
        if let plan = pools[""] { return a.windows[plan.index] }
        let best = pools.values.max { left, right in
            if right.tightness.isLooser(than: left.tightness) { return true }
            if left.tightness.isLooser(than: right.tightness) { return false }
            return left.index > right.index
        }
        return best.map { a.windows[$0.index] }
    }

    /// Whether the sidebar should surface this account (the web's `sidebarUsageAccountNeedsAttention`): its tightest
    /// window has less than the calm band left, its balance is spent or unread, it has something of its own to say, or
    /// its source is degraded: an unreadable source is worth surfacing even while the last saved numbers look calm.
    public static func needsAttention(_ a: UsageAccount) -> Bool {
        if a.hasProblem || a.line != nil { return true }
        if a.isBalance { return a.balance.flatMap { Double($0.amount) }.map { !$0.isFinite || $0 <= 0 } ?? true }
        return headroom(a) < remainingOKHeadroom
    }

    /// One entry at the sidebar's foot.
    public enum SidebarItem: Hashable, Sendable, Identifiable {
        case window(UsageAccount, UsageWindow)
        case balance(UsageAccount)
        case line(UsageAccount, String)
        /// A saved session's numbers, where no account has one to show.
        case historical(UsageAccount)

        public var account: UsageAccount {
            switch self {
            case .window(let a, _), .balance(let a), .line(let a, _), .historical(let a): a
            }
        }

        public var id: String { account.id }
    }

    /// What the sidebar's foot says, only what needs a look (the web's `selectSidebarUsageItems` and its notices): the two
    /// tightest accounts, the balances, then two accounts with only a line of their own.
    public static func sidebar(_ accounts: [UsageAccount], now: Date = .now) -> [SidebarItem] {
        let all = listed(accounts, now: now)
        let counted = all.filter { !$0.isHistoricalReading }
        let wanted = counted.filter(needsAttention)
        let windows = top(wanted).compactMap { a in tightestWindow(a).map { SidebarItem.window(a, $0) } }
        let balances = wanted.filter(\.isBalance).map(SidebarItem.balance)
        let lines = wanted.filter { !$0.isBalance && $0.windows.isEmpty }.compactMap { a in a.line.map { SidebarItem.line(a, $0) } }
        // A saved session's numbers fill in where no account has one to show, beside what has to be said; they are no
        // reason to take the room from accounts that are all calm (the web's `UsageBars`, `sidebarUsageNeedsAttention`).
        let said = all.contains { $0.line != nil || $0.hasProblem }
        let known = counted.contains { !$0.windows.isEmpty || $0.isBalance }
        let saved = windows.isEmpty && balances.isEmpty && (said || !known) ? all.first(where: \.isHistoricalReading) : nil
        return windows + balances + lines.prefix(2) + (saved.map { [.historical($0)] } ?? [])
    }

    public enum Tone: Equatable, Sendable { case calm, caution, danger }

    /// How the account's compact meter reads: its tightest window's.
    public static func tone(_ a: UsageAccount) -> Tone {
        tightestWindow(a).map(windowTone) ?? .calm
    }

    /// Which share of a window the usage bars show: what is left (the default, as on the web) or what is used.
    public enum PercentScale: String, CaseIterable, Hashable, Sendable { case remaining, used }

    private static func clampPercent(_ p: Double) -> Double { p.isFinite ? min(100, max(0, p)) : 0 }

    /// Rounded as the web's `roundPct`, so a hub's 28.499999999999996 shows the same whole percent on every client.
    private static func roundPct(_ p: Double) -> Double { (p * 1_000_000).rounded() / 1_000_000 }

    /// Remaining percentage of a window, clamped to 0...100 (the web's `remainingPercent`).
    public static func remainingPercent(_ usedPercent: Double) -> Double { roundPct(100 - clampPercent(usedPercent)) }

    /// Used percentage of a window, clamped to 0...100 (the web's `usedPercent`).
    public static func usedShare(_ usedPercent: Double) -> Double { roundPct(clampPercent(usedPercent)) }

    /// What the protection line keeps back, on the remaining scale; nil without a line (the web's `protectReserve`).
    public static func protectReserve(_ protectPercent: Double?) -> Double? {
        guard let protectPercent, protectPercent.isFinite, (0...100).contains(protectPercent) else { return nil }
        return roundPct(100 - protectPercent)
    }

    /// The number a window shows on `scale`, 0-100.
    public static func shownPercent(_ w: UsageWindow, scale: PercentScale) -> Double {
        scale == .used ? usedShare(w.usedPercent) : remainingPercent(w.usedPercent)
    }

    /// That number in words, so it never has to be guessed which share it is: "38% left" or "62% used".
    public static func shownText(_ w: UsageWindow, scale: PercentScale) -> String {
        shownText(remaining: remainingPercent(w.usedPercent), scale: scale)
    }

    public static func shownText(remaining: Double, scale: PercentScale) -> String {
        let percent = percentText(scale == .used ? roundPct(100 - remaining) : remaining)
        return switch scale {
        case .remaining: String(localized: "\(percent) left", comment: "A usage window: the share of the quota still left")
        case .used: String(localized: "\(percent) used")
        }
    }

    /// How one window's bar and number read (the web's `remainingTone`), by the headroom left above the protection line:
    /// calm from 20, caution from 5, danger under it. The same on both scales: switching the number never moves a warning.
    public static func windowTone(_ w: UsageWindow) -> Tone {
        let room = headroom(w)
        if room < remainingWarnHeadroom { return .danger }
        return room < remainingOKHeadroom ? .caution : .calm
    }

    /// Where a window's bar draws its parts, 0-100 from the leading edge on the scale it shows (the web's `Meter`).
    public struct Meter: Equatable, Sendable {
        public var scale: PercentScale
        /// Where the fill ends: what is left, or what is used.
        public var fill: Double
        public var tone: Tone
        /// Where the fill would end at an even pace; nil while no pace is judged.
        public var pace: Double?
        /// The line where scheduling pauses: the zone it keeps back lies before it on the remaining scale and after it on
        /// the used one. nil without one.
        public var protect: Double?
        /// What is left has reached the protection line, so nothing is scheduled on it (the web's `isWindowPaused`).
        public var paused = false
        /// The reading is out of date: its number is drawn neutral, a warning only from one that holds now.
        public var stale = false

        /// The fill alone, for a strip too small for marks.
        public var bare: Meter { Meter(scale: scale, fill: fill, tone: tone) }
    }

    public static func meter(_ w: UsageWindow, pace: Pace? = nil, scale: PercentScale, stale: Bool = false) -> Meter {
        func place(remaining: Double) -> Double { scale == .used ? roundPct(100 - remaining) : remaining }
        return Meter(scale: scale, fill: shownPercent(w, scale: scale), tone: windowTone(w),
                     pace: pace.map { place(remaining: remainingPercent($0.expected)) },
                     protect: protectReserve(w.protectPercent).map(place),
                     paused: WindowTightness(w).paused, stale: stale)
    }

    /// The order wherever the tightest account comes first (the web's `byTightest`): the least headroom first,
    /// out-of-date readings after every current one. It ranks whole percentages, as they are shown, so jitter under one
    /// percent keeps the order.
    public static func sortedByTightest(_ accounts: [UsageAccount]) -> [UsageAccount] {
        func whole(_ p: Double) -> Double { (p + 0.5).rounded(.down) }
        return accounts.map { a in
            let window = tightestWindow(a)
            return (account: a, headroom: whole(window.map { headroom($0) } ?? 100),
                    remaining: whole(window.map { remainingPercent($0.usedPercent) } ?? 100), provider: canonicalProvider(a.provider))
        }
        .sorted { l, r in
            if l.account.stale != r.account.stale { return !l.account.stale }
            if l.headroom != r.headroom { return l.headroom < r.headroom }
            if l.remaining != r.remaining { return l.remaining < r.remaining }
            if l.provider != r.provider { return l.provider < r.provider }
            return l.account.id < r.account.id
        }
        .map(\.account)
    }

    /// Where an account was seen, for people: the computers that read it by name (an older hub only says "a computer"),
    /// then the gateways'. Never "this device": the numbers were read on a node, not on the device in hand (#1907).
    public static func sourceNames(_ a: UsageAccount) -> [String] {
        let machines = !a.machines.isEmpty ? a.machines
            : a.local ? [String(localized: "usage.source.local", defaultValue: "Computer", comment: "Usage numbers read from an agent's own files on one of the user's computers, when the hub doesn't say which")] : []
        return machines + a.sources
    }

    /// The plan to write beside the name, unless the name already says it ("Codex Pro" and plan "pro").
    public static func planNote(_ a: UsageAccount) -> String {
        let plan = (a.plan ?? "").trimmingCharacters(in: .whitespaces)
        return !plan.isEmpty && !a.name.lowercased().contains(plan.lowercased()) ? plan : ""
    }

    /// What the gateway could not do, in words; "" when nothing went wrong or the hub sends a reason this build doesn't
    /// know. A key the gateway turned away says where to fix it: it is not a network problem (#1902).
    public static func problemText(_ a: UsageAccount) -> String {
        if a.isBalance { return balanceProblemText(a) }
        return switch a.problem {
        case "rejected": String(localized: "The gateway turned the key away; update it in Admin → Usage sources. Showing the last numbers")
        case "unreachable": String(localized: "Can't reach the gateway right now; showing the last numbers")
        case "failed": String(localized: "Couldn't read the gateway; showing the last numbers")
        case "error": String(localized: "The gateway couldn't read this account; showing the numbers it saved")
        default: ""
        }
    }

    /// Why a balance could not be read, and whether the amount shown is an earlier one (the web's `balanceProblemText`).
    private static func balanceProblemText(_ a: UsageAccount) -> String {
        let kept = a.balance != nil
        return switch a.problem {
        case "rejected": kept
            ? String(localized: "DeepSeek turned the key away; update it in Settings › Model providers. This is the last known balance")
            : String(localized: "DeepSeek turned the key away; update it in Settings › Model providers")
        case "unreachable": kept ? String(localized: "Couldn't reach DeepSeek; this is the last known balance") : String(localized: "Couldn't reach DeepSeek")
        case nil, "": ""
        default: kept ? String(localized: "Couldn't read the balance; this is the last known amount") : String(localized: "Couldn't read the balance")
        }
    }

    /// The semantic dot colour of an account's current-use line, matching the web popover's green / amber / grey dots.
    public enum UseTone: Equatable, Sendable { case active, cooling, standby }

    /// One account's current-use status line (#34632): its tone (for the dot) and the plain-language text.
    public struct UseLine: Equatable, Sendable {
        public var tone: UseTone
        public var text: String

        public init(tone: UseTone, text: String) {
            self.tone = tone
            self.text = text
        }
    }

    /// The one line under an Antigravity account saying how it is used now (#34632), matching the web and Android
    /// wording: where it works, that its used-up quota is cooling down, or that it stands by. `accountsWithUse`
    /// is how many accounts in the same provider card carry a `use`, so a lone standby account stays quiet.
    /// An unknown state, an active row without a machine name, or a cooling row without a recovery time says nothing.
    public static func accountUseLine(_ use: UsageAccountUse?, accountsWithUse: Int, now: Date = .now,
                                      calendar: Calendar = .current) -> UseLine? {
        guard let use else { return nil }
        let reset: String? = {
            guard let at = use.coolingUntil else { return nil }
            let label = resetLabel(at, now: now, calendar: calendar)
            return label.isEmpty ? nil : label
        }()
        switch use.state {
        case .active:
            let machines = use.activeOn
                .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
                .filter { !$0.isEmpty }
                .joined(separator: ", ")
            guard !machines.isEmpty else { return nil }
            if let reset {
                return UseLine(tone: .active, text: String(localized: "In use on \(machines) · quota used up · \(reset)"))
            }
            return UseLine(tone: .active, text: String(localized: "In use on \(machines)"))
        case .cooling:
            guard let reset else { return nil }
            return UseLine(tone: .cooling, text: String(localized: "Quota used up · \(reset)"))
        case .standby:
            guard accountsWithUse > 1 else { return nil }
            return UseLine(tone: .standby, text: String(localized: "Standby"))
        case .unknown:
            // A state this build does not know says nothing rather than guessing.
            return nil
        }
    }

    /// The accounts the bars are drawn for: the first `n` with a window, `sortedByTightest`. A balance is no bar.
    public static func top(_ accounts: [UsageAccount], n: Int = 2) -> [UsageAccount] {
        Array(sortedByTightest(accounts.filter { !$0.isBalance && !$0.windows.isEmpty }).prefix(n))
    }

    public static func isWarn(_ percent: Double) -> Bool { percent >= warnPercent }

    /// "86%".
    public static func percentText(_ p: Double) -> String { "\(Int(p.rounded()))%" }

    /// 0…1 for a bar.
    public static func fraction(_ p: Double) -> Double { min(100, max(0, p)) / 100 }
}
