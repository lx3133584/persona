import Foundation
import Observation
import PersonaKit
import PersonaWire
import SwiftUI

/// How a direction's leader conversation is drawn (docs/apple/ios.md "Leader conversations"): what is for the owner, with
/// everything handled in the background joined into rows; or every round as it ran. The web's Focused and Full log.
nonisolated enum LeaderTimelineMode: String, CaseIterable, Sendable {
    case focused, full
}

/// The view each leader conversation was left in on this device. Focused until the owner picks Full log.
@MainActor @Observable final class LeaderTimelineChoice {
    static let shared = LeaderTimelineChoice()
    nonisolated static let storageKey = "leaderTimelineFullLog"

    private var fullLog: Set<String>
    @ObservationIgnored private let defaults: UserDefaults

    init(defaults: UserDefaults = .standard) {
        self.defaults = defaults
        fullLog = Set(defaults.stringArray(forKey: Self.storageKey) ?? [])
    }

    func mode(_ key: SessionKey) -> LeaderTimelineMode { fullLog.contains(key.path) ? .full : .focused }

    func set(_ mode: LeaderTimelineMode, for key: SessionKey) {
        guard mode != self.mode(key) else { return }
        if mode == .full { fullLog.insert(key.path) } else { fullLog.remove(key.path) }
        defaults.set(fullLog.sorted(), forKey: Self.storageKey)
    }
}

/// What a joined row counts, in the order it says them: what a folded round was, or a card the assistant wrote itself.
nonisolated enum BackgroundCategory: CaseIterable, Hashable, Sendable {
    case supervision, conversation, patrol, scheduledTask, extensionEvent, notice, forwarded, routed, answered, task

    /// The assistant's own card. nil for everything that is, or may be, the owner's: what they said to a task, a card they
    /// answered, a relayed choice of theirs, a notice.
    init?(_ item: FeedItem) {
        guard !item.isOwners else { return nil }
        switch item.kind {
        case .answered where item.answeredByAssistant: self = .answered
        case .routed where item.sentByPersona && !item.relaysAnswer: self = item.inboxAutoForward ? .forwarded : .routed
        case .task: self = .task
        default: return nil
        }
    }

    var name: String {
        switch self {
        case .supervision: String(localized: "Supervision [Background Report]")
        case .conversation: String(localized: "Conversation sync [Background Report]")
        case .patrol: String(localized: "Patrol [Background Report]")
        case .scheduledTask: String(localized: "Scheduled task [Background Report]")
        case .extensionEvent: String(localized: "Extension [Background Report]")
        case .notice: String(localized: "Task notice [Background Report]")
        case .forwarded: String(localized: "Auto-forward [Background Report]")
        case .routed: String(localized: "Auto-routed [Background Report]")
        case .answered: String(localized: "Answered for you [Background Report]")
        case .task: String(localized: "Tasks handed out [Background Report]")
        }
    }
}

/// What a round folded by these rules was, and when it ran: from its input until the next one.
struct LeaderFold: Equatable {
    var category: BackgroundCategory
    var span: ChatLines.ActivityInterval?
}

/// Neighbouring folded rounds and cards of the assistant's, as one row.
struct BackgroundGroup {
    /// The rounds and cards, oldest first.
    let members: [ChatLine]
    let open: Bool
    let title: String
    let live: Bool
    let start: Date?
    let latest: Date?

    /// By its first member: new rounds join at the other end, and the row stays where it is.
    static func id(_ member: ChatLine) -> String { "bg-" + member.id }
    var id: String { members.first.map(Self.id) ?? "bg-" }
    /// Its id and those it had before older members joined in front as history loads: a row stays open by any member it was
    /// opened with, and is still the one the reader stopped at (`ChatLine.keepsPlace`).
    var openKeys: Set<String> { Set(members.map(Self.id)) }
    var hasRounds: Bool { members.contains { $0.leaderFold != nil } }

    /// `reports`: as in `ChatLines.transcriptItems`.
    init(_ members: [ChatLine], open: Bool, reports: Bool) {
        self.members = members
        self.open = open
        var counts: [BackgroundCategory: Int] = [:]
        var times: [Date] = []
        var live = false
        for member in members {
            switch member.content {
            case .supervision(_, let trace, let running, _):
                if let fold = member.leaderFold { counts[fold.category, default: 0] += 1 }
                if running { live = true }
                times += trace.flatMap { ChatLines.lineItems($0, reports: reports) }.compactMap(\.ts)
            case .feed(let item):
                if let category = BackgroundCategory(item) { counts[category, default: 0] += 1 }
                times.append(item.at)
            default: break
            }
        }
        self.live = live
        start = times.min()
        latest = times.max()
        title = Self.title(counts, count: members.count, live: live)
    }

