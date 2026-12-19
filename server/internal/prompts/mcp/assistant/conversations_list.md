{{if .Sota}}Find chats by title/tag/last message; newest IDs first, current marked.{{else}}List chats, newest first with IDs, status and previews. Current chat marked.{{template "shared/mcp_language" .}}{{end}}

```json
{
  "type": "object",
  "properties": {
    "query": {
      "type": "string",
      "description": "match title or last message"
    },
    "tag": {
      "type": "string",
      "description": "exact tag"
    },
    "include_archived": {
      "type": "boolean",
      "description": "include archives"
    },
    "include_automated": {
      "type": "boolean",
      "description": "include scheduled/inbox"
    },
    "former_main": {
      "type": "boolean",
      "description": "Main only: replaced main chats (max 10); IDs/times."
    },
    "limit": {
      "type": "integer",
      "description": "default 30, max 100"
    },
    "scope": {
      "type": "string",
      "enum": [
        "own",
        "space",
        "main",
        "all"
      ]
    },
    "space": {
      "type": "string",
      "description": "slug for scope=space (default scope: own)"
    }
  }
}
```
