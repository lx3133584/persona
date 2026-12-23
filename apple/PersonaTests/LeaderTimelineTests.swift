import Foundation
import Testing
@testable import Persona
import PersonaModuleAPI
import PersonaWire

/// A direction's leader conversation in its two views (docs/apple/ios.md "Leader conversations"), read from the cases the
/// web reads too (`spec/fixtures/leader-timeline`, web `leader-timeline.fixture.test.ts`): change a rule on one side and
/// the other side's tests fail.
@MainActor struct LeaderTimelineTests {
    nonisolated struct Options: Decodable, Sendable {
        var live: Bool?
        var needs_you: Bool?
        var attention: Bool?
    }

    /// One visible row: a message or a card, a joined row with what it holds, or a round folded on a line of its own.
    nonisolated enum Row: Decodable, Equatable, Sendable, CustomStringConvertible {
        case shown(String)
        case fold([String])
        case line(String)

        private enum Key: String, CodingKey { case fold, line }

        init(from decoder: Decoder) throws {
            if let id = try? decoder.singleValueContainer().decode(String.self) { self = .shown(id); return }
            let box = try decoder.container(keyedBy: Key.self)
            if let ids = try box.decodeIfPresent([String].self, forKey: .fold) { self = .fold(ids) } else { self = .line(try box.decode(String.self, forKey: .line)) }
        }

        var description: String {
            switch self {
            case .shown(let id): id
            case .fold(let ids): "fold(" + ids.joined(separator: ", ") + ")"
            case .line(let id): "line(" + id + ")"
            }
        }
    }

    nonisolated struct Case: Decodable, Sendable, CustomTestStringConvertible {
        var name: String
        var options: Options?
        var items: [Item]
        var feed: [FeedItem]
        var rows: [Row]
        var testDescription: String { name }
    }

    nonisolated private struct Cases: Decodable { var cases: [Case] }

    nonisolated static func fixture(_ name: String) throws -> Data {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        return try Data(contentsOf: root.appending(path: "spec/fixtures/leader-timeline/\(name).json"))
    }

    nonisolated static let cases: [Case] = {
        do {
            var all = try JSON.decoder.decode(Cases.self, from: fixture("cases")).cases
            all.append(try JSON.decoder.decode(Case.self, from: fixture("conversation")))
            return all
        } catch {
            Issue.record("spec/fixtures/leader-timeline: \(error)")
            return []
        }
    }()

    /// How the owner may have set replies and the main chat to look. None of it may cost a leader conversation a line.
    nonisolated struct Look: Sendable, CustomTestStringConvertible {
        var testDescription: String
        /// Narration waits for the exchange to settle, or shows beside its work.
        var minimal = true
        /// The plain main-chat template (`NativeTemplateStore.plainMainChat`).
        var plain = false
        var roles = false
        /// Nil keeps thinking and steps in one work line; otherwise they are rows of their own, without these.
        var blocks: Set<MessageProcessBlock>?

        static let standard = Look(testDescription: "standard")
        static let all = [
            standard,
            Look(testDescription: "narration shown", minimal: false),
            Look(testDescription: "plain template", plain: true),
            Look(testDescription: "plain template, narration shown", minimal: false, plain: true),
            Look(testDescription: "collaboration roles", roles: true),
            Look(testDescription: "plain template, collaboration roles", plain: true, roles: true),
            Look(testDescription: "message blocks", blocks: []),
            Look(testDescription: "message blocks, thinking hidden", blocks: [.thinking]),
            Look(testDescription: "plain template, message blocks", plain: true, blocks: []),
        ]
    }

    private static let leader = "demo-leader", mainChat = "demo-main", side = "demo-side"

    /// The conversation as `ChatView.currentLines` draws it: the projection, then the timeline with its cards. `quiet`: its
    /// Background activity instead, which the plain template never touches.
    private func lines(_ c: Case, mode: LeaderTimelineMode? = .focused, look: Look = .standard, in conversation: String = Self.leader,
                       quiet: Bool = false, open: Set<String> = []) -> [ChatLine] {
        let blocks = ChatStore.rebuild(c.items, settled: nil).blocks
        let live = c.options?.live == true ? blocks.last.flatMap { if case .turn(let turn) = $0 { turn.id } else { nil } } : nil
        let plain = !quiet && ChatLines.takesPlainTemplate(look.plain, conversation: conversation, main: Self.mainChat, leaders: [Self.leader])
        let folds = ChatLines.foldsBackground(assistant: true, conversation: conversation, main: Self.mainChat, on: true, leaders: [Self.leader])
        var chat = ChatLines(openWork: [], foldSupervision: true, foldBackground: folds, main: conversation == Self.mainChat,
                             latestReplyNeedsAttention: c.options?.attention == true,
                             leaderTimeline: mode, plainTemplate: plain, waitsForOwner: c.options?.needs_you == true, openSupervision: open,
                             active: live != nil, minimalReplies: look.minimal)
        chat.collaborationRoles = look.roles
        chat.processLayout = look.blocks.map(layout)
        let presentation: ChatLines.Presentation = quiet ? .backgroundActivity : .timeline
        let projection = chat.projection(blocks, live: live, presentation: presentation)
        guard !quiet else {
            return ChatLines.mergeActivityFeed(projection.activity, projection.feed(ChatLines.drawnFeed(c.feed), for: presentation))
        }
        return chat.assistantTimeline(projection.timeline, feed: projection.feed(ChatLines.drawnFeed(c.feed), for: .timeline))
    }