    private static func title(_ counts: [BackgroundCategory: Int], count: Int, live: Bool) -> String {
        if live { return String(localized: "Working in the background · \(count) reports") }
        let kinds = BackgroundCategory.allCases.filter { counts[$0] != nil }
        if count == 1, let only = kinds.first { return String(localized: "Background report · \(only.name)") }
        let parts = kinds.map { $0.name + " " + (counts[$0] ?? 0).formatted() }.joined(separator: " · ")
        return String(localized: "Background reports · \(count) (\(parts))")
    }
}

extension ChatLine {
    /// Whether a reading place kept as `id` is this line.
    func keepsPlace(_ id: String) -> Bool {
        if case .backgroundGroup(let group) = content { group.openKeys.contains(id) } else { self.id == id }
    }
}

nonisolated extension FeedItem {
    /// `answered`: the assistant answered the card for the owner. What the owner answered says nothing of who did.
    var answeredByAssistant: Bool { kind == .answered && body?["by"]?.string == "assistant" }
    /// `routed`: it carries an answer the owner gave on a card.
    var relaysAnswer: Bool { kind == .routed && body?["relay"]?.string == "answer" }
    /// `routed`: an inbox item the hub passed on by the task's own rule.
    var inboxAutoForward: Bool {
        sentByPersona && (inboxForwardStatus?.isEmpty == false || (text ?? "").hasPrefix("Inbox auto-forward ("))
    }
}

// MARK: The rounds of a leader conversation

/// The rules are the web's (`web/src/lib/turns.ts`, `main-chat-fold.ts`): both read `spec/fixtures/leader-timeline`.
extension ChatLines {
    /// One round: the input that opened it, and what the agent did until the next one.
    struct LeaderRound {
        var input: Item
        /// Where the input came from; nil for a supervision digest.
        var source: MessageSource?
        /// It came in while a turn the owner sees was running: what is said after it is still that turn's.
        var absorbed: Bool
        var lines: [ChatLine] = []
        var evidence: [Item] = []
        var live = false
    }

    /// The lines of a leader conversation, before anything opened in them is unfolded.
    func leaderLines(_ blocks: [ChatBlock], mode: LeaderTimelineMode, live liveID: String?, streaming: Bool) -> [ChatLine] {
        let pieces = blocks.flatMap(Self.exchanges)
        let all = pieces.flatMap { Self.transcriptItems($0, reports: true) }
        let results = all.reduce(into: [String: Item]()) { out, item in
            if item.kind == .toolResult, let id = item.toolUseID { out[id] = item }
        }
        let attention = latestReplyNeedsAttention ? all.last(where: Supervision.isAnswerText)?.id : nil
        let last = all.last?.id
        var out: [ChatLine] = []
        var round: LeaderRound?
        // The turn that is running began with something the owner sees (their message, a reminder of theirs).
        var shownTurn = true
        func flush(until: Date? = nil) {
            guard let ended = round else { return }
            round = nil
            let rows = leaderRows(ended, until: until, results: results, attention: attention, last: last)
            if rows.contains(where: { $0.leaderFold != nil }) { shownTurn = ended.absorbed }
            out += rows
        }
        for (index, piece) in pieces.enumerated() {
            let items = Self.transcriptItems(piece, reports: true)
            if case .turn = piece, let first = items.first(where: \.isUserInput) {
                flush(until: first.ts)
                let input = items.first { $0.isUserInput && $0.kind == .text && $0.entry == first.entry } ?? first
                let absorbed = shownTurn && input.queued == true
                shownTurn = true
                let supervision = Supervision.opens(input)
                let source = supervision ? nil : Self.leaderSource(input)
                if mode == .focused, supervision || source != nil {
                    round = LeaderRound(input: input, source: source, absorbed: absorbed)
                }
            }
            let flat = flatLines([piece], live: liveID, streaming: streaming, following: pieces.dropFirst(index + 1).first)
            let lines = Self.foldAPIErrors(Self.liftingErrors(flat)).map(Self.hidingPrompt)
            guard round != nil else { out += lines; continue }
            round!.lines += lines
            round!.evidence += items
            if case .turn(let turn) = piece, turn.id == liveID { round!.live = true }
        }
        // The run can resume after a recap before its first transcript item arrives.
        if round != nil, active { round!.live = true }
        flush()
        return Self.foldRecaps(Self.foldAPIErrors(out))
    }

