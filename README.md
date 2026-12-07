  `web/test/render-review-smoke.mjs` executes the page's review renderer
- `scripts/check.sh`: gofmt, vet, test and build with `GOWORK=off` and
  `GOTOOLCHAIN=local`, plus the pinned-node render smoke.

User-facing client and development-only local host.

## Status

The SQLite-backed client store, a local draft journal for new sessions (the
Agent is contacted only when the first input is sent), a thin store-before-send
layer for session inputs, the M1 turn/run seam (explicit turn start, SSE
consumption with seq ordering and resynchronisation, Stop, and durable history
reads), the M3 human-review decision seam (candidate manifest plus five mandatory
evidence reference classes, accept/reject, durable decision read-back), and a
**local-development, loopback-only** local web host
(`cmd/vera-client-host`) that serves one page and a same-origin JSON API on
loopback. The host checks the actual loopback `Host`, requires a same-origin
`Origin` on mutations, and pins the Agent instance id at startup; it still has
no authentication, authorization lifecycle, isolation, TLS or multi-user
support. No production service, real model or production endpoint is
implemented. The public/private release boundary must be confirmed before
pushing further internal contracts.

## Requirements and checks

- Go 1.27.4.
- Node.js 24.19.0, pinned in `.node-version`, for the executable human-review page render smoke; `scripts/check.sh` runs it and fails closed when node is missing or a different version.
- Module: `github.com/VERA-Toolkit/VERA-Client` (repository path casing is intentional).
- From MSYS2 UCRT64 or another Bash-capable development shell:

```sh
bash scripts/check.sh
```

The checks use shared user Go caches and run with GOWORK=off and GOTOOLCHAIN=local.
`scripts/check.sh` also fails if `go list -deps ./...` contains `vera-router`.
The render smoke needs no npm install, network or model; the checks otherwise use only the Go toolchain.
The store/sender tests that need Windows SKIP on other platforms; the Windows
gate used for this change reported 0 skipped tests.

## Dependencies

The store uses one direct runtime dependency, `modernc.org/sqlite v1.63.0`
(pure Go, no CGO; BSD-style driver license, embeds public-domain SQLite), chosen
in the driver evaluation under `docs/`. The version is pinned in
`go.mod`/`go.sum`.

Indirect dependencies (9, all pinned):

- BSD-style: `modernc.org/libc`, `modernc.org/mathutil`, `modernc.org/memory`,
  `golang.org/x/sys`, `github.com/google/uuid`, `github.com/remyoudompheng/bigfft`.
- MIT: `github.com/dustin/go-humanize`, `github.com/mattn/go-isatty`,
  `github.com/ncruces/go-strftime`.

Build/verify cost: no CGO or extra toolchain; the driver compiles from generated
Go sources, so the first build compiles a large dependency tree (slow first run,
cached afterwards). `scripts/check.sh` runs gofmt, vet, test and build.

## Package layout

- Root library package: the local client store, the thin send layer, the local
  draft journal, the M1 turn/run HTTP seam (`runwire.go`), the SSE event-stream
  reader (`runstream.go`), the M3 review-decision HTTP seam
  (`reviewwire.go`), and the session-directory and legacy creation-journal
  extension used by the local host.
- `cmd/vera-client-host/`: the development-only local web host.
- `internal/hostapi/`: the page/API handler, session forwarding and local state
  merge.
- `web/`: the one embedded page (plain HTML, CSS and browser JavaScript);
  `web/test/render-review-smoke.mjs` executes the page's review renderer against
  a minimal DOM stub.
- `scripts/check.sh`: gofmt, vet, test and build with `GOWORK=off` and
  `GOTOOLCHAIN=local`, plus the pinned-node render smoke.

## Local store

The root package exposes a small SQLite-backed key-value store whose lifecycle is
serialized by a host-exclusive lock. It writes only under the platform runtime data
directory, `%LOCALAPPDATA%\VERA\client` on Windows, and never writes inside the
repository directory. The database file `store.db` and its `-wal`/`-shm` companions
are managed together in the same directory.

### Storage location validation

`Open` rejects the store location before creating the directory, the lock file
or the database. Rejection returns `ErrUnsupportedLocation` (a `*LocationError`
carries the reason) and writes nothing:

- network paths: UNC paths (`\\server\share\...`) and mapped network drives;
- the OS temporary directory and any path under it;
- cloud-synced directories when a known sync-provider path is configured
  (`OneDrive`, `OneDriveConsumer`, `OneDriveCommercial`) and the target path is
  under it; this is a read-only path comparison, not a complete detector of
  every sync product;
- removable drives, ram disks, and read-only optical media;
- volumes whose type cannot be determined.

This validation is implemented on Windows only. On every other platform
`location_unsupported.go` rejects all locations explicitly, so the store does
not open there.

A `nil` result from the check means only that none of those rejection
conditions matched. It is not a claim that the location is supported or that
durability and locking on that volume have been verified. Reparse points
(junctions, symlinks, cloud redirects) are not inspected and are not, by
themselves, a rejection condition.

The store tests guard the Windows-only behavior with `requireWindowsStore`,
which skips them on non-Windows. Those skips are not coverage: the ubuntu CI
job compiles and runs the test binary but exercises no store behavior for this
package.

