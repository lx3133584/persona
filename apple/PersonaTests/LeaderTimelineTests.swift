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

    private static let leader = "demo-leader"

    /// The conversation as `ChatView.currentLines` draws it: the projection, then the timeline with its cards.
    private func lines(_ c: Case, mode: LeaderTimelineMode? = .focused, look: Look = .standard, main: Bool = false,
                       open: Set<String> = []) -> [ChatLine] {
        let blocks = ChatStore.rebuild(c.items, settled: nil).blocks
        let live = c.options?.live == true ? blocks.last.flatMap { if case .turn(let turn) = $0 { turn.id } else { nil } } : nil
        let plain = ChatLines.leavesOutFinishedRounds(plainTemplate: look.plain, conversation: main ? "demo-main" : Self.leader,
                                                       main: "demo-main", leaders: [Self.leader])
        var chat = ChatLines(openWork: [], foldSupervision: true, foldBackground: true, main: main, latestReplyNeedsAttention: c.options?.attention == true,
                             leaderTimeline: mode, plainTemplate: plain, waitsForOwner: c.options?.needs_you == true, openSupervision: open,
                             active: live != nil, minimalReplies: look.minimal)
        chat.collaborationRoles = look.roles
        chat.processLayout = look.blocks.map(layout)
        let projection = chat.projection(blocks, live: live, presentation: .timeline)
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
        func held(_ line: ChatLine) -> [String] {
            switch line.content {
            case .backgroundGroup(let group): group.members.flatMap(held)
            case .supervision(_, let trace, _, _): trace.flatMap(held)
            case .feed(let item): [item.id]
            case .workStep(_, .step(let step), _): ChatLines.transcriptItems(ChatRow.tools([step])).map(\.id)
            case .workStep(_, .text(let item), _): [item.id]
            default: ChatLines.lineItems(line).map(\.id)
            }
        }
        for mode in [LeaderTimelineMode.focused, .full] {
            let kept = Set(lines(c, mode: mode, look: look).flatMap(held))
            let missing = c.items.filter { $0.kind == .text || $0.kind == .notice }.map(\.id) + c.feed.map(\.id)
            #expect(missing.filter { !kept.contains($0) } == [])
        }
    }

    /// The plain template leaves finished rounds out of the main conversation as before, and never out of a leader's.
    @Test func thePlainTemplateIsForTheMainConversation() throws {
        func hides(_ conversation: String, plain: Bool = true, leaders: Set<String> = [Self.leader]) -> Bool {
            ChatLines.leavesOutFinishedRounds(plainTemplate: plain, conversation: conversation, main: "demo-main", leaders: leaders)
        }
        #expect(hides("demo-main") && hides("demo-main", leaders: ["demo-main", Self.leader]) && hides("demo-side"))
        #expect(!hides(Self.leader) && !hides("demo-main", plain: false))
        let c = try #require(Self.cases.first { $0.name == "handled_rounds_share_one_row" })
        func finished(_ line: ChatLine) -> Bool { if case .supervision(_, _, let live, _) = line.content { !live } else { false } }
        let usual = lines(c, mode: nil, main: true), plain = lines(c, mode: nil, look: Look(testDescription: "plain", plain: true), main: true)
        #expect(usual.contains(where: finished))
        #expect(plain.map(\.id) == usual.filter { !finished($0) }.map(\.id))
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