    /// A round by these rules: all its lines, or a row for it, marked with a `LeaderFold` when it was handled. `until`: when
    /// the next input came. `attention`: the latest reply, when it needs the owner. `last`: the conversation's last item.
    func leaderRows(_ ended: LeaderRound, until: Date?, results: [String: Item], attention: String?, last: String?) -> [ChatLine] {
        guard !ended.lines.isEmpty else { return [] }
        let answered = ended.absorbed && !ended.live && Supervision.backgroundReply(ended.evidence) != nil
        let interjected = ended.absorbed && (ended.live || answered)
        let waiting = waitsForOwner && last != nil && ended.evidence.contains { $0.id == last }
        let kept = Self.isOwners(ended.input, source: ended.source) || Self.continuesOwnerWork(ended.input, source: ended.source)
            || ended.lines.contains { if case .apiError = $0.content { true } else { false } }
            || !ended.live && Supervision.endsRefused(ended.evidence)
            || ended.evidence.contains { $0.id == attention || Self.mayHaveNotified($0, results: results) }
        if !kept, !waiting, let category = Self.category(ended.input, source: ended.source, evidence: ended.evidence, results: results) {
            // Only the input that came in is folded there: the owner's exchange goes on beside it.
            let cut = interjected ? Self.inputEnd(ended.lines) : ended.lines.count
            let start = ended.evidence.lazy.compactMap(\.ts).first
            var row = recordLine(Array(ended.lines[..<cut]), evidence: interjected ? [ended.input] : ended.evidence, results: results,
                                 source: ended.source, live: ended.live && !interjected)
            row.leaderFold = LeaderFold(category: category,
                                        span: start.map { ActivityInterval(start: $0, end: interjected ? $0 : until) })
            // Once answered, the row goes below the answer: nothing stands between the owner's words and it.
            let exchange = Array(ended.lines[cut...])
            return ended.live ? [row] + exchange : exchange + [row]
        }
        if kept || answered || Supervision.visible(ended.evidence, results: results, live: ended.live)
            || waiting && Supervision.visible(ended.evidence, results: results, live: true) {
            return ended.lines
        }
        return [recordLine(ended.lines, evidence: ended.evidence, results: results, source: ended.source, live: ended.live)]
    }

    /// A turn cut where each message came in: one taken in mid-turn decides for itself where what follows it goes. The
    /// last piece keeps the turn's id, which is what runs.
    private static func exchanges(_ block: ChatBlock) -> [ChatBlock] {
        guard case .turn(let turn) = block else { return [block] }
        var cuts: [[ChatRow]] = []
        var entry: String?
        for row in turn.ordered {
            if let input = row.userInput, input.entry != entry {
                entry = input.entry
                cuts.append([row])
            } else if cuts.isEmpty {
                cuts.append([row])
            } else {
                cuts[cuts.count - 1].append(row)
            }
        }
        guard cuts.count > 1 else { return [block] }
        let starts = cuts.map { $0.first.flatMap { transcriptItems($0).first?.seq } ?? 0 }
        var trailing = [[ChatRow]](repeating: [], count: cuts.count)
        for row in turn.trailing {
            let seq = transcriptItems(row).first?.seq ?? .max
            trailing[starts.lastIndex { $0 <= seq } ?? cuts.count - 1].append(row)
        }
        return cuts.indices.map { n in
            let last = n == cuts.count - 1
            return .turn(Turn(id: last ? turn.id : turn.id + "/\(n)", users: cuts[n].filter(\.isUserInput), trailing: trailing[n],
                              wakes: n == 0 ? turn.wakes : [], steps: cuts[n].filter { !$0.isUserInput }, ordered: cuts[n]))
        }
    }

    /// The lines of the input alone: its text, with what came above it.
    private static func inputEnd(_ lines: [ChatLine]) -> Int {
        lines.firstIndex { if case .row(.user) = $0.content { true } else { false } }.map { $0 + 1 } ?? lines.count
    }

    /// A model error the hub wrote among an exchange's steps, as a row after them: a folded work line never hides one.
    static func liftingErrors(_ lines: [ChatLine]) -> [ChatLine] {
        lines.flatMap { line -> [ChatLine] in
            guard case .work(let id, let items, let live, let start, let end) = line.content else { return [line] }
            let errors = items.compactMap { work -> Item? in
                guard case .step(.thought(let item)) = work, isModelError(item) else { return nil }
                return item
            }
            guard !errors.isEmpty else { return [line] }
            let ids = Set(errors.map(\.id))
            let rest = items.filter { work in if case .step(.thought(let item)) = work { !ids.contains(item.id) } else { true } }
            let work = ChatLine.work(id: id, items: rest, live: live, start: start, end: end).preservingMetadata(from: line)
            return (live || !rest.isEmpty ? [work] : []) + errors.map { .row(.notice($0)) }
        }
    }

