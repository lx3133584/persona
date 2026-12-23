import Foundation
import Testing
@testable import Persona

/// The Quota Board widget (docs/apple/home-widgets.md「Quota Board」): which accounts it shows, under which names, and what
/// each one says. The answers have the shape `GET /api/v1/usage/windows` gives (docs/server/usage-windows.md).
struct QuotaBoardTests {
    private static let now = Date(timeIntervalSince1970: 1_800_000_000)
    private static func at(_ hours: Double) -> Double { now.timeIntervalSince1970 + hours * 3600 }

    // MARK: - What one account says

    private func face(week: Int?, resetsIn hours: Double = 72, five: QuotaFiveHour = .unlimited, old: Bool = false, oldAt: Double? = nil) -> QuotaFace {
        QuotaFace.of(QuotaSeat(maker: .claude, name: "Pro", week: week.map { Self.window($0, resetsIn: hours) }, fiveHour: five, old: old, oldAt: oldAt), at: Self.now)
    }

    private static func window(_ left: Int, resetsIn hours: Double) -> QuotaWindow { QuotaWindow(left: left, readAt: at(-1), resetsAt: at(hours), endsAt: at(hours)) }
    private func five(_ left: Int, resetsIn hours: Double = 2) -> QuotaFiveHour { .metered(Self.window(left, resetsIn: hours)) }
    private func date(_ hours: Double) -> Date { Date(timeIntervalSince1970: Self.at(hours)) }

    @Test func theWeekAndTheFiveHourWindowAreJudgedApart() {
        // (week, five hours) → level of the week, the line, whether the 5-hour window has stopped the account.
        #expect(face(week: 60, five: five(80)).line == .fiveHourLeft(80))
        #expect(face(week: 60, five: five(6)).line == .fiveHourLow(6))
        #expect(face(week: 60, five: five(6)).level == .ok, "a low 5-hour window does not make the week low")
        #expect(face(week: 8, five: five(80)).line == .weekResets(date(72)))
        #expect(face(week: 8, five: five(80)).level == .low)
        #expect(face(week: 8, five: five(6)).line == .fiveHourLow(6), "both low: the 5-hour one stops the owner first")
        #expect(face(week: 60, five: five(0)).line == .fiveHourBack(date(2)))
        #expect(face(week: 60, five: five(0)).percent == 60, "what is left of the week stays readable")
        #expect(face(week: 8, five: five(0)).level == .low)
        #expect(face(week: 0, five: five(0)).line == .weekBack(date(72)), "both used up: the week comes back later")
        #expect(face(week: 0, five: five(80)).level == .out)
        #expect(!face(week: 0, five: five(0)).blocked)
        #expect(face(week: 60, five: five(0)).blocked)
    }

    /// Nothing known of the week must not hide a 5-hour window that is still used up.
    @Test(arguments: ["no week", "week just over", "week over an hour ago", "old reading"])
    func aStoppedAccountIsSaidWhateverTheWeekSays(_ week: String) {
        let face = switch week {
        case "no week": face(week: nil, five: five(0, resetsIn: 1))
        case "week just over": face(week: 73, resetsIn: 0, five: five(0, resetsIn: 1))
        case "week over an hour ago": face(week: 73, resetsIn: -1, five: five(0, resetsIn: 1))
        default: face(week: 73, five: five(0, resetsIn: 1), old: true)
        }
        #expect(face.blocked && face.line == .fiveHourBack(date(1)))
        #expect(face.percent == (week == "old reading" ? 73 : nil), "no number for the week is not 0 %")
        #expect(face.level == (week == "old reading" ? .ok : .unknown))
        #expect(!face.calm)
    }

    /// The other way round: the stop ends when the window does, and only then.
    @Test func aStopEndsWithItsWindow() {
        #expect(face(week: nil, five: five(0, resetsIn: 0.01)).blocked)
        #expect(!face(week: nil, five: five(0, resetsIn: 0)).blocked)
        #expect(face(week: nil, five: five(0, resetsIn: 0)).line == .noData)
        #expect(!face(week: 73, five: five(80), old: true).blocked)
        #expect(!face(week: nil, five: five(80)).blocked)
        let read = face(week: 65, five: five(90))
        #expect(!read.blocked && read.calm && read.line == .fiveHourLeft(90), "a new reading of the new window clears it")
    }

