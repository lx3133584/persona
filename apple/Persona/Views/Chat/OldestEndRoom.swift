import SwiftUI

/// The room past the chat's oldest end (`room`), and while an accessibility client reads the app one screen more of it
/// above the page, where nobody sees it.
///
/// Dragging a short chat with a draft card up into its history hung the app at 100 % CPU for good. Once VoiceOver, Voice
/// Control or a UI test has read the page, a `LazyVStack` also makes the rows of one more screen past what is shown, but
/// only down to `content height + room at that end - one screen`, and the content height is a guess for the rows it
/// has not made: as many average rows. A tall card made the guess high, so the short rows at the oldest end (the day, the
/// loading spinner) were made; measured, they made the content shorter and fell past that limit, so they were taken
/// away; the guess was high again. Every pass queued the next one (`LazyLayoutViewCache.signalPrefetch`).
///
/// With a whole screen of room at that end no row there is ever past the limit, so none made is taken away. The list
/// runs on by as much above the page, so the part of it between its margins, which rests, jumps, VoiceOver's pages and
/// what counts as visible all go by, stays where it is. What runs on is clipped, as the list's own edge did, and the
/// list is read as its part on the page (`ChatPin.attach`).
struct OldestEndRoom: ViewModifier {
    let room: CGFloat
    let pin: ChatPin
    @Environment(\.accessibilityEnabled) private var accessibility
    @State private var height: CGFloat = 0 // the list's on the page

    func body(content: Content) -> some View {
        let past = accessibility ? height : 0
        content
            .contentMargins(.bottom, room + past, for: .scrollContent) // the list is upside down: its oldest end is its bottom
            .padding(.top, -past)
            .clipped()
            .contentShape(.rect) // cut off, it would still take the touches of what the page has above the list
            // Only a height that is another one. Measured with `past` added and taken away again, the same page came out
            // 811.0000000000001 and 810.9999999999999 pt in turn; each set the state, laid the page out and measured the
            // other, and a chat pushed while a client read the app never came up, at 100 % CPU.
            .onGeometryChange(for: CGFloat.self, of: { $0.size.height }) { if abs($0 - height) > 0.5 { height = $0 } }
            .onChange(of: past, initial: true) { pin.past = past }
    }
}
