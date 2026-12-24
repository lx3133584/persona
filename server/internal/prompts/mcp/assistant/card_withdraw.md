Take back a card you put to the user once it is wrong, outdated or unneeded; to correct it, ask again. `card`: `ix_…`, `plan_…`, `feed_…`, or a decision's `todo_…@…`. `reason`: one plain sentence the user reads. Also for one an Agent you lead is stuck on.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "required": ["card", "reason"],
  "properties": {
    "card": {"type": "string"},
    "reason": {"type": "string"}
  }
}
```
