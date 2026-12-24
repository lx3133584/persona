Create/edit routine (`id`: list_followups). `time`+`weekdays` or 5-field `cron` in the user's zone (>=5m; @daily etc.; 0/7=Sun; Vixie OR; no seconds/@every/TZ=; check next runs).{{if .Sota}}

Use `every` (5m–7d) for interval follow-ups or `at` for a one-off with advanced options. `stall_policy`, `new_conversation` and `wake_on` select that path, which needs a prompt and time, interval or cron rule. Edit by `id` or set a clock time with `time` and optional `weekdays`.{{end}}

Inherits Main launcher/model/effort (or `tier`). `fresh_each_run`: separate run chat + note. `todo_id`: supervised to-do (""=clear; tracks progress/stalls). `page_id`: immutable dashboard. Writes need no card, except `run_if` and a wider `permission_mode`.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "properties": { {{- if .Sota}}
    "at": { "type": "string", "description": "RFC3339 or a delay such as 30m; can set the first run of an interval" },
    "every": { "type": "string", "description": "Interval 5m–7d; the first wake is after one interval" },
    "stall_policy": { "type": "string", "enum": ["ask", "keep_waiting"], "description": "Keep waiting only on an external dependency for at most 72h; requires todo_id" },
    "new_conversation": { "type": "boolean", "description": "Run the follow-up in its own conversation" },
    "wake_on": {
      "type": "object",
      "description": "One-off: wake on a chat reply or at the fallback time",
      "required": ["source", "chat"],
      "properties": {
        "source": {"type": "string", "enum": ["lark", "larkx", "larkcli", "whatsapp"]},
        "chat": {"type": "string"},
        "thread": {"type": "string"},
        "from": {"type": "array", "items": {"type": "string"}, "description": "Senders; required for groups"}
      }
    },{{end}}
    "todo_id": {
      "type": "string"
    },
    "page_id": {
      "type": "string",
      "description": "pg_ page"
    },
    "fresh_each_run": { "type": "boolean" },
    "user_requested": {
      "type": "boolean"
    },
    "id": {
      "type": "string"
    },
    "tags": { "type": "array", "items": { "type": "string", "maxLength": 64 }, "maxItems": 16, "description": "[]=clear" },
    "title": {
      "type": "string"
    },
    "prompt": {
      "type": "string"
    },
    "time": {
      "type": "string",
      "description": "HH:MM (24h)"
    },
    "weekdays": {
      "type": "array",
      "items": {
        "type": "integer",
        "minimum": 1,
        "maximum": 7
      },
      "description": "1=Mon-7=Sun; omit=daily"
    },
    "cron": {
      "type": "string"
    },
    "enabled": {
      "type": "boolean"
    },
    "report": {
      "type": "boolean",
      "description": "daily north-star lines"
    },
    "push": {
      "type": "string",
      "enum": ["every", "asked"],
      "description": "asked=watches (default); every=each run"
    },
    "inbox": {
      "type": "string",
      "enum": ["off", "worthy", "every"],
      "description": "default off"
    },
    "inbox_source": {
      "type": "string",
      "maxLength": 24,
      "description": "label (\"\"=Scheduled Tasks)"
    },
    "inbox_folder": {
      "type": "string",
      "description": "\"\"=default"
    },
    "delivery": {
      "type": ["object", "null"],
      "description": "Feishu result thread (ids from context); omit=DM",
      "required": ["channel", "chat_id", "thread_id"],
      "properties": {
        "channel": { "type": "string", "enum": ["feishu"] },
        "chat_id": { "type": "string", "description": "oc_ chat id" },
        "thread_id": { "type": "string", "description": "omt_ thread or om_ root" }
      }
    },
    "run_if": {
      "type": ["object", "null"],
      "description": "pre-run shell check (0 runs/1 skips; null removes)",
      "properties": {
        "command": {"type": "string", "maxLength": 4096},
        "timeout_s": {"type": "integer", "minimum": 1, "maximum": 60, "default": 30},
        "on_error": {"type": "string", "enum": ["run", "skip"], "default": "run"}
      },
      "required": ["command"],
      "additionalProperties": false
    },
    "until": {
      "type": ["string", "null"],
      "description": "RFC3339 or 30m/2h/1d; null clears"
    },
    "catch_up_window_minutes": {
      "type": "integer",
      "minimum": 0,
      "maximum": 1440,
      "description": "max late minutes (0=30m, else 30-1440)"
    },
    "machine": { "type": "string", "description": "computer name/id; \"\"=auto" },
    "cwd": { "type": "string", "description": "\"\"=default" },
    "permission_mode": {
      "type": "string",
      "description": "plan/default (asks)/acceptEdits/auto/bypassPermissions; \"\"=its chat's last pick or Main's"
    },
    "run_now": { "type": "boolean", "description": "run once now" },
    "launcher": {
      "type": "string",
      "description": "\"\"=Main"
    },
    "model": {
      "type": "string",
      "description": "\"\"=default"
    },
    "effort": {
      "type": "string",
      "enum": ["low", "medium", "high", "xhigh", "max"]
    },
    "tier": {
      "type": "string",
      "description": "role; replaces launcher/model/effort"
    }
  }
}
```
