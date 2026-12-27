import SwiftUI
import PersonaWire

/// The subscription accounts the hubs know (docs/server/usage-windows.md), shared by Machines' Subscription Usage card on the phone and the
/// Mac's bars at the foot of the sections column. Empty until a hub answers, and when none has any (nothing is drawn).
@Observable
final class UsageWindowsStore {
    static let shared = UsageWindowsStore()

    private(set) var accounts: [UsageAccount] = []
    /// Some load has ended since launch: until then no accounts means "not asked yet", not "none" (Resources' quota tile
    /// and section say there are none only after that).
    private(set) var answered = false
    /// A Refresh now is out: a load leaves the accounts to it meanwhile.
    @ObservationIgnored private(set) var refreshing = false
    /// The last Refresh now failed for a hub: its accounts still show the numbers from before it.
    private(set) var refreshFailed = false
    /// The groups whose hub answers Refresh now; an older one does not.
    @ObservationIgnored private var refreshable: Set<String> = []
    /// Loads and refreshes in the order they were asked: one from before another never writes over it.
    @ObservationIgnored private var turns = ReadTurns()
    /// When the last load ended (any answer or none), for `loadIfOld`.
    @ObservationIgnored private var loadedAt: Date?
    /// The load that is out, for whoever asks the same hubs meanwhile (the sidebar and Resources turn due together).
    @ObservationIgnored private var out: Load?

    private final class Load {
        let turn: ReadTurns.Turn
        let hubs: Hubs
        var task: Task<Void, Never>?
        private var waiting = 0

        init(_ turn: ReadTurns.Turn, _ hubs: Hubs) {
            self.turn = turn
            self.hubs = hubs
        }

        /// The load is nobody's own: a caller that goes away takes it from none of the others, the last one ends it.
        func value() async {
            waiting += 1
            await withTaskCancellationHandler { await task?.value } onCancel: { Task { @MainActor in self.leave() } }
        }

        private func leave() {
            waiting -= 1
            if waiting == 0 { task?.cancel() }
        }
    }

    /// Every group's accounts (each hub merges its own machines' and gateways'), every group at once (#4705). A group
    /// that fails, or is not asked because its link is down, keeps its last answer; one before this route answers none.
    func load(_ model: AppModel) async {
        #if DEBUG
        // Simulator screenshots: made-up accounts, no hub needed.
        if ProcessInfo.processInfo.arguments.contains("-showUsageCardsDemo") {
            accounts = Self.demoAccounts()
            loadedAt = .now
            if !answered { answered = true }
            return
        }
        #endif
        let hubs = Hubs(model)
        await load(hubs)
        // Paired anew meanwhile: that answer was the last hubs', so the ones there are now are asked at once.
        if !hubs.stand(), !Task.isCancelled { await load(Hubs(model)) }
    }

    /// One read of the same hubs at a time: asked again while it is out, the caller waits for that answer. Other hubs, or
    /// one whose link came up meanwhile, are asked for themselves, and then only that later read writes (`ReadTurns`).
    func load(_ hubs: Hubs) async {
        guard !refreshing, !Task.isCancelled else { return }
        if let out, turns.isLast(out.turn), out.task?.isCancelled == false, out.hubs.asksSame(as: hubs) { return await out.value() }
        let load = Load(turns.begin(), hubs)
        load.task = Task {
            await read(hubs, load.turn)
            if out === load { out = nil }
        }
        out = load
        await load.value()
    }

    private func read(_ hubs: Hubs, _ turn: ReadTurns.Turn) async {
        let (answers, cancelled) = await hubs.ask { try await $0.usageWindowsAnswer() }
        guard !cancelled, turns.ending(turn, sameHub: hubs.stand()) == .stands else { return }
        for (g, answer) in answers {
            if answer.canRefresh { refreshable.insert(g) } else { refreshable.remove(g) }
        }
        if refreshFailed, !answers.isEmpty { refreshFailed = false } // newer numbers than the ones it spoke of
        take(answers.mapValues(\.accounts), hubs)
    }

    /// The quotas pulled down: Refresh now, or a load where every hub is an older one. Not the page's own task, so the
    /// answer counts when the page is left meanwhile.
    func pulled(_ model: AppModel) async {
        await Task {
            let hubs = Hubs(model)
            await pulled(hubs)
            if !hubs.stand() { await load(Hubs(model)) } // as in `load`
        }.value
    }

    func pulled(_ hubs: Hubs) async {
        if refreshable.isEmpty { await load(hubs) } else { await refresh(hubs) }
    }

