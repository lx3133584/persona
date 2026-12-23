import Foundation
import Testing
@testable import Persona
import PersonaWire

/// The Agents list's quick filters and what a space header says when folded (AgentsListTests drives the screens).
@MainActor struct AgentFilterTests {
    private func session(_ id: String, state: String, updated: TimeInterval = 0, since: TimeInterval = 0) -> Session {
        let f = ISO8601DateFormatter()
        let json = """
        {"machine_id":"m","session_id":"\(id)","title":"\(id)","cwd":"/tmp/p","status":"idle","state":"\(state)",
         "space_id":"w1","space_name":"app","updated_at":"\(f.string(from: Date(timeIntervalSince1970: updated)))",
         "state_since":"\(f.string(from: Date(timeIntervalSince1970: since)))"}
        """
        do { return try JSON.decoder.decode(Session.self, from: Data(json.utf8)) }
        catch { fatalError("bad fixture: \(error)") }
    }

    @Test func todoSpaceUsesOnlyWorkspaceIDsAndTheHubProjectKey() {
        var s = session("s", state: "working")
        // One group either way, so the nils below are the group's, not a list with no group in it.
        s.spaceID = nil
        #expect(SpaceGroup.build([s]).count == 1)
        #expect(SpaceGroup.build([s]).first?.todoSpace == nil)
        s.spaceID = ""
        #expect(SpaceGroup.build([s]).count == 1)
        #expect(SpaceGroup.build([s]).first?.todoSpace == nil)
        s.spaceID = "workspace"
        s.spaceName = "Project"
        #expect(SpaceGroup.build([s]).first?.todoSpace == "Project")
        s.spaceName = nil
        #expect(SpaceGroup.build([s]).first?.todoSpace == "workspace")
        s.spaceName = ""
        #expect(SpaceGroup.build([s]).first?.todoSpace == "workspace")
    }

