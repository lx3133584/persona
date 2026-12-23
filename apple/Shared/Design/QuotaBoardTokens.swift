#if os(iOS)
import SwiftUI

/// The Quota Board widget's look (docs/apple/home-widgets.md「Quota Board」): the web quota board's glass, liquid and ring,
/// drawn still. A table of its own, as `HomeWidgetTokens` is: the widget extension does not build `Theme`.
nonisolated struct QuotaBoardPalette: Sendable {
    typealias Stops = [Gradient.Stop]

    var canvas: Color
    var glows: [Color]
    var card: Color
    var cardEdge: Color
    var cardShine: Color
    var divider: Color

    var name: Color
    var number: Color
    var claudeNumber: Color
    var muted: Color
    var alarm: Color
    var ice: Color
    var old: Color
    var badge: Color
    var badgeFill: Color
    var oldFill: Color

    var gpt: Color
    var claude: Color
    var google: Color

    var glass: Stops
    var tubeGlass: Stops
    var glassEdge: Color
    var glassInnerLight: Color
    var glassInnerDark: Color
    var glassShade: Color
    var glassOld: Stops
    var glassOldEdge: Color
    var alarmEdge: Color
    var outEdge: Color
    var shine: Color
    var shineFar: Color
    var mark: Color

    var gptLiquid: Stops
    var gptWaveBack: Color
    var gptWaveFront: Color
    var claudeLiquid: Stops
    var claudeCrest: Color
    var claudeWarmth: Color
    var liquidSides: Stops
    var claudeSides: Stops
    var lowLiquid: Stops
    var lowWaveBack: Color
    var lowWaveFront: Color
    var iceLiquid: Stops
    var iceSides: Stops
    var iceFoot: Color
    var iceGlass: Stops
    var iceEdge: Color
    var iceGlow: Color
    var iceTag: Color
    var iceTagFill: Color
    var iceTagEdge: Color

    var pill: Color
    var pillEdge: Color
    var pillOutline: Color
    var pillShade: Color
    var pillNumber: Color
    var pillAlarm: Color

    var ringWall: Color
    var ringBore: Color?
    var ringOld: Color
    var ringOutWall: Color
    var ringOutBore: Color
    var ringColors: [Stops]
    var ringDots: [Color]
    var ringGlow: [Double]
    var ringCore: [Color]
    var ringGlint: [Color]
    var ringIce: Color
    var ringFrost: Color
    var gBody: Stops
    var gRim: Stops
    var gShine: Color

    static func of(_ scheme: ColorScheme) -> QuotaBoardPalette { scheme == .dark ? dark : light }

    static let dark = QuotaBoardPalette(
        canvas: rgb(0x070B12),
        glows: [rgb(0x10B981, 0.07), rgb(0xF59E0B, 0.025), rgb(0x38BDF8, 0.06)],
        card: rgb(0x0F172A, 0.65), cardEdge: rgb(0xFFFFFF, 0.10), cardShine: rgb(0xFFFFFF, 0.14), divider: rgb(0xFFFFFF, 0.08),
        name: rgb(0xCBD5E1), number: rgb(0xF8FAFC), claudeNumber: rgb(0xFBBF24), muted: rgb(0x94A3B8), alarm: rgb(0xFDA4AF),
        ice: rgb(0x7DD3FC), old: rgb(0xFBBF24), badge: rgb(0xCBD5E1), badgeFill: rgb(0x94A3B8, 0.13), oldFill: rgb(0xF59E0B, 0.18),
        gpt: rgb(0x10B981), claude: rgb(0xF59E0B), google: rgb(0x38BDF8),
        glass: [stop(0xFFFFFF, 0.08, 0), stop(0x0F172A, 0.42, 0.45), stop(0x020617, 0.62, 1)],
        tubeGlass: [stop(0xFFFFFF, 0.09, 0), stop(0x94A3B8, 0.04, 0.38), stop(0x020617, 0.44, 1)],
        glassEdge: rgb(0xFFFFFF, 0.24), glassInnerLight: rgb(0xFFFFFF, 0.22), glassInnerDark: rgb(0x000000, 0.48), glassShade: rgb(0x000000, 0.42),
        glassOld: [stop(0xCBD5E1, 0.16, 0), stop(0x64748B, 0.14, 1)], glassOldEdge: rgb(0x94A3B8, 0.40),
        alarmEdge: rgb(0xFB7185, 0.56), outEdge: rgb(0xF87171, 0.72),
        shine: rgb(0xFFFFFF, 0.42), shineFar: rgb(0xFFFFFF, 0.14), mark: rgb(0xFFFFFF, 0.30),
        gptLiquid: [stop(0x1CC4DC, 0.92, 0), stop(0x0EA87E, 0.95, 0.46), stop(0x047456, 0.99, 1)],
        gptWaveBack: rgb(0x34D399, 0.54), gptWaveFront: rgb(0x67E8F9, 0.88),
        claudeLiquid: [stop(0xF8BC30, 1, 0), stop(0xE88A12, 1, 0.46), stop(0xBA560C, 1, 1)],
        claudeCrest: rgb(0xFEF3C7, 0.72), claudeWarmth: rgb(0xFFD58A, 0.34),
        liquidSides: [stop(0x000000, 0.24, 0), stop(0xA7F3D0, 0.10, 0.24), stop(0xA7F3D0, 0, 0.56), stop(0x000000, 0.24, 1)],
        claudeSides: [stop(0x451A03, 0.36, 0), stop(0xFFF0C4, 0.10, 0.24), stop(0xFFF0C4, 0, 0.52), stop(0x451A03, 0.34, 1)],
        lowLiquid: [stop(0xFB7185, 0.96, 0), stop(0xF43F5E, 1, 0.46), stop(0xBE123C, 1, 1)],
        lowWaveBack: rgb(0xFB7185, 0.55), lowWaveFront: rgb(0xFECDD3, 0.88),
        iceLiquid: [stop(0x7FDCFD, 1, 0), stop(0x27AAF2, 1, 0.44), stop(0x0E70D4, 1, 1)], iceSides: frozenSides, iceFoot: rgb(0xBEF6FF, 0.72),
        iceGlass: [stop(0x60A5E6, 0.18, 0), stop(0x1E5AAA, 0.14, 1)], iceEdge: rgb(0xD6F0FF, 0.95), iceGlow: rgb(0x38AAF5, 0.6),
        iceTag: rgb(0xE0F2FE), iceTagFill: rgb(0x0A2240, 0.88), iceTagEdge: rgb(0x7DD3FC, 0.56),
        pill: rgb(0x05101C, 0.56), pillEdge: rgb(0xFFFFFF, 0.16), pillOutline: .clear, pillShade: rgb(0x000000, 0.26),
        pillNumber: rgb(0xFFFFFF), pillAlarm: rgb(0xFDA4AF),
        ringWall: rgb(0x94A3B8, 0.16), ringBore: rgb(0x080E1A, 0.62), ringOld: rgb(0x94A3B8, 0.44),
        ringOutWall: rgb(0xFB7185, 0.72), ringOutBore: rgb(0x090F1D, 0.88),
        ringColors: [[stop(0x60A5FA, 1, 0), stop(0x3B82F6, 1, 0.5), stop(0x1D4ED8, 1, 1)],
                     [stop(0x22D3EE, 1, 0), stop(0x0C9DB5, 1, 0.5), stop(0x0A6E86, 1, 1)],
                     [stop(0x818CF8, 1, 0), stop(0x6366F1, 1, 0.52), stop(0x4338CA, 1, 1)]],
        ringDots: [rgb(0x3D8BFF), rgb(0x22D3EE), rgb(0x818CF8)],
        ringGlow: [0.24, 0.15, 0.24],
        ringCore: [rgb(0xFFFFFF, 0.14), rgb(0xE0FCFF, 0.08), rgb(0xEEF2FF, 0.13)],
        ringGlint: [rgb(0xFFFFFF, 0.24), rgb(0xFFFFFF, 0.15), rgb(0xFFFFFF, 0.24)],
        ringIce: rgb(0x94C6E8, 0.54), ringFrost: rgb(0xE0F2FE, 0.88),
        gBody: [stop(0xE2E8F0, 0.48, 0), stop(0x94A3B8, 0.24, 0.52), stop(0xBAC8DC, 0.34, 1)],
        gRim: [stop(0xFFFFFF, 0.48, 0), stop(0x94A3B8, 0.14, 0.52), stop(0x94A3B8, 0.22, 1)], gShine: rgb(0xFFFFFF, 0.30))

    static let light = QuotaBoardPalette(
        canvas: rgb(0xF4F6F9),
        glows: [rgb(0x10B981, 0.05), rgb(0xF59E0B, 0.03), rgb(0x38BDF8, 0.05)],
        card: rgb(0xFFFFFF, 0.78), cardEdge: rgb(0xFFFFFF, 0.96), cardShine: rgb(0xFFFFFF, 1), divider: rgb(0x94A3B8, 0.22),
        name: rgb(0x334155), number: rgb(0x0F172A), claudeNumber: rgb(0xA44804), muted: rgb(0x64748B), alarm: rgb(0xBE123C),
        ice: rgb(0x0369A1), old: rgb(0x92400E), badge: rgb(0x334155), badgeFill: rgb(0x0F172A, 0.065), oldFill: rgb(0xF59E0B, 0.16),
        gpt: rgb(0x059669), claude: rgb(0xD97706), google: rgb(0x0284C7),
        glass: [stop(0xE2E8F0, 0.36, 0), stop(0xF8FAFC, 0.54, 0.48), stop(0xCBD5E1, 0.40, 1)],
        tubeGlass: [stop(0xE2E8F0, 0.34, 0), stop(0xF8FAFC, 0.56, 0.44), stop(0xCBD5E1, 0.38, 1)],
        glassEdge: rgb(0x64748B, 0.32), glassInnerLight: rgb(0xFFFFFF, 0.96), glassInnerDark: rgb(0x64748B, 0.16), glassShade: rgb(0x0F172A, 0.10),
        glassOld: [stop(0xF1F5F9, 0.76, 0), stop(0xE2E8F0, 0.56, 1)], glassOldEdge: rgb(0x64748B, 0.42),
        alarmEdge: rgb(0xE11D48, 0.44), outEdge: rgb(0xE11D48, 0.62),
        shine: rgb(0xFFFFFF, 0.62), shineFar: rgb(0xFFFFFF, 0.36), mark: rgb(0x0F172A, 0.24),
        gptLiquid: [stop(0x10AEDA, 0.88, 0), stop(0x0D9488, 0.94, 0.48), stop(0x047456, 0.98, 1)],
        gptWaveBack: rgb(0x34D399, 0.54), gptWaveFront: rgb(0x38BDF8, 0.88),
        claudeLiquid: [stop(0xF8BC30, 1, 0), stop(0xE88A12, 1, 0.48), stop(0xBA560C, 1, 1)],
        claudeCrest: rgb(0xFEF3C7, 0.72), claudeWarmth: .clear,
        liquidSides: [stop(0x064E3B, 0.18, 0), stop(0xCCFBF1, 0.14, 0.26), stop(0xCCFBF1, 0, 0.56), stop(0x064E3B, 0.18, 1)],
        claudeSides: [stop(0x92400E, 0.24, 0), stop(0xFFF0C8, 0.12, 0.24), stop(0xFFF0C8, 0, 0.52), stop(0x92400E, 0.22, 1)],
        lowLiquid: [stop(0xFB7185, 0.96, 0), stop(0xF43F5E, 1, 0.46), stop(0xBE123C, 1, 1)],
        lowWaveBack: rgb(0xFB7185, 0.55), lowWaveFront: rgb(0xFECDD3, 0.88),
        iceLiquid: [stop(0x6FD3FB, 1, 0), stop(0x1FA0EE, 1, 0.44), stop(0x0C68CE, 1, 1)], iceSides: frozenSides, iceFoot: rgb(0xBEF6FF, 0.72),
        iceGlass: [stop(0xF0F9FF, 0.72, 0), stop(0xE0F2FE, 0.48, 1)], iceEdge: rgb(0x5DB4EA), iceGlow: rgb(0x0EA5E9, 0.45),
        iceTag: rgb(0x0C4A6E), iceTagFill: rgb(0xFFFFFF, 0.92), iceTagEdge: rgb(0x0284C7, 0.44),
        pill: rgb(0xFFFFFF, 0.84), pillEdge: rgb(0xFFFFFF, 0.96), pillOutline: rgb(0x0F172A, 0.11), pillShade: rgb(0x0F172A, 0.10),
        pillNumber: rgb(0x0B1726), pillAlarm: rgb(0x9F1239),
        ringWall: rgb(0x0F172A, 0.09), ringBore: nil, ringOld: rgb(0x64748B, 0.52),
        ringOutWall: rgb(0xE11D48, 0.62), ringOutBore: rgb(0xF9FAFC),
        ringColors: [[stop(0x60A5FA, 1, 0), stop(0x3B82F6, 1, 0.5), stop(0x1D4ED8, 1, 1)],
                     [stop(0x26B8CC, 1, 0), stop(0x0C8FA4, 1, 0.5), stop(0x08697D, 1, 1)],
                     [stop(0x818CF8, 1, 0), stop(0x6366F1, 1, 0.52), stop(0x4338CA, 1, 1)]],
        ringDots: [rgb(0x3D8BFF), rgb(0x0C8FA4), rgb(0x818CF8)],
        ringGlow: [0.14, 0.10, 0.14],
        ringCore: [rgb(0xFFFFFF, 0.18), rgb(0xFFFFFF, 0.10), rgb(0xFFFFFF, 0.18)],
        ringGlint: [rgb(0xFFFFFF, 0.42), rgb(0xFFFFFF, 0.42), rgb(0xFFFFFF, 0.42)],
        ringIce: rgb(0x0EA5E9, 0.46), ringFrost: rgb(0xE0F2FE, 0.88),
        gBody: [stop(0x94A3B8, 0.50, 0), stop(0x64748B, 0.56, 0.52), stop(0x475569, 0.68, 1)],
        gRim: [stop(0xFFFFFF, 0.88, 0), stop(0x64748B, 0.30, 0.52), stop(0x334155, 0.46, 1)], gShine: rgb(0xFFFFFF, 0.42))

    /// Ice looks the same in both schemes: pale at the walls, deeper in the middle, and cut into light and dark facets.
    private static let frozenSides: Stops = [stop(0xC4F0FF, 0.6, 0), stop(0xC4F0FF, 0, 0.2), stop(0x0A55C2, 0.24, 0.52), stop(0xC4F0FF, 0, 0.82), stop(0xC4F0FF, 0.42, 1)]
    static let facetLight = rgb(0xE2F8FF)
    static let facetDark = rgb(0x0A55C2)
    static let snowShade = rgb(0x8FD0FB)

    private static func rgb(_ hex: UInt32, _ alpha: Double = 1) -> Color {
        Color(.sRGB, red: Double(hex >> 16 & 0xFF) / 255, green: Double(hex >> 8 & 0xFF) / 255, blue: Double(hex & 0xFF) / 255, opacity: alpha)
    }

    private static func stop(_ hex: UInt32, _ alpha: Double, _ at: CGFloat) -> Gradient.Stop {
        Gradient.Stop(color: rgb(hex, alpha), location: at)
    }
}

