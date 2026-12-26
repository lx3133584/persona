import Foundation
import SwiftUI

/// A message to land on once its chat is open (a hub link's `?at=`, #2696): taken by that chat's view.
struct MessageJump: Equatable {
    var key: SessionKey
    var item: String
    var id = UUID() // the same message linked twice still moves there again
    /// A task's card in the assistant's pager whose View in Chat opened this chat (#12625): `item` is found from it once the
    /// chat's items are in (`CardSource.source`), the message that asked or, without a tool use id, the newest question.
    var card: Interaction? = nil
    #if os(iOS)
    var starred: StarredSource? = nil
    #endif
}

#if os(iOS)
extension AppModel {
    func openStarredMessage(_ star: StarredSnapshot, key: SessionKey) {
        guard star.source.identifies(key) else { return }
        messageJump = MessageJump(key: key, item: star.item_id, starred: star.source)
        if star.conversation == .assistant {
            openAssistantConversation(key, manager: star.source_manager)
        } else {
            open(key)
        }
    }
}
#endif

/// Where a hub link leads in the app (#2696, HubPageLink): which paired group it is a page of, and the key it opens.
extension AppModel {
    private static let sessionPrefixMinimum = 6

    /// Every address `group`'s hubs are known by: what was paired, where the socket is, the mesh's endpoints and the
    /// hub's `public_url` (the one its links are written with, often not the address this device uses).
    func hubAddresses(_ group: String) -> [URL] {
        var out: [URL] = []
        let members = registry.members(group)
        out += members.flatMap(\.configs).map(\.url) // the paired address and those the user added
        out += members.flatMap { ($0.mesh ?? []).flatMap { ($0.endpoints ?? []).compactMap(URL.init(string:)) } }
        if let l = link(group) {
            out.append(l.config.url)
            if let u = l.hello.publicURL { out.append(u) }
            out += (l.hello.mesh ?? []).flatMap { ($0.endpoints ?? []).compactMap(URL.init(string:)) }
        }
        return out
    }

    /// The group and page a link is, `preferring` a group when two answer to the same address; nil: not a page of a
    /// paired hub the app has natively (it opens as a web page, as before). An app link (`persona://open<path>`, an older
    /// `persona://` form) is on the hub its `hub=` names, else on `group`, else on the hub-level one.
    func hubPage(_ url: URL, preferring group: String? = nil) -> (group: String, page: HubPage)? {
        if let (page, hubID) = HubPageLink.appPage(url) {
            let named = hubID.flatMap { registry.group(hubID: $0) }
            if hubID != nil && named == nil { return nil } // a hub this device is not paired with
            guard let g = named ?? group ?? hub?.group, link(g)?.isDemo == false else { return nil }
            return (g, page)
        }
        let groups = links.filter { !$0.isDemo }.map(\.group)
        let order = (group.map { [$0] } ?? []) + groups.filter { $0 != group }
        for g in order where link(g) != nil {
            if let p = HubPageLink.page(url, hubs: hubAddresses(g)) { return (g, p) }
        }
        return nil
    }

    /// Whether a port link (a link to the agent's machine, PortLinks) is really one of a paired hub's pages: the hub runs
    /// on that machine, or is the phone's own localhost (a mock hub).
    func isHubPage(_ l: PortLink, hostnames: [String]) -> Bool {
        let scheme = l.secure ? "https" : "http"
        return (["127.0.0.1", "localhost"] + hostnames).contains { host in
            URL(string: "\(scheme)://\(host):\(l.port)\(l.path)").flatMap { hubPage($0) } != nil
        }
    }

    /// The key of a session a link names in `group`: its full id from the session list when the link has a prefix of
    /// one (the web accepts short ids, #2464), else as written.
    func linkedSession(_ group: String, machine: String, session: String) -> SessionKey {
        let sessions = sessionsByMachine[MachineRef(group: group, id: machine)] ?? []
        if !sessions.contains(where: { $0.sessionID == session }) {
            let matches = sessions.filter { $0.sessionID.hasPrefix(session) }
            if session.count >= Self.sessionPrefixMinimum, matches.count == 1 { return SessionKey(group: group, machineID: machine, sessionID: matches[0].sessionID) }
        }
        return SessionKey(group: group, machineID: machine, sessionID: session)
    }