    /// A model error that ended something, never a retry on its way.
    private static func isModelError(_ item: Item) -> Bool {
        guard item.kind == .notice, item.task == nil, item.wake != true, let text = item.text else { return false }
        return !text.trimmingCharacters(in: .whitespacesAndNewlines).hasSuffix("（正在重试）") // i18n-ignore: the hub's retry notice
            && APIErrorInfo.parse(text) != nil
    }

    /// Where an input that opens a background round came from. nil for the owner's words and for anything unknown.
    private static func leaderSource(_ item: Item) -> MessageSource? {
        let injected = Injected.of(item)
        if let injected, injected.isTaskNotice {
            return injected.state == "done" ? MessageSource(kind: "notice", title: injected.title) : nil
        }
        let source = MessageSource.of(item) ?? (injected?.kind == "extension_event" ? MessageSource(kind: "extension", title: injected?.title) : nil)
        guard let source, ["conversation", "patrol", "followup", "scheduled_task", "extension", "notice"].contains(source.kind) else { return nil }
        return source
    }

    /// The owner set it up, or it carries their own words or their answer on a card.
    static func isOwners(_ input: Item, source: MessageSource?) -> Bool {
        if MessageSource.of(input)?.ownerVisible == true { return true }
        guard let source, let text = input.text else { return false }
        switch source.kind {
        case "conversation":
            let mark = #"kind="owner-request""#
            return text.contains(mark) && HubNaming.findContextBlocks(text).contains { $0.attributes.contains(mark) }
        case "notice":
            return source.title == "Persona" && text.contains("用户在卡片上回答了：") // i18n-ignore: the hub's card receipt
        default: return false
        }
    }

