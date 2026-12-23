import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { listedModeOption } from "./session-actions";
import {
  isClaudeCode, modeRows, moveLauncher, NO_MODES, permissionNote, permissionWords, pickedPermission, pickMode, pickPresetMode,
  rememberedMode, startPermission, withClaudeMode, withoutPresetModes, type StartLauncher,
} from "./start-permission";
import { t } from "../i18n";
import type { Launcher } from "./types";

// What New agent's form shows after each pick runs over spec/fixtures/new-agent/picks.json (views/NewAgent.picks.test.tsx);
// here is what no step of it can reach.
const launcher = (entry: Launcher, agent = entry.agent ?? "claude"): StartLauncher => ({ name: entry.name, agent, entry });
const claude = launcher({ name: "cc", agent: "claude" });
const codex = launcher({ name: "codex", agent: "codex" });
const grok = launcher({ name: "grok", agent: "grok", source: "paseo", permission_modes: ["default", "bypassPermissions"] });
const agy = launcher({ name: "agy", agent: "agy", source: "agy", permission_modes: ["default", "acceptEdits", "plan", "bypassPermissions"] });
const cursor = launcher({ name: "cursor", agent: "cursor", source: "zshrc", permission_modes: ["default", "acceptEdits", "plan", "bypassPermissions"] });
const oldCursor = launcher({ name: "cursor", agent: "cursor", source: "zshrc", default_permission_mode: "bypassPermissions" });
const traex = launcher({ name: "traex", agent: "traex", source: "zshrc" });
const ALL = "bypassPermissions";

