import SwiftUI
import PersonaWire

// Drawing the code page's blocks (ExtensionCodePage.swift): one lazy stack, each block a row; the tabs over the page,
// a single file's lines, the phone's directory pages.

/// The blocks in a lazy stack (or a plain one for the few rows over a split). A tree's tap and a diff's controls go
/// to the page's model with the values the protocol names (docs/extensions/extensions.md「UI version 4: code hosting」).
struct CodeBlockStack: View {
    @Environment(\.extensionDisplayedRevision) private var displayed
    var blocks: [CodePageBlock]
    @Bindable var model: ExtensionViewModel
    var state: CodePageState
    var look: CodeDiffLook
    @Binding var link: LinkTarget?
    var scrolls = true
    /// Drilling in (the phone): a directory opens a page of its own, a file the main sections.
    var drills = false
    /// The phone's way to the main sections (the diffs, a file), a row at the top.
    var openMain: (() -> Void)? = nil
    var mainTitle = ""
    /// The diffs' look (unified / side by side) on a wide display.
    var lookPicker: Binding<String>? = nil
    @Environment(AppModel.self) private var app

    var body: some View {
        content
            .environment(\.extensionV14Runtime, model.v14Runtime)
            .environment(\.extensionVisibilityModel, model.view?.model?.additionalProperties ?? [:])
            .accessibleConfirmationDialog(pendingConfirm?.0.action.confirm ?? "", isPresented: confirming, titleVisibility: .visible, hasCancel: true) {
                if let (b, go) = pendingConfirm {
                    Button(role: b.tone == "danger" ? .destructive : nil) { go() } label: { Text(b.title).lineLimit(1) }
                        .accessibilityIdentifier("plugin-ui-confirm")
                }
                Button(String(localized: "Cancel"), role: .cancel) {}
            }
    }

    @ViewBuilder private var content: some View {
        if scrolls {
            ScrollViewReader { proxy in
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: Theme.Space.flush) { rows }
                        .padding(.vertical, Theme.Space.s)
                }
                .scrollDismissesKeyboard(.interactively)
                .onChange(of: state.scrollTo) { _, path in
                    guard let path, openMain == nil else { return }
                    withAnimation(Theme.Motion.layout) { proxy.scrollTo(Self.diffAnchor(path), anchor: .top) }
                    state.scrollTo = nil
                }
                .onChange(of: state.jump) { _, id in
                    guard let id else { return }
                    state.jump = nil
                    // After the diff it is in has unfolded and been laid out.
                    Task { @MainActor in
                        await Task.yield()
                        withAnimation(Theme.Motion.layout) { proxy.scrollTo(Self.threadAnchor(id), anchor: .center) }
                    }
                }
            }
        } else {
            VStack(alignment: .leading, spacing: Theme.Space.flush) { rows }
        }
    }

    static func diffAnchor(_ path: String) -> String { "diff-anchor:" + path }
    static func threadAnchor(_ id: String) -> String { "thread-anchor:" + id }

    @ViewBuilder private var rows: some View {
        if let lookPicker {
            Picker(String(localized: "Diff View"), selection: lookPicker) {
                ForEach(CodeDiffLook.allCases) { Text($0.title).tag($0.rawValue) }
            }
            .pickerStyle(.segmented)
            .fixedSize()
            .padding(.horizontal, Theme.Space.page)
            .padding(.bottom, Theme.Space.s)
            .accessibilityIdentifier("code-diff-look")
        }
        ForEach(blocks) { b in
            block(b)
            // Lines that came for a component (a native stream page's), drawn under it; a diff with `context` shows its
            // own in its gaps.
            if case .gap(let id) = b, id.hasPrefix("gap:"), let lines = model.fileLines[String(id.dropFirst(4))],
               diffs[lines.path]?.context == nil {
                CodeFileBlock(code: .init(key: "context:" + id, path: lines.path,
                                         text: lines.lines.joined(separator: "\n"), startLine: lines.start),
                              model: model, link: $link, fills: false)
                    .padding(.horizontal, Theme.Space.page).padding(.vertical, Theme.Space.s)
                    .accessibilityIdentifier("extension-file-context")
            }
            if case .gap(let id) = b, id == CodePageBlocks.openMainSlot, let openMain {
                Button(action: openMain) {
                    HStack(spacing: Theme.Space.s) {
                        ThemedIcon(Theme.Icon.code).foregroundStyle(Theme.accent)
                        Text(mainTitle).font(Theme.Font.body).foregroundStyle(Color.primary).lineLimit(1)
                        Spacer(minLength: 0)
                        ThemedIcon(Theme.Icon.disclosure).font(Theme.Font.caption).foregroundStyle(.tertiary)
                    }
                    .padding(.horizontal, Theme.Space.m)
                    .scaledFrame(minHeight: Theme.Size.box50)
                    .contentShape(.rect)
                }
                .buttonStyle(.plain)
                .card(padding: 0)
                .padding(.horizontal, Theme.Space.page)
                .accessibilityIdentifier("code-open-main")
            }
        }
    }

    @ViewBuilder private func block(_ b: CodePageBlock) -> some View {
        if b.isDiffBlock {
            CodeDiffBlockRouter(block: b, model: model, state: state, link: $link,
                                setViewed: setViewed, run: run)
        } else {
            CodePageBlockRouter(block: b, model: model, state: state, link: $link,
                                drills: drills, openMain: openMain,
                                send: send, run: run, composerRun: composerRun)
        }
    }

    /// The page's diffs by path, for the tree's viewed marks and inline context gaps.
    static func diffs(in model: ExtensionViewModel) -> [String: ExtensionDiffComponent] {
        var out: [String: ExtensionDiffComponent] = [:]
        for case .diff(let d) in (model.view?.sections ?? []).flatMap(\.items) where out[d.path] == nil { out[d.path] = d }
        return out
    }

    private var diffs: [String: ExtensionDiffComponent] { Self.diffs(in: model) }

    /// Marked viewed or not at once (and folded when checked); sent with the extension's `mark_viewed` when it has
    /// one, put back when that fails.
    private func setViewed(_ d: ExtensionDiffComponent, key: String, _ v: Bool) {
        let mark = withAnimation(Theme.Motion.state) { state.setViewed(d, key: key, v) }
        guard let action = d.markViewed, !action.id.isEmpty else { return }
        Task {
            let o = await model.quiet(action, with: ["path": d.path, "viewed": v ? "true" : "false"])
            guard o.error != nil else { return }
            withAnimation(Theme.Motion.state) { state.viewedFailed(d.path, attempt: mark.attempt, before: mark.before) }
            ExtensionOutcome.show(o, app: app, link: $link)
        }
    }

    typealias ComposerButton = (title: String, tone: String?, id: String, run: () -> Void)

    // MARK: Actions

    /// Sends what was written; an empty box sends nothing. What was written goes once it went through.
    private func send(_ a: ExtensionAction, id: String, _ values: [String: String], done: (() -> Void)? = nil) {
        guard !(values["body"] ?? "").trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return }
        let execute = model.prepared(a, with: values, displayed: displayed)
        Task {
            let o = await execute()
            if o.error == nil && !o.cancelled {
                state.drafts[id] = nil
                done?()
            }
            ExtensionOutcome.show(o, app: app, link: $link)
        }
    }

    private func composerRun(_ b: ExtensionComposerButton, name: String) {
        let saved = [name: model.values[name] ?? ""]
        let go = { run(b.action, saved) }
        if b.action.confirm?.isEmpty == false, !model.managesConfirmation { pendingConfirm = (b, go) } else { go() }
    }

    @State private var pendingConfirm: (ExtensionComposerButton, () -> Void)?

    /// Asks first for a composer's button that says so.
    private var confirming: Binding<Bool> {
        Binding(get: { pendingConfirm != nil }, set: { if !$0 { pendingConfirm = nil } })
    }

    private func run(_ a: ExtensionAction, _ values: [String: String] = [:]) {
        let execute = model.prepared(a, with: values, displayed: displayed)
        Task { ExtensionOutcome.show(await execute(), app: app, link: $link) }
    }
}

