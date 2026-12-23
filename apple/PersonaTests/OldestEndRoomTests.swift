import SwiftUI
import Testing
import UIKit
@testable import Persona

/// The room past the chat's oldest end while an accessibility client reads the app (`OldestEndRoom`): the page hung for
/// good as a short chat with a draft card was dragged up into its history.
@MainActor @Suite(.serialized) struct OldestEndRoomTests {
    /// The list a chat with a draft card on it was hung by, upside down as the chat's is, with the chat's sizes: a tall
    /// card at the newest end, short rows at the oldest, the footer over the page's lower half.
    private struct List: View {
        static let page = CGSize(width: 402, height: 811), above: CGFloat = 63, footer: CGFloat = 412, room: CGFloat = 80
        let accessibility: Bool
        let pin: ChatPin
        let made: () -> Void

        var body: some View {
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 16) {
                    ForEach(Array([290, 94, 92, 94, 92, 26].enumerated()), id: \.offset) { Color.blue.frame(height: $0.element) }
                    ProgressView().controlSize(.small).frame(maxWidth: .infinity).frame(height: 24).onAppear(perform: made)
                }
                .background { ChatPin.Finder(pin: pin) }
            }
            .flippedBack()
            .modifier(OldestEndRoom(room: Self.room, pin: pin))
            .contentMargins(.top, Self.footer, for: .scrollContent)
            .environment(\.accessibilityEnabled, accessibility)
            .padding(.top, Self.above)
            .ignoresSafeArea()
        }
    }

    @MainActor private final class Page {
        final class Count { var made = 0 }
        let window: UIWindow
        /// The page's view, sized by UIKit as a pushed one is.
        let view: UIView
        let pin = ChatPin()
        let list: UIScrollView
        /// How many times the row at the oldest end was made.
        private let count = Count()
        var made: Int { count.made }

        init(accessibility: Bool, height: CGFloat = List.page.height) async throws {
            let scene = try #require(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first)
            window = UIWindow(windowScene: scene)
            window.frame = CGRect(x: 0, y: 0, width: List.page.width, height: List.above + List.page.height)
            let host = UIHostingController(rootView: List(accessibility: accessibility, pin: pin) { [count] in count.made += 1 })
            window.rootViewController = UIViewController()
            window.rootViewController?.addChild(host)
            window.rootViewController?.view.addSubview(host.view)
            view = host.view
            view.frame = CGRect(x: 0, y: 0, width: List.page.width, height: List.above + height)
            host.didMove(toParent: window.rootViewController)
            window.isHidden = false
            window.layoutIfNeeded()
            try await Task.sleep(for: .milliseconds(200))
            func find(_ view: UIView) -> UIScrollView? { (view as? UIScrollView) ?? view.subviews.lazy.compactMap(find).first }
            list = try #require(find(host.view))
        }

        /// How far the list goes from its newest end.
        var reach: CGFloat {
            list.contentSize.height + list.adjustedContentInset.bottom - list.bounds.height + list.adjustedContentInset.top
        }

        func scroll(to y: CGFloat) async throws {
            list.contentOffset.y = y - list.adjustedContentInset.top
            try await Task.sleep(for: .milliseconds(16))
        }
    }

    @Test func rowsAtTheOldestEndAreMadeOnce() async throws {
        let page = try await Page(accessibility: true)
        for y in stride(from: 0, through: 500, by: 4) { try await page.scroll(to: CGFloat(y)) }
        // Taken away and made again on every pass, it hung the page on the way up.
        #expect((1 ... 2).contains(page.made), "\(page.made)")
    }

    /// UIKit gives a pushed page a few heights as it comes, these two of the Agent's chat over the Assistant. A page more and a
    /// page less than it was, the second came out 810.9999999999999 and 811.0000000000001 pt in turn: set again each time, it
    /// hung the app for good.
    @Test func aPageOfAnotherHeightIsMeasuredOnce() async throws {
        let page = try await Page(accessibility: true, height: 816.6862745098039)
        page.view.frame.size.height = List.above + List.page.height
        page.view.layoutIfNeeded()
        try await Task.sleep(for: .milliseconds(200))
        #expect(abs(page.pin.past - List.page.height) <= 0.5, "\(page.pin.past)")
        #expect(abs(page.list.bounds.height - 2 * List.page.height) <= 1, "\(page.list.bounds.height)")
    }

    @Test func theListStaysWhereItIsOnThePage() async throws {
        let plain = try await Page(accessibility: false), read = try await Page(accessibility: true)
        #expect(plain.list.bounds.height == List.page.height)
        #expect(read.list.bounds.height == 2 * List.page.height)
        for page in [plain, read] { try await page.scroll(to: 500) }
        #expect(abs(plain.reach - read.reach) <= 1)
        for page in [plain, read] {
            let frame = page.list.convert(page.list.bounds, to: nil), inset = page.list.adjustedContentInset
            let bottom = List.above + List.page.height
            #expect(abs(frame.maxY - bottom) <= 1)
            #expect(abs(frame.minY + inset.bottom - (List.above + List.room)) <= 1)
            #expect(abs(frame.maxY - inset.top - (bottom - List.footer)) <= 1)
        }
        // Jumps go by the page's height, and a client reads the list as its part on the page.
        #expect(read.pin.past == List.page.height && plain.pin.past == 0)
        for page in [plain, read] {
            // Not `accessibilityFrame`: until a client has come, UIKit answers zero for any view.
            let shown = page.list.convert(page.pin.shown(page.list), to: nil)
            #expect(abs(shown.minY - List.above) <= 1 && abs(shown.height - List.page.height) <= 1, "\(shown)")
        }
    }
}
