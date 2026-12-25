import Foundation
import PersonaWire
import SwiftUI
import Testing
import UIKit
@testable import Persona

/// What tells one account or computer from the next on the Resources page is drawn, never cut off. Two rows that differ
/// only at the end of a name, or only in the memory, must not make the same picture: with the end cut off they did.
@Suite(.serialized) @MainActor
struct ResourcesNamesLayoutTests {
    private let now = Date(timeIntervalSince1970: 1_793_000_000)
    /// The default text size, one above it, and the largest the interface takes.
    nonisolated private static let sizes: [DynamicTypeSize] = [.large, .xLarge, .xxxLarge]
    /// The narrowest iPhone the app runs on, and the one the screenshots are of.
    nonisolated private static let phones: [CGFloat] = [375, 402]
    /// Names of accounts of one provider: short ones, and long ones that differ in their last letter only.
    nonisolated private static let names = [["Claude 主力号", "Claude 备用号"],
                                            ["Claude 团队共享账号（示例研发组，工作日白天使用）甲", "Claude 团队共享账号（示例研发组，工作日白天使用）乙"],
                                            ["claude-team-shared-seat@example.com-1", "claude-team-shared-seat@example.com-2"]]

    @Test(arguments: sizes, names) func theTimelineTellsAccountsApart(_ size: DynamicTypeSize, _ pair: [String]) throws {
        for phone in Self.phones {
            let pictures = try pair.map { try picture(timeline($0), width: phone - 64, size: size) }
            #expect(pictures[0] != pictures[1], "\(size), \(phone) pt: “\(pair[0])” and “\(pair[1])” look the same")
        }
    }

    @Test(arguments: sizes, names) func theQuotaListTellsAccountsApart(_ size: DynamicTypeSize, _ pair: [String]) throws {
        for phone in Self.phones {
            let pictures = try pair.map { try picture(UsageAccountBlock(account: account($0), scale: .remaining, now: now), width: phone - 64, size: size) }
            #expect(pictures[0] != pictures[1], "\(size), \(phone) pt: “\(pair[0])” and “\(pair[1])” look the same")
        }
    }

    /// A time left that ends far right stays inside the card, whatever the text size.
    @Test(arguments: sizes) func theTimeLeftStaysInTheCard(_ size: DynamicTypeSize) throws {
        for hours in [3.0, 100, 120, 160] {
            let width: CGFloat = 311, margin: CGFloat = 16 // the card's own padding
            let view = timeline("Claude", hours: hours).frame(width: width, alignment: .leading)
            let image = try #require(render(view.padding(.trailing, 200), width: width + 200, size: size).cgImage)
            let scale = CGFloat(image.width) / (width + 200)
            let beyond = try #require(image.cropping(to: CGRect(x: (width + margin) * scale, y: 0, width: (200 - margin) * scale, height: CGFloat(image.height))))
            #expect(try isBlank(beyond), "\(size), \(hours) h: the time left runs out of the card")
        }
    }

    @Test(arguments: sizes) func theComputersMemoryIsDrawn(_ size: DynamicTypeSize) throws {
        for phone in Self.phones {
            let pictures = try [252, 128].map { try picture(card(memory: $0), width: phone - 32, size: size) }
            #expect(pictures[0] != pictures[1], "\(size), \(phone) pt: 252 GB and 128 GB look the same")
        }
    }

    /// It wraps after a "·" only, past the system's name: a number is never parted from its unit.
    @Test func theHardwareLineKeepsNumbersWithTheirUnits() {
        let line = MachineCard.subtitle(machine(memory: 252), system: machine(memory: 252).system)
        #expect(line.replacingOccurrences(of: "\u{00A0}", with: " ") == "Example Linux 2 (long name) · 64 核 · 252 GB")
        let words = line.dropFirst("Example Linux 2 (long name)".count).split(separator: " ")
        #expect(words.map(String.init) == ["\u{00A0}·", "64\u{00A0}核\u{00A0}·", "252\u{00A0}GB"])
    }

    @Test(arguments: sizes, names) func theTightestQuotaSaysWhichAccountAndWindow(_ size: DynamicTypeSize, _ pair: [String]) async throws {
        for width in Self.tiles {
            let main = try await tile(pair[0], "7d", width: width, size: size)
            #expect(try await main != tile(pair[1], "7d", width: width, size: size), "\(size), \(width) pt: “\(pair[0])” and “\(pair[1])” look the same")
            #expect(try await main != tile(pair[0], "5h", width: width, size: size), "\(size), \(width) pt: 7d and 5h of “\(pair[0])” look the same")
        }
    }

    /// The window goes on its own line only under a name that would push it off.
    @Test func aShortNameKeepsItsWindowBesideIt() throws {
        for width in Self.tiles {
            let together = Text(verbatim: "Claude 备用号 · 7d").font(Theme.Font.label).foregroundStyle(.secondary)
            let drawn = try picture(ResourcesQuotaTileAccount(account: "Claude 备用号", window: "7d"), width: width, size: .large)
            #expect(try drawn == picture(together, width: width, size: .large), "\(width) pt")
        }
    }

