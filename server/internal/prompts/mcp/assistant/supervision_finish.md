{{if .Sota}}Finish a supervision wake-up: silent if nothing to show, or user quietly (shown cannot become silent). A silent finish ends the turn: call it last, write nothing after it.{{else}}Finish a supervision wake-up without cluttering the main chat. visibility="silent" ends the turn: call it last, with a short summary, and write nothing after it. The folded record shows the summary, unpushed and expandable. Use visibility="user" to show without notification; notify_user, ask_user and task_review cards promote it, and a promoted turn cannot be silent again. Only for supervision-triggered turns, not normal messages.{{template "shared/mcp_language" .}}{{end}}

```json
{
  "type": "object",
  "required": ["visibility", "summary"],
  "properties": {
    "visibility": {"type": "string", "enum": ["silent", "user"]},
    "summary": {"type": "string", "minLength": 1, "maxLength": 1000}
  },
  "additionalProperties": false
}
```