describe("the permission a start gets", () => {
  it("sends only a mode the launcher runs, and holds a preset's it can't", () => {
    const app = launcher({ name: "codex-app", agent: "codex", source: "codex_app" });
    const asked = (l: StartLauncher, mode: string) => {
      const { sends, runs, refused } = startPermission(l, mode, true);
      return [sends, runs, refused];
    };
    for (const mode of ["plan", ALL]) expect(asked(codex, mode)).toEqual([mode, mode, undefined]);
    expect(asked(codex, "acceptEdits")).toEqual([undefined, "", "acceptEdits"]);
    expect(asked(app, "plan")).toEqual([undefined, "", "plan"]);
    for (const l of [codex, app, grok, agy]) expect(asked(l, "default"), l.name).toEqual(["default", "", undefined]);
    expect(asked(claude, "default")).toEqual(["default", "default", undefined]);
    expect(asked(traex, "default")).toEqual([undefined, "", undefined]);
    // Only a preset asks for it: one remembered that the launcher doesn't take is left out, and holds nothing.
    expect(startPermission(traex, "plan", false)).toEqual({ runs: "", row: "" });
  });

  it("calls a terminal start no more than its command says (terminal-modes.json)", () => {
    const { agents } = JSON.parse(readFileSync(new URL("../../../spec/fixtures/new-agent/terminal-modes.json", import.meta.url), "utf8")) as { agents: Record<string, Record<string, string>> };
    const own = listedModeOption("default").detail;
    for (const [agent, says] of Object.entries(agents)) {
      const l = launcher({ name: agent, agent, source: "zshrc", permission_modes: agent === "pi" ? undefined : Object.keys(says) });
      for (const [mode, flag] of Object.entries(says)) {
        const p = startPermission(l, mode, true);
        if (agent === "pi") {
          expect(p.sends, mode).toBeUndefined();
          expect(modeRows(l, p).filter((m) => m.id && !m.refused)).toEqual([]);
        } else {
          expect([p.sends, p.runs], `${agent} ${mode}`).toEqual([mode, flag ? mode : ""]);
          expect(p.row, `${agent} ${mode}`).toBe(mode === "default" ? "" : mode);
          // One the command says nothing of can be picked, and is said to be up to the launcher.
          expect(permissionNote(l, p) === own, `${agent} ${mode}`).toBe(!flag);
        }
      }
    }
  });

  it("with none picked names the mode Model settings gives it, and sends that only where a wider one could take its place", () => {
    for (const l of [claude, codex, grok, agy]) {
      const p = startPermission(l, "", false, ALL);
      expect([p.sends, p.runs, p.picked], l.name).toEqual([undefined, ALL, undefined]);
      expect(permissionNote(l, p), l.name).toContain(permissionWords(p));
    }
    for (const l of [claude, codex, agy]) expect(startPermission(l, "", false, "plan"), l.name).toMatchObject({ sends: "plan", runs: "plan" });
    // Codex has no equal of Auto-Edit: it starts as it is set to, which may allow everything.
    expect(startPermission(codex, "", false, "acceptEdits")).toEqual({ runs: "", row: "" });
    // An Antigravity without Auto is started in Full access for it.
    expect(startPermission(agy, "", false, "auto")).toEqual({ inherited: true, runs: ALL, row: "" });
  });

  it("neither names nor sends one Model settings names that the launcher isn't known to run", () => {
    // Its companion has just connected: Auto may start it in Full access.
    const fresh = launcher({ name: "agy", agent: "agy", source: "agy", default_permission_mode: ALL });
    const terminal: StartLauncher = { ...launcher({ name: "agy", agent: "agy", source: "zshrc", default_permission_mode: ALL }), host: "herdr" };
    const opencode: StartLauncher = { name: "opencode", agent: "opencode" };
    for (const mode of ["auto", "plan", ALL]) {
      for (const l of [fresh, terminal, opencode]) expect(startPermission(l, "", false, mode), `${l.agent} ${l.entry?.source} ${mode}`).toEqual({ runs: "", row: "" });
      const ready = launcher({ ...fresh.entry!, permission_modes: ["default", "plan", "auto", ALL] });
      expect(startPermission(ready, "", false, mode), mode).toEqual({ sends: mode === ALL ? undefined : mode, inherited: true, runs: mode, row: "" });
    }
  });

  it("takes Launcher default by hand as none picked, whatever that then gets", () => {
    const terminal: StartLauncher = { ...launcher({ ...agy.entry!, source: "zshrc" }), host: "herdr" };
    const set = launcher({ ...cursor.entry!, default_permission_mode: ALL });
    for (const l of [claude, codex, grok, agy, terminal, cursor, set, traex]) {
      for (const configured of ["", "plan", "auto", ALL]) {
        const unpicked = pickedPermission(NO_MODES, l, configured);
        for (const before of [pickMode(NO_MODES, l, ALL), pickPresetMode(NO_MODES, l, l, "plan"), pickPresetMode(NO_MODES, l, l, "dontAsk")]) {
          const after = pickMode(before, l, "");
          expect(pickedPermission(after, l, configured), `${l.name} ${configured}`).toEqual(unpicked);
          expect(modeRows(l, pickedPermission(after, l, configured), configured)).toEqual(modeRows(l, unpicked, configured));
        }
      }
    }
    // Only a preset that names it asks for the launcher's own approval in place of Model settings'.
    expect(pickedPermission(pickPresetMode(NO_MODES, grok, grok, "default"), grok, ALL)).toEqual({ sends: "default", picked: "default", runs: "", row: "" });
  });

  it("sends none with none picked, whatever it was told the launcher starts in, and names that only where it is Full access", () => {
    const set = (l: StartLauncher, mode: string) => launcher({ ...l.entry!, default_permission_mode: mode });
    for (const l of [claude, codex, grok, cursor, traex, launcher({ name: "pi", agent: "pi", source: "zshrc" }), launcher({ name: "omp", agent: "omp", source: "paseo" })]) {
      expect(startPermission(l, "", false), l.name).toEqual({ runs: "", row: "" });
      // A project, or the setting changed meanwhile, can start it in a wider one.
      for (const mode of ["default", "plan", "acceptEdits"]) expect(startPermission(set(l, mode), "", false), `${l.name} ${mode}`).toEqual({ runs: "", row: "" });
    }
    for (const l of [claude, grok, cursor]) {
      const p = startPermission(set(l, ALL), "", false);
      expect([p.sends, p.runs], l.name).toEqual([undefined, ALL]);
    }
  });

  it("names Antigravity's Full access only where it is sure to open in a terminal: its companion asks as it is set to there", () => {
    const at = (source: string | undefined, host?: string): StartLauncher => ({ ...launcher({ ...agy.entry!, source, default_permission_mode: ALL }), host });
    for (const source of ["zshrc", "path", "builtin"]) {
      for (const engine of ["herdr", "herdr-core"]) {
        expect(startPermission(at(source, engine), "", false), `${source} ${engine}`).toEqual({ runs: ALL, row: "" });
      }
    }
    for (const l of [at("agy", "herdr"), at("zshrc", "orca"), at("path", "paseo"), at("zshrc"), at("zshrc", ""), at(undefined, "herdr")]) {
      expect(startPermission(l, "", false), `${l.entry?.source} ${l.host}`).toEqual({ runs: "", row: "" });
      expect(startPermission(l, "plan", false).sends).toBe("plan");
    }
  });

  it("promises nothing of a Cursor whose computer lists no modes, which starts it in its own approval whatever is sent", () => {
    for (const configured of ["", "plan", ALL]) {
      const p = startPermission(oldCursor, "", false, configured);
      expect(p).toEqual({ runs: "", row: "" });
      expect(modeRows(oldCursor, p, configured)).toEqual([]);
      expect(permissionNote(oldCursor, p)).toBe(listedModeOption("default").detail);
    }
    expect(startPermission(oldCursor, "plan", true)).toEqual({ runs: "", refused: "plan", row: "plan" });
  });

  it("says of a choice what the line under it says", () => {
    const own = listedModeOption("default").detail;
    const edits = (l: StartLauncher) => modeRows(l, startPermission(l, "acceptEdits", false)).find((m) => m.id === "acceptEdits")?.detail;
    expect(edits(cursor)).toBe(own);
    expect(edits(agy)).toBe(t("newagent.accept_edits_own_commands"));
    for (const l of [claude, agy, cursor]) expect(permissionNote(l, startPermission(l, "acceptEdits", false)), l.name).toBe(edits(l));
  });

  it("changes nothing when the choice marked is picked again", () => {
    for (const l of [claude, codex, grok, agy, cursor]) {
      for (const mode of ["", "default", "plan", ALL, "dontAsk"]) {
        for (const picks of [pickMode(NO_MODES, l, mode), pickPresetMode(NO_MODES, l, l, mode)]) {
          expect(pickMode(picks, l, pickedPermission(picks, l).row), `${l.name} ${mode}`).toBe(picks);
        }
      }
    }
  });

  it("names the marked choice by the start it is, not by what Model settings has come to say", () => {
    // One on its way, whose worktree is being made, goes with the mode it was started with.
    const going = startPermission(agy, "", false, "acceptEdits");
    expect(modeRows(agy, going, "plan").find((m) => m.id === "")?.title).toBe(t("newagent.follow_configured_mode", { mode: permissionWords(going) }));
  });

  it("offers a Codex only the mode a preset picked, and Launcher default", () => {
    const ids = (configured: string, picks = NO_MODES) => modeRows(codex, pickedPermission(picks, codex, configured), configured).map((m) => m.id);
    for (const configured of ["", "acceptEdits", "plan", ALL]) expect(ids(configured)).toEqual([]);
    expect(ids("", pickPresetMode(NO_MODES, codex, codex, "plan"))).toEqual(["", "plan"]);
    expect(ids("", pickPresetMode(NO_MODES, codex, codex, "auto"))).toEqual(["auto", ""]);
  });

  it("names the mode Launcher default stands for, and whose it is", () => {
    const title = (l: StartLauncher, configured = "", mode = "") => modeRows(l, startPermission(l, mode, mode !== "", configured), configured).find((m) => m.id === "")?.title;
    const full = t("newagent.follow_launcher_mode", { mode: permissionWords({ runs: ALL, row: "" }) });
    const says = (mode: string) => t("newagent.follow_configured_mode", { mode: permissionWords({ runs: mode, row: "" }) });
    expect(title(launcher({ name: "yolo", agent: "grok", source: "paseo", permission_modes: [ALL], default_permission_mode: ALL }))).toBe(full);
    expect(title(agy)).toBe(t("newagent.follow_launcher"));
    // Another mode picked, or one it can't run asked for, it still says what picking it gets.
    for (const l of [claude, grok, agy]) for (const mode of ["", ALL, "dontAsk"]) expect(title(l, ALL, mode), `${l.name} ${mode}`).toBe(says(ALL));
    expect(title(codex, "plan", ALL)).toBe(says("plan"));
    // A preset's own approval replaces that one, so it isn't named.
    expect(title(grok, ALL, "default")).toBe(t("newagent.follow_launcher"));
  });

  it("takes a runtime's launcher that isn't in the list by what it runs", () => {
    expect(isClaudeCode({ name: "claude", agent: "claude" })).toBe(true);
    const picks = withClaudeMode(NO_MODES, "plan");
    expect(pickedPermission(picks, { name: "claude", agent: "claude" }).sends).toBe("plan");
    expect(pickedPermission(picks, { name: "opencode", agent: "opencode" }, ALL)).toEqual({ runs: "", row: "" });
    const omp: StartLauncher = { name: "omp", agent: "omp", nativeOmp: true };
    expect(pickedPermission(picks, omp, ALL)).toEqual({ runs: "", row: "" });
  });
});

