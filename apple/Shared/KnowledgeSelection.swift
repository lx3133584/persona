import Foundation
import PersonaWire

/// The knowledge base's selection (docs/assistant/knowledge.md "Selection"): the one document that decides what the hub
/// reads and stores from chats and documents, and for how many days (`GET` / `PUT /api/v1/kb/selection`, the whole
/// document each way). A per-item setting comes first; then the first priority level with a matching rule decides.
/// Optional values are left out when nil, which the hub reads as null. A PUT replaces the whole document, so what this
/// version does not know at any place in it is kept as it came (`rest`, `otherItems`) and sent back with every change.
nonisolated struct KBSelection: Codable, Hashable, Sendable {
    static let supportedVersion = 1
    /// Days of a rule, a per-item setting or a history import: 1…36500, or nil for the hub's retention setting.
    static let dayRange = 1...36500
    /// The messages around each of the owner's own that the mine rule keeps; nil is the hub's 50.
    static let contextRange = 0...200

    var version: Int
    var messages: KBSelectionRules
    var docs: KBSelectionRules
    var items: [KBSelectionItem]?
    /// How far back each source's history import goes. This page does not edit it; it is sent back as read.
    var history: [String: KBSelectionHistory]?
    /// The items of a kind this version does not know, by how many of `items` stand before them in the hub's list.
    var otherItems: [Int: [JSONValue]] = [:]
    var rest: [String: JSONValue] = [:]

    enum CodingKeys: String, CodingKey { case version, messages, docs, items, history }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        version = try c.decode(Int.self, forKey: .version)
        messages = try c.decode(KBSelectionRules.self, forKey: .messages)
        docs = try c.decode(KBSelectionRules.self, forKey: .docs)
        history = try c.decodeIfPresent([String: KBSelectionHistory].self, forKey: .history)
        rest = try unread(decoder, besides: CodingKeys.self)
        guard let all = try c.decodeIfPresent([ReadItem].self, forKey: .items) else { return }
        var known: [KBSelectionItem] = []
        for item in all {
            if let own = item.known { known.append(own) } else { otherItems[known.count, default: []].append(item.raw) }
        }
        items = known
    }

    private struct ReadItem: Decodable {
        var known: KBSelectionItem?
        var raw: JSONValue
        init(from decoder: Decoder) throws {
            raw = try JSONValue(from: decoder)
            let kind = raw["kind"]?.string ?? ""
            known = KBSelectionItem.Kind(rawValue: kind) == nil && !kind.isEmpty ? nil : try KBSelectionItem(from: decoder)
        }
    }

    func encode(to encoder: Encoder) throws {
        try rest.encode(to: encoder)
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(version, forKey: .version)
        try c.encode(messages, forKey: .messages)
        try c.encode(docs, forKey: .docs)
        try c.encodeIfPresent(history, forKey: .history)
        guard items != nil || !otherItems.isEmpty else { return }
        var list = c.nestedUnkeyedContainer(forKey: .items)
        for (place, item) in (items ?? []).enumerated() {
            for other in otherItems[place] ?? [] { try list.encode(other) }
            try list.encode(item)
        }
        for (place, others) in otherItems.sorted(by: { $0.key < $1.key }) where place >= items?.count ?? 0 {
            for other in others { try list.encode(other) }
        }
    }

    /// The rules for chat messages or the ones for documents.
    nonisolated enum Part: String, CaseIterable, Sendable {
        case messages, docs

        /// Every rule of the part, in the hub's default order.
        var ruleNames: [String] {
            switch self {
            case .messages: ["mentions", "mine", "dm", "group", "bot", "official", "muted", "collapsed", "done"]
            case .docs: ["mentions", "comment_mentions", "authored", "viewed"]
            }
        }
    }

    subscript(part: Part) -> KBSelectionRules {
        get { part == .messages ? messages : docs }
        set { if part == .messages { messages = newValue } else { docs = newValue } }
    }

    /// The hub's answer, refused when it is of another version or not made as this one is.
    static func read(_ data: Data) throws -> KBSelection {
        guard let selection = try? JSON.decoder.decode(KBSelection.self, from: data), selection.version == supportedVersion else {
            throw KBSelectionUnsupported()
        }
        return selection
    }

    /// Whether the document decides something the page does not show: an option, a rule or an item of a newer hub.
    var hasMore: Bool {
        if !rest.isEmpty || !otherItems.isEmpty || (items ?? []).contains(where: { !$0.rest.isEmpty }) { return true }
        return Part.allCases.contains { part in
            let rules = self[part]
            let own = Array(rules.rules.values) + (rules.sources ?? [:]).values.flatMap(\.values)
            return !rules.rest.isEmpty || own.contains { !$0.rest.isEmpty } || !Set(rules.rules.keys).isSubset(of: part.ruleNames)
        }
    }

    /// What the hub's validation accepts (`kb.Selection.Validate`): checked before every save, so a refused document
    /// is caught here with a sentence the user can act on. A rule only a newer hub knows may be there; every one this
    /// version knows has to be.
    var isValid: Bool {
        guard version == Self.supportedVersion else { return false }
        for part in Part.allCases {
            let names = part.ruleNames
            let rules = self[part]
            let flat = rules.order.flatMap { $0 }
            guard !rules.order.isEmpty, !rules.order.contains(where: \.isEmpty),
                  flat.count == Set(flat).count, Set(flat).isSuperset(of: names), Set(rules.rules.keys) == Set(flat) else { return false }
            guard rules.rules.allSatisfy({ Self.valid($1, named: $0, in: part) }) else { return false }
            guard (rules.sources ?? [:]).allSatisfy({ source, own in
                part == .messages && !source.isEmpty && !own.isEmpty && own.allSatisfy { Self.valid($1, named: $0, in: part) }
            }) else { return false }
        }
        var seen = Set<String>()
        for item in items ?? [] {
            guard !item.source.isEmpty, !item.id.isEmpty, item.read || !item.store, Self.validDays(item.days),
                  seen.insert(item.key).inserted else { return false }
        }
        return (history ?? [:]).allSatisfy { !$0.key.isEmpty && Self.validDays($0.value.backDays) }
    }

    static func validDays(_ days: Int?) -> Bool { days.map(dayRange.contains) ?? true }

    /// A rule this version does not know is the hub's to judge.
    private static func valid(_ rule: KBSelectionRule, named name: String, in part: Part) -> Bool {
        guard part.ruleNames.contains(name) else { return true }
        guard validDays(rule.days), validDays(rule.attachmentDays) else { return false }
        if part == .docs, rule.attachmentDays != nil { return false }
        if rule.includeAll != nil, part != .messages || name != "mentions" { return false }
        guard let context = rule.context else { return true }
        return part == .messages && ["mine", "mentions"].contains(name) && contextRange.contains(context)
    }

    // MARK: One source's own rules

    /// A source and its own rules, each in the place of the general one for that source's chats only.
    struct SourceRules: Identifiable, Hashable, Sendable {
        /// The source's id: `lark`, `imessage`.
        var id: String
        /// By the page's order of the rules, one a newer hub added last.
        var names: [String]
    }

    var sourceRules: [SourceRules] {
        let known = Part.messages.ruleNames
        return (messages.sources ?? [:]).sorted { $0.key < $1.key }.map { source, own in
            SourceRules(id: source, names: known.filter { own[$0] != nil } + own.keys.filter { !known.contains($0) }.sorted())
        }
    }

    /// Puts a rule in, a general one or one source's own, with what the document has there now and the page has no control
    /// for: what this version does not know, and the messages around a mention.
    mutating func setRule(_ name: String, in part: Part, source: String? = nil, to rule: KBSelectionRule) {
        let now = source.map { self[part].sources?[$0]?[name] } ?? self[part].rules[name]
        var rule = rule
        if let now {
            rule.rest = now.rest
            if name != "mine" { rule.context = now.context }
        }
        if let source { self[part].sources = (self[part].sources ?? [:]).merging([source: [name: rule]]) { $0.merging($1) { $1 } } }
        else { self[part].rules[name] = rule }
    }

    /// The source follows the general rule again. The hub refuses a source without rules.
    mutating func removeRule(_ name: String, source: String) {
        guard var sources = messages.sources, sources[source] != nil else { return }
        sources[source]?[name] = nil
        if sources[source]?.isEmpty == true { sources[source] = nil }
        messages.sources = sources.isEmpty ? nil : sources
    }

    // MARK: Priority levels

    /// The level a rule is in (0 is the highest priority), nil when the order does not name it.
    func level(of rule: String, in part: Part) -> Int? {
        self[part].order.firstIndex { $0.contains(rule) }
    }

    /// Swaps the level holding `rule` with its neighbour: `delta` -1 raises its priority, 1 lowers it.
    mutating func moveLevel(of rule: String, in part: Part, by delta: Int) {
        guard let from = level(of: rule, in: part) else { return }
        let to = from + delta
        guard self[part].order.indices.contains(to) else { return }
        self[part].order.swapAt(from, to)
    }

    /// Moves `rule` into the level above it (`joinPrevious`), or out of a shared level into one of its own right
    /// below. Nothing when there is no level above, or the rule is already alone.
    mutating func regroup(_ rule: String, in part: Part, joinPrevious: Bool) {
        var order = self[part].order
        guard let i = order.firstIndex(where: { $0.contains(rule) }) else { return }
        if joinPrevious ? (i == 0) : (order[i].count == 1) { return }
        order[i].removeAll { $0 == rule }
        if joinPrevious { order[i - 1].append(rule) } else { order.insert([rule], at: i + 1) }
        self[part].order = order.filter { !$0.isEmpty }
    }

    // MARK: Per-item settings

    func item(key: String) -> KBSelectionItem? { items?.first { $0.key == key } }

    /// Puts a per-item setting in, replacing the one of the same source, kind and id.
    mutating func setItem(_ item: KBSelectionItem) {
        var list = items ?? []
        if let i = list.firstIndex(where: { $0.key == item.key }) {
            var item = item
            item.rest = list[i].rest
            list[i] = item
        } else {
            list.append(item)
        }
        items = list
    }

    mutating func removeItem(key: String) {
        guard let i = items?.firstIndex(where: { $0.key == key }) else { return }
        items?.remove(at: i)
        otherItems = Dictionary(otherItems.sorted { $0.key < $1.key }.map { ($0 > i ? $0 - 1 : $0, $1) }, uniquingKeysWith: +)
    }
}

