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
# the only runtime it needs (no network, no model, no npm install). The runtime
# is pinned in .node-version so the gate does not drift with the caller's PATH or
# the CI runner image.
if [[ ! -f .node-version ]]; then
  printf '.node-version is missing; the render smoke pins the node runtime\n' >&2
  exit 2
fi
node_pinned="$(<.node-version)"
node_bin="$(command -v node || true)"
if [[ -z "$node_bin" ]]; then
  printf 'node is required for the review page render smoke (pinned %s, see .node-version)\n' "$node_pinned" >&2
  exit 2
fi
node_actual="$("$node_bin" --version)"
node_actual="${node_actual#v}"
if [[ "$node_actual" != "$node_pinned" ]]; then
  printf 'node %s does not match the pinned %s (.node-version)\n' "$node_actual" "$node_pinned" >&2
  exit 2
fi
printf 'render smoke runtime: node %s\n' "$node_actual"
"$node_bin" web/test/render-review-smoke.mjs
printf 'CHECKS_PASS (gofmt, vet, test, build, no-vera-router, render-smoke)\n'