    /// Refresh now (docs/server/usage-windows.md): every hub that can reads its computers and gateways again before it
    /// answers. One at a time; a hub that fails keeps its last numbers, and the card says so.
    func refresh(_ hubs: Hubs) async {
        guard !refreshing else { return }
        let turn = turns.begin()
        refreshing = true
        refreshFailed = false
        defer { refreshing = false }
        let able = hubs.only(refreshable)
        let (answers, _) = await able.ask { try await $0.refreshUsageWindows() }
        guard turns.ending(turn, sameHub: hubs.stand()) == .stands else { return }
        refreshFailed = answers.isEmpty || answers.count < able.up.count
        if !answers.isEmpty { take(answers, hubs) }
    }

    /// The groups of hubs, in their order, and the clients of those whose link is up.
    struct Hubs {
        var groups: [String]
        var multi: Bool
        var up: [String: APIClient]
        /// Whether they are still the app's, none paired anew since (`ReadTurns`): an answer of others is not written.
        var stand: () -> Bool = { true }

        init(groups: [String], multi: Bool, up: [String: APIClient]) {
            self.groups = groups
            self.multi = multi
            self.up = up
        }

        init(_ model: AppModel) {
            groups = model.groupIDs
            multi = model.isMultiHub
            let apis = Dictionary(groups.compactMap { g in model.api(g).map { (g, $0) } }, uniquingKeysWith: { a, _ in a })
            let asked = HubFanOut.asked(groups.filter { apis[$0] != nil }) { model.socket($0)?.looksConnected == true }
            up = apis.filter { asked.contains($0.key) }
            let groups = groups, multi = multi, links = groups.map { model.link($0) }
            stand = { [weak model] in
                guard let model, model.groupIDs == groups, model.isMultiHub == multi else { return false }
                return zip(groups, links).allSatisfy { model.link($0) === $1 }
            }
        }

        /// The same hubs at the same addresses, and still the app's.
        func asksSame(as other: Hubs) -> Bool {
            stand() && groups == other.groups && multi == other.multi && up.mapValues(\.config) == other.up.mapValues(\.config)
        }

        func only(_ some: Set<String>) -> Hubs { Hubs(groups: groups, multi: multi, up: up.filter { some.contains($0.key) }) }

        /// Every one whose link is up, at once: the answers, and whether the caller was cancelled.
        func ask<Answer: Sendable>(_ fetch: @escaping @Sendable (APIClient) async throws -> Answer) async -> ([String: Answer], cancelled: Bool) {
            var answers: [String: Answer] = [:]
            var cancelled = false
            let up = up
            await HubFanOut.run(groups.filter { up[$0] != nil }, fetch: { g in try await fetch(up[g]!) }) { g, result in
                switch result {
                case .success(let answer): answers[g] = answer
                case .failure(let error): if error.isCancellation { cancelled = true }
                }
            }
            return (answers, cancelled)
        }
    }

    /// The answers in the groups' order; a group without one keeps what it had.
    private func take(_ answers: [String: [UsageAccount]], _ hubs: Hubs) {
        let multi = hubs.multi
        loadedAt = .now
        if !answered { answered = true }
        let all = hubs.groups.flatMap { g in
            answers[g].map { list in multi ? list.map { var a = $0; a.id = g + "|" + a.id; return a } : list }
                ?? accounts.filter { !multi || $0.id.hasPrefix(g + "|") }
        }
        if all != accounts { accounts = all }
    }

    #if DEBUG
    /// Made-up accounts of two providers (example names only), for `-showUsageCardsDemo`.
    private static func demoAccounts() -> [UsageAccount] {
        let now = Date.now
        func w(_ label: String, _ minutes: Int, _ used: Double, _ left: TimeInterval, protect: Double? = nil) -> UsageWindow {
            UsageWindow(label: label, windowMinutes: minutes, usedPercent: used, resetsAt: now.addingTimeInterval(left), protectPercent: protect)
        }
        func a(_ id: String, _ provider: String, _ name: String, _ plan: String, _ windows: [UsageWindow], ago: TimeInterval = 240) -> UsageAccount {
            UsageAccount(id: id, provider: provider, name: name, plan: plan, windows: windows, sampledAt: now.addingTimeInterval(-ago), sources: ["Example gateway"])
        }
        return [
            a("c1", "claude", "Example Max 1", "Max", [w("5h", 300, 3, 4 * 3600, protect: 98), w("7d", 10080, 45, 4 * 86400, protect: 99)]),
            a("c2", "claude", "Example Max 2", "Max", [w("5h", 300, 62, 2 * 3600, protect: 90), w("7d", 10080, 85, 2 * 86400, protect: 95)], ago: 600),
            a("c3", "claude", "Example Ultra", "Ultra", [w("5h", 300, 3, 5 * 3600), w("7d", 10080, 55, 4 * 86400 + 3600)]),
            a("x1", "codex", "Example Team 1", "Team", [w("5h", 300, 0, 4 * 3600), w("7d", 10080, 52, 3 * 86400)], ago: 3600),
            a("x2", "codex", "Example Team 2", "Team", [w("5h", 300, 0, 4 * 3600), w("7d", 10080, 83, 18 * 3600)], ago: 3000),
        ]
    }
    #endif

