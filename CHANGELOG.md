# Changelog

## Unreleased

- Added the Client static reasoning-boundary evidence
  (`thinking_boundary_test.go`): the shared contracts event vocabulary is
  pinned as a closed 13-event set with no reasoning/thinking event, exported
  Client payload/history/result types declare no reasoning/thinking field or
  JSON tag, injected unknown reasoning fields in ordinary history, read and
  refusal answers are ignored, and a scan of production Go sources plus
  production web resources reports zero reasoning/thinking tokens (31 files at
  this snapshot; the test asserts the scan is non-empty and includes key
  production files). Static boundary only: no wire change, no field removal
  and no new public reasoning surface; `RunEvent.Payload` stays an opaque
  passthrough.
- Wired the client's run state and event vocabulary to the shared
  `github.com/VERA-Toolkit/VERA-Core/contracts` package, including the
  `context.compacted` and `context.compaction_failed` events. Unknown
  non-terminal event types now pass through without ending the stream, while
  only known terminal events end it; envelope validation is stricter (required
  `turn_id`, `event_id == run_id:seq`, RFC 3339 `at` when present and valid JSON
  `payload`), and the existing seq gap, dedupe and truncation rules are kept.
- Review evidence kinds and accept/reject validation now derive from the same
  shared contracts package, and `ReviewCandidateKey` aliases its contract shape
  without changing the review wire fields or local packet rules.
- Added session rename from the page. The local host exposes same-origin
  `PATCH /api/sessions/{id}` and forwards only `title`/`expected_version` to the
  Agent's rename route with the pinned instance, passing the Agent's
  `renamed`/`gap`/refusal answer through unchanged (including `409
  conflict/title_version_mismatch`). Title and precondition are validated
  locally before any request (1-80 code points, one line, no control
  characters, no surrounding whitespace; a non-negative int32 version), so an
  unusable request never reaches the Agent and a failed rename is never faked.
  The page trims surrounding whitespace before saving and refuses an empty,
  whitespace-only, over-long, multi-line or control-character title without
  sending it.
  The page adds an inline editor from the session list and the conversation
  heading (Enter saves, Escape cancels), updates the list and heading
  optimistically, replaces the preview with the Agent's title/version on
  success, rolls back with the reason on refusal/gap/conflict/unknown, and asks
  for a refresh on a version conflict. An unbound draft is not renameable
  (it has no Agent session), and no title is written to local storage or the
  client store: the Agent stays the title authority. No new dependency; no
  model or tool call.
- Fixed the inline rename editor across a session switch: loading another
  session closes the editor and clears its input, and a save whose session is
  no longer selected is discarded before any request, so Enter can never rename
  the session the user just left. The optimistic/rollback/conflict behavior is
  unchanged.
- Raise the review request and Agent response bounds to 4 MiB: the 1 MiB
  manifest plus the 256 KiB evidence content can expand to six bytes per content
  byte under JSON escaping, so the former 2 MiB bound could refuse a packet whose
  classes were all within their own bounds. A shared cross-repo bounds contract
  pins every bound, and the library bounds are asserted against it.
- Local Go module bootstrap.
- Added the SQLite-backed local client store with a host-exclusive lock,
  format/version validation and transactional writes.
- Added the thin store-before-send layer: typed `assoc:v1:` records, a closed
  pending/sent/accepted/failed/unknown state set, a loopback-only HTTP client for
  the Agent routes it uses, and identity lookup instead of blind resend when the
  result is unknown.
- Split "definitely refused" from "outcome unknown" by the closed tables: 429
  `capacity_denied`/`resource_denied` is a terminal denial, while 503/504,
  `unavailable` and any unclassifiable answer make the association unknown and
  keep it reconcilable. The association also records the non-secret target agent
  and scope, and `last_error` is bounded to one line on every branch.
- Classify by status class instead of a body word list: any 4xx (including a
  `400 invalid`) is a definite refusal with no lookup, a `409` is the
  same-identity conflict with its closed reason, 429 is always final, and 5xx
  stays unknown and reconcilable.
- 408 Request Timeout and 499 are excluded from that refusal class: both can
  arrive after the request was received, so they become unknown and are
  reconciled by one identity lookup instead of being called failed.
- Added the development-only local web host (`cmd/vera-client-host`,
  `internal/hostapi`, one embedded page) with same-origin `/api/*` routes for
  create/list/get/input/lookup on `127.0.0.1` only.
- Added the three directory routes and creation-identity lookup to the loopback
  HTTP client, without changing the send path or duplicating the wire.
- Added durable `create:v1:<operation_id>` and `state:v1:<session_id>` keys so a
  page reload recovers known creation and input identities instead of creating
  new ones; no schema change and no store enumeration.
- Added one bounded `index:v1:create:unresolved` key for discoveries the browser
  lost. The creation record and index are written before the request (index
  failure sends nothing), a full index refuses new creations with
  `500 not-sent`/`creation_index_full` instead of evicting, creation/index
  read-modify-write is serialized, and terminal records free their slot. The page
  lists unresolved operations and looks them up through the read-only
  `GET /api/lookup?kind=session-create`, which never resends a creation.
