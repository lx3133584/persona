import Foundation
import Testing
@testable import Persona
import PersonaModuleAPI
import PersonaWire

/// What the owner said or chose stays in the main conversation's timeline while the rounds around it go to Background
/// activity (docs/apple/ios.md "Quiet supervision rounds"), read from the cases the web reads too
/// (`spec/fixtures/owner-timeline`, web `owner-timeline.fixture.test.ts`): change a rule on one side and the other side's
/// tests fail.
@MainActor struct OwnerTimelineTests {
    nonisolated struct Case: Decodable, Sendable, CustomTestStringConvertible {
        nonisolated struct Options: Decodable, Sendable { var live: Bool? }
        var name: String
        var options: Options?
        var items: [Item]
        var feed: [FeedItem]
        /// What is the owner's, each once, in the order it is on screen, outside every folded row.
        var timeline: [String]
        /// What only Background activity holds.
        var background: [String]
        /// What nobody sees without opening something, wherever it is.
        var folded: [String]?
        var testDescription: String { name }
    }

    nonisolated private struct Cases: Decodable { var cases: [Case] }

    nonisolated static let cases: [Case] = {
        do {
            let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            return try JSON.decoder.decode(Cases.self, from: Data(contentsOf: root.appending(path: "spec/fixtures/owner-timeline/cases.json"))).cases
        } catch {
            Issue.record("spec/fixtures/owner-timeline: \(error)")
            return []
        }
    }()

    private static let mainChat = "demo-main"

    /// A conversation as `ChatView.currentLines` draws it, or its Background activity.
    private func lines(_ c: Case, plain: Bool, in conversation: String = Self.mainChat, quiet: Bool = false) -> [ChatLine] {
        let blocks = ChatStore.rebuild(c.items, settled: nil).blocks
        let live = c.options?.live == true ? blocks.last.flatMap { if case .turn(let turn) = $0 { turn.id } else { nil } } : nil
        let main = conversation == Self.mainChat
        let chat = ChatLines(openWork: [], foldSupervision: true,
                             foldBackground: ChatLines.foldsBackground(assistant: true, conversation: conversation, main: Self.mainChat, on: true),
                             main: main,
                             plainTemplate: !quiet && ChatLines.takesPlainTemplate(plain, conversation: conversation, main: Self.mainChat, leaders: []),
                             active: live != nil, minimalReplies: true)
        let presentation: ChatLines.Presentation = quiet ? .backgroundActivity : .timeline
        let projection = chat.projection(blocks, live: live, presentation: presentation)
        let feed = projection.feed(ChatLines.drawnFeed(c.feed), for: presentation)
        return quiet ? ChatLines.mergeActivityFeed(projection.activity, feed) : chat.assistantTimeline(projection.timeline, feed: feed)
    }

    private func short(_ id: String) -> String { String(id.prefix { $0 != "#" }) }

    /// The messages, replies and cards on screen without opening anything.
    private func shown(_ lines: [ChatLine]) -> [String] {
        lines.compactMap { line in
            switch line.content {
            case .row(.user(let item)), .row(.assistant(let item)): short(item.id)
            case .feed(let item): item.id
            default: nil
            }
        }
    }

    /// Everything the lines hold, opened or not.
    private func held(_ lines: [ChatLine]) -> [String] {
        lines.flatMap { line -> [String] in
            switch line.content {
            case .backgroundGroup(let group): held(group.members)
            case .supervision(_, let trace, _, _): held(trace)
            case .feed(let item): [item.id]
            default: ChatLines.lineItems(line).map { short($0.id) }
            }
        }
    }

    @Test func sharedCasesAreRead() {
        #expect(Self.cases.count >= 24)
        #expect(Set(Self.cases.map(\.name)).count == Self.cases.count)
    }

