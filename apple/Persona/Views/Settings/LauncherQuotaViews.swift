import SwiftUI
import PersonaWire

#if os(iOS)
/// A single quota window for the current assistant's launcher, using the same report as the details page: the one closest
/// to its end, which the hub picks (`LauncherQuotaAnswer.tightest`; an older one leaves it to the rule here).
nonisolated struct LauncherQuotaSummary: Equatable, Sendable {
    let gateway: String
    let window: LauncherQuota.Window
    /// The hub's number and level for it, said as they are; nil from an older hub.
    var shown: LauncherQuota.Shown?

    init?(_ answer: LauncherQuotaAnswer) {
        guard answer.unsupported != true, let quota = answer.quota else { return nil }
        gateway = quota.gatewayName
        if let tightest = answer.tightest {
            window = tightest.window
            shown = tightest
            return
        }
        let poolWindows = (quota.pools ?? []).flatMap { pool in
            (pool.windows ?? []) + (pool.models ?? []).flatMap(\.windows)
        }
        let windows = (quota.budget ?? []) + poolWindows
        guard let window = windows.filter({ window in
            guard let ratio = window.usedRatio else { return false }
            return ratio.isFinite && ratio >= 0
        }).max(by: { ($0.usedRatio ?? 0) < ($1.usedRatio ?? 0) }) else { return nil }
        self.window = window
    }

    nonisolated struct Request: Equatable, Sendable {
        let group: String
        let manager: String?
        let launcher: String

        @MainActor init?(_ model: AppModel) {
            guard !model.isDemo, model.assistantManagerOffline == nil, let hub = model.hub,
                  let launcher = model.assistantConfig?.launcher, !launcher.isEmpty else { return nil }
            self.group = hub.group
            self.manager = model.assistantManagerID
            self.launcher = launcher
        }

        @MainActor func load(in model: AppModel) async -> LauncherQuotaSummary? {
            guard self == Request(model), let api = model.api(group)?.manager(manager),
                  let answer = try? await api.launcherQuota(launcher) else { return nil }
            return LauncherQuotaSummary(answer)
        }
    }
}

struct LauncherQuotaSettingsCard: View {
    let summary: LauncherQuotaSummary
    let launcher: String

    var body: some View {
        SettingsListLink(value: SettingsPage.launcherQuota(launcher)) {
            VStack(alignment: .leading, spacing: Theme.Space.xs) {
                Text("Quota · \(summary.gateway)")
                    .font(Theme.Font.labelStrong)
                    .lineLimit(1)
                QuotaWindowRow(window: summary.window, shown: summary.shown, showsReset: false)
            }
            .padding(.vertical, Theme.Space.xs)
        }
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("settings-v2-quota")
    }
}
#endif

/// Settings › Model › a launcher › Quota (docs/integrations/launchers.md「Quota」): what its key may still spend at its gateway, as a quota plugin
/// read it (titled with the gateway name the hub sends) —
/// a budget on the key, each account / provider it draws on with its windows (5 hr, weekly, monthly…), and the key's own use.
/// Read by the hub (a Persona launcher) or by a machine that has the launcher (a ~/.zshrc one: the key stays there).
struct LauncherQuotaSection: View {
    @Environment(AppModel.self) private var model
    private let requestScope = AssistantSettingsRequestScope(AppModel.shared)
    var name: String
    @State private var answer: LauncherQuotaAnswer?
    @State private var loading = false
    @State private var failed: String?

    var body: some View {
        Section {
            if let failed {
                Label(failed, systemImage: Theme.Icon.error).font(Theme.Font.label).foregroundStyle(Theme.danger)
            } else if let a = answer {
                if let q = a.quota { report(q) } else {
                    Text(a.error ?? String(localized: "Couldn't read quota")).font(Theme.Font.label).foregroundStyle(.secondary)
                }
            } else {
                HStack(spacing: Theme.Space.s) {
                    ProgressView()
                    Text("Reading quota…").font(Theme.Font.label).foregroundStyle(.secondary)
                }
            }
        } header: {
            HStack {
                Text(answer?.quota.map { String(localized: "Quota · \($0.gatewayName)") } ?? String(localized: "Quota"))
                Spacer()
                if answer?.unsupported != true {
                    Button { Task { await load(refresh: true) } } label: {
                        if loading { ProgressView().controlSize(.mini) } else { ThemedIcon(Theme.Icon.retry) }
                    }
                    .disabled(loading)
                    .accessibilityLabel("Refresh Quota")
                }
            }
        } footer: {
            if let a = answer, a.quota != nil {
                Text(footer(a))
            }
        }
        .task { await load(refresh: false) }
    }

