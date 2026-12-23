# Guard on a direction lead's own hands-on work

A direction lead plans, hands work to workers and reviews it. When it does the work itself for a whole turn, the user waits and nobody leads. The node counts the lead's own hands-on tool calls in each turn, reminds the lead once, and later refuses more.

Code: `server/internal/node/secgate/leaderguard` (what counts, turns, record, hook), `server/internal/node/leader_guard.go` (where the hook goes in), `server/internal/assistant/direction_settings.go` and `server/internal/assistant/settings/handson` (settings, and what goes with each message).

## Rules

- **Who**: conversations registered as a direction's lead. Not the main conversation, an executing Agent, or a subagent the lead starts.
- **What counts**: running a command, reading or searching files, changing a file. A call that fails counts too. One command line counts once.
- **What does not**: Persona's own tools; starting a subagent; a command line that only runs `ol` (also with `jq`, `head`, `echo` picking fields from it); looking at the lead's own rules, direction notes, skills and memory. A repository's or a workspace's `AGENTS.md` and `MEMORY.md` do count. The lead's own documents are known by name and by where their links lead, read each time.
- **Reminder**: from call 6 of a turn, once. The call runs; a line tells the lead to hand the rest to a worker.
- **Refusal**: from call 13. The call does not run; the reason tells the lead to hand the work on or to reply first.
- **Urgent work**: in a turn the user's own message started, `decision_record` with `hands_on: true` and a reason allows 6 more calls. The reminder and the refusal of such a turn give the whole call to copy; the tool's description leaves it out, since every conversation carries that. Each reason counts once and ends with the reply it was written in: a background command that wakes the lead later finds nothing left and allows no new reason, and an answer that comes after the reply, or after the user's next message, allows nothing. In any other turn it is refused, and the refusal says so.
- **Failure lets through**: a crash, exit code 2, a hang, unreadable output or a node that is away never holds the lead up. Neither does, for a moment, a call that may belong to another turn than the one being counted (below).

## A turn

A message counts from the moment the agent takes it up, not when it is sent. Each waiting message keeps its own say on whose it is and on the guard; one that is refused, taken back, dropped by a stop or never got to the agent leaves no trace.

| What the agent takes up | Count |
| --- | --- |
| a message that starts a reply of its own | a new turn, the user's when the user sent it |
| the user's own message, into the running reply | starts over, as the user's turn |
| another conversation's, a scheduled or a supervision message, into the running reply | goes on |
| nothing: a background command ended and woke the lead | goes on |

How the node knows:

- Claude Code and Codex run the guard's hook on `UserPromptSubmit` too, whenever they take something in: a message that starts a reply, one put into the running reply, a background command that ended (`<task-notification>`, Claude Code only). It has the words, and a name that is new for each reply (`prompt_id`, `turn_id`), and it goes ahead of the model's next request. Every call names its reply too. So the calls after the hook are certain, and while messages only wait, the running turn is held to its limits.
- Both also give a notice on another way: Claude Code names each message it starts (`command_lifecycle`), Codex sends each user message as an item of its turn. It comes before the hook or after it, or never. Either one starts the turn, and the other does not start it again.
- The end of a reply comes on that other way as well, in order with the notices, and may be late like them. Until that way has told of the message the current turn started with, whatever it tells is about an earlier turn and changes nothing. Codex names the reply that ended, Claude Code does not. So only the end of the reply that runs takes away what a reason still allows, however many older ends come late.
- The Antigravity CLI's `PreInvocation` hook has the latest user input, and number 0 for the first request of a reply. A background command that wakes the lead looks the same as a message in the words of the last one, so the node reads the step before the request in the CLI's transcript (`transcriptPath`, its last 256 KB): a user input, or not.

A few cases stay in doubt:

- a call in a reply of another name, whose `UserPromptSubmit` hook never got to the node;
- a call after Codex said that it put a message into the running reply, and before the hook tells that the model has it (one it queued, or has not answered yet, is no doubt);
- a call after a background command woke Claude Code while messages waited;
- an Antigravity CLI reply whose transcript does not tell.

While a message waits that may have been taken up, a call past the limit then runs, without a reminder, and is counted as `unsure`. Each message allows that once, for 3 seconds (the notice was measured at most 0.95 seconds behind the hook); after that the count goes on. Where the call is certain to be of the turn before, it is refused as always.

A message certainly did not get there when the agent refused it or it was never written to the agent. A timeout or a lost connection leaves that open: the message waits until the agent takes it up or starts a later one.

The hub marks a message as the user's own when the user typed it, answered with it, or sent it from a chat channel. A message from Siri, a share sheet or an approval card is not.

## Settings

Both go through Persona's settings tool. Every assistant conversation may read them; only the main conversation may propose a change, which the user approves.

| Key | Value |
| --- | --- |
| `assistant.leader_hands_on` | `{"remind":6,"refuse":13}`; 0 leaves that step out |
| `direction.<id>.hands_on` | `"inherit"` (default) or `"off"` |

A change applies from each lead's next message.

## How it works

