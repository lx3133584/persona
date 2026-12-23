import Foundation
import Testing
import WidgetKit
@testable import Persona

/// How the Quota Board widget refreshes itself (docs/apple/home-widgets.md「Quota Board」): no push and no app running,
/// and a refresh that fails never passes the numbers from before off as new.
struct QuotaRefreshTests {
    private static let now = Date(timeIntervalSince1970: 1_800_000_000)

    /// The two stores of the App Group, on disk and with the lock they have there.
    private struct Fixture {
        let store: QuotaBoardStore
        let pairing: ExtensionSurfaceStore
        let groups = ["one": Fixture.group("https://hub.example.com", UUID())]

        init() {
            let root = FileManager.default.temporaryDirectory.appending(path: "quota-" + UUID().uuidString)
            store = QuotaBoardStore(root: root.appending(path: "Widgets"))
            pairing = ExtensionSurfaceStore(root: root.appending(path: "ExtensionSurfaces"))
            pair(groups)
        }

        /// What the app does when a hub is paired, changed or removed.
        func pair(_ groups: [String: ExtensionSurfaceGroup]) {
            do { try pairing.transaction { $0.groups = groups } } catch { Issue.record(error) }
        }

        static func group(_ url: String, _ pairing: UUID) -> ExtensionSurfaceGroup {
            ExtensionSurfaceGroup(credential: ExtensionSurfaceCredential(url: URL(string: url)!, token: "test", name: "Hub"), generation: pairing)
        }

        func run(at now: Date, _ transport: @escaping ExtensionSurfaceClient.Transport) async -> QuotaEntry {
            await QuotaRefresh.run(pairing: pairing, store: store, now: now, transport: transport)
        }

        /// What the widget shows with no refresh.
        func kept(at now: Date) -> QuotaEntry { QuotaRefresh.kept(pairing: pairing, store: store, now: now) }
    }