    private func layout(hiding hidden: Set<MessageProcessBlock>) -> MessageProcessLayout {
        let region = MessageProcessBlock.registration(on: .iPhone)
        let baseline = UIPlacementBucket(scope: .init("global"), regionId: region.id, entries: MessageProcessBlock.allCases.map {
            .init(id: $0.id, binding: .init(hosts: ["ios"]), visibility: .pinned)
        })
        let chosen = UIPlacementBucket(scope: .init("ios:compact"), regionId: region.id,
                                       entries: hidden.map { .init(id: $0.id, visibility: .hidden) }, order: MessageProcessBlock.allCases.map(\.id))
        let projection = UIPlacementProjection(layout: .init(baseline: [baseline], overrides: [chosen]),
                                               recommendation: .init(baseline: [baseline]), scope: .iPhone, region: region)
        return MessageProcessLayout(projection, on: .iPhone)
    }

    private func short(_ id: String) -> String { String(id.prefix { $0 != "#" }) }

    /// The round's input, or the card.
    private func member(_ line: ChatLine) -> String {
        switch line.content {
        case .supervision(_, let trace, _, _): short(trace.flatMap(ChatLines.lineItems).first?.id ?? "?")
        case .feed(let item): item.id
        default: "?" + line.id
        }
    }

    /// What the owner sees, in the fixture's words. Work lines and day lines are not in it: they hide nothing.
    private func rows(_ lines: [ChatLine]) -> [Row] {
        lines.compactMap { line in
            switch line.content {
            case .backgroundGroup(let group): .fold(group.members.map(member))
            case .supervision: .line(member(line))
            case .row(.user(let item)), .row(.assistant(let item)), .row(.notice(let item)), .apiError(let item, _, _):
                isTurnInterrupt(item) ? nil : .shown(short(item.id))
            case .feed(let item): .shown(item.id)
            default: nil
            }
        }
    }

    /// Every item and card a line holds, opened or not.
    private func held(_ line: ChatLine) -> [String] {
        switch line.content {
        case .backgroundGroup(let group): group.members.flatMap(held)
        case .supervision(_, let trace, _, _): trace.flatMap(held)
        case .feed(let item): [item.id]
        case .workStep(_, .step(let step), _): ChatLines.transcriptItems(ChatRow.tools([step])).map(\.id)
        case .workStep(_, .text(let item), _): [item.id]
        default: ChatLines.lineItems(line).map(\.id)
        }
    }

    /// The words and cards of a conversation, which no view may lose.
    private func said(_ c: Case) -> [String] { c.items.filter { $0.kind == .text || $0.kind == .notice }.map(\.id) + c.feed.map(\.id) }

    @Test func sharedCasesAreRead() {
        #expect(Self.cases.count >= 40)
        #expect(Set(Self.cases.map(\.name)).count == Self.cases.count)
    }

    @Test(arguments: Look.all, cases) func focusedViewShowsTheSharedRows(_ look: Look, _ c: Case) {
        #expect(rows(lines(c, look: look)) == c.rows)
    }

    /// A chat is drawn from the phone's cache first: what the rules read survives it.
    @Test(arguments: cases) func aCachedChatShowsTheSharedRows(_ c: Case) throws {
        var cached = c
        cached.items = try JSON.decoder.decode([Item].self, from: JSON.encoder.encode(c.items))
        #expect(rows(lines(cached)) == c.rows)
    }

    /// Every item and card is on screen or inside a row that opens: nothing leaves the chat on the way.
    @Test(arguments: Look.all, cases) func nothingIsLeftOut(_ look: Look, _ c: Case) {
        for mode in [LeaderTimelineMode.focused, .full] {
            let kept = Set(lines(c, mode: mode, look: look).flatMap(held))
            #expect(said(c).filter { !kept.contains($0) } == [])
        }
    }

    // MARK: The main conversation in the plain template

    /// Its timeline and its Background activity together hold everything: a finished round is in one or the other.
    @Test(arguments: Look.all.filter(\.plain), cases) func thePlainMainChatLosesNothing(_ look: Look, _ c: Case) {
        let kept = Set((lines(c, mode: nil, look: look, in: Self.mainChat) + lines(c, mode: nil, look: look, in: Self.mainChat, quiet: true)).flatMap(held))
        #expect(said(c).filter { !kept.contains($0) } == [])
    }

    /// The rounds it has to place itself follow the shared rows: what those show is shown, and nothing else is folded. The
    /// main conversation shows more of its own accord (a relayed answer), and Background activity has the silent rounds.
    @Test(arguments: Look.all.filter(\.plain), cases) func thePlainMainChatFoldsByTheSharedRows(_ look: Look, _ c: Case) {
        var out: Set<String> = [], folded: Set<String> = [], alone: Set<String> = []
        for row in c.rows {
            switch row {
            case .shown(let id): out.insert(id)
            case .fold(let ids): folded.formUnion(ids)
            case .line(let id): alone.insert(id)
            }
        }
        let quiet = Set(lines(c, mode: nil, look: look, in: Self.mainChat, quiet: true).flatMap(held).map(short))
        let shown = lines(c, mode: nil, look: look, in: Self.mainChat)
        var ids: Set<String> = [], previous = false
        for (line, row) in shown.compactMap({ line in rows([line]).first.map { (line, $0) } }) {
            switch row {
            case .shown(let id): ids.insert(id)
            case .fold(let members): #expect(Set(members).isSubset(of: folded) && !previous, "one row for neighbours, of what the shared rows fold")
            case .line(let id):
                if case .supervision(_, _, true, _) = line.content { continue }
                #expect(alone.contains(id))
            }
            if case .fold = row { previous = true } else { previous = false }
        }
        #expect(out.subtracting(quiet).subtracting(ids) == [])
    }