Guarantees and behavior:

- **Single host open/close.** Opening creates the directory and database as needed;
  closing checkpoints the WAL, closes the connection, removes only the store's own
  session marker, and releases the lock. It never deletes the database file or any
  file that belongs to another process.
- **Host exclusivity.** `host.lock` is opened with an exclusive Windows file handle
  (`CreateFileW` with a share mode of zero). A second process that tries to open the
  same directory is rejected with a readable error naming the failing call and the
  Windows error code; it does not panic or silently succeed. A named mutex is not
  used as the exclusivity criterion.
- **SQLite transactions.** Writes use real SQLite transactions; a failed write rolls
  back and leaves no partial row. Reads go through the SQLite read path.
- **Reopen recovery.** After a clean close the store reopens and reads existing data.
  If a previous process exited without a clean close, the reopen reports that the
  previous session was unclean and leaves existing data intact; it does not evict the
  unclosed state or clear corruption.
- **Format and version rejection.** The database is identified by SQLite's own
  `application_id` and `user_version` header fields. An unknown id or an unsupported
  version is rejected explicitly; the file is never repaired, rewritten or downgraded.
- **Write failure safety.** Writes commit through SQLite transactions. A write failure
  (including SQLite's full-database error) leaves the previous data intact and returns
  a clear error.
- **Corruption detection.** Opening runs SQLite `integrity_check`; a corrupted database
  produces an explicit error and is never silently rebuilt or emptied.

Boundaries of these guarantees:

- **Power loss is not promised.** The crash tests use a force-killed process as evidence
  of a process crash only. Commits use SQLite's transactional path with `synchronous=FULL`
  (fsync at commit). Durability across power failure is outside the current scope and is
  not claimed or tested.
- **Exclusivity can be bypassed.** The exclusivity criterion is the `host.lock` file
  handle. If another program opens the database file directly, ignoring the lock, the
  store degrades to SQLite's own integrity and transaction checks rather than an
  absolute guarantee of exclusivity.

## Local-development local web host

> **LOCAL DEVELOPMENT ONLY.** The host has no authentication, authorization
> lifecycle, isolation, TLS or multi-user support and must never be exposed. It
> refuses a non-loopback listener. What it does enforce is the minimum trusted
> wiring: the actual loopback `Host` on every request, a same-origin `Origin` on
> every mutation, and the Agent instance id fixed at startup. The page and every
> response say `local-development, loopback-only, same-origin-checked`; that
> label is not a security control.

The host starts only with an explicit `--agent` URL, binds only to `127.0.0.1`,
and opens the existing client store before serving. `--listen` defaults to
`127.0.0.1:8787` (port 0 picks a free port); the command prints the actual
`http://127.0.0.1:<port>` it is serving. It does not migrate, scan or repair the
store, and it does not call a provider or the cloud. A startup `GET /health` of
the Agent fixes the instance id used by every later forwarded request; an
unreachable Agent does not block startup.

```sh
# 1. Start the Agent development host first (see the VERA-Agent module):
#    VERA_AGENT_PG_DSN=... go run ./cmd/vera-agent-dev --dev-unauthenticated --addr 127.0.0.1:0

# 2. Start the local Client host. --dir defaults to %LOCALAPPDATA%\VERA\client.
go run ./cmd/vera-client-host --agent http://127.0.0.1:<agent-port> --listen 127.0.0.1:8787
```

| Method and path | Purpose |
| --- | --- |
| `GET /` | The one embedded page. |
| `GET /api/health` | `status` `ok`/`degraded`, this host's instance id, and the Agent's instance, schema and model/tool counters when reachable. |
| `POST /api/sessions` | Create a local draft for the supplied `operation_id`; an omitted id is generated. The Agent is not contacted. |
| `GET /api/sessions` | One bounded Agent page, with unbound local drafts shown as new sessions and local state merged for those Agent session ids only. |
| `GET /api/sessions/{id}` | Read one Agent session; an unbound draft id is answered from the store, and a bound draft resolves to its Agent session. |
| `POST /api/sessions/{id}/inputs` | Store and send one input through the existing `Sender`. For an unbound draft this is the one `target.mode="new"` request that forms the session and binds the draft. |
| `POST /api/sessions/{id}/turns` | Start one explicit turn for an already-accepted input operation. Idempotent by `operation_id`; never resends the input body. |
| `GET /api/sessions/{id}/turns` | Read one bounded page of durable turn/message history. Zero model/tool calls; an unbound draft is an empty listed page with no Agent call. |
| `GET /api/runs/{run_id}/events` | The run's SSE event stream, ordered by seq and resumable with `Last-Event-ID`/`after_seq`. |
| `POST /api/runs/{run_id}/stop` | One idempotent Stop request; reports stop-requested, stopped, already-finished or stop-unknown separately. |
| `GET /api/runs/{run_id}` | One durable run state and its assistant messages; read-only. |
| `GET /api/lookup?kind=session-input\|session-create&id=...` | Read-only original-identity lookup; it never creates, resends or repairs local state. |
| `POST /api/review-decisions` | Record one human accept/reject decision bound to a candidate manifest. An accept requires at least one reference in each of the five mandatory evidence classes. Idempotent by `operation_id`; it never commits, pushes, deploys or publishes. |
| `GET /api/review-decisions?task_id=...&manifest_sha256=...` | Read the newest decision bound to exactly that candidate (`found`/`gap`/`stale`), or without the digest the bounded decision history of the task (`listed`). Reads call no model, Router or tool. |

The local API follows the session-input HTTP contract shape (branch fields named
by `outcome`), not a private transport:

- Create: `201 created` / `200 replayed` with a local
  `draft{draft_id,title,created_at,binding}` (and `last_refusal` when a previous
  first-input attempt was definitely refused). The Agent is not contacted and the
  answer carries no receipt; only a local persistence failure answers
  `500 {"outcome":"not-sent","reason":"association_not_durable"|"creation_index_full"}`
  and proves zero requests. An unsafe draft id (path separator, control byte,
  `.`/`..`) is `400 refused/invalid/invalid_operation_id`; an unsafe title is
  `400 refused/invalid/invalid_title`.
- List: `200 listed` with `sessions[]` (unbound drafts have `draft:true` and
  `binding:"unbound"` on the first page), `has_more`, an optional `next_cursor`,
  `unresolved_creations`, an optional `drafts_error` and an optional
  `agent_error`. Local drafts are read before the Agent page: if the Agent is
  unavailable and a draft exists, the answer is still `200 listed` with the
  drafts and `agent_error:"agent_instance_not_pinned"|"agent_instance_changed"|
  "agent-unreachable"`; without a draft the route keeps the contract's `502`.
  A domain refusal uses its status (`400`/`403`/`422`/`409`).
- Get: `200 found` with `session{...}` (and optional `local`), or `200 gap`; a
  local draft is `200 found` with `draft:true` and no Agent call; a domain
  refusal uses its status (`400`/`403`/`422`/`409`), and a failed call is
  `502 unknown/agent-unreachable`.
- Input: `200 accepted`/`replayed` with the receipt, `409 refused/conflict` with
  the Agent's `content_mismatch`/`target_mismatch`/`premise_mismatch`, `400`,
  `403`, `422`, `500 not-sent` (zero requests; `association_not_durable` or
  `association_unreadable`), `202 unknown` with `stage:"commit"`, `503 unknown`
  with `stage:"storage"`, or `502 unknown/agent-unreachable` after a transport
  failure. A first input that is accepted binds the draft to the receipt's
  `session.session_id`. A retry of the bound draft's own first-input operation
  identity replays that original receipt (or reconciles it by the original
  identity if the local association is gone); it is never re-targeted at the
  formed session, so it is neither a `target_mismatch` nor a second Agent input.
  A **definite refusal** from the Agent (`400`/`403`/`422`, including a refusal
  it classes `conflict`) releases the draft's first-input identity and records
  `last_refusal`, so a corrected retry may use a new `operation_id`. A locally
  detected `409 content_mismatch` against a sent/unknown identity does **not**
  release it, because the original request may already own a session. A failed
  local binding after an accepted first input is answered `202 unknown` with
  `stage:"commit"`; the retry replays the same receipt and binds it.
- Lookup: `200 found` with the Agent's `finding`, `200 gap`, `403`/`400`/`422`
  refused, or a top-level `502/503 {"outcome":"unknown","kind":…,"stage":…,
  "observed_at":…}` (`storage` uses 503, `agent-unreachable` uses 502).
- Do not treat `202 unknown` as success: reconcile the same identity, never
  create a new one. `"not-sent"` is the only answer that proves no request was
  issued.

### Trusted wiring

- **Host.** Every request's `Host` must be the actual loopback listen address
  (`127.0.0.1:<port>`); anything else is `400 refused/invalid/host_not_allowed`
  before a handler runs. This is the DNS-rebinding guard.
- **Origin.** Every mutation (`POST`) must carry
  `Origin: http://127.0.0.1:<port>`. A missing or foreign origin, or a
  `Sec-Fetch-Site` other than `same-origin`/`none`, is
  `403 refused/denied/origin_not_allowed`. Reads only get the Host check.
- **Agent instance.** The startup handshake fixes `instance_id`; every forwarded
  request carries `X-VERA-Agent-Instance`. Without a fixed id the host fails
  closed rather than sending (`502 refused/unavailable`,
  `reason:"agent_instance_not_pinned"`), and the Agent's `instance_mismatch`
  refusal becomes `502 refused/unavailable` with
  `reason:"agent_instance_changed"`; mutations are not retried automatically.
- **Secrets.** The page, responses, Client SQLite store and logs contain no DSN,
  provider key or sent content text; receipts carry `digest`/`length`, never the
  body. The page keeps an **unacknowledged** input (including `not-sent` and
  the `unknown` 202/502/503 branches; an unknown result may already have been
  sent) and the pending operation id in browser `localStorage`
  (`vera.client.pendingInput`) so a refresh can retry or reconcile it; that is
  page data, not Client SQLite, not a receipt and not a log. Provider/DB secrets
  never reach the page. Every response keeps `Cache-Control: no-store`.

### Durable local state for the page

The host adds no schema and never scans `assoc:v1:*` or `state:v1:*`. It writes
deterministic keys in the existing key-value table:

- `draft:v1:<draft_id>` — one local draft: the local id, an optional title, the
  times, the binding (`unbound` or `bound:<agent session id>`), the current
  first-input operation id and the last refusal code/reason. It is written
  without contacting the Agent, holds no body text and no secret, and survives a
  restart. A binding is immutable. A definite refusal clears the operation id
  (the identity formed nothing) and records why; a sent/unknown outcome keeps it
  pinned so a retry reconciles instead of forming a second session.
- `index:v1:drafts` — one bounded list (at most 50 draft ids) of unbound drafts,
  used to list them as new sessions without scanning the store. A full index
  refuses a new draft **before** anything is stored (`500 not-sent`, zero HTTP)
  and never evicts a draft silently; binding a draft frees its slot, and a stale
  id is dropped when the index is read.
- `state:v1:<session_id>` — up to 20 known input operation ids with their last
  state. A reload recovers the known operation identities from here instead of
  inventing new ones. A session formed by a first input has no
  `create_operation_id`; the local view then carries only `created_at`,
  `inputs[{operation_id,state}]` and a read `error`.
- `assoc:v1:<operation_id>` — one input association. The session index only
  points at it. Each association stores the Agent's receipt (no content text),
  the request digest, the non-secret content/premise digests, the input mode,
  the state and any closed refusal code/reason. Dropping an old reference from
  the bounded input list does not delete its association.
- Legacy: `create:v1:<operation_id>` and `index:v1:create:unresolved` are read
  only from stores written by an earlier build (the page still offers the
  read-only `session-create` lookup for them); the current create path never
  writes them.

Draft-layer failure mapping (the reason labels keep the contract's closed
`not-sent` set): a draft record that cannot be read is
`association_unreadable`; a first-input identity that cannot be stored is
`association_not_durable`; a full draft index is `creation_index_full`; a failed
local binding after an accepted first input is `202 unknown` with
`stage:"commit"`, never a success and never `not-sent`. The list reports a local
draft-index read failure as `drafts_error` and an unavailable Agent page as
`agent_error`, separately, so neither hides the other.

### Write order and crash windows

The draft, the first-input identity and the association are separate keys. The
order is:

1. `index:v1:drafts` contains `<draft>`; `draft:v1:<draft>` is written
   `unbound`;
2. on the first input, `first_input_operation_id` is written on the draft;
3. the association is written `pending`, then `sent`, then exactly one
   `POST /sessions/inputs` with `target.mode="new"`;
4. an accepted receipt (or the original-identity lookup) writes the binding to
   `draft:v1:<draft>` and frees the draft's index slot.

A crash before step 2 leaves an unbound draft and nothing was sent. A crash
after step 2 and before step 3 leaves the stored identity, so a retry reuses it
and cannot form a second session. A failure at step 3 sends nothing. A crash
after step 3 but before or during step 4 is reconciled by the same identity: a
found lookup supplies the session id and binds the draft, a gap leaves the draft
unbound and unknown. An unreachable Agent never binds anything. The draft and
the index are two writes, so a failed record write removes its index entry
best-effort; an index entry whose record is missing is dropped on read.

Once the binding is durable, a retry of the draft's original first-input
identity replays that identity's stored receipt (or reconciles it by lookup when
the local association is gone). It is never re-targeted at the formed session,
so a page that lost the answer can retry the same request and get the original
receipt back without a second Agent request.

