# New Agent picks fixtures

What a start from New Agent sends after each way of picking a launcher, model, effort, speed and permission mode, and what the
form says will run. `picks.json` is run by the web's real form, a click per step (`web/src/views/NewAgent.picks.test.tsx`),
and by iOS (`apple/PersonaTests/NewAgentPicksTests.swift`, the rules in `NewAgentPicks`). The node takes the
Codex starts on Orca down to their command (`TestOrcaCodexLaunchPreferencesUnderNewAgentPicks`). Launchers, models and
presets are made up.

## Rules

| Rule | Cases |
| --- | --- |
| **Only a pick changes the mode**: of a mode, a preset that names one or a recent setup's card. Another model, effort, preset without a mode, launcher of the same kind or the default leaves the one the form shows. | `mode_picked_after_a_preset_wins`, `a_model_by_hand_*`, `an_effort_by_hand_*`, `another_preset_without_a_mode_*`, `follow_after_a_preset*` |
| **Precedence** of the mode on a launcher: the last one picked for it on this sheet, by hand or by a preset; else, for Claude Code, the one remembered for the computer; else none (below), which is not remembered. | `preset_mode_*`, `preset_ask_first_*`, `the_later_preset_wins_*` |
| **A preset is unmarked** by another preset or by picking a launcher, model or effort by hand; a launcher or model by hand takes its effort too. A mode by hand keeps it marked. | `another_preset_*`, `*_after_dropping_a_preset`, `a_model_by_hand_*`, `mode_picked_by_hand_outlives_the_preset` |
| **A recent setup's card is a whole setup**: no mode a preset asked for before it is left. | `a_recent_card_after_a_preset`, `another_agents_card_*` |
| **Following the default** sends no launcher, model or effort: not the last start's, nor one picked on this sheet before. Only a pick over it afterwards, or a recent setup's card, is sent. | `follow_*`, `a_recent_card_fills_its_model` |
| **Launchers with modes of their own**: a listed mode of a preset is sent, its own approval (`default`) included; the remembered mode never is. A Codex that lists none takes Plan Only and Allow Everything from a preset, and never a Claude Code effort, also when its list has no `effort_rule` (an older computer): then the levels its model reports go. It has no field to pick a mode with: the form names the one it starts in, with Use Launcher's to leave a preset's. | `codex_*`, `listed_modes_*`, `antigravity_*`, `pi_*` |
| **A mode and an effort belong to the launcher they were picked for.** Claude Code's launchers share theirs, the only ones the computer remembers. Any other launcher's are its own, for this sheet: none reaches another, on the sheet or in the next one opened there. `switches` goes through every two launchers. | `listed_modes_by_hand_*`, `*_does_not_leak`, `antigravity_by_hand_is_not_remembered`, `an_effort_picked_on_two_launchers` |
| **A mode the launcher can't run is never swapped quietly.** The form says it isn't supported and nothing starts until another mode, the launcher's own, or another launcher is picked; the next launcher is asked for the same mode. | `*_not_listed*`, `codex_preset_mode_it_has_not`, `a_refused_mode_*`, `a_mode_picked_instead_of_a_refused_one`, `pi_has_no_mode_*` |
| **Ask First is Claude Code's alone.** Elsewhere `default` is the launcher's own approval, set on the computer, which may allow everything: it is called Use Launcher's (the web: Launcher default), and sent as `default` from a preset alone. By hand it is none picked, whatever that then gets. Marked for a preset's `default`, picking it again changes nothing. A mode its launcher lists and its terminal's command says nothing of (`terminal-modes.json`, below: Cursor's Auto-Edit) is sent, and called no more than that either. Pi lists none and its computer drops any it is sent, so a preset's is one it doesn't have: refused. | `antigravity_*own_*`, `cursor_*own_*`, `listed_modes_own_picked_after_a_preset` |
| **A Codex's effort can be picked** wherever its model lists levels, also where it lists no modes to pick from. | `codex_effort_by_hand*` |
| **With no faster speed picked no `service_tier` is sent**, whatever launcher or model is: the computer refuses a start that names Standard, and the launcher's own speed stays in charge. A picked one goes with the launcher and model it was picked on, and another launcher or model drops it. | `codex_with_speeds_*`, `codex_speed_*` |
| **What the default runs** comes from one place: the computer's own `default`, Model Settings' New Agent only when an older hub's answer has none. The default row, the model list, its efforts and the model named all follow it. | `follow_the_computers_*`, `follow_an_older_answer_*`, `the_computers_default_*`, `the_default_again_*`, `model_settings_model_*` |
| **With no permission mode picked none is sent**, so what the computer, its engine and the launcher are set to stays in charge: the approval of an Antigravity companion, the arguments Orca launches Codex with. The one exception is a mode the default names that is less than Allow Everything and that the launcher is known to run: it is sent, as one set wider there while the form is open would run in its place. | `*_over_a_configured_*`, `*_asks_as_set_there`, `codex_without_a_preset_*`, `codex_in_orca_*` |
| **The form names a mode nobody picked only where it is known**, in Use Launcher's, with whose it is: the default's, where the launcher lists its modes or the node knows them (Claude Code's, Codex's), or Allow Everything where the launcher's `default_permission_mode` is that. Antigravity's is its terminal's, so it counts only for a command of the login shell (`source`) opened in herdr (`host`), also where an older hub leaves it out: a companion runs it anywhere else. Else the form says Use Launcher's, also for a narrower computer default, which a project can widen. | `antigravity_*_with_no_mode_*`, `antigravity_that_lists_*`, `follow_a_*`, `cursor_*with_no_*`, `claude_code_set_to_a_mode_*` |
| **A Cursor whose computer lists no modes** for it is on an older node, which starts it in its own approval whatever is sent: nothing to pick and nothing promised, and a preset's mode is one it doesn't have. | `cursor_on_an_older_computer*` |
| **A choice says what the line under it says** once it is picked: a mode's own words, or whose approval decides. | `choices` |

