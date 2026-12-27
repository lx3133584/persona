import Foundation

// What a gateway's quota board says of an account beside its windows (docs/server/usage-windows.md). The hub
// decides it; the rules here only choose the words, as the web's lib/usage-board-view.ts does.
// spec/fixtures/usage-windows/seats.json holds the cases both replay, with the ones of `UsageAccountUse`.

/// An account on a gateway's quota board: the gateway's latest snapshot of it, kept with its age until the gateway drops it.
/// Every field but the age is nil or empty when the hub does not say, or says a word this app does not know.
public nonisolated struct UsageBoardSeat: Decodable, Hashable, Sendable {
    public nonisolated enum State: String, Hashable, Sendable {
        case active, cooling, down
        case fiveExhausted = "five_exhausted", weekExhausted = "week_exhausted"
    }

    /// Why a window is not there: the plan has none, or the board did not report it.
    public nonisolated enum Missing: String, Hashable, Sendable { case none, unreported }

    public var isStale: Bool
    public var state: State?
    /// The resets of its windows it has left to spend; nil for none.
    public var resetCredits: Int?
    public var fiveHourUnlimited: Bool
    public var weeklyMissing: Missing?
    public var fableMissing: Missing?
    /// The computers it is picked on.
    public var selectedOn: [String]

    public init(isStale: Bool = false, state: State? = nil, resetCredits: Int? = nil, fiveHourUnlimited: Bool = false,
                weeklyMissing: Missing? = nil, fableMissing: Missing? = nil, selectedOn: [String] = []) {
        self.isStale = isStale
        self.state = state
        self.resetCredits = resetCredits
        self.fiveHourUnlimited = fiveHourUnlimited
        self.weeklyMissing = weeklyMissing
        self.fableMissing = fableMissing
        self.selectedOn = selectedOn
    }

    enum CodingKeys: String, CodingKey {
        case isStale = "is_stale", state = "seat_state", resetCredits = "reset_credits", fiveHourPolicy = "five_hour_policy"
        case weeklyMissing = "weekly_missing_reason", fableMissing = "fable_missing_reason", selectedOn = "selected_on"
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        func word(_ key: CodingKeys) -> String? { try? c.decodeIfPresent(String.self, forKey: key) }
        isStale = (try? c.decodeIfPresent(Bool.self, forKey: .isStale)) ?? false
        state = word(.state).flatMap(State.init)
        let credits = (try? c.decodeIfPresent(Double.self, forKey: .resetCredits)) ?? 0
        resetCredits = credits > 0 ? Int(exactly: credits.rounded()) : nil
        fiveHourUnlimited = word(.fiveHourPolicy) == "unlimited"
        weeklyMissing = word(.weeklyMissing).flatMap(Missing.init)
        fableMissing = word(.fableMissing).flatMap(Missing.init)
        selectedOn = ((try? c.decodeIfPresent([String].self, forKey: .selectedOn)) ?? [])
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }.filter { !$0.isEmpty }
    }
}

/// Which of its account's windows one is, as the quota board names it; empty from an older hub.
public nonisolated struct UsageBoardWindow: Decodable, Hashable, Sendable {
    public var role: String
    public var poolGroup: String

    enum CodingKeys: String, CodingKey { case role, poolGroup = "pool_group" }

    public init(role: String = "", poolGroup: String = "") {
        self.role = role
        self.poolGroup = poolGroup
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        role = (try? c.decodeIfPresent(String.self, forKey: .role)) ?? ""
        poolGroup = (try? c.decodeIfPresent(String.self, forKey: .poolGroup)) ?? ""
    }
}

extension UsageWindows {
    /// The computers a board's Antigravity seat is picked on, unless `use` names the ones it works on already; "" for none.
    public static func selectedOn(_ a: UsageAccount, use: UseLine?) -> String {
        guard canonicalProvider(a.provider) == "antigravity", use == nil || a.use?.activeOn.isEmpty != false,
              let names = a.board?.selectedOn, !names.isEmpty else { return "" }
        return String(localized: "Active on \(names.joined(separator: " · "))")
    }

    public static func seatLabel(_ state: UsageBoardSeat.State) -> String {
        switch state {
        case .active: String(localized: "Available [Usage Seat]")
        case .cooling: String(localized: "Cooling [Usage Seat]")
        case .fiveExhausted: String(localized: "5h exhausted")
        case .weekExhausted: String(localized: "Weekly exhausted")
        case .down: String(localized: "Unavailable [Usage Seat]")
        }
    }

    public static func resetCreditsLabel(_ credits: Int) -> String { String(localized: "\(credits) reset credits") }

    /// A row in the place of a window the board says the account does not have: the window's name, and why.
    public nonisolated struct MissingWindow: Hashable, Sendable {
        public var label: String
        public var text: String

        public init(label: String, text: String) {
            self.label = label
            self.text = text
        }
    }

    /// The rows for the windows an account's board says are not there: 5h without a limit, 7d not reported, and Fable's,
    /// not in the plan or not reported. None for a window that came all the same.
    public static func missingWindows(_ a: UsageAccount) -> [MissingWindow] {
        guard let seat = a.board else { return [] }
        var out: [MissingWindow] = []
        if seat.fiveHourUnlimited, !a.windows.contains(where: isFiveHour) {
            out.append(.init(label: "5h", text: String(localized: "5h unlimited")))
        }
        if seat.weeklyMissing == .unreported, !a.windows.contains(where: isWeekly) {
            out.append(.init(label: "7d", text: String(localized: "Unreported [Usage Seat]")))
        }
        if let why = seat.fableMissing, !a.windows.contains(where: isFable) {
            out.append(.init(label: "Fable", text: why == .none ? String(localized: "Not included [Usage Seat]") : String(localized: "Unreported [Usage Seat]")))
        }
        return out
    }

    private static func isFiveHour(_ w: UsageWindow) -> Bool {
        if let role = w.board?.role, !role.isEmpty { return role == "five_hour" }
        return w.model == nil && minutes(w) == 300
    }

    private static func isWeekly(_ w: UsageWindow) -> Bool {
        if let role = w.board?.role, !role.isEmpty { return role == "weekly" }
        return w.model == nil && minutes(w) == 10080
    }

    private static func isFable(_ w: UsageWindow) -> Bool {
        w.board?.role == "weekly_fable" || w.board?.poolGroup == "fable" || w.model?.lowercased().contains("fable") == true
    }
}