    /// Under a name of three lines the window is a whole line, as large as the name.
    @Test func aLongNamesWindowIsAsLargeAsTheName() throws {
        let name = "release-screenshots.bot@dev-team.example.com"
        for width in Self.tiles {
            let apart = VStack(alignment: .leading, spacing: 0) {
                Text(verbatim: name).lineLimit(3).truncationMode(.middle)
                Text(verbatim: "7d")
            }.font(Theme.Font.label).foregroundStyle(.secondary)
            let drawn = try picture(ResourcesQuotaTileAccount(account: name, window: "7d"), width: width, size: .large)
            #expect(try drawn == picture(apart, width: width, size: .large), "\(width) pt")
        }
    }

    // MARK: - Helpers

    /// The tightest-quota tile's inside: a third of a phone's page, less the tiles' gaps and padding.
    nonisolated private static let tiles: [CGFloat] = [85, 94]

    private func tile(_ name: String, _ window: String, width: CGFloat, size: DynamicTypeSize) async throws -> Data {
        let hub = FakeHub(), store = UsageWindowsStore()
        hub.on("GET", "/api/v1/usage/windows", json: #"""
        {"accounts":[{"id":"a","provider":"claude","name":"\#(name)","windows":[
          {"label":"\#(window)","window_minutes":10080,"used_percent":94,"resets_at":"2099-01-01T00:00:00Z"}]}]}
        """#)
        await store.load(.init(groups: ["h"], multi: false, up: ["h": hub.client]))
        try #require(store.accounts.count == 1)
        return try picture(ResourcesQuotaTileView(store: store), width: width, size: size)
    }

    private func account(_ name: String, hours: Double = 13) -> UsageAccount {
        UsageAccount(id: "a", provider: "claude", name: name,
                     windows: [UsageWindow(label: "7d", windowMinutes: 10080, usedPercent: 40, resetsAt: now.addingTimeInterval(hours * 3600))],
                     sampledAt: now.addingTimeInterval(-60))
    }

    private func timeline(_ name: String, hours: Double = 13) -> some View {
        UsageResetTimelineChart(rows: UsageWindows.timelineRows([account(name, hours: hours)], now: now), now: now)
    }

    private func machine(memory: Int64) -> Machine {
        var m = Machine(id: "example", name: "Example", kind: "ssh", online: true)
        m.system = MachineSystem(os: "linux", distro: "debian", name: "Example Linux 2 (long name)", cores: 64, memory: memory << 30)
        return m
    }

    private func card(memory: Int64) -> some View {
        MachineCard(machine: machine(memory: memory), tally: AgentTally([]), showsMetrics: false).environment(AppModel.shared)
    }

    /// The view as the phone draws it, as PNG data; drawn twice it is the same.
    private func picture(_ view: some View, width: CGFloat, size: DynamicTypeSize) throws -> Data {
        let first = try #require(render(view, width: width, size: size).pngData())
        #expect(try first == render(view, width: width, size: size).pngData(), "the same view drew two pictures")
        return first
    }

    private func render(_ view: some View, width: CGFloat, size: DynamicTypeSize) throws -> UIImage {
        let content = view.frame(width: width, alignment: .leading).fixedSize(horizontal: false, vertical: true)
            .environment(\.dynamicTypeSize, size).environment(\.colorScheme, .light)
        let host = UIHostingController(rootView: content)
        host.safeAreaRegions = []
        let window = UIWindow(windowScene: try #require(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first))
        window.frame = CGRect(origin: .zero, size: host.sizeThatFits(in: CGSize(width: width, height: 4000)))
        window.rootViewController = host
        window.backgroundColor = .white
        host.view.backgroundColor = .white
        window.isHidden = false
        window.layoutIfNeeded()
        defer {
            window.isHidden = true
            window.rootViewController = nil
        }
        return UIGraphicsImageRenderer(bounds: window.bounds).image { _ in window.drawHierarchy(in: window.bounds, afterScreenUpdates: true) }
    }

    /// One colour all over.
    private func isBlank(_ image: CGImage) throws -> Bool {
        var pixels = [UInt8](repeating: 0, count: image.width * image.height * 4)
        let context = try #require(CGContext(data: &pixels, width: image.width, height: image.height, bitsPerComponent: 8, bytesPerRow: image.width * 4,
                                             space: CGColorSpaceCreateDeviceRGB(), bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue))
        context.draw(image, in: CGRect(x: 0, y: 0, width: image.width, height: image.height))
        return stride(from: 0, to: pixels.count, by: 4).allSatisfy { i in (0..<4).allSatisfy { abs(Int(pixels[i + $0]) - Int(pixels[$0])) <= 2 } }
    }
}