/// The hub's selection document cannot be edited by this version of the app.
nonisolated struct KBSelectionUnsupported: Error, Sendable {}

nonisolated struct KBSelectionRules: Codable, Hashable, Sendable {
    /// The levels, highest priority first; every rule is in exactly one.
    var order: [[String]]
    var rules: [String: KBSelectionRule]
    /// Rules of one source's own, by source and rule (messages only); the order stays the one above.
    var sources: [String: [String: KBSelectionRule]]?
    var rest: [String: JSONValue] = [:]

    enum CodingKeys: String, CodingKey { case order, rules, sources }
}

nonisolated extension KBSelectionRules {
    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        order = try c.decode([[String]].self, forKey: .order)
        rules = try c.decode([String: KBSelectionRule].self, forKey: .rules)
        sources = try c.decodeIfPresent([String: [String: KBSelectionRule]].self, forKey: .sources)
        rest = try unread(decoder, besides: CodingKeys.self)
    }

    func encode(to encoder: Encoder) throws {
        try rest.encode(to: encoder)
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(order, forKey: .order)
        try c.encode(rules, forKey: .rules)
        try c.encodeIfPresent(sources, forKey: .sources)
    }
}

/// One rule. `attachmentDays` only on message rules (the hub refuses it on a document rule), `includeAll` only on
/// mentions, `context` on mine, and on mentions, where the page has no field for it.
nonisolated struct KBSelectionRule: Codable, Hashable, Sendable {
    var on: Bool
    var days: Int?
    var attachmentDays: Int?
    var includeAll: Bool?
    var context: Int?
    var rest: [String: JSONValue] = [:]

    enum CodingKeys: String, CodingKey {
        case on, days, context
        case attachmentDays = "attachment_days"
        case includeAll = "include_all"
    }
}