The hub adds `leader_guard` (direction, name, both counts, whether the user's own message) to `assistant.send`. The node keeps the turns in memory and one marker file per guarded conversation, holding the node's process id, under `<data dir>/leader-guard/active/<agent>/`. The hook is a shell line: without the marker, or with one whose process is gone, it answers `{}` at once; otherwise it asks the node through `personad hook --leader-guard`, for one second at most, and always exits 0.

| Agent | Where the hook is |
| --- | --- |
| Claude Code | the settings file of a lead's own process |
| Codex | the command line of a lead's own process, trusted by its hash |
| Antigravity CLI | a plugin in its home and in each account's, only while one of its conversations is guarded; the reminder goes with the next model request |

The hook never answers "allow", so another hook's refusal stands.

## Going back to an older version

A node takes all markers away when it stops and before another version runs in its place (an update or a rollback keeps the process id), so whatever hook is left answers `{}` from the shell and never starts a program that does not know it. The Antigravity CLI's plugin stays, since an older node does not know it either; it costs each of the CLI's hook calls one shell. This takes out the files the guard made and a folder of its own once it is empty. A file, of the plugin or a marker, goes only when it is at the place, and has to the byte the content, that the guard noted in `leader-guard/made` before it wrote it; a folder goes only with `rmdir`. Where a folder on the way has become a link since (to a backup, say), nothing behind it is touched. Whatever stays at those places is listed. Run it with `sh`, on Linux or macOS, with the default data directory:

```sh
cd ~/.persona || exit 0
[ ! -L leader-guard ] || { echo "kept: $PWD/leader-guard"; exit 0; }
cd leader-guard 2>/dev/null || exit 0
here=$(pwd -P)
folders() { sed -n 's|^[0-9a-f]\{64\}  \(/.*/config/plugins/persona-leader-guard\)/[a-z]*\.json$|\1|p' "$here/made" 2>/dev/null | sort -u; }
own() {
  [ -f "$1" ] && [ ! -L "$1" ] || return 1
  s=$(sha256sum "$1" 2>/dev/null || shasum -a 256 "$1")
  grep -qxF "${s%% *}  $(pwd -P)/$1" "$here/made"
}
folders | while read -r d; do (
  cd "$d" 2>/dev/null && [ "$(pwd -P)" = "$d" ] || exit 0
  if own plugin.json; then rm plugin.json; fi
  if own hooks.json; then rm hooks.json; fi
  cd .. && rmdir persona-leader-guard 2>/dev/null
); done
for a in active/claude active/codex active/agy; do (
  cd "$a" 2>/dev/null && [ "$(pwd -P)" = "$here/$a" ] || exit 0
  for f in *; do
    if own "$f"; then find "./$f" -type f -delete; fi
  done
); done
rmdir active/claude active/codex active/agy active 2>/dev/null
{ folders; printf '%s\n' "$PWD/active" ~/.gemini/config/plugins/persona-leader-guard ~/.persona/agy-profiles/*/home/.gemini/config/plugins/persona-leader-guard; } |
  while read -r d; do find "$d" ! -type d 2>/dev/null; done | sort -u | sed 's/^/kept: /'
```

The record (`log.jsonl`) and the list (`made`) stay.

## The record

`<data dir>/leader-guard/log.jsonl` has one JSON object a line. The guard writes no command and no file's content there; of a reason it keeps the first line, 100 characters at most, with what looks like a credential masked. When that first line is blank, the record has no reason; the later lines never go in.

| `event` | When | Fields besides `at`, `direction`, `direction_name`, `session`, `turn`, `by_owner`, `calls` |
| --- | --- | --- |
| `remind` | the reminder went out | `kind` (`run`, `read`, `edit`) |
| `refuse` | a call was refused | `kind`, `refused` |
| `exempt` | a reason was written and allowed more | `reason`, `exemption` (its number in the turn) |
| `exempt_end` | the turn's reply ended | `exemption`, `calls_after` (calls made under that reason, in that reply) |
| `turn_end` | the turn's reply ended | `calls_after` (calls after the reminder), `delegated_after` (times it handed work on after the reminder) |

Any line may have `unsure`: how many calls past the limit ran because the turn they belong to was not certain. Lines with the same `session` and `turn` belong together. A turn that a background command wakes closes again; the last closing lines stand. `delegated_after` above 0 on `turn_end` shows that the lead handed work on once reminded.

## Known limits

- Windows computers have no hook: the shell line needs `/bin/sh`.
- Codex runs no hook for text typed into a shell it already opened (`write_stdin`).
- A lead's Claude Code or Codex process that was already running before the node had this guard gets the hook with its next start. The Antigravity CLI gets it with the next message.
- When the `UserPromptSubmit` hook of a message is lost, the message counts with its notice. Until then, and once the 3 seconds are over, the calls count for the turn before. For a message that goes into Claude Code's running reply there are no 3 seconds: before the notice nothing says that it was taken up.
- When Claude Code's notice of the message a turn started with is lost, the end of its reply is not known either: what a reason still allowed (6 calls at most) stays until the next message, or until the hook tells that a background command woke the lead.
- Where somebody else's `plugin.json` or `hooks.json` is at the plugin's place in an Antigravity CLI home, or `config`, `config/plugins` or the plugin's folder there is a link, the guard does not go into that home. Where a file that is not a marker has a marker's name, or a folder on the way to the markers is a link, that conversation is not guarded. The node's log says so each time.
- When the hooks of several messages in a row are lost, a turn may be taken for the one before or after it until the next message. So may one message for another when the user and somebody else sent the very same words.
- The list of what the guard made, `leader-guard/made`, only grows: by a line of about 200 bytes for each guarded conversation after each start of the node.
- After a node restart a conversation is not counted until its next message, and a reason written before has no `exempt_end` line.
- A conversation that leads no more, or whose direction is switched off, is let go with its next message or the node's next start.
- The message that creates a lead's conversation may go out before the direction is registered; the guard starts with the next one.
