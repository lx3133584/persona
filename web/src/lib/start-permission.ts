// The permission a New agent start gets, worked out once: the Permission mode field, the lines that name it, what holds the
// start back, the request and the mode remembered all read this one. The same rules as the phone's (`StartModes` and
// `NewAgentPicks`, apple/Persona/Views/NewChat); both run spec/fixtures/new-agent/picks.json. A mode belongs to the launcher
// it was picked for, Claude Code's launchers sharing theirs: another launcher shows and sends its own.
import { t } from "../i18n";
import { resolveDriver } from "./driver-descriptor";
import { listedModes } from "./launcher-models";
import { BYPASS_MODE, bypassWarning, listedModeOption, modeTitle, permissionModes, terminalHolds, type ModeOption } from "./session-actions";
import type { Launcher } from "./types";

/** The launcher that will run: its name (a runtime's when a start names one), what it runs (`launcherAgent`) and its entry in the
 *  computer's list. `nativeOmp`: omp itself in a terminal, whose own config decides. `host`: the engine it opens in. */
export interface StartLauncher {
  name: string;
  agent: string;
  entry?: Launcher;
  nativeOmp?: boolean;
  host?: string;
}

export interface StartPermission {
  /** The `permission_mode` it sends: one picked, or Model settings' where that one asks for anything, so a wider one set there
   *  while the form is open doesn't run in its place. None: what the computer, its host and the launcher are set to runs. */
  sends?: string;
  /** The mode it is held to; "": the launcher's own approval, which may already allow everything: never Ask first. */
  runs: string;
  /** `sends` where it was picked, by hand or by a preset: only that one is remembered. */
  picked?: string;
  /** `runs` is Model settings', with none picked. */
  inherited?: boolean;
  /** A mode a preset asked for that the launcher can't run: nothing starts until another is picked. */
  refused?: string;
  /** The choice marked; "": Launcher default. */
  row: string;
}

const OWN = "default";

const family = (l: StartLauncher) => resolveDriver({ agent: l.agent, driver: l.entry?.driver }).knownFamily;
const isCodex = (l: StartLauncher) => family(l) === "codex";
const isAgy = (l: StartLauncher) => family(l) === "agy";
/** A CLI found on the computer, not a runtime's or a desktop app's. */
const onMachine = (l: StartLauncher) => !l.entry?.source || ["zshrc", "path", "builtin"].includes(l.entry.source);
const inDesktopApp = (l: StartLauncher) => l.entry?.source === "claude_desktop" || l.entry?.source === "codex_app";
/** Pi and DSH start in their own approval whatever is sent. */
const ignoresModes = (l: StartLauncher) => l.agent === "pi" || l.agent === "dsh";

/** The login shell's Cursor on a computer that lists no modes for it, whose node is older than them: it starts Cursor in its own
 *  approval whatever is sent. */
const dropsModes = (l: StartLauncher) => l.agent === "cursor" && onMachine(l) && !listed(l);

const listed = (l: StartLauncher) => (l.nativeOmp ? [OWN] : listedModes(l.entry));

/** Claude Code alone: the mode remembered per computer is its, and `default` makes it ask first. */
export const isClaudeCode = (l: StartLauncher) => !listed(l) && family(l) === "claude";

/** Antigravity, which may open in a terminal, and the login shell's Cursor. Only its command holds such a start to a mode, which
 *  its conversation can't promise to switch back. */
const inTerminal = (l: StartLauncher) => isAgy(l) || (l.agent === "cursor" && onMachine(l));

const refusesModes = (l: StartLauncher) => {
  if (l.nativeOmp) return true;
  if (listed(l)) return false;
  return Boolean(l.entry?.driver?.refuses_start_permission_modes) || (family(l) === "traex" && (!l.entry?.source || l.entry.source === "zshrc"));
};

/** It takes its own modes, not Claude Code's: it lists them, takes none, or is a Paseo provider of another agent on a computer
 *  older than that list. */
const limited = (l: StartLauncher) =>
  Boolean(listed(l)) || ignoresModes(l) || (l.entry?.source === "paseo" && Boolean(l.agent) && family(l) !== "claude" && !isCodex(l));

/** The mode a start sent `mode` is held to (spec/fixtures/new-agent/terminal-modes.json). One its terminal's command says nothing
 *  of is still a choice: a Cursor started over ACP runs in it, and its computer doesn't say which way a start goes. */
const held = (l: StartLauncher, mode: string) => (inTerminal(l) && !terminalHolds(mode, isAgy(l) ? "agy" : l.agent) ? "" : mode);