/// Non-view classifiers keep each SwiftUI router to a two-way branch so large `CodePageBlock` associated values are
/// never multiplied across a wide `_ConditionalContent` tree in Debug builds (docs/lessons/ios.md).
private extension CodePageBlock {
    var isDiffBlock: Bool {
        switch self {
        case .diffHeader, .hunk, .diffNote, .diffLoad, .diffMore, .diffFolded,
             .diffLine, .diffPair, .reviewTools, .gapBar:
            true
        default:
            false
        }
    }

    var isDiffChrome: Bool {
        switch self {
        case .diffHeader, .hunk, .diffNote, .diffLoad, .diffMore, .diffFolded: true
        default: false
        }
    }

    var isDiffHeaderOrNote: Bool {
        switch self {
        case .diffHeader, .hunk, .diffNote: true
        default: false
        }
    }

    var isDiffLineOrPair: Bool {
        switch self {
        case .diffLine, .diffPair: true
        default: false
        }
    }

    var isStructureBlock: Bool {
        switch self {
        case .fold, .legacy, .header, .breadcrumb, .treeRow, .treeEmpty, .code: true
        default: false
        }
    }

    var isSectionBlock: Bool {
        switch self {
        case .fold, .legacy, .header, .breadcrumb: true
        default: false
        }
    }

    var isInlineDiscussion: Bool {
        switch self {
        case .inlineThread, .inlineComposer: true
        default: false
        }
    }
}

private struct CodeDiffBlockRouter: View {
    var block: CodePageBlock
    @Bindable var model: ExtensionViewModel
    var state: CodePageState
    @Binding var link: LinkTarget?
    var setViewed: (ExtensionDiffComponent, String, Bool) -> Void
    var run: (ExtensionAction, [String: String]) -> Void

    var body: some View {
        if block.isDiffChrome {
            CodeDiffChromeRouter(block: block, model: model, state: state, setViewed: setViewed, run: run)
        } else {
            CodeDiffBodyRouter(block: block, model: model, state: state, link: $link)
        }
    }
}

private struct CodePageBlockRouter: View {
    var block: CodePageBlock
    @Bindable var model: ExtensionViewModel
    var state: CodePageState
    @Binding var link: LinkTarget?
    var drills: Bool
    var openMain: (() -> Void)?
    var send: (ExtensionAction, String, [String: String], (() -> Void)?) -> Void
    var run: (ExtensionAction, [String: String]) -> Void
    var composerRun: (ExtensionComposerButton, String) -> Void

    var body: some View {
        if block.isStructureBlock {
            CodeStructureBlockRouter(block: block, model: model, state: state, link: $link,
                                     drills: drills, openMain: openMain, run: run)
        } else {
            CodeDiscussionBlockRouter(block: block, model: model, state: state, link: $link,
                                      send: send, run: run, composerRun: composerRun)
        }
    }
}

private struct CodeStructureBlockRouter: View {
    var block: CodePageBlock
    @Bindable var model: ExtensionViewModel
    var state: CodePageState
    @Binding var link: LinkTarget?
    var drills: Bool
    var openMain: (() -> Void)?
    var run: (ExtensionAction, [String: String]) -> Void

    var body: some View {
        if block.isSectionBlock {
            CodeSectionBlockView(block: block, model: model, link: $link, run: run)
        } else {
            CodeTreeAndFileBlockView(block: block, model: model, state: state, link: $link,
                                     drills: drills, openMain: openMain, run: run)
        }
    }
}

/// Section, header and breadcrumb blocks of `CodeBlockStack`.
private struct CodeSectionBlockView: View {
    var block: CodePageBlock
    @Bindable var model: ExtensionViewModel
    @Binding var link: LinkTarget?
    var run: (ExtensionAction, [String: String]) -> Void

    var body: some View {
        switch block {
        case .fold(_, let section, let index):
            ExtensionSectionHead(section: section, title: section.title, index: index, folds: model.sectionFolds,
                                 place: .stack, model: model, link: $link)
                .padding(.horizontal, Theme.Space.page)
        case .legacy(_, let section, let index, let positions):
            CodeLegacySectionBlock(section: section, index: index, positions: positions, model: model, link: $link)
        case .header(_, let h):
            CodeHeaderView(header: h, model: model).padding(.horizontal, Theme.Space.page).padding(.vertical, Theme.Space.s)
        case .breadcrumb(_, let c):
            CodeBreadcrumbView(crumbs: c.crumbs) { a in run(a, [:]) }
                .padding(.horizontal, Theme.Space.page).padding(.vertical, Theme.Space.xs)
        default:
            EmptyView()
        }
    }
}

private struct CodeLegacySectionBlock: View {
    var section: ExtensionSection
    var index: Int
    var positions: [Int]
    @Bindable var model: ExtensionViewModel
    @Binding var link: LinkTarget?

    var body: some View {
        VStack(alignment: .leading, spacing: Theme.Space.s) {
            if let title = section.title, !title.isEmpty {
                Text(title).font(Theme.Font.sectionHeader).foregroundStyle(.secondary).lineLimit(1)
                    .padding(.horizontal, Theme.Space.xs)
            }
            ExtensionSectionItems(section: section, index: index, positions: positions, model: model, link: $link)
                .environment(\.extensionCardInset, CardStyle.padding)
                .card()
            if let footer = section.footer, !footer.isEmpty {
                Text(footer).font(Theme.Font.label).foregroundStyle(.secondary).padding(.horizontal, Theme.Space.xs)
            }
        }
        .padding(.horizontal, Theme.Space.page)
        .padding(.vertical, Theme.Space.s)
    }
}

/// Tree rows and inline code file blocks of `CodeBlockStack`.
private struct CodeTreeAndFileBlockView: View {
    var block: CodePageBlock
    @Bindable var model: ExtensionViewModel
    var state: CodePageState
    @Binding var link: LinkTarget?
    var drills: Bool
    var openMain: (() -> Void)?
    var run: (ExtensionAction, [String: String]) -> Void

    var body: some View {
        switch block {
        case .treeRow(_, let tree, let row, let t):
            treeRow(tree: tree, row: row, t: t)
        case .treeEmpty:
            Text(String(localized: "No files")).font(Theme.Font.secondary).foregroundStyle(.secondary).padding(Theme.Space.page)
        case .code(_, let c):
            CodeFileBlock(code: c, model: model, link: $link, fills: false)
                .padding(.horizontal, Theme.Space.page).padding(.vertical, Theme.Space.s)
        default:
            EmptyView()
        }
    }

    @ViewBuilder private func treeRow(tree: String, row: CodeTree.Row, t: ExtensionFileTreeComponent) -> some View {
        let n = row.node
        if drills && n.isDir {
            CodeTreeRowView(row: row, selected: false, drills: true) {
                withAnimation(Theme.Motion.layout) { state.enter(n.path, tree: tree) }
                if n.unloaded, let e = t.expand { run(e, ["path": n.path]) }
            }
            .padding(.horizontal, Theme.Space.s)
        } else {
            CodeTreeRowView(row: row, selected: t.selected == n.path, drills: drills, viewed: !n.isDir && viewedFile(n.path, entry: n.entry)) {
                tapTree(tree: tree, node: n, t: t)
            }
                .padding(.horizontal, Theme.Space.s)
        }
    }

