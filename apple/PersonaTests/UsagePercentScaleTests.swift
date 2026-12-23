import Foundation
import Testing
@testable import Persona
import PersonaWire
import SwiftUI

/// Replays spec/fixtures/usage-windows/percent-scale.json, which the web replays too (usage-percent-scale-fixture.test.tsx):
/// one hub answer on the Remaining and the Used scale gives the same number, colour, bar and Paused on both.
@MainActor
struct UsagePercentScaleTests {
    private struct Fixture: Decodable {
        var now: String
        var accounts: [UsageAccount]
        var cases: [Case]
    }

    private struct Case: Decodable {
        var account: String
        var window: String
        var tone: String
        var paused: Bool?
        var stale: Bool?
        var remaining: Drawn
        var used: Drawn
    }

    private struct Drawn: Decodable {
        var shown: String
        var fill: Double
        var pace: Double?
        var protect: Double?
    }

    private func fixture() throws -> Fixture {
        let repo = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        return try JSON.decoder.decode(Fixture.self, from: Data(contentsOf: repo.appending(path: "spec/fixtures/usage-windows/percent-scale.json")))
    }

    @Test(arguments: UsageWindows.PercentScale.allCases)
    func everyWindowOnTheScale(_ scale: UsageWindows.PercentScale) throws {
        let f = try fixture()
        let now = try #require(JSON.parseDate(f.now))
        let live = UsageWindows.live(f.accounts, now: now)
        #expect(live.flatMap { a in a.windows.map { "\(a.id) \($0.label)" } }.sorted() == f.cases.map { "\($0.account) \($0.window)" }.sorted())
        for c in f.cases {
            let account = try #require(live.first { $0.id == c.account })
            let window = try #require(account.windows.first { $0.label == c.window })
            let want = scale == .remaining ? c.remaining : c.used
            let pace = UsageWindows.pace(window, stale: account.stale, now: now)
            let meter = UsageWindows.meter(window, pace: pace, scale: scale, stale: account.stale)
            #expect(UsageWindows.percentText(UsageWindows.shownPercent(window, scale: scale)) == want.shown, "\(c.account) \(c.window)")
            #expect("\(meter.tone)" == c.tone, "\(c.account) \(c.window)")
            #expect(account.stale == (c.stale ?? false) && meter.ink == (account.stale ? Color.secondary : meter.tone.ink), "\(c.account) \(c.window)")
            let words = UsageWindowRow.words(meter, pace: pace?.state).map(\.text)
            #expect(words.contains("已暂停") == (c.paused ?? false), "\(c.account) \(c.window)")
            // Paused never stands in for the pace, nor the pace for it.
            #expect(words.filter { $0 != "已暂停" } == (pace.flatMap { $0.state == .on ? nil : [UsageWindows.paceLabel($0.state)] } ?? []), "\(c.account) \(c.window)")
            #expect(meter.fill == want.fill, "\(c.account) \(c.window)")
            #expect(meter.pace == want.pace, "\(c.account) \(c.window)")
            #expect(meter.protect == want.protect, "\(c.account) \(c.window)")
        }
    }

    /// The row as it is drawn, not the words it is made from: Paused is on it from the protection line on and not before,
    /// on either scale, beside the number and on the line below where a large text size puts it.
    @Test(arguments: UsageWindows.PercentScale.allCases, [DynamicTypeSize.large, .xxxLarge])
    func pausedIsDrawnFromTheProtectionLineOn(_ scale: UsageWindows.PercentScale, _ size: DynamicTypeSize) throws {
        let f = try fixture()
        let now = try #require(JSON.parseDate(f.now))
        let live = UsageWindows.live(f.accounts, now: now)
        let word = try Drawing(Text(verbatim: "已暂停").font(Theme.Font.labelStrong).foregroundStyle(Theme.danger).fixedSize(), size: size).cropped()
        var drawn: [String: Bool] = [:]
        for c in f.cases {
            let account = try #require(live.first { $0.id == c.account })
            let window = try #require(account.windows.first { $0.label == c.window })
            let row = UsageWindowRow(name: account.name, window: window, scale: scale, stale: account.stale, now: now).frame(width: 320)
            let missing = try Drawing(row, size: size).missing(of: word)
            drawn["\(c.account) \(c.window)"] = missing < 0.5
            #expect((missing < 0.5) == (c.paused ?? false), "\(c.account) \(c.window): \(missing) of the word is missing")
        }
        // Before the line (89.5 used of 90), on it (90) and past it (91).
        #expect(drawn["line 5h"] == false && drawn["line 7d"] == true && drawn["protected 7d"] == true)
    }