/** The modes a start on it runs, besides its own approval; `default` is one only where it asks first. */
export function startModes(l: StartLauncher): ModeOption[] {
  if (refusesModes(l) || dropsModes(l)) return [];
  const own = listed(l);
  if (own) {
    // In a terminal Full access can't be switched back in the conversation.
    return own.filter((id) => id !== OWN).map((id) => (inTerminal(l) ? permissionModes().find((m) => m.id === id) : undefined) ?? listedModeOption(id));
  }
  if (ignoresModes(l)) return [];
  // A Codex that lists none runs read-only for Plan and takes Full access; the node leaves its own settings for any other
  // (docs/integrations/codex.md "Read-only tasks"), and for all in the Codex App.
  if (isCodex(l)) return inDesktopApp(l) ? [] : permissionModes().filter((m) => m.id === "plan" || m.id === BYPASS_MODE);
  if (isClaudeCode(l)) return permissionModes();
  const known = l.entry?.driver?.permission_modes;
  return permissionModes().filter((m) => m.id !== OWN && (known?.length ? known.includes(m.id) : !limited(l) || m.id === BYPASS_MODE));
}

const runs = (l: StartLauncher, mode: string) => mode !== "" && startModes(l).some((m) => m.id === mode);

/** A preset's `default` asks for the launcher's own approval, over Model settings' and the mode its computer starts it in. Not
 *  where it is Ask first (Claude Code) or not taken. */
const takesOwn = (l: StartLauncher) => !isClaudeCode(l) && !refusesModes(l)
  && (listed(l)?.includes(OWN) ?? (!limited(l) && (isCodex(l) || inTerminal(l) || !onMachine(l))));

/** It is known which modes it runs: it lists them, or the node knows them (Claude Code's, Codex's). Any other's
 *  are only what its kind may have: an Antigravity whose companion has just connected lists none yet. */
const knowsModes = (l: StartLauncher) => Boolean(listed(l)) || isClaudeCode(l) || isCodex(l);

/** A start that asks for nothing is sure to get Full access, or less where a project says so: its computer is set to that
 *  (`default_permission_mode`), or it opens Antigravity's own command in a herdr pane, which Persona gives it to (the node's
 *  `usesAgyPane`). Anywhere else Antigravity may open in its companion, which asks as it is set to there. Any narrower default
 *  is not named, let alone sent: a project, or a setting changed meanwhile, can start it in a wider one. */
const allowsEverything = (l: StartLauncher) => isAgy(l)
  ? Boolean(l.entry?.source) && onMachine(l) && (l.host === "herdr" || l.host === "herdr-core")
  : l.entry?.default_permission_mode === BYPASS_MODE;

/** What a start with `mode` picked gets; "": none. `asked`: by a preset, whose mode holds the start when the launcher can't run
 *  it; a remembered one is only left out. `configured`: Model settings', for a start with none picked. */
export function startPermission(l: StartLauncher, mode: string, asked: boolean, configured = ""): StartPermission {
  if (runs(l, mode)) return { sends: mode, picked: mode, runs: held(l, mode), row: mode };
  if (asked && mode && mode !== OWN) return { runs: "", refused: mode, row: mode };
  if (asked && mode && takesOwn(l)) return { sends: mode, picked: mode, runs: "", row: "" };
  // None is picked. One Model settings names that the launcher isn't known to run is neither named nor sent.
  const given = configured ? (knowsModes(l) ? configured : "") : allowsEverything(l) ? BYPASS_MODE : "";
  // An Antigravity without Auto is started in Full access for it (`agyAutoModeUnavailable`).
  const next = given === "auto" && isAgy(l) && !runs(l, given) ? BYPASS_MODE : given;
  const now = runs(l, next) ? held(l, next) : "";
  // Nothing starts wider than Full access, so it needs no asking for.
  return { sends: now === BYPASS_MODE ? undefined : now || undefined, inherited: configured && now ? true : undefined, runs: now, row: "" };
}

/** A mode in words; "": the launcher's own. */
export const modeWords = (mode: string) => (mode ? modeTitle(mode) : t("newagent.follow_launcher"));

/** The mode the start runs in, or the one it can't, in words. */
export const permissionWords = (p: StartPermission) =>
  p.refused ? t("newagent.mode_not_supported", { mode: modeWords(p.refused) }) : modeWords(p.runs);

/** What a mode does as the launcher runs it. */
function modeDetail(l: StartLauncher, mode: string): string {
  if (!isClaudeCode(l)) {
    if (!held(l, mode)) return listedModeOption(OWN).detail;
    if (mode === "acceptEdits") return t("newagent.accept_edits_own_commands");
  }
  return startModes(l).find((m) => m.id === mode)?.detail ?? "";
}

/** The modes to pick besides Launcher default. A launcher with no field for one (a Codex that lists none, an agent the computer
 *  says nothing of) has only the one a preset picked, for Launcher default to replace. */
function modeChoices(l: StartLauncher, p: StartPermission): ModeOption[] {
  const all = startModes(l);
  return isClaudeCode(l) || listed(l) || inTerminal(l) ? all : all.filter((m) => m.id === p.row);
}

/** Launcher default in words. Marked, it says what the start as shown gets, a preset's `default` and one already on its way
 *  included; else what picking it would get: none is picked then, so the mode it names is Model settings' or the computer's. */
export function followWords(l: StartLauncher, p: StartPermission, configured: string): string {
  const { runs, inherited } = p.row ? startPermission(l, "", false, configured) : p;
  if (!runs) return t("newagent.follow_launcher");
  return t(inherited ? "newagent.follow_configured_mode" : "newagent.follow_launcher_mode", { mode: modeTitle(runs) });
}