    @Test func anAccountWithOnlyAFiveHourWindowSaysWhatIsLeftOfIt() {
        #expect(face(week: nil, five: five(6)).line == .fiveHourLow(6))
        #expect(face(week: nil, five: five(80)).line == .fiveHourLeft(80))
        #expect(face(week: nil, five: five(80)).percent == nil && !face(week: nil, five: five(80)).calm)
        #expect(face(week: nil, five: .unlimited).line == .noData, "no limit on five hours says nothing about the week")
    }

    @Test func aUsedUpWeekStaysUsedUpHoweverOldTheReading() {
        let face = face(week: 0, old: true)
        #expect(face.percent == 0 && face.level == .out && face.isOld)
        #expect(face.line == .weekBack(date(72)), "when it comes back is what the owner needs")
    }

    @Test func lowStartsBelowTwentyPercent() {
        #expect(face(week: 20).level == .ok)
        #expect(face(week: 19).level == .low)
        #expect(face(week: 1).level == .low)
        #expect(face(week: 0).level == .out)
        #expect(face(week: 60, five: five(20)).line == .fiveHourLeft(20))
        #expect(face(week: 60, five: five(19)).line == .fiveHourLow(19))
    }

    @Test func noDataAndNoLimitAreNotTheSame() {
        let unlimited = face(week: 60, five: .unlimited)
        let unknown = face(week: 60, five: .unknown)
        #expect(unlimited.line == .fiveHourUnlimited)
        #expect(unknown.line == .fiveHourUnknown)
        #expect(unlimited.calm && !unknown.calm, "a missing number is said on the widget; no limit needs no words")
        let noWeek = face(week: nil)
        #expect(noWeek.percent == nil && noWeek.level == .unknown && noWeek.line == .noData)
        #expect(!noWeek.isOld)
    }

    @Test func anOldReadingKeepsItsNumberOnlyUntilItsWeekEnds() {
        let old = face(week: 40, old: true)
        #expect(old.percent == 40 && old.dimmed && old.line == .old(date(-1)))
        #expect(old.hasOldTag && !face(week: 100, old: true).hasOldTag, "beside 100 % there is no room: the line under it says it")
        let over = face(week: 40, resetsIn: -1, old: true)
        #expect(over.percent == nil && over.level == .unknown && over.line == .old(date(-1)))
        // The week ended after a reading nobody marked: its number is over all the same.
        #expect(face(week: 0, resetsIn: -1).percent == nil)
        #expect(face(week: 40, oldAt: Self.at(1)).dimmed == false)
        #expect(face(week: 40, oldAt: Self.at(0)).dimmed)
    }

    @Test(arguments: [0, -0.1]) func aFiveHourWindowThatStartedOverIsNeitherUsedUpNorFine(_ hours: Double) {
        let face = face(week: 65, five: five(0, resetsIn: hours))
        #expect(!face.blocked && face.percent == 65 && face.level == .ok)
        #expect(face.line == .fiveHourUnknown && !face.calm, "nobody has read the new window yet")
    }

    @Test func theBoardAlwaysHasSixPlaces() {
        let empty = QuotaBoard(readAt: Self.at(0), seats: [])
        #expect(QuotaMaker.allCases.map { empty.faces($0, at: Self.now).count } == [1, 2, 3])
        #expect(empty.faces(.google, at: Self.now).allSatisfy { $0 == .missing })
    }

    @Test func theBoardTurnsOldByItself() {
        var board = QuotaBoard(readAt: Self.at(0), seats: [])
        #expect(!board.isOld(at: date(0.9)))
        #expect(board.isOld(at: date(1)))
        board.triedAt = Self.at(0.5)
        #expect(board.isOld(at: Self.now), "a failed refresh says so at once")
    }

    @Test func itRedrawsWhenAWindowStartsOver() {
        let seat = QuotaSeat(maker: .gpt, name: "Pro", week: Self.window(5, resetsIn: 5), fiveHour: five(0, resetsIn: 0.5), oldAt: Self.at(3))
        let board = QuotaBoard(readAt: Self.at(0), seats: [seat])
        #expect(board.changes(after: Self.now) == [date(0.5), date(1), date(3), date(5)])
        #expect(board.changes(after: date(4)) == [date(5)])
    }

    // MARK: - Names

    private func names(_ sources: [(String?, String)]) -> [String] { QuotaNames.short(sources.map { .init(plan: $0.0, account: $0.1) }) }