    private func tapTree(tree: String, node n: CodeTreeNode, t: ExtensionFileTreeComponent) {
        if n.isDir {
            withAnimation(Theme.Motion.state) { state.toggle(dir: n.path, tree: tree) }
            if n.unloaded, let e = t.expand { run(e, ["path": n.path]) }
            return
        }
        state.drilledFile = true
        if let a = t.action {
            run(a, ["path": n.path])
            if drills { openMain?() }
        } else {
            // No action: the page shows the file's diff (scrolled to it; the phone opens the diffs first).
            state.scrollTo = n.path
            if drills { openMain?() }
        }
    }

    /// A file in the tree marked viewed: its diff's mark when the page has its diff, else the tree's.
    private func viewedFile(_ path: String, entry: CodeTreeEntry?) -> Bool {
        if let d = CodeBlockStack.diffs(in: model)[path] { return state.isViewed(d) }
        return entry?.viewed == true
    }
}

/// Diff header, hunk, note and load/fold chrome blocks of `CodeBlockStack`.
private struct CodeDiffChromeRouter: View {
    var block: CodePageBlock
    @Bindable var model: ExtensionViewModel
    var state: CodePageState
    var setViewed: (ExtensionDiffComponent, String, Bool) -> Void
    var run: (ExtensionAction, [String: String]) -> Void

    var body: some View {
        if block.isDiffHeaderOrNote {
            CodeDiffHeaderAndNoteBlockView(block: block, state: state, setViewed: setViewed, run: run)
        } else {
            CodeDiffActionBlockView(block: block, model: model, state: state, run: run)
        }
    }
}

/// Compact value-only payload extracted outside `@ViewBuilder` so `ExtensionDiffComponent` is never copied per field
/// inside a SwiftUI `body` in Debug builds.
private struct CodeDiffHeaderProps {
    var path: String
    var oldPath: String?
    var status: String?
    var additions: Int?
    var deletions: Int?
    var folded: Bool
    var similarity: Int?
    var generated: Bool
    var viewed: Bool?
    var setViewed: (Bool) -> Void
    var toggle: () -> Void
}

private struct CodeHunkProps {
    var path: String
    var hasContext: Bool
    var expand: ExtensionAction?
    var hunk: Int
    var header: String
}

private enum CodeDiffHeaderOrNotePayload {
    case header(CodeDiffHeaderProps)
    case hunk(CodeHunkProps)
    case note(String)
    case none
}

private struct CodeDiffHeaderAndNoteBlockView: View {
    var block: CodePageBlock
    var state: CodePageState
    var setViewed: (ExtensionDiffComponent, String, Bool) -> Void
    var run: (ExtensionAction, [String: String]) -> Void

    private func payload() -> CodeDiffHeaderOrNotePayload {
        switch block {
        case .diffHeader(_, let key, let d, let folded):
            let props = CodeDiffHeaderProps(
                path: d.path,
                oldPath: d.oldPath,
                status: d.status,
                additions: d.additions,
                deletions: d.deletions,
                folded: folded,
                similarity: d.status == "renamed" ? d.similarity : nil,
                generated: CodeReview.isGenerated(d.path, said: d.generated),
                viewed: state.isViewed(d),
                setViewed: { setViewed(d, key, $0) },
                toggle: { withAnimation(Theme.Motion.state) { state.toggle(diff: key, initially: state.initiallyFolded(d)) } }
            )
            return .header(props)
        case .hunk(_, let d, let i, let header):
            return .hunk(CodeHunkProps(path: d.path, hasContext: d.context != nil, expand: d.expand, hunk: i, header: header))
        case .diffNote(_, let text):
            return .note(text)
        default:
            return .none
        }
    }

    var body: some View {
        switch payload() {
        case .header(let props):
            CodeDiffHeaderBlock(props: props)
        case .hunk(let props):
            CodeHunkBlock(props: props, run: run)
        case .note(let text):
            Text(text).font(Theme.Font.secondary).foregroundStyle(.secondary)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(Theme.Space.m)
                .background(Theme.Fill.chip.opacity(0.5))
                .padding(.horizontal, Theme.Space.page)
        case .none:
            EmptyView()
        }
    }
}

private struct CodeDiffHeaderBlock: View {
    var props: CodeDiffHeaderProps

    var body: some View {
        CodeDiffFileHeader(path: props.path, oldPath: props.oldPath, status: props.status, additions: props.additions,
                           deletions: props.deletions, folded: props.folded,
                           similarity: props.similarity,
                           generated: props.generated,
                           viewed: props.viewed, setViewed: props.setViewed, toggle: props.toggle)
            .clipShape(UnevenRoundedRectangle(topLeadingRadius: Theme.Radius.control, topTrailingRadius: Theme.Radius.control))
            .padding(.horizontal, Theme.Space.page)
            .id(CodeBlockStack.diffAnchor(props.path))
    }
}

private struct CodeHunkBlock: View {
    var props: CodeHunkProps
    var run: (ExtensionAction, [String: String]) -> Void

    var body: some View {
        CodeHunkHeader(header: props.header, expand: props.hasContext ? nil : props.expand.map { a in { run(a, ["path": props.path, "hunk": String(props.hunk), "direction": "up"]) } })
            .padding(.horizontal, Theme.Space.page)
    }
}

private enum CodeDiffActionPayload {
    case load(path: String, action: ExtensionAction?)
    case more(path: String, action: ExtensionAction?, hunk: Int)
    case folded(key: String, note: String)
    case none
}

private struct CodeDiffActionBlockView: View {
    var block: CodePageBlock
    @Bindable var model: ExtensionViewModel
    var state: CodePageState
    var run: (ExtensionAction, [String: String]) -> Void

    private func payload() -> CodeDiffActionPayload {
        switch block {
        case .diffLoad(_, let d): .load(path: d.path, action: d.load)
        case .diffMore(_, let d, let i): .more(path: d.path, action: d.expand, hunk: i)
        case .diffFolded(_, let key, let note): .folded(key: key, note: note)
        default: .none
        }
    }

    var body: some View {
        switch payload() {
        case .load(let path, let load):
            CodeDiffLoadBlock(path: path, load: load, isRunning: model.running == load?.id, run: run)
        case .more(let path, let expand, let hunk):
            CodeDiffMoreBlock(path: path, expand: expand, hunk: hunk, run: run)
        case .folded(let key, let note):
            CodeDiffFoldedBlock(key: key, note: note) {
                withAnimation(Theme.Motion.state) { state.setFolded(key, false, initially: true) }
            }
        case .none:
            EmptyView()
        }
    }
}

private struct CodeDiffLoadBlock: View {
    var path: String
    var load: ExtensionAction?
    var isRunning: Bool
    var run: (ExtensionAction, [String: String]) -> Void

    var body: some View {
        Button { if let a = load { run(a, ["path": path]) } } label: {
            HStack(spacing: Theme.Space.s) {
                if isRunning { ProgressView().controlSize(.small) }
                Text(String(localized: "Load Diff")).lineLimit(1)
            }
            .frame(maxWidth: .infinity)
            .padding(Theme.Space.m)
        }
        .buttonStyle(.plain)
        .foregroundStyle(Theme.accent)
        .background(Theme.Fill.chip.opacity(0.5))
        .padding(.horizontal, Theme.Space.page)
        .accessibilityIdentifier("code-diff-load-\(path)")
    }
}

private struct CodeDiffMoreBlock: View {
    var path: String
    var expand: ExtensionAction?
    var hunk: Int
    var run: (ExtensionAction, [String: String]) -> Void

    var body: some View {
        Button { if let a = expand { run(a, ["path": path, "hunk": String(hunk), "direction": "down"]) } } label: {
            Label(String(localized: "Show Lines Below"), systemImage: Theme.Icon.expand).font(Theme.Font.caption).lineLimit(1)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, Theme.Space.s).padding(.vertical, Theme.Space.xs)
        }
        .buttonStyle(.plain)
        .foregroundStyle(Theme.accent)
        .background(Theme.Fill.chip)
        .padding(.horizontal, Theme.Space.page)
    }
}

