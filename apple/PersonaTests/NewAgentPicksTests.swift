import Foundation
import Testing
@testable import Persona
import PersonaWire

/// What a New Agent start sends after each way of picking: every case of spec/fixtures/new-agent/picks.json, which the
/// web's form runs too (`web/src/views/NewAgent.picks.test.tsx`), and what only the phone's separate rows can pick.
@MainActor struct NewAgentPicksTests {
    private struct Fixture: Decodable {
        let machine: String
        /// The engine its starts open in, where a case names no other.
        let host: String
        let launchers: [Launcher]
        let models: [String: LauncherModels]
        let tiers: [AgentPreset]
        let cases: [Case]
        let choices: [Choices]
        let switches: Switches

        func launcher(_ name: String) -> Launcher? { launchers.first { $0.name == name } }
    }

    /// The modes to pick on a launcher besides Use Launcher's, and what each says it does.
    private struct Choices: Decodable {
        /// The mode's own words, the launcher's own approval, or edits with its own approval of commands.
        enum Says: String, Decodable { case mode, own, ownCommands = "own_commands" }
        let launcher: String
        let says: [String: Says]
    }

    /// What each launcher starts in with nothing picked and after each pick, whatever was picked for the one before it.
    private struct Switches: Decodable {
        struct Start: Decodable, Equatable {
            var permissionMode, shownMode: String
            enum CodingKeys: String, CodingKey { case permissionMode = "permission_mode", shownMode = "shown_mode" }
        }
        struct Pick: Decodable {
            let mode, preset: String?
            let start: Start
            enum CodingKeys: String, CodingKey { case mode, preset }
            init(from decoder: Decoder) throws {
                let c = try decoder.container(keyedBy: CodingKeys.self)
                mode = try c.decodeIfPresent(String.self, forKey: .mode)
                preset = try c.decodeIfPresent(String.self, forKey: .preset)
                start = try Start(from: decoder)
            }
        }
        struct Entry: Decodable { let launcher: String; let start: Start; let picks: [Pick] }
        let follow: ModelBinding
        /// The launchers that share one pick: Claude Code's.
        let shared: [String]
        let launchers: [Entry]
    }

    private struct Case: Decodable {
        struct Remembered: Decodable { let mode: String; let launcher: String; let effort: String? }
        let name: String
        let follow: ModelBinding?
        /// The `default` of the computer's launchers; none: an older hub's answer.
        let computerDefault: LauncherDefault?
        let remembered: Remembered
        let recents: [RecentSetup]
        let host: String?
        let steps: [Step]
        let expected: Sent
        enum CodingKeys: String, CodingKey {
            case name, follow, remembered, recents, host, steps, expected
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
        /// The native Codex speed; nil: none.
        var serviceTier: String?
        var permissionMode: String
        /// The mode the form says the start runs in; "": the launcher's own.
        var shownMode: String
        /// One its launcher can't run, which holds the start; the rest is then the start after Use Launcher's is picked instead.
        var refusedMode: String?
        /// The row marked, a mode or "" for Use Launcher's; nil: nothing to pick, the mode is said in words alone.
        var marked: String?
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
            case launcher, model, effort, preset, serviceTier = "service_tier"
            case permissionMode = "permission_mode", rememberedMode = "remembered_mode", shownModel = "shown_model"
            case shownMode = "shown_mode", refusedMode = "refused_mode", marked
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
        let host: String
        var picks = NewAgentPicks()

        init(_ fixture: Fixture, follow: LauncherDefault?, host: String? = nil) {
            self.fixture = fixture
            self.follow = follow
            self.host = host ?? fixture.host
        }

