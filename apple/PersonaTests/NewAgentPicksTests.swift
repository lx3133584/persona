import Foundation
import Testing
@testable import Persona
import PersonaWire

/// What a New Agent start sends after each way of picking: every case of spec/fixtures/new-agent/picks.json, which the
/// web's form runs too (`web/src/views/NewAgent.picks.test.tsx`), and what only the phone's separate rows can pick.
@MainActor struct NewAgentPicksTests {
    private struct Fixture: Decodable {
        let machine: String
        let launchers: [Launcher]
        let models: [String: LauncherModels]
        let tiers: [AgentPreset]
        let cases: [Case]
    }

    private struct Case: Decodable {
        struct Remembered: Decodable { let mode: String; let launcher: String; let effort: String? }
        /// What only iOS says: the mode the start runs in and the one the default row names, and a preset's its launcher can't
        /// run, with what Use Launcher's then sends; and the mode remembered, where the web keeps Antigravity's as Claude Code's.
        struct Phone: Decodable {
            let shownMode: String
            let defaultMode, refusedMode, sendsOwn, rememberedMode: String?
            enum CodingKeys: String, CodingKey {
                case shownMode = "shown_mode", defaultMode = "default_mode", refusedMode = "refused_mode", sendsOwn = "sends_own"
                case rememberedMode = "remembered_mode"
            }
        }
        let name: String
        let follow: ModelBinding?
        /// The `default` of the computer's launchers; none: an older hub's answer.
        let computerDefault: LauncherDefault?
        let remembered: Remembered
        let recents: [RecentSetup]
        let steps: [Step]
        let expected: Sent
        let ios: Phone?
        enum CodingKeys: String, CodingKey {
            case name, follow, remembered, recents, steps, expected, ios
            case computerDefault = "computer_default"
        }
    }

    private struct Step: Decodable {
        let pick: String
        var value: String?
        var launcher: String?
        var model: String?
        var index: Int?
    }

    private struct Sent: Decodable, Equatable {
        var launcher: String
        var model: String
        var effort: String
        var permissionMode: String
        var preset: String
        var rememberedMode: String
        var shownModel: String
        /// The preset's fields the form says are left out; nil: none.
        var leftOut: [String]?
        /// What the default row names; nil: the case doesn't say.
        var shownDefault: Default?

        struct Default: Decodable, Equatable {
            var launcher, model, effort, permissionMode: String
            enum CodingKeys: String, CodingKey { case launcher, model, effort, permissionMode = "permission_mode" }
        }

        enum CodingKeys: String, CodingKey {
            case launcher, model, effort, preset
            case permissionMode = "permission_mode", rememberedMode = "remembered_mode", shownModel = "shown_model"
            case leftOut = "left_out", shownDefault = "shown_default"
        }
    }

    private static func fixture() throws -> Fixture { try read("picks.json") }

    private static func read<T: Decodable>(_ name: String) throws -> T {
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().appending(path: "spec/fixtures/new-agent/\(name)")
        return try JSONDecoder().decode(T.self, from: Data(contentsOf: url))
    }

    /// The form's picks with the launchers and model lists of the fixture's computer.
    private struct Form {
        let fixture: Fixture
        let follow: LauncherDefault?
        var picks = NewAgentPicks()

        init(_ fixture: Fixture, _ c: Case) {
            self.fixture = fixture
            follow = LauncherDefault.followed(c.computerDefault, saysNone: false, purpose: c.follow)
            picks.mode = c.remembered.mode
            if follow == nil {
                picks.effort = c.remembered.effort ?? ""
                picks.launcher = LauncherChoices.initial(saved: c.remembered.launcher, in: fixture.launchers)
            }
            picks.model = picks.openingModel(c.recents, machine: fixture.machine)
        }