private struct CodeDiffFoldedBlock: View {
    var key: String
    var note: String
    var show: () -> Void

    var body: some View {
        Button(action: show) {
            HStack(spacing: Theme.Space.s) {
                Text(note).foregroundStyle(.secondary)
                Text("Show").foregroundStyle(Theme.accent)
            }
            .font(Theme.Font.caption)
            .lineLimit(1)
            .frame(maxWidth: .infinity)
            .padding(Theme.Space.m)
            .contentShape(.rect)
        }
        .buttonStyle(.plain)
        .background(Theme.Fill.chip.opacity(0.5))
        .padding(.horizontal, Theme.Space.page)
        .accessibilityIdentifier("code-diff-folded-\(key)")
    }
}

/// Diff lines, review tools and context gap bars of `CodeBlockStack`.
private struct CodeDiffBodyRouter: View {
    var block: CodePageBlock
    @Bindable var model: ExtensionViewModel
    var state: CodePageState
    @Binding var link: LinkTarget?

    var body: some View {
        if block.isDiffLineOrPair {
            CodeDiffLinesBlockView(block: block, state: state)
        } else {
            CodeDiffReviewAndGapBlockView(block: block, model: model, state: state, link: $link)
        }
    }
}

private enum CodeDiffLinePayload {
    case single(key: String, hasComment: Bool, line: CodeDiffLine, language: SyntaxLanguage?, digits: Int)
    case pair(key: String, hasComment: Bool, left: CodeDiffLine?, right: CodeDiffLine?, language: SyntaxLanguage?, digits: Int)
    case none
}

private struct CodeDiffLinesBlockView: View {
    var block: CodePageBlock
    var state: CodePageState

    private func payload() -> CodeDiffLinePayload {
        switch block {
        case .diffLine(_, let key, let d, let line, let language, let digits):
            .single(key: key, hasComment: d.comment != nil, line: line, language: language, digits: digits)
        case .diffPair(_, let key, let d, let left, let right, let language, let digits):
            .pair(key: key, hasComment: d.comment != nil, left: left, right: right, language: language, digits: digits)
        default:
            .none
        }
    }

    var body: some View {
        switch payload() {
        case .single(let key, let hasComment, let line, let language, let digits):
            CodeDiffRow(line: line, language: language, digits: digits,
                        comment: hasComment ? { compose(key, line) } : nil)
                .overlay { if picked(key, line) { pickedFill } }
                .padding(.horizontal, Theme.Space.page)
        case .pair(let key, let hasComment, let left, let right, let language, let digits):
            CodeDiffPairRow(left: left, right: right, language: language, digits: digits,
                            comment: hasComment ? { compose(key, $0) } : nil)
                .overlay { if picked(key, left) || picked(key, right) { pickedFill } }
                .padding(.horizontal, Theme.Space.page)
        case .none:
            EmptyView()
        }
    }

    /// A line number tapped: the comment box on it, or (another line on the same side) on the lines between.
    private func compose(_ key: String, _ line: CodeDiffLine) {
        guard let a = line.anchor else { return }
        withAnimation(Theme.Motion.state) { state.pick(.init(diff: key, side: a.side, line: a.line)) }
    }

    /// A line the comment being written is on.
    private func picked(_ key: String, _ line: CodeDiffLine?) -> Bool {
        guard let c = state.composing, c.start != nil, let a = line?.anchor else { return false }
        return c.covers(key, a.side, a.line)
    }

    private var pickedFill: some View {
        Rectangle().fill(Theme.accent.opacity(Theme.Quote.fillOpacity)).allowsHitTesting(false)
    }
}

private struct CodeDiffReviewAndGapBlockView: View {
    var block: CodePageBlock
    @Bindable var model: ExtensionViewModel
    var state: CodePageState
    @Binding var link: LinkTarget?
    @Environment(AppModel.self) private var app

    var body: some View {
        switch block {
        case .reviewTools(_, let files, let viewed, let open):
            CodeReviewToolsBar(files: files, viewed: viewed, open: open, state: state, jump: jump)
        case .gapBar(_, let key, let d, let g, let hidden, let first, let last, let header):
            CodeGapBar(name: "code-gap-\(key)-\(g.at)", hidden: hidden, first: first, last: last, header: header,
                       busy: state.gapBusy.contains(CodePageState.gapKey(key, g.at))) { way in showGap(d, key: key, g, way) }
                .padding(.horizontal, Theme.Space.page)
        default:
            EmptyView()
        }
    }

    /// The next open thread: its diff unfolded, scrolled to.
    private func jump(_ open: [(block: String, diff: String, folded: Bool)]) {
        state.lastJump = (state.lastJump + 1) % open.count
        let t = open[state.lastJump]
        if state.isFolded(t.diff, initially: t.folded) {
            withAnimation(Theme.Motion.state) { state.setFolded(t.diff, false, initially: t.folded) }
        }
        state.jump = t.block
    }

    /// More of a gap's lines: those already here at once, the rest asked of the extension's `context` (the new side,
    /// `to` "end" when the file's length is not known yet); nothing more shows when none come.
    private func showGap(_ d: ExtensionDiffComponent, key: String, _ g: CodeReview.Gap, _ way: CodeReview.Reveal) {
        let r = CodeReview.reveal(g, shown: state.shown(key, g.at), way)
        let cache = state.lineCaches[d.path]
        guard let context = d.context, cache?.has(r.need.from, r.need.to) != true else {
            withAnimation(Theme.Motion.state) { state.setShown(key, g.at, r.shown) }
            return
        }
        state.setGapBusy(key, g.at, true)
        Task {
            let o = await model.quiet(context, with: ["path": d.path, "side": "new", "from": String(r.need.from),
                                                      "to": r.need.to.map(String.init) ?? "end"])
            state.setGapBusy(key, g.at, false)
            guard let lines = o.lines, lines.path == d.path else {
                if o.error != nil { ExtensionOutcome.show(o, app: app, link: $link) }
                return
            }
            state.put(lines)
            var shown = r.shown
            // All of a file whose length was not known: as far as it goes.
            if shown.top == Int.max {
                let last = state.lineCaches[d.path]?.total ?? (lines.start + lines.lines.count - 1)
                shown.top = max(0, last - g.from + 1)
            }
            withAnimation(Theme.Motion.state) { state.setShown(key, g.at, shown) }
        }
    }
}

/// Over a page of diffs: how many are viewed, the threads still open (a tap goes to the next one), and the
/// page's display options in a menu (docs/design/DESIGN_SYSTEM.md "List controls": display is never a chip).
private struct CodeReviewToolsBar: View {
    var files: Int
    var viewed: Int
    var open: [(block: String, diff: String, folded: Bool)]
    var state: CodePageState
    var jump: ([(block: String, diff: String, folded: Bool)]) -> Void

