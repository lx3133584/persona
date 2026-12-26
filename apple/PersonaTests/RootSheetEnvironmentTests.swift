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
    /// `.environment(model)` crashed as it opened.
    @Test func everyRootSheetReadsTheModelFromTheRoot() throws {
        let modifiers = try Self.rootModifiers()
        let model = try #require(modifiers.firstIndex(of: ".environment(model)"))
        let sheets = modifiers.indices.filter { i in Self.presenting.contains { modifiers[i].contains($0) } }
        #expect(sheets.contains { modifiers[$0].hasPrefix(".rootHubLinkSheet(") })
        #expect(sheets.filter { $0 > model }.map { modifiers[$0] } == [])
        #expect(modifiers.filter { $0.hasPrefix(".environment(model)") }.count == 1, "the root gives it once, to every sheet")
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
}