A definite refusal stores `failed`, releases the draft's first-input identity
(recording `last_refusal`) and sends nothing new, so a corrected retry may use a
fresh identity; a `sent`/`unknown` outcome keeps the identity pinned and the next
attempt only reconciles it. A changed-content retry against a pinned identity is
a `409 conflict/content_mismatch` and never a new request. An `unknown` whose
lookup stays a gap is therefore not released automatically (draft deletion and a
forced discard are out of this batch); the draft stays unbound and selectable
until the Agent can answer, which is deliberate: a fresh identity could form a
second session.

The host serializes local state changes with one mutex because the key-value
store has no compare-and-swap; it is a one-page development host, not a
multi-client service.

### Boundaries of the web step

- One page, no frontend framework, no build step, no SPA, no remote font,
  script or analytics.
- Same-origin only: the page uses relative URLs and the browser supplies
  `Origin`; the host accepts only the actual loopback Host and Origin. There is
  no CORS policy, because no cross-origin request is meant to work.
- The receipt shown for an input is the Agent's acknowledgement, **not** a model
  answer. The page and this README do not claim an end-to-end model chain.
- Clearing browser storage loses the page's selected session or draft and any
  *unacknowledged* input pointer (including an unknown outcome that may already
  have been sent), but not the draft itself: it stays in Client SQLite and stays
  listable, and known inputs stay in `state:v1:<session_id>`.