    /// One load when the last is older than `maxAge` (or there was none): for a line that shows the numbers in passing
    /// (ultracode's quota under its switch), not a page that keeps them current (`poll`).
    func loadIfOld(_ model: AppModel, maxAge: TimeInterval = 120) async {
        guard Self.isOld(loadedAt, maxAge: maxAge) else { return }
        await load(model)
    }

    /// `loadIfOld` until cancelled, each time the last load turns `maxAge` old: for a page that shows the numbers in
    /// passing and can stay open a long time (a chat whose menus carry ultracode's quota, the sidebar's foot), run only
    /// while it is in front. It loads nothing more while Machines or the Mac's bars already poll.
    func keepFresh(_ model: AppModel, maxAge: TimeInterval = 120) async {
        while !Task.isCancelled {
            await loadIfOld(model, maxAge: maxAge)
            try? await Task.sleep(for: .seconds(Self.untilOld(loadedAt, maxAge: maxAge)))
        }
    }

    /// How long until a last load at `loadedAt` is `maxAge` old; at least a second, so a load that could not run (a
    /// Refresh now is out) is looked at again without spinning.
    nonisolated static func untilOld(_ loadedAt: Date?, maxAge: TimeInterval, now: Date = .now) -> TimeInterval {
        guard let loadedAt else { return maxAge }
        return max(1, maxAge - now.timeIntervalSince(loadedAt))
    }

    /// A last load at `loadedAt` is `maxAge` old or more (or there was none).
    nonisolated static func isOld(_ loadedAt: Date?, maxAge: TimeInterval, now: Date = .now) -> Bool {
        guard let loadedAt else { return true }
        return now.timeIntervalSince(loadedAt) >= maxAge
    }

    /// One group's accounts: all of them with one group of hubs, else the ones `load` marked as that group's.
    func accounts(group: String, multi: Bool) -> [UsageAccount] {
        multi ? accounts.filter { $0.id.hasPrefix(group + "|") } : accounts
    }

    /// Asks now, then each time the numbers turn a minute old, whoever read them last, until cancelled (the caller runs it
    /// only while it is on screen and the app in front).
    func poll(_ model: AppModel) async {
        await load(model)
        await keepFresh(model, maxAge: Double(UsageWindows.pollInterval.components.seconds))
    }
}

/// How the usage bars and their numbers say a window on this device: what is left (the default) or what is used, as the
/// web's Remaining / Used switch keeps it in its browser. Shared by the quota cards and the sidebar's strip.
@Observable
final class UsagePercentScaleChoice {
    static let shared = UsagePercentScaleChoice()
    private static let key = "usage.percentScale"

    private(set) var scale: UsageWindows.PercentScale

    init(defaults: UserDefaults = .standard) {
        scale = defaults.string(forKey: Self.key).flatMap(UsageWindows.PercentScale.init(rawValue:)) ?? .remaining
    }

    func pick(_ next: UsageWindows.PercentScale, defaults: UserDefaults = .standard) {
        scale = next
        defaults.set(next.rawValue, forKey: Self.key)
    }
}

extension UsageWindows.Tone {
    /// The bar's fill.
    var bar: Color {
        switch self {
        case .danger: Theme.danger
        case .caution: Theme.caution
        case .calm: Theme.accent
        }
    }

    /// The number beside it.
    var ink: Color {
        switch self {
        case .danger: Theme.danger
        case .caution: Theme.cautionText
        case .calm: Color.primary
        }
    }
}

extension UsageWindows.Meter {
    /// The number's ink: the warning's, or neutral when the reading is out of date (the web's `text-ink-2`).
    var ink: Color { stale ? Color.secondary : tone.ink }
}

/// A bar on the scale its window is shown in (`UsageWindows.Meter`): the track, what is left or used, and a tick where an
/// even pace would be. With a protection line (#13173) a thin caution notch at it, a hatched zone over what it keeps back
/// (before the line on the remaining scale, after it on the used one) and a flag above.
struct UsageMeter: View {
    var meter: UsageWindows.Meter
    var tall = false

