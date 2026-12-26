import Foundation
import Testing
@testable import Persona
import PersonaWire

/// The Persona page's conversations (`AssistantLists`, behind `AppModel.assistantConversations`): only the group's
/// assistant conversations, newest first, open and archived apart; the same value for a push that changed only agents,
/// so the sidebar is not drawn again by it (#390).
struct AssistantListsTests {
    private func session(_ id: String, assistant: Bool, archived: Bool = false, updated: TimeInterval, group: String = "",
                         text: String = "") -> Session {
        let json = """
        {"machine_id":"m","session_id":"\(id)","title":"\(id)","cwd":"/tmp/p","status":"idle","state":"idle",
         "assistant":\(assistant),"archived":\(archived),"last_text":"\(text)",
         "updated_at":"\(ISO8601DateFormatter().string(from: Date(timeIntervalSince1970: updated)))"}
        """
        do {
            var s = try JSON.decoder.decode(Session.self, from: Data(json.utf8))
            s.group = group
            return s
        } catch { fatalError("bad fixture: \(error)") }
    }

    @Test func theGroupsConversationsNewestFirst() {
        let all = [session("a", assistant: true, updated: 1), session("agent", assistant: false, updated: 9),
                   session("b", assistant: true, updated: 5), session("old", assistant: true, archived: true, updated: 3),
                   session("other", assistant: true, updated: 7, group: "g2")]
        let lists = AssistantLists(all, group: "")
        #expect(lists.open.map(\.sessionID) == ["b", "a"])
        #expect(lists.archived.map(\.sessionID) == ["old"])
        #expect(AssistantLists(all, group: "g2").open.map(\.sessionID) == ["other"])
    }

    @Test func aPushAboutAnAgentLeavesThemEqual() {
        let before = [session("a", assistant: true, updated: 1), session("agent", assistant: false, updated: 2, text: "step 1")]
        let after = [session("a", assistant: true, updated: 1), session("agent", assistant: false, updated: 3, text: "step 2")]
        #expect(AssistantLists(before, group: "") == AssistantLists(after, group: ""))
    }

    /// The sidebar's chats and its Recent (spec/fixtures/sidebar-chats/README.md); the web replays the same cases.
    @Test func theSidebarListsTheSharedChats() throws {
        struct Fixture: Decodable {
            struct Case: Decodable {
                struct Input: Decodable {
                    var sessions: [Session], runningHomes: Set<String>?
                    enum CodingKeys: String, CodingKey { case sessions, runningHomes = "running_homes" }
                }
                struct Expected: Decodable { var chats: [String], recent: [String], unread: [String]?, always: [String]?, sides: [String: [String]] }
                var name: String, input: Input, expected: Expected
            }
            var cases: [Case]
        }
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let data = try Data(contentsOf: repo.appending(path: "spec/fixtures/sidebar-chats/cases.json"))
        let fixture = try JSON.decoder.decode(Fixture.self, from: data)
        #expect(!fixture.cases.isEmpty)
        for c in fixture.cases {
            let lists = AssistantLists(c.input.sessions, group: ""), open = lists.open
            let chats = AssistantSidebarGroups.ordered(open, leaders: [], main: nil, background: nil)
            #expect(chats.map(\.sessionID) == c.expected.chats, Comment(rawValue: c.name))
            let recent = AssistantSidebarGroups.recent(open, leaders: [], main: nil, background: nil)
            let homes = c.input.runningHomes ?? []
            let ordinary = recent.filter { AssistantSidebarGroups.attention(of: $0) == nil && !homes.contains($0.sessionID) } // the others' places are apart
            #expect(ordinary.prefix(AssistantSidebarGroups.recentLimit).map(\.sessionID) == c.expected.recent, Comment(rawValue: c.name))
            if let unread = c.expected.unread {
                #expect(chats.filter { AssistantSidebarGroups.attention(of: $0) == .unread }.map(\.sessionID) == unread, Comment(rawValue: c.name))
                let sections = AssistantSidebarGroups.sections(open, leaders: [], main: nil, background: nil)
                #expect(sections.folded.isEmpty && sections.recent.map(\.sessionID) == c.expected.chats, Comment(rawValue: c.name))
                // Each row draws what it is counted as.
                #expect(chats.filter { $0.rowState == .unread }.map(\.sessionID) == unread, Comment(rawValue: c.name))
            }
            if let always = c.expected.always {
                // They show however many are folded away, and take none of the unread ones' places.
                let sections = AssistantSidebarGroups.sections(open, leaders: [], main: nil, background: nil, runningConversationHomes: homes)
                #expect(sections.recent.map(\.sessionID).filter(homes.contains) == always, Comment(rawValue: c.name))
                let unread = chats.filter { AssistantSidebarGroups.attention(of: $0) == .unread }.map(\.sessionID)
                let limit = AssistantSidebarGroups.attentionLimit
                #expect(unread.count > limit && sections.folded == [.unread: unread.count - limit], Comment(rawValue: c.name))
                #expect(sections.recent.map(\.sessionID).filter(unread.contains) == Array(unread.prefix(limit)), Comment(rawValue: c.name))
            }
            // Every side chat is in All Chats (its Archived filter for an archived one) and in search, under its own mark.
            let sides = Set(c.expected.sides.values.joined())
            let found = (open + lists.archived).filter { AutoConversations.source(of: $0, tasks: .none) == .aside }
            #expect(Set(found.map(\.sessionID)) == sides, Comment(rawValue: c.name))
            #expect(Set(AssistantSidebarSearch.filter(open + lists.archived, "side").map(\.sessionID)) == sides, Comment(rawValue: c.name))
            #expect(AssistantSidebarSearch.filter(open, "").map(\.sessionID) == c.expected.chats, Comment(rawValue: c.name))
        }
    }
}
