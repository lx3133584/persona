# Codex speed fixtures

Which speeds a Codex conversation can be switched to, which a new one can start at, and what each sends as
`service_tier` (`docs/protocol/protocol.md` "Agent start speed", `docs/integrations/codex.md`). The web runs
`cases.json` in `web/src/lib/session-speed.test.ts` and, for `conversations`, through its model panel
(`web/src/views/chat/AssistantModelPill.test.tsx`); iOS in `apple/PersonaTests/SessionSpeedTests.swift`. Launchers and
models are made up. New Agent's starts are in [new-agent](../new-agent/README.md).

- `switch`: a running conversation. `tiers` is its `service_tiers` and `service_tier` what it runs at (`""`: not said).
  `options` are the choices in order, each a speed and the tier it sends; `selected` the one marked (`""`: none).
- `start`: a new conversation on a model with those `tiers`, on a hub with `assistant_start_service_tier`.
- `conversations`: a new Persona conversation from its page. `default` is what Main chat's default runs, `models` each
  launcher's list. `steps` run in order: `model` (`launcher` and `model`), `effort` and `speed` (`value`). `offered` are
  the speeds to pick at the end and `expected` the start's fields, `""` where one is not sent.

`web_service_tier` is what the web sends where it means to differ. A model picked in its panel shows Standard and names it,
even over a faster speed set in Codex (#32546). The phone starts on **Use Launcher's** and names a speed only when one is
picked.
