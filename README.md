# VERA-Client

User-facing client and local-host scaffold.

## Status

Local Go bootstrap plus the SQLite-backed client store. No service, runtime,
authorization, endpoint or UI is implemented. The public/private release boundary
must be confirmed before pushing further internal contracts.

## Requirements and checks

- Go 1.27.4.
- Module: `github.com/VERA-Toolkit/VERA-Client` (repository path casing is intentional).
- From MSYS2 UCRT64 or another Bash-capable development shell:

```sh
bash scripts/check.sh
```

The checks use shared user Go caches and run with GOWORK=off and GOTOOLCHAIN=local.

## Dependencies

The store uses one direct runtime dependency, `modernc.org/sqlite v1.63.0`
(pure Go, no CGO; BSD-style driver license, embeds public-domain SQLite), chosen
in the driver evaluation under `docs/`. The version is pinned in
`go.mod`/`go.sum`.

Indirect dependencies (9, all pinned):

- BSD-style: `modernc.org/libc`, `modernc.org/mathutil`, `modernc.org/memory`,
  `golang.org/x/sys`, `github.com/google/uuid`, `github.com/remyoudompheng/bigfft`.
- MIT: `github.com/dustin/go-humanize`, `github.com/mattn/go-isatty`,
  `github.com/ncruces/go-strftime`.

Build/verify cost: no CGO or extra toolchain; the driver compiles from generated
Go sources, so the first build compiles a large dependency tree (slow first run,
cached afterwards). `scripts/check.sh` runs gofmt, vet, test and build.

## Package layout

- Root library package only: it provides the local client store. Executable/service
  design belongs to implementation work.

## Local store

The root package exposes a small SQLite-backed key-value store whose lifecycle is
serialized by a host-exclusive lock. It writes only under the platform runtime data
directory, `%LOCALAPPDATA%\VERA\client` on Windows, and never writes inside the
repository directory. The database file `store.db` and its `-wal`/`-shm` companions
are managed together in the same directory.

### Storage location validation

`Open` rejects the store location before creating the directory, the lock file
or the database. Rejection returns `ErrUnsupportedLocation` (a `*LocationError`
carries the reason) and writes nothing:

- network paths: UNC paths (`\\server\share\...`) and mapped network drives;
- the OS temporary directory and any path under it;
- cloud-synced directories when a known sync-provider path is configured
  (`OneDrive`, `OneDriveConsumer`, `OneDriveCommercial`) and the target path is
  under it; this is a read-only path comparison, not a complete detector of
  every sync product;
- removable drives, ram disks, and read-only optical media;
- volumes whose type cannot be determined.

This validation is implemented on Windows only. On every other platform
`location_unsupported.go` rejects all locations explicitly, so the store does
not open there.

A `nil` result from the check means only that none of those rejection
conditions matched. It is not a claim that the location is supported or that
durability and locking on that volume have been verified. Reparse points
(junctions, symlinks, cloud redirects) are not inspected and are not, by
themselves, a rejection condition.

The store tests guard the Windows-only behavior with `requireWindowsStore`,
which skips them on non-Windows. Those skips are not coverage: the ubuntu CI
job compiles and runs the test binary but exercises no store behavior for this
package.

Guarantees and behavior:

- **Single host open/close.** Opening creates the directory and database as needed;
  closing checkpoints the WAL, closes the connection, removes only the store's own
  session marker, and releases the lock. It never deletes the database file or any
  file that belongs to another process.
- **Host exclusivity.** `host.lock` is opened with an exclusive Windows file handle
  (`CreateFileW` with a share mode of zero). A second process that tries to open the
  same directory is rejected with a readable error naming the failing call and the
  Windows error code; it does not panic or silently succeed. A named mutex is not
  used as the exclusivity criterion.
- **SQLite transactions.** Writes use real SQLite transactions; a failed write rolls
  back and leaves no partial row. Reads go through the SQLite read path.
- **Reopen recovery.** After a clean close the store reopens and reads existing data.
  If a previous process exited without a clean close, the reopen reports that the
  previous session was unclean and leaves existing data intact; it does not evict the
  unclosed state or clear corruption.
- **Format and version rejection.** The database is identified by SQLite's own
  `application_id` and `user_version` header fields. An unknown id or an unsupported
  version is rejected explicitly; the file is never repaired, rewritten or downgraded.
- **Write failure safety.** Writes commit through SQLite transactions. A write failure
  (including SQLite's full-database error) leaves the previous data intact and returns
  a clear error.
- **Corruption detection.** Opening runs SQLite `integrity_check`; a corrupted database
  produces an explicit error and is never silently rebuilt or emptied.

Boundaries of these guarantees:

- **Power loss is not promised.** The crash tests use a force-killed process as evidence
  of a process crash only. Commits use SQLite's transactional path with `synchronous=FULL`
  (fsync at commit). Durability across power failure is outside the current scope and is
  not claimed or tested.
- **Exclusivity can be bypassed.** The exclusivity criterion is the `host.lock` file
  handle. If another program opens the database file directly, ignoring the lock, the
  store degrades to SQLite's own integrity and transaction checks rather than an
  absolute guarantee of exclusivity.

## License

Code: Apache-2.0 (see LICENSE). Original repository documentation: [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
