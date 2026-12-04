# Changelog

## Unreleased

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