    /// A short link can name an archive absent from the active list. Resolve its identity before opening the transcript
    /// so the history request and any message jump use the full ID.
    func openLinkedAgent(_ key: SessionKey, item: String?) {
        let id = key.sessionID
        guard latest(key) == nil, id.count >= Self.sessionPrefixMinimum, UUID(uuidString: id) == nil,
              !id.contains("/"), let api = api(key.group) else {
            openLinked(key, item: item)
            return
        }
        archivedLinkLookup?.cancel()
        archivedLinkLookup = Task {
            var row: Session?
            if api.sessionLookup {
                row = try? await api.sessionListDetailAnswer(key, title: "", includingArchived: true).row
            }
            if row == nil, !Task.isCancelled,
               let archives = try? await api.archivedAgents(machine: key.machineID) {
                row = Self.archivedLinkMatch(key, in: archives)
            }
            guard !Task.isCancelled else { return }
            archivedLinkLookup = nil
            if let row, row.isArchivedAgent { holdArchivedAgent(row) }
            openLinked(row?.key ?? key, item: item)
        }
    }

    static func archivedLinkMatch(_ key: SessionKey, in rows: [Session]) -> Session? {
        let matches = rows.filter { $0.isArchivedAgent && $0.machineRef == key.machineRef && $0.sessionID.hasPrefix(key.sessionID) }
        return matches.first { $0.sessionID == key.sessionID } ?? (matches.count == 1 ? matches.first : nil)
    }

    /// The key of a Persona conversation a link names (`/persona/<id>`): the session of that id in the group's lists, else
    /// on the assistant's machine when the group is the hub-level one; nil when neither says where it is.
    func linkedConversation(_ group: String, id: String, machine: String? = nil) -> SessionKey? {
        // Two computers can hold the same id (an old copy): the one the link names is meant.
        if let machine, sessionsByMachine[MachineRef(group: group, id: machine)]?.contains(where: { $0.sessionID == id }) == true {
            return SessionKey(group: group, machineID: machine, sessionID: id)
        }
        for (ref, sessions) in sessionsByMachine where ref.group == group {
            if let s = sessions.first(where: { $0.sessionID == id }) { return SessionKey(group: group, machineID: ref.id, sessionID: s.sessionID) }
        }
        guard group == hub?.group, let config = assistantConfig, config.main == id else { return nil }
        return config.mainKey(group: group)
    }

    /// A link names a Persona conversation by its id alone, and the lists here may not hold it: they are not read yet on
    /// a cold start, and a page of them can leave an archived one out. The hub is asked where it is
    /// (`ConversationPlace`). One that cannot be opened here opens `elsewhere`, as a link the app cannot place does; the
    /// user is told when nothing else opens it, or when the hub says it was deleted.
    func openConversationByID(_ id: String, group: String, item: String?, machine: String? = nil, manager: String? = nil,
                              elsewhere: (@MainActor () -> Void)? = nil) -> Bool {
        guard group == hub?.group, let api = api(group) else { return false }
        archivedLinkLookup?.cancel()
        archivedLinkLookup = Task {
            let place = await api.conversationPlace(id, group: group, machine: machine, manager: manager)
            guard !Task.isCancelled else { return } // the user went to another chat meanwhile: that one stays
            archivedLinkLookup = nil
            guard group == hub?.group else { return }
            switch place {
            case .listed(let row):
                if latest(row.key) == nil {
                    applySessions([row.machineRef: Self.replacing(row, in: sessionsByMachine[row.machineRef] ?? [])], complete: false)
                }
                openLinked(row.key, item: item)
            case .inHistory(let key): // no row says it is a conversation: `openLinked` would take it for an agent
                messageJump = item.map { MessageJump(key: key, item: $0) }
                openAssistantConversation(key, manager: manager)
            case .deleted:
                toast = Toast(String(localized: "This conversation is no longer available."), style: .error)
            case .unknown:
                // Said here, not by `show`, which keeps quiet about a timeout: nothing else happens after the tap.
                if let elsewhere { elsewhere() } else { toast = Toast(String(localized: "Couldn’t open the conversation"), style: .error) }
            }
        }
        return true
    }