        var followed: String { follow?.launcher ?? "" }
        var runs: String { picks.launcher.isEmpty ? followed : picks.launcher }
        var choice: LauncherModelChoice {
            LauncherModelChoice(list: fixture.models[runs] ?? LauncherModels(agent: "claude", models: []), picked: picks.model,
                                configured: runs == followed ? follow?.model ?? "" : "", presetDefault: picks.preset != nil,
                                startLauncher: run(nil).entry)
        }
        var run: NewAgentRun { run(choice) }
        private func run(_ choice: LauncherModelChoice?) -> NewAgentRun {
            NewAgentRun(picks: picks, entry: fixture.launchers.first { $0.name == runs }, choice: choice, configured: follow?.permissionMode)
        }
        /// The default row's words, as the form works them out: with the default picked again.
        var defaultRow: String? {
            var form = self
            form.picks.pick(launcher: "")
            return follow?.label(form.run(nil).permission)
        }

        mutating func take(_ step: Step, recents: [RecentSetup]) throws {
            switch step.pick {
            case "preset":
                let preset = try #require(fixture.tiers.first { $0.name == step.value })
                picks.pick(preset: preset, on: fixture.launchers.first { $0.name == preset.launcher })
            case "mode":
                // The web's `default` row is Use Launcher's here, but on Claude Code.
                let rows = StartModes.modes(for: run.entry).map(\.id)
                picks.pick(mode: step.value.flatMap { rows.contains($0) ? $0 : nil } ?? "", for: run.entry)
            case "effort": picks.pick(effort: step.value ?? "", scoped: run.scopesEffort)
            case "follow": picks.pick(launcher: "")
            case "model":
                picks.pick(launcher: step.launcher ?? "")
                picks.pick(model: step.model ?? "")
            case "recent":
                let setup = recents[step.index ?? 0]
                picks.pick(card: try #require(RecentSetupCard(setup: setup, online: true).fill))
                picks.model = setup.model
            default: Issue.record("unknown pick \(step.pick)")
            }
        }

        func sent(_ c: Case) -> Sent {
            let words = [choice.title, choice.detail ?? ""].joined(separator: " ").lowercased()
            let left = picks.preset?.effort.flatMap { $0 == run.effort ? nil : [$0] }
            return Sent(launcher: picks.launcher, model: choice.sent ?? "", effort: run.effort ?? "",
                        permissionMode: run.permission.sends ?? "", preset: picks.preset?.name ?? "",
                        rememberedMode: run.remembers ?? c.remembered.mode,
                        shownModel: words.contains(c.expected.shownModel) ? c.expected.shownModel : words,
                        leftOut: left, shownDefault: c.expected.shownDefault == nil ? nil : named)
        }

        private var named: Sent.Default {
            .init(launcher: followed, model: follow?.model ?? "", effort: follow?.effort ?? "", permissionMode: follow?.permissionMode ?? "")
        }
    }

