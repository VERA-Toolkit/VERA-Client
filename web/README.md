# Web client

One development-only page, embedded into `cmd/vera-client-host` with `go:embed`.
It uses plain HTML, CSS and browser JavaScript: no framework, no build step, no
SPA, no remote font, script or analytics.

The page is served at `/` on `127.0.0.1` only and calls the same-origin
`/api/*` routes. It is visible only when a local Client host is explicitly
started against an Agent development host. Every page and response carries
`development-only, unauthenticated, unisolated`, which is a warning, not a
security control.
