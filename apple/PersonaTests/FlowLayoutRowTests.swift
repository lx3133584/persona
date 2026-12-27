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
}