    var body: some View {
        HStack(spacing: Theme.Space.m) {
            if files > 1 {
                HStack(spacing: Theme.Space.s) {
                    ProgressView(value: Double(viewed), total: Double(files))
                        .tint(Theme.positive)
                        .scaledFrame(width: Theme.Size.box56)
                    Text("\(viewed) / \(files) viewed").monospacedDigit().foregroundStyle(.secondary).lineLimit(1)
                }
                .accessibilityElement(children: .ignore)
                .accessibilityLabel(String(localized: "\(viewed) / \(files) viewed"))
                .accessibilityIdentifier("code-review-viewed")
            }
            if !open.isEmpty {
                Button { jump(open) } label: {
                    Label { Text("\(open.count) unresolved") } icon: { ThemedIcon(Theme.Icon.message) }
                        .labelStyle(.titleAndIcon)
                        .lineLimit(1)
                        .scaledFrame(minHeight: Theme.Size.tapTarget)
                        .contentShape(.rect)
                }
                .buttonStyle(.plain)
                .foregroundStyle(Theme.cautionText)
                .accessibilityHint(String(localized: "Goes to the next one"))
                .accessibilityIdentifier("code-review-unresolved")
            }
            Spacer(minLength: 0)
            Menu {
                Toggle(String(localized: "Ignore Whitespace"), isOn: Binding(get: { state.whitespace }, set: { on in
                    withAnimation(Theme.Motion.state) { state.setWhitespace(on) }
                }))
            } label: {
                ThemedIcon(Theme.Icon.more)
                    .foregroundStyle(.secondary)
                    .scaledFrame(width: Theme.Size.tapTarget, height: Theme.Size.tapTarget)
                    .contentShape(.rect)
            }
            .accessibilityLabel(String(localized: "Display Options"))
            .accessibilityIdentifier("code-review-options")
        }
        .font(Theme.Font.caption)
        .padding(.leading, Theme.Space.page)
        .padding(.trailing, Theme.Space.s)
    }
}

/// Inline threads, comments, composers and vertical gaps of `CodeBlockStack`.
private struct CodeDiscussionBlockRouter: View {
    var block: CodePageBlock
    @Bindable var model: ExtensionViewModel
    var state: CodePageState
    @Binding var link: LinkTarget?
    var send: (ExtensionAction, String, [String: String], (() -> Void)?) -> Void
    var run: (ExtensionAction, [String: String]) -> Void
    var composerRun: (ExtensionComposerButton, String) -> Void

    var body: some View {
        if block.isInlineDiscussion {
            CodeInlineDiscussionView(block: block, model: model, state: state, link: $link, send: send, run: run)
        } else {
            CodeCommentAndComposerView(block: block, model: model, state: state, link: $link,
                                       send: send, composerRun: composerRun)
        }
    }
}

private struct CodeInlineDiscussionView: View {
    var block: CodePageBlock
    @Bindable var model: ExtensionViewModel
    var state: CodePageState
    @Binding var link: LinkTarget?
    var send: (ExtensionAction, String, [String: String], (() -> Void)?) -> Void
    var run: (ExtensionAction, [String: String]) -> Void

    var body: some View {
        switch block {
        case .inlineThread(let id, let d, let t):
            CodeInlineThreadBlock(id: id, diff: d, thread: t, model: model, state: state, link: $link,
                                  send: send, run: run)
                .id(CodeBlockStack.threadAnchor(id))
        case .inlineComposer(let id, let d, let anchor):
            CodeInlineComposerBlock(id: id, diff: d, anchor: anchor, model: model, state: state, send: send)
        default:
            EmptyView()
        }
    }
}

private struct CodeCommentAndComposerView: View {
    var block: CodePageBlock
    @Bindable var model: ExtensionViewModel
    var state: CodePageState
    @Binding var link: LinkTarget?
    var send: (ExtensionAction, String, [String: String], (() -> Void)?) -> Void
    var composerRun: (ExtensionComposerButton, String) -> Void

    var body: some View {
        switch block {
        case .threadTitle(_, let title, let resolved):
            HStack(spacing: Theme.Space.s) {
                Text(title).font(Theme.Font.sectionHeader).foregroundStyle(.secondary).lineLimit(1)
                if resolved { Chip(text: String(localized: "Resolved"), look: .tint(Theme.positive)).lineLimit(1) }
            }
            .padding(.horizontal, Theme.Space.page + Theme.Space.xs)
            .padding(.top, Theme.Space.m)
            .padding(.bottom, Theme.Space.xs)
        case .comment(_, let c):
            CodeCommentView(author: c.author, avatar: c.avatar?.url, at: c.at, markdown: c.body ?? "",
                            badge: c.badge.map { ($0.text, $0.tone) }, event: c.event == true, link: $link)
                .padding(.horizontal, Theme.Space.page + Theme.Space.xs)
                .padding(.vertical, Theme.Space.s)
        case .reply(let id, let action, let placeholder):
            CodeComposerView(placeholder: placeholder, text: draft(id),
                             buttons: [(String(localized: "Reply"), nil, action.id, { send(action, id, ["body": draftText(id)], nil) })],
                             running: model.running, identifier: "code-reply-\(id)")
                .padding(.horizontal, Theme.Space.page).padding(.vertical, Theme.Space.s)
        case .composer(_, let c):
            CodeComposerView(placeholder: c.placeholder ?? "", text: Binding(get: { model.values[c.name] ?? "" }, set: { model.values[c.name] = $0 }),
                             buttons: c.buttons.map { b in (b.title, b.tone, b.action.id, { composerRun(b, c.name) }) },
                             running: model.running, identifier: "code-composer-\(c.name)")
                .padding(.horizontal, Theme.Space.page).padding(.vertical, Theme.Space.s)
        case .gap:
            Color.clear.frame(height: Theme.Space.l)
        default:
            EmptyView()
        }
    }

    private func draft(_ id: String) -> Binding<String> {
        Binding(get: { state.drafts[id] ?? "" }, set: { state.drafts[id] = $0 })
    }

    private func draftText(_ id: String) -> String { state.drafts[id] ?? "" }
}

private struct CodeInlineThreadBlock: View {
    var id: String
    var diff: ExtensionDiffComponent
    var thread: ExtensionThread
    @Bindable var model: ExtensionViewModel
    var state: CodePageState
    @Binding var link: LinkTarget?
    var send: (ExtensionAction, String, [String: String], (() -> Void)?) -> Void
    var run: (ExtensionAction, [String: String]) -> Void

    var body: some View {
        // A resolved thread is folded to its first comment until opened.
        let folded = thread.resolved == true && thread.comments.count > 1 && !state.openThreads.contains(id)
        let comments = folded ? Array(thread.comments.prefix(1)) : thread.comments
        // What a suggestion in it changes: the lines it is on (new side).
        let original = thread.side == "new" && diff.suggestions == true
            ? Self.newLines(diff, thread.startLine ?? thread.line, thread.line, state: state)
            : nil
        VStack(alignment: .leading, spacing: Theme.Space.s) {
            if thread.pending == true || thread.outdated == true || thread.resolved == true || thread.resolve != nil {
                HStack(spacing: Theme.Space.s) {
                    if thread.pending == true { Chip(text: String(localized: "Draft"), look: .neutral).lineLimit(1) }
                    if thread.outdated == true { Chip(text: String(localized: "Outdated [Extension Code Stack 1148b6]"), look: .neutral).lineLimit(1) }
                    if thread.resolved == true { Chip(text: String(localized: "Resolved"), look: .tint(Theme.positive)).lineLimit(1) }
                    Spacer(minLength: 0)
                    // Resolve / reopen (UI version 5): {thread, resolved}.
                    if let r = thread.resolve, let threadID = thread.id {
                        Button { run(r, ["thread": threadID, "resolved": thread.resolved == true ? "false" : "true"]) } label: {
                            Text(thread.resolved == true ? String(localized: "Reopen") : String(localized: "Resolve")).lineLimit(1)
                        }
                        .font(Theme.Font.caption)
                        .buttonStyle(.borderless)
                        .disabled(model.running != nil)
                        .accessibilityIdentifier("code-thread-resolve-\(threadID)")
                    }
                }
            }
            ForEach(Array(comments.enumerated()), id: \.offset) { _, c in
                CodeCommentView(author: c.author, avatar: c.avatar?.url, at: c.at, markdown: c.body ?? "",
                                badge: c.badge.map { ($0.text, $0.tone) }, event: c.event == true, link: $link, original: original)
            }
            if folded {
                Button { withAnimation(Theme.Motion.state) { state.openThread(id) } } label: {
                    Text("\(thread.comments.count - 1) more comments").font(Theme.Font.caption).lineLimit(1)
                }
                .buttonStyle(.borderless)
                .accessibilityIdentifier("code-thread-more-\(thread.id ?? id)")
            }
            if let r = thread.reply, !folded {
                CodeComposerView(placeholder: String(localized: "Reply…"),
                                 text: Binding(get: { state.drafts[id] ?? "" }, set: { state.drafts[id] = $0 }),
                                 buttons: [(String(localized: "Reply"), nil, r.id, { send(r, id, ["body": state.drafts[id] ?? ""], nil) })],
                                 running: model.running, identifier: "code-thread-reply-\(thread.id ?? id)")
            }
        }
        .padding(Theme.Space.m)
        .background(Theme.pageBackground)
        .overlay(alignment: .leading) { Rectangle().fill(Theme.accent).frame(width: Theme.Size.line * 2) }
        .padding(.horizontal, Theme.Space.page)
        .accessibilityElement(children: .contain)
        .accessibilityLabel(String(localized: "Comments on line \(thread.line)"))
    }

