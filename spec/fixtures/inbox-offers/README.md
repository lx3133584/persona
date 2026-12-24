# Inbox offers fixtures

These cases pin what an Inbox item offers the user, as its manager decides it once for every client (#19151,
`schema/wire/inbox-offers.schema.json`, `docs/assistant/inbox.md` "Item actions"). The Go adapter
(`server/internal/assistant/inboxoffer/inboxofferadapt`) is driven by each `input` and must write each `expected`.

- `items.json`: `input` is the item as the reply route sees it (`channel`: `connector` takes replies, `connector_closed`
  takes none, `chat` is a chat, document or post through the extension that took Lark over, `mail`, `none`).
  `expected.offers` is the item's `can_reply` and `can_draft`; the second is always false since the AI twin was retired.
- `suggestions.json`: `input` is a suggestion's `kind` and `handback`; `expected.offers.actions` is its card's buttons in
  order.
- `handoff.json`: `input` is the request's language, whether to include conversation overflow, and each computer (its
  name, whether it is online, its sessions as the apps get them). `expected.handoff` has the localized presets and the
  newest eligible destinations. Agents and conversations have independent overflow counts.

Managers that predate an offer omit its fields. For conversations, an absent field gives the picker no existing choices.
