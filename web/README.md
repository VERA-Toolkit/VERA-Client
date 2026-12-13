# Web client

One development-only page, embedded into `cmd/vera-client-host` with `go:embed`.
It uses plain HTML, CSS and browser JavaScript: no framework, no build step, no
SPA, no remote font, script or analytics.

The page is served at `/` on `127.0.0.1` only and calls the same-origin
`/api/*` routes. It uses a compact app shell: a session sidebar, a conversation
canvas with a composer, and an M3 review drawer opened from the top bar. The
drawer contains the candidate manifest document, the five mandatory evidence
reference fields, accept/reject and the decision read-back. An evidence
reference is displayed as an opaque kind+ref; the page never resolves it to
content and says that resolution is a later seam. It is visible only when a
local Client host is explicitly started against an Agent development host.
Every page and response carries `development-only, unauthenticated,
unisolated`, which is a warning, not a security control.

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