    var body: some View {
        let height = tall ? Theme.Size.barWide : Theme.Size.bar
        VStack(spacing: 0) {
            if let protect = meter.protect { flag(protect) }
            bar(height: height)
        }
        .animation(Theme.Motion.state, value: meter.fill)
        .accessibilityHidden(true)
    }

    private func bar(height: CGFloat) -> some View {
        GeometryReader { geo in
            ZStack(alignment: .leading) {
                Capsule().fill(Theme.Fill.chip)
                Capsule().fill(meter.tone.bar)
                    .frame(width: geo.size.width * UsageWindows.fraction(meter.fill))
                if let protect = meter.protect {
                    let at = geo.size.width * UsageWindows.fraction(protect)
                    let after = meter.scale == .used
                    UsageProtectZone().stroke(Theme.caution.opacity(0.6), lineWidth: Theme.Size.hairline)
                        .frame(width: after ? max(0, geo.size.width - at) : at).clipped()
                        .offset(x: after ? at : 0)
                }
                if let pace = meter.pace {
                    Capsule().fill(Color.secondary)
                        .frame(width: Theme.Size.rule, height: height + Theme.Space.xs)
                        .offset(x: geo.size.width * UsageWindows.fraction(pace) - Theme.Size.rule / 2)
                }
                if let protect = meter.protect {
                    Capsule().fill(Theme.caution)
                        .frame(width: Theme.Size.rule, height: height + Theme.Space.s)
                        .offset(x: geo.size.width * UsageWindows.fraction(protect) - Theme.Size.rule / 2)
                }
            }
            .clipShape(Rectangle())
        }
        .frame(height: height)
    }

    /// The flag over the line: its text centred on the notch, kept inside the bar's width.
    private func flag(_ protect: Double) -> some View {
        GeometryReader { geo in
            Text(UsageWindowRow.protectFlag(protect, scale: meter.scale))
                .font(Theme.Font.label).foregroundStyle(Theme.cautionText).lineLimit(1).fixedSize()
                .position(x: min(max(geo.size.width * UsageWindows.fraction(protect), Theme.Space.xl * 2), geo.size.width - Theme.Space.xl * 2),
                          y: Theme.Size.protectFlag / 2)
        }
        .frame(height: Theme.Size.protectFlag)
    }
}

/// Diagonal hatching for the zone past a protection line: stroke it.
nonisolated struct UsageProtectZone: Shape {
    func path(in rect: CGRect) -> Path {
        var p = Path()
        var x = -rect.height
        while x < rect.width {
            p.move(to: CGPoint(x: x, y: rect.height))
            p.addLine(to: CGPoint(x: x + rect.height, y: 0))
            x += Theme.Space.xs
        }
        return p
    }
}

/// One account, window by window: its name and the sample's age, what a quota board says of its seat, plan and sources,
/// how it is used now (#34632), what the gateway could not read, then a row per window (length, used, pace, reset, bar).
struct UsageAccountBlock: View {
    var account: UsageAccount
    var scale: UsageWindows.PercentScale
    var now: Date
    /// How many accounts in this provider card carry a `use` reading; a lone standby account stays quiet.
    var accountsWithUse: Int = 0

