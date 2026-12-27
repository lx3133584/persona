import Foundation
import Testing
@testable import Persona
import PersonaWire

/// Settings › Knowledge Selection (`KBSelection`, `KnowledgeSelectionModel`) without the page.
@MainActor struct KnowledgeSelectionTests {
    private struct Boom: Error {}

    /// The document a hub answers with before anything was saved (the hub's `kb.Defaults`), nulls as it writes them.
    private static let defaults = #"""
    {"version":1,
     "messages":{"order":[["mentions","mine"],["dm"],["group"],["bot"],["official"],["muted"],["collapsed"],["done"]],
      "rules":{"mentions":{"on":true,"days":null,"attachment_days":null,"include_all":true},
               "mine":{"on":true,"days":null,"attachment_days":null,"context":50},
               "dm":{"on":true,"days":null,"attachment_days":null},
               "group":{"on":false,"days":null,"attachment_days":null},
               "bot":{"on":false,"days":null,"attachment_days":null},
               "official":{"on":false,"days":null,"attachment_days":null},
               "muted":{"on":false,"days":null,"attachment_days":null},
               "collapsed":{"on":false,"days":null,"attachment_days":null},
               "done":{"on":false,"days":null,"attachment_days":null}}},
     "docs":{"order":[["mentions","comment_mentions"],["authored"],["viewed"]],
      "rules":{"mentions":{"on":true,"days":null},"comment_mentions":{"on":true,"days":null},
               "authored":{"on":true,"days":null},"viewed":{"on":true,"days":null}}},
     "items":[],"history":{}}
    """#

    private func selection() throws -> KBSelection { try KBSelection.read(Data(Self.defaults.utf8)) }

    private func json(_ selection: KBSelection) throws -> [String: Any] {
        try #require(try JSONSerialization.jsonObject(with: JSON.encoder.encode(selection)) as? [String: Any])
    }

    private func model(_ start: KBSelection, saved: @escaping (KBSelection) -> Void = { _ in }) -> KnowledgeSelectionModel {
        var hub = start
        return KnowledgeSelectionModel(deps: .init(load: { hub }, save: { hub = $0; saved($0); return $0 },
                                                   entries: { _ in [] }, meta: { _, _ in nil }))
    }

    // MARK: The document

    @Test func readsTheHubsDefaults() throws {
        let s = try selection()
        #expect(s.isValid && s.version == 1)
        #expect(s.messages.order.first == ["mentions", "mine"] && s.messages.rules["mentions"]?.includeAll == true)
        #expect(s.messages.rules["mine"]?.context == 50 && s.messages.rules["group"]?.on == false)
        #expect(s.docs.rules.count == 4 && s.items == [] && s.history == [:])
    }

    /// The hub refuses a field it does not know (`DisallowUnknownFields`), so a document rule never carries the
    /// options only a message rule has, and nothing unset is sent as a value.
    @Test func sendsOnlyTheFieldsEachRuleHas() throws {
        var s = try selection()
        s.docs.rules["viewed"]?.days = 30
        s.messages.rules["group"] = KBSelectionRule(on: true, days: 90, attachmentDays: 7)
        let out = try json(s)
        let docs = try #require((out["docs"] as? [String: Any])?["rules"] as? [String: [String: Any]])
        #expect(Set(docs["viewed"]!.keys) == ["on", "days"] && docs["viewed"]?["days"] as? Int == 30)
        #expect(Set(docs["authored"]!.keys) == ["on"])
        let messages = try #require((out["messages"] as? [String: Any])?["rules"] as? [String: [String: Any]])
        #expect(Set(messages["group"]!.keys) == ["on", "days", "attachment_days"])
        #expect(Set(messages["mentions"]!.keys) == ["on", "include_all"] && Set(messages["mine"]!.keys) == ["on", "context"])
        let back = try KBSelection.read(JSON.encoder.encode(s))
        #expect(back == s)
    }

    @Test func aPerItemSettingKeepsItsWireNames() throws {
        var s = try selection()
        s.setItem(KBSelectionItem(source: "lark", kind: .chat, id: "oc_1", name: "Team", read: true, store: true, days: 14))
        s.history = ["lark": KBSelectionHistory(backDays: 60)]
        let out = try json(s)
        let item = try #require((out["items"] as? [[String: Any]])?.first)
        #expect(item["source"] as? String == "lark" && item["kind"] as? String == "chat" && item["id"] as? String == "oc_1")
        #expect(item["read"] as? Bool == true && item["store"] as? Bool == true && item["days"] as? Int == 14)
        #expect(((out["history"] as? [String: Any])?["lark"] as? [String: Any])?["back_days"] as? Int == 60)
    }

    /// Another version, or a document not made as this one is, is not opened for editing.
    @Test func refusesADocumentItCannotRead() throws {
        let newer = Self.defaults.replacingOccurrences(of: #""version":1"#, with: #""version":2"#)
        #expect(throws: KBSelectionUnsupported.self) { try KBSelection.read(Data(newer.utf8)) }
        #expect(throws: KBSelectionUnsupported.self) { try KBSelection.read(Data(#"{"items":[],"tags":[]}"#.utf8)) }
        let words = Self.defaults.replacingOccurrences(of: #""context":50"#, with: #""context":"fifty""#)
        #expect(throws: KBSelectionUnsupported.self) { try KBSelection.read(Data(words.utf8)) }
    }

    /// A PUT replaces the whole document: what this version does not know, wherever it is and null or not, goes back as it came.
    @Test func sendsBackWhatItDoesNotKnow() throws {
        func whole(_ text: String, _ comment: Comment) throws {
            let read = try KBSelection.read(Data(text.utf8))
            #expect(read.isValid, comment)
            let sent = try JSON.decoder.decode(JSONValue.self, from: JSON.encoder.encode(read))
            let came = try JSON.decoder.decode(JSONValue.self, from: Data(text.utf8))
            // Known options that are null are left out; an unknown null stays.
            #expect(sent == Self.without(["days", "attachment_days", "back_days"], came), comment)
        }
        try whole(Self.defaults, "nothing unknown")
        func with(_ part: String, _ more: String) -> String { Self.defaults.replacingOccurrences(of: part, with: more) }
        try whole(with(#""items":[]"#, #""items":[],"labels":{"lark":{"on":true}},"later":null"#), "at the top")
        try whole(with(#""context":50"#, #""context":50,"threads":null"#), "in a rule")
        try whole(with(#""docs":{"order""#, #""docs":{"mode":"strict","order""#), "beside the rules")
        try whole(with(#""items":[]"#, #""items":[{"source":"lark","kind":"chat","id":"oc_1","read":true,"store":false,"later":null}]"#), "in an item")
        try whole(with(#""items":[]"#, #""items":[{"source":"lark","kind":"thread","id":"om_1","mute":true}]"#), "an item of another kind")
        let chats = ["1", "2"].map { #"{"source":"lark","kind":"chat","id":"oc_\#($0)","read":true,"store":false}"# }
        let threads = ["1", "2", "3", "4"].map { #"{"source":"lark","kind":"thread","id":"om_\#($0)"}"# }
        let list = [threads[0], chats[0], threads[1], threads[2], chats[1], threads[3]].joined(separator: ",")
        try whole(with(#""items":[]"#, "\"items\":[\(list)]"), "items of another kind among the ones it knows, in their order")
        try whole(with(#""history":{}"#, #""history":{"lark":{"back_days":30,"messages":{"order":[["dm"]]}}}"#), "in the history")
        try whole(with(#"["done"]]"#, #"["done"],["threads"]]"#).replacingOccurrences(of: #""rules":{"mentions":{"on":true,"days":null,"a"#, with: #""rules":{"threads":{"on":true},"mentions":{"on":true,"days":null,"a"#), "a rule")
        try whole(with(#""include_all":true"#, #""include_all":true,"context":3"#), "the messages around a mention")
    }

    private static func without(_ keys: Set<String>, _ v: JSONValue) -> JSONValue {
        switch v {
        case .object(let o): .object(o.filter { !(keys.contains($0.key) && $0.value == .null) }.mapValues { without(keys, $0) })
        case .array(let a): .array(a.map { without(keys, $0) })
        default: v
        }
    }

    /// An open sheet holds a rule as it was: saving it does not undo what another device did to an option the sheet lacks.
    @Test func aSheetSavesOnlyItsOwnFields() throws {
        let opened = try #require(try selection().messages.rules["mentions"])
        var now = try selection()
        now.messages.rules["mentions"]?.rest = ["ignore_bot_senders": .bool(true)]
        var draft = opened
        draft.days = 30
        now.setRule("mentions", in: .messages, to: draft)
        #expect(now.messages.rules["mentions"]?.days == 30 && now.messages.rules["mentions"]?.rest == ["ignore_bot_senders": .bool(true)])
        // The messages around a mention have no field in the sheet either; the ones around yours do.
        now.messages.rules["mentions"]?.context = 7
        draft.context = 3
        now.setRule("mentions", in: .messages, to: draft)
        #expect(now.messages.rules["mentions"]?.context == 7)
        var mine = try #require(now.messages.rules["mine"])
        mine.context = 20
        now.setRule("mine", in: .messages, to: mine)
        #expect(now.messages.rules["mine"]?.context == 20)
    }

    /// Adding or removing one setting leaves the others where they were, the ones of a kind this version does not know too.
    @Test func aRemovedSettingLeavesTheOthersInOrder() throws {
        let list = [("chat", "a"), ("thread", "x"), ("chat", "b"), ("thread", "y")].map { #"{"source":"lark","kind":"\#($0)","id":"\#($1)","read":true,"store":false}"# }
        let text = Self.defaults.replacingOccurrences(of: #""items":[]"#, with: "\"items\":[\(list.joined(separator: ","))]")
        func ids(_ edit: (inout KBSelection) -> Void) throws -> [String] {
            var s = try KBSelection.read(Data(text.utf8))
            edit(&s)
            let sent = try JSON.decoder.decode(JSONValue.self, from: JSON.encoder.encode(s))
            return (sent["items"]?.array ?? []).compactMap { $0["id"]?.string }
        }
        func chat(_ id: String) -> KBSelectionItem { KBSelectionItem(source: "lark", kind: .chat, id: id, read: true, store: true) }
        #expect(try ids { $0.removeItem(key: chat("a").key) } == ["x", "b", "y"])
        #expect(try ids { $0.removeItem(key: chat("b").key) } == ["a", "x", "y"])
        #expect(try ids { $0.setItem(chat("b")) } == ["a", "x", "b", "y"])
        #expect(try ids { $0.setItem(chat("c")) } == ["a", "x", "b", "y", "c"])
    }

    /// The note at the top of the page is for what the page has no control for, not for the hub's defaults.
    @Test func saysWhenThereIsMore() throws {
        #expect(try !selection().hasMore)
        for more in [#""context":50,"threads":true"#, #""context":50,"threads":null"#] {
            #expect(try KBSelection.read(Data(Self.defaults.replacingOccurrences(of: #""context":50"#, with: more).utf8)).hasMore)
        }
    }

    @Test func validatesWhatTheHubWould() throws {
        let base = try selection()
        func invalid(_ edit: (inout KBSelection) -> Void) -> Bool {
            var s = base
            edit(&s)
            return !s.isValid
        }
        #expect(invalid { $0.messages.rules["dm"]?.days = 0 })
        #expect(invalid { $0.messages.rules["dm"]?.attachmentDays = 36501 })
        #expect(invalid { $0.docs.rules["viewed"]?.attachmentDays = 3 })
        #expect(invalid { $0.messages.rules["dm"]?.includeAll = true })
        #expect(invalid { $0.messages.rules["dm"]?.context = 5 })
        #expect(invalid { $0.messages.rules["mine"]?.context = 201 })
        #expect(invalid { $0.messages.rules["dm"] = nil })
        #expect(invalid { $0.messages.order.removeLast() })
        #expect(invalid { $0.messages.order[0].append("dm") })
        #expect(invalid { $0.items = [KBSelectionItem(source: "lark", kind: .chat, id: "a", read: false, store: true)] })
        #expect(invalid { $0.items = [KBSelectionItem(source: "", kind: .chat, id: "a", read: true, store: false)] })
        #expect(invalid {
            let item = KBSelectionItem(source: "lark", kind: .doc, id: "a", read: true, store: false)
            $0.items = [item, item]
        })
        #expect(invalid { $0.history = ["lark": KBSelectionHistory(backDays: 0)] })
        #expect(invalid { $0.messages.sources = ["lark": [:]] }) // the hub wants the source gone instead
        #expect(invalid { $0.messages.sources = ["lark": ["dm": KBSelectionRule(on: true, days: 0)]] })
        #expect(invalid { $0.docs.sources = ["lark": ["viewed": KBSelectionRule(on: true)]] })
        #expect(!invalid { $0.messages.sources = ["lark": ["dm": KBSelectionRule(on: true, days: 9)]] })
        #expect(!invalid { $0.messages.rules["mentions"]?.context = 5 })
        #expect(!invalid { $0.messages.rules["mine"]?.context = 0 })
        #expect(!invalid { $0.messages.rules["dm"]?.days = 36500 })
        // What a rule only a newer hub knows may have is for that hub to say.
        let newer = KBSelectionRule(on: true, days: 0, includeAll: true, context: 500)
        #expect(!invalid { $0.messages.sources = ["lark": ["threads": newer]] })
        #expect(!invalid { $0.messages.order.append(["threads"]); $0.messages.rules["threads"] = newer })
    }

    // MARK: Priority levels

    @Test func movesALevelByItsRule() throws {
        var s = try selection()
        s.moveLevel(of: "group", in: .messages, by: -1)
        #expect(Array(s.messages.order.prefix(3)) == [["mentions", "mine"], ["group"], ["dm"]])
        s.moveLevel(of: "mine", in: .messages, by: 1)
        #expect(Array(s.messages.order.prefix(3)) == [["group"], ["mentions", "mine"], ["dm"]])
        s.moveLevel(of: "group", in: .messages, by: -1) // already first
        s.moveLevel(of: "done", in: .messages, by: 1) // already last
        s.moveLevel(of: "nothing", in: .messages, by: 1)
        #expect(s.messages.order.first == ["group"] && s.messages.order.last == ["done"] && s.isValid)
        let untouched = try selection().docs
        #expect(s.docs == untouched)
    }

    @Test func regroupsARule() throws {
        var s = try selection()
        s.regroup("dm", in: .messages, joinPrevious: true)
        #expect(s.messages.order.first == ["mentions", "mine", "dm"] && s.messages.order.count == 7)
        s.regroup("mine", in: .messages, joinPrevious: false)
        #expect(Array(s.messages.order.prefix(2)) == [["mentions", "dm"], ["mine"]] && s.messages.order.count == 8)
        let before = s
        s.regroup("mentions", in: .messages, joinPrevious: true) // nothing above the first level
        s.regroup("mine", in: .messages, joinPrevious: false) // already alone
        #expect(s == before && s.isValid)
        s.regroup("comment_mentions", in: .docs, joinPrevious: false)
        #expect(s.docs.order == [["mentions"], ["comment_mentions"], ["authored"], ["viewed"]] && s.isValid)
    }

    // MARK: Per-item settings

    @Test func aSettingIsOnePerSourceKindAndID() throws {
        var s = try selection()
        s.setItem(KBSelectionItem(source: "lark", kind: .chat, id: "a", read: true, store: false))
        s.setItem(KBSelectionItem(source: "lark", kind: .doc, id: "a", read: true, store: false))
        s.setItem(KBSelectionItem(source: "telegram", kind: .chat, id: "a", read: true, store: false))
        s.setItem(KBSelectionItem(source: "lark", kind: .chat, id: "a", read: false, store: false))
        #expect(s.items?.count == 3 && s.items?.first?.read == false && s.isValid)
        s.removeItem(key: KBSelectionItem(source: "lark", kind: .doc, id: "a", read: true, store: false).key)
        #expect(s.items?.map(\.source) == ["lark", "telegram"])
    }

    @Test func aModeIsReadAndStore() {
        var item = KBSelectionItem(source: "lark", kind: .chat, id: "a", read: true, store: true, days: 30)
        #expect(item.mode == .all)
        item.mode = .rules
        #expect(item.read && !item.store && item.days == nil)
        item.mode = .skip
        #expect(!item.read && !item.store && item.mode == .skip)
        item.mode = .all
        #expect(item.read && item.store)
    }

    @Test func picksAChatByItsSourceAndADocumentByItsID() throws {
        let chat = KBEntry(kind: "chats", id: "lark-oc-1", name: "Team", relevance: 0)
        let meta: JSONValue = ["source": "lark", "source_id": "oc_1", "kind": "group", "id": "lark-oc-1"]
        let item = try KnowledgeSelectionText.item(for: chat, kind: .chat, meta: meta)
        #expect(item == KBSelectionItem(source: "lark", kind: .chat, id: "oc_1", name: "Team", read: true, store: false))
        #expect(throws: KnowledgeSelectionPickError.notSelectable) {
            try KnowledgeSelectionText.item(for: chat, kind: .chat, meta: ["source": "mail", "source_id": "t1", "kind": "mail"])
        }
        #expect(throws: KnowledgeSelectionPickError.noIdentity) {
            try KnowledgeSelectionText.item(for: chat, kind: .chat, meta: ["source": "lark", "kind": "group"])
        }
        let doc = KBEntry(kind: "docs", id: "doc1", name: "", relevance: 0)
        let picked = try KnowledgeSelectionText.item(for: doc, kind: .doc, meta: ["source": "lark", "id": "tok"])
        #expect(picked == KBSelectionItem(source: "lark", kind: .doc, id: "tok", read: true, store: false))
        #expect(throws: KnowledgeSelectionPickError.noIdentity) { try KnowledgeSelectionText.item(for: doc, kind: .doc, meta: ["id": "tok"]) }
        #expect(throws: KnowledgeSelectionPickError.noIdentity) { try KnowledgeSelectionText.item(for: doc, kind: .doc, meta: nil) }
    }

    @Test func aNumberFieldIsBlankAWholeNumberInRangeOrInvalid() {
        #expect(KnowledgeSelectionText.number("", in: KBSelection.dayRange) == .blank)
        #expect(KnowledgeSelectionText.number("  ", in: KBSelection.dayRange) == .blank)
        #expect(KnowledgeSelectionText.number(" 30 ", in: KBSelection.dayRange) == .value(30))
        #expect(KnowledgeSelectionText.number("0", in: KBSelection.contextRange) == .value(0))
        for bad in ["0", "36501", "-1", "1.5", "ten", "３０", "99999999999999999999"] {
            #expect(KnowledgeSelectionText.number(bad, in: KBSelection.dayRange) == .invalid, "\(bad)")
        }
    }

    // MARK: The model

    @Test func aChangeIsShownAndSavedAtOnce() async throws {
        var saved: [KBSelection] = []
        let m = model(try selection()) { saved.append($0) }
        #expect(m.selection == nil)
        await m.load()
        await m.setRule("group", in: .messages, on: true)
        #expect(saved.count == 1 && saved.last?.messages.rules["group"]?.on == true)
        #expect(m.selection == saved.last && m.error == nil && !m.saving)
        await m.setRule("group", in: .messages, on: true) // already on: nothing to save
        #expect(saved.count == 1)
    }

    /// Another device saved since this page read the document: the change goes onto what the hub has now.
    @Test func aChangeGoesOntoWhatTheHubHasNow() async throws {
        var hub = try selection()
        var saved: [KBSelection] = []
        let m = KnowledgeSelectionModel(deps: .init(load: { hub }, save: { hub = $0; saved.append($0); return $0 },
                                                    entries: { _ in [] }, meta: { _, _ in nil }))
        await m.load()
        hub.messages.rules["bot"]?.on = true
        hub.setItem(KBSelectionItem(source: "lark", kind: .chat, id: "a", read: false, store: false))
        await m.moveLevel(of: "group", in: .messages, by: -1)
        let now = try #require(saved.last)
        #expect(now.messages.rules["bot"]?.on == true && now.items?.count == 1)
        #expect(Array(now.messages.order.prefix(3)) == [["mentions", "mine"], ["group"], ["dm"]] && m.selection == now)
    }

    /// Undo puts back what was removed, not what this page had read before another device changed it.
    @Test func undoPutsBackWhatTheHubHad() async throws {
        var hub = try selection()
        let read = KBSelectionItem(source: "lark", kind: .chat, id: "a", read: true, store: false)
        hub.setItem(read)
        hub.messages.sources = ["lark": ["mentions": KBSelectionRule(on: true, context: 3)]]
        let m = KnowledgeSelectionModel(deps: .init(load: { hub }, save: { hub = $0; return $0 }, entries: { _ in [] }, meta: { _, _ in nil }))
        await m.load()
        var newer = KBSelectionRule(on: true, context: 7)
        newer.rest = ["ignore_bot_senders": .bool(true)]
        hub.messages.sources = ["lark": ["mentions": newer]]
        hub.items?[0].days = 30
        let was = hub
        let rule = try #require(await m.removeRule("mentions", source: "lark"))
        let item = try #require(await m.removeItem(read))
        #expect(hub.messages.sources == nil && hub.items?.isEmpty == true)
        #expect(await m.setRule("mentions", in: .messages, source: "lark", to: rule))
        #expect(await m.setItem(item))
        #expect(hub == was)
        #expect(await m.removeItem(KBSelectionItem(source: "lark", kind: .doc, id: "z", read: true, store: false)) == nil)
    }

    /// A source's rules are titled with the hub's name for it, as on the web, and never with its id while there is a name.
    /// The names are only read when a source has rules; when they can't be, the page is no worse for it.
    @Test func aSourceIsCalledWhatTheHubCallsIt() async throws {
        var ruled = try selection()
        ruled.messages.sources = ["imessage": ["group": KBSelectionRule(on: true)], "lark": ["group": KBSelectionRule(on: true)]]
        var reads = 0
        var answer: Result<[HubConnector], Error> = .success([HubConnector(id: "imessage", name: "iMessage", status: "connected")])
        func page(_ start: KBSelection) -> KnowledgeSelectionModel {
            KnowledgeSelectionModel(deps: .init(load: { start }, save: { $0 }, entries: { _ in [] }, meta: { _, _ in nil },
                                                connectors: { reads += 1; return try answer.get() }))
        }
        let m = page(ruled)
        await m.load()
        #expect(m.sourceName("imessage") == "iMessage")
        #expect(m.sourceName("lark") == SentText.connectorName("lark"))
        answer = .failure(APIError(status: 502, message: "bad gateway"))
        await m.load()
        #expect(m.sourceName("imessage") == "iMessage" && m.error == nil)
        let unread = page(ruled)
        await unread.load()
        #expect(unread.sourceName("imessage") == "imessage" && unread.selection != nil && unread.error == nil)
        #expect(reads == 3)
        await page(try selection()).load()
        #expect(reads == 3)
    }

    @Test func aLateRefreshCannotReplaceANewerSave() async throws {
        let start = try selection()
        var loads = 0
        var refreshStarted: CheckedContinuation<Void, Never>?
        var finishRefresh: CheckedContinuation<KBSelection, Never>?
        let m = KnowledgeSelectionModel(deps: .init(load: {
            loads += 1
            if loads == 2 {
                refreshStarted?.resume()
                return await withCheckedContinuation { finishRefresh = $0 }
            }
            return start
        }, save: { $0 }, entries: { _ in [] }, meta: { _, _ in nil }))
        await m.load()
        let refreshing = Task { await m.load() }
        await withCheckedContinuation { (started: CheckedContinuation<Void, Never>) in refreshStarted = started }
        await m.setRule("group", in: .messages, on: true)
        #expect(m.selection?.messages.rules["group"]?.on == true)
        finishRefresh?.resume(returning: start)
        await refreshing.value
        #expect(m.selection?.messages.rules["group"]?.on == true)
    }

    @Test func anOldHubDuringAnEditRetiresTheEditor() async throws {
        let start = try selection()
        var loads = 0
        let duringRead = KnowledgeSelectionModel(deps: .init(load: {
            loads += 1
            if loads == 1 { return start }
            throw APIError(status: 404, message: "unknown kind")
        }, save: { $0 }, entries: { _ in [] }, meta: { _, _ in nil }))
        await duringRead.load()
        await duringRead.setRule("group", in: .messages, on: true)
        #expect(duringRead.selection == nil && duringRead.unsupported == .hub && duringRead.error == nil)

        let duringSave = KnowledgeSelectionModel(deps: .init(load: { start }, save: { _ in
            throw APIError(status: 404, message: "unknown kind")
        }, entries: { _ in [] }, meta: { _, _ in nil }))
        await duringSave.load()
        await duringSave.setRule("group", in: .messages, on: true)
        #expect(duringSave.selection == nil && duringSave.unsupported == .hub && duringSave.error == nil)
    }

    @Test func aFailedSavePutsTheOldValueBack() async throws {
        let start = try selection()
        let m = KnowledgeSelectionModel(deps: .init(load: { start }, save: { _ in throw APIError(status: 403, message: "read-only device") },
                                                    entries: { _ in [] }, meta: { _, _ in nil }))
        await m.load()
        let ok = await m.setItem(KBSelectionItem(source: "lark", kind: .chat, id: "a", read: false, store: false))
        #expect(!ok && m.selection == start && m.error?.contains("read-only device") == true && !m.saving)
    }

    @Test func anInvalidChangeIsNotSent() async throws {
        var saves = 0
        let m = model(try selection()) { _ in saves += 1 }
        await m.load()
        let start = try selection()
        let ok = await m.setRule("dm", in: .messages, to: KBSelectionRule(on: true, days: 0))
        #expect(!ok && saves == 0 && m.error != nil && m.selection == start)
    }

    @Test func aHubWithoutTheSelectionSaysSo() async {
        let old = KnowledgeSelectionModel(deps: .init(load: { throw APIError(status: 404, message: "unknown kind") }, save: { $0 },
                                                      entries: { _ in [] }, meta: { _, _ in nil }))
        await old.load()
        #expect(old.unsupported == .hub && old.selection == nil && old.error == nil)
        let newer = KnowledgeSelectionModel(deps: .init(load: { throw KBSelectionUnsupported() }, save: { $0 },
                                                        entries: { _ in [] }, meta: { _, _ in nil }))
        await newer.load()
        let ok = await newer.setItem(KBSelectionItem(source: "lark", kind: .chat, id: "a", read: false, store: false))
        #expect(newer.unsupported == .document && newer.selection == nil && !ok)
    }

    @Test func aReadThatFailsSaysWhyAndNothingCanBeSaved() async {
        var saves = 0
        let m = KnowledgeSelectionModel(deps: .init(load: { throw Boom() }, save: { saves += 1; return $0 },
                                                    entries: { _ in [] }, meta: { _, _ in nil }))
        await m.load()
        #expect(m.selection == nil && m.error != nil && m.unsupported == nil)
        await m.setRule("group", in: .messages, on: true)
        #expect(saves == 0)
    }

    @Test func anEntryThatHasASettingOpensIt() async throws {
        var start = try selection()
        let kept = KBSelectionItem(source: "lark", kind: .chat, id: "oc_1", name: "Team", read: true, store: true, days: 30)
        start.setItem(kept)
        let m = KnowledgeSelectionModel(deps: .init(
            load: { start }, save: { $0 }, entries: { _ in [] },
            meta: { _, id in ["source": "lark", "source_id": .string(id == "known" ? "oc_1" : "oc_2"), "kind": "group"] }))
        await m.load()
        let known = try await m.item(for: KBEntry(kind: "chats", id: "known", name: "Team", relevance: 0), kind: .chat)
        #expect(known == kept)
        let fresh = try await m.item(for: KBEntry(kind: "chats", id: "other", name: "Other", relevance: 0), kind: .chat)
        #expect(fresh.id == "oc_2" && fresh.mode == .rules && fresh.days == nil)
    }
}
