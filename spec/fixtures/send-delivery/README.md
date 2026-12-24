# Was the owner's message delivered?

`delivery.json` is one set of cases for the hub, the web app and the iPhone app. The hub decides, the apps only show it.

- `verdicts`: what `GET /api/v1/ops/{id}` says in `delivered` for a message, from the stored operation (`op`) and the
  send's own record (`send`; `landed`: the computer found the message in the transcript; `queue`: where the computer
  says a message it queued stands). `none` alone lets the same id be sent again. `held`: a queued message is still on
  its computer, which will put it in or say that it did not. Read by
  `server/internal/hub/clientop/delivery_test.go`, which also checks the `state` an older app reads.
- `clients`: what an app shows for such a receipt: `sent`, `kept` (the manager sends it by itself), `waiting` (no
  notice yet), `in_doubt` (the notice with Check) or `failed`. A receipt without `delivered` is an older hub's: the
  answer it recorded (`result`, its `body` in base64) says `yes` or `none`, else the operation's `state` does. `stays`: a
  sent message's bubble does not go after its minute without a copy in the transcript; the app asks again instead.
- `timelines`: a send from its own answer through the receipts read after it (the last one repeats). No step sends the
  message again.
- `recheck_seconds` / `recheck_for_seconds`: when an app asks again by itself (the last gap repeats) and for how long.
- `quiet_after_seconds`: how long after a confirmed send its progress line may stay with nothing more heard. It then goes;
  it never turns into the notice.

The web reads it in `web/src/lib/send-delivery.test.ts`, the iPhone app in `apple/PersonaTests/SendDeliveryTests.swift`.