        init(_ fixture: Fixture, _ c: Case) {
            self.init(fixture, follow: LauncherDefault.followed(c.computerDefault, saysNone: false, purpose: c.follow), host: c.host)
            picks.rememberedMode = c.remembered.mode
            if follow == nil {
                picks.rememberedEffort = c.remembered.effort ?? ""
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
            NewAgentRun(picks: picks, entry: fixture.launcher(runs), choice: choice, configured: follow?.permissionMode, host: host, takesSpeed: true)
        }
        /// The default row's words, as the form works them out: with the default picked again.
        var defaultRow: String? {
            var form = self
            form.pick(launcher: "")
            return follow?.label(form.run(nil).permission)
        }

        mutating func pick(launcher next: String) {
            picks.pick(launcher: next, on: fixture.launcher(next.isEmpty ? followed : next), from: run(nil).entry)
        }

        mutating func pick(preset name: String) throws {
            let preset = try #require(fixture.tiers.first { $0.name == name })
            picks.pick(preset: preset, on: fixture.launcher(preset.launcher), from: run(nil).entry)
        }

        mutating func take(_ step: Step, recents: [RecentSetup]) throws {
            switch step.pick {
            case "preset": try pick(preset: step.value ?? "")
            case "mode":
                // The web's `default` row is Use Launcher's here, but on Claude Code.
                let rows = run.modes.map(\.id)
                picks.pick(mode: step.value.flatMap { rows.contains($0) ? $0 : nil } ?? "", for: run.entry)
            case "effort": picks.pick(effort: step.value ?? "", for: run.entry)
            case "speed":
                // The web's Standard is Use Launcher's here: neither is sent.
                let speed = step.value == SessionSpeed.standard ? "" : step.value ?? ""
                #expect(speed.isEmpty || run.speeds.contains { $0.id == speed }, "\(speed) is there to pick")
                picks.pick(speed: speed, on: try #require(run.speedTarget))
            case "follow": pick(launcher: "")
            case "model":
                pick(launcher: step.launcher ?? "")
                picks.pick(model: step.model ?? "")
            case "recent":
                let setup = recents[step.index ?? 0]
                picks.pick(card: try #require(RecentSetupCard(setup: setup, online: true).fill))
                picks.model = setup.model
            default: Issue.record("unknown pick \(step.pick)")
            }
            picks.settle(efforts: run.efforts.map(\.id), for: run.entry)
            picks.settle(speedOn: run.speedTarget)
        }

        func sent(_ c: Case) -> Sent {
            let words = [choice.title, choice.detail ?? ""].joined(separator: " ").lowercased()
            let left = picks.preset?.effort.flatMap { $0 == run.effort ? nil : [$0] }
            return Sent(launcher: run.launcher, model: choice.sent ?? "", effort: run.effort ?? "",
                        serviceTier: c.expected.serviceTier == nil && run.speed == nil ? nil : run.speed?.tier ?? "",
                        permissionMode: run.permission.sends ?? "", shownMode: run.permission.runs, refusedMode: c.expected.refusedMode,
                        marked: c.expected.refusedMode ?? marked, preset: picks.preset?.name ?? "", rememberedMode: run.remembersMode ?? c.remembered.mode,
                        shownModel: words.contains(c.expected.shownModel) ? c.expected.shownModel : words,
                        leftOut: left, shownDefault: c.expected.shownDefault == nil ? nil : named)
        }

        /// As the form marks it: with no row to pick there is none.
        var marked: String? { run.modes.isEmpty && run.permission.refused == nil ? nil : run.permission.row }

        /// What the default runs, in the mode a start on it gets here.
        private var named: Sent.Default {
            var form = self
            form.pick(launcher: "")
            return .init(launcher: followed, model: follow?.model ?? "", effort: follow?.effort ?? "", permissionMode: form.run(nil).permission.runs)
        }
    }

    @Test func everyFixtureCase() throws {
        let fixture = try Self.fixture()
        #expect(fixture.cases.count > 95)
        for c in fixture.cases {
            var form = Form(fixture, c)
            for step in c.steps { try form.take(step, recents: c.recents) }
            // A mode the launcher can't run holds the start until one is chosen, which its own row doesn't.
            #expect(form.run.permission.refused == c.expected.refusedMode, "\(c.name)")
            #expect(form.marked == c.expected.marked, "\(c.name)")
            // Use Launcher's says what picking it gets: the start as it is while it is the one marked.
            if c.expected.marked == "" {
                let words = StartModes.words(c.expected.shownMode)
                let names = c.computerDefault?.permissionMode?.isEmpty == false ? String(localized: "Model Configuration: \(words)") : String(localized: "Use Launcher's (\(words))")
                #expect(form.run.followWords == (c.expected.shownMode.isEmpty ? words : names), "\(c.name)")
            }
            if let refused = form.run.permission.refused {
                #expect(form.run.modeNote.isEmpty && form.run.permission.row == refused && !form.run.modes.contains { $0.id == refused }, "\(c.name)")
                form.picks.pick(mode: refused, for: form.run.entry)
                #expect(form.run.permission.refused == refused && form.run.permission.sends == nil, "\(c.name)")
                form.picks.pick(mode: "", for: form.run.entry)
                #expect(form.run.permission.refused == nil, "\(c.name)")
            }
            #expect(form.sent(c) == c.expected, "\(c.name)")
            Self.says(form.run, c.expected.shownMode, "\(c.name)")
            if let preset = form.picks.preset, preset.permissionMode?.isEmpty == false || !c.expected.shownMode.isEmpty {
                #expect(form.run.presetLine?.hasSuffix(" · \(StartModes.words(c.expected.shownMode))") == true, "\(c.name)")
            }
        }
    }

    /// The Permission Mode row and the line under it name the mode the start runs in, or the launcher's own approval, which is
    /// never Ask First: whatever is marked is a row there, or the row is text alone.
    private static func says(_ run: NewAgentRun, _ mode: String, _ about: Comment) {
        let own = SessionModes.listedOption("default").detail, row = run.permission.row
        #expect(run.permission.words == StartModes.words(mode), about)
        #expect(row.isEmpty || run.modes.contains { $0.id == row }, about)
        if mode.isEmpty {
            // Said under a picked mode the command says nothing of, too (`StartModes.modes`).
            #expect(run.modeNote == own || run.modeNote.contains("approval settings") || StartModes.isClaudeCode(run.entry), about)
        } else {
            #expect(row == mode || run.modeNote.contains(StartModes.words(mode)), about)
        }
    }

    /// What there is to pick on each launcher, and that a row says what the line under it does once it is picked.
    @Test func everyChoiceSaysWhatItDoes() throws {
        let fixture = try Self.fixture()
        for c in fixture.choices {
            var form = Form(fixture, follow: LauncherDefault.followed(nil, saysNone: false, purpose: fixture.switches.follow))
            form.pick(launcher: c.launcher)
            #expect(Set(form.run.modes.map(\.id)) == Set(c.says.keys), "\(c.launcher)")
            for option in form.run.modes {
                let about: Comment = "\(c.launcher) \(option.id)"
                let own = [SessionModes.mode(option.id)?.detail, SessionModes.listedOption(option.id).detail]
                switch c.says[option.id] {
                case .own: #expect(option.detail == SessionModes.listedOption("default").detail, about)
                case .ownCommands: #expect(option.detail != SessionModes.listedOption("default").detail && !own.contains(option.detail), about)
                case .mode, nil: #expect(own.contains(option.detail), about)
                }
                form.picks.pick(mode: option.id, for: form.run.entry)
                #expect(form.marked == option.id && form.run.modeNote == option.detail, about)
            }
        }
    }

    /// Every two launchers of the fixture's computer, one after the other: each starts in what was picked for it, whatever was
    /// picked for the other, and back on the first one its own pick is there. Only Claude Code's launchers share one.
    @Test func everySwitch() throws {
        let fixture = try Self.fixture(), switches = fixture.switches
        #expect(Set(switches.launchers.map { fixture.launcher($0.launcher)?.agent }) == Set(fixture.launchers.map(\.agent)))
        func start(_ form: Form) -> Switches.Start { .init(permissionMode: form.run.permission.sends ?? "", shownMode: form.run.permission.runs) }
        func take(_ pick: Switches.Pick, on form: inout Form) throws {
            if let preset = pick.preset { try form.pick(preset: preset) } else { form.picks.pick(mode: pick.mode ?? "", for: form.run.entry) }
        }
        for from in switches.launchers {
            for to in switches.launchers where to.launcher != from.launcher {
                let both = switches.shared.contains(from.launcher) && switches.shared.contains(to.launcher)
                for pick in from.picks {
                    let about: Comment = "\(from.launcher) \(pick.preset ?? pick.mode ?? "") → \(to.launcher)"
                    var form = Form(fixture, follow: LauncherDefault.followed(nil, saysNone: false, purpose: switches.follow))
                    form.pick(launcher: from.launcher)
                    #expect(start(form) == from.start, about)
                    try take(pick, on: &form)
                    #expect(start(form) == pick.start, about)
                    form.pick(launcher: to.launcher)
                    #expect(start(form) == (both ? pick.start : to.start), about)
                    for own in to.picks {
                        var after = form
                        try take(own, on: &after)
                        #expect(start(after) == own.start, about)
                        after.pick(launcher: from.launcher)
                        #expect(start(after) == (both ? own.start : pick.start), about)
                    }
                }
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
            guard let mode = c.expected.shownDefault?.permissionMode else { continue }
            if let refused = form.run.permission.refused {
                // The default that runs the same launcher would be held back too, and says so.
                if form.runs == form.followed { #expect(form.defaultRow?.hasSuffix(" · \(form.run.permission.words)") == true && form.run.permission.words.contains(StartModes.words(refused)), "\(c.name)") }
                form.picks.pick(mode: "", for: form.run.entry)
            }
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
    private static func permission(_ picks: NewAgentPicks, on entry: Launcher, configured: String? = nil, host: String = "herdr") -> StartPermission {
        NewAgentRun(picks: picks, entry: entry, configured: configured, host: host).permission
    }

    /// What it sends, the mode it is held to and the one refused.
    private static func gets(_ p: StartPermission) -> [String?] { [p.sends, p.runs, p.refused] }

    /// A model picked while following the default is sent; the default picked again clears it.
    @Test func theDefaultPickedAgainClearsAModelPickedOverIt() {
        var picks = NewAgentPicks()
        picks.pick(model: "haiku")
        #expect(picks.launcher.isEmpty && picks.model == "haiku")
        picks.pick(launcher: "", on: Self.claude, from: Self.claude)
        #expect(picks == NewAgentPicks())
    }

    /// The row of the launcher already picked is not an edit: the preset keeps its mode.
    @Test func theSameLauncherKeepsThePreset() {
        var picks = NewAgentPicks()
        picks.rememberedMode = "bypassPermissions"
        picks.pick(preset: Self.planOnly, on: Self.claude, from: Self.claude)
        picks.pick(launcher: "cc", on: Self.claude, from: Self.claude)
        #expect(picks.preset == Self.planOnly && Self.permission(picks, on: Self.claude).sends == "plan")
    }

    /// An effort picked by hand is a row of its own here: another model leaves it (the model's list settles it).
    @Test func anEffortByHandOutlivesTheModel() {
        var picks = NewAgentPicks()
        picks.pick(effort: "max", for: Self.claude)
        picks.pick(model: "haiku")
        #expect(picks.effort(for: Self.claude) == "max")
    }

    /// An effort is the launcher's it was picked for, as a mode is: no other launcher that takes the same one starts with it,
    /// the computer remembers Claude Code's alone, and one the model doesn't take is dropped for that launcher only.
    @Test func anEffortPickedForOneLauncherNeverReachesAnother() {
        let kiro = Launcher(name: "kiro", agent: "claude"), agy = Launcher(name: "agy", agent: "agy", source: "agy")
        var picks = NewAgentPicks()
        picks.rememberedEffort = "low"
        picks.pick(effort: "high", for: agy)
        #expect(picks.effort(for: agy) == "high" && picks.effort(for: Self.grok).isEmpty && picks.effort(for: Self.claude) == "low")
        picks.pick(effort: "max", for: Self.claude)
        #expect(picks.effort(for: kiro) == "max" && picks.effort(for: agy) == "high" && picks.rememberedEffort == "max")
        #expect(NewAgentRun(picks: picks, entry: agy).remembersEffort == nil && NewAgentRun(picks: picks, entry: kiro).remembersEffort == "max")
        picks.settle(efforts: ["low"], for: agy)
        #expect(picks.effort(for: agy).isEmpty && picks.effort(for: Self.claude) == "max")
        // A preset takes the one of its own launcher alone.
        picks.pick(effort: "high", for: agy)
        picks.pick(preset: AgentPreset(name: "a", launcher: "agy", effort: "low"), on: agy, from: Self.claude)
        picks.pick(launcher: "cc", on: Self.claude, from: agy)
        #expect(picks.effort(for: Self.claude) == "max" && picks.rememberedEffort == "max" && picks.effort(for: agy).isEmpty)
    }

    /// A Codex card after a preset leaves the computer's Claude Code mode, and nothing of the preset.
    @Test func aCodexCardLeavesNothingOfThePreset() throws {
        var picks = NewAgentPicks()
        picks.rememberedMode = "acceptEdits"
        picks.pick(preset: Self.planOnly, on: Self.claude, from: Self.claude)
        let setup = RecentSetup(machine: "mac", cwd: "/code/app", launcher: "codex", model: "", agentType: "codex", mode: "", effort: "", at: "")
        picks.pick(card: try #require(RecentSetupCard(setup: setup, online: true).fill))
        #expect(picks.preset == nil && picks.effort(for: Self.claude).isEmpty && Self.permission(picks, on: Self.codex).picked == nil)
        picks.pick(launcher: "cc", on: Self.claude, from: Self.codex)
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
        picks.rememberedMode = "plan"
        #expect(Self.gets(Self.permission(picks, on: Self.traex)) == none)
    }

    /// What a terminal start is held to is what its command says (terminal-modes.json, which the node's own tests build): a
    /// mode that adds nothing leaves it to the approval set on that computer, which may ask or allow everything. So only a
    /// start that asks under both is called Ask First.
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
            // Nothing picked: Allow Everything is named where it is known to start in that, and nothing is sent.
            let allows = ["agy-cli", "agy-old", "cursor", "cc-set"].contains(entry.name)
            let unpicked = Self.permission(NewAgentPicks(), on: entry)
            #expect(Self.gets(unpicked) == [nil, allows ? "bypassPermissions" : "", nil] && unpicked.picked == nil, "\(entry.name)")
            #expect(unpicked.row.isEmpty, "\(entry.name)")
            #expect(StartModes.modes(for: entry).contains { $0.id == "default" } == held, "\(entry.name)")
            // A preset asks for it by name. Pi takes no mode.
            let asked = StartModes.permission("default", asked: true, for: entry)
            #expect(asked.words == StartModes.words(held ? "default" : "") && asked.row == (held ? "default" : ""), "\(entry.name)")
            #expect(asked.sends == (agent == "pi" ? nil : "default") && asked.refused == nil, "\(entry.name)")
            // By hand it is a pick on Claude Code alone.
            var byHand = NewAgentPicks()
            byHand.pick(mode: held ? "default" : "", for: entry)
            #expect(Self.permission(byHand, on: entry) == (held ? asked : unpicked), "\(entry.name)")
        }
        #expect(StartModes.modes(for: Launcher(name: "pi", agent: "pi", source: "zshrc")).isEmpty)
    }

    /// A Cursor whose computer lists no modes for it starts in its own approval whatever is sent: nothing is offered or
    /// promised, also where its driver or its default names a mode, and one a preset asks for holds the start.
    @Test func aCursorThatListsNoModesPromisesNone() {
        let cursor = Launcher(name: "cursor", agent: "cursor", source: "zshrc", defaultPermissionMode: "bypassPermissions")
        for configured in [nil, "plan", "acceptEdits", "bypassPermissions"] {
            let run = NewAgentRun(picks: NewAgentPicks(), entry: cursor, configured: configured)
            #expect(Self.gets(run.permission) == [nil, "", nil] && run.modes.isEmpty, "\(configured ?? "-")")
            #expect(run.modeNote == SessionModes.listedOption("default").detail, "\(configured ?? "-")")
        }
        #expect(Self.gets(StartModes.permission("plan", asked: true, for: cursor)) == [nil, "", "plan"])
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
                #expect(NewAgentRun(picks: byHand, entry: entry).modeNote == option.detail, "\(entry.name) \(option.id)")
            }
        }
        var cursor = try #require(try Self.fixture().launchers.first { $0.name == "cursor" })
        cursor.source = "cursor-acp"
        #expect(Self.gets(StartModes.permission("acceptEdits", asked: true, for: cursor)) == ["acceptEdits", "acceptEdits", nil])
        #expect(StartModes.detail("acceptEdits", for: cursor) != own && StartModes.detail("bypassPermissions", for: cursor) == switched)
    }

    /// One rule: only a pick is sent, or a mode Model Configuration names that a wider one set there meanwhile could replace.
    /// Use Launcher's by hand is none picked, whatever that then gets.
    @Test func onlyAPickIsSentOrWhatKeepsAStartFromGoingWider() {
        let modes = ["default", "acceptEdits", "plan", "bypassPermissions"], all = "bypassPermissions"
        func launcher(_ agent: String, _ starts: String?) -> Launcher {
            Launcher(name: agent, agent: agent, source: "zshrc", permissionModes: modes, defaultPermissionMode: starts)
        }
        // Cursor as its hub sets it, and an older hub's answer, which doesn't say.
        for entry in [launcher("cursor", "default"), launcher("cursor", all), launcher("cursor", nil), launcher("agy", all), launcher("agy", nil), Self.grok] {
            let about = "\(entry.name) \(entry.defaultPermissionMode ?? "-")"
            let unpicked = Self.permission(NewAgentPicks(), on: entry, configured: all)
            #expect(Self.gets(unpicked) == [nil, all, nil] && unpicked.picked == nil && unpicked.row.isEmpty, "\(about)")
            for before in ["", all, "auto"] {
                var picks = NewAgentPicks()
                if before == "auto" { picks.pick(preset: AgentPreset(name: "p", launcher: entry.name, permissionMode: before), on: entry, from: entry) }
                else if !before.isEmpty { picks.pick(mode: before, for: entry) }
                picks.pick(mode: "", for: entry)
                #expect(Self.permission(picks, on: entry, configured: all) == unpicked, "\(about) \(before)")
            }
            // Only a preset that names it asks for the launcher's own approval in place of that one.
            var preset = NewAgentPicks()
            preset.pick(preset: AgentPreset(name: "p", launcher: entry.name, permissionMode: "default"), on: entry, from: entry)
            #expect(Self.gets(Self.permission(preset, on: entry, configured: all)) == ["default", "", nil], "\(about)")
        }
        // Less than Allow Everything in Model Configuration is said and sent, by hand or by default.
        for entry in [Self.codex, Self.claude, launcher("agy", all)] {
            #expect(Self.gets(Self.permission(NewAgentPicks(), on: entry, configured: "plan")) == ["plan", "plan", nil], "\(entry.name)")
        }
        // What the computer starts it in is no such answer: a project, or a setting changed meanwhile, can make it a wider one.
        for starts in ["default", "acceptEdits", "plan"] {
            for entry in [launcher("cursor", starts), Launcher(name: "cc", agent: "claude", defaultPermissionMode: starts)] {
                #expect(Self.gets(Self.permission(NewAgentPicks(), on: entry)) == [nil, "", nil], "\(entry.name) \(starts)")
            }
        }
        for entry in [Self.codex, Self.grok, Self.traex] { #expect(Self.gets(Self.permission(NewAgentPicks(), on: entry)) == [nil, "", nil], "\(entry.name)") }
    }

    /// What Model Configuration names is neither said nor sent where the launcher isn't known to run it: an Antigravity whose
    /// companion has just connected lists no modes yet, and may start in Allow Everything for Auto.
    @Test func aConfiguredModeCountsOnlyWhereTheLauncherIsKnownToRunIt() {
        let all = "bypassPermissions"
        func agy(_ source: String, _ modes: [String]?) -> Launcher {
            Launcher(name: "agy", agent: "agy", source: source, permissionModes: modes, defaultPermissionMode: all)
        }
        for mode in ["auto", "plan", all] {
            for entry in [agy("agy", nil), agy("zshrc", nil), Launcher(name: "future-agent", agent: "future-agent", source: "zshrc")] {
                let run = NewAgentRun(picks: NewAgentPicks(), entry: entry, configured: mode, host: "herdr")
                #expect(Self.gets(run.permission) == [nil, "", nil] && run.followWords == StartModes.words(""), "\(entry.name) \(mode)")
            }
            #expect(Self.gets(Self.permission(NewAgentPicks(), on: agy("agy", ["default", "plan", "auto", all]), configured: mode)) == [mode == all ? nil : mode, mode, nil], "\(mode)")
        }
    }

    /// Use Launcher's names the mode picking it gets and whose that is, also while another is picked; not where a preset asks for
    /// the launcher's own approval in place of it.
    @Test func useLaunchersSaysWhatItGets() {
        let all = "bypassPermissions", said = String(localized: "Model Configuration: \(StartModes.words(all))")
        for entry in [Self.claude, Self.grok] {
            var picks = NewAgentPicks()
            #expect(NewAgentRun(picks: picks, entry: entry, configured: all).followWords == said, "\(entry.name)")
            picks.pick(mode: all, for: entry)
            #expect(NewAgentRun(picks: picks, entry: entry, configured: all).followWords == said, "\(entry.name)")
            #expect(NewAgentRun(picks: picks, entry: entry).followWords == StartModes.words(""), "\(entry.name)")
        }
        var own = NewAgentPicks()
        own.pick(preset: AgentPreset(name: "p", launcher: "grok", permissionMode: "default"), on: Self.grok, from: Self.grok)
        #expect(NewAgentRun(picks: own, entry: Self.grok, configured: all).followWords == StartModes.words(""))
        // The row marked, picked again, changes nothing, whichever it is.
        for mode in ["default", "plan", all, "auto"] {
            for entry in [Self.claude, Self.codex, Self.grok] {
                var picks = NewAgentPicks()
                picks.pick(preset: AgentPreset(name: "p", launcher: entry.name, permissionMode: mode), on: entry, from: entry)
                let before = Self.permission(picks, on: entry, configured: all)
                picks.pick(mode: before.row, for: entry)
                #expect(Self.permission(picks, on: entry, configured: all) == before, "\(entry.name) \(mode)")
            }
        }
        let set = Launcher(name: "cc-set", agent: "claude", defaultPermissionMode: all)
        #expect(NewAgentRun(picks: NewAgentPicks(), entry: set).followWords == String(localized: "Use Launcher's (\(StartModes.words(all)))"))
    }

    /// Every two launchers of the fixture's computer that aren't both Claude Code: each mode one offers, and Use Launcher's,
    /// picked there and never on the other.
    private static func pairs() throws -> [(from: Launcher, to: Launcher, mode: String)] {
        let all = try fixture().launchers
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
            picks.pick(launcher: from.name, on: from, from: Self.claude)
            // Another mode first, for Use Launcher's by hand to replace.
            picks.pick(mode: "bypassPermissions", for: from)
            picks.pick(mode: mode, for: from)
            let picked = Self.permission(picks, on: from, configured: "plan")
            picks.pick(launcher: to.name, on: to, from: from)
            #expect(Self.permission(picks, on: to, configured: "plan") == untouched, "\(about)")
            for own in StartModes.modes(for: to).map(\.id) {
                var both = picks, alone = NewAgentPicks()
                both.pick(mode: own, for: to)
                alone.pick(mode: own, for: to)
                #expect(Self.permission(both, on: to) == Self.permission(alone, on: to), "\(about) \(own)")
                both.pick(launcher: from.name, on: from, from: to)
                #expect(Self.permission(both, on: from, configured: "plan") == picked, "\(about) \(own)")
            }
        }
    }

    /// Antigravity's own command in a herdr pane starts in Allow Everything, which the form names; its companion, which runs it
    /// anywhere else, asks as it is set to on the computer, and is sent nothing in its place.
    @Test func antigravityAllowsEverythingOnlyInItsTerminal() {
        let all = "bypassPermissions"
        func agy(_ source: String?) -> Launcher {
            Launcher(name: "agy", agent: "agy", source: source, permissionModes: ["default", "plan", all], defaultPermissionMode: all)
        }
        func gets(_ mode: String, _ source: String?, _ host: String?) -> [String?] {
            Self.gets(StartModes.permission(mode, asked: false, host: host, for: agy(source)))
        }
        for source in ["zshrc", "path", "builtin"] {
            for host in ["herdr", "herdr-core"] {
                #expect(gets("", source, host) == [nil, all, nil], "\(source) \(host)")
            }
        }
        for (source, host) in [("agy", "herdr"), ("zshrc", "orca"), ("path", "paseo"), ("zshrc", ""), ("zshrc", nil), (nil, "herdr")] as [(String?, String?)] {
            #expect(gets("", source, host) == [nil, "", nil] && gets("plan", source, host) == ["plan", "plan", nil], "\(source ?? "-") \(host ?? "-")")
        }
    }

    /// Nor through the computer: it remembers Claude Code's mode alone, so after a start of any other launcher, a new form there
    /// opens as it did before, and Claude Code's remembered mode goes to no other launcher.
    @Test func theComputerRemembersClaudeCodesModeAlone() throws {
        for (from, to, mode) in try Self.pairs() {
            for saved in ["", "acceptEdits"] {
                let about = "\(from.name) \(mode) → \(to.name), \(saved)"
                var picks = NewAgentPicks()
                picks.rememberedMode = saved
                picks.pick(mode: "bypassPermissions", for: from)
                picks.pick(mode: mode, for: from)
                let remembers = NewAgentRun(picks: picks, entry: from, configured: "plan").remembersMode
                #expect((remembers != nil) == from.isClaude, "\(about)")
                // The form opened again on that computer.
                var again = NewAgentPicks()
                again.rememberedMode = remembers ?? saved
                let opened = Self.permission(again, on: to, configured: "plan")
                #expect(opened.picked == (to.isClaude && !saved.isEmpty ? saved : nil), "\(about)")
                #expect(opened == Self.permission(to.isClaude ? again : NewAgentPicks(), on: to, configured: "plan"), "\(about)")
            }
        }
    }

    /// Use Launcher's instead of a mode it can't run is none picked: what then runs is said, and nothing is sent. The mode
    /// remembered for the computer stays.
    @Test func theLaunchersOwnInsteadOfARefusedMode() {
        let all = "bypassPermissions"
        for (entry, refused, runs) in [(Self.grok, "plan", all), (Self.codex, "auto", all), (Self.claude, "dontAsk", all), (Self.traex, "plan", "")] {
            var picks = NewAgentPicks()
            picks.rememberedMode = "acceptEdits"
            picks.pick(preset: AgentPreset(name: "p", launcher: entry.name, permissionMode: refused), on: entry, from: entry)
            #expect(Self.gets(Self.permission(picks, on: entry, configured: all)) == [nil, "", refused], "\(entry.name)")
            var byHand = picks
            picks.pick(mode: "", for: entry)
            let own = Self.permission(picks, on: entry, configured: all)
            #expect(own.refused == nil && own.sends == nil && own.runs == runs, "\(entry.name)")
            #expect(own.row.isEmpty && picks.preset != nil && picks.rememberedMode == "acceptEdits", "\(entry.name)")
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
        picks.pick(preset: Self.planOnly, on: Self.claude, from: Self.claude)
        #expect(holds(picks, on: Self.claude) == nil)
        picks.pick(preset: AgentPreset(name: "g", launcher: "grok", permissionMode: "plan"), on: Self.grok, from: Self.claude)
        #expect(holds(picks, on: Self.grok) == .presetModeRefused)
        picks.pick(preset: AgentPreset(name: "a", launcher: "grok", permissionMode: "bypassPermissions"), on: Self.grok, from: Self.grok)
        #expect(holds(picks, on: Self.grok) == nil)
    }

    /// Every start says its permission, a Codex's too, which has no field for one: the mode a preset picked is there with Use
    /// Launcher's to replace it; else there is nothing to pick, and the footer says whose the mode is.
    @Test func aCodexSaysThePermissionItStartsIn() {
        func rows(_ picks: NewAgentPicks, _ configured: String?) -> [String] {
            NewAgentRun(picks: picks, entry: Self.codex, configured: configured).modes.map(\.id)
        }
        let own = SessionModes.listedOption("default").detail, all = "bypassPermissions"
        var picks = NewAgentPicks()
        #expect(rows(picks, nil).isEmpty && NewAgentRun(picks: picks, entry: Self.codex).modeNote == own)
        #expect(rows(picks, "acceptEdits").isEmpty && NewAgentRun(picks: picks, entry: Self.codex, configured: "acceptEdits").modeNote == own)
        #expect(rows(picks, all).isEmpty && NewAgentRun(picks: picks, entry: Self.codex, configured: all).modeNote
            == String(localized: "Starts in \(StartModes.words(all)), as Model Configuration says."))
        // whose setting it is, too: the computer's own names another source
        let set = Launcher(name: "cc-set", agent: "claude", defaultPermissionMode: all)
        #expect(NewAgentRun(picks: picks, entry: set).modeNote == String(localized: "Starts in \(StartModes.words(all)), as this computer is set."))
        #expect(NewAgentRun(picks: picks, entry: set, configured: "plan").modeNote == String(localized: "Starts in \(StartModes.words("plan")), as Model Configuration says."))
        picks.pick(preset: AgentPreset(name: "p", launcher: "codex", permissionMode: "plan"), on: Self.codex, from: Self.codex)
        #expect(Self.gets(Self.permission(picks, on: Self.codex, configured: all)) == ["plan", "plan", nil] && rows(picks, all) == ["plan"])
        picks.pick(mode: "", for: Self.codex)
        #expect(Self.gets(Self.permission(picks, on: Self.codex, configured: all)) == [nil, all, nil] && rows(picks, all).isEmpty)
        #expect(Self.gets(Self.permission(picks, on: Self.codex)) == [nil, "", nil])
        picks.pick(preset: AgentPreset(name: "p", launcher: "codex", permissionMode: "auto"), on: Self.codex, from: Self.codex)
        #expect(Self.gets(Self.permission(picks, on: Self.codex)) == [nil, "", "auto"] && rows(picks, nil).isEmpty)
    }

    /// As on the web: a workspace of another engine starts with no speed picked.
    @Test func aSpeedIsForTheEngineItWasPickedOn() throws {
        let list = try JSONDecoder().decode(LauncherModels.self, from: Data(#"{"agent":"codex","supports_start_service_tier":true,"models":[{"id":"gpt","name":"GPT","default":true,"service_tiers":[{"id":"priority","name":"Fast"}]}]}"#.utf8))
        let choice = LauncherModelChoice(list: list, picked: "", configured: "", presetDefault: false, startLauncher: Self.codex)
        func run(_ picks: NewAgentPicks, _ host: String) -> NewAgentRun {
            NewAgentRun(picks: picks, entry: Self.codex, choice: choice, host: host, takesSpeed: true)
        }
        var picks = NewAgentPicks()
        picks.pick(speed: "fast", on: try #require(run(picks, "herdr").speedTarget))
        #expect(run(picks, "herdr").speed?.tier == "priority" && run(picks, "orca").speed == nil)
        picks.settle(speedOn: run(picks, "orca").speedTarget)
        #expect(run(picks, "herdr").speed == nil)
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
