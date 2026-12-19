import Foundation
import Testing
@testable import Persona
import PersonaWire

@Suite("Quiet Agent-introduced Unread (#19545)")
struct AgentIntroducedUnreadTests {
    private func decode<T: Decodable>(_ type: T.Type, _ json: String) throws -> T {
        let dec = JSONDecoder(); dec.dateDecodingStrategy = .iso8601
        return try dec.decode(type, from: Data(json.utf8))
    }

    @Test func wireDecodingAndFilterProjection() throws {
        let u = try decode(Session.self, #"{"machine_id":"m1","session_id":"u1","state":"unread","updated_at":"2026-12-01T10:00:00Z","title":"U"}"#)
        let a = try decode(Session.self, #"{"machine_id":"m1","session_id":"a1","state":"unread","agent_introduced":true,"updated_at":"2026-12-01T09:59:00Z","title":"A"}"#)
        let n = try decode(Session.self, #"{"machine_id":"m1","session_id":"a2","state":"needs_you","agent_introduced":true,"updated_at":"2026-12-01T09:58:00Z","title":"N"}"#)
        #expect(!u.isAgentIntroduced && a.isAgentIntroduced && AgentFilter.unread.matches(a) && !AgentFilter.unread.matches(a, hideAgentIntroducedUnread: true) && AgentFilter.needsYou.matches(n, hideAgentIntroducedUnread: true))
        var cfg = AgentListProjection.Settings(); cfg.filter = .unread
        let base = AgentListProjection.build(.init(sessions: [u, a, n], machines: [], settings: cfg))
        #expect(base.agentIntroducedUnreadCount == 1 && base.hiddenAgentIntroducedUnreadCount == 0 && base.filterCounts[.unread] == 2)
        cfg.hideAgentIntroducedUnreadGroups = [""]
        let quiet = AgentListProjection.build(.init(sessions: [u, a, n], machines: [], settings: cfg))
        #expect(quiet.filterCounts[.unread] == 1 && quiet.filterCounts[.needsYou] == 1 && quiet.hiddenAgentIntroducedUnreadCount == 1 && quiet.filtered.map(\.sessionID) == ["u1"])
        cfg.revealAgentIntroducedUnread = true
        let shown = AgentListProjection.build(.init(sessions: [u, a, n], machines: [], settings: cfg))
        #expect(shown.filtered.map(\.sessionID).sorted() == ["a1", "u1"] && shown.hiddenAgentIntroducedUnreadCount == 1)
        let d = try decode(APIClient.AgentsDisplaySettings.self, #"{"show_botmux":false,"configured":true,"use_herdr_tab_name":true,"hide_agent_introduced_unread":true}"#)
        let legacy = try decode(APIClient.AgentsDisplaySettings.self, #"{"show_botmux":false,"configured":false}"#)
        let c = try decode(SessionListCounts.self, #"{"total":3,"machine":{},"project":{},"group":{},"state":{"unread":2,"needs_you":1},"revision":"r1","agent_introduced_unread":1}"#)
        #expect(d.hideAgentIntroducedUnread == true && legacy.hideAgentIntroducedUnread == nil && c.agentIntroducedUnread == 1)
    }
}