    @Test func aPlanNamesTheAccountWhenNoOtherHasIt() {
        #expect(names([("Ultra", "alice"), ("Pro", "bob"), ("Plus", "carol")]) == ["Ultra", "Pro", "Plus"])
        #expect(names([("Ultra", "alice"), ("Pro", "bob"), ("Pro", "carol")]) == ["Ultra", "bob", "carol"])
        #expect(names([(nil, "alice"), ("", "bob")]) == ["alice", "bob"])
    }

    @Test(arguments: [
        [("Pro", "household.first"), ("Pro", "household.second"), ("Pro", "household.third")],
        [("Pro", "wwwwwwwwwwww1"), ("Pro", "wwwwwwwwwwww2"), ("Pro", "WWWWWWWWWWWW3")],
        [("Pro", "same@example.com"), ("Pro", "same@example.org"), ("Pro", "SAME@example.net")],
        [("Pro", ""), ("Pro", ""), ("Pro", "")],
        [(nil, ""), (nil, ""), (nil, "")],
        [("Ultra", "x"), ("Pro", "ultra"), ("Pro", "Ultra 1")],
        [("Pro", "househol 1"), ("Pro", "householders"), ("Pro", "householder")],
        [("Pro", "谷歌三号备用账号"), ("Pro", "谷歌三号备用"), ("Pro", "谷歌三号")],
        [("Pro", "@"), ("Pro", "..."), ("Pro", "_-_")],
    ] as [[(String?, String)]])
    func threeNamesAreNeverAlike(_ sources: [(String?, String)]) {
        let short = names(sources)
        #expect(Set(short.map { $0.lowercased() }).count == sources.count, "\(short)")
        #expect(short.allSatisfy { !$0.isEmpty && !$0.contains("@") && $0.count <= QuotaNames.longest }, "\(short)")
    }

    @Test func aNameIsCutByItsWidth() {
        #expect(QuotaNames.clip("illustrious") == "illustri")
        #expect(QuotaNames.clip("mwmwmwmw") == "mwmw")
        #expect(QuotaNames.clip("谷歌三号备用") == "谷歌三号")
        #expect(QuotaNames.clip("first.last") == "first.la")
        #expect(QuotaNames.clip("seventh.") == "seventh", "no loose dot at the cut")
    }

    // MARK: - The hub's answer