    var body: some View {
        #if DEBUG || PERF_SIGNPOST
        let _ = PerfTrace.body("UsageAccountBlock")
        #endif
        let a = account
        let from = UsageWindows.sourceNames(a)
        let plan = UsageWindows.planNote(a)
        let problem = UsageWindows.problemText(a)
        let useLine = UsageWindows.accountUseLine(a.use, accountsWithUse: accountsWithUse, now: now)
        VStack(alignment: .leading, spacing: Theme.Space.s) {
            VStack(alignment: .leading, spacing: Theme.Space.xxs) {
                let age = Text(UsageWindows.ageLabel(a, now: now)).font(Theme.Font.label.monospacedDigit())
                    .foregroundStyle(Color.secondary).lineLimit(1)
                let name = Text(a.name).font(Theme.Font.secondaryStrong).foregroundStyle(Color.primary)
                // Beside each other while both fit; a long name or large text puts the age under the name, which is never
                // cut off: accounts of one provider often differ at the end of it only.
                ViewThatFits(in: .horizontal) {
                    HStack(alignment: .firstTextBaseline, spacing: Theme.Space.s) {
                        name.lineLimit(1)
                        Spacer(minLength: Theme.Space.s)
                        age
                    }
                    VStack(alignment: .leading, spacing: Theme.Space.xxs) {
                        name.fixedSize(horizontal: false, vertical: true)
                        age
                    }
                }
                if let seat = a.board, seat.state != nil || seat.resetCredits != nil { UsageSeatChips(seat: seat) }
                let note = ([plan] + [from.joined(separator: " · ")]).filter { !$0.isEmpty }.joined(separator: " · ")
                if !note.isEmpty {
                    Text(note).font(Theme.Font.label).foregroundStyle(Color.secondary).fixedSize(horizontal: false, vertical: true)
                        .accessibilityLabel(from.isEmpty ? note : Self.sourceLabel(plan: plan, from: from))
                }
                if let useLine {
                    UsageAccountUseRow(line: useLine)
                }
                let selected = UsageWindows.selectedOn(a, use: useLine)
                if !selected.isEmpty {
                    Text(selected).font(Theme.Font.label).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
                }
                if !problem.isEmpty {
                    Text(problem).font(Theme.Font.label).foregroundStyle(Theme.cautionText).fixedSize(horizontal: false, vertical: true)
                }
                ForEach([a.headline, a.notice].compactMap { $0 }, id: \.self) { line in
                    Text(line).font(Theme.Font.label).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
                }
            }
            if a.isBalance { UsageBalanceRow(balance: a.balance, stale: a.stale) }
            ForEach(UsageWindows.cardWindows(a), id: \.key) { w in UsageWindowRow(name: a.name, window: w, scale: scale, stale: a.stale, now: now) }
            ForEach(UsageWindows.missingWindows(a), id: \.label) { UsageMissingWindowRow(window: $0) }
        }
        .opacity(a.stale ? 0.6 : 1)
        .accessibilityElement(children: .contain)
    }

    /// The note for VoiceOver: the plan, then where the numbers came from, as one sentence.
    static func sourceLabel(plan: String, from: [String]) -> String {
        let names = from.joined(separator: "、")
        return plan.isEmpty ? String(localized: "Source: \(names)") : String(localized: "\(plan), source: \(names)")
    }
}

/// The current-use line under an Antigravity account (#34632): a decorative dot in the state's tone followed by
/// plain-language status text, matching the web and Android rows. The dot carries no accessibility label; the text
/// is the whole label. The text may wrap so a large-font reset time is never clipped.
struct UsageAccountUseRow: View {
    let line: UsageWindows.UseLine

    var body: some View {
        HStack(alignment: .center, spacing: Theme.Space.s) {
            Circle()
                .fill(Self.dotColor(line.tone))
                .scaledFrame(width: Theme.Size.dotS, height: Theme.Size.dotS)
                .accessibilityHidden(true)
            Text(line.text)
                .font(Theme.Font.label)
                .foregroundStyle(Color.secondary)
                .lineLimit(2)
                .fixedSize(horizontal: false, vertical: true)
        }
        .accessibilityElement(children: .combine)
    }

    private static func dotColor(_ tone: UsageWindows.UseTone) -> Color {
        switch tone {
        case .active: Theme.positive
        case .cooling: Theme.caution
        case .standby: Color.secondary
        }
    }
}

/// What a gateway's quota board says of an account: whether it can be used now, and the resets it has left to spend.
struct UsageSeatChips: View {
    let seat: UsageBoardSeat

    var body: some View {
        FlowLayoutRow(spacing: Theme.Space.xs) {
            if let state = seat.state { Chip(text: UsageWindows.seatLabel(state), look: Self.look(state)) }
            if let credits = seat.resetCredits { Chip(text: UsageWindows.resetCreditsLabel(credits)) }
        }
    }

    private static func look(_ state: UsageBoardSeat.State) -> Chip.Look {
        switch state {
        case .active: .tint(Theme.positive)
        case .cooling: .tint(Theme.accent)
        case .fiveExhausted: .tint(Theme.caution.opacity(0.14), text: Theme.cautionText)
        case .weekExhausted, .down: .tint(Theme.danger)
        }
    }
}

/// A window the board says the account does not have, in the place of its row: 5h without a limit, one that is not
/// reported, or one the plan does not include.
struct UsageMissingWindowRow: View {
    let window: UsageWindows.MissingWindow

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: Theme.Space.s) {
            Text(window.label).font(Theme.Font.label.monospacedDigit())
            Spacer(minLength: Theme.Space.s)
            Text(window.text).font(Theme.Font.label).multilineTextAlignment(.trailing)
        }
        .foregroundStyle(.secondary)
        .accessibilityElement(children: .combine)
    }
}

