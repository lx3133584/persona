{{if .Sota}}Schedule one taskless wake; matching replies wake early. On tasks prefer model-free hub watches. Discover schedule_routine for repeats/overrides.

```json
{
  "type": "object",
  "required": ["at", "prompt"],
  "properties": {
    "at": {"type": "string", "description": "RFC3339 or 30m/2h/1d."},
    "prompt": {"type": "string"},
    "title": {"type": "string"},
    "wake_on": {
      "type": "object",
      "required": ["source", "chat"],
      "properties": {
        "source": {"type": "string", "enum": ["lark", "larkx", "larkcli", "whatsapp"]},
        "chat": {"type": "string"},
        "thread": {"type": "string"},
        "from": {"type": "array", "items": {"type": "string"}, "description": "Senders; required for groups."}
      }
    },
    "push": {"type": "string", "enum": ["every", "asked"], "description": "Defaults to every."},
    "user_requested": {"type": "boolean", "description": "Optional; no card needed."}
  },
  "additionalProperties": false
}
```{{else}}`at` wakes once; prefer task_review on tasks. Wakes reset hops ≤1/10m. `at`: RFC3339/30m/2h/1d. Repeat via `every` (5m-7d) or 5-field `cron` (user zone, ≥5m; aliases, 0/7=Sun, day OR); never chain. `until`: no bare clock time.

Main model/permissions; overrides and `run_now` need `new_conversation`. The owner confirms a wider `permission_mode`. `fresh_each_run`: new chat/run + state note.

Link with `todo_id` (omit=keep, ""=clear); recurring runs track its progress and ask on stalls. `stall_policy: keep_waiting` needs external `waiting_kind` (≤72h). Other changes need no card.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "required": ["prompt"],
  "properties": {
    "todo_id": { "type": "string" },
    "stall_policy": {
      "type": "string",
      "enum": ["ask", "keep_waiting"],
      "description": "default ask; needs todo_id"
    },
    "fresh_each_run": { "type": "boolean" },
    "user_requested": {
      "type": "boolean"
    },
    "at": {
      "type": "string",
      "description": "every starts after one interval"
    },
    "every": { "type": "string" },
    "cron": {
      "type": "string"
    },
    "prompt": {
      "type": "string"
    },
    "tags": { "type": "array", "items": { "type": "string", "maxLength": 64 }, "maxItems": 16, "description": "[]=clear" },
    "title": {
      "type": "string"
    },
    "new_conversation": { "type": "boolean" },
    "wake_on": {
      "type": "object",
      "description": "one-off: a chat reply wakes it before `at`",
      "required": ["source", "chat"],
      "properties": {
        "source": { "type": "string", "enum": ["lark", "larkx", "larkcli", "whatsapp"] },
        "chat": { "type": "string" },
        "thread": { "type": "string", "description": "larkcli topic id" },
        "from": {
          "type": "array",
          "items": { "type": "string" },
          "description": "user ids/names (required in groups)"
        }
      }
    },
    "push": {
      "type": "string",
      "enum": ["every", "asked"],
      "description": "asked=watches only (repeat default); every=push/run (one-off default)"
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
      "type": "object",
      "description": "Feishu result thread (ids from context); omit=DM",
      "required": ["channel", "chat_id", "thread_id"],
      "properties": {
        "channel": { "type": "string", "enum": ["feishu"] },
        "chat_id": { "type": "string", "description": "oc_ chat id" },
        "thread_id": { "type": "string", "description": "omt_ thread or om_ root" }
      }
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
    "tier": { "type": "string", "description": "role; replaces launcher/model/effort" },
    "machine": { "type": "string", "description": "computer name/id" },
    "cwd": { "type": "string" },
    "permission_mode": {
      "type": "string",
      "description": "plan/default (asks)/acceptEdits/auto/bypassPermissions"
    },
    "run_now": { "type": "boolean", "description": "needs no `at`" },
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
    }
  }
}
```{{end}}
