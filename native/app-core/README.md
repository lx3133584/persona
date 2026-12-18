# Persona's shared client core

One Rust library under the iOS app. Design, decisions and phases:
[the plan](../../docs/plans/plan-rust-core.md) (#6793). Phase 1 is #6871.

## Layout

| Crate | What it is |
| --- | --- |
| `persona-core` | Pure logic: no IO, no clock, no FFI, no `unsafe`. It holds `continuity`, `sync`, `transport` / `wire_envelope`, `sort` / `state` / `recents`, `turns` / `task_index` / `viewed_images`, `answer`, `stream_chunks` and the bounded `stream_repair` slices. Each implements only the fixtures and source-derived behavior listed below; no domain is a complete client UI model. |
| `persona-core-runtime` | Runs `persona-core` on one worker thread. `dispatch` is lock-free on the caller: it pushes an encoded action onto the worker's channel, with the pending count and stop flag in atomics. The worker applies actions, sends requests to the client and builds each chat's patch. `changed` wakes the client once per batch, and the client pulls the patch with `drain`. `wire` holds every type that crosses the boundary. |
| `persona-core-ffi` | The entry points, built as `libpersona_core`: C functions for Swift (`include/persona_core.h`). |
| `persona-core-typegen` | Generates Swift codecs for the `wire` types in `apple/Packages/PersonaCore`. |

The hub's item fields are preserved in `ListOp::Insert` / `ListOp::Update`, including supervision promotion retained by
iOS. An updated item keeps its stable list identity instead of becoming a remove/insert pair. Wire and snapshot parsing
share first-value-wins handling of repeated keys without normalizing those original item bytes; #8227's restoration
defect is fixed by #8922, with round-trip and parser regressions in `cargo test`.

## Current boundary evidence (#9236)

| Domain | cargo test | C ABI | SwiftPM |
| --- | --- | --- | --- |
| `sync` | [10 iOS-derived cases / 120 steps](../../spec/fixtures/sync-driver/README.md): single-group reconnect backoff, event cursor and lifecycle (#9783) |  |  |
| `continuity` | 38 cases / 94 steps, including #8227 duplicate-key snapshot restoration | Generic runtime C ABI is linked and exported; fixture replay is through SwiftPM | Full corpus through the real C XCFramework on macOS (#7160, #8972); native Store replay also exists |
| `transport` / `wire_envelope` | 17 wire cases plus the 64 source-derived Envelope cases and nested-scalar regressions (#8955, #8995, #9082, #9187) | Partial: `persona_core_transport_frame` covers the shared-scalar gate and Other routing, not the complete wire corpus | No raw-transport Swift binding/replay implemented; generic action codecs are not a full wire replay |
| `sort` / `state` / `recents` | 60 sort, 13 state and 21 recents cases; 23 `agent-view` cases through the old-hub AgentView fallback (`state::legacy_views`) and the sort's five-phase mode (`settings.agent_view`, #15397 P5d) | Sort smoke; recents 11 conversation + 10 setup (#9654); state not implemented | Sort 60 on macOS (#9110); state/recents not implemented |
| `turns` / `task_index` | 57 static turn cases and five task-index cases + receipt; four operation cases have host-JNI coverage | Turns 57; task index 5 + receipt | Turns 57; task index 5 + receipt on macOS (#8952) |
| `answer` | 15 question + 9 recommendation cases (#9233), including newline / NBSP / TAB trimming, and the draft each click leaves (#9238) | Full 15 + 9 | Full 15 + 9 on macOS (#8952 plus #9233) |
| `stream_chunks` / `stream_repair` | Split 21; repair covers fence, table, final-marker, inline, math-end and plain-open-fence source-derived assertions | Split 21; repair 80 complete objects (#9241); plain fence 5 explicit + 31 boundary (#9563) | Split 21 on macOS; repair not implemented |
| `viewed_images` | Source-derived ordinary/folded leaf and turn ownership | Ordinary + folded complete objects (#9017) | 28 complete objects + 8 no-line boundaries on macOS (#9237 / #9246) |

## Build and test

Needs rustup; `rust-toolchain.toml` pins the compiler.

```sh
cargo test --locked                                # unit tests and the shared fixtures, directly and through the runtime
cargo run --locked -p persona-core-typegen          # regenerate the Swift codecs after changing a wire type
cargo run --locked -p persona-core-typegen -- --check
cargo build --locked --release -p persona-core-ffi # libpersona_core.{a,so,dylib}
bash scripts/test-c-abi.sh                        # independent C11 client + dynamic C exports (Linux)
```

`scripts/ci/core.sh` runs all of these, plus formatting and clippy. On Linux, `scripts/test-c-abi.sh` compiles
`tests/c_abi_smoke.c` as a separate C11 client against the checked-in header, dynamically links it to the exact release
`libpersona_core.so`, and checks that the header's declared functions have dynamic exports. The client replays the
unchanged fixtures through every pure C projection: sort's `empty_list` and the three iOS-derived held cases (#9033),
`persona_core_project_answer` and
`persona_core_display_answer` for all 15 question + 9 recommendation cases (complete conditional expected objects,
invalid page/option and the U+200B boundaries), `persona_core_project_stream_chunks` for all 21 complete
`{done, tail}` objects, `persona_core_project_stream_repair` (#9241) for 22 fence + 19 marker/boundary + 39
table/boundary complete `{repaired, end}` objects stated independently from the Apple tests/source and existing JNI
replay. The separate `persona_core_project_plain_open_fence` (#9563) replays #9515's five explicit Apple assertions
and 31 source-derived controls through complete `{text}` objects and wrong-expectation controls, including Unicode
whitespace, exact drawn predicates and malformed input.
`persona_core_project_turns` for all 57 static cases with the checked-in current-iOS overlay
applied by the client (73 complete turn objects across the 54 non-empty cases), and
`persona_core_project_task_index` for all five complete expected objects plus the background receipt, and
`persona_core_project_viewed_images` (#9017) for the complete post-overlay ordinary viewed line and a source-derived
folded line, plus `persona_core_transport_frame` for the shared-scalar Envelope gate and Other routing (20 named
refusals). The latter is not the full 17-case wire corpus. `persona_core_project_recents` (#9654) dispatches the
existing fixture-facing operations and compares all 11 conversation + 10 setup complete expected objects directly
from the unchanged JSON. The shown operation receives its existence predicate as an explicit `existing` string list;
there is no storage or clock. Expected objects
are compared completely after a canonical re-serialization (sorted object keys, exact array order and scalars);
exact-name manifests, malformed-input empty buffers and a deliberately wrong expected object are checked per domain.
A missing fixture, client source or release library fails rather than skips. This proves a real C compiler/linker can
consume the C ABI; it is not a Swift importer, Apple ABI, NAPI/HAP, physical-device or performance test. Generated
inputs and the executable stay under the ignored `native/app-core/target/` directory.

## iOS production DEBUG continuity shadow (#8970)

The iOS `ChatStore` remains the authoritative production implementation behind its continuity adapter. DEBUG mirrors
its immutable inputs into the real C core on a private serial queue, applies each drained patch and compares decoded
items and continuity state. The mirror covers the native cached snapshot, prefetch and reload-retention semantics,
older pages and independently opened folds. Core effects never reach transport. A patch is a delta, not a snapshot;
scheduling-only inputs must not clear its state by draining without applying it.

Diagnostics contain only the domain, rule and input shape (kind, counts and presence flags). They never contain item
JSON, message text, identifiers, history or sequence values. DEBUG uses the mirror by default, with
`-showContinuityShadow NO` to turn it off and `YES` to opt in for performance A/B; Release has neither the mirror nor
the switch. Optimized simulator evidence is labelled as such and is not a physical-device acceptance.

## iOS Agents-list adapter and sort shadow (#9058)

`AgentSortProjectionAdapter` returns the existing Swift `AgentListProjection`; there is no Rust production-selection
path. `-showAgentSortShadow` is opt-in in DEBUG only. The observer waits for the published structural revision, takes
the cache's immutable input and already-computed projection, then submits at most one running and one pending comparison
to a utility queue. Presentation folds, including `TabPanes` tabs, are not part of the production cache key and never
rebuild or reorder its result. JSON conversion, C ABI invocation and typed output comparison happen off the main actor,
not in a view body. Reports contain only the domain, a rule, enum values and counts/flags, including a periodic compared
count; never titles, identifiers, paths, query text or exception messages.

The shared `agents_list` fixture contract remains unchanged. `presentation_rows` is a separate opt-in for the compact By
Project tab rows (#9292), and the adapter passes the production-prepared parent rows, nested-row counting flags and
folded-child counts (#9136). The core applies the production `multiHub` / selected-`hub` setting before counts and quick
filters, retaining hub-qualified paths when two hubs have the same machine/session short ID. One frozen `now` drives both
sides of explicit `since:` and inferred Search as Code windows; timestamps retain fractional seconds.
The adapter preserves the production filtered traversal for `unread_shown`, independently of By Project display order.
Compact presentation rows reuse the computed group order rather than session-ID input order (#9335).
The core also projects iOS's Title, Conversation, User, Assistant and Errors scopes, prose-only reply text, all four error
reasons, dedicated machine/harness/project/model/pin settings and Search as Code heuristics (#9110). The adapter supplies
`goal.objective`, `todo.title`, `work.line` and the prepared flattened CodexTasks descendants as `search_subtasks`; a matching
descendant admits its root without becoming a separate row or count. These 27 independently derived cases extend the shared
corpus to 60 complete `agents_list` projections without changing any older expected object. Unsupported grouping and source
quick filters are still explicitly reported, not silently treated as parity.
With `inventory`, the core returns `filtered` and `unpinned` root ids independently of renderable groups. A nested row
that admits the query retains its prepared parent through `nested_match`; an unregistered-machine session stays in the
inventory without inventing a machine section. The DEBUG comparison consumes these arrays directly, and legacy fixture
outputs omit them unless requested (#9221). This is a DEBUG shadow, not approval to replace Swift with the core.

## Rules

- **A wire type change ships with its regenerated codecs.** Never edit generated files by hand.
- **Fixtures come first.** A rule changes in `spec/fixtures/<domain>`, then here; expectations are never generated from
  this code.
- **Text is out of scope.** No user-facing text: the core returns codes and enums, and each client words them from its
  own localization resources.
- **The main thread stays cheap.** Calls a client makes on its main thread (`dispatch`, `drain`) never do work that grows
  with a chat; that work belongs to the worker.

## Transport decoding

`persona_core::transport` turns the bytes the host received into the values `continuity` takes (the plan's decision 2:
JSON is decoded once, in Rust). `Action::WirePayload` carries the bytes (below); no production client sends them yet.

| Function | Payload | iOS type it follows |
| --- | --- | --- |
| `decode_latest` | the latest page or an older page of `GET …/items` | `APIClient.ItemsResponse` |
| `decode_newer` | a catch-up page (`after_seq`) | `APIClient.NewerResponse` |
| `decode_range` | a page of an opened fold | `Range` in `APIClient.foldedWork` |
| `decode_frame` | a WebSocket frame: `Frame::Items`, or `Frame::Other` for any other type | `ServerEvent.decode` and its `Envelope` |

- Each item's JSON is kept byte for byte; only the keys the core's rules use are read.
- A refusal is a `DecodeError`: a reason code (`invalid_utf8`, `truncated_json`, `malformed_json`, `not_object`,
  `missing_key`, `wrong_type`, `bad_item`) and a detail made of positions and protocol key names. It never repeats
  payload content. One refused item refuses its page, named by the index of the first one.
- A key that appears more than once keeps its first value, as Foundation's keyed container does.
- `cargo test` replays the 17 wire cases these decoders own (`spec/fixtures/wire`: `items.json`, `item_events.json`
  and the `items` events of `compatibility.json`), all of them accepted payloads, and rebuilds every payload step of
  the continuity corpus from bytes, comparing the step and the state with the hand-built batch. Of the 79 expected
  fields of those cases, 52 are values the decoder produced; 25 are item fields the core does not read, compared with
  the item's kept JSON, and 2 are the frame's type.
- The refusal rules are tested by the crate's unit tests: every key a decoder reads, with every kind of wrong value.

### Source-derived WebSocket Envelope projection (#8955)

`persona_core::wire_envelope` is a pure diagnostic projection of the narrow current-iOS slice in
`spec/fixtures/wire-envelope`: the shared scalar and raw-JSON envelope keys, `mesh` / `fleet` tolerance, unknown
types, and routing requirements for `hello`, `inbox`, `items`, `fleet`, `screen` and `sessions_list`. It returns
accepted, ignored or dropped with the documented projected fields; known event types outside that set return
`out_of_scope`, never an assumed acceptance. It does not route an event, publish a patch or replace `decode_frame`.
The existing continuity transport behavior and its known differences are unchanged.

All 64 complete expected objects were hand-derived from the Swift sources cited per case, including duplicate keys
whose input reaches the decoder as raw source text. The Rust tests replay the same file and expectations and check
malformed input and a wrong expectation. Integer spellings, encodings, unprojected nested models, raw `JSONValue`
extreme floating-point behavior and full Item / Fleet models remain explicitly limited in the domain README.
Neither replay executed Swift, iOS, a simulator, a production adapter or a physical device.

It does not match iOS everywhere. The module's documentation has the full list; in short:

- **Shared scalar / raw-JSON Envelope keys are checked before routing (#8995).** iOS decodes its shared `Envelope`
  before choosing an event. `decode_frame` now rejects a wrong-typed known scalar, list shape or raw `JSONValue`
  number even when another event owns the key (`rows`, `features`, `state`, `backlog`, `args`, …). An unknown event
  type remains `Frame::Other`; it is not treated as a continuity event. The #8955 source-derived fixture replays this
  production gate, and the independently compiled C ABI checks its selected
  refusals. The C path does not replay the full wire corpus.
  The production Item JSON and exact `bad_item` locations are unchanged; `dispatch` still only queues bytes.
- **Nested structs the core does not read.** iOS refuses a payload when an item's `image`, `task`, `compact`,
  `injected` or `model_refusal`, or a fold's `images` or `tasks`, fails to decode. The core accepts it.
- **Number spellings the hub never writes.** The core takes integer literals only and refuses `8.0` or `8e0`, which
  Foundation reads as 8. Reading an integer through a double exactly needs `serde_json`'s `float_roundtrip`
  reader, which added 33,328 B to the stripped x86_64 host library (741,032 B to 774,360 B) when measured.
- **Encoding and kinds.** The core takes only UTF-8 without a byte order mark, and keeps an unknown item `kind` as
  the hub wrote it.

The same decoders are reached by `Action::WirePayload { chat, payload }` (`persona-core-runtime`'s `wire`): a
`Payload` is one response body or WebSocket frame as received, and its variant says which request it answers
(`Latest`, `Newer`, `Reloaded`, `Older`, `Range`, `Frame`). Decoding happens on the worker, never in `dispatch`; a
`Frame` of another type is ignored and one iOS would drop is dropped without an error. A refused page is an
`Effect::Rejected` whose reason is a code and protocol key names, never payload content.
`crates/persona-core-runtime/tests/transport_through_runtime.rs` replays the 17 wire cases through it with the JSON
exactly as the files hold it: 32 items checked byte for byte, every case except the opened-fold range page also
compared with the equivalent hand-built `ChatEvent`, plus separate tests that drive a range page into an opened fold
and an older page into history, and refusal, other-frame and dispatch-cost tests.

  - A no-op batch without a span merges rather than clearing existing items; pending patches commit their complete
    state and ops together on drain (#8970, with a new 39th case / 95th step in the shared corpus).
  - The patch also carries `verified` (the chat's items are known complete, the rule Android used to derive per
client), and `acked` (a host's acknowledgement watermark, so an applied no-op is visible). `Action::HubChanged`
settles as if a gap were found, iOS's `settle(.fill)`. Folds are keyed by id and independent: different folds open
and complete in either order, with `fold_id` on the range request, event and payload; a caller that sends no id keeps
the older single-opening behaviour. `RangeFailed { fold_id: None }` cancels **every** opening, so a transport failure
for one of several keyed folds must report its id or the other folds are cancelled too.

Nothing here was executed on iOS. The rules were read from the Swift sources and from swift-foundation's
`JSONDecoder`; the wire cases' expectations are derived from the iOS sources as well (`derived: true`) and are checked
by the hub's golden test and the Android replay, and no iOS test reads those cases yet.
