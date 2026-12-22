Create, list, pause, resume, or delete deterministic watch rules over mail, Lark, GitHub, and subscriptions so incoming events match without model polling. Prefer this over `schedule_followup` (`every`) for watching external messages. On create, choose `on_match` explicitly (no default): `notify` pushes source, sender, title, and link directly with zero model calls when the owner only needs to know it arrived; `wake` wakes this or a new conversation to read, summarize, or follow up. Rules stay active until paused or deleted (`one_shot: false` default); set `one_shot: true` only when the owner asked for just the next match. Read-only creates, resumes, pauses, and deletes apply directly without a phone confirmation card. On a Lark source, optional `ack_text` is one fixed sentence the hub sends unchanged, as the owner, into the Lark chat or topic of each match with no model call; a create or resume that carries it always shows the owner a confirmation card (`user_requested` cannot skip it), and it replies at most once per chat or topic per hour and at most 10 times per hour per rule.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "properties": {
    "action": {
      "type": "string",
      "enum": [
        "create",
        "list",
        "pause",
        "resume",
        "delete"
      ]
    },
    "watch_id": {
      "type": "string",
      "description": "Watch rule ID from create or list (required for pause, resume, or delete)."
    },
    "title": {
      "type": "string",
      "description": "Short plain-language label shown to the owner."
    },
    "external_ref": {
      "type": "object",
      "description": "Source to watch. Mail: provider mail with channel set to the account ID from mail_accounts (optional container mailbox). Lark: provider lark with optional container {kind: chat, id: oc_... or numeric chat ID} and item thread. GitHub: provider github with optional container {kind: repository, id: owner/repo} and item pull_request/issue. Subscription: provider subscription with optional container {kind: source, id: <source_id>}.",
      "properties": {
        "provider": {
          "type": "string",
          "description": "mail, lark, github, or subscription"
        },
        "channel": {
          "type": "string",
          "description": "Account or instance (required for mail)."
        },
        "container": {
          "type": "object",
          "properties": {
            "kind": {
              "type": "string"
            },
            "id": {
              "type": "string"
            }
          },
          "required": [
            "kind",
            "id"
          ],
          "additionalProperties": false
        },
        "item": {
          "type": "object",
          "properties": {
            "kind": {
              "type": "string"
            },
            "id": {
              "type": "string"
            }
          },
          "required": [
            "kind",
            "id"
          ],
          "additionalProperties": false
        }
      },
      "required": [
        "provider"
      ],
      "additionalProperties": false
    },
    "senders": {
      "type": "array",
      "items": {
        "type": "string"
      },
      "description": "Match events from any of these senders (email, name, or sender ID)."
    },
    "keywords": {
      "type": "array",
      "items": {
        "type": "string"
      },
      "description": "Match events whose title or text contains any of these keywords."
    },
    "content_regexes": {
      "type": "array",
      "items": {
        "type": "string"
      },
      "description": "Match events whose title, message text, quoted reply, thread root, or recent direct-chat context matches any of these RE2 regular expressions (up to 16 patterns, 512 bytes each)."
    },
    "url_regexes": {
      "type": "array",
      "items": {
        "type": "string"
      },
      "description": "Match events whose primary or extracted URLs match any of these RE2 regular expressions (up to 16 patterns, 512 bytes each)."
    },
    "mentions": {
      "type": "array",
      "items": {
        "type": "string"
      },
      "description": "Match any of: me (the owner is @-mentioned), all (@all), dm (a direct one-to-one chat with a person, which has no @), or @handle. Use [\"me\", \"dm\"] for \"@me or a direct message\"."
    },
    "kinds": {
      "type": "array",
      "items": {
        "type": "string"
      },
      "description": "Match events whose structured source kind equals any of these exactly, case-insensitively (for example review_requested, comment, mention). Empty or omitted matches every kind."
    },
    "chat_kinds": {
      "type": "array",
      "items": {
        "type": "string",
        "enum": [
          "direct",
          "group",
          "thread",
          "channel",
          "bot"
        ]
      },
      "description": "Match only these chat shapes (direct, group, thread, channel, or bot)."
    },
    "at_me": {
      "type": "boolean",
      "description": "When set, require the owner to be directly @-mentioned (true) or not directly @-mentioned (false)."
    },
    "exclude": {
      "type": "object",
      "description": "Optional exclusion predicates evaluated before positive filters; matching any exclusion skips the event.",
      "properties": {
        "chat_kinds": {
          "type": "array",
          "items": {
            "type": "string",
            "enum": [
              "direct",
              "group",
              "thread",
              "channel",
              "bot"
            ]
          }
        },
        "at_me": {
          "type": "boolean"
        },
        "senders": {
          "type": "array",
          "items": {
            "type": "string"
          }
        },
        "keywords": {
          "type": "array",
          "items": {
            "type": "string"
          }
        },
        "content_regexes": {
          "type": "array",
          "items": {
            "type": "string"
          }
        },
        "url_regexes": {
          "type": "array",
          "items": {
            "type": "string"
          }
        }
      },
      "additionalProperties": false
    },
    "on_match": {
      "type": "string",
      "enum": [
        "notify",
        "wake"
      ],
      "description": "Required on create (no default): notify pushes directly with zero model calls; wake wakes a conversation to read and follow up."
    },
    "one_shot": {
      "type": "boolean",
      "description": "Default false (standing until paused or deleted). Set true only when the owner explicitly asks for just the next match."
    },
    "instruction": {
      "type": "string",
      "description": "Optional note for wake explaining what to check or do when matched."
    },
    "new_conversation": {
      "type": "boolean",
      "description": "For wake: start a new conversation instead of waking this one."
    },
    "ack_text": {
      "type": "string",
      "description": "Optional, Lark sources only. One fixed sentence sent unchanged, as the owner, into the Lark chat or topic of each match: 1-200 characters, a single line, no @ mention markup. A create or resume that carries it always shows the owner a confirmation card; user_requested cannot skip it. At most one reply per chat or topic per hour and at most 10 per hour per rule."
    },
    "status": {
      "type": "string",
      "enum": [
        "active",
        "paused",
        "completed"
      ],
      "description": "Optional status filter for list."
    },
    "user_requested": {
      "type": "boolean",
      "description": "Optional; read-only watches need no card (ack_text still needs one)."
    }
  },
  "required": [
    "action"
  ],
  "additionalProperties": false
}
```
