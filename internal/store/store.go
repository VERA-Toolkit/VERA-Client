// SPDX-License-Identifier: Apache-2.0

// Package store is the local client store: a SQLite-backed key-value store
// serialized by a host-exclusive lock file. It is internal to VERA-Client; the
// root package exposes only a facade over it.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	dbFileName      = "store.db"
	sessionFileName = "session.state"
	lockFileName    = "host.lock"

	sqliteDriverName = "sqlite"

	// storeAppID is the SQLite application_id in the header (bytes read "VERA").
	storeAppID       = 0x56455241
	storeUserVersion = 1
)

var (
	// ErrIncompatibleFormat is returned for an unrecognized database file.
	ErrIncompatibleFormat = errors.New("client store: unrecognized file format")
	// ErrIncompatibleVersion is returned for an unsupported schema version.
	ErrIncompatibleVersion = errors.New("client store: unsupported format version")
	// ErrCorrupt is returned when SQLite integrity checking fails.
	ErrCorrupt = errors.New("client store: database is corrupt")
	// ErrDiskFull is returned when SQLite cannot grow the database file.
	ErrDiskFull = errors.New("client store: database or disk is full")
	// ErrClosed is returned for use of a store after Close.
	ErrClosed = errors.New("client store: store is closed")
	// ErrNotFound is returned by Get when the key does not exist.
	ErrNotFound = errors.New("client store: key not found")
)

// LockError reports a failed host-exclusive lock acquisition.
type LockError struct {
	Path string
	Call string
	Code uint32
	Err  error
}

func (e *LockError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("client store: open host lock %s: %s failed with code %d: %v", e.Path, e.Call, e.Code, e.Err)
	}
	return fmt.Sprintf("client store: open host lock %s: %s failed: %v", e.Path, e.Call, e.Err)
}

func (e *LockError) Unwrap() error { return e.Err }

// OpenInfo describes what Open observed about the previous session.
type OpenInfo struct {
	// RecoveredUnclean is true when the previous session exited without a
	// clean Close; existing data is left intact in that case.
	RecoveredUnclean bool
}

// KVStore is the narrow store surface the rest of the client needs; *Store
// implements it. Get reports ErrNotFound for an absent key, and Put returns nil
// only after the value is durable.
type KVStore interface {
	Get(key string) ([]byte, error)
	Put(key string, value []byte) error
}

// Store is a SQLite-backed key-value store serialized by a host-exclusive
// lock file; the database and its -wal/-shm companions share one directory.
type Store struct {
	dir    string
	lock   *os.File
	db     *sql.DB
	closed bool
}

// DefaultDir returns the platform runtime data directory. On Windows this is
// %LOCALAPPDATA%\VERA\client.
func DefaultDir() string {
	if base := os.Getenv("LOCALAPPDATA"); base != "" {
		return filepath.Join(base, "VERA", "client")
	}
	return filepath.Join(os.TempDir(), "VERA", "client")
}

func (s *Store) dbPath() string      { return filepath.Join(s.dir, dbFileName) }
func (s *Store) sessionPath() string { return filepath.Join(s.dir, sessionFileName) }

// Open opens the store under dir, creating the directory and database as
// needed. It first rejects unsupported storage locations (network paths,
// temporary directories, virtual or ram disks) before creating anything, then
// acquires host.lock; a foreign or corrupted database is rejected, never
// repaired.
func Open(dir string) (s *Store, info OpenInfo, err error) {
	if dir == "" {
		dir = DefaultDir()
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, OpenInfo{}, err
	}
	if err := validateLocation(abs); err != nil {
		return nil, OpenInfo{}, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, OpenInfo{}, err
	}

	lock, err := acquireHostLock(abs)
	if err != nil {
		return nil, OpenInfo{}, err
	}
	defer func() {
		if err != nil {
			_ = lock.Close()
		}
	}()

	dbPath := filepath.Join(abs, dbFileName)
	st, statErr := os.Stat(dbPath)
	existed := statErr == nil && st.Size() > 0

	db, err := sql.Open(sqliteDriverName, dbPath)
	if err != nil {
		return nil, OpenInfo{}, fmt.Errorf("client store: sqlite driver unavailable on this platform: %w", err)
	}
	db.SetMaxOpenConns(1)
	defer func() {
		if err != nil {
			_ = db.Close()
		}
	}()

	if existed {
		appID, version, err := readHeaderInts(db)
		if err != nil {
			return nil, OpenInfo{}, err
		}
		if appID != storeAppID {
			return nil, OpenInfo{}, fmt.Errorf("%w: application_id %d, want %d", ErrIncompatibleFormat, appID, storeAppID)
		}
		if version != storeUserVersion {
			return nil, OpenInfo{}, fmt.Errorf("%w: got %d, want %d", ErrIncompatibleVersion, version, storeUserVersion)
		}
	} else if err := initSchema(db); err != nil {
		return nil, OpenInfo{}, err
	}

	mode, err := readJournalMode(db)
	if err != nil {
		return nil, OpenInfo{}, err
	}
	if mode != "wal" {
		return nil, OpenInfo{}, fmt.Errorf("client store: journal mode is %q, want %q", mode, "wal")
	}
	if ok, err := hasEntriesTable(db); err != nil {
		return nil, OpenInfo{}, err
	} else if !ok {
		return nil, OpenInfo{}, fmt.Errorf("%w: required entries table is missing", ErrCorrupt)
	}

	if _, err := db.Exec("PRAGMA synchronous=FULL"); err != nil {
		return nil, OpenInfo{}, classifyDBError(err)
	}
	if err := checkIntegrity(db); err != nil {
		return nil, OpenInfo{}, err
	}

	unclean := sessionUnclean(abs)
	if err := writeSessionMarker(abs); err != nil {
		return nil, OpenInfo{}, err
	}
	return &Store{dir: abs, lock: lock, db: db}, OpenInfo{RecoveredUnclean: unclean}, nil
}

