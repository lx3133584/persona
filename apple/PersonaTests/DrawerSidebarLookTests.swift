import SwiftUI
import Testing
import UIKit
@testable import Persona

private struct NonAllowlistedHostProbeKey: EnvironmentKey {
    static let defaultValue = "default-host-value"
}

private extension EnvironmentValues {
    var nonAllowlistedHostProbe: String {
        get { self[NonAllowlistedHostProbeKey.self] }
        set { self[NonAllowlistedHostProbeKey.self] = newValue }
    }
}

/// The drawer's sidebar takes its look from the window it is drawn in (#4496). It is rendered by a hosting controller of
/// its own (`DrawerSidebarHost`) with an explicit allowlisted environment (`SidebarEnvironment`), never
/// `.environment(\.self, ...)`, so host-private SwiftUI focus/responder state never overwrites the nested controller.
@MainActor @Suite(.serialized) struct DrawerSidebarLookTests {
    @Observable final class Seen {
        @ObservationIgnored var scheme: ColorScheme?
        @ObservationIgnored var typeSize: DynamicTypeSize?
        @ObservationIgnored var baseTypeSize: DynamicTypeSize?
        @ObservationIgnored var readingSize: DynamicTypeSize?
        @ObservationIgnored var localeID: String?
        @ObservationIgnored var layoutDirection: LayoutDirection?
        @ObservationIgnored var legibility: LegibilityWeight?
        @ObservationIgnored var isEnabled: Bool?
        @ObservationIgnored var tabIsActive: Bool?
        @ObservationIgnored var scenePhase: ScenePhase?
        @ObservationIgnored var frontTasks = 0
        @ObservationIgnored var railEdge: HorizontalEdge?
        @ObservationIgnored var splitSideBars: Bool?
        @ObservationIgnored var splitDetail: SplitDetail?
        @ObservationIgnored var shellIdentity: ObjectIdentifier?
        @ObservationIgnored var nonAllowlistedProbe: String?
        @ObservationIgnored var sidebarKeySeen: Int?
        @ObservationIgnored var bodyEvaluations = 0
        /// What the page's environment says (stale on purpose: not the window's look).
        var pageScheme: ColorScheme = .dark
        var dynamicTypeSize: DynamicTypeSize = .large
        var shellBaseTypeSize: DynamicTypeSize = .large
        var readingTypeSize: DynamicTypeSize? = .xLarge
        var locale = Locale(identifier: "en_US")
        var direction: LayoutDirection = .leftToRight
        var legibilityWeight: LegibilityWeight? = nil
        var enabled = true
        var active = true
        var phase = ScenePhase.active
        var edge: HorizontalEdge? = nil
        var sideBars = false
        var detail: SplitDetail? = nil
        var hostLeak = "outer-private-host-state"
        var unrelatedPageCounter = 0
        var sidebarKey = 1
    }

    struct Probe: View {
        let seen: Seen
        var keyTag: Int = 0
        @Environment(\.colorScheme) private var scheme
        @Environment(\.dynamicTypeSize) private var typeSize
        @Environment(\.shellBaseTypeSize) private var baseTypeSize
        @Environment(\.readingTypeSize) private var readingSize
        @Environment(\.locale) private var locale
        @Environment(\.layoutDirection) private var layoutDirection
        @Environment(\.legibilityWeight) private var legibility
        @Environment(\.isEnabled) private var isEnabled
        @Environment(\.tabIsActive) private var tabIsActive
        @Environment(\.scenePhase) private var scenePhase
        @Environment(\.shellRailEdge) private var railEdge
        @Environment(\.splitSideBars) private var splitSideBars
        @Environment(\.splitDetail) private var splitDetail
        @Environment(\.shell) private var shell
        @Environment(\.nonAllowlistedHostProbe) private var nonAllowlistedProbe

