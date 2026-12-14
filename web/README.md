# Web client

One development-only page, embedded into `cmd/vera-client-host` with `go:embed`.
It uses plain HTML, CSS and browser JavaScript: no framework, no build step, no
SPA, no remote font, script or analytics.

The page is served at `/` on `127.0.0.1` only and calls the same-origin
`/api/*` routes. It uses a compact app shell: a session sidebar, a conversation
canvas with a composer, and a review rail opened from the top bar. The rail holds
two panels: the M3 controlled-change panel and the human-review decision drawer.
The decision drawer contains the candidate manifest document, the five mandatory
evidence reference fields, accept/reject and the decision read-back. An evidence
reference is displayed as an opaque kind+ref; the page never resolves it to
content and says that resolution is a later seam. The page is visible only when a
local Client host is explicitly started against an Agent development host.
Every page and response carries `development-only, unauthenticated,
unisolated`, which is a warning, not a security control.

## M3 controlled change

The M3 panel opens one task against the Agent's `/m3` surface, starts a
task-bound turn, and reads back what the Agent recorded: the gate
(`running` / `precheck_failed` / `awaiting_review` / `run_failed` and the rest of
the closed status vocabulary, printed verbatim with its `verification` enum), the
candidate diff, and the five evidence classes.

The candidate `diff` is the Agent's text placed with `textContent` inside one
`<pre>`: it is neither parsed as HTML nor escaped into entities, and the panel
never writes markup anywhere. Each evidence class shows its `status`; a `digest`
appears only for a `present` class, and `content` is summarised as top-level keys
instead of being expanded.

`awaiting_review` is presented as waiting for a human: the panel says no human
decision has been recorded, and the run's own `state: completed` is shown as a
run fact only. Tasks, runs, candidates and evidence are Agent process state — an
Agent restart loses them — and the panel says so rather than implying durable
storage. A `503 not_configured` answer is shown as "M3 is not configured" and a
`404 gap` as "the task does not exist"; neither renders an empty task.

Assistant text is rendered as a small Markdown subset: paragraphs and line
breaks, `#`–`######` headings, bold/italic emphasis, inline and fenced code,
unordered/ordered lists, blockquotes, thematic breaks and links whose target
is `http`/`https`. The renderer builds DOM elements and text nodes; it never
parses raw HTML (`<script>` stays visible text), and a link with any other
scheme stays literal text. Partial streaming Markdown is rendered as far as it
is well formed instead of failing.

The transcript shows both sides of every turn. A user message is the text the
Agent admitted for that turn's `input_operation_id`, read through the
same-origin `GET /api/sessions/{id}/inputs` proxy (the Agent's
`GET /sessions/{id}/inputs`), and rendered as plain text under a `You` label:
user text is assigned with `textContent` and never parsed as Markdown or HTML.
The assistant side keeps the Markdown renderer above under a `VERA` label, and
each turn still carries its turn/run/input summary.

The proxy is read-only and adds zero model or tool calls. The transcript does not
persist what it reads: the Agent's input bodies are held in memory for display,
and a refused, gapped or failed read keeps that explicit state instead of an
empty transcript or another scope's text. An input the page just sent is shown
immediately from an in-memory copy only (the accepted receipt is not an assistant
answer); when the Agent's input read returns the same operation id, that copy is
replaced by the Agent's text, so a turn has one user bubble and a refresh always
shows the Agent's copy.

The one client-side copy of input text is the pre-existing retry slot for a send
that has no terminal answer yet (`not-sent` or `unknown`). That text stays in
browser local storage so a retry reuses the same operation id without retyping.
It is cleared as soon as the answer is `accepted`, `replayed` or `refused`, and it
is never used to render the transcript: history always comes from the Agent.

## Renaming a session

The Agent owns the title. A saved session offers a `Rename` entry in the session
list and next to the conversation heading. The entry opens one inline editor:
`Enter` saves, `Escape` cancels, and Save/Cancel do the same. An unbound draft
has no Agent session yet and therefore no rename entry; the host refuses an
unbound draft id instead of writing a client-local title the Agent does not
know about.

Switching to another session closes the editor and clears its input, and a save
whose session is no longer selected is discarded before any request. The editor
therefore cannot rename the session the user just left.

The page sends `PATCH /api/sessions/{id}` with only `{"title": ...}` or, after an
earlier rename in this page session, `{"title": ..., "expected_version": n}`.
The host forwards it to the Agent's `PATCH /sessions/{id}` with the pinned Agent
instance and passes the Agent's answer through: `200 renamed` with the session's
`title`, `title_source`, `title_version` and `title_updated_at`; the closed
refusals (`400 invalid/invalid_title`, `400 invalid/invalid_expected_version`,
`409 conflict/title_version_mismatch`, and the rest); or `200 gap` for an unknown
or cross-scope session, which never discloses another scope.

The page trims surrounding whitespace before saving, then refuses an empty,
whitespace-only, over-long, multi-line or control-character title without
sending it. The local host re-validates what it receives before any Agent
request: 1-80 Unicode code points, one line, no control characters, and no
surrounding whitespace, and the library checks the same rule again before it
builds the Agent request.

The list and heading update optimistically while the request is in flight. A
successful answer replaces that preview with the Agent's own title and records
its version for the next compare-and-swap; any refusal, gap, conflict or unknown
answer rolls the preview back to the last Agent title and shows the reason. A
version conflict asks for a refresh and drops the stale version so the next edit
is unconditional. No title is written to browser local storage or the client
store: the Agent remains the only title authority, and a reload always shows the
Agent's title. The rename adds zero model or tool calls.