/** The field's choices, `StartPermission.row` marked: a mode the launcher can't run, there until one it has is picked; Launcher
 *  default (""); and the launcher's, each described as the line under it is once picked. None: nothing to pick, and the field
 *  says `followWords` alone. */
export function modeRows(l: StartLauncher, p: StartPermission, configured = ""): (ModeOption & { refused?: boolean })[] {
  const choices = modeChoices(l, p).map((m) => ({ ...m, detail: modeDetail(l, m.id) }));
  if (!choices.length && p.refused === undefined) return [];
  const launchers = { id: "", title: followWords(l, p, configured), detail: "" };
  return [...(p.refused === undefined ? [] : [{ id: p.refused, title: permissionWords(p), detail: "", refused: true }]), launchers, ...choices];
}

/** Under the choices: what the mode the start runs in does, or that it is the one Model settings or its computer gives it; else
 *  whose approval holds, which may allow everything for any agent but Claude Code. "": it is held back. */
export function permissionNote(l: StartLauncher, p: StartPermission): string {
  if (p.refused !== undefined) return "";
  const detail = p.runs === BYPASS_MODE ? bypassWarning() : p.runs || p.row ? modeDetail(l, p.runs || p.row) : "";
  if (p.runs && p.picked === undefined) return t("newagent.permission_mode_resolved", { mode: modeWords(p.runs), detail });
  if (detail) return detail;
  if (isClaudeCode(l)) return t("newagent.permission_mode_hint");
  return p.picked === undefined && limited(l) && !inTerminal(l) && modeChoices(l, p).length
    ? t("newagent.provider_mode_hint") : listedModeOption(OWN).detail;
}

// ── The picks ──

/** The modes picked, by the launcher they are for (`owner`): by hand, and asked for by presets, each over the one by hand. A
 *  preset's stays when the preset is no longer marked, until a mode is picked by hand for that owner. */
export interface ModePicks {
  byHand: Readonly<Record<string, string>>;
  asked: Readonly<Record<string, string>>;
}

export const NO_MODES: ModePicks = { byHand: {}, asked: {} };

/** Whose modes a launcher takes: "" for all of Claude Code's, else its own name. */
const owner = (l: StartLauncher) => (isClaudeCode(l) ? "" : l.name || l.agent);

const drop = (modes: Readonly<Record<string, string>>, key: string) => Object.fromEntries(Object.entries(modes).filter(([k]) => k !== key));

/** Claude Code's mode as remembered on a computer, or as its recent setup had it. */
export const withClaudeMode = (p: ModePicks, mode: string): ModePicks => ({ byHand: { ...p.byHand, "": mode }, asked: drop(p.asked, "") });

/** No mode a preset asked for is left: a recent setup's card is a whole setup. */
export const withoutPresetModes = (p: ModePicks): ModePicks => ({ ...p, asked: {} });

/** The permission a start on a launcher gets: the preset's mode, else the one by hand, else what `configured` says. */
export function pickedPermission(p: ModePicks, l: StartLauncher, configured = ""): StartPermission {
  const asked = p.asked[owner(l)];
  return startPermission(l, asked ?? p.byHand[owner(l)] ?? "", asked !== undefined, configured);
}

/** A mode by hand goes over a preset's; Launcher default ("") is none picked. Picked instead of a mode the launcher can't run
 *  it leaves the remembered one. The one marked picks nothing: a preset's `default` is not dropped by clicking it again. */
export function pickMode(p: ModePicks, l: StartLauncher, next: string): ModePicks {
  const { refused, row } = pickedPermission(p, l);
  if (next === row) return p;
  if (refused !== undefined && !next) return { ...p, asked: { ...p.asked, [owner(l)]: "" } };
  return { byHand: { ...p.byHand, [owner(l)]: next }, asked: drop(p.asked, owner(l)) };
}

/** Another launcher runs from here on: one picked to run a mode the last one couldn't is asked for it too, not started in one
 *  of its own. Nothing else goes with it. */
export function moveLauncher(p: ModePicks, from: StartLauncher, to: StartLauncher): ModePicks {
  const { refused } = pickedPermission(p, from);
  return refused === undefined ? p : { ...p, asked: { ...p.asked, [owner(to)]: refused } };
}

/** A preset's mode for its launcher; one that names none leaves the one its launcher shows. */
export function pickPresetMode(p: ModePicks, from: StartLauncher, to: StartLauncher, mode: string | undefined): ModePicks {
  return mode ? { ...p, asked: { ...p.asked, [owner(to)]: mode } } : moveLauncher(p, from, to);
}

/** The mode the computer remembers after the start: Claude Code's. Undefined: another launcher's start leaves it as it was. */
export function rememberedMode(p: ModePicks, l: StartLauncher, configured = ""): string | undefined {
  return isClaudeCode(l) ? pickedPermission(p, l, configured).picked ?? p.byHand[""] ?? "" : undefined;
}
