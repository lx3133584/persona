import Foundation
import Testing
@testable import Persona

/// The app's root sheets: a link's to-do, knowledge entry or computer (`HubLinkSheet`), and the templates page.
@MainActor struct RootSheetEnvironmentTests {
    private static let presenting = ["heet(", "Cover(", "pairConfirmation(", "WorkspacePresenter("]

    /// The modifiers of the app's root view, one line each, comments left out.
    private static func rootModifiers() throws -> [String] {
        let file = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .appending(path: "Persona/App/PersonaApp.swift")
        let lines = try String(contentsOf: file, encoding: .utf8).components(separatedBy: "\n")
            .map { $0.trimmingCharacters(in: .whitespaces) }
        let start = try #require(lines.firstIndex(of: "WindowGroup {"))
        let end = try #require(lines[start...].firstIndex { $0.hasPrefix(".onOpenURL") })
        return lines[start..<end].filter { $0.hasPrefix(".") }
    }

    /// A sheet takes the environment of the view it is attached to. These pages read `AppModel`, so one attached after
    /// `.environment(model)` crashed as it opened; attached after the links' handler, its links went to Safari.
    @Test func everyRootSheetReadsTheModelFromTheRoot() throws {
        let modifiers = try Self.rootModifiers()
        let model = try #require(modifiers.firstIndex(of: ".environment(model)"))
        let sheets = modifiers.indices.filter { i in Self.presenting.contains { modifiers[i].contains($0) } }
        #expect(sheets.contains { modifiers[$0].hasPrefix(".rootHubLinkSheet(") })
        #expect(sheets.filter { $0 > model }.map { modifiers[$0] } == [])
        #expect(modifiers.filter { $0.hasPrefix(".environment(model)") }.count == 1, "the root gives it once, to every sheet")
        let links = try #require(modifiers.firstIndex { $0.hasPrefix(".environment(\\.openURL") })
        #expect(sheets.filter { $0 > links }.map { modifiers[$0] } == [])
    }

    /// Settings is a sheet too, and a page presented behind it waited unseen: Settings closes first.
    @Test func aLinkClosesSettingsBeforeItsPageOpens() {
        let folder = FileManager.default.temporaryDirectory.appending(path: "root-sheets-" + UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: folder) }
        let app = AppModel(stateFolder: folder)
        let machine = HubLinkSheet.machine(MachineRef(group: "", id: "macbook"))
        app.shellSettings = true
        app.presentLinkSheet(machine)
        #expect(!app.shellSettings)
        #expect(app.linkSheet == nil)
        app.consumePendingLinkSheet() // Settings' dismissal
        #expect(app.linkSheet == machine)
        #expect(app.pendingLinkSheet == nil)

        // A page already open gives way to the next link's.
        app.presentLinkSheet(.todo("todo-42"))
        #expect(app.linkSheet == .todo("todo-42"))
        #expect(app.pendingLinkSheet == nil)

        app.shellSettings = true
        app.openNativeTemplate("shared")
        #expect(!app.shellSettings)
        #expect(app.templateLink == "shared")
    }

    private static let chat = SessionKey(group: "", machineID: "macbook", sessionID: "0b6f1c52-7f0e-4c39-9d0c-3a1c5d2e8f41")

    /// A link's page covers the app, so what opens under it closes it.
    @Test func whatOpensUnderALinksPageClosesIt() {
        let folder = FileManager.default.temporaryDirectory.appending(path: "root-sheets-" + UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: folder) }
        let app = AppModel(stateFolder: folder)
        let opens: [(String, () -> Void)] = [
            ("a link to an Agent", { app.openLinked(Self.chat, item: nil) }),
            ("a notification", { app.openExternal(machineID: "macbook", sessionID: Self.chat.sessionID, group: "") }),
            ("a conversation", { app.openAssistantConversation(Self.chat) }),
            ("the Agents page", { _ = app.openHubPage(.agents, group: "") }),
        ]
        for (name, open) in opens {
            app.linkSheet = .todo("todo-42")
            open()
            #expect(app.linkSheet == nil, "\(name)")
            app.templateLink = "shared"
            open()
            #expect(app.templateLink == nil, "\(name)")
        }
        #expect(app.toast == nil)

        // A page that opens over the app takes the place of the one there.
        app.linkSheet = .todo("todo-42")
        #expect(app.openHubPage(.machine(id: "macbook"), group: "") == .sheet(.machine(MachineRef(group: "", id: "macbook"))))
        #expect(app.linkSheet == .todo("todo-42"))
    }

    /// Text not saved yet keeps its page open; what the link opened is there when the user closes the page.
    @Test func unsavedTextKeepsALinksPageOpen() {
        let folder = FileManager.default.temporaryDirectory.appending(path: "root-sheets-" + UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: folder) }
        let app = AppModel(stateFolder: folder)
        let machine = HubLinkSheet.machine(MachineRef(group: "", id: "macbook"))
        app.linkSheet = .todo("todo-42")
        app.unsavedTodoNotes = ["todo-42"]
        app.openLinked(Self.chat, item: nil)
        #expect(app.linkSheet == .todo("todo-42"))
        #expect(app.openChat == Self.chat)
        #expect(app.toast != nil)

        app.presentLinkSheet(machine)
        #expect(app.linkSheet == .todo("todo-42"))
        app.linkSheet = nil // the user closes it
        app.consumePendingLinkSheet()
        #expect(app.linkSheet == machine)
        #expect(app.unsavedTodoNotes.isEmpty)

        // The link tapped last wins: a page that waited does not come up over the chat.
        app.unsavedTodoNotes = ["todo-42"]
        app.presentLinkSheet(.todo("todo-7"))
        app.openLinked(Self.chat, item: nil)
        #expect(app.pendingLinkSheet == nil)

        // Saved, it closes as any other.
        app.unsavedTodoNotes = []
        app.openLinked(Self.chat, item: nil)
        #expect(app.linkSheet == nil)

        // Settings closing must not put the link behind it in the page's place.
        app.linkSheet = .todo("todo-42")
        app.unsavedTodoNotes = ["todo-42"]
        app.shellSettings = true
        app.presentLinkSheet(machine)
        app.shellSettings = false
        app.consumePendingLinkSheet()
        #expect(app.linkSheet == .todo("todo-42"))
        #expect(app.pendingLinkSheet == machine)
        app.openNativeTemplate("shared")
        app.openLinked(Self.chat, item: nil)
        #expect(app.linkSheet == .todo("todo-42"), "the templates page opening does not forget the notes")
        app.pendingLinkSheet = nil
        app.linkSheet = nil // closed: its notes hold nothing any more
        app.openLinked(Self.chat, item: nil)
        #expect(app.templateLink == nil)

        app.templateLink = "shared"
        app.templateTyped = true
        app.openLinked(Self.chat, item: nil)
        #expect(app.templateLink == "shared")
        app.presentLinkSheet(machine)
        #expect(app.linkSheet == nil)
        app.templateLink = nil
        app.consumePendingLinkSheet()
        #expect(app.linkSheet == machine)
    }
}