        var body: some View {
            let _ = {
                seen.bodyEvaluations += 1
                seen.scheme = scheme
                seen.typeSize = typeSize
                seen.baseTypeSize = baseTypeSize
                seen.readingSize = readingSize
                seen.localeID = locale.identifier
                seen.layoutDirection = layoutDirection
                seen.legibility = legibility
                seen.isEnabled = isEnabled
                seen.tabIsActive = tabIsActive
                seen.scenePhase = scenePhase
                seen.railEdge = railEdge
                seen.splitSideBars = splitSideBars
                seen.splitDetail = splitDetail
                seen.shellIdentity = shell.map(ObjectIdentifier.init)
                seen.nonAllowlistedProbe = nonAllowlistedProbe
                seen.sidebarKeySeen = keyTag
            }()
            Color.clear.tabActiveTask { seen.frontTasks += 1 }
        }
    }

    struct Screen: View {
        let seen: Seen
        let drawer: AssistantDrawer
        var shell: ShellState? = nil
        var body: some View {
            let _ = seen.unrelatedPageCounter
            AssistantDrawerLayout(
                drawer: drawer,
                enabled: true,
                sidebarKey: AnyHashable(seen.sidebarKey),
                sidebar: { Probe(seen: seen, keyTag: seen.sidebarKey) },
                page: Color.clear
            )
            .environment(\.colorScheme, seen.pageScheme)
            .environment(\.dynamicTypeSize, seen.dynamicTypeSize)
            .environment(\.shellBaseTypeSize, seen.shellBaseTypeSize)
            .environment(\.readingTypeSize, seen.readingTypeSize)
            .environment(\.locale, seen.locale)
            .environment(\.layoutDirection, seen.direction)
            .environment(\.legibilityWeight, seen.legibilityWeight)
            .disabled(!seen.enabled)
            .environment(\.tabIsActive, seen.active)
            .environment(\.scenePhase, seen.phase)
            .environment(\.shellRailEdge, seen.edge)
            .environment(\.splitSideBars, seen.sideBars)
            .environment(\.splitDetail, seen.detail)
            .environment(\.shell, shell)
            .environment(\.nonAllowlistedHostProbe, seen.hostLeak)
        }
    }

    private func settle() async {
        for _ in 0..<10 {
            try? await Task.sleep(for: .milliseconds(30))
        }
    }

    @Test func phoneDrawerFooterStaysOutOfRegularColumns() {
        #expect(AssistantSidebarPart.whole.usesDrawerFooter(onPhone: true, hasDrawer: true))
        #expect(AssistantSidebarPart.footer.usesDrawerFooter(onPhone: true, hasDrawer: true))
        #expect(!AssistantSidebarPart.whole.usesDrawerFooter(onPhone: false, hasDrawer: true))
        #expect(!AssistantSidebarPart.footer.usesDrawerFooter(onPhone: true, hasDrawer: false))
        #expect(!AssistantSidebarPart.header.usesDrawerFooter(onPhone: true, hasDrawer: true))
    }

    @Test func closingTheDrawerClearsBothSearchPresentations() {
        let ui = AssistantSidebarUI()
        ui.query = "Sample chat"
        ui.searchOpen = true
        ui.resetSearch()
        #expect(ui.query.isEmpty)
        #expect(!ui.searchOpen)
    }

    @Test func theSidebarFollowsItsWindowNotACopiedLook() async throws {
        let scene = try #require(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first)
        let window = UIWindow(windowScene: scene)
        defer { window.isHidden = true }
        window.frame = CGRect(x: 0, y: 0, width: 390, height: 844)
        window.overrideUserInterfaceStyle = .light
        let seen = Seen()
        let drawer = AssistantDrawer()
        drawer.progress = 1 // out: shown
        window.rootViewController = UIHostingController(rootView: Screen(seen: seen, drawer: drawer))
        window.isHidden = false
        window.layoutIfNeeded()
        await settle()
        #expect(seen.scheme == .light, "a light window, the page's environment still dark: the sidebar drew \(String(describing: seen.scheme))")

        // The window changes look (the system's, or Settings › Appearance › Light & Dark): the sidebar follows without any page update.
        window.overrideUserInterfaceStyle = .dark
        window.layoutIfNeeded()
        await settle()
        #expect(seen.scheme == .dark, "the window went dark: the sidebar drew \(String(describing: seen.scheme))")

        // An update from the page in the other look (an app-switcher snapshot's) does not take the sidebar with it.
        seen.pageScheme = .light
        window.layoutIfNeeded()
        await settle()
        #expect(seen.scheme == .dark, "the page updated in the other look: the sidebar drew \(String(describing: seen.scheme))")
    }