    @ViewBuilder private func report(_ q: LauncherQuota) -> some View {
        if let note = q.note { Text(note).font(Theme.Font.label).foregroundStyle(.secondary) }
        ForEach(q.budget ?? [], id: \.label) { w in QuotaWindowRow(window: w) }
        ForEach(q.pools ?? [], id: \.name) { p in QuotaPoolRow(pool: p) }
        if let usage = q.usage, !usage.isEmpty {
            VStack(alignment: .leading, spacing: Theme.Space.xs) {
                Text("Usage for This Key").font(Theme.Font.labelStrong).foregroundStyle(.secondary)
                ForEach(usage, id: \.label) { u in
                    LabeledContent(u.label) {
                        Text(QuotaText.usage(u)).font(Theme.Font.caption.monospacedDigit()).foregroundStyle(.secondary)
                    }
                    .font(Theme.Font.caption)
                }
            }
            .padding(.vertical, Theme.Space.xxs)
        }
        if (q.pools ?? []).isEmpty, (q.budget ?? []).isEmpty, q.note == nil {
            Text("This key has no quota limit.").font(Theme.Font.label).foregroundStyle(.secondary)
        }
    }

    private func footer(_ a: LauncherQuotaAnswer) -> String {
        var parts: [String] = []
        if let k = a.quota?.keyName, !k.isEmpty { parts.append(String(localized: "Key name on the gateway: \(k)")) }
        if let m = a.machine, !m.isEmpty { parts.append(String(localized: "Read by \(model.machine(model.hubRef(m))?.name ?? m), and the key never leaves that computer")) }
        if let t = a.checkedAt { parts.append(String(localized: "Checked \(WhenText.text(of: t)); opening again within a minute reuses this result")) }
        return parts.joined(separator: String(localized: "; ", comment: "Separator between footer sentences")) + String(localized: "。", comment: "Sentence-ending period after the quota footer")
    }

    private func load(refresh: Bool) async {
        guard let api = requestScope.api(model) else { return }
        loading = true
        defer { loading = false }
        do {
            answer = try await api.launcherQuota(name, refresh: refresh)
            failed = nil
        } catch {
            if let shown = error.shown { failed = shown }
        }
    }
}

/// An account or provider: its name and state, then its windows; per-model windows folded under it.
struct QuotaPoolRow: View {
    var pool: LauncherQuota.Pool
    @State private var showModels = false

    /// Something wrong with it (cooling down, used up, unreadable); "no quota interface" is just how it is.
    private var trouble: Bool { !["available", "ok", "unsupported", nil].contains(pool.state) }

    var body: some View {
        VStack(alignment: .leading, spacing: Theme.Space.s) {
            HStack(spacing: Theme.Space.sm) {
                Text(pool.name).font(Theme.Font.secondaryStrong).lineLimit(1)
                Spacer(minLength: Theme.Space.s)
                if let d = pool.detail, !d.isEmpty {
                    Text(d).font(Theme.Font.label).foregroundStyle(trouble ? Theme.cautionText : Color.secondary).lineLimit(2)
                        .multilineTextAlignment(.trailing)
                }
            }
            ForEach(pool.windows ?? [], id: \.label) { w in QuotaWindowRow(window: w) }
            if let models = pool.models, !models.isEmpty {
                DisclosureSection(isExpanded: $showModels) {
                    ForEach(models, id: \.model) { m in
                        VStack(alignment: .leading, spacing: Theme.Space.xs) {
                            Text(m.model).font(Theme.Font.label.monospaced()).foregroundStyle(.secondary).lineLimit(1)
                            ForEach(m.windows, id: \.label) { w in QuotaWindowRow(window: w) }
                        }
                    }
                } label: {
                    Text("By Model (\(models.count))").font(Theme.Font.caption).lineLimit(1)
                }
            }
        }
        .padding(.vertical, Theme.Space.xxs)
    }
}

/// One window: its name, how much is used (of what), a bar, when it resets.
struct QuotaWindowRow: View {
    var window: LauncherQuota.Window
    /// The hub's number and level for the window, where it picked it: never worked out again here.
    var shown: LauncherQuota.Shown?
    var showsReset = true

    /// How much is used (0…1), for the bar; nil: not known.
    var used: Double? {
        if let shown { return Double(100 - shown.remainingPercent) / 100 }
        return window.usedRatio.flatMap { $0.isFinite ? $0 : nil }
    }
    var amount: String { QuotaText.amount(window, usedPercent: shown.map { 100 - $0.remainingPercent }) }
    /// "calm", "caution" or "danger".
    var level: String { shown?.level ?? QuotaText.level(used ?? 0, exhausted: window.exhausted == true) }

