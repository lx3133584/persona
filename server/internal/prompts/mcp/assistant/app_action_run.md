Do one app action on one object because the user asked for it, with the names and ids `app_action_find` gives. Deleting something waits on a card only the user can allow; do not ask them again in the chat. `result` is `done` (`undo` is the call that leaves it as it was; without one, do not say that you can undo it), `not_done` (nothing changed; `reason` says why: tell the user, and do not look for a way around it) or `unknown` (it may have happened: look with `app_action_find`, tell the user what you see, and never run it again by yourself).{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "required": ["action", "id"],
  "properties": {
    "action": {
      "type": "string",
      "description": "The action's name, such as conversation.pin"
    },
    "id": {
      "type": "string",
      "description": "The object's id"
    },
    "version": {
      "type": "string",
      "description": "The item's version as listed (required to file an Inbox item)"
    }
  }
}
```