describe("the modes picked", () => {
  it("belong to the launcher they were picked for", () => {
    const fast = launcher({ name: "fast", agent: "claude" });
    let picks = pickMode(withClaudeMode(NO_MODES, "acceptEdits"), agy, "plan");
    picks = pickMode(picks, grok, ALL);
    expect([claude, fast, agy, grok, codex].map((l) => pickedPermission(picks, l).sends)).toEqual(["acceptEdits", "acceptEdits", "plan", ALL, undefined]);
    // The computer remembers Claude Code's alone, and only one picked.
    expect(rememberedMode(NO_MODES, claude, ALL)).toBe("");
    expect([claude, agy, grok, codex].map((l) => rememberedMode(picks, l))).toEqual(["acceptEdits", undefined, undefined, undefined]);
  });

  it("a preset's stays until one is picked by hand, and a mode its launcher can't run goes on to the next launcher", () => {
    let picks = pickPresetMode(withClaudeMode(NO_MODES, ALL), claude, grok, "plan");
    expect(permissionWords(pickedPermission(picks, grok))).toBe(t("newagent.mode_not_supported", { mode: t("lib-session-actions.mode_plan") }));
    expect(pickMode(picks, grok, "plan")).toBe(picks);
    // By hand, with the default, and with a preset that names none.
    for (const next of [moveLauncher(picks, grok, claude), pickPresetMode(picks, grok, claude, "")]) expect(pickedPermission(next, claude).sends).toBe("plan");
    picks = pickMode(picks, grok, "");
    expect(pickedPermission(moveLauncher(picks, grok, claude), claude).sends).toBe(ALL);
    picks = pickPresetMode(picks, grok, claude, "plan");
    expect(pickedPermission(pickPresetMode(picks, claude, claude, undefined), claude).sends).toBe("plan");
    expect(pickedPermission(withoutPresetModes(picks), claude).sends).toBe(ALL);
    expect(pickedPermission(pickMode(picks, claude, "acceptEdits"), claude).sends).toBe("acceptEdits");
  });
});