/// What a prepaid account has left: its provider's amount and currency, never a percentage; in the warning's ink once it is
/// spent, and said in words when it could not be read.
struct UsageBalanceRow: View {
    var balance: UsageBalance?
    var stale: Bool

    var body: some View {
        if let balance {
            HStack(alignment: .firstTextBaseline, spacing: Theme.Space.s) {
                Text("Prepaid balance").font(Theme.Font.label).foregroundStyle(.secondary).lineLimit(1)
                Spacer(minLength: Theme.Space.s)
                Text(balance.text).font(Theme.Font.labelStrong.monospacedDigit())
                    .foregroundStyle(Self.spent(balance) && !stale ? Theme.cautionText : Color.primary).lineLimit(1)
            }
            .accessibilityElement(children: .combine)
        } else {
            Text("Balance unavailable").font(Theme.Font.label).foregroundStyle(Theme.cautionText)
        }
    }

    static func spent(_ balance: UsageBalance?) -> Bool { balance.map { Double($0.amount) == 0 } ?? true }
}

/// The numbers a saved Codex session left on a computer, folded under the accounts: they may be of any of them, so they
/// are none of the accounts counted (the web's `HistoricalReading`).
struct UsageHistoricalReading: View {
    var account: UsageAccount
    var scale: UsageWindows.PercentScale
    var now: Date

    var body: some View {
        DisclosureSection {
            VStack(alignment: .leading, spacing: Theme.Space.xs) {
                Text("No newer live reading is available. These values were saved in a local session.")
                    .foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
                ForEach(account.windows, id: \.key) { w in
                    HStack(alignment: .firstTextBaseline, spacing: Theme.Space.s) {
                        Text(w.label)
                        Spacer(minLength: Theme.Space.s)
                        Text([UsageWindows.shownText(w, scale: scale), UsageWindows.resetLabel(w.resetsAt, now: now)].filter { !$0.isEmpty }.joined(separator: " · "))
                            .monospacedDigit()
                    }
                    .foregroundStyle(.secondary).lineLimit(1)
                }
            }
            .font(Theme.Font.label)
        } label: {
            Text(([String(localized: "Last local Codex reading")] + UsageWindows.sourceNames(account) + [UsageWindows.sampleAge(account.sampledAt, now: now)])
                .filter { !$0.isEmpty }.joined(separator: " · "))
                .font(Theme.Font.label).foregroundStyle(.secondary).lineLimit(2)
        }
        .accessibilityIdentifier("usage.historical")
    }
}

/// A window: 5h / 7d (and the model it is for), how much is left or used, the pace when it is off, the reset, a bar with
/// the pace's tick.
struct UsageWindowRow: View {
    var name: String
    var window: UsageWindow
    var scale: UsageWindows.PercentScale
    /// The account's reading is out of date: no pace is judged from it (#12411).
    var stale = false
    var now: Date

    var body: some View {
        let w = window
        let pace = UsageWindows.pace(w, stale: stale, now: now)
        let meter = UsageWindows.meter(w, pace: pace, scale: scale, stale: stale)
        let share = UsageWindows.shownText(w, scale: scale)
        let reset = UsageWindows.resetLabel(w.resetsAt, now: now)
        let words = Self.words(meter, pace: pace?.state)
        let separator = String(localized: ", ", comment: "Separator between the parts of a VoiceOver label")
        VStack(alignment: .leading, spacing: Theme.Space.xs) {
            if let m = w.model {
                Text(m).font(Theme.Font.label).foregroundStyle(Color.secondary).lineLimit(1)
            }
            // The words go on a line of their own when the reset would be cut for them.
            ViewThatFits(in: .horizontal) {
                line(share: share, meter: meter, words: words, reset: reset)
                VStack(alignment: .leading, spacing: Theme.Space.xxs) {
                    line(share: share, meter: meter, words: [], reset: reset)
                    if !words.isEmpty { HStack(alignment: .firstTextBaseline, spacing: Theme.Space.s) { written(words) } }
                }
            }
            UsageMeter(meter: meter, tall: true)
        }
        .accessibilityElement(children: .ignore)
        .accessibilityLabel([name, w.label, w.model, share, words.map(\.text).joined(separator: separator), meter.protect.map { Self.protectSentence($0, scale: scale) }, reset]
            .compactMap { $0 }.filter { !$0.isEmpty }.joined(separator: separator))
    }
}

extension UsageWindowRow {
    struct Word: Equatable {
        var text: String
        var ink: Color
        var strong = false
    }