    /// The text of a diff's lines on the new side, `from`…`to`: from its hunks, else from the lines that came for its
    /// gaps (UI version 5): what a suggestion starts from, and what one in a comment changes.
    static func newLines(_ d: ExtensionDiffComponent, _ from: Int, _ to: Int, state: CodePageState) -> [String] {
        guard from <= to else { return [] }
        var byNumber: [Int: String] = [:]
        for l in state.lines(of: d.hunks ?? []).joined() where l.kind != .del && l.kind != .note {
            if let n = l.new { byNumber[n] = l.text }
        }
        let cache = state.lineCaches[d.path]
        return (from...to).map { byNumber[$0] ?? cache?.line($0) ?? "" }
    }
}

/// The comment being written on a line or lines: sent alone (`comment`) or as a draft of the pending review
/// (`draft`, UI version 5; first once a review is under way), with a suggestion started from the lines when the
/// extension takes them (`suggestions`). Another line number on the same side picks the lines between.
private struct CodeInlineComposerBlock: View {
    var id: String
    var diff: ExtensionDiffComponent
    var anchor: CodePageState.Anchor
    @Bindable var model: ExtensionViewModel
    var state: CodePageState
    var send: (ExtensionAction, String, [String: String], (() -> Void)?) -> Void

    var body: some View {
        let values = { () -> [String: String] in
            var v = ["path": diff.path, "side": anchor.side, "line": String(anchor.line), "body": state.drafts[id] ?? ""]
            if let s = anchor.start { v["start_line"] = String(s) }
            return v
        }
        let close = { withAnimation(Theme.Motion.state) { state.compose(nil) } }
        let comment: CodeBlockStack.ComposerButton? = diff.comment.map { a in
            (title: String(localized: "Comment"), tone: nil, id: a.id, run: { send(a, id, values(), close) })
        }
        let toReview: CodeBlockStack.ComposerButton? = diff.draft.map { a in
            (title: String(localized: "Add to Review"), tone: nil, id: a.id, run: { send(a, id, values(), close) })
        }
        let reviewing = (model.view?.review?.count ?? 0) > 0
        let buttons: [CodeBlockStack.ComposerButton] = (reviewing ? [toReview, comment] : [comment, toReview]).compactMap { $0 }
        VStack(alignment: .leading, spacing: Theme.Space.s) {
            HStack(spacing: Theme.Space.s) {
                Text(caption(anchor)).font(Theme.Font.caption).foregroundStyle(.secondary).lineLimit(1)
                Spacer(minLength: 0)
                if diff.suggestions == true, anchor.side == "new" {
                    Button { suggest() } label: {
                        Label { Text("Suggest Change").lineLimit(1) } icon: { ThemedIcon(Theme.Icon.edit) }
                    }
                    .font(Theme.Font.caption)
                    .buttonStyle(.borderless)
                    .accessibilityIdentifier("code-inline-suggest")
                }
                Button(action: close) {
                    ThemedIcon(Theme.Icon.close)
                        .foregroundStyle(.secondary)
                        .scaledFrame(width: Theme.Size.wellS, height: Theme.Size.wellS)
                        .contentShape(.rect)
                }
                .buttonStyle(.plain)
                .accessibilityLabel(String(localized: "Cancel"))
                .accessibilityIdentifier("code-inline-cancel")
            }
            CodeComposerView(placeholder: String(localized: "Write a comment…"),
                             text: Binding(get: { state.drafts[id] ?? "" }, set: { state.drafts[id] = $0 }),
                             buttons: buttons,
                             running: model.running, identifier: "code-inline-comment")
        }
        .padding(Theme.Space.m)
        .background(Theme.pageBackground)
        .overlay(alignment: .leading) { Rectangle().fill(Theme.accent).frame(width: Theme.Size.line * 2) }
        .padding(.horizontal, Theme.Space.page)
    }

    private func caption(_ a: CodePageState.Anchor) -> String {
        switch (a.side == "old", a.start) {
        case (true, let s?): String(localized: "Comment on old lines \(s)–\(a.line)")
        case (false, let s?): String(localized: "Comment on lines \(s)–\(a.line)")
        case (true, nil): String(localized: "Comment on old line \(a.line)")
        case (false, nil): String(localized: "Comment on line \(a.line)")
        }
    }

    /// A suggestion started from the lines the comment is on, as they are now, after what is written.
    private func suggest() {
        let block = CodeReview.suggestionBlock(CodeInlineThreadBlock.newLines(diff, anchor.start ?? anchor.line, anchor.line, state: state))
        let now = state.drafts[id] ?? ""
        state.drafts[id] = now.isEmpty ? block : now + "\n" + block
    }
}

// MARK: Header and path

/// Pure sizing and source resolution for `ExtensionHeaderComponent.thumbnail` (UI version 16).
nonisolated enum CodeHeaderThumbnailSpec {
    enum Source: Hashable, Sendable {
        case remote(URL)
        case hub(String)
    }

    static func isWide(_ thumbnail: ExtensionThumbnail) -> Bool {
        thumbnail.aspect == ExtensionThumbnailAspect.wide
    }

    static func width(_ thumbnail: ExtensionThumbnail) -> CGFloat {
        isWide(thumbnail) ? Theme.Size.box110 : Theme.Size.box64
    }

    static let height: CGFloat = Theme.Size.box64

    /// Resolves a loadable cover source: credential-free HTTPS `url` or hub-signed `path` when a controller can fetch it.
    static func source(for thumbnail: ExtensionThumbnail, hasController: Bool) -> Source? {
        if let raw = thumbnail.url, let url = ExtensionImageCache.url(raw) {
            return .remote(url)
        }
        if let path = thumbnail.path, !path.isEmpty, hasController {
            return .hub(path)
        }
        return nil
    }
}

/// Compact borderless cover for `CodeHeaderView` (UI version 16): collapses cleanly when unloadable or broken.
struct CodeHeaderThumbnailView: View {
    var thumbnail: ExtensionThumbnail
    var model: (any ExtensionViewControlling)?
    @Environment(\.displayScale) private var displayScale
    @Environment(\.dynamicTypeSize) private var typeSize
    @State private var image: Image?
    @State private var failedSource: CodeHeaderThumbnailSpec.Source?

    private struct Request: Hashable {
        var source: CodeHeaderThumbnailSpec.Source
        var pixels: Int
    }