/// The medium widget's measures. It is drawn for the two sizes the design has (338 × 158 and 364 × 170); every other
/// iPhone's medium widget falls on the line through them.
nonisolated struct QuotaBoardMetrics: Sendable {
    var size: CGSize

    /// 0 at 338 × 158, 1 at 364 × 170, and past both ends for smaller and larger phones.
    private var t: CGFloat { min((size.width - 338) / 26, (size.height - 158) / 12) }
    private func between(_ small: CGFloat, _ large: CGFloat) -> CGFloat { small + (large - small) * t }

    var top: CGFloat { between(10, 11) }
    var bottom: CGFloat { between(11, 12) }
    var side: CGFloat { between(11, 12) }
    var gptZone: CGFloat { zones * 78 / 340 }
    var claudeZone: CGFloat { zones * 106 / 340 }
    var googleZone: CGFloat { zones * 156 / 340 }
    private var zones: CGFloat { size.width - side * 2 }

    static let brandLine: CGFloat = 13
    static let brandMark: CGFloat = 10.5
    static let brandType: CGFloat = 9
    static let brandGap: CGFloat = 4
    static let badgeType: CGFloat = 8.5
    static let dot: CGFloat = 5

    var cup: CGSize { CGSize(width: between(58, 62), height: between(82, 88)) }
    /// The glass is thicker at its foot than at its sides.
    static let cupGlass = EdgeInsets(top: 2.1, leading: 2.1, bottom: 3.1, trailing: 2.1)
    static let tubeGlass = EdgeInsets(top: 2.35, leading: 2.1, bottom: 3.25, trailing: 2.1)
    static let glassEdge: CGFloat = 0.85
    var cupNumber: CGFloat { between(15.5, 16.5) }
    var cupNumberFull: CGFloat { between(12.5, 13.5) }

    var tube: CGSize { CGSize(width: between(31, 34), height: between(73, 80)) }
    /// Shorter when each account needs its name above and a line of words below.
    var tubeNoted: CGSize { CGSize(width: between(31, 34), height: between(58, 65)) }
    var tubeNumber: CGFloat { between(14, 15) }
    var tubeNumberFull: CGFloat { between(12, 13) }

    var ring: CGFloat { between(82, 90) }
    var ringNoted: CGFloat { between(66, 74) }
    var ringBlocked: CGFloat { between(58, 66) }
    var ringNumber: CGFloat { between(12, 13) }
    var ringNumberFull: CGFloat { between(10.5, 11) }

    var name: CGFloat { between(9, 9.5) }
    var nameLine: CGFloat { between(11, 12) }
    var note: CGFloat { between(8.6, 9) }

    /// How far a line of words may shrink before it would be cut.
    static let wordMinScale: CGFloat = 0.82
    /// An old number steps back but still reads (4.5 : 1 on the light card).
    static let oldNumber: Double = 0.88
    /// How much of the reader's larger text size the widget has room for.
    static let largestText: CGFloat = 1.14
}
#endif
