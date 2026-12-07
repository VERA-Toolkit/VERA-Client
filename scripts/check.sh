#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
export GOTOOLCHAIN=local
export GOWORK=off
unformatted="$(gofmt -l .)"
if [[ -n "$unformatted" ]]; then
  printf 'Unformatted Go files:\n%s\n' "$unformatted" >&2
  exit 1
fi
go vet ./...
go test ./...
go build ./...
if go list -deps ./... | grep -qi 'vera-router'; then
  printf 'vera-router must not be a dependency of VERA-Client\n' >&2
  exit 1
fi
# Execute the human-review page renderer against a DOM stub. The page runs as
# inline JavaScript in web/index.html, so a Go test cannot execute it; node is
# the only runtime it needs (no network, no model, no npm install).
node_bin="$(command -v node || true)"
if [[ -z "$node_bin" ]]; then
  printf 'node is required for the review page render smoke (web/test/render-review-smoke.mjs)\n' >&2
  exit 2
fi
"$node_bin" web/test/render-review-smoke.mjs
printf 'CHECKS_PASS (gofmt, vet, test, build, no-vera-router, render-smoke)\n'
