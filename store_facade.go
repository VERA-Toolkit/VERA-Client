// SPDX-License-Identifier: Apache-2.0

package client

import "github.com/VERA-Toolkit/VERA-Client/internal/store"

// This file is the root package's facade over internal/store: it re-exports the
// store types and sentinel errors the client's public API names, and forwards
// Open and DefaultDir. It holds no storage implementation.

// Store is a SQLite-backed key-value store serialized by a host-exclusive
// lock file; the database and its -wal/-shm companions share one directory.
type Store = store.Store

// OpenInfo describes what Open observed about the previous session.
type OpenInfo = store.OpenInfo

// LockError reports a failed host-exclusive lock acquisition.
type LockError = store.LockError

// LocationError reports why a path was rejected as an unsupported storage
// location. Reason distinguishes network paths, temporary directories,
// virtual or ram disks, and locations whose volume type cannot be determined.
type LocationError = store.LocationError

// KVStore is the narrow store surface the sender needs; *Store implements it.
// Get reports ErrNotFound for an absent key, and Put returns nil only after the
// value is durable.
type KVStore = store.KVStore

var (
	// ErrIncompatibleFormat is returned for an unrecognized database file.
	ErrIncompatibleFormat = store.ErrIncompatibleFormat
	// ErrIncompatibleVersion is returned for an unsupported schema version.
	ErrIncompatibleVersion = store.ErrIncompatibleVersion
	// ErrCorrupt is returned when SQLite integrity checking fails.
	ErrCorrupt = store.ErrCorrupt
	// ErrDiskFull is returned when SQLite cannot grow the database file.
	ErrDiskFull = store.ErrDiskFull
	// ErrClosed is returned for use of a store after Close.
	ErrClosed = store.ErrClosed
	// ErrNotFound is returned by Get when the key does not exist.
	ErrNotFound = store.ErrNotFound
	// ErrUnsupportedLocation is the sentinel for every storage-location
	// rejection. It is a domain error: the path is not an acceptable home for
	// the active store, so Open must not create the directory, the lock file or
	// the database there.
	ErrUnsupportedLocation = store.ErrUnsupportedLocation
)

// DefaultDir returns the platform runtime data directory. On Windows this is
// %LOCALAPPDATA%\VERA\client.
func DefaultDir() string { return store.DefaultDir() }

// Open opens the store under dir, creating the directory and database as
// needed. It first rejects unsupported storage locations (network paths,
// temporary directories, virtual or ram disks) before creating anything, then
// acquires host.lock; a foreign or corrupted database is rejected, never
// repaired.
func Open(dir string) (*Store, OpenInfo, error) { return store.Open(dir) }