- The page is not a task, execution or delivery projection, and the local index
  is not a platform-wide session catalog.

## M1 turns, event stream, Stop and history

> **LOCAL DEVELOPMENT ONLY.** The M1 seam is forwarded by the same loopback host
> to the Agent development host. It adds no new listener, authentication,
> authorization lifecycle, isolation or TLS. There is no WS/WSS: the live stream
> is HTTP + SSE and the control plane is same-origin JSON.

A turn is explicit. Accepting an input is not executing it: the page sends one
`POST /api/sessions/{id}/turns` that references the accepted
`input_operation_id`, receives a turn/run identity, and then reads that run's
event stream. The turn-start request never carries content text and never
re-admits or resends the input.

### Turn start

`POST /api/sessions/{id}/turns` body: `{"operation_id":"<uuid>",
"input_operation_id":"<uuid>"}`.

| Branch | Status | Body |
| --- | --- | --- |
| started | 201 | `{"outcome":"started","turn":<turnDoc>}` |
| replayed (same operation id or same accepted input) | 200 | `{"outcome":"replayed","turn":<turnDoc>}` |
| conflict (operation id used for another input, or input not admitted) | 409 | `refused/conflict` with the Agent's reason |
| invalid body/session | 400 | `refused/invalid` |
| denied / unsupported | 403 / 422 | `refused/<code>` |
| Agent unreachable or unreadable | 502 | `unknown/agent-unreachable` |
| storage unknown | 503 | `unknown/storage` |

