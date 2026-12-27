import SwiftUI
import Testing
import UIKit
@testable import Persona

/// A row of chips is drawn on the lines it was measured with. Measured from 0 and placed from where it stands, the same
/// widths added up a hair apart: a row that just fitted broke once more, and a board card's date hung out of the card.
@MainActor struct FlowLayoutRowTests {
    private struct Box: UIViewRepresentable {
        let tag: Int
        func makeUIView(context: Context) -> UIView {
            let view = UIView()
            view.tag = tag
            return view
        }
        func updateUIView(_ view: UIView, context: Context) {}
    }

    @Test func aRowThatFitsStaysOnItsLine() throws {
        let scene = try #require(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first)
        let rows = 120
        let page = VStack(alignment: .leading, spacing: 0) {
            ForEach(0 ..< rows, id: \.self) { i in
                FlowLayoutRow(spacing: 6) {
                    Box(tag: 1000 + i).frame(width: 41.1 + Double(i % 7) / 3, height: 4)
                    Box(tag: 2000 + i).frame(width: 97.7 + Double(i % 11) / 9, height: 4)
                }
                .padding(.leading, 16 + Double(i) * 0.37)
            }
        }
        let window = UIWindow(windowScene: scene)
        window.frame = CGRect(x: 0, y: 0, width: 390, height: 800)
        window.rootViewController = UIHostingController(rootView: page)
        window.isHidden = false
        defer { window.isHidden = true }
        window.layoutIfNeeded()
        var broken: [Int] = []
        for i in 0 ..< rows {
            let a = try #require(window.viewWithTag(1000 + i)), b = try #require(window.viewWithTag(2000 + i))
            if abs(a.convert(a.bounds, to: window).minY - b.convert(b.bounds, to: window).minY) > 0.5 { broken.append(i) }
        }
        #expect(broken.isEmpty, "broken once more: \(broken)")
    }

    /// One too many for the line still goes to the next.
    @Test func aRowThatDoesNotFitBreaks() throws {
        let scene = try #require(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first)
        let page = FlowLayoutRow(spacing: 6) {
            Box(tag: 1).frame(width: 60, height: 4)
            Box(tag: 2).frame(width: 60, height: 4)
        }.frame(width: 125)
        let window = UIWindow(windowScene: scene)
        window.frame = CGRect(x: 0, y: 0, width: 390, height: 800)
        window.rootViewController = UIHostingController(rootView: page)
        window.isHidden = false
        defer { window.isHidden = true }
        window.layoutIfNeeded()
        let a = try #require(window.viewWithTag(1)), b = try #require(window.viewWithTag(2))
        #expect(b.convert(b.bounds, to: window).minY >= a.convert(a.bounds, to: window).maxY)
    }

    /// Where a row starts at a fraction of a point the widths add up to a hair more than they measured. The last chip
    /// stayed out of the row's height then, over what is under it.
    @Test func chipsThatFitOneLineStayOnIt() throws {
        var off: [String] = []
        for step in 0..<60 {
            let widths = [54 + CGFloat(step) / 3, 108.0 + CGFloat(step * 7 % 11) / 3, 61 + CGFloat(step * 5 % 13) / 3]
            for start in [30 + CGFloat(1) / 3, 34, 14 + CGFloat(2) / 3] where try !lastIsOnTheFirstLine(widths, start: start, width: 402) {
                off.append("\(widths) from \(start)")
            }
        }
        #expect(off.isEmpty, "\(off.count) of 180: \(off.prefix(3))")
    }

    @Test func chipsThatDoNotFitWrap() throws {
        #expect(try !lastIsOnTheFirstLine([120, 120, 100], start: 14, width: 360))
        #expect(try lastIsOnTheFirstLine([150, 150, 30], start: 14, width: 360))
    }

    /// Whether the third of three blocks, the blue one, is where the first line has it.
    private func lastIsOnTheFirstLine(_ widths: [CGFloat], start: CGFloat, width: CGFloat) throws -> Bool {
        let colors: [Color] = [.red, .green, Color(red: 0, green: 0, blue: 1)]
        let row = FlowLayoutRow(spacing: 8) {
            ForEach(0..<3, id: \.self) { colors[$0].frame(width: widths[$0], height: 10) }
        }
        let renderer = ImageRenderer(content: row.padding(.leading, start).frame(width: width, alignment: .topLeading).background(Color.white))
        renderer.scale = 1
        let image = try #require(renderer.cgImage)
        var pixel = [UInt8](repeating: 0, count: 4)
        let at = CGPoint(x: start + widths[0] + widths[1] + 16 + widths[2] / 2, y: 5)
        try pixel.withUnsafeMutableBytes { bytes in
            let context = try #require(CGContext(data: bytes.baseAddress, width: 1, height: 1, bitsPerComponent: 8, bytesPerRow: 4,
                                                 space: CGColorSpaceCreateDeviceRGB(), bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue))
            context.draw(image, in: CGRect(x: -at.x, y: at.y - CGFloat(image.height) + 1, width: CGFloat(image.width), height: CGFloat(image.height)))
        }
        return pixel[2] > 200 && pixel[0] < 60 && pixel[1] < 60
    }
}