    /// Brings an archived chat back among its own: a Persona conversation and an Agent session are archived apart.
    func restore(_ s: Session) async {
        if s.assistant { await archiveConversation(s.key, false) } else { await restoreArchivedAgent(s.key) }
    }

    /// Opens a chat a link leads to, at `item` when it names one: a Persona conversation in the Persona tab, an agent's
    /// in Agents (as a notification does).
    func openLinked(_ key: SessionKey, item: String?) {
        archivedLinkLookup?.cancel()
        archivedLinkLookup = nil
        messageJump = item.map { MessageJump(key: key, item: $0) }
        if session(key)?.assistant == true || key == assistantMain {
            openAssistantConversation(key)
        } else {
            open(key)
        }
    }
}

/// Where the hub has a Persona conversation known by its id alone.
nonisolated enum ConversationPlace: Sendable {
    case listed(Session)
    /// In no list the hub gives, archived ones included, and still read by its id.
    case inHistory(SessionKey)
    case deleted
    /// Not read: another assistant's, not on that computer, or the hub did not answer. None of these says that it is gone.
    case unknown
}

extension APIClient {
    /// The list says which computer has a conversation, whatever an old link names. One that is not in it is read on
    /// `machine` alone, the computer the link names, or on the assistant's own when it names none, as the web's page of it
    /// is. Another computer's copy of the id is not it, so no other is tried; nor is any when the link names only a
    /// `manager` and another one answers: its conversation is on a computer nobody named.
    func conversationPlace(_ id: String, group: String, machine: String? = nil, manager: String? = nil) async -> ConversationPlace {
        do {
            let state = try await assistant(includingDeleted: true, archived: true)
            if let row = state.conversation(id, group: group) { return row.deleted == true ? .deleted : .listed(row) }
            guard machine != nil || manager == nil || manager == state.manager else { return .unknown }
            let key = SessionKey(group: group, machineID: machine ?? state.machineID, sessionID: id)
            guard !key.machineID.isEmpty else { return .unknown }
            return try await items(key, beforeSeq: nil, turns: 1).items.isEmpty ? .unknown : .inHistory(key)
        } catch {
            return (error as? APIError)?.code == "conversation_deleted" ? .deleted : .unknown
        }
    }
}

extension APIClient.AssistantState {
    /// The listed conversation of that exact id, keyed as `group`'s: a row without a computer is on the assistant's own.
    func conversation(_ id: String, group: String) -> Session? {
        guard var row = conversations.first(where: { $0.sessionID == id && $0.assistant }) else { return nil }
        if row.machineID.isEmpty { row.machineID = machineID }
        row.group = group
        return row
    }
}

/// What opening a link to one of Persona's pages did (docs/protocol/deep-links.md, #9926): the app went to the page, or
/// the page rises over the screen the link was tapped on, as a link does.
enum HubLinkOpen: Equatable {
    case opened
    case sheet(HubLinkSheet)
}

/// What a link tapped in a chat did.
enum ChatLinkOpen: Equatable {
    case opened
    case sheet(HubLinkSheet)
    /// It is to the chat on screen: only its message is to be found.
    case here(item: String?)
}

/// A page a link opens over the screen it was tapped on: a to-do, a knowledge entry, a computer; and the card of no
/// conversation a notification opens (`openPush`).
enum HubLinkSheet: Identifiable, Hashable {
    case todo(String)
    case knowledge(KBEntry)
    case machine(MachineRef)
    case card(id: String, group: String)

    var id: String {
        switch self {
        case .todo(let id): "todo/" + id
        case .knowledge(let e): "kb/" + e.kind + "/" + e.id
        case .machine(let ref): "machine/" + ref.path
        case .card(let id, let group): "card/" + group + "/" + id
        }
    }
}