    @Test(arguments: [
        // Supervision that ended with a reply, without one, or with a finish the hub refused: one row.
        ("handled_rounds_share_one_row", [Row.shown("own-1"), .shown("reply-1"), .fold(["sup-replied", "sup-tools", "sup-unfinished"]), .shown("patrol-1")]),
        ("assistant_answers_join_the_row", [.shown("own-1"), .shown("reply-1"), .fold(["answer-1", "answer-2", "sup-2", "answer-4"])]),
        // Supervision taken in while the owner's turn ran: the reply is the owner's.
        ("supervision_during_the_owners_turn", [.shown("own-1"), .shown("reply-1"), .fold(["sup-1"])]),
        ("supervision_after_a_first_word", [.shown("own-1"), .shown("first-1"), .shown("reply-1"), .fold(["sup-1"]), .shown("reply-2"), .fold(["sup-2"])]),
        ("supervision_during_supervision", [.shown("own-1"), .shown("reply-1"), .fold(["sup-1", "sup-2"])]),
        ("owner_speaks_during_supervision", [.fold(["sup-1"]), .shown("own-1"), .shown("reply-1"), .fold(["sup-2"])]),
        // For the owner, or in their way: out.
        ("a_pending_question", [.shown("sup-ask"), .shown("words-1")]),
        ("model_errors", [.shown("sup-answer"), .shown("error-1"), .shown("sup-notice"), .shown("error-2")]),
        ("safety_refusal", [.shown("sup-refused"), .shown("refusal-1")]),
        ("a_reply_that_needs_attention", [.fold(["sup-1"]), .shown("sup-2"), .shown("words-1")]),
        ("interrupted_round", [.line("sup-stopped")]),
        // A running round keeps its own line.
        ("a_running_round", [.shown("own-1"), .shown("reply-1"), .line("sup-2")]),
    ]) func thePlainMainChatKeepsARow(_ name: String, _ expected: [Row]) throws {
        let c = try #require(Self.cases.first { $0.name == name })
        for look in Look.all where look.plain {
            #expect(Array(rows(lines(c, mode: nil, look: look, in: Self.mainChat)).prefix(expected.count)) == expected)
        }
    }