    private static func answer(_ body: String, status: Int = 200) -> ExtensionSurfaceClient.Transport {
        { request in (Data(body.utf8), HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: nil, headerFields: nil)!) }
    }

    /// One GPT account whose week has `left` percent and starts over in three days, its 5-hour window in two hours.
    private static func usage(left: Int) -> String {
        let reset = Int(now.timeIntervalSince1970)
        return """
        {"accounts":[{"id":"codex-1","provider":"codex","name":"work","plan":"pro","sampled_at":"\(now.ISO8601Format())","windows":[
          {"window_minutes":10080,"used_percent":\(100 - left),"resets_at":"\(Date(timeIntervalSince1970: Double(reset + 259_200)).ISO8601Format())"},
          {"window_minutes":300,"used_percent":10,"resets_at":"\(Date(timeIntervalSince1970: Double(reset + 7_200)).ISO8601Format())"}]}]}
        """
    }

    private func percent(_ entry: QuotaEntry) -> Int? { entry.board?.faces(.gpt, at: entry.date).first?.percent }

    private func nextRefresh(_ entry: QuotaEntry) -> TimeInterval? {
        // `TimelineReloadPolicy` has no public date; equal policies compare equal.
        let policy = QuotaRefresh.timeline(entry).policy
        return [QuotaRefresh.every, QuotaRefresh.retry].first { policy == .after(entry.date.addingTimeInterval($0)) }
    }

    @Test func aRefreshReadsTheHubAndNamesTheNextOne() async throws {
        let fixture = Fixture()
        let entry = await fixture.run(at: Self.now) { request in
            #expect(request.url?.absoluteString == "https://hub.example.com/api/v1/usage/windows")
            #expect(request.httpMethod == "GET", "the widget only reads")
            return try await Self.answer(Self.usage(left: 73))(request)
        }
        #expect(percent(entry) == 73)
        #expect(entry.board?.isOld(at: Self.now) == false)
        #expect(nextRefresh(entry) == QuotaRefresh.every)
        #expect(fixture.store.read()?.seats == entry.board?.seats, "kept for the refresh that fails")
    }

    @Test(arguments: ["offline", "500", "401", "not JSON", "other JSON", "no accounts yet"])
    func aFailedRefreshKeepsTheNumbersAndSaysTheyAreOld(_ failure: String) async throws {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.answer(Self.usage(left: 73)))
        let later = Self.now.addingTimeInterval(QuotaRefresh.every)
        let entry = await fixture.run(at: later) { request in
            switch failure {
            case "offline": throw URLError(.notConnectedToInternet)
            case "500": try await Self.answer(#"{"error":"x"}"#, status: 500)(request)
            case "401": try await Self.answer(#"{"error":"x"}"#, status: 401)(request)
            case "not JSON": try await Self.answer("<html>sign in</html>")(request)
            case "other JSON": try await Self.answer(#"{"ok":true}"#)(request)
            default: try await Self.answer(#"{"accounts":null}"#)(request)
            }
        }
        #expect(percent(entry) == 73, "the last numbers stay")
        #expect(entry.board?.isOld(at: later) == true, "marked as old at once, not after an hour")
        #expect(entry.board?.readAt == Self.now.timeIntervalSince1970, "with the time they are really from")
        #expect(nextRefresh(entry) == QuotaRefresh.retry)
        // The mark belongs to that refresh, not to the numbers: the next one that works takes it away.
        let recovered = await fixture.run(at: later.addingTimeInterval(QuotaRefresh.retry), Self.answer(Self.usage(left: 71)))
        #expect(percent(recovered) == 71 && recovered.board?.refreshFailed == false)
        #expect(nextRefresh(recovered) == QuotaRefresh.every)
    }

    // MARK: - An answer that lacks some of what the last one had

    /// A hub that has just started answers with what it has read so far (docs/server/usage-windows.md): six accounts, then fewer.
    private struct Account {
        var id: String
        var provider: String
        var week: Int? = 50
        var five: Int? = 90
        /// Hours until the 5-hour window starts over; nil: the source does not say.
        var fiveResets: Double? = 3
        var plan = "pro"
        var gateway = true

        func json(at now: Date) -> String {
            let checked = Int(now.timeIntervalSince1970) - 60
            func window(_ role: String, _ minutes: Int, _ left: Int, resets: Double?) -> String {
                #"{"window_minutes":\#(minutes),"used_percent":\#(100 - left)"#
                    + (resets.map { #","resets_at":"\#(QuotaRefreshTests.now.addingTimeInterval($0 * 3600).ISO8601Format())""# } ?? "") + (gateway ? #","board":{"role":"\#(role)","pool_group":"\#(provider == "antigravity" ? "primary" : "account")","remaining_pct":\#(left),"checked_at_unix":\#(checked)}}"# : "}")
            }
            let windows = [five.map { window("five_hour", 300, $0, resets: fiveResets) }, week.map { window("weekly", 10_080, $0, resets: 72) }].compactMap { $0 }
            return #"{"id":"\#(id)","provider":"\#(provider)","name":"\#(id)","account_label":"\#(id)","plan":"\#(plan)","sampled_at":"\#(Date(timeIntervalSince1970: Double(checked)).ISO8601Format())","windows":[\#(windows.joined(separator: ","))]"#
                + (gateway ? #","board":{"email_prefix":"\#(id)","plan_family":"\#(plan)","seat_state":"active","fetched_at_unix":\#(checked)}}"# : "}")
        }
    }

    private static let six = [Account(id: "gpt", provider: "codex", week: 55), Account(id: "ann", provider: "claude", week: 60, plan: "ultra"), Account(id: "bob", provider: "claude", week: 40),
                              Account(id: "gina", provider: "antigravity", week: 80, plan: "ultra"), Account(id: "gus", provider: "antigravity", week: 65), Account(id: "guy", provider: "antigravity", week: 45)]

    private static func accounts(_ accounts: [Account], at now: Date, more: String = "") -> ExtensionSurfaceClient.Transport {
        answer(#"{"accounts":[\#(accounts.map { $0.json(at: now) }.joined(separator: ","))]\#(more)}"#)
    }

    /// Six places: the week's number, and "old" where the board says so.
    private func shown(_ entry: QuotaEntry) -> [String] {
        QuotaMaker.allCases.flatMap { entry.board?.faces($0, at: entry.date) ?? [] }.map { ($0.percent.map { "\($0)" } ?? "-") + ($0.isOld ? " old" : "") }
    }

    private static func later(_ minutes: Double) -> Date { now.addingTimeInterval(minutes * 60) }

    /// One answer every half hour, as the widget gets them with nothing in the way; what each one led to, by the hour.
    private func answers(_ fixture: Fixture, _ accounts: [Account], from: Double = 0.5, through: Double) async -> [Double: QuotaEntry] {
        var entries: [Double: QuotaEntry] = [:]
        for hours in stride(from: from, through: through, by: 0.5) {
            entries[hours] = await fixture.run(at: Self.later(hours * 60), Self.accounts(accounts, at: Self.later(hours * 60)))
        }
        return entries
    }

    @Test func anAccountTheAnswerLacksStaysAndIsOld() async {
        let fixture = Fixture()
        let first = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        #expect(shown(first) == ["55", "60", "40", "80", "65", "45"])
        var gpt = Self.six[0]
        gpt.week = 54
        let partial = await fixture.run(at: Self.later(30), Self.accounts([gpt], at: Self.later(30)))
        #expect(shown(partial) == ["54", "60 old", "40 old", "80 old", "65 old", "45 old"], "the one that came is new, the others are not")
        #expect(partial.board?.faces(.claude, at: partial.date).first?.line == .old(Self.now.addingTimeInterval(-60)), "with the time they were really read")
        #expect(nextRefresh(partial) == QuotaRefresh.retry, "asked again soon")
        #expect(shown(fixture.kept(at: Self.later(31))) == shown(partial), "and kept that way")
        let whole = await fixture.run(at: Self.later(45), Self.accounts(Self.six, at: Self.later(45)))
        #expect(shown(whole) == ["55", "60", "40", "80", "65", "45"])
        #expect(nextRefresh(whole) == QuotaRefresh.every)
        #expect(whole.board?.seats.map(\.name) == first.board?.seats.map(\.name))
    }

    @Test func anAccountInTheMiddleKeepsItsPlaceAndEveryNameStays() async {
        let fixture = Fixture()
        let first = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        let partial = await fixture.run(at: Self.later(30), Self.accounts(Self.six.filter { $0.id != "ann" && $0.id != "gus" }, at: Self.later(30)))
        #expect(shown(partial) == ["55", "60 old", "40", "80", "65 old", "45"])
        #expect(partial.board?.seats.map(\.name) == first.board?.seats.map(\.name))
    }

    @Test func anAccountWithoutReadingsKeepsItsLastOnes() async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        let bare = Self.six.map { var account = $0; account.week = nil; account.five = nil; return account }
        let partial = await fixture.run(at: Self.later(30), Self.accounts(bare, at: Self.later(30)))
        #expect(shown(partial) == ["55 old", "60 old", "40 old", "80 old", "65 old", "45 old"])
        #expect(partial.board?.faces(.gpt, at: partial.date).first?.line == .old(Self.now.addingTimeInterval(-60)))
        #expect(nextRefresh(partial) == QuotaRefresh.retry)
        let whole = await fixture.run(at: Self.later(45), Self.accounts(Self.six, at: Self.later(45)))
        #expect(shown(whole) == ["55", "60", "40", "80", "65", "45"])
        #expect(shown(await Fixture().run(at: Self.now, Self.accounts(bare, at: Self.now))) == ["-", "-", "-", "-", "-", "-"], "with nothing from before there is nothing to show")
    }

    @Test func aReadingThatNeverComesBackIsNotKeptForever() async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        var bare = Self.six[0]
        bare.week = nil
        let seen = await answers(fixture, [bare], through: 24.5).mapValues { shown($0).first }
        #expect(seen[24] == "55 old")
        #expect(seen[24.5] == "-", "a day of answers without it")
    }

    /// Bare to the bone: only the account's key, beside others that came whole.
    @Test func anAccountThatComesBareIsStillTheSame() async {
        let fixture = Fixture()
        let first = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        let whole = [0, 1, 3, 5].map { Self.six[$0].json(at: Self.later(30)) }
        let bare = [#"{"id":"bob","provider":"claude","name":"Claude","windows":[]}"#, #"{"id":"gus","provider":"antigravity","name":"Antigravity","windows":null}"#]
        let entry = await fixture.run(at: Self.later(30), Self.answer(#"{"accounts":[\#((bare + whole).joined(separator: ","))]}"#))
        #expect(shown(entry) == ["55", "60", "40 old", "80", "65 old", "45"])
        #expect(entry.board?.seats.map(\.name) == first.board?.seats.map(\.name))
        let again = await fixture.run(at: Self.later(45), Self.answer(#"{"accounts":[\#((bare + whole).joined(separator: ","))]}"#))
        #expect(shown(again) == shown(entry))
    }

    /// The answer after a used-up 5-hour window has the week but no 5-hour reading, or says "no limit" for want of one.
    @Test(arguments: ["no reading", "no limit", "no account", "no week either"])
    func aStoppedAccountStaysStoppedWhenTheNextAnswerSaysNothingOfIt(_ next: String) async {
        let fixture = Fixture()
        var stopped = Self.six[2]
        stopped.five = 0
        let before = await fixture.run(at: Self.now, Self.accounts([Self.six[1], stopped], at: Self.now))
        #expect(before.board?.faces(.claude, at: before.date).map(\.blocked) == [false, true])
        var now = Self.six[2]
        now.five = nil
        if next == "no week either" { now.week = nil }
        let accounts = next == "no account" ? [Self.six[1]] : [Self.six[1], now]
        func body(_ at: Date) -> ExtensionSurfaceClient.Transport {
            let json = accounts.map { $0.json(at: at) }.joined(separator: ",")
            return Self.answer(#"{"accounts":[\#(next == "no limit" ? json.replacingOccurrences(of: #""plan_family":"pro""#, with: #""plan_family":"pro","five_hour_policy":"unlimited""#) : json)]}"#)
        }
        let entry = await fixture.run(at: Self.later(30), body(Self.later(30)))
        #expect(entry.board?.faces(.claude, at: entry.date).map(\.blocked) == [false, true])
        #expect(entry.board?.faces(.claude, at: entry.date).last?.line == .fiveHourBack(Self.later(180)))
        let after = await fixture.run(at: Self.later(181), body(Self.later(181)))
        #expect(after.board?.faces(.claude, at: after.date).map(\.blocked) == [false, false], "until the window starts over")
    }

    @Test func anAccountThatIsGoneIsNotKeptForever() async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        let five = Self.six.filter { $0.id != "guy" }
        let entries = await answers(fixture, five, through: 25) // the first answer without it came after half an hour
        let seen = entries.mapValues(shown)
        let waits = entries.compactMapValues(nextRefresh)
        #expect(seen[24]?.last == "45 old")
        #expect(seen[24.5]?.last == "-", "a day without it: gone")
        #expect(waits[0.5] == QuotaRefresh.retry && waits[6] == QuotaRefresh.every, "asked again soon only while a restart may explain it")
        #expect(seen[25] == ["55", "60", "40", "80", "65", "-"])
    }

    @Test func anotherAccountTakesThePlaceOfOneThatIsGone() async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        let changed = Self.six.filter { $0.id != "bob" } + [Account(id: "cleo", provider: "claude", week: 77)]
        let soon = await fixture.run(at: Self.later(30), Self.accounts(changed, at: Self.later(30)))
        #expect(shown(soon)[1...2] == ["60", "40 old"], "the last number is not swapped for another account's while a restart may explain it")
        let later = await answers(fixture, changed, from: 1, through: 2.5).mapValues { Array(shown($0)[1...2]) }
        #expect(later[2] == ["60", "40 old"])
        #expect(later[2.5] == ["60", "77"], "two hours on, the account that is there has the place")
        // While one is missing, the other one from before comes ahead of a newcomer, whatever the hub's order.
        let crowded = Fixture()
        _ = await crowded.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        let entry = await crowded.run(at: Self.later(30), Self.accounts([Account(id: "cleo", provider: "claude", week: 77), Self.six[2]], at: Self.later(30)))
        #expect(shown(entry)[1...2] == ["60 old", "40"])
    }

    /// The first moments after a restart: a computer's own sample is there, the gateway's rows for the same subscription not yet.
    @Test func aComputersOwnSampleDoesNotStandInForAGatewaysAccount() async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        let local = Account(id: "laptop", provider: "codex", week: 12, gateway: false)
        let entry = await fixture.run(at: Self.later(30), Self.accounts([local] + Self.six.dropFirst(), at: Self.later(30)))
        #expect(shown(entry).first == "55 old")
        let gatewayGone = await answers(fixture, [local] + Self.six.dropFirst(), from: 1, through: 2.5)
        #expect(gatewayGone[2.5].map(shown)?.first == "12", "two hours on it is all there is")
        // Nor does it take a free place beside them: it may be the same account once more.
        let roomy = Fixture()
        _ = await roomy.run(at: Self.now, Self.accounts([Self.six[1]], at: Self.now))
        let alone = Account(id: "laptop", provider: "claude", week: 12, gateway: false)
        #expect(shown(await roomy.run(at: Self.later(30), Self.accounts([alone], at: Self.later(30))))[1...2] == ["60 old", "-"])
        // The other way round, the gateway's rows replace the sample at once.
        let other = Fixture()
        _ = await other.run(at: Self.now, Self.accounts([local], at: Self.now))
        #expect(shown(await other.run(at: Self.later(30), Self.accounts(Self.six, at: Self.later(30)))) == ["55", "60", "40", "80", "65", "45"])
    }

    @Test func aHiddenProvidersAccountsAreGoneAtOnce() async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        let rest = Self.six.filter { $0.provider != "antigravity" }
        let entry = await fixture.run(at: Self.later(30), Self.accounts(rest, at: Self.later(30), more: #","hidden_providers":["agy"]"#))
        #expect(shown(entry) == ["55", "60", "40", "-", "-", "-"])
        #expect(nextRefresh(entry) == QuotaRefresh.every)
        let failed = await fixture.run(at: Self.later(60)) { _ in throw URLError(.timedOut) }
        #expect(shown(failed).suffix(3) == ["-", "-", "-"], "and they do not come back with a failure")
    }

    @Test func answersWithoutAnyAccountEndTheOldNumbersToo() async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        let last = await answers(fixture, [], through: 24)[24]
        #expect(last?.board?.isOld(at: Self.later(24 * 60)) == true)
        #expect(last.map { shown($0) } == ["55 old", "60 old", "40 old", "80 old", "65 old", "45 old"])
        let gone = await fixture.run(at: Self.later(24.5 * 60), Self.accounts([], at: Self.later(24.5 * 60)))
        #expect(gone.board == nil && fixture.kept(at: Self.later(24.6 * 60)).board == nil)
    }

    // MARK: - Time without an answer

    /// A hub that cannot be reached, or a phone that is off, says nothing about its accounts. Only answers do.
    @Test(arguments: [true, false])
    func timeWithoutAnswersCountsAgainstNoAccount(_ refreshesFail: Bool) async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        // "gus" is gone from the first answer after, "bob" has another account waiting for the place, "ann" comes without the week.
        var ann = Self.six[1]
        ann.week = nil
        let partial = [Self.six[0], ann, Account(id: "cleo", provider: "claude", week: 77), Self.six[3], Self.six[5]]
        let kept = ["55", "60 old", "40 old", "80", "65 old", "45"]
        #expect(shown(await fixture.run(at: Self.later(30), Self.accounts(partial, at: Self.later(30)))) == kept)
        if refreshesFail {
            for hours in stride(from: 1.0, to: 30, by: 0.5) { _ = await fixture.run(at: Self.later(hours * 60)) { _ in throw URLError(.timedOut) } }
        }
        let back = await fixture.run(at: Self.later(30 * 60), Self.accounts(partial, at: Self.later(30 * 60)))
        #expect(shown(back) == kept, "a day and more without an answer is not a day of answers without them")
        #expect(nextRefresh(back) == QuotaRefresh.retry)
        // That answer is where the count goes on from.
        let entries = await answers(fixture, partial, from: 30.5, through: 54).mapValues(shown)
        #expect(entries[31.5]?[2] == "40 old" && entries[32]?[2] == "77", "two hours of answers")
        #expect(entries[53.5]?[4...5] == ["65 old", "45"] && entries[54]?[4...5] == ["45", "-"], "a day of them")
        #expect(entries[53.5]?[1] == "60 old" && entries[54]?[1] == "-", "and so for one reading of an account that is there")
    }

    /// Half an hour short of two hours, and of a day. The first answer after a failure or a silence adds nothing, however short that was, and takes nothing off.
    @Test(arguments: [2.0, 24], ["a day of failures", "a day without a refresh", "one failure in half an hour", "an hour without a refresh", "a clock set back"])
    func theFirstAnswerAfterASilenceOnlyStartsTheCountAgain(_ hours: Double, _ silence: String) async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.accounts([Self.six[2]], at: Self.now))
        // Two others want the places, or nobody does.
        let others = hours == 2 ? [Self.six[1], Account(id: "cleo", provider: "claude", week: 77)] : [Self.six[1]]
        func has(_ entry: QuotaEntry?) -> Bool { entry?.board?.seats.contains { $0.id == "bob" } == true }
        #expect(has(await answers(fixture, others, through: hours)[hours]), "missing for half an hour less than it takes")
        let back = hours + (silence.hasPrefix("a day") ? 24 : silence.hasPrefix("one") ? 0.5 : silence.hasPrefix("a clock") ? -1 : 1)
        if silence == "a day of failures" {
            for later in stride(from: hours + 0.5, to: back, by: 0.5) { _ = await fixture.run(at: Self.later(later * 60)) { _ in throw URLError(.timedOut) } }
        } else if silence.hasPrefix("one") {
            _ = await fixture.run(at: Self.later(hours * 60 + 15)) { _ in throw URLError(.notConnectedToInternet) }
        }
        let first = await answers(fixture, others, from: back, through: back + 0.5)
        #expect(has(first[back]) && first[back]?.board?.faces(.claude, at: Self.later(back * 60)).contains { $0.isOld } == true)
        #expect(!has(first[back + 0.5]), "the half hour that was missing, with an answer at both ends")
    }

    /// The app asks for a refresh each time it comes to the foreground: many answers within minutes are still only minutes.
    @Test func manyAnswersWithinMinutesAreStillMinutes() async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        let changed = Self.six.filter { $0.id != "bob" } + [Account(id: "cleo", provider: "claude", week: 77)]
        var last: [String] = []
        for minutes in stride(from: 1.0, through: 119, by: 1) { last = shown(await fixture.run(at: Self.later(minutes), Self.accounts(changed, at: Self.later(minutes)))) }
        #expect(last[1...2] == ["60", "40 old"])
        // The same for a hub that has just started and names no account at all.
        let empty = Fixture()
        _ = await empty.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        for minutes in stride(from: 1.0, through: 90, by: 1) { last = shown(await empty.run(at: Self.later(minutes), Self.accounts([], at: Self.later(minutes)))) }
        #expect(last == ["55 old", "60 old", "40 old", "80 old", "65 old", "45 old"])
    }

    // MARK: - One reading new, the other from before

    /// The next answer has the week and not the 5 hours: what is said of them is from before, and ends when it would have.
    @Test(arguments: ["gpt", "bob", "gus"])
    func aStopFromBeforeBesideANewWeekIsMarkedOld(_ id: String) async throws {
        let fixture = Fixture()
        var account = try #require(Self.six.first { $0.id == id })
        account.five = 0
        _ = await fixture.run(at: Self.now, Self.accounts([account], at: Self.now))
        var next = account
        next.week = 33
        next.five = nil
        func face(_ entry: QuotaEntry) throws -> QuotaFace { QuotaFace.of(try #require(entry.board?.seats.first), at: entry.date) }
        let stopped = try face(await fixture.run(at: Self.later(30), Self.accounts([next], at: Self.later(30))))
        #expect(stopped.line == .fiveHourBack(Self.later(180)) && stopped.percent == 33 && !stopped.isOld, "still stopped, and the week is new")
        #expect(stopped.isLineOld)
        let read = Self.now.addingTimeInterval(-60)
        #expect(stopped.lineReadAt == read, "with the time it was really read")
        #expect(QuotaWords.stoppedSince(stopped, at: read) == QuotaWords.old + " " + QuotaWords.clock(read))
        #expect(QuotaWords.stopped(stopped) == QuotaWords.old + " " + QuotaWords.tag(stopped))
        #expect(!QuotaWords.week(stopped).hasPrefix(QuotaWords.old))
        #expect(QuotaWords.spoken("", [stopped], at: read).hasSuffix(QuotaWords.old + " " + QuotaWords.clock(read)))
        // A new reading takes the mark away with the stop, or keeps the stop and is new itself.
        next.five = 81
        let free = try face(await fixture.run(at: Self.later(60), Self.accounts([next], at: Self.later(60))))
        #expect(!free.blocked && !free.isLineOld && free.calm && free.line == .fiveHourLeft(81))
        next.five = 0
        let again = try face(await fixture.run(at: Self.later(90), Self.accounts([next], at: Self.later(90))))
        #expect(again.blocked && !again.isLineOld && !again.isOld)
        #expect(QuotaWords.stoppedSince(again, at: Self.now) == nil && QuotaWords.stopped(again) != QuotaWords.stopped(stopped))
    }

    /// Without an end of its own, a reading ends its window's length after it was read, whatever is read later beside it.
    @Test func aStopFromBeforeEndsByItsOwnReading() async throws {
        let fixture = Fixture()
        var account = Self.six[2]
        account.five = 0
        account.fiveResets = nil
        _ = await fixture.run(at: Self.now, Self.accounts([account], at: Self.now)) // read a minute before
        account.five = nil
        let entries = await answers(fixture, [account], through: 5)
        func line(_ hours: Double, at minutes: Double) throws -> QuotaFace.Line { QuotaFace.of(try #require(entries[hours]?.board?.seats.first), at: Self.later(minutes)).line }
        #expect(try line(4.5, at: 298) == .fiveHourBack(nil))
        #expect(try line(4.5, at: 299) == .fiveHourUnknown)
        #expect(try line(5, at: 300) == .fiveHourUnknown)
    }

    /// "No limit" ends a 5-hour reading from before, unless that one says the account is stopped.
    @Test func noLimitIsNotOverruledByWhatWasLeftBefore() async throws {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.accounts([Self.six[2]], at: Self.now))
        var now = Self.six[2]
        now.five = nil
        let body = #"{"accounts":[\#(now.json(at: Self.later(30)))]}"#.replacingOccurrences(of: #""plan_family":"pro""#, with: #""plan_family":"pro","five_hour_policy":"unlimited""#)
        let face = try #require(await fixture.run(at: Self.later(30), Self.answer(body)).board?.faces(.claude, at: Self.later(30)).first)
        #expect(face.line == .fiveHourUnlimited && face.calm && !face.isLineOld)
    }

    /// So does the gateway's rest of an account that the next answer leaves out.
    @Test func aRestFromBeforeIsMarkedOldAndEndsOnTime() async throws {
        let fixture = Fixture()
        let use = #","use":{"state":"cooling","cooling_until":"\#(Self.later(120).ISO8601Format())"},"windows""#
        let resting = Self.six[2].json(at: Self.now).replacingOccurrences(of: #","windows""#, with: use).replacingOccurrences(of: #""seat_state":"active""#, with: #""seat_state":"cooling""#)
        let first = await fixture.run(at: Self.now, Self.answer(#"{"accounts":[\#(resting)]}"#))
        let new = try #require(first.board?.faces(.claude, at: Self.now).first)
        #expect(new.line == .paused(Self.later(120)) && !new.isLineOld)
        let entry = await fixture.run(at: Self.later(30), Self.accounts([Self.six[0]], at: Self.later(30)))
        let kept = try #require(entry.board?.faces(.claude, at: Self.later(30)).first)
        #expect(kept.line == .paused(Self.later(120)) && kept.isLineOld && kept.isOld)
        #expect(QuotaWords.stopped(kept) == QuotaWords.old + " " + QuotaWords.stopped(new)
                && QuotaWords.stoppedSince(kept, at: Self.now) != nil && QuotaWords.stoppedSince(new, at: Self.now) == nil)
        #expect(entry.board?.faces(.claude, at: Self.later(120)).first?.frozen == false)
    }

    // MARK: - A refresh that comes too late

    private static func gpt(_ week: Int) -> Account { Account(id: "gpt", provider: "codex", week: week) }

    private enum Outcome: String, CaseIterable { case numbers, noAccounts, failure }

    private static func transport(_ outcome: Outcome, _ week: Int, at now: Date) -> ExtensionSurfaceClient.Transport {
        switch outcome {
        case .numbers: accounts([gpt(week)], at: now)
        case .noAccounts: accounts([], at: now)
        case .failure: { _ in throw URLError(.timedOut) }
        }
    }

    /// One refresh is still waiting when a later one is through. Whatever came of either, the later one's result stands: its
    /// numbers, whether they are old, and when to ask again.
    @Test(arguments: Outcome.allCases, Outcome.allCases)
    private func aRefreshThatWasOvertakenChangesNothing(_ early: Outcome, _ late: Outcome) async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.accounts([Self.gpt(43)], at: Self.now))
        let entry = await fixture.run(at: Self.later(10)) { request in
            let newer = await fixture.run(at: Self.later(11), Self.transport(late, 76, at: Self.later(11)))
            #expect(percent(newer) == (late == .numbers ? 76 : 43))
            return try await Self.transport(early, 60, at: Self.later(10))(request)
        }
        for entry in [entry, fixture.kept(at: Self.later(12))] {
            #expect(percent(entry) == (late == .numbers ? 76 : 43))
            #expect(entry.board?.isOld(at: Self.later(12)) == (late != .numbers))
            #expect(nextRefresh(entry) == (late == .numbers ? QuotaRefresh.every : QuotaRefresh.retry))
        }
        // The one after them is on time again.
        let next = await fixture.run(at: Self.later(20), Self.accounts([Self.gpt(30)], at: Self.later(20)))
        #expect(shown(next).first == "30" && next.board?.isOld(at: Self.later(20)) == false)
    }

    /// The one that began later is the newer one, also when the other is through first.
    @Test(arguments: Outcome.allCases)
    private func aRefreshIsNotLateBecauseAnEarlierOneFinishedFirst(_ early: Outcome) async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.accounts([Self.gpt(43)], at: Self.now))
        let entry = await fixture.run(at: Self.later(11)) { request in
            _ = await fixture.run(at: Self.later(10), Self.transport(early, 60, at: Self.later(10)))
            return try await Self.accounts([Self.gpt(76)], at: Self.later(11))(request)
        }
        #expect(shown(entry).first == "76" && entry.board?.isOld(at: Self.later(11)) == false)
        #expect(shown(fixture.kept(at: Self.later(12))).first == "76")
    }

    /// A clock that was set back makes the last refresh look later than every new one. It is not: it was through before they began.
    @Test func aClockSetBackDoesNotStopTheRefresh() async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.later(24 * 60), Self.accounts([Self.gpt(43)], at: Self.now))
        #expect(shown(await fixture.run(at: Self.now, Self.accounts([Self.gpt(76)], at: Self.now))).first == "76")
        #expect(shown(fixture.kept(at: Self.now)).first == "76")
        let failed = await fixture.run(at: Self.later(-60)) { _ in throw URLError(.timedOut) }
        #expect(failed.board?.isOld(at: Self.later(-60)) == true)
    }

    /// The pairing changes while the hub is still answering, or while the refresh waits for the lock the app holds to change it.
    @Test(arguments: ["another hub, which has answered", "another hub, not asked yet", "a new token", "no pairing left"], [true, false])
    func aRefreshForAPairingThatIsOverIsDropped(_ change: String, _ answers: Bool) async {
        for whileLocked in [false, true] {
            let fixture = Fixture()
            _ = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
            let other = change == "no pairing left" ? [:] : ["one": Fixture.group(change == "a new token" ? "https://hub.example.com" : "https://other.example.com", UUID())]
            let late = await fixture.run(at: Self.later(30)) { request in
                if whileLocked {
                    let locked = DispatchSemaphore(value: 0)
                    Thread.detachNewThread {
                        do {
                            try fixture.pairing.transaction { snapshot in
                                locked.signal()
                                Thread.sleep(forTimeInterval: 0.2)
                                snapshot.groups = other
                            }
                        } catch { Issue.record(error) }
                    }
                    await withCheckedContinuation { done in Thread.detachNewThread { locked.wait(); done.resume() } }
                } else {
                    fixture.pair(other)
                    if change == "another hub, which has answered" {
                        _ = await fixture.run(at: Self.later(31), Self.accounts([Self.gpt(76)], at: Self.later(31)))
                    }
                }
                guard answers else { throw URLError(.timedOut) }
                return try await Self.accounts([Self.gpt(43)], at: Self.later(30))(request)
            }
            let has = change == "another hub, which has answered" && !whileLocked ? "76" : "-"
            for entry in [late, fixture.kept(at: Self.later(32))] {
                #expect(entry.paired == (change != "no pairing left"))
                #expect(shown(entry).first ?? "-" == has, "neither the late numbers nor the ones that hub gave before")
            }
            if has == "76" {
                #expect(late.board?.isOld(at: Self.later(32)) == false && nextRefresh(late) == QuotaRefresh.every)
            } else {
                #expect(fixture.store.read()?.refreshedAt == Self.now.timeIntervalSince1970, "and nothing is written")
            }
        }
    }

    /// The app removes the pairing at every moment from the hub's answer on: before the refresh looks, after it has written, and
    /// in between. Once it is removed, nothing of that pairing is written any more.
    @Test func theAppCannotGetBetweenTheLookAndTheWrite() async throws {
        let fixture = Fixture()
        let file = try #require(fixture.store.root?.appending(path: QuotaBoardStore.fileName))
        let rounds = 200
        for round in 0..<rounds {
            fixture.pair(fixture.groups)
            let answered = DispatchSemaphore(value: 0)
            async let removed = Self.offCooperativePool {
                answered.wait()
                Thread.sleep(forTimeInterval: 0.002 * Double(round) / Double(rounds))
                fixture.pair([:])
                return try? Data(contentsOf: file)
            }
            let at = Self.later(Double(round))
            let entry = await fixture.run(at: at) { request in
                defer { answered.signal() }
                return try await Self.accounts([Self.gpt(50)], at: at)(request)
            }
            let then = await removed
            #expect(then == (try? Data(contentsOf: file)), "round \(round)")
            #expect(entry.paired == (entry.board != nil), "round \(round): shown only if it was written")
        }
    }

    private static func offCooperativePool<T: Sendable>(_ work: @escaping @Sendable () -> T) async -> T {
        await withCheckedContinuation { done in Thread.detachNewThread { done.resume(returning: work()) } }
    }

    @Test func anotherPairingsAccountsAreNotCarriedOver() async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        fixture.pair(["one": Fixture.group("https://other.example.com", UUID())])
        let entry = await fixture.run(at: Self.later(30), Self.accounts([Self.six[0]], at: Self.later(30)))
        #expect(shown(entry) == ["55", "-", "-", "-", "-", "-"])
    }

    @Test func aFirstRefreshThatFailsShowsNoNumbers() async {
        let entry = await Fixture().run(at: Self.now) { _ in throw URLError(.timedOut) }
        #expect(entry.paired && entry.board == nil)
        #expect(nextRefresh(entry) == QuotaRefresh.retry)
    }

    @Test func withoutAPairingNothingIsAsked() async {
        let fixture = Fixture()
        fixture.pair([:])
        let entry = await fixture.run(at: Self.now) { _ in
            Issue.record("asked without a pairing")
            throw URLError(.badURL)
        }
        #expect(!entry.paired && entry.board == nil)
    }

    @Test func anotherPairingNeverShowsTheNumbersFromBefore() async {
        let fixture = Fixture()
        _ = await fixture.run(at: Self.now, Self.answer(Self.usage(left: 73)))
        #expect(fixture.kept(at: Self.now).board != nil)
        fixture.pair(["one": Fixture.group("https://other.example.com", UUID())])
        let entry = await fixture.run(at: Self.now) { _ in throw URLError(.notConnectedToInternet) }
        #expect(entry.paired && entry.board == nil)
        #expect(fixture.kept(at: Self.now).board == nil)
    }

    @Test func theNextHubIsAskedWhenOneDoesNotAnswer() async {
        let second = UUID()
        let groups = ["a": Fixture.group("https://a.example.com", UUID()), "b": Fixture.group("https://b.example.com", second)]
        let fixture = Fixture()
        fixture.pair(groups)
        let entry = await fixture.run(at: Self.now) { request in
            if request.url?.host() == "a.example.com" { throw URLError(.cannotFindHost) }
            return try await Self.answer(Self.usage(left: 40))(request)
        }
        #expect(percent(entry) == 40 && entry.board?.pairing == second && entry.board?.refreshFailed == false)
    }

    /// Nor does a computer's own sample make up for the gateway's rows that are still to come.
    @Test(arguments: [[], [Account(id: "sample", provider: "codex", week: 30, gateway: false)]])
    private func theNextHubIsAskedWhenOneKnowsNoAccountYet(_ known: [Account]) async {
        let fixture = Fixture()
        let second = UUID()
        let groups = ["one": fixture.groups["one"]!, "two": Fixture.group("https://b.example.com", second)]
        fixture.pair(groups)
        _ = await fixture.run(at: Self.now, Self.accounts(Self.six, at: Self.now))
        let entry = await fixture.run(at: Self.later(30)) { request in
            try await Self.accounts(request.url?.host() == "b.example.com" ? [Self.six[0]] : known, at: Self.later(30))(request)
        }
        #expect(shown(entry) == ["55", "-", "-", "-", "-", "-"] && entry.board?.pairing == second)
        #expect(fixture.store.read()?.pairing == second)
    }

    /// It asked the hub that was shown when it began; meanwhile an earlier refresh found the other hub's numbers.
    @Test func aRefreshWithoutNumbersLeavesAnotherHubsAlone() async {
        let fixture = Fixture()
        let second = UUID()
        _ = await fixture.run(at: Self.now, Self.accounts([Self.gpt(43)], at: Self.now))
        fixture.pair(["one": fixture.groups["one"]!, "two": Fixture.group("https://b.example.com", second)])
        let entry = await fixture.run(at: Self.later(11)) { request in
            if request.url?.host() != "b.example.com" {
                _ = await fixture.run(at: Self.later(10)) { request in
                    try await Self.accounts(request.url?.host() == "b.example.com" ? [Self.gpt(76)] : [], at: Self.later(10))(request)
                }
            }
            return try await Self.accounts([], at: Self.later(11))(request)
        }
        #expect(percent(entry) == 76 && entry.board?.pairing == second)
        #expect(percent(fixture.kept(at: Self.later(12))) == 76)
    }

    @Test func theTimelineChangesByItselfWhenTheNextRefreshIsPutOff() async {
        let entry = await Fixture().run(at: Self.now, Self.answer(Self.usage(left: 73)))
        let entries = QuotaRefresh.timeline(entry).entries
        #expect(entries.map { $0.date.timeIntervalSince(Self.now) } == [0, QuotaBoard.oldAfter, 7_200, 259_200])
        #expect(entries.map { $0.board!.isOld(at: $0.date) } == [false, true, true, true], "an hour without a refresh is said")
        #expect(entries.last.map { percent($0) } == .some(nil), "the week is over: its number does not stand for the new one")
    }

    @Test func withoutTheAppGroupTheAnswerIsStillShown() async {
        let entry = await QuotaRefresh.run(pairing: Fixture().pairing, store: QuotaBoardStore(root: nil), now: Self.now,
                                           transport: Self.answer(Self.usage(left: 73)))
        #expect(percent(entry) == 73)
    }

    @Test func theKeptFileHoldsNoAddressAndNoToken() async throws {
        let fixture = Fixture()
        let body = Self.usage(left: 73).replacingOccurrences(of: #""name":"work""#, with: #""name":"someone@example.com""#)
        _ = await fixture.run(at: Self.now, Self.answer(body))
        let file = try #require(fixture.store.root?.appending(path: QuotaBoardStore.fileName))
        let text = try String(contentsOf: file, encoding: .utf8)
        #expect(!text.contains("@") && !text.contains("example.com") && !text.contains("test"))
    }
}