    @Test func everyFixtureCase() throws {
        let fixture = try Self.fixture()
        #expect(fixture.cases.count > 45)
        for c in fixture.cases {
            var form = Form(fixture, c)
            for step in c.steps { try form.take(step, recents: c.recents) }
            var expected = c.expected
            // Use Launcher's by hand: asked for by name here, sent as no mode by the web.
            if c.ios?.refusedMode == nil, let own = c.ios?.sendsOwn { expected.permissionMode = own }
            if let remembered = c.ios?.rememberedMode { expected.rememberedMode = remembered }
            #expect(form.sent(c) == expected, "\(c.name)")
            // A mode the launcher can't run holds the start until one is chosen, which its own row doesn't; the web sends none of it.
            #expect(form.run.permission.refused == c.ios?.refusedMode, "\(c.name)")
            if let refused = form.run.permission.refused {
                form.picks.pick(mode: refused, for: form.run.entry)
                #expect(form.run.permission.refused == refused && form.run.permission.sends == nil, "\(c.name)")
                form.picks.pick(mode: "", for: form.run.entry)
                #expect(form.run.permission.refused == nil && (form.run.permission.sends ?? "") == c.ios?.sendsOwn ?? "", "\(c.name)")
            }
            if let runs = c.ios?.shownMode { #expect(form.run.permission.runs == runs, "\(c.name)") }
            if form.picks.preset?.permissionMode?.isEmpty == false {
                let mode = StartModes.words(c.ios?.shownMode ?? c.expected.permissionMode)
                #expect(form.run.presetLine?.hasSuffix(" · \(mode)") == true, "\(c.name)")
            }
        }
    }

    /// The default row names all that runs with nothing picked, by one computer's answer.
    @Test func theDefaultRowNamesTheModelAndItsEffort() throws {
        let fixture = try Self.fixture()
        for c in fixture.cases {
            guard let shown = c.computerDefault ?? c.follow.map({ LauncherDefault(provider: $0.provider, model: $0.model, effort: $0.effort) }) else { continue }
            var form = Form(fixture, c)
            for step in c.steps { try form.take(step, recents: c.recents) }
            let mode = c.ios?.defaultMode ?? c.expected.shownDefault?.permissionMode
            guard let mode else { continue }
            let words = [shown.launcher, shown.model, shown.effort.flatMap { SessionModes.effortLabel($0) }, SessionModes.modeLabel(mode)]
            let row = words.compactMap { $0?.isEmpty == false ? $0 : nil }.joined(separator: " · ")
            #expect(form.defaultRow?.hasSuffix(row) == true, "\(c.name)")
        }
    }

    /// `default` null says nothing is known to run there, unlike an older hub's answer without it; one that names a launcher
    /// keeps the roles Model Settings has for it.
    @Test func aNullDefaultIsNotModelSettings() throws {
        let settings = ModelBinding(provider: "launcher.cc", model: "opus", effort: "max")
        func answer(_ json: String) throws -> LauncherDefault? {
            let r = try JSONDecoder().decode(APIClient.LaunchersResponse.self, from: Data(json.utf8))
            return LauncherDefault.followed(r.default, saysNone: r.saysNoDefault, purpose: settings)
        }
        #expect(try answer(#"{"launchers":[]}"#)?.launcher == "cc")
        #expect(try answer(#"{"launchers":[],"default":null}"#) == LauncherDefault())
        #expect(try answer(#"{"launchers":[],"default":{"provider":"fast","model":"","effort":""}}"#)?.launcher == "fast")
        #expect(LauncherDefault.followed(nil, saysNone: true, purpose: nil) == nil)
        // The hub still gives its permission mode to a start on another launcher that sends none.
        let allows = ModelBinding(provider: "launcher.cc", permissionMode: "bypassPermissions")
        #expect(LauncherDefault.followed(nil, saysNone: true, purpose: allows) == LauncherDefault(permissionMode: "bypassPermissions"))
    }

    // MARK: Only on the phone, whose launcher, model, effort and mode are rows of their own

    private static let claude = Launcher(name: "cc", agent: "claude")
    private static let codex = Launcher(name: "codex", agent: "codex")
    private static let grok = Launcher(name: "grok", agent: "grok", source: "paseo", permissionModes: ["default", "bypassPermissions"])
    private static let traex = Launcher(name: "traex", agent: "traex", source: "zshrc")
    private static let planOnly = AgentPreset(name: "plan-only", launcher: "cc", model: "opus", effort: "high", permissionMode: "plan")

    /// The permission a start on a launcher gets with these picks.
    private static func permission(_ picks: NewAgentPicks, on entry: Launcher, configured: String? = nil) -> StartPermission {
        NewAgentRun(picks: picks, entry: entry, configured: configured).permission
    }

    /// What it sends, the mode it is held to and the one refused.
    private static func gets(_ p: StartPermission) -> [String?] { [p.sends, p.runs, p.refused] }

    /// A model picked while following the default is sent; the default picked again clears it.
    @Test func theDefaultPickedAgainClearsAModelPickedOverIt() {
        var picks = NewAgentPicks()
        picks.pick(model: "haiku")
        #expect(picks.launcher.isEmpty && picks.model == "haiku")
        picks.pick(launcher: "")
        #expect(picks == NewAgentPicks())
    }

    /// The row of the launcher already picked is not an edit: the preset keeps its mode.
    @Test func theSameLauncherKeepsThePreset() {
        var picks = NewAgentPicks()
        picks.mode = "bypassPermissions"
        picks.pick(preset: Self.planOnly, on: Self.claude)
        picks.pick(launcher: "cc")
        #expect(picks.preset == Self.planOnly && Self.permission(picks, on: Self.claude).sends == "plan")
    }

    /// An effort picked by hand is a row of its own here: another model leaves it (the model's list settles it).
    @Test func anEffortByHandOutlivesTheModel() {
        var picks = NewAgentPicks()
        picks.pick(effort: "max", scoped: false)
        picks.pick(model: "haiku")
        #expect(picks.effort == "max")
    }

    /// A Codex card after a preset leaves the computer's Claude Code mode, and nothing of the preset.
    @Test func aCodexCardLeavesNothingOfThePreset() throws {
        var picks = NewAgentPicks()
        picks.mode = "acceptEdits"
        picks.pick(preset: Self.planOnly, on: Self.claude)
        let setup = RecentSetup(machine: "mac", cwd: "/code/app", launcher: "codex", model: "", agentType: "codex", mode: "", effort: "", at: "")
        picks.pick(card: try #require(RecentSetupCard(setup: setup, online: true).fill))
        #expect(picks.preset == nil && picks.effort.isEmpty && Self.permission(picks, on: Self.codex).sends == nil)
        picks.pick(launcher: "cc")
        #expect(Self.permission(picks, on: Self.claude).sends == "acceptEdits")
    }

    /// The Codex App has no start modes, and a terminal Codex only two: any other would run in its own unsaid. `default` is
    /// Ask First on Claude Code, and elsewhere the launcher's own, sent where it takes the name.
    @Test func aLauncherRunsOnlyTheModesItHas() {
        let app = Launcher(name: "codex-app", agent: "codex", source: "codex_app")
        let agy = Launcher(name: "agy", agent: "agy", source: "agy", permissionModes: ["default", "acceptEdits", "plan", "bypassPermissions"])
        let own: [String?] = ["default", "", nil], none: [String?] = [nil, "", nil]
        func on(_ entry: Launcher, _ mode: String) -> [String?] { Self.gets(StartModes.permission(mode, asked: true, for: entry)) }
        func runs(_ mode: String) -> [String?] { [mode, mode, nil] }
        func refused(_ mode: String) -> [String?] { [nil, "", mode] }
        #expect(on(Self.codex, "plan") == runs("plan") && on(Self.codex, "bypassPermissions") == runs("bypassPermissions"))
        #expect(on(Self.codex, "acceptEdits") == refused("acceptEdits") && on(app, "plan") == refused("plan"))
        #expect(on(Self.codex, "default") == own && on(app, "default") == own && on(Self.grok, "default") == own)
        #expect(on(Self.claude, "default") == runs("default") && on(agy, "default") == own && on(agy, "auto") == refused("auto"))
        #expect(on(Self.traex, "default") == none && StartModes.modes(for: agy).map(\.id) == ["acceptEdits", "plan", "bypassPermissions"])
        // Only a preset asks for it: a mode remembered for the computer that the launcher doesn't take is left out, and holds nothing.
        var picks = NewAgentPicks()
        picks.mode = "plan"
        #expect(Self.gets(Self.permission(picks, on: Self.traex)) == none)
    }

    /// What a terminal start is held to is what its command says (terminal-modes.json, which the node's own tests build): a
    /// mode that adds nothing leaves it to the approval set on that computer, which may ask or allow everything. So only a
    /// start that asks under both is called Ask First, from a preset or by hand.
    @Test func askFirstIsOnlyWhereTheStartHoldsIt() throws {
        struct Terminals: Decodable { let agents: [String: [String: String]] }
        var agents = try (Self.read("terminal-modes.json") as Terminals).agents
        #expect(agents.keys.sorted() == ["agy", "cursor", "pi"])
        agents["claude"] = ["default": "--permission-mode default"] // node/modes.go, `modeFlags`
        for entry in try Self.fixture().launchers {
            guard let agent = entry.agent, let says = agents[agent]?["default"] else { continue }
            let asks = ["ask", "always-proceed"].map { setting in says.isEmpty ? setting == "ask" : says.hasSuffix(" default") }
            let held = !asks.contains(false)
            #expect(held == (agent == "claude"), "\(entry.name)")
            var byHand = NewAgentPicks()
            let row = StartModes.modes(for: entry).contains { $0.id == "default" }
            byHand.pick(mode: row ? "default" : "", for: entry)
            for permission in [StartModes.permission("default", asked: true, for: entry), Self.permission(byHand, on: entry)] {
                #expect(permission.words == StartModes.words(held ? "default" : ""), "\(entry.name)")
                #expect(permission.row == (held ? "default" : "") && permission.refused == nil, "\(entry.name)")
                // Asked for by name: with none sent the computer starts it in Allow Everything. Pi takes no mode.
                #expect(permission.sends == (agent == "pi" ? nil : "default"), "\(entry.name)")
            }
            #expect(row == held, "\(entry.name)")
            // Nothing picked: what the computer starts it in, never the launcher's own instead.
            let allows = agent == "agy" || agent == "cursor" && entry.defaultPermissionMode != "acceptEdits"
            let unpicked = Self.permission(NewAgentPicks(), on: entry)
            #expect(unpicked.sends == nil && unpicked.runs == (allows ? "bypassPermissions" : "") && unpicked.row == unpicked.runs, "\(entry.name)")
        }
        #expect(StartModes.modes(for: Launcher(name: "pi", agent: "pi", source: "zshrc")).map(\.id) == ["bypassPermissions"])
    }

    /// Every mode a terminal Antigravity or Cursor offers, against its command (terminal-modes.json): one it says nothing of is
    /// sent, and called no more than the launcher's own approval; none is said to be switched back in the chat. The same modes
    /// from Cursor's own runtime are as that runtime holds them.
    @Test func aTerminalPromisesOnlyWhatItsCommandSays() throws {
        struct Terminals: Decodable { let agents: [String: [String: String]] }
        let agents = try (Self.read("terminal-modes.json") as Terminals).agents
        let own = SessionModes.listedOption("default").detail, switched = SessionModes.listedOption("bypassPermissions").detail
        for entry in try Self.fixture().launchers where entry.agent == "agy" || entry.agent == "cursor" {
            for option in StartModes.modes(for: entry) {
                let said = try #require(agents[entry.agent ?? ""]?[option.id]), silent = said.isEmpty
                var byHand = NewAgentPicks()
                byHand.pick(mode: option.id, for: entry)
                for permission in [StartModes.permission(option.id, asked: true, for: entry), Self.permission(byHand, on: entry)] {
                    #expect(Self.gets(permission) == [option.id, silent ? "" : option.id, nil], "\(entry.name) \(option.id)")
                    #expect(permission.row == option.id, "\(entry.name) \(option.id)")
                }
                #expect((option.detail == own) == silent && option.detail != switched, "\(entry.name) \(option.id)")
            }
        }
        var cursor = try #require(try Self.fixture().launchers.first { $0.name == "cursor" })
        cursor.source = "cursor-acp"
        #expect(Self.gets(StartModes.permission("acceptEdits", asked: true, for: cursor)) == ["acceptEdits", "acceptEdits", nil])
        #expect(StartModes.detail("acceptEdits", for: cursor) != own && StartModes.detail("bypassPermissions", for: cursor) == switched)
    }

    /// One rule: with nothing picked no mode is sent, and Use Launcher's, picked, is asked for by name wherever the launcher takes
    /// it, whatever its computer says it starts in: by hand, from a preset, and instead of a mode it can't run.
    @Test func useLaunchersIsAskedForByNameOncePicked() {
        let modes = ["default", "acceptEdits", "plan", "bypassPermissions"], all = "bypassPermissions"
        func launcher(_ agent: String, _ starts: String?) -> Launcher {
            Launcher(name: agent, agent: agent, source: "zshrc", permissionModes: modes, defaultPermissionMode: starts)
        }
        // Cursor as its hub sets it, and an older hub's answer, which doesn't say.
        for entry in [launcher("cursor", "default"), launcher("cursor", all), launcher("cursor", nil), launcher("agy", all), launcher("agy", nil), Self.grok] {
            let about = "\(entry.name) \(entry.defaultPermissionMode ?? "-")"
            let unpicked = Self.permission(NewAgentPicks(), on: entry, configured: all)
            #expect(Self.gets(unpicked) == [nil, all, nil], "\(about)")
            // That mode is the one marked, so Use Launcher's is there to pick.
            #expect(unpicked.row == all, "\(about)")
            for before in ["", all, "auto"] {
                var picks = NewAgentPicks()
                if before == "auto" { picks.pick(preset: AgentPreset(name: "p", launcher: entry.name, permissionMode: before), on: entry) }
                else if !before.isEmpty { picks.pick(mode: before, for: entry) }
                picks.pick(mode: "", for: entry)
                #expect(Self.gets(Self.permission(picks, on: entry, configured: all)) == ["default", "", nil], "\(about) \(before)")
                #expect(Self.permission(picks, on: entry, configured: all).row.isEmpty, "\(about) \(before)")
            }
            var preset = NewAgentPicks()
            preset.pick(preset: AgentPreset(name: "p", launcher: entry.name, permissionMode: "default"), on: entry)
            #expect(Self.gets(Self.permission(preset, on: entry, configured: all)) == ["default", "", nil], "\(about)")
        }
        // An older hub doesn't say it, but those two still start in Allow Everything with none sent.
        #expect(Self.gets(Self.permission(NewAgentPicks(), on: launcher("agy", nil))) == [nil, all, nil])
        // Claude Code has no name for it, and an agent the computer knows no modes of is refused with any.
        for entry in [Self.claude, Launcher(name: "future-agent", agent: "future-agent", source: "zshrc")] {
            var picks = NewAgentPicks()
            picks.pick(mode: "plan", for: entry)
            picks.pick(mode: "", for: entry)
            #expect(Self.permission(picks, on: entry).sends == nil, "\(entry.name)")
        }
    }

    /// Every two launchers of the fixture's computer that aren't both Claude Code, the login shell's Antigravity that lists no
    /// modes and a Paseo Codex included: each mode one offers, and Use Launcher's, picked there and never on the other.
    private static func pairs() throws -> [(from: Launcher, to: Launcher, mode: String)] {
        let paseoCodex = Launcher(name: "codex-paseo", agent: "codex", source: "paseo", permissionModes: ["default", "plan", "bypassPermissions"])
        let all = try fixture().launchers + [paseoCodex]
        #expect(Set(all.map(\.agent)) == ["claude", "codex", "grok", "agy", "cursor", "pi"])
        return all.flatMap { from in
            all.filter { $0.name != from.name && !($0.isClaude && from.isClaude) }.flatMap { to in
                (StartModes.modes(for: from).map(\.id) + [""]).map { (from, to, $0) }
            }
        }
    }

    /// A mode is the launcher's it was picked for. On the same sheet another launcher starts as if nothing had been picked, or
    /// in what was picked for it, and back on the first one its own pick is there.
    @Test func aModePickedForOneLauncherNeverReachesAnother() throws {
        for (from, to, mode) in try Self.pairs() {
            let about = "\(from.name) \(mode) → \(to.name)", untouched = Self.permission(NewAgentPicks(), on: to, configured: "plan")
            var picks = NewAgentPicks()
            picks.pick(launcher: from.name)
            // Another mode first: Use Launcher's by hand is a pick of its own then.
            picks.pick(mode: "bypassPermissions", for: from)
            picks.pick(mode: mode, for: from)
            let picked = Self.permission(picks, on: from, configured: "plan")
            picks.pick(launcher: to.name)
            #expect(Self.permission(picks, on: to, configured: "plan") == untouched, "\(about)")
            for own in StartModes.modes(for: to).map(\.id) {
                var both = picks, alone = NewAgentPicks()
                both.pick(mode: own, for: to)
                alone.pick(mode: own, for: to)
                #expect(Self.permission(both, on: to) == Self.permission(alone, on: to), "\(about) \(own)")
                both.pick(launcher: from.name)
                #expect(Self.permission(both, on: from, configured: "plan") == picked, "\(about) \(own)")
            }
        }
    }

    /// Nor through the computer: it remembers Claude Code's mode alone, so after a start of any other launcher, a new form there
    /// opens as it did before, and Claude Code's remembered mode goes to no other launcher.
    @Test func theComputerRemembersClaudeCodesModeAlone() throws {
        for (from, to, mode) in try Self.pairs() {
            for saved in ["", "acceptEdits"] {
                let about = "\(from.name) \(mode) → \(to.name), \(saved)"
                var picks = NewAgentPicks()
                picks.mode = saved
                picks.pick(mode: "bypassPermissions", for: from)
                picks.pick(mode: mode, for: from)
                let remembers = NewAgentRun(picks: picks, entry: from, configured: "plan").remembers
                #expect((remembers != nil) == from.isClaude, "\(about)")
                // The form opened again on that computer.
                var again = NewAgentPicks()
                again.mode = remembers ?? saved
                let opened = Self.permission(again, on: to, configured: "plan")
                #expect(opened.sends == (to.isClaude && !saved.isEmpty ? saved : nil), "\(about)")
                #expect(opened == Self.permission(to.isClaude ? again : NewAgentPicks(), on: to, configured: "plan"), "\(about)")
            }
        }
    }

    /// Instead of a mode it can't run, the launcher's own is asked for by name, so Model Configuration's doesn't run in its
    /// place; where it has no such name, what then runs is said. The mode remembered for the computer stays.
    @Test func theLaunchersOwnInsteadOfARefusedMode() {
        let all = "bypassPermissions"
        for (entry, refused, sends, runs) in [
            (Self.grok, "plan", "default", ""), (Self.codex, "auto", "default", ""), (Self.claude, "dontAsk", nil, all), (Self.traex, "plan", nil, ""),
        ] {
            var picks = NewAgentPicks()
            picks.mode = "acceptEdits"
            picks.pick(preset: AgentPreset(name: "p", launcher: entry.name, permissionMode: refused), on: entry)
            #expect(Self.gets(Self.permission(picks, on: entry, configured: all)) == [nil, "", refused], "\(entry.name)")
            var byHand = picks
            picks.pick(mode: "", for: entry)
            let own = Self.permission(picks, on: entry, configured: all)
            #expect(own.refused == nil && own.sends == sends && own.runs == runs, "\(entry.name)")
            #expect(own.row.isEmpty && picks.preset != nil && picks.mode == "acceptEdits", "\(entry.name)")
            guard entry == Self.grok else { continue }
            byHand.pick(mode: all, for: entry)
            #expect(Self.gets(Self.permission(byHand, on: entry)) == [all, all, nil])
        }
    }

    /// While its worktree is made the form stays open: `start()` asks this again before it sends (`NewChatCheckTests`). Picks
    /// that now ask for a mode the launcher can't run hold it back; the same ones, or others that run, go.
    @Test func aStartIsHeldByThePicksAsTheyAreWhenItSends() {
        func holds(_ picks: NewAgentPicks, on entry: Launcher) -> NewAgentStart.BlockerKind? {
            NewAgentStart.startBlocker(.init(
                hasMachine: true, machineOnline: true, hasPreset: false, hasMachinesShown: true, hasOnlineMachine: true, defaultsLoaded: true,
                loading: false, starting: false, presetModeRefused: Self.permission(picks, on: entry).refused, cwd: "/code/app",
                desktopScratch: false, launcher: picks.launcher, unifiedModels: true, hasLaunchers: true, codexNeedsMessage: false))?.kind
        }
        var picks = NewAgentPicks()
        picks.pick(preset: Self.planOnly, on: Self.claude)
        #expect(holds(picks, on: Self.claude) == nil)
        picks.pick(preset: AgentPreset(name: "g", launcher: "grok", permissionMode: "plan"), on: Self.grok)
        #expect(holds(picks, on: Self.grok) == .presetModeRefused)
        picks.pick(preset: AgentPreset(name: "a", launcher: "grok", permissionMode: "bypassPermissions"), on: Self.grok)
        #expect(holds(picks, on: Self.grok) == nil)
    }

    /// An older hub's presets name no mode; the row that lists a preset says the mode it starts in there.
    @Test func thePresetSaysItsMode() throws {
        let old = try JSONDecoder().decode(AgentPreset.self, from: Data(#"{"name":"a","launcher":"cc"}"#.utf8))
        #expect(old.permissionMode == nil && old.runs(on: Self.claude) == "cc")
        #expect(Self.planOnly.runs(on: Self.claude).hasSuffix(" · \(StartModes.words("plan"))"))
        let own = AgentPreset(name: "o", launcher: "codex", permissionMode: "default")
        #expect(own.runs(on: Self.codex) == "codex · \(StartModes.words(""))")
        #expect(Self.planOnly.runs(on: Self.traex).contains(StartModes.words("plan") + " ("))
    }
}