    private func board(_ accounts: String) throws -> QuotaBoard {
        QuotaFeed.board(try JSONDecoder().decode(QuotaFeed.Answer.self, from: Data(#"{"accounts":[\#(accounts)],"checked_at":"2027-01-15T08:00:00Z","can_refresh":true}"#.utf8)),
                        pairing: UUID(), at: Self.now)
    }

    /// One gateway account the way the hub writes it.
    private func account(_ provider: String, _ name: String, plan: String, board: String = "", windows: String) -> String {
        #"{"id":"\#(name)","provider":"\#(provider)","name":"\#(provider)","plan":"\#(plan)","account_label":"\#(name)","windows":[\#(windows)],"sampled_at":"2027-01-15T07:55:00Z","#
            + #""board":{"email_prefix":"\#(name)","plan_family":"\#(plan)","seat_state":"active"\#(board)}}"#
    }

    private func window(_ role: String, left: String, pool: String = "account", resets: Double = 72, more: String = "") -> String {
        let minutes = role == "five_hour" ? 300 : 10_080
        return #"{"label":"w","window_minutes":\#(minutes),"used_percent":50,"board":{"role":"\#(role)","pool_group":"\#(pool)","remaining_pct":\#(left),"#
            + #""checked_at_unix":\#(Int(Self.at(-0.1))),"resets_at_unix":\#(Int(Self.at(resets)))\#(more)}}"#
    }

    @Test func sixAccountsComeOutOfOneAnswer() throws {
        let board = try board([
            account("claude", "alpha", plan: "ultra", board: #","five_hour_policy":"unlimited""#, windows: window("weekly", left: "60") + "," + window("weekly_fable", left: "3", pool: "fable")),
            account("claude", "beta", plan: "pro", board: #","five_hour_policy":"metered""#, windows: window("five_hour", left: "86") + "," + window("weekly", left: "40")),
            account("codex", "zoe", plan: "pro", board: #","five_hour_policy":"unlimited""#, windows: window("weekly", left: "55")),
            account("antigravity", "gina", plan: "ultra", windows: window("five_hour", left: "9", pool: "partner") + "," + window("weekly", left: "7", pool: "partner")
                    + "," + window("five_hour", left: "100", pool: "primary") + "," + window("weekly", left: "80", pool: "primary")),
            account("agy", "gus", plan: "pro", windows: window("weekly", left: "65", pool: "primary")),
            account("antigravity", "guy", plan: "pro", windows: window("weekly", left: "0", pool: "primary")),
        ].joined(separator: ","))
        #expect(board.seats.map(\.name) == ["Pro", "Ultra", "Pro", "Ultra", "gus", "guy"])
        #expect(board.seats.map { $0.week?.left } == [55, 60, 40, 80, 65, 0], "the week is the account's own, not Fable's or the other makers'")
        #expect(board.seats[0].fiveHour == .unlimited && board.seats[1].fiveHour == .unlimited)
        #expect(QuotaFace.of(board.seats[2], at: Self.now).line == .fiveHourLeft(86))
        #expect(board.seats[4].fiveHour == .unknown)
    }

    @Test func onlyAnEmptyAllowanceReadsAsUsedUp() throws {
        let g = { (left: String, more: String) in self.account("antigravity", "g", plan: "pro", windows: self.window("weekly", left: left, pool: "primary", more: more)) }
        #expect(try board(g("0", #","remaining_fraction":0.004"#)).seats[0].week?.left == 1)
        #expect(try board(g("0", #","remaining_fraction":0.0004"#)).seats[0].week?.left == 1)
        #expect(try board(g("0", #","remaining_fraction":0"#)).seats[0].week?.left == 0)
        #expect(try board(g("0", "")).seats[0].week?.left == 0)
        #expect(try board(g("100", "")).seats[0].week?.left == 100)
        #expect(try board(g("140", "")).seats[0].week?.left == 100)
        #expect(try board(g("-3", "")).seats[0].week?.left == 0)
    }

    @Test func aWindowWithoutANumberIsNoData() throws {
        let bare = #"{"label":"7d","window_minutes":10080,"board":{"role":"weekly","pool_group":"account"}}"#
        let seat = try board(account("claude", "alpha", plan: "pro", windows: bare)).seats[0]
        #expect(seat.week == nil, "neither 0 % nor 100 %")
        #expect(seat.fiveHour == .unknown)
        #expect(try board(account("claude", "alpha", plan: "pro", windows: "")).seats[0].week == nil)
    }

    private func face(_ account: String) throws -> QuotaFace { QuotaFace.of(try board(account).seats[0], at: Self.now) }

    /// A window whose end the source did not say runs at most its own length after it was read itself, not after the other one was.
    @Test func aWindowWithoutAnEndIsNotUsedUpForever() throws {
        func said(_ role: String, _ left: Int, read hours: Double?) -> String {
            let read = hours.map { #","checked_at_unix":\#(Int(Self.at(-$0)))"# } ?? ""
            return #"{"window_minutes":\#(role == "weekly" ? 10_080 : 300),"board":{"role":"\#(role)","pool_group":"account","remaining_pct":\#(left)\#(read)}}"#
        }
        func seat(week: Double?, five: Double?) throws -> QuotaSeat {
            try board(#"{"id":"a","provider":"claude","name":"a","windows":[\#(said("weekly", 60, read: week)),\#(said("five_hour", 0, read: five))]}"#).seats[0]
        }
        func face(week: Double?, five: Double?, at hours: Double = 0) throws -> QuotaFace { QuotaFace.of(try seat(week: week, five: five), at: date(hours)) }
        #expect(try face(week: 4.9, five: 4.9).line == .fiveHourBack(nil))
        #expect(try face(week: 5, five: 5).line == .fiveHourUnknown)
        #expect(try face(week: 18, five: 0.5).line == .fiveHourBack(nil), "the week was read long before: that says nothing about the 5 hours")
        #expect(try face(week: 18, five: 0.5, at: 4.5).line == .fiveHourUnknown)
        #expect(try face(week: 0, five: 5.1).line == .fiveHourUnknown, "nor does a week that was just read")
        #expect(try face(week: 7 * 24, five: 0.5).percent == nil && face(week: 7 * 24 - 1, five: 6).percent == 60)
        // The hub's word that a window is over counts, also on a phone whose clock is behind.
        #expect(try self.face(account("claude", "a", plan: "pro", windows: window("five_hour", left: "0", resets: 2, more: #","expired":true"#) + "," + window("weekly", left: "60"))).line == .fiveHourUnknown)
        // Nobody said when it was read either: the answer it came with is the latest it can be from.
        #expect(try face(week: 1, five: nil, at: 4.9).blocked && !face(week: 1, five: nil, at: 5).blocked)
        let drawn = QuotaBoard(readAt: Self.at(0), seats: [try seat(week: 18, five: 0.5)])
        #expect(drawn.changes(after: Self.now).contains(date(4.5)), "and it redraws at that moment")
    }

    /// Google's own feed says "cooling" when every number rounds down to 0 (`allWindowsZeroRemaining` in the hub).
    @Test func aSliverThatRoundsDownToNothingIsNotARest() throws {
        func google(_ week: String, _ five: String, more: String = "", fiveMore: String = "") throws -> QuotaFace {
            func left(_ exact: String) -> (String, String) { exact.hasPrefix("0") ? ("0", #","remaining_fraction":\#(exact)"#) : (exact, "") }
            return try face(account("antigravity", "g", plan: "pro", windows: window("five_hour", left: left(five).0, pool: "primary", resets: 2, more: left(five).1 + fiveMore)
                    + "," + window("weekly", left: left(week).0, pool: "primary", more: left(week).1))
                .replacingOccurrences(of: #""seat_state":"active""#, with: #""seat_state":"cooling""#).replacingOccurrences(of: #""plan":"pro","account"#, with: more + #""plan":"pro","account"#))
        }
        let sliver = try google("0.0004", "0.0004")
        #expect(sliver.percent == 1 && sliver.line == .fiveHourLow(1) && !sliver.frozen, "very little is left, and it can be used")
        #expect(try google("0.0004", "0").line == .fiveHourBack(date(2)))
        #expect(try google("0", "0.0004").line == .weekBack(date(72)))
        #expect(try google("0", "0").line == .weekBack(date(72)))
        // A rest that has a reason of its own stays one.
        #expect(try google("0.0004", "0.0004", more: #""use":{"state":"cooling","cooling_until":"\#(date(1).ISO8601Format())"},"#).line == .paused(date(1)))
        #expect(try google("0.0004", "0.0004", fiveMore: #","threshold_breached":true"#).line == .fiveHourBack(date(2)))
        #expect(try google("70", "80").line == .paused(nil), "no number here explains it")
        let plenty = account("antigravity", "g", plan: "pro", windows: window("weekly", left: "70", pool: "primary", more: #","remaining_fraction":0.704"#))
        #expect(try face(plenty.replacingOccurrences(of: #""seat_state":"active""#, with: #""seat_state":"cooling""#)).line == .paused(nil))
    }

    /// The gateway's own word for a stopped account (`seat_state`, docs/server/usage-windows.md) counts when the numbers alone look fine:
    /// it stops short of 0 % at the owner's line, and it lets an account rest without any window being used up.
    @Test func anAccountTheGatewayStoppedNeverLooksFine() throws {
        func claude(_ state: String, five: String = "", fiveLeft: String = "8", week: String = "40", until: Double? = nil) throws -> QuotaFace {
            let use = until.map { #""use":{"state":"cooling","cooling_until":"\#(date($0).ISO8601Format())"},"# } ?? ""
            return try face(account("claude", "alpha", plan: "pro", windows: window("five_hour", left: fiveLeft, resets: 2, more: five) + "," + window("weekly", left: week))
                .replacingOccurrences(of: #""seat_state":"active""#, with: #""seat_state":"\#(state)""#).replacingOccurrences(of: #""plan":"pro","account"#, with: use + #""plan":"pro","account"#))
        }
        #expect(try claude("active").line == .fiveHourLow(8), "8 % left and still in use: low, not stopped")
        #expect(try claude("five_exhausted").line == .fiveHourBack(date(2)))
        #expect(try claude("active", five: #","threshold_breached":true"#).line == .fiveHourBack(date(2)))
        let week = try claude("week_exhausted", fiveLeft: "90", week: "2")
        #expect(week.line == .weekBack(date(72)) && week.percent == 2 && week.level == .low, "the number stays the real one")
        #expect(try claude("cooling", fiveLeft: "90").calm == false)
        #expect(try claude("cooling", fiveLeft: "0").line == .fiveHourBack(date(2)), "a window that explains it says more")
        #expect(try claude("down", fiveLeft: "90").calm == false)
        #expect(try claude("active", fiveLeft: "90").calm)
    }

    @Test func theGatewaysReasonIsSaidWhenNoWindowExplainsIt() throws {
        func claude(_ state: String, until: Double? = nil, more: String = "", left: String = "90") throws -> QuotaFace {
            let use = until.map { #""use":{"state":"cooling","cooling_until":"\#(date($0).ISO8601Format())"},"# } ?? ""
            return try face(account("claude", "alpha", plan: "pro", windows: window("five_hour", left: left, resets: 2) + "," + window("weekly", left: "40"))
                .replacingOccurrences(of: #""seat_state":"active""#, with: #""seat_state":"\#(state)""#)
                .replacingOccurrences(of: #""plan":"pro","account"#, with: more + use + #""plan":"pro","account"#))
        }
        #expect(try claude("cooling").line == .paused(nil))
        #expect(try claude("cooling", until: 3).line == .paused(date(3)))
        #expect(try claude("cooling", until: 3).frozen && claude("cooling", until: 3).percent == 40)
        #expect(try claude("cooling", until: -1).calm, "the rest is over")
        #expect(try claude("cooling", more: #""stale":true,"#).line == .old(date(-0.1)), "an old word without an end stops nobody")
        #expect(try claude("cooling", until: 3, more: #""stale":true,"#).line == .paused(date(3)))
        let off = try claude("down")
        #expect(off.line == .off && off.percent == 40 && off.isOld)
        // Exhausted by the gateway's word alone: no number is made up for it.
        let bare = try face(account("claude", "alpha", plan: "pro", windows: window("weekly", left: "40"))
            .replacingOccurrences(of: #""seat_state":"active""#, with: #""seat_state":"five_exhausted""#))
        #expect(bare.line == .paused(nil) && bare.percent == 40)
        // Google's own feed calls an account "down" when only the reading failed.
        let google = account("antigravity", "g", plan: "pro", windows: window("weekly", left: "70", pool: "primary"))
            .replacingOccurrences(of: #""seat_state":"active""#, with: #""seat_state":"down""#)
        #expect(try face(google.replacingOccurrences(of: #""plan":"pro","account"#, with: #""stale":true,"plan":"pro","account"#)).line == .old(date(-0.1)))
        #expect(try face(google).line == .off)
        // An account a computer signs in to itself has only `use`.
        let local = #"{"id":"l","provider":"antigravity","name":"Antigravity","use":{"state":"cooling"},"windows":[{"window_minutes":10080,"used_percent":20,"model":"gemini"}],"sampled_at":"2027-01-15T07:55:00Z"}"#
        #expect(try face(local).line == .paused(nil))
        #expect(try face(local.replacingOccurrences(of: "cooling", with: "standby")).calm == false && face(local.replacingOccurrences(of: "cooling", with: "standby")).line == .fiveHourUnknown)
    }

    @Test func aWindowPastTheOwnersLineIsStopped() throws {
        let row = #"{"id":"l","provider":"claude","name":"Claude","windows":[{"window_minutes":300,"used_percent":85,"protect_percent":85},{"window_minutes":10080,"used_percent":30,"protect_percent":85}]}"#
        #expect(try face(row).blocked && face(row).percent == 70)
        #expect(try face(row.replacingOccurrences(of: #""used_percent":85"#, with: #""used_percent":84"#)).line == .fiveHourLow(16))
    }

    /// What the parts ask before they draw: words where the week has no number, ice while the account is stopped.
    @Test func aMissingWeekIsSaidInWordsBesideWhatIsKnown() {
        for face in [face(week: nil, five: five(0)), face(week: 73, resetsIn: -1, five: five(6)), face(week: nil, five: five(80))] {
            #expect(face.needsWeekWords)
        }
        for face in [face(week: nil), face(week: 73, resetsIn: -1), face(week: 0, five: five(0)), face(week: 60, five: five(0))] {
            #expect(!face.needsWeekWords)
        }
        #expect(face(week: nil, five: five(80), old: true).isLineOld && !face(week: nil, five: five(80)).isLineOld)
        #expect(face(week: nil, five: five(0)).frozen && !face(week: 0, five: five(0)).frozen)
        #expect(QuotaWords.stoppedSince(face(week: nil, five: five(80), old: true), at: Self.now) == nil, "nothing stopped it: its one line says it is old")
    }

    @Test func newNamesKeepClearOfTheOnesOnTheBoard() {
        let sources = [QuotaNames.Source(plan: "Pro", account: "carol"), .init(plan: nil, account: "bob")]
        #expect(QuotaNames.short(sources) == ["Pro", "bob"])
        #expect(QuotaNames.short(sources, besides: ["Pro", "Bob"]) == ["Pro 1", "bob 1"])
    }

    /// "Unlimited" is what the hub says of a plan when it has no 5-hour reading; a reading that is there outranks it.
    @Test func aUsedUpWindowOutranksNoLimit() throws {
        let policy = #","five_hour_policy":"unlimited""#
        #expect(try face(account("claude", "alpha", plan: "ultra", board: policy, windows: window("five_hour", left: "0", resets: 2) + "," + window("weekly", left: "60"))).blocked)
        #expect(try face(account("claude", "alpha", plan: "ultra", board: policy, windows: window("five_hour", left: "0", resets: -1) + "," + window("weekly", left: "60"))).calm)
        #expect(try face(account("claude", "alpha", plan: "ultra", board: policy, windows: window("weekly", left: "60"))).calm)
    }

    @Test func aGatewaysRowsWinOverAComputersOwnSamples() throws {
        let local = #"{"id":"l","provider":"codex","name":"Codex Pro","plan":"pro","windows":[{"label":"7d","window_minutes":10080,"used_percent":90}],"sampled_at":"2027-01-15T07:55:00Z"}"#
        #expect(try board(local).seats.map { $0.week?.left } == [10], "alone, the local sample is used")
        let gateway = account("codex", "zoe", plan: "pro", windows: window("weekly", left: "55"))
        #expect(try board(local + "," + gateway).seats.map { $0.week?.left } == [55])
        let ended = #"{"id":"r","provider":"codex","name":"Codex","reading_source":"rollout","stale":true,"windows":[{"label":"7d","window_minutes":10080,"used_percent":1}]}"#
        #expect(try board(ended).seats.isEmpty)
    }

    @Test func aSwitchedOffAccountGivesWayWhenThereAreTooMany() throws {
        let off = account("codex", "aaa", plan: "pro", windows: window("weekly", left: "11")).replacingOccurrences(of: #""seat_state":"active""#, with: #""seat_state":"down""#)
        let on = account("codex", "zoe", plan: "pro", windows: window("weekly", left: "55"))
        #expect(try board(off + "," + on).seats.map { $0.week?.left } == [55])
        let alone = try board(off).seats
        #expect(alone.count == 1 && alone[0].old)
    }

    @Test func aFailedReadAtTheSourceIsOld() throws {
        let fresh = account("antigravity", "g", plan: "pro", windows: window("weekly", left: "70", pool: "primary"))
        #expect(try board(fresh).seats[0].old == false)
        #expect(try board(account("antigravity", "g", plan: "pro", board: #","is_stale":true"#, windows: window("weekly", left: "70", pool: "primary"))).seats[0].old)
        #expect(try board(fresh.replacingOccurrences(of: #""plan":"pro""#, with: #""plan":"pro","problem":"unreachable""#)).seats[0].old)
        #expect(try board(fresh.replacingOccurrences(of: #""plan":"pro""#, with: #""plan":"pro","stale":true"#)).seats[0].old)
        let later = try board(fresh.replacingOccurrences(of: #""plan":"pro""#, with: #""plan":"pro","stale_at":"2027-01-15T09:00:00Z""#)).seats[0]
        #expect(!later.isOld(at: Self.now) && later.isOld(at: date(2)))
    }

    @Test func otherJSONIsNotAnEmptyAnswer() throws {
        #expect(throws: DecodingError.self) { try JSONDecoder().decode(QuotaFeed.Answer.self, from: Data(#"{"message":"sign in"}"#.utf8)) }
        #expect(try JSONDecoder().decode(QuotaFeed.Answer.self, from: Data(#"{"accounts":null}"#.utf8)).accounts.isEmpty)
    }

    @Test func whatIsKeptNamesNoAccount() throws {
        let board = try board(account("claude", "someone@example.com", plan: "pro", windows: window("weekly", left: "60"))
                              + "," + account("claude", "someone.else@example.com", plan: "pro", windows: window("weekly", left: "50")))
        let kept = String(decoding: try JSONEncoder().encode(board), as: UTF8.self)
        #expect(!kept.contains("@") && !kept.contains("example"))
    }
}