- New sessions are local drafts: `POST /api/sessions` writes a durable
  `draft:v1:` record and contacts no Agent. Unbound drafts are listed as new
  sessions, are selectable and survive a restart; the first input is one
  `POST /sessions/inputs` with `target.mode="new"` that forms the Agent session
  and binds the draft to the returned session id. The first-input operation id is
  stored on the draft, so a retry, a restart or a lost receipt reconciles the
  same identity instead of forming a second session.
- Refined the draft lifecycle: a definite first-input refusal releases the
  stored identity and records `last_refusal`, so a corrected retry may use a new
  operation id, while a sent/unknown outcome stays pinned and changed content is
  a conflict. The list returns local drafts with an `agent_error` when the Agent
  page is unavailable instead of hiding them behind a 502, and an unreadable
  draft index is reported separately as `drafts_error`. Draft ids are validated
  as one path segment.
- Added the M1 turn/run seam to the library: explicit turn start that references
  an accepted `input_operation_id` (idempotent, no content resend), per-run SSE
  consumption with seq ordering/deduplication, terminal handling and a truncated
  (unknown) result for an EOF without a terminal event, `Last-Event-ID`/
  `after_seq` resume with a classified `resume_unavailable` answer, idempotent
  Stop with stop-requested/stopped/already-finished/stop-unknown kept apart, and
  bounded run/history reads. No new dependency, no model/tool/Router code and no
  WS/WSS.
- Added the M3 human-review decision seam (#287): `POST /review-decisions` and
  `GET /review-decisions` forwarding on the loopback host, with the five
  mandatory evidence classes requiring both an opaque reference and bounded
  content (64 KiB per class, 256 KiB total) for an accept, byte-for-byte
  candidate-manifest forwarding (the page embeds the pasted text instead of
  JSON.parse/stringify re-encoding it), created/replayed/conflict outcomes, and
  a by-candidate read that reports the Agent's `found`/`gap`; `stale` is derived
  from one bounded history read when the Agent answers gap. The history page is
  a summary page (decision facts, candidate key, `evidence_count`; no candidate
  manifest or evidence content), so the 4 MiB Agent read bound is never hit by a
  truncated page. The page shows the candidate manifest and, for each class, the
  recorded reference and content; review reads and writes add no model/tool call.
  No new dependency.
- Fixed the review read-back display: a history/stale summary row is rendered
  from `evidence_count` and labelled as a summary instead of claiming the
  decision recorded no evidence, and a class's second and later references are
  shown as sharing the class content instead of as a class with no recorded
  content.
- Added the same five M1 routes to the local host (`POST/GET
  /api/sessions/{id}/turns`, `GET /api/runs/{id}/events`, `POST
  /api/runs/{id}/stop`, `GET /api/runs/{id}`) as same-origin forwards, with a
  transparent SSE proxy that never synthesizes a terminal event and clears the
  server write deadline only for that long-lived stream. A page turn start is a
  separate call from input acceptance; session switches, history reads and page
  closure never send a Stop.
- Extended the one embedded page with a per-session transcript: streamed
  assistant text, a Stop control with the four outcomes, durable-history
  fallback with an explicit unfinished/unknown state when the stream cannot be
  resumed, and a retry for an unknown turn start that reuses the same turn
  operation id.
- Fixed the bound-draft retry: a retry of the operation identity that formed a
  draft replays the original first-input receipt (or reconciles it by lookup
  when the local association is gone) instead of being re-targeted at the formed
  session and answered `409 target_mismatch`; it never sends a second Agent
  request.
- Both loopback HTTP clients now install a redirect policy: a 3xx is followed
  only within the fixed loopback origin (same scheme, host and port), so a
  cross-origin or non-loopback redirect cannot carry the admission body or the
  `X-VERA-Agent-Instance` header to another host; the unfollowed 3xx is
  classified like any other answer.
- Hardened SSE consumption: `run_id` is mandatory and must name the run,
  `event_id` is mandatory and must equal `run_id + ":" + seq`, a frame id
  must match the seq, and frame data is bounded at 512 KiB / 8192 data lines
  while the lines are appended instead of after the joined frame exists.
- Aligned the page's model/tool counter wording with the implemented behavior:
  health, history and stream reads are zero-call, while an explicit turn runs
  the Agent's development fake model and may move its counter; no real provider
  or tool is called.
- Added the two-sided transcript. The local host proxies the Agent's
  `GET /sessions/{id}/inputs` as a same-origin, read-only
  `GET /api/sessions/{id}/inputs` (default 50, capped at 200, agent instance id
  forwarded, input array passed through verbatim). The page labels each turn's
  user side `You` with the Agent's plain text, state and time, and keeps the
  `VERA` Markdown answer, with the turn/run/input summary retained. An accepted
  send is shown immediately from an in-memory copy only; the Agent's read
  replaces it by `operation_id`, so a turn has one user bubble and a refresh
  rebuilds from the Agent. A refused, gapped or failed input read is that
  explicit state, never an empty transcript or another scope's text; no input
  body is written to the client store, and a malformed `listed` page fails
  closed. The only client-side input text is the pre-existing retry slot for a
  send with no terminal answer yet: it is cleared on accepted/replayed/refused
  and never used to render the transcript. A body the Agent marks truncated is
  shown with a truncation note, and an admitted input whose turn is not in the
  loaded history is shown with an explicit no-turn note. The read adds no model
  or tool call.
