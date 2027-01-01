# Repository Agent Guide

- Go 1.27.4; use gofmt and the standard Go toolchain.
- Node.js 24.19.0 is pinned in `.node-version`; `bash scripts/check.sh` runs the human-review page render smoke with it (no npm install, network or model).
- Run `bash scripts/check.sh` at this repository root. It checks formatting, vet, test and build independently of a local Go workspace, and fails when the dependency graph contains `vera-router`.
- Local CI is the only authority: GitHub Actions does not run code CI in this repository. Run `bash scripts/check.sh` locally before pushing; if the local toolchain is unavailable, stop and treat it as a blocker.
- Implemented scope: the SQLite-backed local client store, the development-only loopback local host (`cmd/vera-client-host`) and its single embedded page, and the same-origin JSON API for create/list/get/input/lookup. The host has no user authentication, authorization lifecycle, isolation or TLS. Do not report `[no test files]` as business acceptance.
- Use feature branches; do not commit directly to main. Commits, pushes, remote changes and implementation scope need the active task's authorization.
- Never commit credentials, local machine settings, downloaded dependencies or build caches.
- Keep README and code comments focused on this module. Do not copy private architecture documents or development history into a public release.
- Add dependencies, shared abstractions and runtime side effects only for actual approved implementation requirements, not anticipated frameworks.