    @Test func sidebarEnvironmentModifierCopiesOnlyAllowlistedKeys() async throws {
        let scene = try #require(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first)
        let window = UIWindow(windowScene: scene)
        defer {
            window.isHidden = true
            window.rootViewController = nil
        }
        window.frame = CGRect(x: 0, y: 0, width: 390, height: 844)

        let shell = ShellState()
        var sourceEnv = EnvironmentValues()
        sourceEnv.dynamicTypeSize = .xxLarge
        sourceEnv.shellBaseTypeSize = .xLarge
        sourceEnv.readingTypeSize = .accessibility1
        sourceEnv.locale = Locale(identifier: "fr_FR")
        sourceEnv.layoutDirection = .rightToLeft
        sourceEnv.legibilityWeight = .bold
        sourceEnv.tabIsActive = false
        sourceEnv.scenePhase = .inactive
        sourceEnv.shellRailEdge = .trailing
        sourceEnv.splitSideBars = true
        sourceEnv.splitDetail = SplitDetail(isFirstPage: true, listHidden: true, drawer: true)
        sourceEnv.shell = shell
        sourceEnv.nonAllowlistedHostProbe = "outer-private-host-state"

        let seen = Seen()
        let root = Probe(seen: seen, keyTag: 7)
            .modifier(SidebarEnvironment(env: sourceEnv, model: AppModel(), colorScheme: .dark))
        window.rootViewController = UIHostingController(rootView: root)
        window.isHidden = false
        window.layoutIfNeeded()
        await settle()

        #expect(seen.scheme == .dark)
        #expect(seen.typeSize == .xxLarge)
        #expect(seen.baseTypeSize == .xLarge)
        #expect(seen.readingSize == .accessibility1)
        #expect(seen.localeID == "fr_FR")
        #expect(seen.layoutDirection == .rightToLeft)
        #expect(seen.legibility == .bold)
        #expect(seen.tabIsActive == false)
        #expect(seen.scenePhase == .inactive)
        #expect(seen.railEdge == .trailing)
        #expect(seen.splitSideBars == true)
        #expect(seen.splitDetail == SplitDetail(isFirstPage: true, listHidden: true, drawer: true))
        #expect(seen.shellIdentity == ObjectIdentifier(shell))
        #expect(seen.nonAllowlistedProbe == NonAllowlistedHostProbeKey.defaultValue,
                "SidebarEnvironment must forward only allowlisted keys and never overwrite with .environment(\\.self, ...)")
    }

    @Test func allowlistedEnvironmentForwardsWithoutWholeHostOverwriteAndGatesUnrelatedUpdates() async throws {
        let scene = try #require(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first)
        let window = UIWindow(windowScene: scene)
        defer {
            window.isHidden = true
            window.rootViewController = nil
        }
        window.frame = CGRect(x: 0, y: 0, width: 390, height: 844)
        window.overrideUserInterfaceStyle = .light

        let shell = ShellState()
        let seen = Seen()
        let drawer = AssistantDrawer()
        drawer.progress = 1
        window.rootViewController = UIHostingController(rootView: Screen(seen: seen, drawer: drawer, shell: shell))
        window.isHidden = false
        window.layoutIfNeeded()
        await settle()

        // Allowlisted keys forward into the nested hosting controller.
        #expect(seen.scheme == .light)
        #expect(seen.typeSize == .large)
        #expect(seen.baseTypeSize == .large)
        #expect(seen.readingSize == .xLarge)
        #expect(seen.localeID == "en_US")
        #expect(seen.layoutDirection == .leftToRight)
        #expect(seen.isEnabled == true)
        #expect(seen.tabIsActive == true)
        #expect(seen.scenePhase == .active)
        #expect(seen.frontTasks == 1, "work for the page in front runs in the drawer, as the quotas at its foot need")
        #expect(seen.railEdge == nil)
        #expect(seen.splitSideBars == false)
        #expect(seen.shellIdentity == ObjectIdentifier(shell))

        // Unrelated page state, stale page color scheme, and non-allowlisted outer environment mutations must neither
        // rewrite `host.rootView` nor leak through SwiftUI's parent trait updates into the nested sidebar.
        let evalsBeforeNoise = seen.bodyEvaluations
        seen.unrelatedPageCounter += 1
        seen.hostLeak = "mutated-outer-host-state"
        seen.pageScheme = .light
        window.layoutIfNeeded()
        await settle()
        #expect(seen.bodyEvaluations == evalsBeforeNoise,
                "unrelated outer page updates and non-allowlisted env changes must not re-render nested sidebar")
        #expect(seen.nonAllowlistedProbe != "mutated-outer-host-state",
                "non-allowlisted outer env mutation must not push into DrawerSidebarHost")

        // Mutating allowlisted environment values (Dynamic Type, Locale, RTL, custom keys) refreshes the sidebar.
        seen.dynamicTypeSize = .xxLarge
        seen.shellBaseTypeSize = .xxLarge
        seen.readingTypeSize = .accessibility2
        seen.locale = Locale(identifier: "fr_FR")
        seen.direction = .rightToLeft
        seen.legibilityWeight = .bold
        seen.enabled = false
        seen.active = false
        seen.phase = .inactive
        seen.edge = .trailing
        seen.sideBars = true
        seen.detail = SplitDetail(isFirstPage: true, listHidden: true, drawer: true)
        window.layoutIfNeeded()
        await settle()

        #expect(seen.bodyEvaluations > evalsBeforeNoise)
        #expect(seen.typeSize == .xxLarge)
        #expect(seen.baseTypeSize == .xxLarge)
        #expect(seen.readingSize == .accessibility2)
        #expect(seen.localeID == "fr_FR")
        #expect(seen.layoutDirection == .rightToLeft)
        #expect(seen.legibility == .bold)
        #expect(seen.isEnabled == false)
        #expect(seen.tabIsActive == false)
        #expect(seen.scenePhase == .inactive)
        #expect(seen.railEdge == .trailing)
        #expect(seen.splitSideBars == true)
        #expect(seen.splitDetail == SplitDetail(isFirstPage: true, listHidden: true, drawer: true))
    }

    @Test func closingAnimationDefersSidebarRootRefreshUntilSettleCompletes() async throws {
        let scene = try #require(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first)
        let window = UIWindow(windowScene: scene)
        defer {
            window.isHidden = true
            window.rootViewController = nil
        }
        window.frame = CGRect(x: 0, y: 0, width: 390, height: 844)
        window.overrideUserInterfaceStyle = .light

        let seen = Seen()
        let drawer = AssistantDrawer()
        drawer.progress = 1
        window.rootViewController = UIHostingController(rootView: Screen(seen: seen, drawer: drawer))
        window.isHidden = false
        window.layoutIfNeeded()
        await settle()
        #expect(seen.sidebarKeySeen == 1)

        drawer.close()
        #expect(drawer.isClosing)
        let evalsAtCloseStart = seen.bodyEvaluations

        // Changing sidebarKey mid-close must not synchronously rewrite `host.rootView`.
        seen.sidebarKey = 2
        window.layoutIfNeeded()
        #expect(seen.bodyEvaluations == evalsAtCloseStart,
                "host.rootView must not be synchronously rewritten during close animation")

        // Once the settle completes, the deferred update flushes cleanly.
        for _ in 0..<40 where drawer.isSettling || seen.sidebarKeySeen != 2 {
            try? await Task.sleep(for: .milliseconds(30))
        }
        #expect(!drawer.isSettling)
        #expect(seen.sidebarKeySeen == 2)
    }
}
