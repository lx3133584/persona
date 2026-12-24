For an Inbox `item` handed to this conversation (+`event_id` if routed): submit recap & 1 suggestion (replaces prior; sent verbatim). `kind`: `reply` user draft (no 【…】; unknowns in `note`; Feishu `mentions` `{id,name}`+`@name`; `changes`); `agent` prompt `text` (new: `machine`,`cwd`,`tier`,`model`,`readonly`; reuse: `machine`,`session`); `conclusion` (`text`,`outcome` `fyi`|`done`). `handback` returns here. `recap` ≤600c, `title` (no chats/people; skip mail/docs/PRs/issues), `summary` (1-line ask), `note` (1-2 lines), `links` ≤5 `{title,url}` http(s), `related`. No `kind`: `follow` (`target_kind`: `counterparty`|`task`|`external_entity`; `task_id` def 72h; `external_ref`,`who`,`next`,`check_at`/`check_in` 30m-14d, def 24h). `reported` `{text,by}`: done (`agent`|`assistant`, ≤120c, open). {{template "shared/visible_write_entities" .}} {{template "shared/visible_write_im" .}}{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "required": ["item"],
  "properties": {
    "item": {
      "type": "string"
    },
    "event_id": {
      "type": "string"
    },
    "kind": {
      "type": "string",
      "enum": ["reply", "agent", "conclusion"]
    },
    "text": {
      "type": "string"
    },
    "note": {
      "type": "string"
    },
    "links": {
      "type": "array",
      "maxItems": 5,
      "items": {
        "type": "object",
        "required": ["url"],
        "properties": {
          "title": {
            "type": "string"
          },
          "url": {
            "type": "string"
          }
        }
      }
    },
    "handback": {
      "type": "boolean"
    },
    "outcome": {
      "type": "string",
      "enum": ["fyi", "done"]
    },
    "recap": {
      "type": "string"
    },
    "reported": {
      "type": "object",
      "required": ["text"],
      "properties": {
        "text": {
          "type": "string"
        },
        "by": {
          "type": "string",
          "enum": ["agent", "assistant"],
          "default": "assistant"
        }
      }
    },
    "title": {
      "type": "string"
    },
    "summary": {
      "type": "string"
    },
    "follow": {
      "type": "object",
      "properties": {
        "target_kind": {
          "type": "string",
          "enum": ["counterparty", "task", "external_entity"]
        },
        "task_id": {
          "type": "string"
        },
        "external_ref": {
          "type": "string"
        },
        "who": {
          "type": "string"
        },
        "next": {
          "type": "string"
        },
        "check_at": {
          "type": "string",
          "format": "date-time"
        },
        "check_in": {
          "type": "string"
        }
      }
    },
    "machine": {
      "type": "string"
    },
    "session": {
      "type": "string"
    },
    "cwd": {
      "type": "string"
    },
    "tier": {
      "type": "string"
    },
    "model": {
      "type": "string"
    },
    "readonly": {
      "type": "boolean"
    },
    "related": {
      "type": "array",
      "items": {
        "type": "string"
      }
    },
    "mentions": {
      "type": "array",
      "maxItems": 100,
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["id", "name"],
        "properties": {
          "id": {
            "type": "string"
          },
          "name": {
            "type": "string"
          }
        }
      }
    },
    "changes": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["ref", "field", "value"],
        "properties": {
          "ref": {
            "type": "string"
          },
          "field": {
            "type": "string"
          },
          "value": {
            "type": "string"
          }
        }
      }
    }
  }
}
```