    /// What the row writes beside the number, and VoiceOver says: that the window is paused at its protection line, as the
    /// web says it on both scales, and its pace when that is off. Neither stands for the other.
    static func words(_ meter: UsageWindows.Meter, pace: UsageWindows.PaceState?) -> [Word] {
        var words: [Word] = []
        if meter.paused { words.append(Word(text: String(localized: "Paused"), ink: Theme.danger, strong: true)) }
        if let pace, pace != .on {
            words.append(Word(text: UsageWindows.paceLabel(pace), ink: pace == .over ? Theme.cautionText : Theme.positive))
        }
        return words
    }

    private func line(share: String, meter: UsageWindows.Meter, words: [Word], reset: String) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: Theme.Space.s) {
            Text(window.label).font(Theme.Font.label).foregroundStyle(Color.secondary).lineLimit(1)
                .scaledFrame(width: Theme.Size.wellXS, alignment: .leading)
            Text(share).font(Theme.Font.labelStrong.monospacedDigit()).foregroundStyle(meter.ink).lineLimit(1)
            written(words)
            Spacer(minLength: Theme.Space.s)
            Text(reset).font(Theme.Font.label.monospacedDigit()).foregroundStyle(.secondary).lineLimit(1)
        }
    }

    private func written(_ words: [Word]) -> some View {
        ForEach(words, id: \.text) { word in
            Text(word.text).font(word.strong ? Theme.Font.labelStrong : Theme.Font.label).foregroundStyle(word.ink).lineLimit(1)
        }
    }

    /// The words on the protection line's flag, in the scale shown (the web's `usage.protect_flag`).
    static func protectFlag(_ percent: Double, scale: UsageWindows.PercentScale) -> String {
        let p = Int(percent.rounded())
        return switch scale {
        case .remaining: String(localized: "Keep \(p)%", comment: "Usage bar: the flag on a window's protection line, the percent of the quota it keeps back")
        case .used: String(localized: "Cap \(p)%", comment: "Usage bar: the flag on a window's protection line, the percent used it stops at")
        }
    }

    /// What the line means, for VoiceOver (the web's `usage.protect_label`).
    static func protectSentence(_ percent: Double, scale: UsageWindows.PercentScale) -> String {
        let p = Int(percent.rounded())
        return switch scale {
        case .remaining: String(localized: "pauses scheduling at \(p)% left", comment: "Usage bar's VoiceOver label: where a window's protection line is")
        case .used: String(localized: "pauses scheduling at \(p)% used", comment: "Usage bar's VoiceOver label: where a window's protection line is")
        }
    }
}

/// One account type's card (#13173): its name, how many accounts and when the newest was read, then every account of it
/// in 7-day-reset order, divided.
/// Each account and its divider form one lazy row to limit layout work for large pools (#32560, P6).
struct UsageProviderCard: View {
    var group: UsageProviderGroup
    var scale: UsageWindows.PercentScale
    var now: Date

    var body: some View {
        VStack(alignment: .leading, spacing: Theme.Space.m) {
            HStack(alignment: .firstTextBaseline, spacing: Theme.Space.s) {
                Text(UsageWindows.providerTitle(group.provider)).font(Theme.Font.sectionHeader).foregroundStyle(Color.primary).lineLimit(1)
                if !group.accounts.isEmpty {
                    Text("\(group.accounts.count) accounts", comment: "Usage card: how many accounts of this type").font(Theme.Font.label)
                        .foregroundStyle(Color.secondary).lineLimit(1)
                }
                Spacer(minLength: Theme.Space.s)
                Text(UsageWindows.sampleAge(group.sampledAt, now: now)).font(Theme.Font.label.monospacedDigit())
                    .foregroundStyle(.secondary).lineLimit(1)
            }
            .accessibilityElement(children: .combine)
            .accessibilityAddTraits(.isHeader)
            LazyVStack(alignment: .leading, spacing: Theme.Space.m) {
                // How many accounts carry a current-use reading decides whether a lone standby account stays quiet (#34632).
                let accountsWithUse = group.accounts.filter { $0.use != nil }.count
                ForEach(group.accounts) { account in
                    VStack(alignment: .leading, spacing: Theme.Space.m) {
                        if account.id != group.accounts.first?.id { Divider() }
                        UsageAccountBlock(account: account, scale: scale, now: now, accountsWithUse: accountsWithUse)
                    }
                }
            }
            ForEach(group.historical) { UsageHistoricalReading(account: $0, scale: scale, now: now) }
            let rows = UsageWindows.timelineRows(group.accounts, now: now)
            if !rows.isEmpty {
                Divider()
                UsageResetTimelineChart(rows: rows, now: now)
            }
        }
        .card()
        .accessibilityIdentifier("usage.card.\(group.provider)")
    }
}