`turnDoc` is `{turn_id,run_id,session_id,input_operation_id,state,created_at,
started_at,ended_at,summary}`; `ended_at` is null and `summary` empty while the
turn is active. A retry reuses the same `operation_id` (the Agent replays the
original turn); it never starts a second turn and never resends the input. An
unbound local draft has no Agent session: its turn start is forwarded and the
Agent's refusal is returned unchanged (no draft is invented as a session).

### Event stream

`GET /api/runs/{run_id}/events` is `text/event-stream`. Each frame is
`id: <seq>` (the bare seq), `event: <type>`, and a JSON `data` envelope
`{event_id,run_id,turn_id,seq,type,at,payload}`. Event types are
`turn.started`, `message.started`, `message.delta`, `message.completed`,
`turn.stopping`, `turn.completed`, `turn.stopped`, `turn.failed` and
`turn.unknown`; only the last four are terminal. seq starts at 1 per run and
never moves backwards.

- **Identity is mandatory.** `run_id` must be present and name this run,
  `event_id` must be present and equal `run_id + ":" + seq`, and a frame `id`
  must name the same seq. The client synthesizes no identity: a missing or
  mismatched field is a protocol failure, and the run is kept unknown.
- **Ordering and deduplication.** A frame whose seq is not greater than the last
  delivered seq is dropped, never shown twice. A seq jump is a gap: the host
  closes the stream (the browser reconnects with `Last-Event-ID`) instead of
  displaying a later event as contiguous.
- **Bounded frame data.** One line is capped at 256 KiB, and one frame's data
  is capped at 512 KiB and 8192 data lines while the lines are appended, before
  they are joined. A peer that keeps sending `data:` lines without dispatching
  a frame is cut off at the bound instead of growing the buffer without limit.
- **Resume.** A reconnect may carry the EventSource `Last-Event-ID` header or an
  explicit `?after_seq=N`; the host forwards one consistent resume point in both
  the header and the query. A resume point outside the Agent's bounded replay
  window is answered `409 {"outcome":"resume_unavailable","snapshot_required":true,
  "after_seq":N}`; the page then reads the durable history snapshot and shows the
  gap/unfinished state. It does not re-run a model or a tool.
- **Terminal only from the Agent.** The host never synthesizes a terminal event.
  A stream that ends without one is a truncated run: the page keeps it
  unfinished/unknown and never displays it as completed or as a success.
- **Comments are not events.** SSE comments (for example `": heartbeat"`) carry
  no seq and are not shown as progress.
- History and stream reads are zero model/tool calls by construction: the Agent
  M1 fake model is not on any read path, and this Client has no model or tool
  adapter or Router dependency.

### Stop

`POST /api/runs/{run_id}/stop` body `{"operation_id":"<uuid>"}`; the operation
id makes the request idempotent.

| Outcome | Status | Meaning |
| --- | --- | --- |
| stop-requested | 202 | The Agent reliably accepted the Stop; actual stopping is **not proven**. A later `turn.stopped` is the proof. |
| stopped | 200 | The run's terminal state is stopped. |
| already-finished | 200 | The run was already terminal; its history was not rewritten. |
| stop-unknown | 202 | The Agent cannot confirm either way. The run is not shown as stopped. |

A missing/other-scope run is answered `200 gap` (`scope:"run"`) and stays
unknown, not stopped. A Stop refusal keeps its closed code/status; an
unreachable Agent is `502 unknown/agent-unreachable`. **Switching sessions,
reading history, closing the page or losing the event stream never sends a
Stop**: the only Stop route is an explicit `POST /api/runs/{run_id}/stop`.

### History and run read