    @Test func projectHeadingsUseTheMostCommonFolderAndQualifyNamesOnTheSameComputer() throws {
        func row(_ id: String, _ machine: String, _ space: String?, _ name: String, _ cwd: String, physical: String? = nil) -> Session {
            var row = session(id, state: "working")
            row.machineID = machine
            row.spaceID = space
            row.spaceName = name
            row.cwd = cwd
            row.workspaceCWD = physical
            return row
        }
        let mac = try JSON.decoder.decode(Machine.self, from: Data(#"{"id":"mac","name":"Laptop","kind":"local","online":true,"home":"/Users/sample"}"#.utf8))
        let rows = [
            row("a", "mac", "desk", "site", "/tmp/site", physical: "/Users/sample/Desktop/site"),
            row("b", "mac", "desk", "site", "/Users/sample/Desktop/site"),
            row("c", "mac", "desk", "site", "/Users/sample/other/site"),
            row("d", "mac", "code", "SITE", "/Users/sample/code/site"),
            row("e", "pc", "remote", "site", #"C:\Users\Sample\code\site"#),
            row("f", "mac", nil, "No project", "/Users/sample/tmp")
        ]
        var workspace = row("g", "mac", nil, "Workspace", "/Users/sample/fixtures/workspace")
        workspace.workspaceID = "workspace"
        let groups = SpaceGroup.withProjectFolders(SpaceGroup.build(rows + [workspace], byProject: true), machines: [mac.ref: mac])
        #expect(groups.first { $0.spaceID == "desk" }?.projectFolder?.cwd == "/Users/sample/Desktop/site")
        #expect(groups.first { $0.spaceID == "desk" }?.headingLabel == "site · ~/Desktop")
        #expect(groups.first { $0.spaceID == "code" }?.headingLabel == "SITE · ~/code")
        #expect(groups.first { $0.spaceID == "remote" }?.headingLabel == "site")
        #expect(groups.first { $0.looseFolder == "/Users/sample/tmp" }?.projectFolder?.cwd == "/Users/sample/tmp")
        #expect(groups.first { $0.id == "mac/workspace" }?.projectFolder?.cwd == workspace.cwd)
        #expect(groups.first { $0.id == "mac/workspace" }?.todoSpace == nil)
        #expect(AgentProjectFolder.parentLabel(#"C:\Users\Sample\code\site"#, home: #"c:\users\sample"#) == #"~\code"#)
    }

    /// By Project (#19119): an Agent in no space and no workspace joins its folder's space on the same computer, else
    /// the Agents of its folder are a group of their own; one computer's such Agents are no longer one group named
    /// after the first.
    @Test func agentsOutsideAnySpaceGroupByFolder() throws {
        func row(_ id: String, _ machine: String, space: String?, name: String?, _ cwd: String) -> Session {
            var row = session(id, state: "idle")
            row.machineID = machine
            row.spaceID = space
            row.spaceName = name
            row.cwd = cwd
            return row
        }
        let rows = [
            row("herdr", "mac", space: "w1", name: "course", "/home/u/school/course"),
            row("outside", "mac", space: nil, name: nil, "/home/u/school/course"),
            row("notes", "mac", space: nil, name: nil, "/home/u/notes"),
            row("draft", "mac", space: nil, name: nil, "/home/u/drafts"),
            row("other-computer", "pc", space: nil, name: nil, "/home/u/school/course"),
            row("shared-a", "mac", space: "w2", name: "api", "/home/u/api"),
            row("shared-b", "mac", space: "w3", name: "api-2", "/home/u/api"),
            row("api-outside", "mac", space: nil, name: nil, "/home/u/api"),
            row("nowhere", "mac", space: nil, name: nil, "")
        ]
        let groups = SpaceGroup.withProjectFolders(SpaceGroup.build(rows, byProject: true), machines: [:])
        func group(of id: String) throws -> SpaceGroup { try #require(groups.first { $0.sessions.contains { $0.sessionID == id } }) }
        // The same folder as a space on the same computer: one space, not a second one with its name.
        #expect(try group(of: "outside").id == "mac/w1")
        #expect(try group(of: "herdr").sessions.map(\.sessionID).sorted() == ["herdr", "outside"])
        #expect(groups.filter { $0.name == "course" && $0.machineID == "mac" }.count == 1)
        // Different folders: a group each, named after its own folder.
        #expect(try group(of: "notes").name == "notes")
        #expect(try group(of: "draft").name == "drafts")
        #expect(try group(of: "notes").projectFolder?.cwd == "/home/u/notes")
        #expect(try group(of: "notes").spaceID == "-")
        // Another computer's Agent in a folder of the same path stays on its computer.
        #expect(try group(of: "other-computer").id == "pc/-//home/u/school/course")
        // A folder two spaces share is neither's.
        #expect(try group(of: "api-outside").looseFolder == "/home/u/api")
        // No folder at all: the computer's own group, as before.
        #expect(try group(of: "nowhere").id == "mac/-")
        // Outside By Project nothing changes.
        #expect(SpaceGroup.build(rows).first { $0.id == "mac/-" }?.sessions.count == 5)
    }

    @Test func aFilterDoesNotMoveTheProjectsFolder() {
        func row(_ id: String, _ state: String, _ cwd: String) -> Session {
            var row = session(id, state: state)
            row.spaceID = "desk"
            row.spaceName = "site"
            row.cwd = cwd
            return row
        }
        let rows = [row("usual-a", "idle", "/work/main/site"), row("usual-b", "idle", "/work/main/site"),
                    row("elsewhere", "working", "/work/elsewhere/site")]
        var settings = AgentListProjection.Settings()
        settings.grouping = "space"
        settings.filter = .working
        let result = AgentListProjection.build(.init(sessions: rows, machines: [], settings: settings))
        #expect(result.active.first?.sessions.map(\.sessionID) == ["elsewhere"])
        #expect(result.active.first?.projectFolder?.cwd == "/work/main/site")
    }

    @Test func aSearchDoesNotMoveTheProjectsFolder() {
        func row(_ id: String, _ state: String, _ cwd: String) -> Session {
            var row = session(id, state: state)
            row.spaceID = "desk"
            row.spaceName = "site"
            row.cwd = cwd
            return row
        }
        let rows = [row("usual-a", "idle", "/work/main/site"), row("usual-b", "idle", "/work/main/site"),
                    row("elsewhere", "working", "/work/elsewhere/site")]
        var settings = AgentListProjection.Settings()
        settings.grouping = "space"
        settings.query = "elsewhere"
        let result = AgentListProjection.build(.init(sessions: rows, machines: [], settings: settings))
        #expect(result.active.first?.sessions.map(\.sessionID) == ["elsewhere"])
        #expect(result.active.first?.projectFolder?.cwd == "/work/main/site")
    }

    @Test func eachFilterKeepsItsState() {
        let all = [session("a", state: "needs_you"), session("b", state: "unread"), session("c", state: "unread"),
                   session("d", state: "working"), session("e", state: "idle")]
        #expect(all.filter { AgentFilter.all.matches($0) }.count == 5)
        #expect(all.filter { AgentFilter.needsYou.matches($0) }.map(\.sessionID) == ["a"])
        #expect(all.filter { AgentFilter.unread.matches($0) }.map(\.sessionID) == ["b", "c"])
        #expect(all.filter { AgentFilter.working.matches($0) }.map(\.sessionID) == ["d"])
        #expect(AgentFilter.all.state == nil)
    }

    /// Lark Group is a botmux session, In a Tab a terminal engine's pane (herdr, Orca, Tern: #2526, #2154, #17056); an
    /// Orca chat is a desktop app's (its own mark, in neither filter), paneless sessions are neither.
    @Test func sourceFiltersSplitBotmuxFromHerdr() {
        var botmux = session("b", state: "idle"), herdr = session("h", state: "working"), orca = session("o", state: "idle")
        var tern = session("t", state: "idle"), orcaChat = session("c", state: "idle")
        let bare = session("n", state: "idle")
        botmux.paneID = "botmux:abc"
        herdr.paneID = "w1:p1"
        orca.paneID = "orca:1"
        tern.paneID = "tern:201863462919" // a Tern block's number behind its kind
        orcaChat.sourceKind = "runtime"
        orcaChat.sourceInstanceID = "orca"
        #expect(botmux.source == .feishu)
        #expect(herdr.source == .terminal)
        #expect(tern.hostKind == "tern" && tern.source == .terminal)
        #expect(orca.source == .terminal)
        #expect(orcaChat.isOrcaChat && orcaChat.source == .desktop)
        #expect(bare.source == nil)
        let all = [botmux, herdr, orca, tern, bare, orcaChat]
        #expect(all.filter { AgentFilter.feishu.matches($0) }.map(\.sessionID) == ["b"])
        #expect(all.filter { AgentFilter.terminal.matches($0) }.map(\.sessionID) == ["h", "o", "t"])
        #expect(AgentFilter.feishu.state == nil && AgentFilter.feishu.title == "飞书群")
        #expect(SessionSource.desktop.label == "桌面端")
    }

    /// Muted agents sit under Muted: no quick filter counts or lists them. Without the hub's view, Needs You leaves them
    /// out as the section and the badge do (spec/fixtures/needs-you-counted).
    @Test func mutedAgentsAreNotUnreadOrWorking() {
        let unread = session("b", state: "unread"), working = session("d", state: "working"), needs = session("a", state: "needs_you")
        #expect(!AgentFilter.unread.matches(unread, muted: true))
        #expect(!AgentFilter.working.matches(working, muted: true))
        #expect(!AgentFilter.needsYou.matches(needs, muted: true))
        #expect(AgentFilter.needsYou.matches(needs))
        #expect(!AgentFilter.needsYou.matches(needs, uncounted: true))
        #expect(AgentFilter.all.matches(unread, muted: true))
        #expect(AgentFilter.unread.matches(unread, muted: false))
    }

    @Test func foldedHeaderSpeaksItsCounts() {
        let g = SpaceGroup.build([session("a", state: "needs_you"), session("b", state: "unread"), session("c", state: "unread"),
                                  session("d", state: "idle")]).first!
        #expect(StateCounts.spoken(g) == "1 个需要你，2 个完成未看，1 个空闲")
    }

    /// Spaces that changed at the same moment keep one order: they swapped between renders before.
    @Test func spacesWithTheSameTimeKeepTheirOrder() {
        let a = session("a", state: "unread", updated: 100)
        var b = session("b", state: "unread", updated: 100)
        b.spaceID = "w2"
        b.spaceName = "web"
        let ids = SpaceGroup.build([a, b]).map(\.id)
        for _ in 0..<20 { #expect(SpaceGroup.build([b, a]).map(\.id) == ids) }
    }

    /// Working spaces keep their order while their agents work: by when they started, not their latest line. The real
    /// hub pushes every two seconds; ordered by the latest update the spaces traded places under the finger (2026-11-01).
    @Test func workingSpacesKeepTheirOrderAsTheyWork() {
        func space(_ id: String, _ name: String, updated: TimeInterval, since: TimeInterval) -> Session {
            var s = session(id, state: "working", updated: updated, since: since)
            s.spaceID = name
            s.spaceName = name
            return s
        }
        let started = SpaceGroup.build([space("a", "api", updated: 500, since: 100), space("b", "web", updated: 300, since: 200)]).map(\.spaceID)
        #expect(started == ["web", "api"]) // the later start leads, whoever wrote last
        let later = SpaceGroup.build([space("a", "api", updated: 300, since: 100), space("b", "web", updated: 700, since: 200)]).map(\.spaceID)
        #expect(later == started)
        // Finished: by when they changed, as before.
        var docs = session("c", state: "unread", updated: 900, since: 400), site = session("d", state: "unread", updated: 800, since: 600)
        docs.spaceID = "docs"
        site.spaceID = "site"
        #expect(SpaceGroup.build([site, docs]).map(\.spaceID) == ["docs", "site"])
    }

    // What the list's structure reads (docs/apple/ios-state.md, step 1): a push that changes only what a row shows leaves
    // the list alone; the row follows its own agent.
    @Test func onlyRowsFollowWhatOnlyRowsShow() {
        let a = session("a", state: "working", updated: 600, since: 60)
        var b = a
        b.rev = 42
        b.lastText = "a new line"
        b.updatedAt = Date(timeIntervalSince1970: 630) // the same minute
        #expect(AgentsFeed.shape([a], searching: false) == AgentsFeed.shape([b], searching: false))
        // While searching the last lines are what it filters by.
        #expect(AgentsFeed.shape([a], searching: true) != AgentsFeed.shape([b], searching: true))
        var c = a
        c.updatedAt = Date(timeIntervalSince1970: 700) // the next minute: only time passed (step 3)
        #expect(AgentsFeed.shape([a], searching: false) == AgentsFeed.shape([c], searching: false))
        var d = a
        d.state = .needsYou
        #expect(AgentsFeed.shape([a], searching: false) != AgentsFeed.shape([d], searching: false))
    }

    // A machine's heartbeat (its last_seen, on every push of a busy hub) is not what the list shows: the list is not
    // drawn again for it (#1495); its name, being online and its error are.
    @Test func aHeartbeatLeavesTheListsMachinesAlone() throws {
        let m = try JSON.decoder.decode(Machine.self, from: Data(#"{"id":"m","name":"MacBook","kind":"local","online":true,"last_seen":"2026-11-04T10:00:00Z"}"#.utf8))
        var beat = m
        beat.lastSeen = Date(timeIntervalSince1970: 1_800_000_000)
        #expect(beat != m)
        #expect(AgentsFeed.sameListing([beat], [m]))
        var down = m
        down.online = false
        #expect(!AgentsFeed.sameListing([down], [m]))
        #expect(!AgentsFeed.sameListing([down], [beat])) // a heartbeat with a change in it is a change
        var renamed = m
        renamed.name = "Mac Studio"
        #expect(!AgentsFeed.sameListing([renamed], [m]))
        #expect(!AgentsFeed.sameListing([m], [m, m]))
    }

    /// A running subagent's write time and last line tick with each of its steps (#5602): its session's chat page shows
    /// neither, so it is not built again; whether it runs is a change.
    @Test func aSubagentsTicksAreNoChangeForItsSessionsPage() {
        var a = session("a", state: "working")
        let start = Date(timeIntervalSince1970: 100)
        a.subagents = [Subagent(id: "x", sessionID: "a@x", type: "Explore", description: "看代码", toolUseID: "t", running: true,
                                startedAt: start, updatedAt: Date(timeIntervalSince1970: 200), lastText: "读 a.swift")]
        var b = a
        b.subagents?[0].updatedAt = Date(timeIntervalSince1970: 260)
        b.subagents?[0].lastText = "读 b.swift"
        #expect(Session.sameForItsPage(a, b))
        var c = b
        c.subagents?[0].running = false
        #expect(!Session.sameForItsPage(a, c))
        // No start time: its write time is what the sheet shows, so that is a change.
        var d = a, e = a
        d.subagents?[0].startedAt = nil
        e.subagents?[0].startedAt = nil
        e.subagents?[0].updatedAt = Date(timeIntervalSince1970: 260)
        #expect(!Session.sameForItsPage(d, e))
    }

    /// A working agent's steps tick `rev` and `updatedAt` only: views about the agent that show neither (its chat, its
    /// row apart from the time) take that as no change; anything they show is one.
    @Test func ticksAreNoChangeForWhatShowsNeither() {
        let a = session("a", state: "working", updated: 600)
        var b = a
        b.rev = 7
        b.updatedAt = Date(timeIntervalSince1970: 900)
        #expect(Session.sameApartFromTicks(a, b))
        var c = b
        c.lastText = "a new line"
        #expect(!Session.sameApartFromTicks(a, c))
        var d = a
        d.state = .needsYou
        #expect(!Session.sameApartFromTicks(a, d))
        #expect(Session.sameApartFromTicks(nil, nil))
        #expect(!Session.sameApartFromTicks(a, nil))
    }

    /// Views about one session (its chat, its top bar) show neither the ticks nor its last line: a new last line is
    /// no change for them; what they show is (docs/apple/ios-state.md「Step 3」).
    @Test func aNewLastLineIsNoChangeForItsPage() {
        let a = session("a", state: "working", updated: 600)
        var b = a
        b.rev = 7
        b.updatedAt = Date(timeIntervalSince1970: 900)
        b.lastText = "a new line"
        b.activity = "在跑测试"
        b.activityAt = Date(timeIntervalSince1970: 880)
        #expect(Session.sameForItsPage(a, b))
        #expect(!Session.sameApartFromTicks(a, b)) // the task cards (sessionWithLine) do draw a new step
        var c = b
        c.permissionMode = "plan"
        #expect(!Session.sameForItsPage(a, c))
        var d = a
        d.state = .needsYou
        #expect(!Session.sameForItsPage(a, d))
        #expect(!Session.sameForItsPage(a, nil))
    }

    /// Time changes the list only through the order it puts agents in (rows, and spaces by their agents): a minute
    /// passing is no change, an agent moving ahead of another is (docs/apple/ios-state.md「Step 3」).
    @Test func timeIsStructureOnlyThroughTheOrder() {
        let a = session("a", state: "unread", updated: 600), b = session("b", state: "unread", updated: 500)
        var a2 = a
        a2.updatedAt = Date(timeIntervalSince1970: 660) // later, still ahead of b
        #expect(AgentsFeed.shape([a, b], searching: false) == AgentsFeed.shape([a2, b], searching: false))
        var b2 = b
        b2.updatedAt = Date(timeIntervalSince1970: 700) // b moves ahead of a
        #expect(AgentsFeed.shape([a, b], searching: false) != AgentsFeed.shape([a, b2], searching: false))
        // A working agent sorts by when it started working: its steps never reorder.
        let w = session("w", state: "working", updated: 800, since: 100)
        var w2 = w
        w2.updatedAt = Date(timeIntervalSince1970: 400)
        #expect(AgentsFeed.shape([w, a], searching: false) == AgentsFeed.shape([w2, a], searching: false))
    }

    @Test func recentFeedReordersOnlyWhenActivityPassesAnotherRow() {
        let a = session("a", state: "working", updated: 600, since: 100)
        let b = session("b", state: "working", updated: 500, since: 200)
        var newer = b
        newer.updatedAt = Date(timeIntervalSince1970: 700)
        #expect(AgentsFeed.shape([a, b], searching: false) == AgentsFeed.shape([a, newer], searching: false))
        #expect(AgentsFeed.shape([a, b], searching: false, recent: true) != AgentsFeed.shape([a, newer], searching: false, recent: true))
        newer.updatedAt = Date(timeIntervalSince1970: 550)
        #expect(AgentsFeed.shape([a, b], searching: false, recent: true) == AgentsFeed.shape([a, newer], searching: false, recent: true))
    }
}
