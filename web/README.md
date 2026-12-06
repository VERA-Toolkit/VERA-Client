# Web client

One development-only page, embedded into `cmd/vera-client-host` with `go:embed`.
It uses plain HTML, CSS and browser JavaScript: no framework, no build step, no
SPA, no remote font, script or analytics.

The page is served at `/` on `127.0.0.1` only and calls the same-origin
`/api/*` routes. It includes the M3 human-review panel: the candidate manifest
document, the five mandatory evidence reference fields, accept/reject and the
decision read-back. An evidence reference is displayed as an opaque kind+ref;
the page never resolves it to content and says that resolution is a later
seam. It is visible only when a local Client host is explicitly started against
an Agent development host. Every page and response carries
`development-only, unauthenticated, unisolated`, which is a warning, not a
security control.