    /// Persona going on with the owner's own work (a usage limit is over, what it waited for came), or an untitled
    /// follow-up, which may be that.
    private static func continuesOwnerWork(_ input: Item, source: MessageSource?) -> Bool {
        if let state = Injected.of(input)?.state, ["limit_continue", "limit_fallback", "wake"].contains(state) { return true }
        return source?.kind == "followup" && (source?.title ?? "").trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    /// What a round folds as; nil keeps it by the older rules: a signal for the owner, or anything unknown.
    private static func category(_ input: Item, source: MessageSource?, evidence: [Item], results: [String: Item]) -> BackgroundCategory? {
        guard !evidence.contains(where: { isForOwner($0, results: results) }) else { return nil }
        guard let source else { return .supervision }
        let injected = Injected.of(input)
        switch source.kind {
        case "conversation": return .conversation
        case "patrol", "followup": return .patrol
        case "scheduled_task": return .scheduledTask
        default: break
        }
        if injected?.kind == "extension_event" { return injected?.state == "info" ? .extensionEvent : nil }
        return source.kind == "notice" ? .notice : nil
    }

    /// The agent asked, told or escalated to the owner here, handed them a result, or something stopped it.
    private static func isForOwner(_ item: Item, results: [String: Item]) -> Bool {
        if item.supervisionUser == true || item.fold?.supervisionUser == true || item.modelRefusal != nil
            || isTurnInterrupt(item) || isModelError(item) || Injected.of(item)?.level == "user" { return true }
        guard item.kind == .toolUse else { return false }
        if HubNaming.barePersonaTool(HubNaming.foldedPersonaTool(item.toolName, input: item.toolInput)?.name ?? item.toolName) == "urgent_call" { return true }
        guard let call = Supervision.call(item.toolName, input: item.toolInput) else { return false }
        if call.name == "ask_user" { return true }
        let result = item.toolUseID.flatMap { results[$0] }
        guard result?.isError != true else { return false }
        let receipt = Supervision.receipt(result)
        switch call.name {
        case "supervision_finish":
            return call.input?["visibility"]?.string == "user" || receipt?["visibility"]?.string == "user"
        case "task_review":
            let verdict = call.input?["verdict"]?.string
            return verdict == "needs_user"
                || verdict == "accepted" && (call.input?["user_check"]?.bool == true || receipt?["background"]?.bool != true)
        case "ask_escalate": return receipt?["background"]?.bool != true
        default: return false
        }
    }

    /// A notification here may have reached the owner, by `notify_user` or the phone's own `phone_notify`. The level is only
    /// what the agent asked for: background news stays from them only on the hub's word
    /// (`spec/fixtures/leader-timeline/notify-receipts.json`). An answer without its mark, one that is missing, late or folded
    /// away and a failed call all count as told.
    private static func mayHaveNotified(_ item: Item, results: [String: Item]) -> Bool {
        if let fold = item.fold { return mayHoldNotice(fold) }
        guard item.kind == .toolUse else { return false }
        let inner = HubNaming.foldedPersonaTool(item.toolName, input: item.toolInput)
        let name = HubNaming.barePersonaTool(inner?.name ?? item.toolName)
        guard name == "notify_user" || name == "phone_notify" else { return false }
        let input = inner?.input ?? item.toolInput
        // The phone's own notification has no level of its own: only one marked urgent asks for more.
        let level = input?["push_level"]?.string ?? (name == "phone_notify" ? "P1" : nil)
        guard level == "P1", (input?["owner_quote"]?.string ?? "").isEmpty,
              let result = item.toolUseID.flatMap({ results[$0] }), result.isError != true, let text = result.text else { return true }
        return text.range(of: heldMark, options: .regularExpression) == nil
    }

    /// Work an older node folded may hold a notification, whose answer is then out of sight: the fold names one, or a
    /// dispatcher that may have called one, or says too little of its tools (no names, as in a chat cached before the app read
    /// them, or a full list, `proto.FoldToolNamesMax`). A node that keeps every notification beside its folds names a
    /// dispatched call by the tool it ran.
    private static func mayHoldNotice(_ fold: Fold) -> Bool {
        guard let names = fold.toolNames, names.count < 10, !names.isEmpty || fold.tools == 0 else { return true }
        return names.contains { ["notify_user", "phone_notify", "persona_tool_call", "persona_call"].contains(HubNaming.barePersonaTool($0)) }
    }

    /// How the hub ends its answer, in every language, when it kept a notification from the owner (`assistantwire.NotifyHeldMark`).
    private static let heldMark = #"\(notify=held\)[^\p{L}]*$"#

    // MARK: Joining neighbours

    /// Neighbouring folded rounds and cards of the assistant's joined into one row each; an open one is followed by them.
    /// Runs after the feed is merged, so a card of the owner's between two rounds keeps them apart.
    func joiningBackground(_ lines: [ChatLine]) -> [ChatLine] {
        var out: [ChatLine] = []
        out.reserveCapacity(lines.count)
        var run: [ChatLine] = []
        var last: LeaderFold?
        func close() {
            defer {
                run = []
                last = nil
            }
            let members = run.filter { !$0.inFoldedRound }
            guard last != nil || members.count > 1 else { out += run; return }
            let open = !openSupervision.isDisjoint(with: members.map(BackgroundGroup.id)) != openAllSupervision
            out.append(.backgroundGroup(BackgroundGroup(members, open: open, reports: leaderTimeline != nil)))
            guard open else { return }
            out += run.map { line in
                var line = line
                line.inBackgroundGroup = true
                return line
            }
        }
        for line in lines {
            if line.inFoldedRound, last != nil {
                run.append(line)
            } else if let fold = line.leaderFold {
                run.append(line)
                last = fold
            } else if case .feed(let item) = line.content, let category = BackgroundCategory(item),
                      category != .task || last?.span?.contains(item.at) == true {
                run.append(line)
            } else {
                close()
                out.append(line)
            }
        }
        close()
        return out
    }
}

extension AppModel {
    /// Whether this is a leader conversation with background rounds folded: it has the two views.
    func foldsLeaderTimeline(_ key: SessionKey) -> Bool {
        key.sessionID != assistantMain?.sessionID
            && ChatLines.foldsBackground(assistant: true, conversation: key.sessionID, main: assistantMain?.sessionID,
                                         on: mainBackgroundFolded, leaders: Set(assistantLeaders))
    }
}

// MARK: Views

/// Everything handled in the background between two things the owner sees, on one line.
struct BackgroundGroupLine: View {
    var group: BackgroundGroup
    var toggle: () -> Void

    var body: some View {
        ChatRecordDisclosure(title: group.title, detail: group.latest?.formatted(date: .omitted, time: .shortened), open: group.open,
                             identifier: "background-group", touchTarget: true, toggle: toggle)
    }
}

/// Focused view or Full log, in a leader conversation's menu.
struct LeaderTimelineMenu: View {
    let key: SessionKey

    var body: some View {
        Picker(selection: Binding { LeaderTimelineChoice.shared.mode(key) } set: { LeaderTimelineChoice.shared.set($0, for: key) }) {
            Text("Focused view [Leader Conversation]").tag(LeaderTimelineMode.focused)
            Text("Full log [Leader Conversation]").tag(LeaderTimelineMode.full)
        } label: {
            Text("Conversation view [Leader Conversation]")
        }
        .pickerStyle(.inline)
        .accessibilityIdentifier("leader-timeline-mode")
    }
}