nonisolated extension KBSelectionRule {
    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        on = try c.decode(Bool.self, forKey: .on)
        days = try c.decodeIfPresent(Int.self, forKey: .days)
        attachmentDays = try c.decodeIfPresent(Int.self, forKey: .attachmentDays)
        includeAll = try c.decodeIfPresent(Bool.self, forKey: .includeAll)
        context = try c.decodeIfPresent(Int.self, forKey: .context)
        rest = try unread(decoder, besides: CodingKeys.self)
    }

    func encode(to encoder: Encoder) throws {
        try rest.encode(to: encoder)
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(on, forKey: .on)
        try c.encodeIfPresent(days, forKey: .days)
        try c.encodeIfPresent(attachmentDays, forKey: .attachmentDays)
        try c.encodeIfPresent(includeAll, forKey: .includeAll)
        try c.encodeIfPresent(context, forKey: .context)
    }
}

/// The setting of one chat or document, before every rule.
nonisolated struct KBSelectionItem: Codable, Hashable, Sendable {
    nonisolated enum Kind: String, Codable, Sendable { case chat, doc }

    /// What the hub does with the item: nothing at all, what the rules say (a chat: only the owner's own messages
    /// and mentions), or everything.
    nonisolated enum Mode: String, CaseIterable, Sendable { case skip, rules, all }

    var source: String
    var kind: Kind
    /// The source's stable id: a chat id, a document token.
    var id: String
    var name: String?
    var read: Bool
    var store: Bool
    var days: Int?
    var rest: [String: JSONValue] = [:]

    enum CodingKeys: String, CodingKey { case source, kind, id, name, read, store, days }

    /// Its identity in the document: one setting per source, kind and id.
    var key: String { [source, kind.rawValue, id].joined(separator: "\u{1F}") }

    var mode: Mode {
        get { !read ? .skip : store ? .all : .rules }
        set {
            read = newValue != .skip
            store = newValue == .all
            if newValue != .all { days = nil } // days only count for an item stored whole
        }
    }
}