    var body: some View {
        if let source = CodeHeaderThumbnailSpec.source(for: thumbnail, hasController: model != nil),
           failedSource != source {
            let width = CodeHeaderThumbnailSpec.width(thumbnail)
            let height = CodeHeaderThumbnailSpec.height
            let pixels = max(1, Int(ceil(max(width, height) * displayScale * Theme.sizeScale(typeSize))))
            Rectangle()
                .fill(Theme.Fill.well)
                .overlay {
                    if let image {
                        image.resizable().scaledToFill()
                    }
                }
                .scaledFrame(width: width, height: height)
                .clipShape(.rect(cornerRadius: Theme.Radius.control, style: .continuous))
                .accessibilityHidden(true)
                .task(id: Request(source: source, pixels: pixels)) {
                    await load(source: source, pixels: pixels)
                }
        }
    }

    private func load(source: CodeHeaderThumbnailSpec.Source, pixels: Int) async {
        image = nil
        switch source {
        case .remote(let url):
            guard let cg = await ExtensionImageCache.shared.image(url, maxPixel: pixels) else {
                if !Task.isCancelled { failedSource = source }
                return
            }
            guard !Task.isCancelled else { return }
            image = Image(decorative: cg, scale: displayScale)
        case .hub(let path):
            guard let model,
                  let loaded = await ExtensionPicture.loadHubImage(path: path, model: model, pixels: pixels) else {
                if !Task.isCancelled { failedSource = source }
                return
            }
            guard !Task.isCancelled else { return }
            image = loaded
        }
    }
}

/// A detail page's head: its title large, optional avatar or cover thumbnail, state badges, and facts in a wrapping row.
struct CodeHeaderView: View {
    var header: ExtensionHeaderComponent
    var model: (any ExtensionViewControlling)? = nil