    var body: some View {
        VStack(alignment: .leading, spacing: Theme.Space.xs) {
            HStack(spacing: Theme.Space.sm) {
                Text(window.label).font(Theme.Font.caption).lineLimit(1)
                Spacer(minLength: Theme.Space.s)
                Text(amount).font(Theme.Font.caption.monospacedDigit())
                    .foregroundStyle(window.exhausted == true ? Theme.danger : Color.secondary).lineLimit(1)
            }
            if let used {
                ProgressView(value: min(max(used, 0), 1))
                    .tint(QuotaText.tint(level))
                    .accessibilityLabel(Text(window.label))
                    .accessibilityValue(Text(QuotaText.percentUsed(used) ?? amount))
            }
            if showsReset, let reset = window.resetsAt {
                Text(QuotaText.reset(reset)).font(Theme.Font.label).foregroundStyle(.tertiary).lineLimit(1)
            }
        }
    }
}

/// What a launcher has left of its week, beside it in New Agent's list (the web's launcher rail).
struct LauncherWeeklyQuotaLabel: View {
    var weekly: LauncherQuota.Shown

    var body: some View {
        let left = UsageWindows.shownText(remaining: Double(weekly.remainingPercent), scale: .remaining)
        Text(verbatim: "\(weekly.window.label) · \(left)")
            .font(Theme.Font.label.monospacedDigit())
            .foregroundStyle(weekly.level == "danger" ? Theme.danger : weekly.level == "caution" ? Theme.cautionText : Color.secondary)
            .lineLimit(1).fixedSize()
            .accessibilityIdentifier("launcher.weeklyQuota")
    }
}

/// How quota numbers read.
enum QuotaText {
    /// A window's level where the hub says none.
    static func level(_ ratio: Double, exhausted: Bool) -> String {
        if exhausted || ratio >= 0.9 { return "danger" }
        return ratio >= 0.7 ? "caution" : "calm"
    }

    static func tint(_ level: String) -> Color {
        level == "danger" ? Theme.danger : level == "caution" ? Theme.caution : Theme.accent
    }

    /// "64% used", "6401 / 10000", "$2,100 / $3,000", "Used up". `usedPercent`: the hub's own number for the window.
    static func amount(_ w: LauncherQuota.Window, usedPercent: Int? = nil) -> String {
        if w.exhausted == true && (usedPercent == 100 || (w.usedRatio ?? 1) >= 1) { return String(localized: "Used up") }
        switch w.unit {
        case "usd":
            if let u = w.used, let l = w.limit { return "$\(money(u)) / $\(money(l))" }
        case "tokens":
            if let u = w.used, let l = w.limit { return String(localized: "\(count(u)) / \(count(l)) token") }
        case "requests":
            if let u = w.used, let l = w.limit { return String(localized: "\(count(u)) / \(count(l)) requests") }
        case "credits":
            if let u = w.used, let l = w.limit { return "\(count(u)) / \(count(l))" }
        default: break
        }
        if let usedPercent { return percentUsed(usedPercent) }
        return w.usedRatio.flatMap(percentUsed) ?? "—"
    }

    static func percentUsed(_ ratio: Double) -> String? {
        Int(exactly: (ratio * 100).rounded()).map(percentUsed)
    }

    static func percentUsed(_ percent: Int) -> String { String(localized: "\(percent)% used") }

    static func usage(_ u: LauncherQuota.Usage) -> String {
        var s = String(localized: "\(count(Double(u.requests))) requests · \(count(Double(u.tokens))) tokens")
        if let c = u.costUSD { s += " · $\(money(c))" }
        return s
    }

    static func reset(_ d: Date) -> String {
        d.timeIntervalSinceNow <= 0 ? String(localized: "Reset") : String(localized: "Resets \(d.formatted(.dateTime.month().day().hour().minute()))")
    }

    /// A quota row's counts, tokens and the requests and credits beside them, in the token format (12K, 340M) in every
    /// language, so a line never mixes ten-thousands with K (docs/design/DESIGN_SYSTEM.md "Token counts").
    static func count(_ v: Double) -> String {
        guard v.isFinite, abs(v) < 9e18 else { return "—" }
        return TokenFormat.count(Int64(v.rounded()))
    }

    static func money(_ v: Double) -> String { v >= 100 ? String(format: "%.0f", v) : String(format: "%.2f", v) }
}