`GET /api/sessions/{id}/turns?limit=&cursor=` (limit 1..200, default 50)
returns `{"outcome":"listed","turns":[{"turn":<turnDoc>,"messages":[
<messageDoc>]}],"has_more":bool,"next_cursor":null|"..."}` from durable Agent
facts. `GET /api/runs/{run_id}` returns `{"outcome":"found","turn":<turnDoc>,
"messages":[<messageDoc>]}` or `{"outcome":"gap","gap":{"reason":"unknown",
"scope":"run"}}`. A `messageDoc` is `{run_id,message_id,role,state,text,digest,
length,created_at,completed_at}`; a streaming message has empty
`text`/`digest`/`length:0` and a null `completed_at`, and is never displayed as a
final answer. Both reads are bounded, page-based, and never generate, complete,
resume or re-run anything. An unbound draft is an empty listed history with no
Agent call.

The page keeps a transcript per selected session: durable history rows plus the
live assistant text of an in-flight run. Each row shows the turn/run/input/state
association, so the `input → turn → run → assistant message` chain can be
checked on screen. Switching to another session only changes the view: the
previous run's stream stays open (or is re-read from history/events when the page
returns) and no Stop is sent.

### Boundaries of the M1 step

- No WS/WSS, no AG-UI wire compatibility, no multi-device, no offline queue.
- No tool/M2, no task/work package, no cost confirmation; `turn.completed` means
  the turn finished, not that a provider charge is confirmed.
- The page's streamed text is display state only. It is not a receipt, not a
  Router acknowledgement, and not a durable fact; the Agent's persisted
  turn/message facts are the read authority.
- Cross-process restart recovery of a live replay is not promised; after a
  refresh the page reconnects from history/events and shows an incomplete run as
  unfinished/unknown instead of re-running it.

## M3 human review decisions (#287)

> **LOCAL DEVELOPMENT ONLY.** The review routes are forwarded by the same
> loopback host. They add no listener, authentication, authorization lifecycle,
> isolation or TLS.

The review surface records one human accept/reject decision against a candidate.
The Agent owns the candidate facts, the durable decision and the five-class gate;
this module forwards and displays. It has no model, Router or tool adapter. Each
of the five mandatory evidence classes carries an opaque reference (identifier or
digest) and the bounded content the reviewer supplied; the Agent stores and
returns both, and the page shows both. The Client never resolves a reference,
fetches a body or labels a source: the content is the reviewer's packet text, not
a claim about where it came from.

Size bounds are shared with the Agent: 1 MiB candidate manifest, 64 KiB content
per evidence class, 256 KiB content in total, one 4 MiB review request body and
one 4 MiB Agent response read (4 MiB covers the six-bytes-per-byte JSON-escaping
worst case of the content bound). The local host, the library and the Agent use the
same values, so a packet the Client accepts is not refused by a smaller Agent
body bound and a found answer is never truncated at the read bound.

### Write

`POST /api/review-decisions` body:
`{"operation_id":"<uuid>","candidate_manifest":<candidate manifest object>,"evidence":[{"kind":"...","ref":"...","content":"..."}],"decision":"accept"|"reject","reason":"..."}`.

- The candidate manifest document is forwarded as raw text, byte for byte: the
  page embeds the pasted document directly in the request body instead of
  `JSON.parse`/`JSON.stringify` re-encoding it, and the library embeds the same
  bytes in the forwarded Agent body. The Agent canonicalises the document and
  binds its own content hash; the Client does not rewrite or hash it.
- A caller cannot supply an `actor`, a top-level `task_id`, a scope or a
  decision time; unknown fields are refused (`400 invalid/invalid_json`). The
  task id shown on screen is read from the manifest document.
- `accept` requires at least one reference **and its content** in each of the
  five mandatory classes: `candidate_baseline_diff`, `precheck`,
  `verification`, `unknown_cleanup_cost` and `limits_uncovered`. A missing class
  is `400 invalid/missing_evidence_class`, missing class content is
  `400 invalid/missing_evidence_content`, and nothing is forwarded; the Agent
  re-checks the same rule. An unknown kind, an empty or oversized ref, a
  duplicate ref, and content over the 64 KiB class or 256 KiB total bound are
  also refused locally (`400 invalid/invalid_evidence_content`).
- `reject` requires a non-empty reason (`400 invalid/missing_reason`) and may
  carry no evidence.
- Outcomes: `201 created`, `200 replayed` (same identity and facts),
  `409 conflict` with `refusal.code=conflict`/`reason=operation_mismatch`
  (the identity already recorded different facts; no second decision), an Agent
  domain refusal kept as `refused` with its status, and `502
  unknown/agent-unreachable` when the exchange failed (never reported as zero
  writes).
- A stored decision binds `decision_id`, the candidate key (`manifest_sha256`
  and the other content digests), the exact candidate manifest, the five evidence
  classes with their references and content, the actor fixed by the Agent and the
  Agent's decision time. No commit, push, deploy or publication side effect
  exists.

### Read

`GET /api/review-decisions?task_id=...&manifest_sha256=...` reads the newest
decision bound to exactly that candidate:

- `200 found` — the decision bound to that candidate;
- `200 gap` — no decision is bound to that candidate (a gap never carries an
  older decision);
- `200 stale` — the by-candidate read is a gap and one bounded history read
  finds another decision of the same task; the answer names the requested and
  recorded manifest digests and returns the newest decision as a summary
  `latest`, explicitly not binding the candidate being reviewed. `stale` is
  derived here, not returned by the Agent: the Agent only returns found/gap. A
  failed history probe keeps the Agent's `gap`, never a claimed `stale`.