extension AppModel {
    /// Opens a link to one of Persona's pages: a web link to a paired hub or an app link (`HubPageLink`). Nil: not one,
    /// or one the app cannot place (another group's to-do, a conversation it does not know); the caller opens it as
    /// before (the web card, the system). A conversation can turn out later to be one the app cannot open: a web link
    /// then opens `elsewhere`, the caller's own way, or in the browser. An app link opens nowhere else.
    func openOwnLink(_ url: URL, preferring group: String? = nil, elsewhere: (@MainActor () -> Void)? = nil) -> HubLinkOpen? {
        guard let (g, page) = hubPage(url, preferring: group) else { return nil }
        guard HubPageLink.appPage(url) == nil else { return openHubPage(page, group: g) }
        return openHubPage(page, group: g, elsewhere: elsewhere ?? { UIApplication.shared.open(url) })
    }

    /// Opens a link tapped in a chat (`shown`: that chat, and the transcript on screen in it). Nil as `openOwnLink`. The link
    /// tapped last is the one the user waits for, wherever it leads: one still being looked up neither opens nor says anything.
    func openChatLink(_ url: URL, shown: [SessionKey], elsewhere: (@MainActor () -> Void)? = nil) -> ChatLinkOpen? {
        archivedLinkLookup?.cancel()
        archivedLinkLookup = nil
        guard let (group, page) = hubPage(url, preferring: shown.first?.group) else { return nil }
        switch page {
        case .agent(let machine, let session, let item):
            let key = linkedSession(group, machine: machine, session: session)
            if shown.contains(key) { return .here(item: item) }
            openLinkedAgent(key, item: item)
            return .opened
        case .conversation(let id, let item, let machine, _):
            if let key = linkedConversation(group, id: id, machine: machine) {
                if shown.contains(key) { return .here(item: item) }
                openLinked(key, item: item)
                return .opened
            }
        default: break
        }
        return switch openHubPage(page, group: group, elsewhere: elsewhere) {
        case .opened?: .opened
        case .sheet(let sheet)?: .sheet(sheet)
        case nil: nil
        }
    }

    /// Opens `page` of `group` for something tapped outside the app, as `onOpenURL` does for a link: over the app, or in
    /// it. False when `openHubPage` has nowhere to go.
    func openOutsidePage(_ page: HubPage, group: String, elsewhere: (@MainActor () -> Void)? = nil) -> Bool {
        #if os(iOS)
        if page.navigationPage != nil, openNavigationLink(page, group: group) != nil { return true }
        #endif
        switch openHubPage(page, group: group, elsewhere: elsewhere) {
        case .sheet(let sheet)?:
            presentLinkSheet(sheet)
            return true
        case .opened?: return true
        case nil: return false
        }
    }

    /// Goes to `page` of `group`. The hub-level pages (Persona, the Inbox, to-dos, knowledge, Settings) open only for the
    /// hub-level group: a link never switches the hub the app shows. `elsewhere`: `openConversationByID`.
    func openHubPage(_ page: HubPage, group: String, elsewhere: (@MainActor () -> Void)? = nil) -> HubLinkOpen? {
        archivedLinkLookup?.cancel() // the link tapped last is the one the user waits for
        archivedLinkLookup = nil
        let hubLevel = group == hub?.group
        #if os(iOS)
        if hubLevel, returnToStartIfHidden(page.navigationPage) { return .opened }
        #endif
        switch page {
        // A chat closes the link's page as it opens (`open`), which can be after it is looked up.
        case .agent(let machine, let session, let item):
            openLinkedAgent(linkedSession(group, machine: machine, session: session), item: item)
            return .opened
        case .conversation(let id, let item, let machine, let manager):
            if let key = linkedConversation(group, id: id, machine: machine) {
                openLinked(key, item: item)
            } else if !openConversationByID(id, group: group, item: item, machine: machine, manager: manager, elsewhere: elsewhere) {
                return nil
            }
            return .opened
        case .todo(let id):
            guard TodosLogic.isOnTodosHub(sessionGroup: group, hubGroup: hub?.group) else { return nil }
            #if os(iOS)
            // To-dos split (#24893): the to-do on its own side, a task on Tasks and a personal one on Personal To-dos
            if TodosSplit.openTodo(id, model: self) {
                closeLinkSheet()
                return .opened
            }
            #endif
            return .sheet(.todo(id))
        case .knowledgeEntry(let kind, let id):
            guard hubLevel else { return nil }
            return .sheet(.knowledge(KBEntry(kind: kind, id: id, name: id, relevance: 0)))
        case .machine(let id), .machineTerminal(let id):
            return .sheet(.machine(MachineRef(group: group, id: id)))
        case .extensionPage(let ext, let ui, let state):
            return openExtension(ExtensionSystemLink(owner: ext, ui: ui, group: group, state: state)) ? .opened : nil
        case .agents:
            selectedTab = .chats
        #if os(iOS)
        case .machines:
            showShellPage(.machines)
        case .persona, .newConversation, .inbox, .inboxItem, .inboxHistory, .todos, .todosCalendar, .knowledge, .settings:
            guard hubLevel else { return nil }
            openHubLevel(page)
        #else
        // visionOS has no shell pages (docs/apple/vision.md, "Shell"): these links open as web pages, as before #9993.
        case .machines, .newConversation, .todos, .knowledge:
            return nil
        case .persona, .inbox, .inboxItem, .inboxHistory, .settings:
            guard hubLevel else { return nil }
            openHubLevel(page)
        #endif
        }
        closeLinkSheet()
        return .opened
    }

