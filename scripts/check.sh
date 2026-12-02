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
printf 'CHECKS_PASS (gofmt, vet, test, build, no-vera-router)\n'