    @Test(arguments: [false, true], cases) func theOwnersWordsStay(_ plain: Bool, _ c: Case) {
        let onScreen = shown(lines(c, plain: plain)), whole = held(lines(c, plain: plain)), quiet = held(lines(c, plain: plain, quiet: true))
        let owners = Set(c.timeline), background = Set(c.background)
        #expect(onScreen.filter(owners.contains) == c.timeline)
        #expect(quiet.filter(owners.contains) == [])
        #expect(onScreen.filter(Set(c.folded ?? []).contains) == [])
        #expect(Set(quiet).isSuperset(of: background))
        #expect(whole.filter(background.contains) == [])
        // A card is drawn once, in one place or the other.
        #expect((whole + quiet).filter { id in c.feed.contains { $0.id == id } }.sorted() == c.feed.map(\.id).sorted())
    }

    /// The supervisor has a permission card, and the owner writes meanwhile: their message was taken for more of that round,
    /// and left the timeline with it. Nothing but the card's source says the round is supervision.
    @Test(arguments: [false, true], [false, true]) func wordsTypedDuringACardForTheSupervisorAreATurn(_ plain: Bool, _ live: Bool) throws {
        var c = try #require(Self.cases.first { $0.name == "words_during_a_card_for_the_supervisor" })
        #expect(c.items.contains { MessageSource.of($0)?.kind == "supervision" && Injected.of($0) == nil })
        if live {
            c.options = .init(live: true)
            c.items.removeAll { short($0.id) == "reply-1" }
        }
        let turns = ChatStore.rebuild(c.items, settled: nil).blocks.compactMap { if case .turn(let turn) = $0 { turn.users.map(\.id) } else { nil } }
        #expect(turns == [["card-1#0"], ["own-1#0"]])
        #expect(shown(lines(c, plain: plain)) == (live ? ["own-1"] : ["own-1", "reply-1"]))
        #expect(held(lines(c, plain: plain, quiet: true)).filter { ["own-1", "reply-1"].contains($0) } == [])
    }

    /// A message in parts, with nothing, supervision or a background task's report between them, where one part says that it is
    /// not the owner's: that counts for all of it, whichever comes last.
    @Test(arguments: ["", #","from":"Example session""#, #","source":{"kind":"conversation","title":"Example direction"}"#], [false, true])
    func aMessageInPartsIsReadWhole(_ mark: String, _ pictureLast: Bool) throws {
        func item(_ id: String, _ fields: String) throws -> Item {
            try JSON.decoder.decode(Item.self, from: Data(#"{"id":"\#(id)","seq":1,"text":"Example.",\#(fields)}"#.utf8))
        }
        let supervision = #""role":"user","kind":"text","queued":true,"source":{"kind":"supervision"}"#
        let opener = try item("peer-1#0", #""role":"user","kind":"text","from":"Example session""#)
        let picture = try item("words-1#0", #""role":"user","kind":"image","queued":true"#)
        let text = try item("words-1#1", #""role":"user","kind":"text","queued":true\#(mark)"#)
        let input = try item("sup-2#0", supervision)
        for between in [[], [try item("sup-1#0", supervision)], [try item("wake-1#0", #""role":"system","kind":"notice","wake":true"#)]] {
            let items = [opener, pictureLast ? text : picture] + between + [pictureLast ? picture : text, input]
            #expect(Supervision.landsInOwnersTurn(input, of: items) == mark.isEmpty, "\(items.map(\.id))")
        }
    }

    /// A chat is drawn from the phone's cache first: whose a card is survives it.
    @Test(arguments: cases) func aCachedChatKeepsThem(_ c: Case) throws {
        var cached = c
        cached.items = try JSON.decoder.decode([Item].self, from: JSON.encoder.encode(c.items))
        cached.feed = try JSON.decoder.decode([FeedItem].self, from: JSON.encoder.encode(c.feed))
        #expect(shown(lines(cached, plain: false)) == shown(lines(c, plain: false)))
    }

    /// Another assistant conversation has no Background activity: in either template it holds every word and card.
    @Test(arguments: [false, true], cases) func anotherConversationHidesNothing(_ plain: Bool, _ c: Case) {
        let all = lines(c, plain: plain, in: "demo-side")
        #expect(shown(all).filter(Set(c.timeline).contains) == c.timeline)
        let whole = Set(held(all))
        #expect((c.items.filter { $0.kind == .text }.map { short($0.id) } + c.feed.map(\.id)).filter { !whole.contains($0) } == [])
    }
}