    private func openHubLevel(_ page: HubPage) {
        switch page {
        case .persona:
            if let main = assistantMain { openAssistantConversation(main) } else { selectedTab = .assistant }
        #if os(iOS)
        case .newConversation:
            openNewAssistant()
        #endif
        case .inbox:
            selectedTab = .mail
        case .inboxItem(let id, let manager):
            selectedTab = .mail
            inboxToOpen = InboxOpenRequest(id: id, manager: manager)
        case .inboxHistory(let focus):
            openInboxHistory(focus: focus)
        #if os(iOS)
        case .todos, .todosCalendar:
            if !TodosSplit.isOn(in: self) {
                showShellPage(.todos)
            } else if page == .todosCalendar {
                TodosSurfaceRequest.shared.openCalendar { showShellPage(.todos) }
            } else {
                // A plain /todos link opens Tasks, where the work that needs the owner is.
                TodosSurfaceRequest.shared.open(.core) { showShellPage(.todos) }
            }
        case .knowledge:
            showShellPage(.knowledge)
        #endif
        case .settings(let tab, let item):
            openSettings(tab: tab, item: item)
        default:
            break
        }
    }

    /// Settings at a web tab (web/src/views/settings/nav.ts) and its item: the page the app has for it, else Settings.
    private func openSettings(tab: String?, item: String?) {
        if tab == "extensions", let id = item {
            openExtensionSettings(id)
            return
        }
        if tab == "connectors", item == HubPageLink.sentSettings {
            openSentRecords()
            return
        }
        let pages: [SettingsPage] = switch tab ?? "" {
        case "persona": [.assistant]
        case "avatar": [.persona]
        case "models": [.models]
        case "agents": [.agents]
        case "appearance": [.appearance]
        case "channels": [.channels] + (item.map { [.channel($0)] } ?? [])
        case "connectors": item.map { [.connector($0)] } ?? []
        case "sources": [.inboxSources]
        case "extensions": [.plugins]
        case "notifications": [.notifications]
        case "devices": [.devices]
        case "hub": [.hub]
        case "knowledge": [.knowledgeSelection]
        default: []
        }
        settingsPath = NavigationPath(pages)
        showSettings()
    }
}

/// The Inbox's History tab asked for (#22964: a link to `/notifications` or `/inbox?view=history`, which was the
/// Notifications page): the Inbox shows it, landing on `focus`'s record when one is named, and clears the request.
struct InboxHistoryRequest: Equatable {
    var focus: String?
    var token = UUID() // asked twice, shown twice
}

/// An Inbox item a link asked to open (`/inbox/<id>`): opened once it is found (`InboxStore.openLinkedItem`).
struct InboxOpenRequest: Equatable {
    var id: String
    var manager: String?
    var token = UUID() // the same item linked twice opens again
}