nonisolated extension KBSelectionItem {
    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        source = try c.decode(String.self, forKey: .source)
        kind = try c.decode(Kind.self, forKey: .kind)
        id = try c.decode(String.self, forKey: .id)
        name = try c.decodeIfPresent(String.self, forKey: .name)
        read = try c.decode(Bool.self, forKey: .read)
        store = try c.decode(Bool.self, forKey: .store)
        days = try c.decodeIfPresent(Int.self, forKey: .days)
        rest = try unread(decoder, besides: CodingKeys.self)
    }

    func encode(to encoder: Encoder) throws {
        try rest.encode(to: encoder)
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(source, forKey: .source)
        try c.encode(kind, forKey: .kind)
        try c.encode(id, forKey: .id)
        try c.encodeIfPresent(name, forKey: .name)
        try c.encode(read, forKey: .read)
        try c.encode(store, forKey: .store)
        try c.encodeIfPresent(days, forKey: .days)
    }
}

/// One source's history import. `rest` holds the rules of its own a source may have for it (`messages`).
nonisolated struct KBSelectionHistory: Codable, Hashable, Sendable {
    var backDays: Int?
    var rest: [String: JSONValue] = [:]
    enum CodingKeys: String, CodingKey { case backDays = "back_days" }
}

nonisolated extension KBSelectionHistory {
    init(from decoder: Decoder) throws {
        backDays = try decoder.container(keyedBy: CodingKeys.self).decodeIfPresent(Int.self, forKey: .backDays)
        rest = try unread(decoder, besides: CodingKeys.self)
    }

    func encode(to encoder: Encoder) throws {
        try rest.encode(to: encoder)
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encodeIfPresent(backDays, forKey: .backDays)
    }
}

/// The object's members `Key` does not name, as the hub sent them: they go back with the ones it does.
private nonisolated func unread<Key: CodingKey>(_ decoder: Decoder, besides _: Key.Type) throws -> [String: JSONValue] {
    try [String: JSONValue](from: decoder).filter { Key(stringValue: $0.key) == nil }
}

extension APIClient {
    /// 503 while the manager cannot read it; `KBSelectionUnsupported` when this version cannot edit what came back.
    func kbSelection() async throws -> KBSelection {
        try KBSelection.read(try await request("GET", "/api/v1/kb/selection"))
    }

    /// Replaces the whole document; 400 when the hub refuses it, 403 from a read-only device.
    func setKBSelection(_ selection: KBSelection) async throws -> KBSelection {
        try KBSelection.read(try await request("PUT", "/api/v1/kb/selection", body: selection))
    }
}