    /// Opening its row, then the rounds in it, shows every item that was folded.
    @Test(arguments: cases) func thePlainMainChatOpensToEverything(_ c: Case) {
        let plain = Look(testDescription: "plain", plain: true)
        let groups = lines(c, mode: nil, look: plain, in: Self.mainChat).compactMap { line in
            if case .backgroundGroup(let group) = line.content { group } else { nil }
        }
        let rounds = groups.flatMap(\.members).filter { $0.leaderFold != nil }
        let opened = lines(c, mode: nil, look: plain, in: Self.mainChat, open: Set(groups.map(\.id)).union(rounds.map(\.id)))
        for line in groups.flatMap(\.members) { #expect(opened.contains { $0.id == line.id && $0.inBackgroundGroup }) }
        for round in rounds {
            guard case .supervision(_, let trace, _, _) = round.content else { continue }
            for child in trace { #expect(opened.contains { $0.inFoldedRound && $0.inBackgroundGroup && $0.id == child.id }) }
        }
    }

    /// The template changes nothing else: a leader conversation has every row in it, and without it the main conversation and
    /// the others have a line for each finished round.
    @Test(arguments: cases) func onlyThePlainTemplateJoins(_ c: Case) {
        let plain = Look(testDescription: "plain", plain: true)
        #expect(rows(lines(c, look: plain)) == c.rows)
        for conversation in [Self.mainChat, Self.side] {
            let usual = lines(c, mode: nil, in: conversation), joined = lines(c, mode: nil, look: plain, in: conversation)
            #expect(!usual.contains { if case .backgroundGroup = $0.content { true } else { $0.leaderFold != nil } })
            // What was on screen still is, in the same order: only finished rounds, the assistant's own cards and the
            // supervision that came in during the owner's turn are in rows now.
            let before = outside(usual)
            #expect(outside(joined).filter(before.contains) == before)
        }
    }

    /// The lines that are not of a background round, nor a card of the assistant's.
    private func outside(_ lines: [ChatLine]) -> [String] {
        lines.filter { line in
            switch line.content {
            case .supervision(_, _, let live, _): live
            case .backgroundGroup: false
            case .row(.user(let item)): !Supervision.opens(item)
            case .feed(let item): BackgroundCategory(item) == nil
            default: true
            }
        }.map(\.id)
    }

    /// Another session opened the turn, and the owner picked an option on a question asked there. What the assistant says of
    /// it stays in sight when supervision comes in between. A routine report is in the row, also when a subagent the round
    /// started reports after it.
    @Test(arguments: Look.all) func whatFollowsAPickInAnotherSessionsTurnStaysInSight(_ look: Look) throws {
        let shared = try #require(OwnerTimelineTests.cases.first { $0.name == "a_subagent_started_in_the_supervision_reports_after_the_answer" })
        var c = Case(name: shared.name, items: shared.items, feed: shared.feed, rows: [])
        c.items[0].from = "Example session"
        let after: [Row] = [.fold(["sup-1", "inbox-1"]), .shown("picked-1"), .shown("own-2"), .shown("reply-2")]
        #expect(rows(lines(c, look: look)) == [.shown("own-1")] + after)

        c.items.removeAll { $0.wake == true }
        let read = try #require(c.items.firstIndex { short($0.id) == "r1" })
        let picked = #"""
        [{"id": "r1#0", "seq": 2, "ts": "2026-12-22T09:02:00Z", "role": "assistant", "kind": "tool_use", "tool_use_id": "call-r1",
          "tool_name": "AskUserQuestion", "tool_input": {"questions": [{"question": "Publish it?", "header": "Publish", "multiSelect": false,
          "options": [{"label": "Publish", "description": "Now"}, {"label": "Wait", "description": "Later"}]}]}},
         {"id": "r1-result#0", "seq": 3, "ts": "2026-12-22T09:03:00Z", "role": "user", "kind": "tool_result", "tool_use_id": "call-r1",
          "text": "User has answered your questions: \"Publish it?\"=\"Publish\".", "outcome": {"status": "ok", "answers": {"Publish it?": "Publish"}}}]
        """#
        c.items.replaceSubrange(read...(read + 1), with: try JSON.decoder.decode([Item].self, from: Data(picked.utf8)))
        #expect(rows(lines(c, look: look)) == [.shown("own-1"), .shown("reply-1")] + after)
    }

    // MARK: Another assistant conversation in the plain template

    /// It has no Background activity: each word and card is in its timeline, once, on screen or in a row that opens.
    @Test(arguments: Look.all.filter(\.plain), cases) func aPlainSideChatHoldsEverythingOnce(_ look: Look, _ c: Case) {
        let ids = Set(said(c))
        #expect(lines(c, mode: nil, look: look, in: Self.side).flatMap(held).filter(ids.contains).sorted() == said(c).sorted())
        #expect(lines(c, mode: nil, look: look, in: Self.side, quiet: true).isEmpty)
    }

    /// Its finished supervision follows the shared rows. A round that ended with a reply is shown, as in its usual template.
    @Test(arguments: [
        ("handled_rounds_share_one_row", [Row.shown("own-1"), .shown("reply-1"), .fold(["sup-silent"]), .shown("sup-replied")]),
        ("supervision_during_the_owners_turn_without_a_reply", [.shown("own-1"), .fold(["sup-1"])]),
        ("cards_between_rounds", [.shown("own-1"), .shown("reply-1"), .shown("task-1"), .fold(["sup-1", "task-2", "sup-2"]), .shown("notice-1"), .fold(["answer-1", "sup-3"])]),
        // What the owner picked or said keeps the rounds around it apart.
        ("owner_answers_and_words_stay_out", [.fold(["sup-1"]), .shown("picked-1"), .fold(["answer-1", "sup-2"]), .shown("said-1"), .fold(["sup-3"]), .shown("relayed-1"), .fold(["sent-1", "sup-4"])]),
        // For the owner, or in their way: out. An interrupted and a running round keep their own lines.
        ("a_pending_question", [.fold(["sup-1"]), .shown("sup-ask"), .shown("words-1")]),
        ("interrupted_round", [.fold(["sup-1"]), .line("sup-stopped"), .fold(["sup-2"])]),
        ("a_running_round", [.shown("own-1"), .shown("reply-1"), .fold(["sup-1"]), .line("sup-2")]),
    ]) func aPlainSideChatKeepsARow(_ name: String, _ expected: [Row]) throws {
        let c = try #require(Self.cases.first { $0.name == name })
        for look in Look.all where look.plain {
            #expect(Array(rows(lines(c, mode: nil, look: look, in: Self.side)).prefix(expected.count)) == expected)
        }
    }

    @Test func thePlainTemplateLeavesALeaderWhole() {
        func applies(_ conversation: String, plain: Bool = true, leaders: Set<String> = [Self.leader]) -> Bool {
            ChatLines.takesPlainTemplate(plain, conversation: conversation, main: Self.mainChat, leaders: leaders)
        }
        #expect(applies(Self.mainChat) && applies(Self.mainChat, leaders: [Self.mainChat, Self.leader]) && applies(Self.side))
        #expect(!applies(Self.leader) && !applies(Self.mainChat, plain: false))
    }

    nonisolated struct Receipt: Decodable, Sendable, CustomTestStringConvertible {
        var tool: String
        var outcome: String
        var lang: String
        var held: Bool
        var text: String
        var testDescription: String { "\(tool) \(outcome) \(lang)" }
    }

    nonisolated private struct Receipts: Decodable { var receipts: [Receipt] }

    nonisolated static let receipts: [Receipt] = {
        do { return try JSON.decoder.decode(Receipts.self, from: fixture("notify-receipts")).receipts } catch {
            Issue.record("spec/fixtures/leader-timeline/notify-receipts.json: \(error)")
            return []
        }
    }()

    /// A background notice folds only on the hub's word that it kept it from the owner, in every language it says so.
    @Test(arguments: receipts) func aNoticeFollowsWhatTheHubDid(_ receipt: Receipt) throws {
        let pair = try #require(Self.cases.first { $0.name == "notices_the_hub_held" })
        let use = try #require(pair.items.firstIndex { $0.toolName == "mcp__persona__notify_user" })
        var c = pair
        c.items = Array(pair.items[(use - 1)...(use + 2)])
        c.items[1].toolName = "mcp__persona__" + receipt.tool
        c.items[2].text = receipt.text
        let input = short(c.items[0].id), reply = short(c.items[3].id)
        #expect(rows(lines(c)) == (receipt.held ? [.fold([input])] : [.shown(input), .shown(reply)]))
        c.items[2].isError = true
        #expect(rows(lines(c)) == [.shown(input), .shown(reply)], "a call that failed says nothing sure")
    }

    /// Full log folds nothing: every input, every last word and every card is a line, in the order it came.
    @Test(arguments: cases) func fullLogFoldsNothing(_ c: Case) {
        let shown = lines(c, mode: .full)
        #expect(!shown.contains { line in
            switch line.content {
            case .backgroundGroup, .supervision: true
            default: false
            }
        })
        let ids = Set(rows(shown).map(\.description))
        for input in c.items where input.role == "user" && input.kind == .text { #expect(ids.contains(short(input.id))) }
        for card in c.feed { #expect(ids.contains(card.id)) }
    }

    /// Opening a row lists its rounds and cards; opening those too shows every item that was folded.
    @Test(arguments: cases) func openedRowsHoldEverything(_ c: Case) {
        let closed = lines(c)
        let groups = closed.compactMap { line in if case .backgroundGroup(let group) = line.content { group } else { nil } }
        guard !groups.isEmpty else { return }
        let listed = lines(c, open: Set(groups.map(\.id)))
        for group in groups {
            for line in group.members { #expect(listed.contains { $0.id == line.id && $0.inBackgroundGroup }) }
        }
        let rounds = groups.flatMap(\.members).filter { $0.leaderFold != nil }
        let opened = lines(c, open: Set(groups.map(\.id)).union(rounds.map(\.id)))
        for round in rounds {
            guard case .supervision(_, let trace, _, _) = round.content else { continue }
            for child in trace { #expect(opened.contains { $0.inFoldedRound && $0.inBackgroundGroup && $0.id == child.id }) }
        }
    }

    @Test func rowsAreClosedUntilOpenedAndStayOpenAsHistoryLoads() throws {
        let c = try #require(Self.cases.first { $0.name == "handled_rounds_share_one_row" })
        func group(_ lines: [ChatLine]) -> BackgroundGroup? {
            lines.lazy.compactMap { line in if case .backgroundGroup(let group) = line.content { group } else { nil } }.first
        }
        let closed = try #require(group(lines(c)))
        #expect(!closed.open)
        // Opened while only its later rounds were loaded: the older ones join in front, and it stays open.
        var newer = c
        newer.items = Array(c.items.drop { short($0.id) != "sup-tools" })
        let opened = try #require(group(lines(newer)))
        #expect(opened.id != closed.id)
        #expect(try #require(group(lines(c, open: [opened.id]))).open)
        #expect(opened.openKeys.isSubset(of: closed.openKeys))
    }

    /// The conversations whose background rounds are joined into rows: a leader's Focused view, and the main one in the plain
    /// template.
    private func joined(_ c: Case, open: Set<String> = []) -> [(name: String, lines: [ChatLine])] {
        [("leader", lines(c, open: open)),
         ("plain main", lines(c, mode: nil, look: Look(testDescription: "plain", plain: true), in: Self.mainChat, open: open))]
    }

    private func groups(_ lines: [ChatLine]) -> [BackgroundGroup] {
        lines.compactMap { if case .backgroundGroup(let group) = $0.content { group } else { nil } }
    }

    private func days(_ lines: [ChatLine]) -> [Date] {
        lines.compactMap { if case .day(let day) = $0.content { day } else { nil } }
    }

    /// The case with its item (or card) at `at` moved to `time`, and everything else as far from it as before.
    private func moved(_ c: Case, _ at: Date, to time: Date) -> Case {
        var c = c
        let by = time.timeIntervalSince(at)
        for i in c.items.indices { c.items[i].ts = c.items[i].ts?.addingTimeInterval(by) }
        for i in c.feed.indices { c.feed[i].at = c.feed[i].at.addingTimeInterval(by) }
        return c
    }

    /// Asked at 23:59, supervision taken in at 23:59:30, answered at 00:00:30: its row goes below the answer, and yesterday
    /// is not begun again under today. Nor by a card of the owner's from before midnight, which is placed by that row.
    @Test func aRoundBelowAnAnswerPastMidnightKeepsTheDays() throws {
        let c = try #require(Self.cases.first { $0.name == "supervision_during_the_owners_turn" })
        let today = Calendar.current.startOfDay(for: try #require(c.items.first?.ts))
        let yesterday = try #require(Calendar.current.date(byAdding: .day, value: -1, to: today))
        var night = c
        night.items = c.items.filter { ["own-1", "sup-1", "reply-1"].contains(short($0.id)) }
        for (i, seconds) in [-60.0, -30, 30].enumerated() { night.items[i].ts = today.addingTimeInterval(seconds) }
        var carded = night
        carded.feed = [-40.0, -20].enumerated().map { i, seconds in
            FeedItem(id: "card-\(i)", conversation: "example", at: today.addingTimeInterval(seconds), kind: .notice, ref: nil, body: nil)
        }
        for (name, drawn) in joined(night) {
            #expect(rows(drawn) == [.shown("own-1"), .shown("reply-1"), .fold(["sup-1"])], "\(name)")
            #expect(days(drawn) == [yesterday, today], "\(name)")
            #expect(Set(drawn.map(\.id)).count == drawn.count, "\(name)")
            // Open, with its round open too: what is in it is no new day either.
            let group = try #require(groups(drawn).first)
            for (name, opened) in joined(night, open: Set([group.id] + group.members.map(\.id))) {
                #expect(opened.contains { $0.inFoldedRound } && days(opened) == [yesterday, today], "\(name), open")
                #expect(Set(opened.map(\.id)).count == opened.count, "\(name), open")
            }
        }
        for (name, drawn) in joined(carded) {
            #expect(rows(drawn).contains(.shown("card-0")) && rows(drawn).contains(.shown("card-1")), "\(name)")
            #expect(days(drawn) == [yesterday, today], "\(name), cards")
            #expect(Set(drawn.map(\.id)).count == drawn.count, "\(name), cards")
        }
    }

    /// Whichever message or card of a shared case midnight falls on, the days only go forward and no two lines share an id,
    /// closed or open.
    @Test(arguments: cases) func daysOnlyGoForwardWhereRoundsAreJoined(_ c: Case) throws {
        let midnight = Calendar.current.startOfDay(for: try #require(c.items.lazy.compactMap(\.ts).first))
        for at in Set(c.items.filter { $0.kind == .text }.compactMap(\.ts) + c.feed.map(\.at)) {
            let c = moved(c, at, to: midnight)
            let closed = joined(c), all = closed.flatMap { groups($0.lines) }
            for (name, lines) in closed + joined(c, open: Set(all.map(\.id) + all.flatMap(\.members).map(\.id))) {
                let days = days(lines)
                #expect(zip(days, days.dropFirst()).allSatisfy(<), "\(name), midnight at \(at)")
                #expect(Set(lines.map(\.id)).count == lines.count, "\(name), midnight at \(at)")
            }
        }
    }

    /// A clock that is ahead takes no day along: the lines after it still get theirs.
    @Test func aLineDatedAheadBeginsNoDay() throws {
        var c = try #require(Self.cases.first { $0.name == "supervision_during_the_owners_turn" })
        let first = try #require(c.items.firstIndex { $0.id.hasPrefix("own-1") })
        let day = Calendar.current.startOfDay(for: try #require(c.items.last?.ts))
        c.items[first].ts = Date.now.addingTimeInterval(7 * 86_400)
        for (name, drawn) in joined(c) { #expect(days(drawn) == [day], "\(name)") }
    }

    /// The reader stops at a joined row, then an older page brings rounds or a card that join it in front: the place is on
    /// the row still, before the list says again what is on screen and when it is saved and looked for later. It is on the
    /// row too when the older page is not loaded the next time.
    @Test(arguments: ["rounds", "a card"]) func aPlaceOnARowIsKeptAsOlderOnesJoinIt(_ page: String) throws {
        let cards = page == "a card"
        let whole = try #require(Self.cases.first { $0.name == (cards ? "assistant_answers_join_the_row" : "handled_rounds_share_one_row") })
        var newer = whole
        if cards {
            newer.items.removeAll { $0.seq <= 2 }
            newer.feed.removeFirst()
        } else {
            newer.items = Array(whole.items.drop { short($0.id) != "sup-tools" })
        }
        let scope = ChatReadingCheckpoint.Scope(session: SessionKey(machineID: "example-machine", sessionID: "example"), history: nil, clearFloor: nil)
        for (before, after) in zip(joined(newer), joined(whole)) {
            let row = try #require(groups(before.lines).first), grown = try #require(groups(after.lines).first)
            #expect(grown.members.count > row.members.count && grown.id != row.id, "\(before.name): older ones joined in front")
            // Saved, then looked for once the older page is there.
            #expect(after.lines.first { $0.keepsPlace(row.id) }?.id == grown.id, "\(before.name)")
            #expect(after.lines.filter { $0.keepsPlace(row.id) }.count == 1, "\(before.name)")
            // Left while the list still names the row as it was before the page.
            var reading = ChatReadingCheckpoint()
            reading.commit(before.lines, scope: scope, style: .assistant, visible: [row.id])
            reading.commit(after.lines, scope: scope, style: .assistant, visible: [row.id])
            reading.beginVisit()
            let left = reading.leave(scope: scope, nearNewest: false, landing: false)
            guard case .line(let saved, _) = left else { Issue.record("\(before.name): no place, \(String(describing: left))"); continue }
            #expect(after.lines.first { $0.keepsPlace(saved) }?.id == grown.id, "\(before.name)")
            reading.commit(after.lines, scope: scope, style: .assistant, visible: [grown.id])
            reading.beginVisit()
            guard case .line(let later, _) = reading.leave(scope: scope, nearNewest: false, landing: false) else { Issue.record("\(before.name): no place"); continue }
            #expect(before.lines.first { $0.keepsPlace(later) }?.id == row.id, "\(before.name): the older page not loaded")
            // Every other line is found by its own id alone.
            for line in after.lines where line.id != grown.id { #expect(after.lines.filter { $0.keepsPlace(line.id) }.map(\.id) == [line.id]) }
        }
    }

    /// The place left with only `visible` on screen, looked for as the chat loads in `steps`: the line found first, or none
    /// once the transcript is there without it (`ChatView.landEntry`).
    private func landing(_ left: [ChatLine], visible: [String], steps: [(lines: [ChatLine], transcript: Bool)]) -> ChatLine? {
        let scope = ChatReadingCheckpoint.Scope(session: SessionKey(machineID: "example-machine", sessionID: "example"), history: nil, clearFloor: nil)
        var reading = ChatReadingCheckpoint()
        reading.commit(left, scope: scope, style: .assistant, visible: visible)
        reading.beginVisit()
        guard case .line(let saved, _) = reading.leave(scope: scope, nearNewest: false, landing: false) else { return nil }
        for step in steps {
            if let line = step.lines.first(where: { $0.keepsPlace(saved) }) { return line }
            if step.transcript { return nil }
        }
        return nil
    }

    /// The transcript and the cards load apart, in any order: a place on a row that ends in a card of the assistant's is found
    /// in each. A row of cards alone is not there without them, so the place is on the line below it.
    @Test func aPlaceIsFoundWhicheverLoadsFirst() throws {
        let mixed = try #require(Self.cases.first { $0.name == "assistant_answers_join_the_row" })
        let alone = try #require(Self.cases.first { $0.name == "assistant_answers_alone_share_a_row" })
        for c in [mixed, alone] {
            var transcript = c, cards = c
            transcript.feed = []
            cards.items = []
            for ((all, transcript), cards) in zip(zip(joined(c), joined(transcript)), joined(cards)) {
                let row = try #require(groups(all.lines).first), at = try #require(all.lines.firstIndex { $0.id == row.id })
                if case .feed = row.members.last?.content {} else { Issue.record("\(c.name): the row does not end in a card") }
                let orders = [("transcript first", [(transcript.lines, true), (all.lines, true)]), ("cards first", [(cards.lines, false), (all.lines, true)]),
                              ("both", [(all.lines, true)])]
                for (order, steps) in orders {
                    let line = landing(all.lines, visible: all.lines[at...].map(\.id), steps: steps)
                    if row.hasRounds {
                        guard case .backgroundGroup(let found)? = line?.content else { Issue.record("\(all.name), \(order): no row"); continue }
                        #expect(!found.openKeys.isDisjoint(with: row.openKeys), "\(all.name), \(order)")
                    } else {
                        #expect(line?.id == all.lines[at + 1].id, "\(all.name), \(order), cards alone")
                    }
                }
            }
        }
    }

    /// Stopped in a row of cards alone, closed or open: the place is the chat line on screen; with none there, the one below
    /// the row, else the one above it, and with no chat line at all the newest. Never nothing, which would leave the place of
    /// an earlier visit.
    @Test func aStopAmongCardsAloneIsKeptByTheLineNextToThem() throws {
        let whole = try #require(Self.cases.first { $0.name == "assistant_answers_alone_share_a_row" })
        var last = whole, only = whole
        last.items = Array(whole.items.prefix(2))
        last.feed = Array(whole.feed.prefix(2))
        only.items = []
        only.feed = last.feed
        let scope = ChatReadingCheckpoint.Scope(session: SessionKey(machineID: "example-machine", sessionID: "example"), history: nil, clearFloor: nil)
        func left(_ lines: [ChatLine], visible: [String]) -> ChatReadingCheckpoint.Position? {
            var reading = ChatReadingCheckpoint()
            reading.commit(lines, scope: scope, style: .assistant, visible: visible)
            reading.beginVisit()
            return reading.leave(scope: scope, nearNewest: false, landing: false)
        }
        func line(_ lines: [ChatLine], _ id: String) throws -> ChatReadingCheckpoint.Position {
            .line(try #require(lines.first { short($0.id) == id }).id, history: nil)
        }
        let row = try #require(joined(whole).first.flatMap { groups($0.lines).first })
        #expect(!row.hasRounds)
        for open in [Set<String>(), [row.id]] {
            for (name, lines) in joined(whole, open: open) {
                let cards = lines.filter { $0.id == row.id || $0.inBackgroundGroup }.map(\.id)
                #expect(cards.count == (open.isEmpty ? 1 : 3), "\(name)")
                // The line below is on screen too, then not; then only the cards of the open row are, its header above.
                #expect(try left(lines, visible: cards + lines.suffix(5).map(\.id)) == line(lines, "own-2"), "\(name)")
                #expect(try left(lines, visible: cards) == line(lines, "own-2"), "\(name), the line below is off screen")
                #expect(try left(lines, visible: [cards[cards.count - 1]]) == line(lines, "own-2"), "\(name), the last card only")
            }
            for (name, lines) in joined(last, open: open) {
                let cards = lines.filter { $0.id == row.id || $0.inBackgroundGroup }.map(\.id)
                #expect(try left(lines, visible: cards) == line(lines, "reply-1"), "\(name), no line below")
            }
            for (name, lines) in joined(only, open: open) {
                #expect(!lines.isEmpty && left(lines, visible: lines.map(\.id)) == .newest, "\(name), no chat line")
            }
        }
    }

    /// A round still running can ask the owner and leave the row, so a place on the row is kept by its newest finished round;
    /// by the running one when it is alone.
    @Test func aPlaceOutlastsARunningRoundThatThenAsks() throws {
        let asked = try #require(Self.cases.first { $0.name == "a_pending_question" })
        var running = asked
        running.items = Array(asked.items.prefix { short($0.id) != "ask" })
        running.options = Options(live: true)
        var alone = running
        alone.items = Array(running.items.suffix(1))
        let before = lines(running), after = lines(asked), row = try #require(groups(before).first)
        #expect(rows(before) == [.fold(["sup-1", "sup-ask"])] && rows(after) == [.fold(["sup-1"]), .shown("sup-ask"), .shown("words-1")])
        #expect(landing(before, visible: [row.id], steps: [(after, true)])?.id == groups(after).first?.id)
        #expect(landing(before, visible: [row.id], steps: [(before, true)])?.id == row.id)
        let single = lines(alone), only = try #require(groups(single).first)
        #expect(only.live && landing(single, visible: [only.id], steps: [(single, true)])?.id == only.id)
    }

    /// New rounds at the other end leave the row's id as it was.
    @Test func aRowKeepsItsIdAsNewRoundsJoin() throws {
        let whole = try #require(Self.cases.first { $0.name == "handled_rounds_share_one_row" })
        var earlier = whole
        earlier.items = Array(whole.items.prefix { short($0.id) != "sup-unfinished" })
        for (before, after) in zip(joined(earlier), joined(whole)) {
            let row = try #require(groups(before.lines).first), grown = try #require(groups(after.lines).first)
            #expect(grown.members.count > row.members.count && grown.id == row.id, "\(before.name)")
        }
    }

    /// Two answers of the assistant's, opened, then the first round of the background: the row grows and stays open.
    @Test func anOpenRowOfAnswersStaysOpenWhenARoundJoins() throws {
        var c = try #require(Self.cases.first { $0.name == "assistant_answers_join_the_row" })
        func group(_ lines: [ChatLine]) -> BackgroundGroup? {
            lines.lazy.compactMap { line in if case .backgroundGroup(let group) = line.content { group } else { nil } }.first
        }
        let whole = c
        c.items.removeAll { $0.seq > 2 }
        c.feed = Array(c.feed.prefix(2))
        let answers = try #require(group(lines(c)))
        #expect(answers.members.count == 2)
        let grown = try #require(group(lines(whole, open: [answers.id])))
        #expect(grown.members.count > 2 && grown.open && grown.id == answers.id)
    }

    @Test func aRowSaysWhatItHolds() throws {
        func title(_ name: String) throws -> String {
            let c = try #require(Self.cases.first { $0.name == name })
            for line in lines(c) { if case .backgroundGroup(let group) = line.content { return group.title } }
            return ""
        }
        #expect(try title("relay_during_the_owners_turn") == String(localized: "Background report · \(BackgroundCategory.conversation.name)"))
        let parts = "\(BackgroundCategory.supervision.name) 2 · \(BackgroundCategory.answered.name) 4"
        #expect(try title("assistant_answers_join_the_row") == String(localized: "Background reports · \(6) (\(parts))"))
        #expect(try title("a_running_round") == String(localized: "Working in the background · \(2) reports"))
    }

    /// Streaming words belong to the newest round: they stay out of the chat while its row is closed.
    @Test func aClosedRowHidesWhatItsRunningRoundSays() throws {
        let c = try #require(Self.cases.first { $0.name == "a_running_round" })
        let closed = lines(c)
        #expect(ChatLines.hidesLiveSupervision(closed, open: []))
        let group = try #require(closed.lazy.compactMap { line in if case .backgroundGroup(let group) = line.content { group } else { nil } }.first)
        let round = try #require(group.members.last)
        let open: Set<String> = [group.id, round.id]
        #expect(!ChatLines.hidesLiveSupervision(lines(c, open: open), open: open))
        let owners = try #require(Self.cases.first { $0.name == "the_owners_work_goes_on" })
        #expect(!ChatLines.hidesLiveSupervision(lines(owners), open: []))
    }

    /// The main conversation and a leader conversation with folding off keep the lines they had.
    @Test func otherChatsAreUnchanged() throws {
        let c = try #require(Self.cases.first { $0.name == "handled_rounds_share_one_row" })
        #expect(!lines(c, mode: nil).contains { if case .backgroundGroup = $0.content { true } else { false } })
        #expect(lines(c, mode: nil).allSatisfy { $0.leaderFold == nil })
    }

    @Test func theViewIsKeptPerConversation() throws {
        let name = "leader-timeline-\(UUID().uuidString)"
        let defaults = try #require(UserDefaults(suiteName: name))
        defer { defaults.removePersistentDomain(forName: name) }
        let one = SessionKey(machineID: "example-machine", sessionID: "example-one"), two = SessionKey(machineID: "example-machine", sessionID: "example-two")
        let choice = LeaderTimelineChoice(defaults: defaults)
        #expect(choice.mode(one) == .focused)
        choice.set(.full, for: one)
        #expect(choice.mode(one) == .full)
        #expect(choice.mode(two) == .focused)
        #expect(LeaderTimelineChoice(defaults: defaults).mode(one) == .full)
        choice.set(.focused, for: one)
        #expect(LeaderTimelineChoice(defaults: defaults).mode(one) == .focused)
    }
}
