# New Agent picks fixtures

What a start from New Agent sends after each way of picking a launcher, model, effort and permission mode, and what the
form says will run. `picks.json` is run by the web's real form, a click per step (`web/src/views/NewAgent.picks.test.tsx`),
and by iOS (`apple/PersonaTests/NewAgentPicksTests.swift`, the rules in `NewAgentPicks`). Launchers, models and presets
are made up.

## Rules

| Rule | Cases |
| --- | --- |
| **Precedence** of the permission mode: the last one picked on this sheet, by hand or by a preset; else the one remembered for the computer; else the launcher's own. | `preset_mode_*`, `preset_ask_first_*`, `mode_picked_after_a_preset_wins`, `the_later_preset_wins_*` |
| **A preset dropped**, by another preset or by picking a launcher, model or effort by hand, takes its mode along and the mode from before it is back; a launcher or model by hand takes its effort too. A mode picked by hand after the preset stays, and keeps the preset marked. | `another_preset_*`, `dropping_a_preset_*`, `an_effort_by_hand_*`, `mode_picked_by_hand_outlives_the_preset` |
| **Following the default** sends no launcher, model or effort: not the last start's, nor one picked on this sheet before. Only a pick over it afterwards, or a recent setup's card, is sent. | `follow_*`, `a_recent_card_fills_its_model` |
| **Launchers with modes of their own**: a listed mode of a preset is sent, its own approval (`default`) included; one it does not list is not sent, nor is the remembered mode. A Codex that lists none is sent a preset's mode and effort, and never the remembered mode or a Claude Code effort, also when its list has no `effort_rule` (an older computer): then the levels its model reports go. | `codex_*`, `listed_modes_*`, `antigravity_*`, `pi_*` |
| **A mode belongs to the launcher it was picked for.** Claude Code's launchers share one, the only one the computer remembers. Any other launcher's is its own, for this sheet: neither reaches the other, on the sheet or in the next one opened there. | `listed_modes_by_hand_*`, `listed_modes_preset_does_not_leak`, `codex_preset_mode_does_not_leak`, `a_claude_code_mode_by_hand_does_not_leak` |
| **Ask First is Claude Code's alone.** Elsewhere `default` is the launcher's own approval, set on the computer, which may allow everything: iOS calls it Use Launcher's, from a preset or by hand, and sends `default`; the web sends none for its own row by hand. A mode a terminal's command says nothing of (`terminal-modes.json`, below) is sent, and iOS calls it no more than that either. | `antigravity_*_own_*`, `cursor_*own_*`, `listed_modes_own_picked_after_a_preset` |
| **What the default runs** comes from one place: the computer's own `default`, Model Settings' New Agent only when an older hub's answer has none. The default row, the model list, its efforts and the model named all follow it. | `follow_the_computers_*`, `follow_an_older_answer_*`, `the_computers_default_*`, `the_default_again_*`, `model_settings_model_*` |
| **A start that sends no permission mode** runs in the one the default names, where its launcher has it, whichever launcher or preset was picked. When the default names none, in the launcher's `default_permission_mode`, Allow Everything for Antigravity and, unless changed, Cursor, also where an older hub leaves it out; the launcher's own approval only without one. | `*_over_a_configured_*`, `follow_a_*`, `*_allows_everything` |

## A case

`follow` is Model settings' New agent (`null`: an older hub without it, whose remembered `launcher` is restored);
`computer_default` the `default` of the computer's launchers (left out: an older hub's answer without one); `remembered` the
computer's saved mode and launcher, and `effort` where a case has one; `recents` its recent setups, newest first
([recents](../recents/README.md)). `steps` run in order: `preset`, `mode` and `effort` (`value`; mode `""` is the
launcher's own), `model` (`launcher` and `model`), `recent` (`index`) and `follow`. `expected` is the start's fields (`""`:
not sent), the preset still marked, the mode remembered afterwards, and `shown_model`, the id the form names as the model
that runs; `shown_default` what the default row names, and `left_out` the preset's fields the form says are not used.

`ios` is what only iOS says. `shown_mode`: the mode the start runs in (`""`: Use Launcher's), which the preset's line and the
permission mode's row or footer name; `default_mode`: the same for the default row, with what is remembered for the computer
over what the default names. `refused_mode`: one the preset's launcher can't run. iOS says it and holds the start until
another mode, the launcher's own, or another launcher is picked; the other fields are then the start in the launcher's own,
and `sends_own` the `permission_mode` it asks for that by where it has a name for it (left out: none is sent). A case without
`refused_mode` has `sends_own` where Use Launcher's was picked by hand, which the web sends as no mode. `remembered_mode`: the
mode remembered afterwards where the web saves Antigravity's as Claude Code's (Left out, below). The web's
default row and hint repeat the mode as configured or written, and it starts without a refused one, so these can't be shared
until it does the same.

## `terminal-modes.json`

What the command of a terminal Antigravity, Cursor or Pi says of each permission mode, checked against the node's
(`TestTerminalModesFixture`, `server/internal/agentexec`). `""`: nothing, so the approval set on that computer decides, which
may ask or allow everything. iOS checks every mode it offers there against it (`NewAgentPicksTests`): such a start is called
Use Launcher's, never Ask First or Auto-Edit.

## Left out

- What the web calls `default` on Antigravity: its row still says it asks.
- A Codex that lists no modes and a preset with one it has no equal of (Auto-Edit, Auto): iOS holds the start as above, the web
  sends the mode and the computer leaves Codex's own settings.
- Whose a mode is on the web: Antigravity's is Claude Code's there, on the sheet and as remembered for the computer, both ways, and
  the launchers that list their modes share one. On iOS each keeps its own; `NewAgentPicksTests` goes through every two launchers.
- An effort picked by hand, then another model: the web's one model panel resets the effort, iOS has a row for each and keeps it.
