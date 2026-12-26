import SwiftUI
import Testing
@testable import Persona

/// `builtForEach` (`Components.swift`) in a `ViewThatFits`: what SwiftUI keeps of it can be called on any thread, as it
/// measures a candidate off the main thread while something on the page moves, and it draws what a `ForEach` draws.
@MainActor struct FittingCandidatesTests {
    @Test func theKeptClosureRunsOffTheMainThread() async {
        let kept = Kept(each: builtForEach(["甲", "乙", "丙"].enumerated(), id: \.offset) { Text(verbatim: $0.element) })
        let made = await Task.detached { kept.handOut() }.value
        #expect(!made.onMain && made.views == [Text(verbatim: "甲"), Text(verbatim: "乙"), Text(verbatim: "丙")])
        #expect(kept.each.data.map(\.id) == [0, 1, 2])
    }

    @Test func aViewIsMadeOnceWhenItIsWritten() {
        var made: [Int] = []
        let each = builtForEach([3, 1], id: { $0 }) { n in
            let _ = made.append(n)
            Text(verbatim: "\(n)")
        }
        #expect(made == [3, 1])
        _ = each.data.map { each.content($0) }
        #expect(made == [3, 1])
    }

    /// The buttons that fit in a row, else fewer: the same candidate at every width, to the pixel.
    @Test func drawsWhatAForEachDraws() throws {
        let words = ["先合入", "保留旧接口", "关掉 PR"]
        func word(_ i: Int) -> some View { Text(words[i]).font(Theme.Font.captionStrong).lineLimit(1).fixedSize() }
        for width: CGFloat in [400, 180, 120, 60] {
            let a = try png(ViewThatFits(in: .horizontal) {
                ForEach([3, 2, 1], id: \.self) { n in HStack { ForEach(0..<n, id: \.self) { word($0) } } }
            }, width: width)
            let b = try png(ViewThatFits(in: .horizontal) {
                builtForEach([3, 2, 1], id: { $0 }) { n in HStack { builtForEach(0..<n, id: { $0 }) { word($0) } } }
            }, width: width)
            #expect(a == b, "differs at \(width) pt")
        }
    }

    /// The views whose candidates change on screen write no `ForEach` of their own (`docs/lessons/ios.md`): one that comes
    /// back in a merge compiles, draws the same and only sometimes stops the app.
    @Test(arguments: [("Shell/ShellHome.swift", "ShellNeedsYou"), ("Chat/MessageMenu.swift", "MessagePinnedActions"),
                      ("Inbox/InboxTaskLinksView.swift", "InboxTaskLinksView"), ("Todos/TodoStageBar.swift", "TodoStageBar"),
                      ("Assistant/AssistantSidebarDirections.swift", "AssistantSidebarDirection<"),
                      ("Settings/ExtensionTiles.swift", "ExtensionGridItem")])
    func aCandidateWritesNoForEach(file: String, view: String) throws {
        let views = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().appending(path: "Persona/Views")
        let source = try String(contentsOf: views.appending(path: file), encoding: .utf8)
        let start = try #require(source.range(of: "struct \(view)")), rest = source[start.lowerBound...]
        let end = try #require(rest.range(of: "\n}\n"))
        #expect(rest[..<end.lowerBound].firstRange(of: /\bForEach\(/) == nil)
    }

    private func png(_ v: some View, width: CGFloat) throws -> Data {
        let r = ImageRenderer(content: v.frame(width: width, alignment: .leading).background(Color.white))
        r.scale = 2
        return try #require(r.uiImage?.pngData())
    }
}

/// A `ForEach` of texts taken to another thread, as SwiftUI takes it.
private nonisolated struct Kept: @unchecked Sendable {
    let each: ForEach<[BuiltItem<Int, Text>], Int, Text>

    func handOut() -> (onMain: Bool, views: [Text]) { (Thread.isMainThread, each.data.map { each.content($0) }) }
}
