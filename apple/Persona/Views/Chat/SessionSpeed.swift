import Foundation

/// Codex's speeds, its native service tiers, by the web's rules (`web/src/lib/session-speed.ts`): which ones a chat can
/// be switched to, and which a new conversation can start at. Offered only where the model or the chat advertises them,
/// never from a model's name. Both clients run spec/fixtures/session-speed/cases.json.
nonisolated enum SessionSpeed {
    static let standard = "standard"

    struct Choice: Identifiable, Hashable, Sendable {
        /// `standard`, `fast`, `ultrafast`, or the native ID of one the app has no word for.
        var id: String
        /// What a request sends as `service_tier`.
        var tier: String
        /// The native name and words, for one the app has none for.
        var name: String? = nil
        var detail: String? = nil
    }

    /// A native tier's speed: `default` is Standard and `priority` is Fast.
    static func id(_ tier: String) -> String {
        switch tier {
        case "default": standard
        case "priority": "fast"
        default: tier
        }
    }

    /// The speeds in `tiers`, slowest first. An older hub lists Fast alone, with Standard understood. None when there is
    /// nothing besides Standard.
    static func choices(_ tiers: [SessionServiceTier]?) -> [Choice] {
        guard let tiers, !tiers.isEmpty else { return [] }
        var choices = [Choice(id: standard, tier: "default")]
        for tier in tiers where !tier.id.isEmpty {
            let id = id(tier.id)
            if let known = choices.firstIndex(where: { $0.id == id }) {
                choices[known].name = tier.name
                choices[known].detail = tier.description
                if id == standard { choices[known].tier = tiers.first { Self.id($0.id) == standard }?.id ?? "default" }
            } else {
                choices.append(Choice(id: id, tier: tier.id, name: tier.name, detail: tier.description))
            }
        }
        guard choices.count > 1 else { return [] }
        let order = [standard, "fast", "ultrafast"]
        let rank = { (choice: Choice) in order.firstIndex(of: choice.id) ?? order.count }
        return choices.enumerated().sorted { (rank($0.element), $0.offset) < (rank($1.element), $1.offset) }.map(\.element)
    }

    /// What a new Persona conversation on `model` can start at, with the tier its first message names.
    static func startChoices(_ model: AgentModel?) -> [Choice] {
        let known = choices(model?.serviceTiers).compactMap { choice -> Choice? in
            switch choice.id {
            case standard, "ultrafast": return choice
            case "fast": return Choice(id: choice.id, tier: "priority", name: choice.name, detail: choice.detail)
            default: return nil
            }
        }
        return known.count > 1 ? known : []
    }

    /// What New Agent can start a Codex at: the faster ones only. A computer refuses a start that names Standard
    /// (`checkStartServiceTier`), so with none picked the launcher's own speed stays.
    static func agentStartChoices(_ model: AgentModel?) -> [Choice] {
        startChoices(model).filter { $0.id != standard }
    }
}

nonisolated extension SessionModes.SpeedOption {
    /// A speed in the app's words; the native name for one it has none for.
    init(_ choice: SessionSpeed.Choice) {
        let faster = choice.id == "fast" || choice.id == "ultrafast", known = faster || choice.id == SessionSpeed.standard
        self.init(id: choice.id, tier: choice.tier,
                  title: known ? ModelProfilesLogic.tierSpeedLabel(choice.id) : choice.name.flatMap { $0.isEmpty ? nil : $0 } ?? choice.id,
                  detail: faster ? String(localized: "Uses more quota") : known ? "" : choice.detail ?? "",
                  symbol: Theme.Icon.topicPerformance)
    }
}

extension AppModel {
    /// Whether a new Persona conversation can be given a speed: the hub lists that its default manager takes one with a
    /// first message, and the conversation is that manager's, as a space's always is.
    func startsAtSpeed(inSpace: Bool) -> Bool {
        hubFeatures.contains("assistant_start_service_tier") && (inSpace || assistantManagerID == nil)
    }
}