    var body: some View {
        VStack(alignment: .leading, spacing: Theme.Space.s) {
            HStack(alignment: .top, spacing: Theme.Space.m) {
                if let a = header.avatar {
                    CodeAvatarView(url: a.url, text: a.text ?? header.title)
                } else if let t = header.thumbnail {
                    CodeHeaderThumbnailView(thumbnail: t, model: model)
                }
                VStack(alignment: .leading, spacing: Theme.Space.xxs) {
                    Text(header.title)
                        .font(Theme.Font.title)
                        .foregroundStyle(Color.primary)
                        .textSelection(.enabled)
                        .accessibilityAddTraits(.isHeader)
                    if let s = header.subtitle, !s.isEmpty {
                        Text(s)
                            .font(Theme.Font.secondary)
                            .foregroundStyle(.secondary)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
            }
            if let badges = header.badges, !badges.isEmpty {
                HStack(spacing: Theme.Space.s) {
                    ForEach(Array(badges.prefix(4).enumerated()), id: \.offset) { _, b in
                        Chip(text: b.text, look: ExtensionUIStyle.badge(b))
                            .lineLimit(1)
                    }
                }
            }
            if let facts = header.facts, !facts.isEmpty {
                CodeFlow(spacing: Theme.Space.m) {
                    ForEach(Array(facts.prefix(8).enumerated()), id: \.offset) { _, f in
                        HStack(spacing: Theme.Space.xs) {
                            if let i = f.icon { ThemedIcon(ExtensionUIStyle.icon(i)).foregroundStyle(.secondary) }
                            if let l = f.label, !l.isEmpty, f.icon == nil { Text(l).foregroundStyle(.secondary) }
                            Text(f.value).foregroundStyle(Color.primary)
                        }
                        .font(Theme.Font.caption)
                        .lineLimit(1)
                        .accessibilityElement(children: .ignore)
                        .accessibilityLabel([f.label, f.value].compactMap { $0 }.joined(separator: String(localized: ": ")))
                    }
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .contain)
    }
}

/// Views in rows that wrap, left to right.
struct CodeFlow: Layout {
    var spacing: CGFloat

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let width = proposal.width ?? .infinity
        var x: CGFloat = 0, y: CGFloat = 0, row: CGFloat = 0, widest: CGFloat = 0
        for s in subviews {
            let size = s.sizeThatFits(.unspecified)
            if x > 0, x + size.width > width { y += row + spacing / 2; x = 0; row = 0 }
            x += size.width + spacing
            row = max(row, size.height)
            widest = max(widest, x - spacing)
        }
        return CGSize(width: min(widest, width), height: y + row)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        var x = bounds.minX, y = bounds.minY, row: CGFloat = 0
        for s in subviews {
            let size = s.sizeThatFits(.unspecified)
            if x > bounds.minX, x + size.width > bounds.maxX { y += row + spacing / 2; x = bounds.minX; row = 0 }
            s.place(at: CGPoint(x: x, y: y), proposal: ProposedViewSize(size))
            x += size.width + spacing
            row = max(row, size.height)
        }
    }
}

/// `repo / src / foo.go`: the parts before the last take a tap when the extension says where they go.
struct CodeBreadcrumbView: View {
    var crumbs: [ExtensionCrumb]
    var run: (ExtensionAction) -> Void

    var body: some View {
        // One line when it fits; a long path scrolls sideways (see `CodeTabsBar` for why not always a scroll view).
        ViewThatFits(in: .horizontal) {
            line
            ScrollView(.horizontal) { line }
                .scrollIndicators(.hidden)
                .scrollEdgeEffectHiddenWhenSupported(true, for: .all)
                .contentMargins(.vertical, Theme.Space.flush, for: .scrollContent)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .contain)
        .accessibilityLabel(String(localized: "Path"))
    }

    private var line: some View {
        HStack(spacing: Theme.Space.xs) {
            ForEach(Array(crumbs.enumerated()), id: \.offset) { i, c in
                if i > 0 { Text("/").foregroundStyle(.tertiary).accessibilityHidden(true) }
                if let a = c.action, i < crumbs.count - 1 {
                    Button(c.title) { run(a) }.buttonStyle(.plain).foregroundStyle(Theme.accent).lineLimit(1)
                } else {
                    Text(c.title).foregroundStyle(i == crumbs.count - 1 ? Color.primary : Color.secondary).lineLimit(1)
                }
            }
        }
        .font(Theme.Font.code)
        .fixedSize(horizontal: true, vertical: false)
    }
}

// MARK: Tabs

/// The page's tabs: one row of them (scrolling sideways when they do not fit), the picked one filled, each with its
/// count; picking one sends the tabs' action with `{name: value}` (and the search).
struct CodeTabsBar: View {
    @Environment(\.extensionDisplayedRevision) private var displayed
    var tabs: ExtensionTabs
    @Bindable var model: ExtensionViewModel
    @Binding var link: LinkTarget?
    @Environment(AppModel.self) private var app

    var body: some View {
        // One row when it fits (no scroll view: the first one on a page under the navigation bar gets the bar's height
        // as its inset and drew its row out of sight); a row that scrolls sideways when it does not. That row stays
        // clipped to its slot, as the breadcrumb's and `CapsuleFilterBar`'s do: unclipped, it was drawn a bar's height
        // lower, under the page's list (#13010).
        ViewThatFits(in: .horizontal) {
            row
            ScrollView(.horizontal) { row }
                .scrollIndicators(.hidden)
                .scrollEdgeEffectHiddenWhenSupported(true, for: .all)
                .contentMargins(.vertical, Theme.Space.flush, for: .scrollContent)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .contain)
    }

    private var row: some View {
        let current = model.values[tabs.name] ?? tabs.value
        return HStack(spacing: Theme.Space.s) {
            ForEach(tabs.items, id: \.value) { t in
                let picked = t.value == current
                Button {
                    let execute = model.preparedTab(t.value, displayed: displayed)
                    Task { ExtensionOutcome.show(await execute(), app: app, link: $link) }
                } label: {
                    HStack(spacing: Theme.Space.xs) {
                        Text(t.title?.isEmpty == false ? t.title! : t.value).lineLimit(1)
                        if let b = t.badge, !b.isEmpty {
                            Text(b).font(Theme.Font.caption.monospacedDigit()).foregroundStyle(.secondary).lineLimit(1)
                        }
                    }
                    .font(picked ? Theme.Font.labelStrong : Theme.Font.label)
                    .padding(.horizontal, Theme.Space.m)
                    .scaledFrame(minHeight: Theme.Size.avatar)
                    .background(picked ? Theme.Fill.well : Color.clear, in: .capsule)
                    .contentShape(.capsule)
                }
                .buttonStyle(.plain)
                .foregroundStyle(picked ? Color.primary : Color.secondary)
                .accessibilityAddTraits(picked ? [.isButton, .isSelected] : .isButton)
                .accessibilityValue(t.badge ?? "")
                .accessibilityIdentifier("code-tab-\(t.value)")
            }
            Spacer(minLength: 0)
        }
        .fixedSize(horizontal: true, vertical: false)
        .padding(.horizontal, Theme.Space.page)
        .padding(.vertical, Theme.Space.xs)
    }
}

// MARK: A file's code

/// A file's code: the viewer's lines view (line numbers, colors, both-way scrolling, only the lines on screen drawn),
/// filling the column (`fills`) or a block of its own height in a stack; Load More when the extension cut it.
struct CodeFileBlock: View {
    @Environment(\.extensionDisplayedRevision) private var displayedRevision
    var code: ExtensionCodeComponent
    @Bindable var model: ExtensionViewModel
    @Binding var link: LinkTarget?
    var fills: Bool
    @State private var snippet = CodeSnippetModel()
    @Environment(AppModel.self) private var app

    /// A block in a stack shows at most this many lines (it scrolls inside itself past them).
    static let blockLines = 24

    private var displayed: ExtensionCodeComponent {
        guard let key = code.key, let lines = model.fileLines[key], lines.path == code.path else { return code }
        var value = code
        let original = code.text.components(separatedBy: "\n")
        let start = code.startLine ?? 1
        if lines.start == start + original.count, original.count + lines.lines.count <= 20_000 {
            value.text = (original + lines.lines).joined(separator: "\n")
        } else { value.text = lines.lines.joined(separator: "\n"); value.startLine = lines.start }
        if let total = lines.total { value.truncated = (value.startLine ?? 1) + value.text.components(separatedBy: "\n").count - 1 < total }
        return value
    }

    var body: some View {
        VStack(spacing: Theme.Space.flush) {
            if let src = snippet.current(displayed) {
                CodeLines(source: src, version: src.version)
                    .accessibilityLabel(code.path.map { String(localized: "Code of \($0)") } ?? String(localized: "Code"))
                    .accessibilityIdentifier("code-file")
                    .frame(height: fills ? nil : CGFloat(min(src.lineCount, Self.blockLines)) * src.lineHeight + Theme.Space.xl * 2)
                    .frame(maxHeight: fills ? .infinity : nil)
                if displayed.truncated == true, let load = code.load {
                    Button {
                        var v = ["from": String((displayed.startLine ?? 1) + src.lineCount)]
                        if let p = code.path { v["path"] = p }
                        let execute = model.prepared(load, with: v, displayed: displayedRevision)
                        Task { ExtensionOutcome.show(await execute(), app: app, link: $link) }
                    } label: {
                        HStack(spacing: Theme.Space.s) {
                            if model.running == load.id { ProgressView().controlSize(.small) }
                            Text(String(localized: "Load More")).lineLimit(1)
                        }
                        .frame(maxWidth: .infinity)
                        .padding(Theme.Space.m)
                    }
                    .buttonStyle(.plain)
                    .foregroundStyle(Theme.accent)
                    .background(Theme.codeBackground)
                    .accessibilityIdentifier("code-load-more")
                }
            } else {
                ProgressView()
                    .frame(maxWidth: .infinity)
                    .frame(height: fills ? nil : Theme.Size.box150)
                    .frame(maxHeight: fills ? .infinity : nil)
                    .background(Theme.codeBackground)
            }
        }
        .clipShape(RoundedRectangle(cornerRadius: fills ? 0 : Theme.Radius.control, style: .continuous))
        .onChange(of: displayed, initial: true) { _, c in snippet.update(c) }
        .task(id: CodeSnippetInput(displayed)) { await snippet.load(displayed) }
    }
}

/// A code component's text for `CodeLines`: the viewer's file source, numbered from `start_line`, the extension's
/// `highlight` lines marked.
@MainActor final class CodeSnippetSource: CodeLineSource {
    let code: ExtensionCodeComponent
    let input: CodeSnippetInput
    private let file: CodeFileSource
    var version = 0
    var changed: ((Range<Int>?) -> Void)? {
        get { file.changed }
        set { file.changed = newValue }
    }

    init(_ code: ExtensionCodeComponent, document: CodeDocument) {
        self.code = code
        input = CodeSnippetInput(code)
        file = CodeFileSource(document)
    }

    private init(_ code: ExtensionCodeComponent, file: CodeFileSource) {
        self.code = code
        input = CodeSnippetInput(code)
        self.file = file
    }

    func updatingPresentation(_ code: ExtensionCodeComponent) -> CodeSnippetSource {
        CodeSnippetSource(code, file: file)
    }

    var document: CodeDocument { file.doc }
    var lineCount: Int { file.lineCount }
    var columns: Int { file.columns }
    var gutterColumns: Int { max(2, String(lineCount + (code.startLine ?? 1) - 1).count) }
    /// One line's height in the lines view (its own rule: the font's line height and a quarter).
    var lineHeight: CGFloat {
        let f = CodeMetrics.font
        return ceil(f.lineHeight * 1.25)
    }

    func line(_ i: Int) -> NSAttributedString {
        let a = file.line(i)
        guard let h = code.highlight, (h.start...max(h.start, h.end)).contains(i + (code.startLine ?? 1)) else { return a }
        let m = NSMutableAttributedString(attributedString: a)
        m.addAttribute(.backgroundColor, value: UIColor(Theme.lineFocus), range: NSRange(location: 0, length: m.length))
        return m
    }

    func gutter(_ i: Int) -> NSAttributedString {
        NSAttributedString(string: String(i + (code.startLine ?? 1)), attributes: SyntaxStyle.gutter)
    }

    func tap(_ i: Int) -> Bool { false }

    /// The file's line menu, and a link to the line when the extension gives `line_url` (UI version 5).
    func menu(_ i: Int) -> UIMenu? {
        guard let menu = file.menu(i), let link = CodeReview.lineLink(code.lineUrl, start: i + (code.startLine ?? 1)) else {
            return file.menu(i)
        }
        return menu.replacingChildren(menu.children + [
            UIAction(title: String(localized: "Copy Link to Line"), image: UIImage(systemName: Theme.Icon.link)) { _ in
                UIPasteboard.general.url = link
            },
        ])
    }
}

// MARK: Narrow pages

/// The way back up on a narrow code page: a chevron and where it goes.
struct CodeBackRow: View {
    var title: String
    var back: () -> Void

    var body: some View {
        Button(action: back) {
            HStack(spacing: Theme.Space.xs) {
                ThemedIcon(Theme.Icon.back)
                Text(title).lineLimit(1)
                Spacer(minLength: 0)
            }
            .font(Theme.Font.body)
            .foregroundStyle(Theme.accent)
            .padding(.horizontal, Theme.Space.page)
            .scaledFrame(minHeight: Theme.Size.avatar)
            .contentShape(.rect)
        }
        .buttonStyle(.plain)
        .accessibilityLabel(String(localized: "Back to \(title) [Extension Code Stack bcc83f]"))
        .accessibilityIdentifier("code-back")
    }
}