    /// What a view draws on white: how far each pixel's green is from it, in which red and orange words are dark.
    private struct Drawing {
        var width: Int
        var height: Int
        var ink: [Int]

        init(width: Int, height: Int, ink: [Int]) {
            (self.width, self.height, self.ink) = (width, height, ink)
        }

        @MainActor init(_ view: some View, size: DynamicTypeSize) throws {
            let renderer = ImageRenderer(content: view.background(Color.white).environment(\.dynamicTypeSize, size).environment(\.colorScheme, .light))
            renderer.scale = 2
            let image = try #require(renderer.cgImage)
            var pixels = [UInt8](repeating: 255, count: image.width * image.height * 4)
            try pixels.withUnsafeMutableBytes { bytes in
                let context = try #require(CGContext(data: bytes.baseAddress, width: image.width, height: image.height, bitsPerComponent: 8,
                                                     bytesPerRow: image.width * 4, space: CGColorSpaceCreateDeviceRGB(),
                                                     bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue))
                context.draw(image, in: CGRect(x: 0, y: 0, width: image.width, height: image.height))
            }
            self.init(width: image.width, height: image.height, ink: stride(from: 1, to: pixels.count, by: 4).map { 255 - Int(pixels[$0]) })
        }

        /// Without the empty margin.
        func cropped() throws -> Drawing {
            let inked = ink.indices.filter { ink[$0] > 32 }
            let xs = inked.map { $0 % width }, ys = inked.map { $0 / width }
            let left = try #require(xs.min()), right = try #require(xs.max()), top = try #require(ys.min()), bottom = try #require(ys.max())
            return Drawing(width: right - left + 1, height: bottom - top + 1,
                           ink: (top...bottom).flatMap { y in (left...right).map { ink[y * width + $0] } })
        }

        /// How much of `word` is not where it fits best: 0 for the word itself, 1 for an empty place.
        func missing(of word: Drawing) -> Double {
            let whole = word.ink.reduce(0, +)
            guard whole > 0, word.width <= width, word.height <= height,
                  let mark = word.ink.indices.max(by: { word.ink[$0] < word.ink[$1] }) else { return 1 }
            var best = whole
            ink.withUnsafeBufferPointer { ink in
                word.ink.withUnsafeBufferPointer { wanted in
                    for y in 0...(height - word.height) {
                        for x in 0...(width - word.width) {
                            // Its darkest stroke first: elsewhere there is nothing to compare.
                            guard abs(ink[(y + mark / word.width) * width + x + mark % word.width] - wanted[mark]) < 64 else { continue }
                            var off = 0
                            for row in 0..<word.height where off < best {
                                for column in 0..<word.width { off += abs(ink[(y + row) * width + x + column] - wanted[row * word.width + column]) }
                            }
                            best = min(best, off)
                        }
                    }
                }
            }
            return Double(best) / Double(whole)
        }
    }

    @Test func theNumberSaysWhichShareItIs() throws {
        let window = UsageWindow(label: "5h", windowMinutes: 300, usedPercent: 62, resetsAt: nil)
        #expect(UsageWindows.shownText(window, scale: .remaining) == "剩 38%")
        #expect(UsageWindows.shownText(window, scale: .used) == "已用 62%")
    }

    @Test func remainingIsTheDefaultAndThePickIsKept() throws {
        let name = "usage-percent-scale-\(UUID().uuidString)"
        let defaults = try #require(UserDefaults(suiteName: name))
        defer { defaults.removePersistentDomain(forName: name) }
        let choice = UsagePercentScaleChoice(defaults: defaults)
        #expect(choice.scale == .remaining)
        choice.pick(.used, defaults: defaults)
        #expect(choice.scale == .used)
        #expect(UsagePercentScaleChoice(defaults: defaults).scale == .used)
        choice.pick(.remaining, defaults: defaults)
        #expect(UsagePercentScaleChoice(defaults: defaults).scale == .remaining)
    }

    /// A prepaid balance has an amount, no window: the phone's percentage cards leave it out rather than say 100 % left.
    @Test func aBalanceIsNeverAPercentage() throws {
        let f = try fixture()
        let now = try #require(JSON.parseDate(f.now))
        #expect(f.accounts.contains { $0.id == "prepaid" })
        #expect(!UsageWindows.live(f.accounts, now: now).contains { $0.id == "prepaid" })
    }
}
