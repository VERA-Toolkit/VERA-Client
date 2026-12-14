#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
export GOTOOLCHAIN=local
export GOWORK=off
# Resolve the approved Go SDK the same way scripts/check-go-modules.sh and
# scripts/dev/tools.py do, so a bare `bash scripts/check.sh` does not depend on
# the caller's PATH (batch m342 retro R22; #359).
if ! command -v go >/dev/null 2>&1; then
  go_bin="${VERA_GO_BINARY:-}"
  if [[ -z "$go_bin" && -f /c/msys64/ucrt64/bin/go.exe ]]; then
    go_bin=/c/msys64/ucrt64/bin/go.exe
  fi
  if [[ -n "$go_bin" && -f "$go_bin" ]]; then
    go_dir="$(cd -- "$(dirname -- "$go_bin")" && pwd)"
    go_root_candidate="$(dirname -- "$go_dir")/lib/go"
    if [[ -d "$go_root_candidate" ]]; then
      export GOROOT="$go_root_candidate"
    fi
    export PATH="$go_dir:$PATH"
  fi
fi
if ! command -v go >/dev/null 2>&1; then
  printf 'Go SDK not found; set VERA_GO_BINARY or see docs/agents/development-tooling.md\n' >&2
  exit 127
fi
# The M2/M3 tests create real git worktrees; fail fast with a clear message
# instead of a per-test "git not found" error.
if ! command -v git >/dev/null 2>&1; then
  printf 'git executable not found on PATH; the Go test suite needs real git\n' >&2
  exit 127
fi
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
# The aggregator is the single entry, and it reaches every other smoke through
# an import. That import is the only thing making them run, so a new smoke that
# nobody imported would sit in CI green and never execute. Fail the gate instead
# of letting the missed import become silent coverage loss.
for smoke in web/test/render-*-smoke.mjs; do
  base="$(basename "$smoke")"
  [[ "$base" == "render-review-smoke.mjs" ]] && continue
  if ! grep -q "$base" web/test/render-review-smoke.mjs; then
    printf 'render smoke %s is not reached by the aggregator web/test/render-review-smoke.mjs; import and run it there\n' "$base" >&2
    exit 2
  fi
done
"$node_bin" web/test/render-review-smoke.mjs
printf 'CHECKS_PASS (gofmt, vet, test, build, no-vera-router, render-smoke)\n'
