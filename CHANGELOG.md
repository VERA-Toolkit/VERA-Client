# Changelog

## Unreleased

- Local Go module bootstrap.
- Added the SQLite-backed local client store with a host-exclusive lock,
  format/version validation and transactional writes.
- Added the thin store-before-send layer: typed `assoc:v1:` records, a closed
  pending/sent/accepted/failed/unknown state set, a loopback-only HTTP client for
  the two routes it uses, and identity lookup instead of blind resend when the
  result is unknown.