Without `manifest_sha256`, `GET /api/review-decisions?task_id=...&limit=...`
returns `200 listed` with the bounded decision history as summaries (limit
1..100, newest first). A summary row carries the decision facts, the candidate
key and `evidence_count`, but not the candidate manifest or the evidence
content: a page of full records could exceed the Agent read bound and be
truncated. A listed row is history, not a binding proof.

### Page

The page has one review panel: the candidate manifest document, a reference
field and a content field for each of the five evidence classes, a reason,
Accept/Reject and the two reads. It renders the candidate manifest and, for every
class, the recorded reference plus content; it never resolves a reference to a
body, fetches one or invents one. A decision read back as a summary (the history
page or the stale branch's `latest`) is rendered from `evidence_count` and
labelled as a summary: it never claims the decision recorded no evidence and does
not show content the summary does not carry. Within a full record, one class's
content is displayed once on the reference that carries it; the class's other
references are shown as sharing that content, not as a class with no recorded
content. Accept is disabled until the manifest is one
JSON object and every one of the five classes has at least one reference and its
content. The pasted manifest text is submitted verbatim (the page parses a copy
only to display the task and candidate facts). A pending write operation id is
kept in browser `localStorage` (`vera.client.pendingReview`) so a retry replays
the same identity instead of recording a second decision.

### Boundaries

- The review routes are forwarded reads/writes: no model, Router or tool is on
  either path, and the tests assert that only `/health` and
  `/review-decisions` are reached.
- This page is a review surface, not an acceptance or closeout: accepting records
  the human verdict only. It does not claim product acceptance.
- The `stale` label is derived from the Agent's own gap plus one bounded history
  read; it is never inferred from a locally computed manifest hash. The Client
  does not canonicalise or hash the candidate manifest.
- Evidence content is displayed, never resolved: the Client does not fetch a
  body, label a source or claim that the packet content came from the Agent's
  precheck/verification production. AC1's readable five-class evidence is
  satisfied at the review-packet level; wiring the content to the M3 evidence
  producers remains a later consumer seam outside this module.

## Thin send layer

`Sender` sends one session input per operation identity to the local development
host at `127.0.0.1`. It adds no UI, no generic SDK and no schema: every step is a
typed record in the existing key-value store.

### Association record

One record per operation identity, stored under `assoc:v1:<operation_id>` as JSON
with `operation_id`, `session_id`, `mode`, `target_agent`, `target_scope`,
`request_digest`, `content_digest`, `premise_digest`, `state`, `created_at`,
`updated_at`, `receipt`, `last_error`, `refusal_code` and `refusal_reason`. The
receipt is the Agent's admission receipt stored verbatim; its content branch
carries only `digest` and `length`, never the text.

`mode` is empty for an input to an existing session and `"new"` for the first
input that forms one. It is part of the request digest, so the two request
shapes can never replay as each other; an existing-session digest keeps the
earlier field list so records written by an older build still reconcile.

The record keeps the non-secret minimum a reconciliation needs — the original
operation identity, the session, the target agent and scope, and the digests —
and stores no body text, credential or secret. `target_agent` and `target_scope`
come from the caller and are persisted with `pending`, before any request is
issued; they are digested but not sent, because the development host fixes its
own subject and scope and its admission body accepts neither. The content and
premise digests let a replay name which part changed without keeping the text.

`last_error` is always one line of at most 240 bytes plus an ellipsis, whichever
branch wrote it: a host answer can make it neither large nor multi-line. The
non-secret labels this layer stores (operation id, session id, target agent,
target scope) are bounded at 200 bytes and may not contain control characters,
so no unbounded value reaches the store key or the record.

`state` is a closed set: `pending` -> `sent` -> (`accepted` | `failed` |
`unknown`). `accepted` and `failed` are terminal, and `unknown` can still become
`accepted` through an identity lookup. No other move is stored.

### Store before send

1. `pending` is written first. If that write fails, nothing is sent.
2. `sent` is written before the request leaves the process. If that write fails,
   nothing is sent either.
3. Exactly one admission request follows: `POST /sessions/{id}/inputs` for an
   existing session, or `POST /sessions/inputs` with `target.mode="new"` for a
   first input that forms the session. A same-origin loopback redirect may add
   a hop, but a redirect that would change scheme, host or port is refused
   before it is sent; see the redirect rule under Boundaries.
4. The result is stored: `accepted` with the receipt, `failed` with the domain
   refusal, or `unknown`.

`sent` therefore means "a request may exist under this identity", not "a request
was answered". A process that dies between step 2 and step 3 leaves the record
`sent`; the next call for that identity only looks it up, never resends, and a
lookup gap turns it into `unknown`, where it stays. That is the deliberate cost
of never sending the same input twice: an association may stay unresolved even
though nothing reached the host.

**Only a persistence failure may be described as "zero sends".** `ErrNotSent` is
the only sender error that proves the call sent nothing, and it is returned when
the `pending` or `sent` record could not be made durable. `ErrOutcomeNotRecorded`
means a request may have been sent and its result could not be stored, so it
never means zero sends. A transport failure is likewise never zero sends: see
below. A repeated request with the same operation id is answered from the stored
record: `accepted` is returned with the original receipt (the L2 host labels it
`replayed`), `failed` with its closed refusal, and a different request under the
same id returns `ErrAssociationConflict` without sending.

### Refusal or unknown

Two different questions are answered separately: did the host **decide not to
admit** this input, or do we merely **not know** the outcome? The answer is
decided by the **status class**, never by a word in the body alone:

- **Definite refusal** (recorded `failed`, no receipt can exist, no lookup is
  owed): **any 4xx except 408 and 499**. The peer rejected the request itself and
  processed nothing — 400 invalid, 401/403 not permitted, 409 the same identity
  with a different content/target/premise, 422 unsupported. A 4xx body only
  labels the refusal (its closed `code`/`reason` are stored), so an unreadable
  body is still a refusal, and a rejected request is never left waiting in
  `unknown` for a receipt that cannot exist.
- **408 Request Timeout and 499 are not refusals.** Both can arrive after the
  peer received the request: the read timed out, or the client or an
  intermediary closed the exchange before the answer was written. Neither proves
  the input was not admitted, so they are recorded `unknown` and reconciled by
  one identity lookup, exactly like a 5xx.
- **429 is always a definite refusal.** The status is reserved for
  capacity/resource denial, so it is final even without a body.
- **Unknown** (recorded `unknown`, reconciled by one lookup): a transport
  failure, **any 5xx** (a storage/preflight `unknown`, `504`, an indeterminate
  commit), 408, 499, a 2xx without an admission receipt, and any body that cannot
  be classified. `unavailable` is not a refusal: on a 5xx it says a dependency is
  missing, not that this input was turned away, and a receipt may already exist.

A status code is never read as proof that the input was not admitted when it is
5xx, 408 or 499; conversely, the rest of the 4xx class is final even when its
body uses a word such as `unavailable`.

A replay that changes the content, target or premise of the same operation id is
rejected locally before sending: `ErrAssociationConflict` carries the matching
`content_mismatch`, `target_mismatch` or `premise_mismatch` reason. The host maps
it, and any Agent `409 refused/conflict`, to `409 refused/conflict` with that
reason and never reuses the earlier accepted receipt.

### Result unknown

When the host's answer does not prove that the input was not admitted, the
association becomes `unknown` and is reconciled with exactly one `GET /lookup`
for the original identity. The input is never sent again under the same call. A
lookup hit stores the receipt and turns the record `accepted`; a lookup gap,
refusal or failure leaves it `unknown` and records the gap in `last_error`.

`unknown` therefore means "this may have been applied and no receipt has been
recovered". It is never reported as zero sends.

A transport failure is recorded as `unknown` even when nothing left the machine
(for example a refused connection), because the client cannot prove the request
was not delivered. The conservative direction is fixed: it may under-report a
delivery, it must never claim that nothing was sent when a request may have been
accepted.

### Boundaries

- **Route scope of this layer:** the send path uses `POST /sessions/{id}/inputs`,
  `POST /sessions/inputs` for a first input, and `GET /lookup`
  (`kind=session-input`). The local web host additionally uses the directory
  routes `GET /sessions` and `GET /sessions/{id}`, `GET /lookup` with
  `kind=session-create` for legacy creation recovery, and the M3 review routes
  `POST`/`GET /review-decisions`. `POST /sessions` exists
  only for the legacy creation journal and is not called by the local create
  route any more. `GET /health` is the startup handshake and the local health
  probe. No other route is implemented.
- Every forwarded request carries `X-VERA-Agent-Instance`, the id fixed by the
  startup handshake. No business request is sent before that id exists.
- Only plain HTTP on `127.0.0.1` is accepted; credentials, TLS, paths and
  queries in the base URL are refused. The development host has no
  authentication or isolation, so the client adds none.
- Both HTTP clients follow a redirect only within the fixed loopback origin:
  same scheme, host and port as the configured Agent. A redirect anywhere else
  is not followed at all, so the request body and every header — including
  `X-VERA-Agent-Instance` — stay on the configured origin, and the unfollowed
  3xx is classified like any other answer. The hop count is bounded even inside
  one origin.
- No retry loop, no connection pool and no generic SDK are built. One call makes
  at most one admission request and follows at most the same-origin loopback
  redirects described above. Requests are bounded by a timeout.
- The contract version and operation kind the client sends mirror the upstream
  module's own placeholders; they are not a frozen wire encoding. The stored
  association does not keep either value, so if upstream renames or renumbers
  them, `unknown` associations written by an older build can no longer be
  reconciled by lookup and are not migrated.
- A `Sender` is not safe for concurrent use on the same operation identity.
- The client records `unknown` for a transport failure even when nothing left
  the machine, because it cannot prove the request was not delivered. That
  conservatism is deliberate.
- The automated tests in this layer and in `internal/hostapi` use in-process
  loopback substitutes. A separate manual acceptance run against the real Agent
  development host and a real PostgreSQL container is reported outside the test
  suite; `scripts/check.sh` alone does not prove that chain.

## License

- `web/`: the one embedded page (plain HTML, CSS and browser JavaScript);