// Close checkpoints the WAL, closes the connection, removes the session
// marker, and releases the host-exclusive lock; it never deletes other files.
func (s *Store) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true

	var firstErr error
	var busy, logFiles, checkpointed int
	if err := s.db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFiles, &checkpointed); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := s.db.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := os.Remove(s.sessionPath()); err != nil && !errors.Is(err, fs.ErrNotExist) && firstErr == nil {
		firstErr = err
	}
	if err := s.lock.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// Get returns a copy of the value stored under key. It returns ErrNotFound
// when the key is absent, ErrClosed after Close, and a wrapped read error for
// any other failure.
func (s *Store) Get(key string) ([]byte, error) {
	if s.closed {
		return nil, ErrClosed
	}
	var value []byte
	err := s.db.QueryRow("SELECT value FROM entries WHERE key = ?", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("client store: read %q: %w", key, classifyDBError(err))
	}
	return append([]byte(nil), value...), nil
}

// Put stores value under key inside a real SQLite transaction; a failed write
// rolls back and leaves no partial row.
func (s *Store) Put(key string, value []byte) error {
	if s.closed {
		return ErrClosed
	}
	tx, err := s.db.Begin()
	if err != nil {
		return classifyDBError(err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec("INSERT INTO entries(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, value); err != nil {
		return classifyDBError(err)
	}
	if err := tx.Commit(); err != nil {
		return classifyDBError(err)
	}
	return nil
}

func initSchema(db *sql.DB) error {
	// journal_mode cannot be changed inside a transaction.
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return classifyDBError(err)
	}

	tx, err := db.Begin()
	if err != nil {
		return classifyDBError(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA application_id=%d", storeAppID)); err != nil {
		return classifyDBError(err)
	}
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", storeUserVersion)); err != nil {
		return classifyDBError(err)
	}
	if _, err := tx.Exec(`CREATE TABLE entries (key TEXT PRIMARY KEY, value BLOB NOT NULL) WITHOUT ROWID`); err != nil {
		return classifyDBError(err)
	}
	return classifyDBError(tx.Commit())
}

func readHeaderInts(db *sql.DB) (appID, version int, err error) {
	if err := db.QueryRow("PRAGMA application_id").Scan(&appID); err != nil {
		return 0, 0, classifyDBError(err)
	}
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return appID, 0, classifyDBError(err)
	}
	return appID, version, nil
}

func readJournalMode(db *sql.DB) (string, error) {
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		return "", classifyDBError(err)
	}
	return mode, nil
}

func hasEntriesTable(db *sql.DB) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='entries'`).Scan(&n)
	if err != nil {
		return false, classifyDBError(err)
	}
	return n > 0, nil
}

func checkIntegrity(db *sql.DB) error {
	rows, err := db.Query("PRAGMA integrity_check")
	if err != nil {
		return classifyDBError(err)
	}
	defer rows.Close()

	ok := false
	for rows.Next() {
		var msg string
		if err := rows.Scan(&msg); err != nil {
			return classifyDBError(err)
		}
		if msg != "ok" {
			return fmt.Errorf("%w: %s", ErrCorrupt, msg)
		}
		ok = true
	}
	if err := rows.Err(); err != nil {
		return classifyDBError(err)
	}
	if !ok {
		return fmt.Errorf("%w: integrity check returned no result", ErrCorrupt)
	}
	return nil
}

func sessionUnclean(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, sessionFileName))
	if err != nil {
		return false
	}
	return string(b) == "open"
}

func writeSessionMarker(dir string) error {
	path := filepath.Join(dir, sessionFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte("open"), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