## A case

`follow` is Model settings' New agent (`null`: an older hub without it, whose remembered `launcher` is restored);
`computer_default` the `default` of the computer's launchers (left out: an older hub's answer without one); `remembered` the
computer's saved mode and launcher, and `effort` where a case has one; `host` the engine its starts open in, the
fixture's where it is left out; `recents` its recent setups, newest first
([recents](../recents/README.md)). `steps` run in order: `preset`, `mode` and `effort` (`value`; mode `""` is the
launcher's own), `model` (`launcher` and `model`), `recent` (`index`) and `follow`. `expected` is the start's fields (`""`:
not sent; `service_tier` left out where none is), the preset still marked, the mode remembered afterwards, and `shown_model`, the id the form names as the model
that runs; `shown_default` what the default row names, with the mode a start on it gets, and `left_out` the preset's fields
the form says are not used. `shown_mode` is the mode the start runs in (`""`: the launcher's own), which the permission
mode's field and every line that names it say; `marked` the choice marked there (`""`: Use Launcher's, `refused_mode` while
the start is held), left out where there is nothing to pick. `refused_mode` is one the launcher can't run: the start is held, and the
other fields are the start after Use Launcher's is picked instead.

`choices` are the modes to pick on a launcher besides Use Launcher's and what each says it does, before and after it is
picked: `mode` its own words, `own` that the launcher's own approval decides, `own_commands` that files are edited without
asking and that approval decides about commands.

`switches` is one computer's launchers with `follow` as above: what each starts in with nothing picked (`start`) and after
each of its `picks` (a `mode` or a `preset`). For every two of them, one's pick leaves the other at its `start`, the other's
at its own, and is there again on the way back; the launchers in `shared` have one pick between them.

## `terminal-modes.json`

What the command of a terminal Antigravity, Cursor or Pi says of each permission mode, checked against the node's
(`TestTerminalModesFixture`, `server/internal/agentexec`). `""`: nothing, so the approval set on that computer decides, which
may ask or allow everything. Such a start is called Use Launcher's, never Ask First or Auto-Edit, and so is the chat it opens.
iOS (`NewAgentPicksTests`, `HeaderModeTests`) and the web (`web/src/lib/start-permission.test.ts`,
`web/src/views/chat/SessionInfoDialog.test.tsx`) check both against it.

## Left out

- An effort picked by hand, then another model: the web's one model panel resets the effort, iOS has a row for each and keeps it.
- A preset's speed: neither form applies it.
- A launcher the computer says nothing of: iOS offers it Claude Code's modes, the web only the one a
  preset picked. The same mode is sent for the same pick.
- Another computer: the web takes the launcher picked by hand along, and its mode unless it is Claude Code's, which each computer
  remembers; iOS opens the form anew.