/// The account types the owner chose to leave out of the cards, on this device. The hub's own `usage.hidden_providers`
/// is written only from the admin console (a phone's credentials do not open it), so this is a display filter of the
/// phone: it can hide more, never show what the hub left out.
@Observable
final class UsageProviderFilter {
    static let shared = UsageProviderFilter()
    private static let key = "usage.hiddenProviders"

    private(set) var hidden: Set<String>

    init(defaults: UserDefaults = .standard) {
        hidden = Set(defaults.stringArray(forKey: Self.key) ?? [])
    }

    func setShown(_ shown: Bool, provider: String, defaults: UserDefaults = .standard) {
        if shown { hidden.remove(provider) } else { hidden.insert(provider) }
        defaults.set(hidden.sorted(), forKey: Self.key)
    }
}

/// Every account listed (`UsageWindows.displayed`), grouped into one card per account type; the ages and countdowns tick each second while it is on screen.
struct UsageAccountsList: View {
    var accounts: [UsageAccount]
    var scale: UsageWindows.PercentScale
    var hidden: Set<String> = []

    var body: some View {
        TimelineView(.periodic(from: .now, by: 1)) { ctx in
            let listed = UsageWindows.displayed(accounts, now: ctx.date)
            VStack(alignment: .leading, spacing: Theme.Space.m) {
                ForEach(UsageWindows.groups(listed, hidden: hidden)) { g in
                    UsageProviderCard(group: g, scale: scale, now: ctx.date)
                }
            }
        }
    }
}

/// Resources' Subscription Quotas section (docs/server/usage-windows.md「UI」, #21802, #23628): the accounts' 5h / 7d
/// windows, under a heading that holds the Remaining / Used switch and the account-type filter. Pulling the page down is
/// Refresh now. Not drawn while the hubs have none.
struct UsageWindowsCard: View {
    var store = UsageWindowsStore.shared
    var filter = UsageProviderFilter.shared
    var choice = UsagePercentScaleChoice.shared

    var body: some View {
        let listed = UsageWindows.displayed(store.accounts)
        if !listed.isEmpty {
            VStack(alignment: .leading, spacing: Theme.Space.s) {
                // The switch goes under the heading where a large text size leaves the two no room on one line.
                BesideOrUnder(gap: Theme.Space.s, lineGap: Theme.Space.s) {
                    Text(String(localized: "resources.quotas.title", defaultValue: "Subscription Quotas", comment: "Resources section & card title for subscription rate-limit windows"))
                        .font(Theme.Font.sectionHeader).foregroundStyle(.secondary).lineLimit(1)
                        .accessibilityAddTraits(.isHeader)
                    scaleSwitch
                    filterMenu(listed)
                }
                .padding(.horizontal, Theme.Space.xs)
                if store.refreshFailed {
                    Text("Couldn't refresh. Showing the last numbers.").font(Theme.Font.label).foregroundStyle(Theme.cautionText)
                        .padding(.horizontal, Theme.Space.xs)
                        .accessibilityIdentifier("machines.usage.refreshFailed")
                }
                UsageAccountsList(accounts: store.accounts, scale: choice.scale, hidden: filter.hidden)
            }
            .accessibilityIdentifier("machines.usage")
        }
    }

    private var scaleSwitch: some View {
        SegmentedChoice(String(localized: "Quota Display", comment: "The quota cards' switch between what is left and what is used"), [
            (value: UsageWindows.PercentScale.remaining, label: String(localized: "Left [Usage Scale]", comment: "The quota cards show what is left of each window")),
            (value: UsageWindows.PercentScale.used, label: String(localized: "Used [Usage Scale]", comment: "The quota cards show what is used of each window")),
        ], selection: Binding(get: { choice.scale }, set: { choice.pick($0) }))
            .fixedSize()
            .accessibilityIdentifier("machines.usage.scale")
    }

    private func filterMenu(_ listed: [UsageAccount]) -> some View {
        Menu {
            ForEach(UsageWindows.providers(listed), id: \.self) { p in
                Toggle(UsageWindows.providerTitle(p), isOn: Binding(get: { !filter.hidden.contains(p) }, set: { filter.setShown($0, provider: p) }))
            }
        } label: {
            ThemedIcon(filter.hidden.isEmpty ? Theme.Icon.filter : Theme.Icon.filterActive)
        }
        .accessibilityLabel(String(localized: "Account types shown"))
        .accessibilityIdentifier("machines.usage.filter")
    }
}
